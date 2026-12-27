// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package sgrules opens a deployment's ports in its security group and
// closes them again on destroy. The group is shared by every VM placed in
// it, so a deployment records only the rules it created itself (by ID), and
// destroy leaves a rule alone while another deployment in the same state
// still needs that port.
//
// API (Cloud.ru «Виртуальные машины» OpenAPI v3): POST
// /api/v1/security-groups/{id}/rules answers 201 with the rule and its id;
// DELETE /api/v1/security-groups/{id}/rules/{rule_id} answers 204, 404 when
// the rule is gone.
package sgrules

import (
	"context"
	stderrors "errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// PortKey is how ports are recorded in state: "80/tcp", "53/udp".
func PortKey(proto string, port int) string {
	return fmt.Sprintf("%d/%s", port, proto)
}

// Label is the short form shown to people: "80" for tcp, "53/udp".
func Label(key string) string {
	return strings.TrimSuffix(key, "/tcp")
}

var plainVMID = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// displayVMID preserves the 1.9.0 label for ordinary IDs and quotes other
// values so a cloud-supplied ID cannot add a line or a terminal escape.
func displayVMID(id string) string {
	if plain := plainVMID.FindString(id); plain != "" {
		return plain
	}
	return strconv.Quote(id)
}

func splitKey(key string) (proto string, port int) {
	p, proto, _ := strings.Cut(key, "/")
	port, _ = strconv.Atoi(p)
	return proto, port
}

// ParsePorts reads port specs as people write them: "80", "8080/tcp",
// "53/udp". Duplicates are dropped; a bad spec is a USAGE error.
func ParsePorts(specs []string) (tcp, udp []int, err error) {
	seen := map[string]bool{}
	for i, raw := range specs {
		spec := strings.ToLower(strings.TrimSpace(raw))
		if spec == "" {
			continue
		}
		num, proto, hasProto := strings.Cut(spec, "/")
		if !hasProto {
			proto = "tcp"
		}
		port, perr := strconv.Atoi(strings.TrimSpace(num))
		if perr != nil || port < 1 || port > 65535 || (proto != "tcp" && proto != "udp") {
			return nil, nil, clerrors.New(clerrors.CodeUsage,
				i18n.Tf("bad port (item %d of the list)", "неверный порт (элемент %d списка)", i+1),
				i18n.T("A port is 1-65535, optionally with /tcp or /udp: 80, 8080/tcp, 53/udp.",
					"Порт — число 1–65535, можно с /tcp или /udp: 80, 8080/tcp, 53/udp."))
		}
		key := PortKey(proto, port)
		if seen[key] {
			continue
		}
		seen[key] = true
		if proto == "udp" {
			udp = append(udp, port)
		} else {
			tcp = append(tcp, port)
		}
	}
	return tcp, udp, nil
}

// OpenResult says what Open did, by port label.
type OpenResult struct {
	Opened      []string `json:"opened,omitempty"`
	AlreadyOpen []string `json:"already_open,omitempty"`
	Failed      []string `json:"failed,omitempty"`
	// Untracked rules were created, but the API returned no rule ID and the
	// rule was not found afterwards: destroy cannot close them.
	Untracked []string `json:"untracked,omitempty"`
	// OnlyFromGroups are the ports no rule lets in from the source asked
	// for: a rule lets them in only from another security group. No rule
	// was created for them (as for AlreadyOpen), and they are not said to
	// be open (GroupsOnly).
	OnlyFromGroups []GroupOnlyPort `json:"open_only_to_groups,omitempty"`
}

// GroupOnlyPort is a port a group lets in only from other security groups.
type GroupOnlyPort struct {
	Port   string   `json:"port"`
	Groups []string `json:"groups"`
}

// GroupsOnly names the security groups that alone let proto/port in, when
// Coverage counts the port as open and no rule lets it in from an address:
// each rule that covers it has another group as its source, so only the
// interfaces of those groups get through — not cidr. nil when a rule with
// an address source (or none named) covers the port, or none covers it.
// Coverage is not changed by it: no second rule is made for such a port
// (owner's decision 12.11, variant «б») — what is said about it is.
func GroupsOnly(rules []*provision.SGRule, proto string, port int, cidr string) []string {
	match := classifyPort(rules, proto, port, cidr)
	if match.action != groupOnly {
		return nil
	}
	return groupNames(match.covering)
}

// classifyPort returns exactly the rules which determine Open's decision.
// Address coverage takes precedence over access limited to another group.
func classifyPort(rules []*provision.SGRule, proto string, port int, cidr string) portMatch {
	var byAddress, byGroup []*provision.SGRule
	for _, r := range rules {
		if covered, _ := Coverage([]*provision.SGRule{r}, proto, port, cidr); !covered {
			continue
		}
		if r.RemoteSecurityGroup != nil {
			byGroup = append(byGroup, r)
		} else {
			byAddress = append(byAddress, r)
		}
	}
	if len(byAddress) != 0 {
		return portMatch{reuse, byAddress}
	}
	if len(byGroup) != 0 {
		return portMatch{groupOnly, byGroup}
	}
	return portMatch{action: create}
}

type portMatch struct {
	action   string
	covering []*provision.SGRule
}

func groupNames(rules []*provision.SGRule) []string {
	seen := map[string]bool{}
	var names []string
	for _, r := range rules {
		name := r.RemoteSecurityGroup.Name
		if name == "" {
			name = r.RemoteSecurityGroup.ID
		}
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// inactive rule states: such a rule does not (or soon will not) open a port.
var inactive = map[string]bool{"deleting": true, "error": true, "error_creating": true, "error_deleting": true}

// Coverage reports whether a rule of rules already lets proto/port in from
// cidr, and whether it does so wider than asked (a range around the port,
// any protocol, a wider source) — one answer for deploy (Open) and
// open_ports, before the question and after it (D52, FB15-16). A rule
// counts when it is an active ingress rule of the protocol or of any,
// its range holds the port, and its source prefix holds cidr. A rule whose
// answer names no source prefix counts as before D52: what the API sends
// for «from anywhere» is not verified live, and a second rule for every
// port of every deploy would cost more than the gap (no field — as before).
func Coverage(rules []*provision.SGRule, proto string, port int, cidr string) (covered, wider bool) {
	want, err := netip.ParsePrefix(cidr)
	if err != nil {
		// A bare address is the prefix of that one address.
		a, aerr := netip.ParseAddr(cidr)
		if aerr != nil {
			return false, false
		}
		want = netip.PrefixFrom(a, a.BitLen())
	}
	exact := fmt.Sprintf("%d:%d", port, port)
	for _, r := range rules {
		if !Admits(r, proto, port) {
			continue
		}
		rp := strings.ToLower(r.IPProtocol)
		sameSource := r.RemoteIPPrefix == ""
		if !sameSource {
			src, err := netip.ParsePrefix(r.RemoteIPPrefix)
			if err != nil || src.Bits() > want.Bits() || !src.Contains(want.Addr()) {
				continue
			}
			sameSource = src.Bits() == want.Bits()
		}
		if rp == proto && r.PortRange == exact && sameSource {
			return true, false
		}
		covered, wider = true, true
	}
	return covered, wider
}

// Admits reports whether r is an active ingress rule that lets port of
// proto in from its source: of the protocol or of any, its range holding
// the port. Whose source it lets in is the caller's (Coverage,
// OpenToInternet).
func Admits(r *provision.SGRule, proto string, port int) bool {
	if r == nil || r.Direction != "ingress" || inactive[r.State] {
		return false
	}
	rp := strings.ToLower(r.IPProtocol)
	if rp != proto && rp != "" && rp != "any" {
		return false
	}
	lo, hi, ok := portRange(r.PortRange)
	return ok && port >= lo && port <= hi
}

// portRange reads a rule's "from:to" (or one port).
func portRange(s string) (lo, hi int, ok bool) {
	a, b, found := strings.Cut(s, ":")
	if !found {
		b = a
	}
	lo, err1 := strconv.Atoi(strings.TrimSpace(a))
	hi, err2 := strconv.Atoi(strings.TrimSpace(b))
	return lo, hi, err1 == nil && err2 == nil && lo <= hi
}

// Anywhere is the source deploy opens its ports to unless told another
// (cidr); its preview names it.
const Anywhere = "0.0.0.0/0"

// Source is the source the rules of a call open its ports to: cidr, or
// Anywhere when none is given.
func Source(cidr string) string {
	if cidr = strings.TrimSpace(cidr); cidr != "" {
		return cidr
	}
	return Anywhere
}

// WideOpen is the warning of a call that opens to anyone (Anywhere) a port
// other than the web's 80 and 443 (G2-2): a database or SSH port open to
// the internet is rarely meant. Empty when there is none. No refusal: the
// person decides, and cidr is the way to narrow it.
func WideOpen(tcp, udp []int, cidr string) string {
	if Source(cidr) != Anywhere {
		return ""
	}
	var labels []string
	for _, p := range tcp {
		if p != 80 && p != 443 {
			labels = append(labels, Label(PortKey("tcp", p)))
		}
	}
	for _, p := range udp {
		labels = append(labels, Label(PortKey("udp", p)))
	}
	if len(labels) == 0 {
		return ""
	}
	return i18n.Tf("ports %s would be open to anyone on the internet (%s); if only some addresses need them, give their range in cidr",
		"порты %s будут открыты всему интернету (%s); если они нужны только некоторым адресам, задайте их диапазон в cidr",
		strings.Join(labels, ","), Anywhere)
}

// Open adds an ingress rule from cidr (Anywhere when empty) to group sgID
// for each tcp and udp port that no rule opens yet. rec gets the group, the ports it needs,
// and the rules created here; rules that were already there are not
// recorded as its own. Each rule is labelled for vmID (RuleLabel), so a
// delete of the VM from any folder finds it (P6). Failures are reported,
// not returned: the VM works and the ports can be opened in the console.
func Open(ctx context.Context, cloud provision.CloudAPI, projectID, sgID string, tcp, udp []int, cidr, vmID string, rec *state.DeploymentRecord) OpenResult {
	var res OpenResult
	source := Source(cidr)
	if sgID == "" {
		return res
	}
	rec.SecurityGroupID = sgID
	if len(tcp)+len(udp) == 0 {
		return res
	}

	// A port is open already when a rule lets it in from source or wider
	// (Coverage); one opened here is not opened a second time.
	before := map[string]bool{}
	rules, listErr := cloud.ListSecurityGroupRules(ctx, sgID)
	for _, r := range rules {
		before[r.ID] = true
	}
	openedHere := map[string]bool{}

	// errored: the create failed without a refusal (lost answer, 5xx): the
	// rule may exist, and is adopted if the listing shows it (QA r3 R6).
	type pending struct {
		key, desc string
		errored   bool
	}
	var lost []pending
	for _, set := range []struct {
		proto string
		ports []int
	}{{"tcp", tcp}, {"udp", udp}} {
		for _, p := range set.ports {
			key := PortKey(set.proto, p)
			addPort(rec, key)
			pr := fmt.Sprintf("%d:%d", p, p)
			label := Label(key)
			if match := classifyPort(rules, set.proto, p, source); match.action != create || openedHere[key] {
				if match.action == groupOnly && !openedHere[key] {
					// Let in only from other groups: no rule is made, as
					// before, and the port is not called open.
					res.OnlyFromGroups = append(res.OnlyFromGroups, GroupOnlyPort{Port: label, Groups: groupNames(match.covering)})
				} else {
					res.AlreadyOpen = append(res.AlreadyOpen, label)
				}
				if !ownsPort(rec, key) {
					addKey(&rec.PortsAlreadyOpen, key)
				}
				continue
			}
			openedHere[key] = true
			rule := provision.SGRule{
				Direction:      "ingress",
				EtherType:      "IPv4",
				IPProtocol:     set.proto,
				PortRange:      pr,
				RemoteIPPrefix: source,
				Description:    RuleLabel(label, vmID),
			}
			created, err := cloud.AddSecurityGroupRule(ctx, sgID, projectID, rule)
			if err != nil {
				if st := provision.HTTPStatus(err); st >= 400 && st < 500 {
					res.Failed = append(res.Failed, label) // refused: nothing was created
				} else {
					lost = append(lost, pending{key, rule.Description, true})
				}
				continue
			}
			res.Opened = append(res.Opened, label)
			if created != nil && created.ID != "" {
				addRule(rec, state.SGRule{ID: created.ID, SecurityGroupID: sgID, Port: key})
				dropKey(&rec.PortsAlreadyOpen, key)
			} else {
				lost = append(lost, pending{key, rule.Description, false})
			}
		}
	}

	// No ID in the create answer: find the new rule by what it is. Only
	// rules absent from the listing taken before count, and only when that
	// listing worked — otherwise an older rule could be taken for ours.
	if len(lost) > 0 {
		var after []*provision.SGRule
		if listErr == nil {
			after, _ = cloud.ListSecurityGroupRules(ctx, sgID)
		}
		for _, l := range lost {
			proto, port := splitKey(l.key)
			pr := fmt.Sprintf("%d:%d", port, port)
			found := ""
			for _, r := range after {
				if r.ID != "" && !before[r.ID] && r.Direction == "ingress" &&
					strings.EqualFold(r.IPProtocol, proto) && r.PortRange == pr && r.Description == l.desc {
					found = r.ID
					break
				}
			}
			if found == "" {
				if l.errored {
					res.Failed = append(res.Failed, Label(l.key))
				} else {
					res.Untracked = append(res.Untracked, Label(l.key))
				}
				continue
			}
			if l.errored {
				res.Opened = append(res.Opened, Label(l.key))
			}
			before[found] = true
			addRule(rec, state.SGRule{ID: found, SecurityGroupID: sgID, Port: l.key})
			dropKey(&rec.PortsAlreadyOpen, l.key)
		}
	}
	return res
}

func addPort(rec *state.DeploymentRecord, key string) { addKey(&rec.SecurityGroupPorts, key) }

func addKey(keys *[]string, key string) {
	if !slices.Contains(*keys, key) {
		*keys = append(*keys, key)
	}
}

func dropKey(keys *[]string, key string) {
	*keys = slices.DeleteFunc(*keys, func(k string) bool { return k == key })
	if len(*keys) == 0 {
		*keys = nil
	}
}

// ownsPort: a rule this deployment created opens port key.
func ownsPort(rec *state.DeploymentRecord, key string) bool {
	return slices.ContainsFunc(rec.OpenedRules, func(r state.SGRule) bool { return r.Port == key })
}

// KeyOf is the state key of a port label: "80" → "80/tcp".
func KeyOf(label string) string {
	if strings.Contains(label, "/") {
		return label
	}
	return label + "/tcp"
}

// NotOurs are the labels of AlreadyOpen that rec has no rule for: another
// rule opened them, and destroy leaves them.
func (r OpenResult) NotOurs(rec *state.DeploymentRecord) []string {
	var out []string
	for _, l := range r.AlreadyOpen {
		if !ownsPort(rec, KeyOf(l)) {
			out = append(out, l)
		}
	}
	return out
}

func addRule(rec *state.DeploymentRecord, r state.SGRule) {
	for _, have := range rec.OpenedRules {
		if have.ID == r.ID && have.SecurityGroupID == r.SecurityGroupID {
			return
		}
	}
	rec.OpenedRules = append(rec.OpenedRules, r)
}

// GroupOnlyNote says a port of OnlyFromGroups in words: not open to the
// source asked for, and what opens it — after the person's word. The
// groups are not named in it: a name is text of the cloud, and the note
// goes into fields of answers that are not marked as such; the rules of
// the group name them (list_security_groups).
func GroupOnlyNote(g GroupOnlyPort) string {
	return i18n.Tf(
		"port %s is NOT open to the source asked for: a rule lets it in only from another security group (list_security_groups with rules=true names it) — no rule created; to open it, ask the person and add the rule with sg_rule_create",
		"порт %s НЕ открыт для запрошенного источника: правило пускает его только из другой группы безопасности (список правил: evo vpc security-groups --rules) — правило не создавалось; чтобы открыть его, спросите человека и добавьте правило через evo vpc sg-rule-create",
		g.Port,
	)
}

// Note is a one-line summary of an OpenResult for tool answers.
func (r OpenResult) Note() string {
	var parts []string
	if len(r.Opened) > 0 {
		parts = append(parts, i18n.Tf("opened ports %s", "открыты порты %s", strings.Join(r.Opened, ",")))
	}
	if len(r.AlreadyOpen) > 0 {
		parts = append(parts, i18n.Tf("already open %s", "уже открыты %s", strings.Join(r.AlreadyOpen, ",")))
	}
	for _, g := range r.OnlyFromGroups {
		parts = append(parts, GroupOnlyNote(g))
	}
	if len(r.Failed) > 0 {
		parts = append(parts, i18n.Tf("FAILED to open %s — open them manually in the console", "не удалось открыть %s — откройте их вручную в консоли", strings.Join(r.Failed, ",")))
	}
	if len(r.Untracked) > 0 {
		parts = append(parts, i18n.Tf("rule ID unknown for %s — destroy will not close it", "ID правила для %s неизвестен — destroy его не закроет", strings.Join(r.Untracked, ",")))
	}
	return strings.Join(parts, "; ")
}

// neededBy returns another live deployment in sf that needs port key in
// group sgID. A record written before security_group_id existed may be in
// any group: its tcp exposed_ports count.
func neededBy(sf *state.File, record *state.DeploymentRecord, sgID, key string) *state.DeploymentRecord {
	proto, port := splitKey(key)
	project, _ := record.RecordedCleanupProject()
	for i := range sf.Deployments {
		d := &sf.Deployments[i]
		if d.ID == record.ID || d.Status == "destroyed" || d.Status == "destroying" {
			continue
		}
		otherProject, _ := d.RecordedCleanupProject()
		if project != "" && otherProject != "" && otherProject != project {
			continue
		}
		if d.SecurityGroupID == sgID {
			for _, k := range d.SecurityGroupPorts {
				if k == key {
					return d
				}
			}
		}
		if d.SecurityGroupID == "" && proto == "tcp" {
			for _, p := range d.ExposedPorts {
				if p == port {
					return d
				}
			}
		}
	}
	return nil
}

// Planned is one rule destroy will handle, for the preview.
type Planned struct {
	Rule        state.SGRule
	KeptFor     string // ID of the deployment that still needs it
	ManualCheck string // an incomplete receipt cannot authorize deletion
	RecordID    string // the deployment the rule belongs to; "" for one found by its label
	VMID        string // the VM of the label of a rule found by it (FindLabeled)
}

// Plan lists what Close would do with the rules of the given deployments.
func Plan(sf *state.File, recIDs ...string) []Planned {
	var out []Planned
	for _, id := range recIDs {
		rec := sf.FindDeployment(id)
		if rec == nil {
			continue
		}
		for _, r := range rec.OpenedRules {
			p := Planned{Rule: r, RecordID: id}
			if !hasRuleIDs(r.ID, r.SecurityGroupID) {
				p.ManualCheck = manualRuleCheck()
			} else if other := neededBy(sf, rec, r.SecurityGroupID, r.Port); other != nil {
				p.KeptFor = other.ID
			}
			out = append(out, p)
		}
	}
	return out
}

// FailedRule identifies the receipt kept for a port whose cleanup failed.
type FailedRule struct {
	Port            string `json:"port"`
	Reason          string `json:"reason"`
	RuleID          string `json:"rule_id,omitempty"`
	SecurityGroupID string `json:"security_group_id,omitempty"`
}

// CloseResult says what Close did, by port label.
type CloseResult struct {
	LabeledClosed []string     `json:"-"` // subset of Closed, for the human-readable summary
	Closed        []string     `json:"closed,omitempty"`
	Kept          []string     `json:"kept,omitempty"`   // "80 (needed by deployment vm-2)"
	Failed        []string     `json:"failed,omitempty"` // "80: <error>"
	FailedDetails []FailedRule `json:"failed_details,omitempty"`
}

func (r *CloseResult) addFailure(label string, rule state.SGRule) {
	r.Failed = append(r.Failed, label+": "+rule.DeleteError)
	r.FailedDetails = append(r.FailedDetails, FailedRule{
		Port: rule.Port, Reason: rule.DeleteError, RuleID: rule.ID, SecurityGroupID: rule.SecurityGroupID,
	})
}

// Empty reports whether there was nothing to do.
func (r CloseResult) Empty() bool { return len(r.Closed)+len(r.Kept)+len(r.Failed) == 0 }

// Add appends another result.
func (r *CloseResult) Add(o CloseResult) {
	r.Closed = append(r.Closed, o.Closed...)
	r.LabeledClosed = append(r.LabeledClosed, o.LabeledClosed...)
	r.Kept = append(r.Kept, o.Kept...)
	r.Failed = append(r.Failed, o.Failed...)
	r.FailedDetails = append(r.FailedDetails, o.FailedDetails...)
}

// readOwnedRule checks the exact group and rule IDs without filtering out
// transitional states. A rule in "deleting" can still allow traffic.
func readOwnedRule(ctx context.Context, cloud provision.CloudAPI, r state.SGRule, projectID string) (*provision.SGRule, error) {
	rows, err := provision.ReadSecurityGroupRulesForCleanup(ctx, cloud, r.SecurityGroupID, projectID)
	if err != nil {
		return nil, err
	}
	var found *provision.SGRule
	for _, row := range rows {
		if row == nil || row.ID == "" || row.ID == r.ID && found != nil {
			return nil, clerrors.New(clerrors.CodeAPIError, i18n.T("The rule list is incomplete.", "Список правил получен не полностью."), "")
		}
		if row.ID == r.ID {
			found = row
		}
	}
	return found, nil
}

// deleteOwnedRule verifies a previous request before retrying it, and any
// new accepted DELETE by a complete read. A port or a CIDR cannot identify it.
func deleteOwnedRule(ctx context.Context, cloud provision.CloudAPI, r state.SGRule, projectID string) error {
	if r.DeleteError != "" || r.LabelVMID != "" {
		current, err := readOwnedRule(ctx, cloud, r, projectID)
		if err != nil || current == nil {
			return err
		}
		if current.State == "deleting" {
			return clerrors.New(clerrors.CodeAPIError, i18n.T("The rule is still being deleted.", "Правило ещё удаляется."), "")
		}
		if r.LabelVMID != "" && (current.Direction != "ingress" || current.Description != RuleLabel(Label(r.Port), r.LabelVMID)) {
			return clerrors.New(clerrors.CodeAPIError, i18n.T("The rule no longer carries this VM's ingress label.", "У входящего правила больше нет метки этой ВМ."), "")
		}
	}
	err := cloud.DeleteSecurityGroupRule(ctx, r.SecurityGroupID, r.ID)
	var cliErr *clerrors.CLIError
	if err != nil && !(stderrors.As(err, &cliErr) && (cliErr.Code == clerrors.CodeNotFound || cliErr.Code == clerrors.CodeVMNotFound)) {
		return err
	}
	// Compute can accept the DELETE before the rule disappears. Retry only
	// the complete read, with up to 15 seconds of backoff by default.
	base := httpretry.DefaultBackoff
	for _, delay := range [...]time.Duration{0, base, 2 * base, 4 * base, 8 * base} {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		current, err := readOwnedRule(ctx, cloud, r, projectID)
		if err != nil || current == nil {
			return err
		}
	}
	return clerrors.New(clerrors.CodeAPIError, i18n.T("The rule is still present after the delete request.", "После запроса удаления правило ещё есть в группе."), "")
}

func hasRuleIDs(ruleID, groupID string) bool {
	return ruleID != "" && groupID != ""
}

func manualRuleCheck() string {
	return i18n.T("Missing rule or security group ID. Check the original project in the Cloud.ru console. Delete the rule manually only if it belongs to this deployment and no other VM needs it.",
		"Нет ID правила или группы безопасности. Проверьте правило в исходном проекте в консоли Cloud.ru. Удалите его вручную, только если оно принадлежит этому развёртыванию и не нужно другим ВМ.")
}

// NeedsManualCheck reports whether retrying alone cannot finish cleanup.
func (r CloseResult) NeedsManualCheck() bool {
	return slices.ContainsFunc(r.FailedDetails, func(f FailedRule) bool {
		return !hasRuleIDs(f.RuleID, f.SecurityGroupID)
	})
}

// CleanupHint keeps the retry instructions for other resources separate
// from rules that will still need a manual check after any retry.
func (r CloseResult) CleanupHint(retry string, otherPending bool) string {
	if !r.NeedsManualCheck() {
		return retry
	}
	if !otherPending && !slices.ContainsFunc(r.FailedDetails, func(f FailedRule) bool {
		return hasRuleIDs(f.RuleID, f.SecurityGroupID)
	}) {
		return manualRuleCheck()
	}
	return manualRuleCheck() + i18n.T(" A retry can only help with other cleanup. ", " Повтор поможет только с остальной уборкой. ") + retry
}

// RuleRetryHint explains where the operation can be safely continued.
func RuleRetryHint() string {
	return i18n.T("Run 'evo destroy' again in the same directory to check the saved rule IDs.", "Повторите 'evo destroy' в том же каталоге, чтобы проверить сохранённые ID правил.")
}

// Close deletes the rules deployment recID created, in sf. A rule another
// deployment in sf still needs moves to that deployment (its destroy closes
// it). A rule whose delete fails stays on the record with DeleteError set;
// a rule already gone (404) counts as closed. Call it once the VM is
// deleted: closing first would cut a running app off if the VM delete
// then failed.
func Close(ctx context.Context, cloud provision.CloudAPI, sf *state.File, recID, projectID string, maker *state.Maker) CloseResult {
	var res CloseResult
	rec := sf.FindDeployment(recID)
	if rec == nil || len(rec.OpenedRules) == 0 {
		return res
	}
	// A successful exact read still works for old records. A missing parent
	// needs additional proof that this is the original project and principal.
	recordedProject, consistent := rec.RecordedCleanupProject()
	sameOwner, knownOwner := rec.CreatedBy.MatchRuleOwner(maker)
	wrongScope := !consistent || recordedProject != "" && projectID != "" && recordedProject != projectID || knownOwner && !sameOwner || rec.CreatedBy.Other(maker)
	if recordedProject != projectID || !sameOwner {
		projectID = ""
	}
	rules := rec.OpenedRules
	var left []state.SGRule
	for _, r := range rules {
		label := Label(r.Port)
		if !hasRuleIDs(r.ID, r.SecurityGroupID) {
			r.DeleteError = manualRuleCheck()
			left = append(left, r)
			res.addFailure(label, r)
			continue
		}
		if other := neededBy(sf, rec, r.SecurityGroupID, r.Port); !wrongScope && other != nil {
			r.DeleteError = ""
			sameOwner, _ := rec.CreatedBy.MatchRuleOwner(other.CreatedBy)
			otherProject, otherConsistent := other.RecordedCleanupProject()
			// Keep a shared port open even when the deployments use different
			// profiles. Only transfer its receipt if that preserves its scope.
			if otherConsistent && recordedProject == otherProject && (sameOwner || rec.CreatedBy == nil && other.CreatedBy == nil) {
				addRule(other, r)
			} else {
				left = append(left, r)
			}
			res.Kept = append(res.Kept, fmt.Sprintf("%s (needed by deployment %s)", label, other.ID))
			continue
		}
		var err error
		if wrongScope {
			err = clerrors.New(clerrors.CodeConfigInvalid, i18n.T("Select the project and profile of the saved security group rule.", "Выберите проект и профиль сохранённого правила группы безопасности."), "")
		} else {
			err = deleteOwnedRule(ctx, cloud, r, projectID)
		}
		if r.LabelVMID != "" {
			label += " (vm " + displayVMID(r.LabelVMID) + ")"
		}
		if err == nil {
			res.Closed = append(res.Closed, label)
			if r.LabelVMID != "" {
				res.LabeledClosed = append(res.LabeledClosed, label)
			}
			continue
		}
		r.DeleteError = err.Error()
		left = append(left, r)
		res.addFailure(label, r)
	}
	rec.OpenedRules = left
	rec.UpdatedAt = clock.Now()
	return res
}

// HasCompleteRule reports whether any receipt still permits an exact rule lookup.
func HasCompleteRule(rules []state.SGRule) bool {
	return slices.ContainsFunc(rules, func(r state.SGRule) bool {
		return hasRuleIDs(r.ID, r.SecurityGroupID)
	})
}

// FinishRuleScan keeps the scan scope through exact rule readback. A missing
// ID cannot be recovered by scanning, but its receipt still needs the project.
func FinishRuleScan(rec *state.DeploymentRecord) {
	if rec == nil || rec.PendingRuleScan == nil || HasCompleteRule(rec.OpenedRules) {
		return
	}
	if rec.ProjectID == "" {
		rec.CleanupProjectID = rec.PendingRuleScan.ProjectID
	}
	rec.PendingRuleScan = nil
}

// Pending returns the IDs of deployments already destroyed whose rules are
// still to be deleted.
func Pending(sf *state.File) []string {
	var ids []string
	for _, d := range sf.Deployments {
		if d.Status == "destroyed" && (len(d.OpenedRules) > 0 || d.PendingRuleScan != nil) {
			ids = append(ids, d.ID)
		}
	}
	return ids
}

// Retire ends a destroyed deployment in sf: it is removed, unless rules it
// created are still to be deleted — then it stays as "destroyed" (not
// active, so deploy and status ignore it) for the next destroy to finish.
func Retire(sf *state.File, recID string) {
	rec := sf.FindDeployment(recID)
	if rec == nil {
		return
	}
	if len(rec.OpenedRules) == 0 && rec.PendingRuleScan == nil {
		sf.RemoveDeployment(recID)
		return
	}
	rec.Status = "destroyed"
	rec.UpdatedAt = clock.Now()
}

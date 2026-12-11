// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// sg_rule_delete deletes one rule of a security group by its id
// (docs/internal/briefs/sg-rules.md §4): the table «what was read → the
// answer» has a world per row here.

const (
	sgZoneGroup  = "00000000-0000-4000-8000-0000000000e1"
	sgOtherGroup = "00000000-0000-4000-8000-0000000000e2"
	sgRuleSSH    = "00000000-0000-4000-8000-000000000e01"
	sgRuleWeb    = "00000000-0000-4000-8000-000000000e02"
	sgRuleOther  = "00000000-0000-4000-8000-000000000e03"
	sgRuleNone   = "00000000-0000-4000-8000-000000000e7f"
)

// sgWorld is a project with two security groups and their rules. A rule
// deleted goes to "deleting" and leaves the group on the read after the
// next (stays, when stuck).
type sgWorld struct {
	*faultCloud
	mu      sync.Mutex
	rules   map[string][]provision.SGRule
	deletes []string
	stuck   bool
	refuse  error
	// unread: the groups whose rules cannot be read, and the error.
	unread map[string]error
}

func newSGWorld() *sgWorld {
	return &sgWorld{faultCloud: &faultCloud{}, rules: map[string][]provision.SGRule{
		sgZoneGroup: {
			{ID: sgRuleSSH, Direction: "ingress", EtherType: "IPv4", IPProtocol: "tcp", PortRange: "22:22", RemoteIPPrefix: "0.0.0.0/0", State: "created"},
			{ID: sgRuleWeb, Direction: "ingress", EtherType: "IPv4", IPProtocol: "tcp", PortRange: "443:443", RemoteIPPrefix: "0.0.0.0/0", State: "created"},
		},
		sgOtherGroup: {
			{ID: sgRuleOther, Direction: "ingress", EtherType: "IPv4", IPProtocol: "tcp", PortRange: "5432:5432", RemoteIPPrefix: "10.0.0.0/8", State: "created"},
		},
	}}
}

func (w *sgWorld) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return []*provision.SecurityGroup{
		{ID: sgZoneGroup, Name: "SSH-access_ru.AZ-1", AvailabilityZoneID: faultZone, Default: true},
		{ID: sgOtherGroup, Name: "db", AvailabilityZoneID: faultZone},
	}, nil
}

func (w *sgWorld) ListSecurityGroupRules(_ context.Context, sgID string) ([]*provision.SGRule, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.unread[sgID]; err != nil {
		return nil, err
	}
	var out []*provision.SGRule
	kept := w.rules[sgID][:0:0]
	for _, r := range w.rules[sgID] {
		if r.State == "deleting" && !w.stuck {
			continue // gone by this read
		}
		kept = append(kept, r)
		c := r
		out = append(out, &c)
	}
	w.rules[sgID] = kept
	return out, nil
}

func (w *sgWorld) DeleteSecurityGroupRule(_ context.Context, sgID, ruleID string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deletes = append(w.deletes, ruleID)
	if w.refuse != nil {
		return w.refuse
	}
	for i := range w.rules[sgID] {
		if w.rules[sgID][i].ID == ruleID {
			w.rules[sgID][i].State = "deleting"
			return nil
		}
	}
	return clerrors.New(clerrors.CodeNotFound, "rule not found", "")
}

func (w *sgWorld) setRule(sgID, ruleID string, change func(*provision.SGRule)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i := range w.rules[sgID] {
		if w.rules[sgID][i].ID == ruleID {
			change(&w.rules[sgID][i])
		}
	}
}

func (w *sgWorld) deleted() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.deletes)
}

func sgRuleRegistry(t *testing.T, w *sgWorld) (*Registry, string) {
	t.Helper()
	return sgRegistryOver(t, w)
}

// sgRegistryOver is a registry whose engine talks to cloud, and its folder.
func sgRegistryOver(t *testing.T, w provision.CloudAPI) (*Registry, string) {
	t.Helper()
	dir := t.TempDir()
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config:   config.Config{ProjectID: faultProject, KeyID: "k", Secret: "s"},
			Auth:     staticToken{},
			Cloud:    w,
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			StateDir: dir,
			Timings:  engine.Timings{VMPollInterval: time.Millisecond, VMPollTimeout: 50 * time.Millisecond},
		}, nil
	})
	r.SetStateDir(dir)
	return r, dir
}

// A rule that is there: the preview names the rule whole, the group and
// that it is the zone's shared one, and what stops getting through; with
// the yes one DELETE, and the answer once the rule is gone.
func TestSGRuleDelete_AsksWithAPreviewAndDeletesOnce(t *testing.T) {
	w := newSGWorld()
	r, _ := sgRuleRegistry(t, w)
	args := map[string]any{"security_group": "SSH-access_ru.AZ-1", "rule_id": sgRuleWeb}
	m, text, _ := callNamed(t, r, "sg_rule_delete", args)
	if m["status"] != "confirmation_required" || w.deleted() != 0 {
		t.Fatalf("sg_rule_delete without consent: %s (deletes %d)", text, w.deleted())
	}
	rule, _ := m["rule"].(map[string]any)
	if rule["id"] != sgRuleWeb || rule["direction"] != "ingress" || rule["protocol"] != "tcp" || rule["port_range"] != "443:443" || rule["source"] != "0.0.0.0/0" {
		t.Errorf("the preview does not name the rule whole: %s", text)
	}
	// Variant V: evo's prose names the marked data fields (rule, security_group)
	// rather than interpolating cloud values (or raw UUIDs) into message.
	if msg, _ := m["message"].(string); strings.Contains(msg, sgRuleWeb) || !strings.Contains(msg, "rule") || !strings.Contains(msg, "security_group") {
		t.Errorf("the message must name rule and security_group without the raw rule UUID: %s", msg)
	}
	if u := stringList(m["_untrusted"]); !slices.Contains(u, "rule") || !slices.Contains(u, "security_group") || !slices.Contains(u, "cuts_access") {
		t.Errorf("rule, security_group and cuts_access must be in _untrusted: %v", u)
	}
	group, _ := m["security_group"].(map[string]any)
	if group["id"] != sgZoneGroup || group["name"] != "SSH-access_ru.AZ-1" || m["shared"] != true {
		t.Errorf("the preview does not name the group and that it is shared: %s", text)
	}
	// Who a rule of the group acts on: the count open_ports gives (D105).
	if _, counted := m["interfaces"]; !counted {
		t.Errorf("the preview does not say how many interfaces are in the group: %s", text)
	}
	if cuts, _ := m["cuts_access"].(string); !strings.Contains(cuts, "tcp") || !strings.Contains(cuts, "443") {
		t.Errorf("the preview does not say what stops getting through: %q", cuts)
	}
	args["confirmed"] = true
	m, text, isErr := callNamed(t, r, "sg_rule_delete", args)
	if isErr || m["status"] != "deleted" || m["rule_id"] != sgRuleWeb || w.deleted() != 1 {
		t.Fatalf("sg_rule_delete with consent: %s (deletes %d)", text, w.deleted())
	}
	// A repeat: the rule is not there — already deleted, no question, no
	// DELETE (D26).
	for _, confirmed := range []bool{false, true} {
		args["confirmed"] = confirmed
		m, text, isErr = callNamed(t, r, "sg_rule_delete", args)
		if isErr || m["status"] != "already_deleted" || w.deleted() != 1 {
			t.Errorf("the repeat, confirmed=%v: %s (deletes %d)", confirmed, text, w.deleted())
		}
	}
}

// The rest of the table: a rule being deleted, one still being made, a
// failed one, a rule of another group, a group that is not there.
func TestSGRuleDelete_TheRestOfTheTable(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		w := newSGWorld()
		r, _ := sgRuleRegistry(t, w)
		w.stuck = true
		w.setRule(sgZoneGroup, sgRuleWeb, func(r *provision.SGRule) { r.State = "deleting" })
		m, text, isErr := callNamed(t, r, "sg_rule_delete", map[string]any{"security_group": sgZoneGroup, "rule_id": sgRuleWeb, "confirmed": confirmed})
		if isErr || m["status"] != "deleting" || m["already_deleting"] != true || w.deleted() != 0 {
			t.Errorf("a rule being deleted, confirmed=%v: %s", confirmed, text)
		}

		w = newSGWorld()
		r, _ = sgRuleRegistry(t, w)
		w.setRule(sgZoneGroup, sgRuleWeb, func(r *provision.SGRule) { r.State = "creating" })
		m, text, isErr = callNamed(t, r, "sg_rule_delete", map[string]any{"security_group": sgZoneGroup, "rule_id": sgRuleWeb, "confirmed": confirmed})
		if !isErr || m["reason"] != clerrors.CodeUsage || !strings.Contains(text, "creating") || w.deleted() != 0 {
			t.Errorf("a rule still being created, confirmed=%v: %s", confirmed, text)
		}

		// A rule of another group is not «already deleted»: a wrong group
		// is said, with the group the rule is in.
		w = newSGWorld()
		r, _ = sgRuleRegistry(t, w)
		m, text, isErr = callNamed(t, r, "sg_rule_delete", map[string]any{"security_group": sgZoneGroup, "rule_id": sgRuleOther, "confirmed": confirmed})
		if !isErr || m["reason"] != clerrors.CodeUsage || !strings.Contains(text, sgOtherGroup) || w.deleted() != 0 {
			t.Errorf("a rule of another group, confirmed=%v: %s", confirmed, text)
		}

		// No such rule anywhere: already deleted (D26).
		m, text, isErr = callNamed(t, r, "sg_rule_delete", map[string]any{"security_group": sgZoneGroup, "rule_id": sgRuleNone, "confirmed": confirmed})
		if isErr || m["status"] != "already_deleted" || w.deleted() != 0 {
			t.Errorf("no such rule, confirmed=%v: %s", confirmed, text)
		}

		// No such group: the call's error, not a repeat.
		m, text, isErr = callNamed(t, r, "sg_rule_delete", map[string]any{"security_group": "nope", "rule_id": sgRuleWeb, "confirmed": confirmed})
		if !isErr || m["reason"] != clerrors.CodeNotFound || w.deleted() != 0 {
			t.Errorf("no such group, confirmed=%v: %s", confirmed, text)
		}
	}
	// A failed rule is asked about with a warning.
	w := newSGWorld()
	r, _ := sgRuleRegistry(t, w)
	w.setRule(sgZoneGroup, sgRuleWeb, func(r *provision.SGRule) { r.State = "error_deleting" })
	m, text, _ := callNamed(t, r, "sg_rule_delete", map[string]any{"security_group": sgZoneGroup, "rule_id": sgRuleWeb})
	if m["status"] != "confirmation_required" || m["warning"] == nil {
		t.Errorf("a rule in error_deleting: %s, want the question with a warning", text)
	}
}

// What still lets the traffic in after the delete is named with its
// source: a person knows their address, evo does not.
func TestSGRuleDelete_NamesWhatStillAllows(t *testing.T) {
	w := newSGWorld()
	w.rules[sgZoneGroup] = append(w.rules[sgZoneGroup], provision.SGRule{ID: sgRuleOther, Direction: "ingress", EtherType: "IPv4",
		IPProtocol: "tcp", PortRange: "443:443", RemoteIPPrefix: "10.0.0.0/8", State: "created"})
	r, _ := sgRuleRegistry(t, w)
	m, text, _ := callNamed(t, r, "sg_rule_delete", map[string]any{"security_group": sgZoneGroup, "rule_id": sgRuleWeb})
	still, _ := m["still_allowed_by"].([]any)
	if len(still) != 1 {
		t.Fatalf("still_allowed_by: %s", text)
	}
	if one, _ := still[0].(map[string]any); one["id"] != sgRuleOther || one["source"] != "10.0.0.0/8" {
		t.Errorf("still_allowed_by does not name the rule and its source: %s", text)
	}
}

// The last rule that lets TCP 22 in, on the group of a deployment evo
// manages over SSH, is not deleted without the word for it: refused before
// the question. With allow_cut_ssh the preview and the question; another
// rule on 22, or no deployment of this folder in the group — no refusal.
func TestSGRuleDelete_TheLastSSHRuleOfADeploymentIsRefused(t *testing.T) {
	record := state.DeploymentRecord{ID: faultID(0x11), VMID: faultID(0x11), VMName: "web", VMIP: "203.0.113.9",
		SecurityGroupID: sgZoneGroup, SecurityGroupName: "SSH-access_ru.AZ-1", Status: "running"}
	for _, confirmed := range []bool{false, true} {
		w := newSGWorld()
		r, dir := sgRuleRegistry(t, w)
		writeRecords(t, dir, record)
		args := map[string]any{"security_group": sgZoneGroup, "rule_id": sgRuleSSH, "confirmed": confirmed}
		m, text, isErr := callNamed(t, r, "sg_rule_delete", args)
		if !isErr || m["reason"] != clerrors.CodeUsage || !strings.Contains(text, "allow_cut_ssh") || w.deleted() != 0 {
			t.Fatalf("the last SSH rule, confirmed=%v: %s (deletes %d)", confirmed, text, w.deleted())
		}
	}
	w := newSGWorld()
	r, dir := sgRuleRegistry(t, w)
	writeRecords(t, dir, record)
	m, text, _ := callNamed(t, r, "sg_rule_delete", map[string]any{"security_group": sgZoneGroup, "rule_id": sgRuleSSH, "allow_cut_ssh": true})
	if m["status"] != "confirmation_required" || m["cuts_ssh"] != true {
		t.Errorf("the last SSH rule with allow_cut_ssh: %s, want the question that says SSH is cut", text)
	}
	// Another rule lets 22 in: no refusal.
	w = newSGWorld()
	w.rules[sgZoneGroup] = append(w.rules[sgZoneGroup], provision.SGRule{ID: sgRuleOther, Direction: "ingress", EtherType: "IPv4",
		IPProtocol: "tcp", PortRange: "1:1024", RemoteIPPrefix: "10.0.0.0/8", State: "created"})
	r, dir = sgRuleRegistry(t, w)
	writeRecords(t, dir, record)
	if m, text, _ := callNamed(t, r, "sg_rule_delete", map[string]any{"security_group": sgZoneGroup, "rule_id": sgRuleSSH}); m["status"] != "confirmation_required" {
		t.Errorf("an SSH rule that is not the last: %s", text)
	}
	// No deployment of this folder in the group: no refusal.
	w = newSGWorld()
	r, _ = sgRuleRegistry(t, w)
	if m, text, _ := callNamed(t, r, "sg_rule_delete", map[string]any{"security_group": sgZoneGroup, "rule_id": sgRuleSSH}); m["status"] != "confirmation_required" {
		t.Errorf("the last SSH rule of a group with no deployment of this folder: %s", text)
	}
}

// The limit of the wait: the rule is still being deleted — said as such,
// with a read as the next step; a DELETE the platform refuses is an error.
func TestSGRuleDelete_SlowAndRefused(t *testing.T) {
	w := newSGWorld()
	w.stuck = true
	r, _ := sgRuleRegistry(t, w)
	m, text, isErr := callNamed(t, r, "sg_rule_delete", map[string]any{"security_group": sgZoneGroup, "rule_id": sgRuleWeb, "confirmed": true})
	if isErr || m["status"] != "deleting" || m["next_tool"] != "list_security_groups" || w.deleted() != 1 {
		t.Errorf("a rule that stays deleting: %s", text)
	}
	w = newSGWorld()
	w.refuse = clerrors.Wrap(clerrors.CodeAPIError, "refused", "", &provision.StatusError{Status: 422, Body: `[{"code":"zone_changes_prohibited","message":"refused"}]`})
	r, _ = sgRuleRegistry(t, w)
	m, text, isErr = callNamed(t, r, "sg_rule_delete", map[string]any{"security_group": sgZoneGroup, "rule_id": sgRuleWeb, "confirmed": true})
	if !isErr || m["reason"] != clerrors.CodeAPIError || m["next_tool"] != nil {
		t.Errorf("a DELETE the platform refuses: %s", text)
	}
}

// A rule whose source is a group lets in that group's interfaces — not the
// person, not evo. It is not «another rule that lets SSH in», and the
// preview names it by its group, apart from the rules that let addresses
// in; nor is a rule still being created («Риск», conclusion to #1490, У2).
func TestSGRuleDelete_ARuleFromAGroupIsNotAnywhere(t *testing.T) {
	record := state.DeploymentRecord{ID: faultID(0x11), VMID: faultID(0x11), VMName: "web", VMIP: "203.0.113.9",
		SecurityGroupID: sgZoneGroup, SecurityGroupName: "SSH-access_ru.AZ-1", Status: "running"}
	fromGroup := provision.SGRule{ID: sgRuleOther, Direction: "ingress", EtherType: "IPv4", IPProtocol: "tcp", PortRange: "22:22",
		RemoteSecurityGroup: &provision.SGRuleGroup{ID: sgOtherGroup, Name: "db"}, State: "created"}
	beingMade := provision.SGRule{ID: sgRuleOther, Direction: "ingress", EtherType: "IPv4", IPProtocol: "tcp", PortRange: "22:22",
		RemoteIPPrefix: "10.0.0.0/8", State: "creating"}
	for name, other := range map[string]provision.SGRule{"22 from a group": fromGroup, "22 still being created": beingMade} {
		w := newSGWorld()
		w.rules[sgZoneGroup] = append(w.rules[sgZoneGroup], other)
		r, dir := sgRuleRegistry(t, w)
		writeRecords(t, dir, record)
		m, text, isErr := callNamed(t, r, "sg_rule_delete", map[string]any{"security_group": sgZoneGroup, "rule_id": sgRuleSSH, "confirmed": true})
		if !isErr || m["reason"] != clerrors.CodeUsage || !strings.Contains(text, "allow_cut_ssh") || w.deleted() != 0 {
			t.Errorf("%s as the only other rule on 22: %s (deletes %d), want the refusal of the last SSH rule", name, text, w.deleted())
		}
	}
	// The preview: a rule from a group is named by the group, apart.
	w := newSGWorld()
	w.rules[sgZoneGroup] = append(w.rules[sgZoneGroup], provision.SGRule{ID: sgRuleOther, Direction: "ingress", EtherType: "IPv4",
		IPProtocol: "tcp", PortRange: "443:443", RemoteSecurityGroup: &provision.SGRuleGroup{ID: sgOtherGroup, Name: "db"}, State: "created"})
	r, _ := sgRuleRegistry(t, w)
	m, text, _ := callNamed(t, r, "sg_rule_delete", map[string]any{"security_group": sgZoneGroup, "rule_id": sgRuleWeb})
	if m["still_allowed_by"] != nil {
		t.Errorf("a rule from a group is listed as one that still lets addresses in: %s", text)
	}
	groups, _ := m["still_allowed_from_groups"].([]any)
	if len(groups) != 1 {
		t.Fatalf("still_allowed_from_groups: %s", text)
	}
	if one, _ := groups[0].(map[string]any); one["id"] != sgRuleOther || one["source"] != "security group db" {
		t.Errorf("the rule from a group is not named by its group: %s", text)
	}
}

// The last SSH rule the platform is deleting already: the delete under
// way is answered as every one is — there is nothing left to refuse.
func TestSGRuleDelete_TheLastSSHRuleBeingDeletedIsAlreadyDeleting(t *testing.T) {
	w := newSGWorld()
	w.stuck = true
	w.setRule(sgZoneGroup, sgRuleSSH, func(r *provision.SGRule) { r.State = "deleting" })
	r, dir := sgRuleRegistry(t, w)
	writeRecords(t, dir, state.DeploymentRecord{ID: faultID(0x11), VMID: faultID(0x11), VMName: "web",
		SecurityGroupID: sgZoneGroup, Status: "running"})
	m, text, isErr := callNamed(t, r, "sg_rule_delete", map[string]any{"security_group": sgZoneGroup, "rule_id": sgRuleSSH, "confirmed": true})
	if isErr || m["status"] != "deleting" || m["already_deleting"] != true || w.deleted() != 0 {
		t.Errorf("the last SSH rule in deleting: %s", text)
	}
}

// The rule is not in the group named, and the look for the group it is in
// could not read the rules of another group: «not there» is not known.
// The call used to answer already_deleted — a failed read turned the
// refusal «the rule is of another group» into a success (the interim
// delta audit of 1.9, FB19I-15). It answers the failure of the read.
func TestSGRuleDelete_AFailedLookForTheRuleElsewhereIsNotAlreadyDeleted(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		w := newSGWorld()
		w.unread = map[string]error{sgOtherGroup: clerrors.Wrap(clerrors.CodeAPIError, "unavailable", "", &provision.StatusError{Status: 503, Body: "unavailable"})}
		r, _ := sgRuleRegistry(t, w)
		// sgRuleOther is a rule of sgOtherGroup, whose rules cannot be read.
		m, text, isErr := callNamed(t, r, "sg_rule_delete", map[string]any{"security_group": sgZoneGroup, "rule_id": sgRuleOther, "confirmed": confirmed})
		if !isErr || m["status"] == "already_deleted" || m["reason"] != clerrors.CodeAPIError || w.deleted() != 0 {
			t.Errorf("confirmed=%v: %s (deletes %d), want the failure of the read, not already_deleted", confirmed, text, w.deleted())
		}
	}
	// Every other group read, the rule in none: already deleted, as it was.
	w := newSGWorld()
	r, _ := sgRuleRegistry(t, w)
	if m, text, isErr := callNamed(t, r, "sg_rule_delete", map[string]any{"security_group": sgZoneGroup, "rule_id": sgRuleNone, "confirmed": true}); isErr || m["status"] != "already_deleted" {
		t.Errorf("a rule no group has: %s", text)
	}
}

// TestSGRuleDelete_TargetStatusIsMarkedUntrusted verifies that sg_rule_delete
// marks target in "_untrusted" so a cloud rule state in target.status does not
// leak outside "_untrusted".
func TestSGRuleDelete_TargetStatusIsMarkedUntrusted(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	hostileState := "created\n" + cloudMark
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			w := newSGWorld()
			w.setRule(sgZoneGroup, sgRuleWeb, func(r *provision.SGRule) { r.State = hostileState })
			r, _ := sgRuleRegistry(t, w)
			m, text, _ := callNamed(t, r, "sg_rule_delete", map[string]any{
				"security_group": sgZoneGroup,
				"rule_id":        sgRuleWeb,
			})
			if m["status"] != "confirmation_required" || w.deleted() != 0 {
				t.Fatalf("want confirmation_required with no deletes, got deletes=%d: %s", w.deleted(), text)
			}
			target, _ := m["target"].(map[string]any)
			if target["status"] != hostileState {
				t.Fatalf("target.status = %v, want %q: %s", target["status"], hostileState, text)
			}
			if !strings.Contains(text, cloudMark) {
				t.Fatalf("hostile rule state did not reach answer: %s", text)
			}
			untrusted := stringList(m["_untrusted"])
			if !slices.Contains(untrusted, "target") {
				t.Errorf("_untrusted %v lacks %q\n%s", untrusted, "target", text)
			}
			if leaks := classLeaks(m); len(leaks) > 0 {
				t.Errorf("cloud state leaked outside _untrusted %v into %v\n%s", untrusted, leaks, text)
			}
		})
	}
}

// TestSGRuleDelete_PreviewMessageOmitsRawRuleUUID verifies that the unmarked
// preview message of sg_rule_delete does not embed the raw rule UUID, keeping
// the rule identifier inside the marked rule/target fields.
func TestSGRuleDelete_PreviewMessageOmitsRawRuleUUID(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	for _, tc := range []struct {
		lang    string
		wantMsg string
	}{
		{i18n.EN, "sg_rule_delete deletes the selected rule (see rule and security_group)."},
		{i18n.RU, "sg_rule_delete удаляет выбранное правило (см. rule и security_group)."},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			w := newSGWorld()
			r, _ := sgRuleRegistry(t, w)
			m, text, _ := callNamed(t, r, "sg_rule_delete", map[string]any{
				"security_group": sgZoneGroup,
				"rule_id":        sgRuleWeb,
			})
			if m["status"] != "confirmation_required" || w.deleted() != 0 {
				t.Fatalf("want confirmation_required with 0 deletes, got deletes=%d: %s", w.deleted(), text)
			}
			msg, _ := m["message"].(string)
			if msg != tc.wantMsg {
				t.Errorf("message = %q, want %q", msg, tc.wantMsg)
			}
			if strings.Contains(msg, sgRuleWeb) || strings.Contains(msg, sgZoneGroup) {
				t.Errorf("unmarked message leaked raw UUID: %q", msg)
			}
			untrusted := stringList(m["_untrusted"])
			for _, want := range []string{"rule", "target", "security_group"} {
				if !slices.Contains(untrusted, want) {
					t.Errorf("_untrusted %v lacks %q\n%s", untrusted, want, text)
				}
			}
			for _, evoField := range []string{"status", "message"} {
				if slices.Contains(untrusted, evoField) {
					t.Errorf("_untrusted %v must not mark %q\n%s", untrusted, evoField, text)
				}
			}
			ruleObj, _ := m["rule"].(map[string]any)
			targetObj, _ := m["target"].(map[string]any)
			if ruleObj["id"] != sgRuleWeb || targetObj["id"] != sgRuleWeb {
				t.Errorf("marked rule/target missing rule UUID %q: rule=%v target=%v", sgRuleWeb, ruleObj, targetObj)
			}
		})
	}
}

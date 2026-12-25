// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/sgrules"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// sgRuleGoneTimeout bounds the wait for a deleted rule to leave its group.
// How long the platform keeps a rule in "deleting" is not measured (probe
// Г-11 of the 1.9 plan): the bound is the one a transient state of another
// change is given to settle.
const sgRuleGoneTimeout = 30 * time.Second

// sgRuleGone is the state waitState reports for a rule its group lists no
// more.
const sgRuleGone = "gone"

// portGroupPreview identifies the group using the same project filter and
// the same group record the planner used to select its rules.
func portGroupPreview(message, project string, group *provision.SecurityGroup) map[string]any {
	target := map[string]any{"name": group.Name, "id": group.ID}
	preview := map[string]any{"security_group": group.Name, "target": target}
	projectText := i18n.T("unspecified", "не задан")
	if project != "" {
		preview["project_id"], preview["project_from"] = project, "request_context"
		projectText = quoteCloud(project)
	}
	zone := i18n.T("not reported", "не указана")
	zoneRef := map[string]string{}
	if id := group.AvailabilityZoneID; id != "" {
		zoneRef["id"], zone = id, quoteCloud(id)
	}
	if name := group.AvailabilityZoneName; name != "" {
		zoneRef["name"] = name
		if group.AvailabilityZoneID == "" {
			zone = quoteCloud(name)
		} else {
			zone = fmt.Sprintf("%q (%q)", name, group.AvailabilityZoneID)
		}
	}
	if len(zoneRef) != 0 {
		target["zone"] = zoneRef
	}
	preview["message"] = message + i18n.Tf(" Project (group list request): %s, zone: %s, group ID: %q.",
		" Проект (запрос списка групп): %s, зона: %s, ID группы: %q.", projectText, zone, group.ID)
	return preview
}

type portRuleChange struct {
	ID   string `json:"id"`
	Port int    `json:"port"`
}

func sgRuleStateError(groupName, state string) error {
	return clierrors.New(clierrors.CodeAPIError,
		i18n.Tf("the new rule of security group %s is in state %s after the create",
			"новое правило группы безопасности %s после создания в состоянии %s", quoteCloud(groupName), quoteCloud(state)),
		i18n.T("Check the group's rules with list_security_groups (rules=true).",
			"Проверьте правила группы через list_security_groups (rules=true)."))
}

func sgRuleMatchesExpected(r *provision.SGRule, port int, proto, cidr string) bool {
	if r == nil || r.RemoteSecurityGroup != nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(r.Direction), "ingress") {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(r.IPProtocol), proto) {
		return false
	}
	if strings.TrimSpace(r.PortRange) != fmt.Sprintf("%d:%d", port, port) {
		return false
	}
	return sgRuleSameCIDR(r.RemoteIPPrefix, cidr)
}

func sgRuleSameCIDR(got, want string) bool {
	got = strings.TrimSpace(got)
	want = strings.TrimSpace(want)
	if got == "" {
		return want == sgrules.Anywhere
	}
	if got == want {
		return true
	}
	gp, gerr := netip.ParsePrefix(got)
	wp, werr := netip.ParsePrefix(want)
	if gerr == nil && werr == nil {
		return gp.Masked() == wp.Masked()
	}
	return false
}

// confirmCreatedPortRules waits for rules returned in a non-terminal or empty
// state to reach "created" or fail, reading the same group's rules completely
// and checking both canonical ID uniqueness and rule parameters.
func (s *Registry) confirmCreatedPortRules(ctx context.Context, eng *engine.Engine, group *provision.SecurityGroup, proto, cidr string, pending []portRuleChange) (confirmed []portRuleChange, failed map[int]error, unresolved []portRuleChange, conflicted bool) {
	if len(pending) == 0 {
		return nil, nil, nil, false
	}
	idCounts := make(map[string]int, len(pending))
	for _, p := range pending {
		idCounts[strings.ToLower(strings.TrimSpace(p.ID))]++
	}
	remaining := make(map[string]portRuleChange, len(pending))
	for _, p := range pending {
		key := strings.ToLower(strings.TrimSpace(p.ID))
		if idCounts[key] > 1 {
			conflicted = true
			continue
		}
		remaining[key] = p
	}
	confirmedByID := make(map[string]portRuleChange, len(remaining))
	failedByPort := make(map[int]error)
	const doneState, waitingState = "done", "creating"
	if len(remaining) > 0 {
		_, _, _, _, _ = waitState(ctx, eng, sgRuleMadeTimeout,
			func(ctx context.Context) (string, bool, error) {
				rules, err := provision.ReadSecurityGroupRulesComplete(ctx, eng.Cloud, group.ID)
				if err != nil {
					return "", false, nil
				}
				byID := make(map[string]*provision.SGRule, len(rules))
				for _, r := range rules {
					if r != nil && r.ID != "" {
						byID[strings.ToLower(strings.TrimSpace(r.ID))] = r
					}
				}
				for key, p := range remaining {
					r, ok := byID[key]
					if !ok {
						continue
					}
					if !sgRuleMatchesExpected(r, p.Port, proto, cidr) {
						conflicted = true
						delete(remaining, key)
						continue
					}
					st := firstNonEmptyStr(strings.TrimSpace(r.State), "created")
					switch {
					case st == "created":
						confirmedByID[key] = p
						delete(remaining, key)
					case sgRuleFailed(st) || engine.DeletingState(st):
						failedByPort[p.Port] = sgRuleStateError(group.Name, st)
						delete(remaining, key)
					}
				}
				if len(remaining) == 0 {
					return doneState, true, nil
				}
				return waitingState, true, nil
			},
			func(string) string {
				return i18n.T("waiting for new security group rules to be created…", "жду создания новых правил группы безопасности…")
			},
			func(st string) (bool, error) { return st == doneState, nil })
	}

	for _, p := range pending {
		key := strings.ToLower(strings.TrimSpace(p.ID))
		if idCounts[key] > 1 {
			unresolved = append(unresolved, p)
			continue
		}
		if c, ok := confirmedByID[key]; ok {
			confirmed = append(confirmed, c)
		} else if _, isFailed := failedByPort[p.Port]; !isFailed {
			unresolved = append(unresolved, p)
		}
	}
	return confirmed, failedByPort, unresolved, conflicted
}

// A successful DELETE can leave the rule in "deleting". Confirm all IDs
// against the same complete listing, never a union of different reads.
func deletedPortRules(ctx context.Context, eng *engine.Engine, groupID string, accepted []portRuleChange) []portRuleChange {
	deleted := []portRuleChange{}
	if len(accepted) == 0 {
		return deleted
	}
	pollCtx, cancel := callCtx(ctx)
	defer cancel()
	_, err := provision.PollRead(pollCtx, httpretry.DefaultBackoff, nil, func(readCtx context.Context) (bool, error) {
		rules, err := provision.ReadSecurityGroupRulesForCleanup(readCtx, eng.Cloud, groupID, eng.Config.ProjectID)
		if err != nil {
			return false, err
		}
		deleted = deleted[:0]
		present := make(map[string]bool, len(rules))
		for _, rule := range rules {
			if rule == nil || strings.TrimSpace(rule.ID) == "" {
				return true, nil
			}
			present[strings.ToLower(strings.TrimSpace(rule.ID))] = true
		}
		for _, rule := range accepted {
			if !present[strings.ToLower(strings.TrimSpace(rule.ID))] {
				deleted = append(deleted, rule)
			}
		}
		return len(deleted) == len(accepted), nil
	})
	if pollCtx.Err() != nil || err != nil && !provision.TransientReadError(err) {
		return []portRuleChange{}
	}
	return deleted
}

// sgRuleSource is the source of a rule in words: its prefix, or the group
// it lets in — named as a group, never as «anywhere» («Риск», conclusion
// to #1490, У2: a person who reads «22 stays open to anyone» and deletes
// the other rule loses SSH); a rule that names neither lets in any address.
func sgRuleSource(r *provision.SGRule) string {
	switch {
	case r.RemoteIPPrefix != "":
		return r.RemoteIPPrefix
	case r.RemoteSecurityGroup != nil:
		return "security group " + firstNonEmptyStr(r.RemoteSecurityGroup.Name, r.RemoteSecurityGroup.ID)
	}
	return sgrules.Anywhere
}

// sgRuleFields is a rule as a preview and an answer name it.
func sgRuleFields(r *provision.SGRule) map[string]any {
	out := map[string]any{"id": r.ID, "direction": r.Direction, "protocol": r.IPProtocol, "port_range": r.PortRange,
		"source": sgRuleSource(r), "state": r.State}
	if r.Description != "" {
		out["description"] = r.Description
	}
	return out
}

// sgRuleLetsIn reports whether r is an active ingress rule that lets
// proto/port in from its own source — the rule of «a port is open»
// (sgrules.Coverage), asked of one rule.
//
// A rule whose source is a group lets in that group's interfaces, not an
// address a person or evo comes from, and a rule still being created lets
// in nothing yet: neither counts.
func sgRuleLetsIn(r *provision.SGRule, proto string, port int) bool {
	if r.RemoteSecurityGroup != nil || r.State == "creating" {
		return false
	}
	covered, _ := sgrules.Coverage([]*provision.SGRule{r}, proto, port, sgRuleSource(r))
	return covered
}

// planSGRuleDelete plans sg_rule_delete (gate.go;
// docs/internal/briefs/sg-rules.md §4): the group and its rules are read
// before the question. A group that is not there is the call's error; a
// rule no group of the project has is already deleted (D26); a rule of
// another group is a wrong call, said with the group the rule is in — not
// «already deleted». The states of the rule are the rule of every delete
// (deletePlan, D61). The preview names the rule whole, the group, and
// what stops getting through; the last rule that lets SSH in to a
// deployment of this folder is not deleted without allow_cut_ssh.
func (s *Registry) planSGRuleDelete(ctx context.Context, args map[string]any) (*Plan, error) {
	sgRef, ruleID := stringArg(args, "security_group"), stringArg(args, "rule_id")
	if sgRef == "" || ruleID == "" {
		return nil, usageErr("'security_group' and 'rule_id' (from list_security_groups with rules=true) are required",
			"нужны 'security_group' и 'rule_id' (из list_security_groups с rules=true)")
	}
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return nil, err
	}
	group, err := securityGroupByRef(ctx, eng, sgRef)
	if err != nil {
		return nil, err
	}
	rules, err := provision.ReadSecurityGroupRulesComplete(ctx, eng.Cloud, group.ID)
	if err != nil {
		return nil, err
	}
	var rule *provision.SGRule
	for _, r := range rules {
		if r != nil && r.ID == ruleID {
			rule = r
		}
	}
	if rule == nil {
		other, err := sgRuleElsewhere(ctx, eng, group.ID, ruleID)
		if err != nil {
			// «Not there» is not known while a group could not be read:
			// the failure of the read, not already_deleted.
			return nil, fmt.Errorf(i18n.T("look for rule %s in the other groups of the project: %w", "поиск правила %s в других группах проекта: %w"), ruleID, err)
		}
		if other != nil {
			return nil, clierrors.New(clierrors.CodeUsage,
				i18n.Tf("rule %s is a rule of security group %s (%s), not of %s", "правило %s принадлежит группе безопасности %s (%s), а не %s",
					ruleID, quoteCloud(other.Name), quoteCloud(other.ID), quoteCloud(group.Name)),
				i18n.T("Name the group the rule is in, or check the rule id (list_security_groups with rules=true).",
					"Назовите группу, в которой правило, или проверьте id правила (list_security_groups с rules=true)."))
		}
		return answered(s.deleteFailed("sg_rule_delete", ruleID, clierrors.New(clierrors.CodeNotFound,
			i18n.Tf("no rule %s in security group %s", "правила %s в группе безопасности %s нет", ruleID, quoteCloud(group.Name)), ""))), nil
	}
	// A rule the platform is deleting already is answered as every delete
	// under way (deletePlan): there is nothing left to refuse.
	cutsSSH := sgCutsSSH(eng.StateDir, group, rules, map[string]bool{rule.ID: true})
	if cutsSSH && !boolArg(args, allowCutSSHArg, false) {
		return nil, cutSSHRefusal(ruleID, group)
	}
	p := s.deletePlan("sg_rule_delete",
		"sg_rule_delete deletes the selected rule (see rule and security_group).",
		"sg_rule_delete удаляет выбранное правило (см. rule и security_group).",
		ruleID, func() (map[string]any, error) { return map[string]any{"state": rule.State}, nil },
		func(ctx context.Context) (string, bool) {
			if err := eng.Cloud.DeleteSecurityGroupRule(ctx, group.ID, ruleID); err != nil {
				return s.deleteFailed("sg_rule_delete", ruleID, fmt.Errorf(i18n.T("delete rule: %w", "удаление правила: %w"), err))
			}
			return s.sgRuleDeleted(ctx, eng, group, ruleID)
		})
	if p.Preview == nil {
		return p, nil
	}
	if _, warned := p.Preview["warning"]; !warned && sgRuleFailed(rule.State) {
		// A rule left in an error of its creation: whether Cloud.ru
		// deletes a rule in this state is not verified — said, as for the
		// other error states (the brief, §4: «the outcome is unknown»).
		p.Preview["warning"] = i18n.Tf("it is in %s: whether Cloud.ru deletes a rule in this state is not verified; list_security_groups with rules=true shows whether it is gone",
			"оно в состоянии %s: удалит ли Cloud.ru правило в этом состоянии — не проверено; есть ли оно ещё, показывает list_security_groups с rules=true", quoteCloud(rule.State))
	}
	// The rule was read inside the resolved group in this project.
	p.journal = journalTarget{id: rule.ID, project: eng.Config.ProjectID, parent: parentRef("security_group", group.ID)}
	p.Preview["rule"] = sgRuleFields(rule)
	p.Preview["security_group"] = map[string]any{"id": group.ID, "name": group.Name, "default": group.Default}
	use, err := sgGroupUse(ctx, eng, group)
	if err != nil {
		return nil, err
	}
	sgUseFields(p.Preview, use)
	if cutsSSH {
		p.Preview["cuts_ssh"] = true
	}
	if rule.Direction == "ingress" {
		p.Preview["cuts_access"] = i18n.Tf("after the delete %s %s from %s no longer gets to the VMs of the group, unless another rule lets it in",
			"после удаления %s %s с %s к ВМ группы не пройдёт, если это не разрешает другое правило", rule.IPProtocol, rule.PortRange, sgRuleSource(rule))
		still, fromGroups := sgStillAllowed(rules, rule)
		if len(still) > 0 {
			p.Preview["still_allowed_by"] = still
		}
		if len(fromGroups) > 0 {
			// Not «still allowed» for an address: only for the interfaces
			// of those groups.
			p.Preview["still_allowed_from_groups"] = fromGroups
		}
	}
	return p, nil
}

// allowCutSSHArg is the word of the person for deleting the last rule that
// lets SSH in: one name at every tool that deletes rules.
const allowCutSSHArg = "allow_cut_ssh"

// sgCutsSSH is the one decision of «the last SSH rule» for a tool that
// deletes rules of a group (sg_rule_delete, close_ports; D105): evo
// manages a deployment over port 22, and what address the caller comes
// from it does not know. True when a rule in going lets TCP 22 in, no rule
// that stays does, and a deployment of this folder is in the group. A rule
// the platform is deleting already lets nothing in soon: it is neither
// taken away by this call nor counted as one that stays.
func sgCutsSSH(stateDir string, group *provision.SecurityGroup, rules []*provision.SGRule, going map[string]bool) bool {
	takes := false
	for _, r := range rules {
		if r == nil || engine.DeletingState(r.State) || !sgRuleLetsIn(r, "tcp", 22) {
			continue
		}
		if !going[r.ID] {
			return false
		}
		takes = true
	}
	return takes && folderDeploymentInGroup(stateDir, group.ID)
}

// cutSSHRefusal refuses, before the question, the delete of ruleID that
// sgCutsSSH found to be the last way in over SSH.
func cutSSHRefusal(ruleID string, group *provision.SecurityGroup) error {
	return clierrors.New(clierrors.CodeUsage,
		i18n.Tf("rule %s is the last one that lets TCP 22 in to security group %s, and a deployment of this folder is in it: without it evo (deploy, logs) and the person lose SSH to the VM",
			"правило %s — последнее, которое пропускает TCP 22 в группу безопасности %s, а в ней развёртывание этой папки: без него evo (deploy, logs) и человек теряют SSH к ВМ",
			ruleID, quoteCloud(group.Name)),
		i18n.Tf("Ask the person. To delete it all the same, call again with %s=true: the preview will say that SSH is cut.",
			"Спросите человека. Чтобы всё же удалить, повторите вызов с %s=true: превью скажет, что SSH будет отрезан.", allowCutSSHArg))
}

// sgStillAllowed are the other active rules of the group that let the port
// of rule in — with their source: who still gets in is the person's to
// read. byPrefix let addresses in; fromGroups let in only the interfaces
// of their source group, and are named apart — never as «anywhere». Only
// for a rule of one tcp or udp port: a range and a rule of any protocol
// are not compared.
func sgStillAllowed(rules []*provision.SGRule, rule *provision.SGRule) (byPrefix, fromGroups []map[string]any) {
	var port int
	if _, err := fmt.Sscanf(rule.PortRange, "%d:%d", &port, new(int)); err != nil || rule.PortRange != fmt.Sprintf("%d:%d", port, port) {
		return nil, nil
	}
	if rule.IPProtocol != "tcp" && rule.IPProtocol != "udp" {
		return nil, nil
	}
	for _, r := range rules {
		if r == nil || r.ID == rule.ID {
			continue
		}
		if r.RemoteSecurityGroup != nil {
			// The same rule of «a port is open», asked without the source.
			asPrefix := *r
			asPrefix.RemoteSecurityGroup = nil
			if sgRuleLetsIn(&asPrefix, rule.IPProtocol, port) {
				fromGroups = append(fromGroups, sgRuleFields(r))
			}
			continue
		}
		if sgRuleLetsIn(r, rule.IPProtocol, port) {
			byPrefix = append(byPrefix, sgRuleFields(r))
		}
	}
	return byPrefix, fromGroups
}

// sgRuleElsewhere is the other group of the project that has the rule,
// nil when none does. A list that cannot be read — of the groups, or of
// the rules of one of them — is its error: the rule may be in the group
// that was not read, and «in no group» would be answered already_deleted.
func sgRuleElsewhere(ctx context.Context, eng *engine.Engine, notIn, ruleID string) (*provision.SecurityGroup, error) {
	groups, err := eng.Cloud.ListSecurityGroups(ctx, eng.Config.ProjectID)
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		if g == nil || g.ID == notIn {
			continue
		}
		rules, err := provision.ReadSecurityGroupRulesComplete(ctx, eng.Cloud, g.ID)
		if err != nil {
			return nil, err
		}
		for _, r := range rules {
			if r != nil && r.ID == ruleID {
				return g, nil
			}
		}
	}
	return nil, nil
}

// folderDeploymentInGroup reports whether a deployment recorded in the
// folder has its VM in the group.
func folderDeploymentInGroup(stateDir, groupID string) bool {
	if stateDir == "" {
		return false
	}
	sf, err := state.Read(state.DefaultPath(stateDir))
	if err != nil {
		return false
	}
	for _, d := range sf.Deployments {
		if d.SecurityGroupID == groupID && d.Status != "destroyed" {
			return true
		}
	}
	return false
}

// sgRuleDeleted waits for the deleted rule to leave its group and answers:
// deleted once the group lists it no more; at the limit — of the wait or
// of an MCP call — the rule is still being deleted, and the read of the
// group's rules is the next step.
func (s *Registry) sgRuleDeleted(ctx context.Context, eng *engine.Engine, group *provision.SecurityGroup, ruleID string) (string, bool) {
	last, timedOut, atLimit, reads, err := waitState(ctx, eng, sgRuleGoneTimeout,
		func(ctx context.Context) (string, bool, error) {
			rules, err := provision.ReadSecurityGroupRulesComplete(ctx, eng.Cloud, group.ID)
			if err != nil {
				return "", false, nil
			}
			for _, r := range rules {
				if r != nil && r.ID == ruleID {
					return r.State, true, nil
				}
			}
			return sgRuleGone, true, nil
		},
		func(st string) string {
			return fmt.Sprintf(i18n.T("rule %s: %s, waiting…", "правило %s: %s, жду…"), ruleID, st)
		},
		func(st string) (bool, error) {
			switch st {
			case sgRuleGone:
				return true, nil
			case "error", "error_deleting":
				return true, clierrors.New(clierrors.CodeAPIError,
					i18n.Tf("rule %s is in state %s after the delete", "правило %s после удаления в состоянии %s", ruleID, quoteCloud(st)),
					i18n.T("list_security_groups with rules=true shows it.", "Его показывает list_security_groups с rules=true."))
			}
			return false, nil
		})
	ans := map[string]any{"rule_id": ruleID, "security_group": group.Name, "security_group_id": group.ID}
	switch {
	case err != nil:
		return errAnswer(err, ans), true
	case atLimit || timedOut > 0:
		ans["status"], ans["state"] = "deleting", last
		reads.put(ans)
		ans["next"] = fmt.Sprintf("Rule %s is still being deleted. list_security_groups with rules=true shows whether it is gone.", ruleID)
		nextStep(ans, "list_security_groups", map[string]any{"rules": true})
		return toJSON(ans), false
	}
	ans["status"] = "deleted"
	return toJSON(ans), false
}

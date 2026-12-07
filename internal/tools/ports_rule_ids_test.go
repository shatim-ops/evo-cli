// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"fmt"
	"slices"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// The other group already has the ingress rule being opened. The cloud
// assigns IDs independently of port numbers.
type portsIDWorld struct {
	*sgMakeWorld
	refuseOpenRange string
	refuseDeleteID  string
	goneOnDeleteID  string
	noCreateID      bool
}

func newPortsIDWorld() *portsIDWorld {
	w := &portsIDWorld{sgMakeWorld: newSGMakeWorld()}
	w.rules[sgOtherGroup] = nil
	w.rules[sgZoneGroup] = []provision.SGRule{{
		ID: sgRuleWeb, Direction: "ingress", EtherType: "IPv4", IPProtocol: "tcp",
		PortRange: "8080:8080", RemoteIPPrefix: "10.0.0.0/8", State: "created",
	}}
	return w
}

func (w *portsIDWorld) AddSecurityGroupRule(ctx context.Context, groupID, projectID string, rule provision.SGRule) (*provision.SGRule, error) {
	if rule.PortRange == w.refuseOpenRange {
		return nil, &provision.StatusError{Status: 422, Body: "refused"}
	}
	made, err := w.sgMakeWorld.AddSecurityGroupRule(ctx, groupID, projectID, rule)
	if w.noCreateID && err == nil {
		return &provision.SGRule{}, nil
	}
	return made, err
}

func (w *portsIDWorld) DeleteSecurityGroupRule(ctx context.Context, groupID, ruleID string) error {
	if ruleID == w.refuseDeleteID {
		return &provision.StatusError{Status: 422, Body: "refused"}
	}
	if err := w.sgWorld.DeleteSecurityGroupRule(ctx, groupID, ruleID); err != nil {
		return err
	}
	if ruleID == w.goneOnDeleteID {
		// Another caller won the race after the preview listed this ID.
		return clierrors.New(clierrors.CodeNotFound, "already gone", "")
	}
	return nil
}

func (w *portsIDWorld) groupRules(t *testing.T, groupID string) []portRuleChange {
	t.Helper()
	rules, err := w.ListSecurityGroupRules(context.Background(), groupID)
	if err != nil {
		t.Fatal(err)
	}
	var pairs []portRuleChange
	for _, rule := range rules {
		var port int
		if _, err := fmt.Sscanf(rule.PortRange, "%d:", &port); err != nil {
			t.Fatal(err)
		}
		pairs = append(pairs, portRuleChange{rule.ID, port})
	}
	return pairs
}

func callPortsForIDs(t *testing.T, r *Registry, tool, wantStatus string, ports ...any) map[string]any {
	t.Helper()
	m, text, isErr := callNamed(t, r, tool, map[string]any{
		"security_group": "db", "ports": ports, "cidr": "10.0.0.0/8", "confirmed": true,
	})
	if m["status"] != wantStatus || isErr != (wantStatus == "partial" || wantStatus == "error") {
		t.Fatalf("%s: want %s, got %s (isError %t)", tool, wantStatus, text, isErr)
	}
	return m
}

func assertPortsRuleIDs(t *testing.T, answer map[string]any, field string, want ...portRuleChange) {
	t.Helper()
	rules, ok := answer[field].([]any)
	if !ok || !slices.EqualFunc(rules, want, func(v any, pair portRuleChange) bool {
		rule, ok := v.(map[string]any)
		return ok && rule["id"] == pair.ID && rule["port"] == float64(pair.Port)
	}) {
		t.Errorf("%s = %#v, want an array with %v", field, answer[field], want)
	}
	if answer["security_group_id"] != sgOtherGroup || answer["security_group"] != "db" {
		t.Errorf("answer does not identify the target group: %v", answer)
	}
	for _, key := range []string{"security_group", "security_group_id", field} {
		if !slices.Contains(marked(answer), key) {
			t.Errorf("%s missing from _untrusted: %v", key, answer)
		}
	}
}

func TestPortsRuleIDs_ChangesAndRepeats(t *testing.T) {
	w := newPortsIDWorld()
	reg, _ := sgRegistryOver(t, w)
	open := callPortsForIDs(t, reg, "open_ports", "ok", 8080, 8080, 8081)
	created := w.groupRules(t, sgOtherGroup)
	ports := []string{"8080", "8081"}
	if len(created) != 2 || created[0].Port != 8080 || created[1].Port != 8081 {
		t.Fatalf("target group after opening two ports: %v", created)
	}
	if !slices.Equal(stringList(open["opened"]), ports) {
		t.Fatalf("opened ports: %v", open)
	}
	assertPortsRuleIDs(t, open, "created_rules", created...)
	repeat := callPortsForIDs(t, reg, "open_ports", "ok", 8080, 8081)
	assertPortsRuleIDs(t, repeat, "created_rules")
	if !slices.Equal(w.groupRules(t, sgOtherGroup), created) || w.added() != 2 {
		t.Fatal("opening an already open port changed its rules")
	}

	closeAnswer := callPortsForIDs(t, reg, "close_ports", "ok", 8080, 8080, 8081)
	assertPortsRuleIDs(t, closeAnswer, "deleted_rules", created...)
	if !slices.Equal(stringList(closeAnswer["closed"]), ports) || len(w.groupRules(t, sgOtherGroup)) != 0 {
		t.Fatalf("target rule after close: %v, answer %v", w.groupRules(t, sgOtherGroup), closeAnswer)
	}
	assertPortsRuleIDs(t, callPortsForIDs(t, reg, "close_ports", "already_deleted", 8080, 8081), "deleted_rules")
	if !slices.Equal(w.groupRules(t, sgZoneGroup), []portRuleChange{{sgRuleWeb, 8080}}) || w.deleted() != 2 {
		t.Fatal("closing a port affected the matching rule of another group or sent another DELETE")
	}
}

func TestPortsRuleIDs_Partial(t *testing.T) {
	w := newPortsIDWorld()
	w.refuseOpenRange = "8081:8081"
	reg, _ := sgRegistryOver(t, w)
	open := callPortsForIDs(t, reg, "open_ports", "partial", 8080, 8081)
	created := w.groupRules(t, sgOtherGroup)
	if len(created) != 1 || created[0].Port != 8080 || !slices.Equal(stringList(open["failed"]), []string{"8081"}) {
		t.Fatalf("group has %v after partial open: %v", created, open)
	}
	assertPortsRuleIDs(t, open, "created_rules", created...)
	for _, key := range []string{"error", "failed", "failures"} {
		if !slices.Contains(marked(open), key) {
			t.Errorf("partial open_ports %s missing from _untrusted: %v", key, open)
		}
	}

	// A second exact match in the target group is refused. The port
	// alone cannot distinguish the two outcomes.
	duplicate := w.rules[sgOtherGroup][0]
	duplicate.ID = sgRuleOther
	w.rules[sgOtherGroup] = append(w.rules[sgOtherGroup], duplicate)
	w.refuseDeleteID = duplicate.ID
	closeAnswer := callPortsForIDs(t, reg, "close_ports", "partial", 8080)
	assertPortsRuleIDs(t, closeAnswer, "deleted_rules", created...)
	for _, key := range []string{"error", "failed", "failures"} {
		if !slices.Contains(marked(closeAnswer), key) {
			t.Errorf("partial close_ports %s missing from _untrusted: %v", key, closeAnswer)
		}
	}
	if !slices.Equal(w.groupRules(t, sgOtherGroup), []portRuleChange{{duplicate.ID, 8080}}) || !slices.Equal(w.groupRules(t, sgZoneGroup), []portRuleChange{{sgRuleWeb, 8080}}) {
		t.Fatal("partial close changed the refused or foreign rule")
	}
}

func TestPortsRuleIDs_TotalFailure(t *testing.T) {
	w := newPortsIDWorld()
	w.refuseOpenRange = "8081:8081"
	reg, _ := sgRegistryOver(t, w)
	open := callPortsForIDs(t, reg, "open_ports", "error", 8081)
	assertPortsRuleIDs(t, open, "created_rules")
	for _, key := range []string{"error", "failed", "failures"} {
		if !slices.Contains(marked(open), key) {
			t.Errorf("error open_ports %s missing from _untrusted: %v", key, open)
		}
	}

	w.refuseOpenRange = ""
	callPortsForIDs(t, reg, "open_ports", "ok", 8080)
	created := w.groupRules(t, sgOtherGroup)
	if len(created) != 1 {
		t.Fatal(created)
	}
	w.refuseDeleteID = created[0].ID
	closeAnswer := callPortsForIDs(t, reg, "close_ports", "error", 8080)
	assertPortsRuleIDs(t, closeAnswer, "deleted_rules")
	for _, key := range []string{"error", "failed", "failures"} {
		if !slices.Contains(marked(closeAnswer), key) {
			t.Errorf("error close_ports %s missing from _untrusted: %v", key, closeAnswer)
		}
	}
	if !slices.Equal(w.groupRules(t, sgOtherGroup), created) || !slices.Equal(w.groupRules(t, sgZoneGroup), []portRuleChange{{sgRuleWeb, 8080}}) {
		t.Fatal("failed close changed rules")
	}
}

func TestPortsRuleIDs_NoIDInCreateResponse(t *testing.T) {
	w := newPortsIDWorld()
	w.noCreateID = true
	reg, _ := sgRegistryOver(t, w)
	open := callPortsForIDs(t, reg, "open_ports", "ok", 8080)
	if len(w.groupRules(t, sgOtherGroup)) != 1 || !slices.Equal(stringList(open["opened"]), []string{"8080"}) || open["warning"] == nil {
		t.Fatalf("accepted create without an ID: %v", open)
	}
	assertPortsRuleIDs(t, open, "created_rules")
}

func TestOpenPorts_IncompleteRulesListBlocksWrites(t *testing.T) {
	w := newPortsIDWorld()
	w.unread = map[string]error{sgOtherGroup: clierrors.New(clierrors.CodeAPIError, "broken rule page", "")}
	reg, _ := sgRegistryOver(t, w)
	got, text, isErr := callNamed(t, reg, "open_ports", map[string]any{
		"security_group": "db", "ports": []any{8080}, "cidr": "10.0.0.0/8", "confirmed": true,
	})
	if !isErr || got["reason"] != clierrors.CodeAPIError || w.added() != 0 {
		t.Fatalf("broken rules list must fail closed with 0 POSTs: isErr=%v added=%d (%s)", isErr, w.added(), text)
	}
}

func TestPortsRuleIDs_GoneBeforeDelete(t *testing.T) {
	w := newPortsIDWorld()
	reg, _ := sgRegistryOver(t, w)
	callPortsForIDs(t, reg, "open_ports", "ok", 8080)
	rules := w.groupRules(t, sgOtherGroup)
	if len(rules) != 1 {
		t.Fatal(rules)
	}
	w.goneOnDeleteID = rules[0].ID
	closeAnswer := callPortsForIDs(t, reg, "close_ports", "ok", 8080)
	assertPortsRuleIDs(t, closeAnswer, "deleted_rules")
	if !slices.Equal(stringList(closeAnswer["closed"]), []string{"8080"}) {
		t.Errorf("a port gone before the DELETE should still be closed: %v", closeAnswer)
	}
	if len(w.groupRules(t, sgOtherGroup)) != 0 || !slices.Equal(w.groupRules(t, sgZoneGroup), []portRuleChange{{sgRuleWeb, 8080}}) {
		t.Fatal("expected only the foreign rule to remain")
	}
}

func TestPortsRuleIDs_StillDeleting(t *testing.T) {
	w := newPortsIDWorld()
	w.stuck = true
	reg, _ := sgRegistryOver(t, w)
	callPortsForIDs(t, reg, "open_ports", "ok", 8080)
	for range 2 {
		answer := callPortsForIDs(t, reg, "close_ports", "ok", 8080)
		assertPortsRuleIDs(t, answer, "deleted_rules")
		if answer["warning"] == nil {
			t.Errorf("no explanation of the unconfirmed deletion: %v", answer)
		}
	}
	if w.deleted() != 1 || len(w.groupRules(t, sgOtherGroup)) != 1 || w.rules[sgOtherGroup][0].State != "deleting" {
		t.Fatal("expected an accepted DELETE with its rule still present")
	}
}

func TestPortGroupPreview_OnlyReportedZoneFields(t *testing.T) {
	for _, tc := range []struct{ id, name string }{{}, {"zone-id", ""}, {"", "zone-name"}, {"zone-id", "zone-name"}} {
		group := &provision.SecurityGroup{ID: sgOtherGroup, Name: "db", AvailabilityZoneID: tc.id, AvailabilityZoneName: tc.name}
		preview := decode(t, toJSON(portGroupPreview("", "", group)))
		target, _ := preview["target"].(map[string]any)
		if target["id"] != group.ID || target["name"] != group.Name {
			t.Fatalf("unexpected target group: %v", preview)
		}
		zone, ok := target["zone"].(map[string]any)
		if _, present := target["zone"]; present != (tc.id != "" || tc.name != "") || present && !ok {
			t.Fatalf("unexpected target zone (%q, %q): %v", tc.id, tc.name, target)
		}
		for key, want := range map[string]string{"id": tc.id, "name": tc.name} {
			got, present := zone[key]
			if present != (want != "") || present && got != want {
				t.Errorf("zone (%q, %q): %s = %v, present %t", tc.id, tc.name, key, got, present)
			}
		}
		for _, key := range []string{"project_id", "project_from"} {
			if _, present := preview[key]; present {
				t.Errorf("%s present with no request project: %v", key, preview)
			}
		}
	}
}

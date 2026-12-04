// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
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

func (w *portsIDWorld) groupIDs(t *testing.T, groupID string) []string {
	t.Helper()
	rules, err := w.ListSecurityGroupRules(context.Background(), groupID)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, rule := range rules {
		ids = append(ids, rule.ID)
	}
	return ids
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

func assertPortsRuleIDs(t *testing.T, answer map[string]any, field string, want ...string) {
	t.Helper()
	ids, ok := answer[field].([]any)
	if !ok || !slices.EqualFunc(ids, want, func(id any, want string) bool { return id == want }) {
		t.Errorf("%s = %#v, want an array with %q", field, answer[field], want)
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
	created := w.groupIDs(t, sgOtherGroup)
	ports := []string{"8080", "8081"}
	if len(created) != 2 || slices.Contains(created, sgRuleWeb) || !slices.Equal(stringList(open["opened"]), ports) {
		t.Fatalf("group has %v after opening two ports: %v", created, open)
	}
	assertPortsRuleIDs(t, open, "created_rule_ids", created...)
	repeat := callPortsForIDs(t, reg, "open_ports", "ok", 8080, 8081)
	assertPortsRuleIDs(t, repeat, "created_rule_ids")
	if !slices.Equal(w.groupIDs(t, sgOtherGroup), created) || w.added() != 2 {
		t.Fatal("opening an already open port changed its rules")
	}

	closeAnswer := callPortsForIDs(t, reg, "close_ports", "ok", 8080, 8080, 8081)
	assertPortsRuleIDs(t, closeAnswer, "deleted_rule_ids", created...)
	if !slices.Equal(stringList(closeAnswer["closed"]), ports) || len(w.groupIDs(t, sgOtherGroup)) != 0 {
		t.Fatalf("target rule after close: %v, answer %v", w.groupIDs(t, sgOtherGroup), closeAnswer)
	}
	assertPortsRuleIDs(t, callPortsForIDs(t, reg, "close_ports", "already_deleted", 8080, 8081), "deleted_rule_ids")
	if !slices.Equal(w.groupIDs(t, sgZoneGroup), []string{sgRuleWeb}) || w.deleted() != 2 {
		t.Fatal("closing a port affected the matching rule of another group or sent another DELETE")
	}
}

func TestPortsRuleIDs_Partial(t *testing.T) {
	w := newPortsIDWorld()
	w.refuseOpenRange = "8081:8081"
	reg, _ := sgRegistryOver(t, w)
	open := callPortsForIDs(t, reg, "open_ports", "partial", 8080, 8081)
	created := w.groupIDs(t, sgOtherGroup)
	if len(created) != 1 || !slices.Equal(stringList(open["failed"]), []string{"8081"}) {
		t.Fatalf("group has %v after partial open: %v", created, open)
	}
	assertPortsRuleIDs(t, open, "created_rule_ids", created...)

	// A second exact match in the target group is refused. The port
	// alone cannot distinguish the two outcomes.
	duplicate := w.rules[sgOtherGroup][0]
	duplicate.ID = sgRuleOther
	w.rules[sgOtherGroup] = append(w.rules[sgOtherGroup], duplicate)
	w.refuseDeleteID = duplicate.ID
	closeAnswer := callPortsForIDs(t, reg, "close_ports", "partial", 8080)
	assertPortsRuleIDs(t, closeAnswer, "deleted_rule_ids", created...)
	if !slices.Equal(w.groupIDs(t, sgOtherGroup), []string{duplicate.ID}) || !slices.Equal(w.groupIDs(t, sgZoneGroup), []string{sgRuleWeb}) {
		t.Fatal("partial close changed the refused or foreign rule")
	}
}

func TestPortsRuleIDs_NoIDInCreateResponse(t *testing.T) {
	w := newPortsIDWorld()
	w.noCreateID = true
	reg, _ := sgRegistryOver(t, w)
	open := callPortsForIDs(t, reg, "open_ports", "ok", 8080)
	if len(w.groupIDs(t, sgOtherGroup)) != 1 || !slices.Equal(stringList(open["opened"]), []string{"8080"}) || open["warning"] == nil {
		t.Fatalf("accepted create without an ID: %v", open)
	}
	assertPortsRuleIDs(t, open, "created_rule_ids")
}

func TestPortsRuleIDs_GoneBeforeDelete(t *testing.T) {
	w := newPortsIDWorld()
	reg, _ := sgRegistryOver(t, w)
	callPortsForIDs(t, reg, "open_ports", "ok", 8080)
	ids := w.groupIDs(t, sgOtherGroup)
	if len(ids) != 1 {
		t.Fatal(ids)
	}
	w.goneOnDeleteID = ids[0]
	closeAnswer := callPortsForIDs(t, reg, "close_ports", "ok", 8080)
	assertPortsRuleIDs(t, closeAnswer, "deleted_rule_ids")
	if !slices.Equal(stringList(closeAnswer["closed"]), []string{"8080"}) {
		t.Errorf("a port gone before the DELETE should still be closed: %v", closeAnswer)
	}
	if len(w.groupIDs(t, sgOtherGroup)) != 0 || !slices.Equal(w.groupIDs(t, sgZoneGroup), []string{sgRuleWeb}) {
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
		assertPortsRuleIDs(t, answer, "deleted_rule_ids")
		if answer["warning"] == nil {
			t.Errorf("no explanation of the unconfirmed deletion: %v", answer)
		}
	}
	if w.deleted() != 1 || len(w.groupIDs(t, sgOtherGroup)) != 1 || w.rules[sgOtherGroup][0].State != "deleting" {
		t.Fatal("expected an accepted DELETE with its rule still present")
	}
}

func TestPortGroupPreview_OnlyReportedZoneFields(t *testing.T) {
	for _, tc := range []struct{ id, name string }{{}, {"zone-id", ""}, {"", "zone-name"}} {
		group := &provision.SecurityGroup{ID: sgOtherGroup, Name: "db", AvailabilityZoneID: tc.id, AvailabilityZoneName: tc.name}
		preview := portGroupPreview("", "", group)
		for key, want := range map[string]string{"zone_name": tc.name, "zone_id": tc.id, "project_id": "", "project_from": ""} {
			got, present := preview[key]
			if present != (want != "") || present && got != want {
				t.Errorf("zone (%q, %q): %s = %v, present %t", tc.id, tc.name, key, got, present)
			}
		}
	}
}

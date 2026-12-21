// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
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
	overrideCreate  func(rule provision.SGRule, made *provision.SGRule) *provision.SGRule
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
	if err == nil && w.overrideCreate != nil {
		return w.overrideCreate(rule, made), nil
	}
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
	for _, tc := range []struct {
		name  string
		id    string
		state string
	}{
		{"empty", "", ""},
		{"whitespace_only", "   ", "created"},
		{"padded", " 00000000-0000-4000-8000-000000000099 ", "created"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPortsIDWorld()
			w.overrideCreate = func(_ provision.SGRule, _ *provision.SGRule) *provision.SGRule {
				return &provision.SGRule{ID: tc.id, State: tc.state}
			}
			reg, _ := sgRegistryOver(t, w)
			open := callPortsForIDs(t, reg, "open_ports", "ok", 8080)
			if len(w.groupRules(t, sgOtherGroup)) != 1 || !slices.Equal(stringList(open["opened"]), []string{"8080"}) || open["warning"] == nil {
				t.Fatalf("accepted create with unusable ID %q: %v", tc.id, open)
			}
			assertPortsRuleIDs(t, open, "created_rules")
		})
	}
}

func TestOpenPorts_CreateResponseStates(t *testing.T) {
	t.Run("created_directly", func(t *testing.T) {
		w := newPortsIDWorld()
		w.overrideCreate = func(_ provision.SGRule, made *provision.SGRule) *provision.SGRule {
			cp := *made
			cp.State = "created"
			return &cp
		}
		reg, _ := sgRegistryOver(t, w)
		open := callPortsForIDs(t, reg, "open_ports", "ok", 8080)
		if open["warning"] != nil || !slices.Equal(stringList(open["opened"]), []string{"8080"}) {
			t.Fatalf("direct created should succeed without warning: %v", open)
		}
		assertPortsRuleIDs(t, open, "created_rules", w.groupRules(t, sgOtherGroup)...)
	})

	t.Run("error_creating_direct", func(t *testing.T) {
		w := newPortsIDWorld()
		w.overrideCreate = func(_ provision.SGRule, made *provision.SGRule) *provision.SGRule {
			cp := *made
			cp.State = "error_creating"
			return &cp
		}
		reg, _ := sgRegistryOver(t, w)
		open := callPortsForIDs(t, reg, "open_ports", "error", 8080)
		if len(stringList(open["opened"])) != 0 || !slices.Equal(stringList(open["failed"]), []string{"8080"}) {
			t.Fatalf("error_creating must fail, not mark port opened: %v", open)
		}
		assertPortsRuleIDs(t, open, "created_rules")
	})

	t.Run("error_creating_partial", func(t *testing.T) {
		w := newPortsIDWorld()
		w.overrideCreate = func(rule provision.SGRule, made *provision.SGRule) *provision.SGRule {
			cp := *made
			if rule.PortRange == "8081:8081" {
				cp.State = "error_creating"
			} else {
				cp.State = "created"
			}
			return &cp
		}
		reg, _ := sgRegistryOver(t, w)
		open := callPortsForIDs(t, reg, "open_ports", "partial", 8080, 8081)
		if !slices.Equal(stringList(open["opened"]), []string{"8080"}) || !slices.Equal(stringList(open["failed"]), []string{"8081"}) {
			t.Fatalf("expected 8080 opened and 8081 failed: %v", open)
		}
		var want []portRuleChange
		for _, r := range w.groupRules(t, sgOtherGroup) {
			if r.Port == 8080 {
				want = append(want, r)
			}
		}
		assertPortsRuleIDs(t, open, "created_rules", want...)
	})

	t.Run("creating_fails_on_confirm_read", func(t *testing.T) {
		w := newPortsIDWorld()
		w.broken = true
		reg, _ := sgRegistryOver(t, w)
		open := callPortsForIDs(t, reg, "open_ports", "error", 8080)
		if len(stringList(open["opened"])) != 0 || !slices.Equal(stringList(open["failed"]), []string{"8080"}) {
			t.Fatalf("rule turning error_creating on read must fail: %v", open)
		}
		assertPortsRuleIDs(t, open, "created_rules")
	})

	t.Run("creating_still_unfinished_warns_without_confirming_id", func(t *testing.T) {
		w := newPortsIDWorld()
		w.slow = true
		reg, _ := sgRegistryOver(t, w)
		open := callPortsForIDs(t, reg, "open_ports", "creating", 8080)
		nextArgs, _ := open["next_args"].(map[string]any)
		if open["warning"] == nil || open["next_tool"] != "list_security_groups" || nextArgs["rules"] != true || len(stringList(open["opened"])) != 0 || !slices.Equal(stringList(open["pending"]), []string{"8080"}) {
			t.Fatalf("unfinished creating rule must stay creating with next_tool and warning, not opened/ok: %v", open)
		}
		assertPortsRuleIDs(t, open, "created_rules")
	})

	t.Run("empty_state_with_id_fails_on_error_creating_read", func(t *testing.T) {
		w := newPortsIDWorld()
		w.broken = true
		w.overrideCreate = func(_ provision.SGRule, made *provision.SGRule) *provision.SGRule {
			cp := *made
			cp.State = ""
			return &cp
		}
		reg, _ := sgRegistryOver(t, w)
		open := callPortsForIDs(t, reg, "open_ports", "error", 8080)
		if len(stringList(open["opened"])) != 0 || !slices.Equal(stringList(open["failed"]), []string{"8080"}) {
			t.Fatalf("empty state with usable ID turning error_creating on read must fail: %v", open)
		}
		assertPortsRuleIDs(t, open, "created_rules")
	})

	t.Run("empty_state_with_id_confirmed_on_read", func(t *testing.T) {
		w := newPortsIDWorld()
		w.overrideCreate = func(_ provision.SGRule, made *provision.SGRule) *provision.SGRule {
			cp := *made
			cp.State = ""
			return &cp
		}
		reg, _ := sgRegistryOver(t, w)
		open := callPortsForIDs(t, reg, "open_ports", "ok", 8080)
		if open["warning"] != nil || !slices.Equal(stringList(open["opened"]), []string{"8080"}) {
			t.Fatalf("empty state with usable ID confirmed created on read should succeed: %v", open)
		}
		assertPortsRuleIDs(t, open, "created_rules", w.groupRules(t, sgOtherGroup)...)
	})
}

func TestOpenPorts_ConflictingUUIDAndMismatchedRead(t *testing.T) {
	const dupLower = "00000000-0000-4000-8000-0000000000ab"
	const dupUpper = "00000000-0000-4000-8000-0000000000AB"

	for _, state := range []string{"creating", "created"} {
		t.Run("duplicate_uuid_"+state+"_different_case", func(t *testing.T) {
			w := newPortsIDWorld()
			w.overrideCreate = func(rule provision.SGRule, made *provision.SGRule) *provision.SGRule {
				cp := *made
				cp.State = state
				if rule.PortRange == "8080:8080" {
					cp.ID = dupLower
				} else {
					cp.ID = dupUpper
				}
				return &cp
			}
			reg, _ := sgRegistryOver(t, w)
			open := callPortsForIDs(t, reg, "open_ports", "creating", 8080, 8081)
			nextArgs, _ := open["next_args"].(map[string]any)
			if open["warning"] == nil || open["next_tool"] != "list_security_groups" || nextArgs["rules"] != true || len(stringList(open["opened"])) != 0 || !slices.Equal(stringList(open["pending"]), []string{"8080", "8081"}) {
				t.Fatalf("duplicate UUID across ports must warn and stay creating with next_tool without attributing port twice: %v", open)
			}
			assertPortsRuleIDs(t, open, "created_rules")
		})
	}

	t.Run("confirm_read_mismatched_rule_params", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(r *provision.SGRule)
		}{
			{"wrong_port", func(r *provision.SGRule) { r.PortRange = "8081:8081" }},
			{"wrong_protocol", func(r *provision.SGRule) { r.IPProtocol = "udp" }},
			{"wrong_cidr", func(r *provision.SGRule) { r.RemoteIPPrefix = "192.0.2.0/24" }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := newPortsIDWorld()
				w.overrideCreate = func(_ provision.SGRule, made *provision.SGRule) *provision.SGRule {
					// Mutate the stored rule in the group so the confirm read
					// returns the same UUID with mismatched parameters.
					for i := range w.rules[sgOtherGroup] {
						if w.rules[sgOtherGroup][i].ID == made.ID {
							tc.mutate(&w.rules[sgOtherGroup][i])
							w.rules[sgOtherGroup][i].State = "created"
						}
					}
					cp := *made
					cp.State = "creating"
					return &cp
				}
				reg, _ := sgRegistryOver(t, w)
				open := callPortsForIDs(t, reg, "open_ports", "creating", 8080)
				nextArgs, _ := open["next_args"].(map[string]any)
				if open["warning"] == nil || open["next_tool"] != "list_security_groups" || nextArgs["rules"] != true || len(stringList(open["opened"])) != 0 || !slices.Equal(stringList(open["pending"]), []string{"8080"}) {
					t.Fatalf("mismatched rule on confirm read (%s) must not confirm: %v", tc.name, open)
				}
				assertPortsRuleIDs(t, open, "created_rules")
			})
		}
	})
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

func TestOpenAndClosePorts_OverlappingRulePagesBlockWritesOverHTTP(t *testing.T) {
	const sgID = "00000000-0000-4000-8000-0000000000c1"
	const ruleUUIDLower = "00000000-0000-4000-8000-0000000000ab"
	const ruleUUIDUpper = "00000000-0000-4000-8000-0000000000AB"
	scenarios := []struct {
		name  string
		pages []string
	}{
		{
			name: "partial_overlap",
			// Page 1 returns r1, page 2 repeats r1 alongside r2 with total=3:
			// offset reaches 3 with only 2 unique rules (the 3rd rule is missing).
			pages: []string{
				`{"items":[{"id":"r1","direction":"ingress","ether_type":"IPv4","ip_protocol":"tcp","port_range":"80:80","remote_ip_prefix":"10.0.0.0/8"}],"total":3,"offset":0}`,
				`{"items":[{"id":"r1","direction":"ingress","ether_type":"IPv4","ip_protocol":"tcp","port_range":"80:80","remote_ip_prefix":"10.0.0.0/8"},{"id":"r2","direction":"ingress","ether_type":"IPv4","ip_protocol":"tcp","port_range":"443:443","remote_ip_prefix":"10.0.0.0/8"}],"total":3,"offset":1}`,
			},
		},
		{
			name: "same_uuid_different_case",
			// Page 1 and page 2 return the same rule UUID in different hex case with total=2:
			// case-insensitive deduplication must reject the repeated ID as an incomplete list.
			pages: []string{
				`{"items":[{"id":"` + ruleUUIDLower + `","direction":"ingress","ether_type":"IPv4","ip_protocol":"tcp","port_range":"80:80","remote_ip_prefix":"10.0.0.0/8"}],"total":2,"offset":0}`,
				`{"items":[{"id":"` + ruleUUIDUpper + `","direction":"ingress","ether_type":"IPv4","ip_protocol":"tcp","port_range":"80:80","remote_ip_prefix":"10.0.0.0/8"}],"total":2,"offset":1}`,
			},
		},
		{
			name:  "conflicting_total_Total",
			pages: []string{`{"items":[],"total":1,"Total":0}`},
		},
		{
			name:  "conflicting_Total_total",
			pages: []string{`{"items":[],"Total":0,"total":1}`},
		},
		{
			name:  "conflicting_offset_Offset",
			pages: []string{`{"items":[],"total":0,"offset":0,"Offset":100}`},
		},
		{
			name:  "conflicting_Offset_offset",
			pages: []string{`{"items":[],"total":0,"Offset":100,"offset":0}`},
		},
	}
	for _, sc := range scenarios {
		for _, tool := range []string{"open_ports", "close_ports"} {
			t.Run(sc.name+"/"+tool, func(t *testing.T) {
				var pages, posts, deletes int
				fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
					switch {
					case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/rules"):
						posts++
						http.Error(w, "unexpected POST", http.StatusMethodNotAllowed)
					case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/rules/"):
						deletes++
						http.Error(w, "unexpected DELETE", http.StatusMethodNotAllowed)
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups":
						_, _ = io.WriteString(w, fmt.Sprintf(`{"items":[{"id":%q,"name":"app-sg","project_id":%q}],"total":1}`, sgID, dbaasProject))
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups/"+sgID+"/rules":
						idx := min(pages, len(sc.pages)-1)
						pages++
						_, _ = io.WriteString(w, sc.pages[idx])
					default:
						return false
					}
					return true
				}}
				got, raw, failed := callNamed(t, apiFakeRegistry(t, fake), tool, map[string]any{
					"security_group": sgID, "ports": []any{8080}, "cidr": "10.0.0.0/8", "confirmed": true,
				})
				if !failed || got["reason"] != clierrors.CodeAPIError || pages != len(sc.pages) || posts != 0 || deletes != 0 {
					t.Fatalf("%s/%s: failed=%v reason=%v pages=%d posts=%d deletes=%d (%s)", sc.name, tool, failed, got["reason"], pages, posts, deletes, raw)
				}
			})
		}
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

type portRuleRead struct {
	rules []*provision.SGRule
	err   error
	block bool
}

type closePortsWorld struct {
	*sgWorld
	t           *testing.T
	afterDelete []portRuleRead // repeat the final read if the rule stays visible
	reads       int
}

func (w *closePortsWorld) ListSecurityGroupRules(ctx context.Context, groupID string) ([]*provision.SGRule, error) {
	if w.deleted() == 0 {
		return w.sgWorld.ListSecurityGroupRules(ctx, groupID)
	}
	read := w.afterDelete[min(w.reads, len(w.afterDelete)-1)]
	w.reads++
	if groupID != sgOtherGroup || !httpretry.IsOnce(ctx) {
		w.t.Errorf("unexpected confirmation read: group=%s, once=%v", groupID, httpretry.IsOnce(ctx))
	}
	if read.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return read.rules, read.err
}

func TestClosePorts_ConfirmsOnlyAbsentRules(t *testing.T) {
	present := portRuleRead{rules: []*provision.SGRule{{ID: strings.ToUpper(sgRuleOther), State: "deleting"}}}
	secondOnly := portRuleRead{rules: []*provision.SGRule{{ID: sgRuleNone}}}
	unavailable := portRuleRead{err: &provision.StatusError{Status: 503}}
	gone := portRuleRead{}
	confirmed := []portRuleChange{{sgRuleOther, 5432}}
	for _, tc := range []struct {
		name        string
		afterDelete []portRuleRead
		twoRules    bool
		wantReads   int
		wantGone    []portRuleChange
	}{
		{"immediate", []portRuleRead{gone}, false, 1, confirmed},
		{"delayed", []portRuleRead{present, gone}, false, 2, confirmed},
		{"last_poll", []portRuleRead{present, present, present, present, gone}, false, 5, confirmed},
		{"still_deleting", []portRuleRead{present}, false, 5, nil},
		{"partial", []portRuleRead{present}, true, 5, []portRuleChange{{sgRuleNone, 5432}}},
		{"latest_read", []portRuleRead{present, secondOnly}, true, 5, confirmed},
		{"transient", []portRuleRead{unavailable, gone}, false, 2, confirmed},
		{"last_valid_read", []portRuleRead{secondOnly, unavailable}, true, 5, confirmed},
		{"forbidden", []portRuleRead{present, {err: &provision.StatusError{Status: 403}}}, true, 2, nil},
		{"nil_rule", []portRuleRead{present, {rules: []*provision.SGRule{nil}}}, true, 2, nil},
		{"missing_id", []portRuleRead{{rules: []*provision.SGRule{{}}}}, false, 1, nil},
	} {
		check := func(t *testing.T) {
			w := &closePortsWorld{sgWorld: newSGWorld(), t: t, afterDelete: tc.afterDelete}
			wantDeletes := []string{sgRuleOther}
			if tc.twoRules {
				second := w.rules[sgOtherGroup][0]
				second.ID = sgRuleNone
				w.rules[sgOtherGroup] = append(w.rules[sgOtherGroup], second)
				wantDeletes = append(wantDeletes, second.ID)
			}
			reg, _ := sgRegistryOver(t, w)
			start := time.Now()
			answer := callPortsForIDs(t, reg, "close_ports", "ok", 5432)
			wantWait := [...]time.Duration{0, 1, 3, 7, 15}[tc.wantReads-1] * httpretry.DefaultBackoff
			if elapsed := time.Since(start); elapsed != wantWait {
				t.Errorf("confirmation took %v, want %v", elapsed, wantWait)
			}
			assertPortsRuleIDs(t, answer, "deleted_rules", tc.wantGone...)
			if !slices.Equal(w.deletes, wantDeletes) || w.reads != tc.wantReads {
				t.Errorf("DELETEs=%v, subsequent GETs=%d, want %v and %d", w.deletes, w.reads, wantDeletes, tc.wantReads)
			}
			var wantWarning any
			if len(tc.wantGone) < len(wantDeletes) {
				wantWarning = "Some deletions are still unconfirmed. list_security_groups with rules=true shows the current rules."
			}
			if answer["warning"] != wantWarning {
				t.Errorf("unexpected deletion warning: %v", answer)
			}
		}
		t.Run(tc.name, func(t *testing.T) { synctest.Test(t, check) })
	}
}

func TestClosePorts_CallBudgetStopsConfirmation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The second read stalls after the first appears to confirm one deletion.
		present := portRuleRead{rules: []*provision.SGRule{{ID: sgRuleOther}}}
		w := &closePortsWorld{sgWorld: newSGWorld(), t: t, afterDelete: []portRuleRead{present, {block: true}}}
		second := w.rules[sgOtherGroup][0]
		second.ID = sgRuleNone
		w.rules[sgOtherGroup] = append(w.rules[sgOtherGroup], second)
		reg, _ := sgRegistryOver(t, w)
		reg.SetCallBudget(MCPCallBudget)
		end := time.Now().Add(beforeReply(MCPCallBudget))
		answer := callPortsForIDs(t, reg, "close_ports", "ok", 5432)
		assertPortsRuleIDs(t, answer, "deleted_rules")
		if answer["warning"] == nil || w.deleted() != 2 || w.reads != 2 || !time.Now().Equal(end) {
			t.Fatalf("at %v, want %v, DELETEs=%d, control GETs=%d: %v", time.Now(), end, w.deleted(), w.reads, answer)
		}
	})
}

func TestClosePorts_CancelDuringConfirmation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		present := portRuleRead{rules: []*provision.SGRule{{ID: sgRuleOther}}}
		w := &closePortsWorld{sgWorld: newSGWorld(), t: t, afterDelete: []portRuleRead{present}}
		reg, _ := sgRegistryOver(t, w)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		wait := httpretry.DefaultBackoff / 4
		time.AfterFunc(wait, cancel)
		end := time.Now().Add(wait)
		answer, text, failed := callNamedWithCtx(t, ctx, reg, "close_ports", map[string]any{
			"security_group": "db", "ports": []any{5432}, "cidr": "10.0.0.0/8", "confirmed": true,
		})
		assertPortsRuleIDs(t, answer, "deleted_rules")
		if failed || answer["warning"] == nil || w.deleted() != 1 || w.reads != 1 || !time.Now().Equal(end) {
			t.Fatalf("at %v, cancel=%v, DELETEs=%d, subsequent GETs=%d: %s", time.Now(), end, w.deleted(), w.reads, text)
		}
	})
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

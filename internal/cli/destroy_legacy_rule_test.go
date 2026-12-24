// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/sgrules"
	"github.com/shatim-ops/evo-cli/internal/state"
)

const legacyGroup = "00000000-0000-0000-0000-0000000000c1"

// Write the old wire format directly. In particular there is no created_by,
// label_vm_id, delete_error or pending_rule_scan, and the deployment's own
// security_group_id is not evidence for the missing group on a rule.
func legacyRuleWorld(t *testing.T) (parityWorld, string) {
	t.Helper()
	w, _ := withJSONWorld(t)
	path := state.DefaultPath(w.dir)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	raw := `{"version":1,"deployments":[{"id":"d","vm_id":"` + parityVM + `","vm_name":"web","status":"running",
		"project_id":"` + pvProject + `","security_group_id":"` + legacyGroup + `","opened_rules":[
		{"security_group_id":"` + legacyGroup + `","port":"80/tcp"},
		{"id":"dns","port":"53/udp"},{"port":"443/tcp"}]}]}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	return w, path
}

func TestDestroy_LegacyRulesManualCheckOnly(t *testing.T) {
	for _, surface := range []string{"CLI JSON", "stdio", "HTTP"} {
		t.Run(surface, func(t *testing.T) {
			legacyRuleWorld(t)
			answer := destroyRuleReceipt(t, surface)
			var out struct {
				Status, Hint string
				Pending      bool `json:"cleanup_pending"`
			}
			if err := json.Unmarshal([]byte(answer), &out); err != nil || out.Status != "partial" || !out.Pending ||
				!strings.Contains(out.Hint, "Cloud.ru console") || strings.Contains(out.Hint, "destroy") {
				t.Fatalf("manual check after VM deletion: %s", answer)
			}
		})
	}
}

func TestDestroy_LegacyRuleScanAfterRestart(t *testing.T) {
	for _, surface := range []string{"CLI JSON", "stdio", "HTTP"} {
		t.Run(surface, func(t *testing.T) {
			w, path := legacyRuleWorld(t)
			previous := w.rt.extra
			var page contractRT
			reads := 0
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && r.URL.Path == receiptGroupPath+"/"+legacyGroup+"/rules" {
					reads++
					return page.RoundTrip(r)
				}
				if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, receiptGroupPath) {
					t.Errorf("unexpected rule DELETE %s", r.URL.Path)
					return contractRT{status: http.StatusForbidden}.RoundTrip(r)
				}
				return previous(r)
			}
			const matches = `{"items":[
				{"id":"web","ip_protocol":"tcp","port_range":"80:80","remote_ip_prefix":"0.0.0.0/0","direction":"ingress","description":"evo: port 80 (vm ` + parityVM + `)"},
				{"id":"dns","ip_protocol":"udp","port_range":"53:53","direction":"ingress","description":"evo: port 53/udp (vm ` + parityVM + `)"},
				{"id":"tls","ip_protocol":"tcp","port_range":"443:443","direction":"ingress","description":"evo: port 443 (vm ` + parityVM + `)"}],"total":3}`
			for i, response := range []contractRT{
				{http.StatusOK, `{"items":[],"total":1}`},
				{http.StatusForbidden, `{"message":"private diagnostic"}`},
				{http.StatusOK, matches},
				{http.StatusForbidden, `{}`}, // discovery has finished, no more reads
			} {
				page, reads = response, 0
				newProcess()
				var answer string
				want := "partial"
				if i == 0 {
					answer = destroyRuleReceipt(t, surface)
				} else {
					want = "rules_pending"
					if surface == "CLI JSON" {
						answer = destroyRuleReceipt(t, surface)
					} else {
						answer = callDestroyMCP(t, surface, map[string]any{"confirmed": true})
					}
				}
				var out struct {
					Status  string
					Hint    string              `json:"hint"`
					Pending bool                `json:"cleanup_pending"`
					Rules   sgrules.CloseResult `json:"security_group_rules"`
				}
				if err := json.Unmarshal([]byte(answer), &out); err != nil || (reads > 0) != (i < 3) || !out.Pending || out.Status != want ||
					len(out.Rules.Failed) != 3 || len(out.Rules.FailedDetails) != 3 || len(out.Rules.Closed) != 0 ||
					!strings.Contains(out.Hint, "Cloud.ru console") || strings.Contains(out.Hint, "destroy") != (i < 2) ||
					strings.Contains(answer, "private diagnostic") {
					t.Fatalf("attempt %d, reads %d: %s", i, reads, answer)
				}
				sf, err := state.Read(path)
				if err != nil {
					t.Fatal(err)
				}
				d := sf.FindDeployment("d")
				if !slices.Equal(sgrules.Pending(sf), []string{"d"}) || d == nil || len(d.OpenedRules) != 3 || (d.PendingRuleScan != nil) != (i < 2) || d.ProjectID != pvProject {
					t.Fatalf("attempt %d lost pending receipts: %+v", i, d)
				}
				for j, rule := range []state.SGRule{{Port: "80/tcp", SecurityGroupID: legacyGroup}, {Port: "53/udp", ID: "dns"}, {Port: "443/tcp"}} {
					rule.DeleteError = d.OpenedRules[j].DeleteError
					detail := sgrules.FailedRule{Port: rule.Port, RuleID: rule.ID, SecurityGroupID: rule.SecurityGroupID, Reason: rule.DeleteError}
					if d.OpenedRules[j] != rule || !strings.Contains(rule.DeleteError, "Cloud.ru console") ||
						out.Rules.FailedDetails[j] != detail || out.Rules.Failed[j] != sgrules.Label(rule.Port)+": "+rule.DeleteError {
						t.Fatalf("attempt %d, receipt %+v, answer %s", i, d.OpenedRules[j], answer)
					}
				}
			}
		})
	}
}

// close_ports acts on a fresh rule list, independently of deployment state.
// Neither a broken page nor a matching row without an ID is a delete target.
func TestClosePorts_LegacyStateAndIncompleteList(t *testing.T) {
	w, path := legacyRuleWorld(t)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"items":[],"total":1}`,
		`{"items":[{"direction":"ingress","ip_protocol":"tcp","port_range":"80:80","remote_ip_prefix":"0.0.0.0/0"}],"total":1}`,
	} {
		previous := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet && r.URL.Path == receiptGroupPath+"/"+legacyGroup+"/rules" {
				return contractRT{http.StatusOK, body}.RoundTrip(r)
			}
			return previous(r)
		}
		newProcess()
		code, _, stderr := runCLI(t, "", "vpc", "close-ports", legacyGroup, "--port", "80", "--yes", "--json")
		if e, ok := errorEnvelope(stderr); code == 0 || !ok || e.Reason != "API_ERROR" {
			t.Fatalf("close-ports exit %d: %s", code, stderr)
		}
		servers := parityServers(t)
		args := map[string]any{"security_group": legacyGroup, "ports": []int{80}, "confirmed": true}
		for _, answer := range []map[string]any{
			stdioDetails(t, servers.stdio, "close_ports", args),
			httpDetails(t, servers.http, "close_ports", args),
		} {
			if answer["reason"] != "API_ERROR" {
				t.Fatalf("close_ports: %v", answer)
			}
		}
		if writes := w.rt.takeWrites(); len(writes) != 0 {
			t.Fatalf("unexpected writes: %v", writes)
		}
		if after, err := os.ReadFile(path); err != nil || !slices.Equal(before, after) {
			t.Fatalf("close_ports changed deployment state: %v", err)
		}
		w.rt.extra = previous
	}
}

func TestDestroy_LegacyRulePreview(t *testing.T) {
	w, _ := legacyRuleWorld(t)
	code, out, stderr := runCLI(t, "", "destroy", "--dry-run", "--json")
	if code != 0 {
		t.Fatalf("preview exit %d: %s", code, stderr)
	}
	details := parseDryRunPreviewDetails(t, out)
	kept := 0
	for _, item := range details["resources"].([]any) {
		resource := item.(map[string]any)
		if resource["type"] == "security_group_rule" {
			if resource["action"] != "keep" || !strings.Contains(resource["note"].(string), "Cloud.ru console") {
				t.Fatalf("unexpected action: %v", resource)
			}
			kept++
		}
	}
	targeted := callDestroyMCPExpectErr(t, "stdio", map[string]any{"vm_id": parityVM})
	if kept != 3 || strings.Count(targeted, "Cloud.ru console") != 3 || strings.Contains(targeted, "delete rule ") {
		t.Fatalf("directory kept %d, targeted preview %s", kept, targeted)
	}
	if writes := w.rt.takeWrites(); len(writes) != 0 {
		t.Fatalf("unexpected preview writes: %v", writes)
	}
}

// A legacy deployment can have no project proof other than the pending
// discovery receipt. Completing discovery must not discard that proof.
func TestDestroy_LegacyRuleScanKeepsProject(t *testing.T) {
	for _, surface := range []string{"CLI JSON", "stdio", "HTTP"} {
		t.Run(surface, func(t *testing.T) {
			w, fake := withJSONWorld(t)
			fake.vmGone = true
			path := state.DefaultPath(w.dir)
			rec := state.DeploymentRecord{ID: "d", VMID: parityVM, Status: "destroyed",
				OpenedRules: []state.SGRule{{ID: "dns", Port: "53/udp"}}}
			rec.NoteRuleScan(pvProject, nil)
			if err := state.Write(path, &state.File{Deployments: []state.DeploymentRecord{rec}}); err != nil {
				t.Fatal(err)
			}
			previous := w.rt.extra
			reads := 0
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, receiptGroupPath+"/") && strings.HasSuffix(r.URL.Path, "/rules") {
					reads++
					return contractRT{http.StatusOK, `{"items":[],"total":0}`}.RoundTrip(r)
				}
				return previous(r)
			}
			for attempt := range 2 {
				reads = 0
				newProcess()
				answer := destroyRuleReceipt(t, surface)
				var out struct {
					Status, Hint string
					Pending      bool `json:"cleanup_pending"`
				}
				want := "partial"
				if surface == "CLI JSON" {
					want = "rules_pending"
				}
				if err := json.Unmarshal([]byte(answer), &out); err != nil || !out.Pending || out.Status != want ||
					!strings.Contains(out.Hint, "Cloud.ru console") || strings.Contains(out.Hint, "destroy") || (reads > 0) != (attempt == 0) {
					t.Fatalf("attempt %d, reads %d: %s", attempt, reads, answer)
				}
				sf, err := state.Read(path)
				if err != nil {
					t.Fatal(err)
				}
				d := sf.FindDeployment(rec.ID)
				if d == nil || d.ProjectID != "" || d.CleanupProjectID != pvProject || d.PendingRuleScan != nil || len(d.OpenedRules) != 1 {
					t.Fatalf("attempt %d: %+v", attempt, d)
				}
			}
		})
	}
}

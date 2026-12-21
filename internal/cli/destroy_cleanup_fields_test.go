// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/sgrules"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// The rule remains visible after each refused DELETE, including the read
// before a second destroy decides whether the same ID still needs cleanup.
func withRefusedRule(t *testing.T) parityWorld {
	t.Helper()
	w, _ := withJSONWorld(t)
	eng, err := toolEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	rule := state.SGRule{ID: "dns-rule", SecurityGroupID: "00000000-0000-0000-0000-0000000000c1", Port: "53/udp"}
	rec := state.DeploymentRecord{ID: "deployment", VMID: parityVM, VMName: "web", ProjectID: pvProject, Status: "running",
		CreatedBy: eng.Maker(), OpenedRules: []state.SGRule{rule}}
	if err := state.Write(state.DefaultPath(w.dir), &state.File{Deployments: []state.DeploymentRecord{rec}}); err != nil {
		t.Fatal(err)
	}
	rulesPath := receiptGroupPath + "/" + rule.SecurityGroupID + "/rules"
	previous := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == rulesPath+"/"+rule.ID:
			return contractRT{http.StatusForbidden, `{"message":"rule deletion refused"}`}.RoundTrip(r)
		case r.Method == http.MethodGet && r.URL.Path == rulesPath:
			return contractRT{http.StatusOK, `{"items":[{"id":"dns-rule","direction":"ingress","ip_protocol":"udp","port_range":"53:53","state":"active"}],"total":1}`}.RoundTrip(r)
		}
		return previous(r)
	}
	return w
}

func checkFailedRuleAnswer(t *testing.T, w parityWorld, answer, status string) {
	t.Helper()
	var result struct {
		Status         string
		VMID           string   `json:"vm_id"`
		CleanupPending bool     `json:"cleanup_pending"`
		Untrusted      []string `json:"_untrusted"`
		Rules          struct {
			Failed  []string
			Details []struct {
				Port    string
				Reason  string
				RuleID  string `json:"rule_id"`
				GroupID string `json:"security_group_id"`
			} `json:"failed_details"`
		} `json:"security_group_rules"`
	}
	if err := json.Unmarshal([]byte(answer), &result); err != nil {
		t.Fatalf("expected one destroy result: %v: %s", err, answer)
	}
	for _, field := range []string{"security_group_rules", "vm_id"} {
		if !slices.Contains(result.Untrusted, field) {
			t.Errorf("%s: %s is missing from _untrusted: %s", status, field, answer)
		}
	}
	sf, err := state.Read(state.DefaultPath(w.dir))
	if err != nil {
		t.Fatal(err)
	}
	rec := sf.FindDeployment("deployment")
	if rec == nil || rec.VMID != parityVM || rec.Status != "destroyed" || len(rec.OpenedRules) != 1 {
		t.Fatalf("missing pending rule receipt: %+v", rec)
	}
	rule := rec.OpenedRules[0]
	writes := w.rt.takeWrites()
	if !strings.Contains(rule.DeleteError, "403") || !slices.Contains(writes, "DELETE compute.api.cloud.ru"+receiptGroupPath+"/"+rule.SecurityGroupID+"/rules/"+rule.ID) {
		t.Fatalf("stored rule %+v does not identify the refused DELETE in %v", rule, writes)
	}
	if result.Status != status || result.VMID != rec.VMID || !result.CleanupPending ||
		!slices.Equal(result.Rules.Failed, []string{rule.Port + ": " + rule.DeleteError}) || len(result.Rules.Details) != 1 {
		t.Errorf("expected %s with the retained rule %+v, got %s", status, rule, answer)
		return
	}
	got := result.Rules.Details[0]
	if got.Port != rule.Port || got.Reason != rule.DeleteError || got.RuleID != rule.ID || got.GroupID != rule.SecurityGroupID {
		t.Errorf("rule failure %+v differs from the retained receipt %+v", got, rule)
	}
}

func TestDestroyJSON_FailedRuleReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		args         []string
	}{
		{"directory", "partial", []string{"destroy", "--json", "--yes"}},
		{"targeted", "ok", []string{"vm", "delete", parityVM, "--json", "--yes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := withRefusedRule(t)
			exit, stdout, stderr := runCLI(t, "", tc.args...)
			if exit != 0 {
				t.Fatalf("destroy exit %d: %s%s", exit, stdout, stderr)
			}
			checkFailedRuleAnswer(t, w, stdout, tc.status)
			checkFailedRuleAnswer(t, w, destroyRuleReceipt(t, "CLI JSON"), "rules_pending")
		})
	}
}

func TestDestroyMCP_FailedRuleReceipt(t *testing.T) {
	for _, surface := range []string{"stdio", "HTTP"} {
		for _, selector := range []struct{ key, value string }{{"vm_id", parityVM}, {"name", "web"}} {
			t.Run(surface+"/"+selector.key, func(t *testing.T) {
				w := withRefusedRule(t)
				args := map[string]any{"confirmed": true, "vm_id": parityVM}
				if selector.key == "name" {
					// MCP previews by name and refuses direct confirmation by name;
					// confirmation pins target.id as vm_id.
					prevRaw := callDestroyMCPExpectErr(t, surface, map[string]any{"name": selector.value})
					var prev map[string]any
					if err := json.Unmarshal([]byte(prevRaw), &prev); err != nil {
						t.Fatalf("preview JSON: %v\n%s", err, prevRaw)
					}
					target, _ := prev["target"].(map[string]any)
					if prev["status"] != "confirmation_required" || target["id"] != parityVM {
						t.Fatalf("preview by name = %s, want confirmation_required for %s", prevRaw, parityVM)
					}
					refusedRaw := callDestroyMCPExpectErr(t, surface, map[string]any{"name": selector.value, "confirmed": true})
					var refused map[string]any
					if err := json.Unmarshal([]byte(refusedRaw), &refused); err != nil || refused["reason"] != "USAGE" {
						t.Fatalf("confirmed by name = %s, want USAGE", refusedRaw)
					}
					args["vm_id"] = target["id"]
				}
				checkFailedRuleAnswer(t, w, callDestroyMCP(t, surface, args), "ok")
				checkFailedRuleAnswer(t, w, callDestroyMCP(t, surface, map[string]any{"confirmed": true}), "rules_pending")
			})
		}
	}
}

func callDestroyMCPExpectErr(t *testing.T, surface string, args map[string]any) string {
	t.Helper()
	agent := mcp.New(toolEngine, "fixture")
	declareStateDir(agent)
	params := map[string]any{"name": "destroy", "arguments": args}
	var a roAnswer
	if surface == "HTTP" {
		h := mcp.NewHTTPHandler(agent, mcp.HTTPOptions{BearerToken: "parity-token"})
		defer h.Close()
		srv := httptest.NewServer(h)
		defer srv.Close()
		a, _ = (roServers{roHTTP: srv}).http(t, "tools/call", params)
	} else {
		a, _ = (roServers{}).stdio(t, agent, "tools/call", params)
	}
	if !a.isErr {
		t.Fatalf("destroy MCP expected error/preview, got ok: %+v", a)
	}
	return a.text
}

func TestDestroyJSON_SaveFailureKeepsRuleReceipt(t *testing.T) {
	w := withRefusedRule(t)
	path := state.DefaultPath(w.dir)
	sf, err := state.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	rule := sf.ActiveDeployment().OpenedRules[0]
	previous := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodDelete && r.URL.Path == receiptGroupPath+"/"+rule.SecurityGroupID+"/rules/"+rule.ID {
			// Block the final save after the checkpoint and rule DELETE.
			if err := os.Rename(path, path+".before"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
		}
		return previous(r)
	}
	exit, stdout, stderr := runCLI(t, "", "destroy", "--json", "--yes")
	e, ok := errorEnvelope(stderr)
	if !ok || exit == 0 || e.Reason != "CONFIG_INVALID" || e.Details["cleanup_pending"] != true {
		t.Fatalf("expected state save failure, exit %d: %s%s", exit, stdout, stderr)
	}
	marked, _ := e.Details["_untrusted"].([]any)
	if !slices.Contains(marked, any("security_group_rules")) {
		t.Errorf("rule failure is missing from _untrusted: %s", stderr)
	}
	b, err := json.Marshal(e.Details["security_group_rules"])
	if err != nil {
		t.Fatal(err)
	}
	var rules sgrules.CloseResult
	if err := json.Unmarshal(b, &rules); err != nil || len(rules.FailedDetails) != 1 {
		t.Fatalf("missing rule failure in the error envelope: %s", stderr)
	}
	got := rules.FailedDetails[0]
	if got.Port != rule.Port || got.RuleID != rule.ID || got.SecurityGroupID != rule.SecurityGroupID ||
		!strings.Contains(got.Reason, "403") || !slices.Equal(rules.Failed, []string{rule.Port + ": " + got.Reason}) {
		t.Fatalf("unexpected rule failure for %+v: %s", rule, b)
	}
}

func TestDestroyText_RepeatWarnsOfIncompleteRuleCleanup(t *testing.T) {
	for _, tc := range []struct{ lang, warning string }{
		{i18n.EN, "Warning: Resource cleanup is incomplete."},
		{i18n.RU, "Предупреждение: Уборка ресурсов не завершена."},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			withRefusedRule(t)
			t.Setenv("EVO_LANG", tc.lang)
			defer i18n.SetLang(i18n.Lang())
			i18n.SetLang(tc.lang)
			destroyRuleReceipt(t, "CLI JSON")
			code, stdout, stderr := runCLI(t, "", "destroy", "--yes")
			if code != 0 || !strings.HasSuffix(strings.TrimSpace(stderr), tc.warning) {
				t.Fatalf("repeat exit %d: want final warning %q, got %s%s", code, tc.warning, stdout, stderr)
			}
		})
	}
}

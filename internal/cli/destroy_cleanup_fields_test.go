// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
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
		VMID           string `json:"vm_id"`
		CleanupPending bool   `json:"cleanup_pending"`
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
				args := map[string]any{"confirmed": true, selector.key: selector.value}
				checkFailedRuleAnswer(t, w, callDestroyMCP(t, surface, args), "ok")
				checkFailedRuleAnswer(t, w, callDestroyMCP(t, surface, map[string]any{"confirmed": true}), "rules_pending")
			})
		}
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

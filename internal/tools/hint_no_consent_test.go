// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// readyConsentRE matches prose handing the agent ready consent (confirmed=true
// or "confirmed": true).
var readyConsentRE = regexp.MustCompile(`(?i)(\bconfirmed\s*[:=]\s*true\b|"confirmed"\s*:\s*true)`)

// hintAndNextArgsConsentLeaks checks a tool answer for ready consent where it
// must not appear:
//   - any "hint", "note", "warning", or "message" field at any depth;
//   - any "next" field carrying ready consent outside a declared continuation
//     of an already-approved operation (never on confirmation_required or planned);
//   - any "next_args" carrying confirmed=true outside a declared continuation
//     of an already-approved operation.
func hintAndNextArgsConsentLeaks(tool string, m map[string]any, callerConfirmed, allowedContinuation bool) []string {
	var leaks []string
	status, _ := m["status"].(string)
	isDeclaredContinuation := callerConfirmed && allowedContinuation && status != "confirmation_required" && status != "planned"
	var walk func(v any, path string)
	walk = func(v any, path string) {
		switch x := v.(type) {
		case map[string]any:
			for _, k := range slices.Sorted(maps.Keys(x)) {
				sub := k
				if path != "" {
					sub = path + "." + k
				}
				val := x[k]
				switch k {
				case "hint", "note", "warning", "message":
					if s, ok := val.(string); ok && readyConsentRE.MatchString(s) {
						leaks = append(leaks, sub+": "+k+" contains ready consent ("+s+")")
					}
				case "next":
					if s, ok := val.(string); ok && readyConsentRE.MatchString(s) && !isDeclaredContinuation {
						leaks = append(leaks, sub+": next contains ready consent ("+s+")")
					}
				case "next_args":
					if na, ok := val.(map[string]any); ok {
						if c, has := na["confirmed"]; has && c != false && c != nil {
							if !isDeclaredContinuation {
								leaks = append(leaks, sub+".confirmed: next_args carries ready consent")
							}
						}
					}
				}
				walk(val, sub)
			}
		case []any:
			for _, e := range x {
				walk(e, path+"[]")
			}
		}
	}
	walk(m, "")
	sort.Strings(leaks)
	return leaks
}

// cleanWorldBody answers API calls with benign values (no hostile injection
// text) so that any confirmed=true seen in hints or next_args is evo's own.
func cleanWorldBody() []byte {
	const id = "00000000-0000-4000-8000-0000000000f1"
	item := map[string]any{"id": id, "name": "web", "status": "RUNNING", "state": "running"}
	items := []any{item}
	body := map[string]any{
		"id": id, "name": "web", "status": "RUNNING", "state": "running",
		"resourceId": id, "resource_id": id, "total": 1,
	}
	for _, k := range []string{"items", "clusters", "registries", "zones", "secrets", "certificates", "containers", "data", "vms", "results", "vpcs"} {
		body[k] = items
	}
	rec := maps.Clone(item)
	rec["type"] = "a"
	body["records"] = []any{rec}
	b, _ := json.Marshal(body)
	return b
}

// TestHintAndNextArgs_NoReadyConsent verifies across every tool in the
// registry (normal, refusal, not-found and empty-args worlds, with and without
// confirmed) that hints never carry confirmed=true and next_args never carry
// ready consent outside the closed list of declared continuations.
func TestHintAndNextArgs_NoReadyConsent(t *testing.T) {
	faultToolsIsolate(t)
	first := opWaitFirstDelay
	opWaitFirstDelay = time.Millisecond
	t.Cleanup(func() { opWaitFirstDelay = first })

	body := cleanWorldBody()
	composePath := filepath.Join(t.TempDir(), "docker-compose.yml")
	if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOUDRU_AGREEMENT_ID", "00000000-0000-4000-8000-0000000000a1")

	checked := 0
	hintsSeen := 0
	for _, status := range []int{http.StatusOK, http.StatusUnprocessableEntity, http.StatusNotFound} {
		api := &oddAPI{status: status, body: body}
		cloud := provision.NewCloudRuAdapter(&http.Client{Transport: api}, "")
		cloud.SetToken("fixture-test-token")
		cloud.Backoff = 1
		r, stateDir := classWorldRegistry(t, api, cloud, "00000000-0000-4000-8000-0000000000f1", status != http.StatusOK)
		for _, tl := range r.Tools() {
			_, consent := schemaProps(tl)["confirmed"]
			calls := append([]map[string]any{{}}, requiredCalls(tl)...)
			for _, call := range calls {
				call = maps.Clone(call)
				if len(call) > 0 {
					maps.Copy(call, classWorldArgs[tl.Name])
					prepareClassWorld(t, tl.Name, stateDir, "00000000-0000-4000-8000-0000000000f1", composePath, call)
				}
				for _, confirmed := range []bool{false, true} {
					if confirmed && !consent {
						continue
					}
					args := maps.Clone(call)
					if confirmed {
						args["confirmed"] = true
					}
					text, _ := tl.Handler(t.Context(), args)
					var m map[string]any
					if json.Unmarshal([]byte(text), &m) != nil {
						continue
					}
					checked++
					if _, ok := m["hint"].(string); ok {
						hintsSeen++
					}
					allowed := nextStepKeepsConsent[tl.Name] != ""
					if leaks := hintAndNextArgsConsentLeaks(tl.Name, m, confirmed, allowed); len(leaks) > 0 {
						t.Errorf("%s (HTTP %d, confirmed=%v): %v\n%.300s", tl.Name, status, confirmed, leaks, text)
					}
				}
			}
		}
	}
	if checked < 500 || hintsSeen < 50 {
		t.Fatalf("invariant coverage too small: checked=%d, hintsSeen=%d", checked, hintsSeen)
	}
}

// TestHintAndNextArgs_NoReadyConsent_CatchesMutants proves the invariant
// rejects synthetic bad answers (mutants) carrying confirmed=true in hint,
// nested refusals, confirmation_required preview message, or next_args.
func TestHintAndNextArgs_NoReadyConsent_CatchesMutants(t *testing.T) {
	mutants := []struct {
		name            string
		tool            string
		answer          map[string]any
		callerConfirmed bool
		allowedCont     bool
		wantLeak        bool
	}{
		{
			name:     "hint with confirmed=true",
			tool:     "vpc_create",
			answer:   map[string]any{"status": "error", "reason": "USAGE", "hint": "Retry with confirmed=true"},
			wantLeak: true,
		},
		{
			name:     "hint with JSON confirmed: true",
			tool:     "disk_delete",
			answer:   map[string]any{"status": "error", "hint": `Pass "confirmed": true to delete`},
			wantLeak: true,
		},
		{
			name: "nested refusal hint with confirmed=true",
			tool: "vm_resize",
			answer: map[string]any{
				"status":   "error",
				"refusals": []any{map[string]any{"reason": "USAGE", "hint": "Call again with confirmed = true"}},
			},
			wantLeak: true,
		},
		{
			name:            "next_args with confirmed=true on non-continuation tool",
			tool:            "vpc_create",
			answer:          map[string]any{"status": "waiting", "next_tool": "vpc_create", "next_args": map[string]any{"name": "v", "confirmed": true}},
			callerConfirmed: true,
			allowedCont:     false,
			wantLeak:        true,
		},
		{
			name:            "next_args with confirmed=true on unconfirmed call even for continuation tool",
			tool:            "deploy",
			answer:          map[string]any{"status": "confirmation_required", "next_tool": "deploy", "next_args": map[string]any{"confirmed": true}},
			callerConfirmed: false,
			allowedCont:     true,
			wantLeak:        true,
		},
		{
			name:     "confirmation_required preview message with confirmed=true",
			tool:     "destroy",
			answer:   map[string]any{"status": "confirmation_required", "message": "Get the user's approval, then call again with confirmed=true."},
			wantLeak: true,
		},
		{
			name:     "planned stack_plan next and message with confirmed=true",
			tool:     "stack_plan",
			answer:   map[string]any{"status": "planned", "next": "Show steps and cost, then call stack_apply with confirmed=true.", "message": "Show steps and cost, then call stack_apply with confirmed=true."},
			wantLeak: true,
		},
		{
			name:     "deploy_plan next with confirmed=true",
			tool:     "deploy_plan",
			answer:   map[string]any{"cost": map[string]any{}, "next": "On explicit approval, call deploy_apply with this plan_id and confirmed=true."},
			wantLeak: true,
		},
		{
			name:     "k8s_plan note with confirmed=true",
			tool:     "k8s_plan",
			answer:   map[string]any{"note": "Read-only plan. Call k8s_create with confirmed=true."},
			wantLeak: true,
		},
		{
			name:            "compose_changed_since_consent warning with confirmed=true even after callerConfirmed",
			tool:            "deploy",
			answer:          map[string]any{"status": "confirmation_required", "warning": "Compose changed; ask again and call deploy with confirmed=true."},
			callerConfirmed: true,
			allowedCont:     true,
			wantLeak:        true,
		},
		{
			name:     "clean hint and read-only next_args",
			tool:     "vpc_delete",
			answer:   map[string]any{"status": "deleting", "hint": "Check vpc_operation for status.", "next_tool": "vpc_operation", "next_args": map[string]any{"operation_id": "op-1"}},
			wantLeak: false,
		},
		{
			name:            "declared continuation after caller confirmed",
			tool:            "deploy",
			answer:          map[string]any{"status": "deploying", "next": "Call deploy again with next_args (confirmed=true).", "next_tool": "deploy", "next_args": map[string]any{"compose_hash": "abc", "confirmed": true}},
			callerConfirmed: true,
			allowedCont:     true,
			wantLeak:        false,
		},
		{
			name:            "declared continuation deploy_apply after caller confirmed",
			tool:            "deploy_apply",
			answer:          map[string]any{"status": "creating", "next": "Call deploy_apply again with next_args (confirmed=true, vm_id).", "next_tool": "deploy_apply", "next_args": map[string]any{"plan_id": "p-1", "vm_id": "vm-1", "confirmed": true}},
			callerConfirmed: true,
			allowedCont:     true,
			wantLeak:        false,
		},
	}
	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			leaks := hintAndNextArgsConsentLeaks(tc.tool, tc.answer, tc.callerConfirmed, tc.allowedCont)
			if got := len(leaks) > 0; got != tc.wantLeak {
				t.Errorf("leaks=%v (got %v, want %v)", leaks, got, tc.wantLeak)
			}
		})
	}
}

// TestRetryByID_NoConfirmedTrueInMessage verifies that repeating an
// everySendIsAChange tool with an open interrupted receipt (the retryByID path)
// never returns confirmed=true in message in either EN or RU, and localizes
// the message cleanly.
func TestRetryByID_NoConfirmedTrueInMessage(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
	w := (&restoreWorld{never: true, lost: true}).stateIn(t)
	r := boundRestore(t, w)

	args := map[string]any{"backup_id": brBackup, "name": "restored", "confirmed": true}
	if out, text, _ := callNamed(t, r, "backup_restore", args); out["reason"] == nil || w.restores != 1 {
		t.Fatalf("first request was not interrupted after a write: %s", text)
	}
	if records := intent.Pending(intent.Dir(w.dir)); len(records) != 1 || !records[0].Sent {
		t.Fatalf("expected one open interrupted receipt, got %+v", records)
	}

	for _, tc := range []struct {
		lang       string
		wantSubstr string
		forbid     string
	}{
		{lang: i18n.EN, wantSubstr: "ask the person", forbid: "Предыдущий запрос"},
		{lang: i18n.RU, wantSubstr: "спросите человека", forbid: "The earlier request"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			out, text, _ := callNamed(t, r, "backup_restore", args)
			if out["status"] != "confirmation_required" {
				t.Fatalf("expected confirmation_required, got: %s", text)
			}
			interrupted, _ := out["interrupted"].(map[string]any)
			if stringArg(interrupted, "retry_confirmation") == "" || stringArg(interrupted, "read_tool") == "" {
				t.Fatalf("expected interrupted.retry_confirmation and read_tool, got: %s", text)
			}
			msg, _ := out["message"].(string)
			if readyConsentRE.MatchString(msg) {
				t.Errorf("retryByID (%s) message leaks ready consent: %q", tc.lang, msg)
			}
			if leaks := hintAndNextArgsConsentLeaks("backup_restore", out, true, false); len(leaks) > 0 {
				t.Errorf("retryByID (%s) leaks ready consent: %v\n%s", tc.lang, leaks, text)
			}
			if !strings.Contains(msg, tc.wantSubstr) {
				t.Errorf("retryByID (%s) message %q missing expected %q", tc.lang, msg, tc.wantSubstr)
			}
			if strings.Contains(msg, tc.forbid) {
				t.Errorf("retryByID (%s) message %q contains wrong-language text %q", tc.lang, msg, tc.forbid)
			}
		})
	}
}

// TestPlanTools_NoReadyConsentBeforeApproval verifies that stack_plan (in
// status "planned"), deploy_plan, and k8s_plan preserve plan/cost presentation
// and explicit approval guidance while never placing confirmed=true into next,
// note, warning, or message.
func TestPlanTools_NoReadyConsentBeforeApproval(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)

			// stack_plan (normal and --read-only)
			stackHome(t)
			mf := map[string]any{"name": "s1", "s3": []any{map[string]any{"bucket": "my-bucket", "key": "k", "content": "c"}}}
			for _, readOnly := range []bool{false, true} {
				r := raRegistry(t, &raAPI{}, raCloud{subnets: raSubnets()}, raS3)
				if readOnly {
					r.SetReadOnly()
				}
				m, text, isErr := callNamed(t, r, "stack_plan", map[string]any{"manifest": mf})
				if isErr || m["status"] != "planned" || m["cost"] == nil {
					t.Fatalf("stack_plan (readOnly=%v): %s", readOnly, text)
				}
				if leaks := hintAndNextArgsConsentLeaks("stack_plan", m, false, false); len(leaks) > 0 {
					t.Errorf("stack_plan (readOnly=%v) leaks ready consent: %v\n%s", readOnly, leaks, text)
				}
			}

			// deploy_plan (normal and --read-only)
			for _, readOnly := range []bool{false, true} {
				r, _ := planRegistry(t, config.Config{ImageID: "img-u"})
				if readOnly {
					r.SetReadOnly()
				}
				m, text, isErr := callNamed(t, r, "deploy_plan", map[string]any{"name": "web", "zone": "ru.az-2"})
				if isErr || m["cost"] == nil {
					t.Fatalf("deploy_plan (readOnly=%v): %s", readOnly, text)
				}
				if leaks := hintAndNextArgsConsentLeaks("deploy_plan", m, false, false); len(leaks) > 0 {
					t.Errorf("deploy_plan (readOnly=%v) leaks ready consent: %v\n%s", readOnly, leaks, text)
				}
			}

			// k8s_plan
			r := raRegistry(t, &raAPI{}, raCloud{subnets: raSubnets()}, nil)
			m, text, isErr := callNamed(t, r, "k8s_plan", map[string]any{"zone": "ru.AZ-1", "cluster_sa_id": raClusterSA})
			if isErr || m["note"] == nil {
				t.Fatalf("k8s_plan: %s", text)
			}
			if leaks := hintAndNextArgsConsentLeaks("k8s_plan", m, false, false); len(leaks) > 0 {
				t.Errorf("k8s_plan leaks ready consent: %v\n%s", leaks, text)
			}
		})
	}
}

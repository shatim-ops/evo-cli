// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// QA-1 (QA 20.10): `evo --json --yes pg delete A --id B` удалял B —
// флаг --id побеждал позиционный <cluster-id>. У pg get и pg delete флага
// --id больше нет: это другое имя того же аргумента.
func TestPgTree_NoIDFlagBesidePositional(t *testing.T) {
	const a, b = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"
	for _, verb := range []string{"get", "delete"} {
		_, errOut, code := execCLI(t, "--json", "--yes", "pg", verb, a, "--id", b)
		if code != clerrors.ExitGeneral || !strings.Contains(errOut, "--id") {
			t.Errorf("pg %s A --id B: exit %d, %s", verb, code, errOut)
		}
		out, _, _ := execCLI(t, "pg", verb, "--help")
		if strings.Contains(out, "--id ") {
			t.Errorf("pg %s --help shows --id:\n%s", verb, out)
		}
	}
}

func TestPGDeleteFailed_D6_D13_D14_D35_D43_D92(t *testing.T) {
	const refusal = `{"message":"service with \"FAILED\" status may be delete only with force flag","unrelated":"untrusted-suffix"}`
	for _, scenario := range []struct {
		name, body, outcome string
		status              int
	}{
		{"refusal", refusal, "error", 500},
		{"generic", `{"message":"internal server error"}`, "unknown", 500},
		{"wrong status", refusal, "unknown", 502},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			world, _ := withJSONWorld(t)
			t.Setenv("EVO_NO_UPDATE_CHECK", "1")
			fallback := world.rt.extra
			world.rt.extra = func(request *http.Request) (*http.Response, error) {
				const cluster = `{"id":"` + parityVM + `","project_id":"` + pvProject + `","name":"test-pg","status":"FAILED"}`
				if request.URL.Host == "postgresql.api.cloud.ru" && request.URL.Path == "/v1/clusters" && request.Method == http.MethodGet {
					return httpFault(200, `{"clusters":[`+cluster+`]}`)(request)
				}
				if request.URL.Host == "postgresql.api.cloud.ru" && request.URL.Path == "/v1/clusters/"+parityVM {
					if request.Method == http.MethodDelete {
						return httpFault(scenario.status, scenario.body)(request)
					}
					return httpFault(200, cluster)(request)
				}
				return fallback(request)
			}
			defer i18n.SetLang(i18n.Lang())
			i18n.SetLang(i18n.RU)
			code, _, stderr := runCLI(t, "", "pg", "delete", parityVM, "--dry-run", "--json")
			if writes := world.rt.takeWrites(); code != 0 || len(writes) != 0 {
				t.Fatalf("D35 preview: exit %d, writes %v: %s", code, writes, stderr)
			}
			code, _, stderr = runCLI(t, "", "pg", "delete", parityVM, "--yes", "--json")
			envelope, ok := errorEnvelope(stderr)
			if !ok || code != 5 || envelope.Code != 5 || envelope.Reason != "API_ERROR" {
				t.Fatalf("D13 D14 delete: exit %d: %s", code, stderr)
			}
			code, stdout, stderr := runCLI(t, "", "history", "--json")
			var journal struct{ Lines []history.Line }
			if code != 0 || json.Unmarshal([]byte(stdout), &journal) != nil || len(journal.Lines) != 1 || journal.Lines[0].Tool != "pg_delete" || journal.Lines[0].Reason != "API_ERROR" || journal.Lines[0].Outcome != scenario.outcome {
				t.Fatalf("D43 D92 history: exit %d: %s%s", code, stdout, stderr)
			}
			unknown := scenario.outcome == "unknown"
			for _, args := range [][]string{{"pg", "list", "--json"}, {"doctor", "--json"}} {
				code, stdout, stderr = runCLI(t, "", args...)
				text := stdout + stderr
				if code != 0 || (!unknown && (strings.Contains(text, "the cloud did not answer") || strings.Contains(text, "pg_delete"))) || (args[0] == "doctor" && strings.Contains(text, "pending operation") != unknown) {
					t.Fatalf("D92 %s: exit %d: %s", args, code, text)
				}
			}
			if unknown {
				return
			}
			code, _, stderr = runCLI(t, "", "pg", "delete", parityVM, "--yes")
			if code != 5 || !strings.Contains(stderr, "консоли Cloud.ru") || !strings.Contains(stderr, "поддержку") {
				t.Fatalf("D6 human: exit %d: %s", code, stderr)
			}
			i18n.SetLang(i18n.EN)
			servers := newROServers(t)
			answer, _ := servers.stdio(t, servers.plain, "tools/call", map[string]any{"name": "pg_delete", "arguments": map[string]any{"cluster_id": parityVM, "confirmed": true}})
			fields := parseObject(answer.text)
			if _, leaked := fields["_api_refused"]; leaked {
				t.Fatalf("D14 internal refusal marker in MCP response: %s", answer.text)
			}
			if !answer.isErr || fields["reason"] != envelope.Reason || fields["hint"] != envelope.Hint || !strings.Contains(envelope.Hint, "Cloud.ru console") || !strings.Contains(envelope.Hint, "support") || strings.Contains(answer.text, "_api_") || strings.Contains(answer.text, "untrusted-suffix") {
				t.Fatalf("D6 D13 D14 machine answers: CLI %+v, MCP %s", envelope, answer.text)
			}
		})
	}
}

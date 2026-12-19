// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
)

// Keep line boundaries and ignore the padding that aligns table cells.
func historyTableText(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i, line := range lines {
		lines[i] = strings.Join(strings.Fields(line), " ")
	}
	return strings.Join(lines, "\n")
}

// vm history shows Compute Tasks via the registered command's generic tree view.
func TestVMHistoryRender(t *testing.T) {
	const first = "00000000-0000-4000-8000-000000000002"
	const second = "00000000-0000-4000-8000-000000000001"
	const started = "2026-09-20T10:00:00Z"
	const changed = "2026-09-20T10:02:00Z"
	task := func(id, action, extra string) string {
		return fmt.Sprintf(`{"entity_type":"vm","entity_id":%q,"id":%q,"name":%q,"status":"complete","created_time":%q%s}`, parityVM, id, action, started, extra)
	}
	complete := task(first, "Start VM", `,"modified_time":"`+changed+`"`)
	projected := []any{
		map[string]any{"id": first, "action": "Start VM", "state": "complete", "created_time": started, "modified_time": changed},
		map[string]any{"id": second, "action": "Stop VM", "state": "complete", "created_time": started},
	}
	for _, tc := range []struct {
		name        string
		items       []string
		count, code int
	}{
		{"two tasks", []string{complete, task(second, "Stop VM", "")}, 2, 0},
		{"empty", nil, 0, 0},
		{"incomplete task", []string{complete, task(second, "", "")}, 1, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world, _ := withJSONWorld(t)
			body := fmt.Sprintf(`{"items":[%s],"total":%d}`, strings.Join(tc.items, ","), len(tc.items))
			world.rt.extra = func(r *http.Request) (*http.Response, error) {
				q := r.URL.Query()
				if r.Method != http.MethodGet || r.URL.Host != "compute.api.cloud.ru" || r.URL.Path != "/api/v1/tasks" ||
					q.Get("entity_id") != parityVM || q.Get("entity_type") != "vm" || q.Get("project_id") != pvProject {
					t.Fatalf("unexpected request %s %s", r.Method, r.URL)
				}
				return contractRT{status: 200, body: body}.RoundTrip(r)
			}
			reply := callStdioTool(t, "vm_history", map[string]any{"vm_id": parityVM})
			machine := parseObject(reply.text)
			if reply.rpcErr != "" || reply.isErr != (tc.code != 0) || !reflect.DeepEqual(machine["tasks"], projected[:tc.count]) {
				t.Fatalf("stdio: rpc=%q isError=%t answer=%s", reply.rpcErr, reply.isErr, reply.text)
			}
			var firstJSON string
			for _, loc := range []struct {
				lang, fields, countLbl, partialLbl, sourceLbl, tasksRow, tasksHead, no, yes, warn, columns, invalid string
			}{
				{
					lang: "en", fields: "FIELD VALUE", countLbl: "Count", partialLbl: "Partial", sourceLbl: "Source",
					tasksRow: "Tasks none", tasksHead: "TASKS:", no: "false", yes: "true",
					warn:    "Warning: partial result — showing verified tasks only (1); the full history could not be verified.",
					columns: "ID STATE ACTION CREATED_TIME MODIFIED_TIME",
					invalid: "Error: Compute Tasks returned an incomplete, unrelated or repeated task.",
				},
				{
					lang: "ru", fields: "ПОЛЕ ЗНАЧЕНИЕ", countLbl: "Записей", partialLbl: "Неполная выборка", sourceLbl: "Источник",
					tasksRow: "Задачи нет", tasksHead: "ЗАДАЧИ:", no: "нет", yes: "да",
					warn:    "Предупреждение: неполная выборка — показаны только проверенные записи (1); полную историю не удалось проверить.",
					columns: "ID Состояние Действие Создана Изменена",
					invalid: "Ошибка: Compute вернул неполную, постороннюю или повторную запись задачи.",
				},
			} {
				t.Run(loc.lang, func(t *testing.T) {
					defer i18n.SetLang(i18n.Lang())
					t.Setenv("EVO_LANG", loc.lang)
					i18n.SetLang(loc.lang)
					partialVal := loc.no
					if tc.code != 0 {
						partialVal = loc.yes
					}
					want := fmt.Sprintf("%s\n%s %d\n%s %s\n%s Compute Tasks\n", loc.fields, loc.countLbl, tc.count, loc.partialLbl, partialVal, loc.sourceLbl)
					switch {
					case tc.count == 0:
						want += loc.tasksRow
					case tc.code != 0:
						want += "\n" + loc.warn + "\n\n" + loc.tasksHead + "\n" + loc.columns + "\n" + first + " complete Start VM " + started + " " + changed
					default:
						want += "\n" + loc.tasksHead + "\n" + loc.columns + "\n" + first + " complete Start VM " + started + " " + changed + "\n" + second + " complete Stop VM " + started
					}
					wantErr := ""
					if tc.code != 0 {
						wantErr = loc.invalid + "\n"
					}
					var prior string
					for n := 0; n < 2; n++ {
						newProcess()
						code, out, stderr := runCLI(t, "", "vm", "history", parityVM)
						if code != tc.code || historyTableText(out) != want || stderr != wantErr || (n > 0 && prior != out) {
							t.Fatalf("D6 run %d: exit=%d stdout=%q want=%q stderr=%q wantErr=%q", n, code, historyTableText(out), want, stderr, wantErr)
						}
						if loc.lang == "ru" {
							for _, enLabel := range []string{"TASKS:", "count", "partial", "source"} {
								if strings.Contains(out, enLabel) {
									t.Fatalf("D6 ru output kept English label %q:\n%s", enLabel, out)
								}
							}
						}
						prior = out
					}
					code, out, stderr := runCLI(t, "", "vm", "history", parityVM, "--json")
					answer := parseObject(out)
					wire := out + stderr
					var gotUntrusted any
					if tc.code != 0 {
						envelope, ok := errorEnvelope(stderr)
						if !ok || out != "" || envelope.Code != tc.code || envelope.Reason != "API_ERROR" {
							t.Fatal(wire)
						}
						answer = envelope.Details
						if !slices.Contains(envelope.Untrusted, "message") {
							t.Fatalf("CLI JSON error._untrusted %v missing \"message\": %s", envelope.Untrusted, wire)
						}
						combined := make([]any, 0, len(envelope.Untrusted)+1)
						for _, u := range envelope.Untrusted {
							if u == "message" {
								combined = append(combined, "error")
							} else {
								combined = append(combined, u)
							}
						}
						if du, _ := answer["_untrusted"].([]any); len(du) > 0 {
							combined = append(combined, du...)
						}
						gotUntrusted = combined
					} else {
						if stderr != "" {
							t.Fatal(stderr)
						}
						gotUntrusted = answer["_untrusted"]
					}
					if code != tc.code || answer["count"] != float64(tc.count) || answer["source"] != "Compute Tasks" || answer["partial"] != (tc.code != 0) || !reflect.DeepEqual(answer["tasks"], projected[:tc.count]) {
						t.Fatalf("exit=%d JSON=%s", code, wire)
					}
					if tc.code != 0 && !reflect.DeepEqual(machine["_untrusted"], []any{"error", "tasks"}) {
						t.Fatalf("stdio _untrusted %v, want [error tasks] (%s)", machine["_untrusted"], reply.text)
					}
					if !reflect.DeepEqual(gotUntrusted, machine["_untrusted"]) || (tc.code == 0 && !reflect.DeepEqual(answer, machine)) {
						t.Fatalf("CLI JSON %s differs from stdio %s", wire, reply.text)
					}
					if firstJSON != "" && wire != firstJSON {
						t.Fatalf("JSON changed with locale: %s", wire)
					}
					firstJSON = wire
				})
			}
		})
	}
}

// The root history command renders the local journal, including check results.
func TestHistoryJournalRender(t *testing.T) {
	t.Chdir(t.TempDir())
	reg := newRegistry()
	const checked = `{
        "since":"day",
        "lines":[{"name":"chosen","target":"ignored","tool":"vm_start","project_id":"project","zone":"zone","surface":"cli","intent_id":"call"}],
        "live":[{"target":"fallback","check":"vm_get","check_result":"read_failed"}],
        "checked":{"read":1,"would_close":1,"not_checked":{"a":1,"b":2}},
        "would_close":[{"tool":"vm_delete","resource_id":"gone"}],"check_note":"check-note",
        "live_truncated":true,"truncated":true,"retired_through":"2026-09","skipped":4,"hidden_without_project":5,"note":"end-note"
    }`
	for _, tc := range []struct {
		name, body string
		en, ru     []string
	}{
		{"empty", `{"since":"day","lines":[],"live":[]}`,
			[]string{"Since: day", "No changes in this period.", "Live: nothing"},
			[]string{"С: day", "Изменений за этот период нет.", "Живое: ничего"}},
		{"unchecked", `{"live":[{"tool":"vm_start","target":"target-only","check":"custom_read"}]}`,
			[]string{"Check with", "vm_start target-only custom_read"},
			[]string{"Проверить", "vm_start target-only custom_read"}},
		{"checked", checked,
			[]string{
				"Since: day", "vm_start chosen project zone cli call", "Read by id", "fallback evo vm get read_failed",
				"Checked: 1 read by id, 0 confirmed deleted, 1 not seen by this key, 3 not read.", "vm_delete gone", "check-note",
				"Only the last live lines", "Only the last lines", "Lines of 2026-09", "4 lines of the journal",
				"5 calls with no project", "end-note",
			},
			[]string{
				"С: day", "vm_start chosen project zone cli call", "Чтение по id", "fallback evo vm get read_failed",
				"Проверено: прочитано по id 1, подтверждено удалений 0, этот ключ не видит 1, не прочитано 3.", "vm_delete gone", "check-note",
				"Показаны только последние живые строки", "Показаны только последние строки", "Строки за 2026-09",
				"Строк журнала не в форме evo, пропущено: 4", "Вызовов без проекта, не показанных на этом сервере: 5", "end-note",
			}},
	} {
		for _, lang := range []string{i18n.EN, i18n.RU} {
			t.Run(tc.name+"/"+lang, func(t *testing.T) {
				defer i18n.SetLang(i18n.Lang())
				i18n.SetLang(lang)
				var b bytes.Buffer
				if err := renderHistory(output.NewWithWriter(&b, output.ModeText, false), &b, reg, tc.body); err != nil {
					t.Fatal(err)
				}
				want := tc.en
				if lang == i18n.RU {
					want = tc.ru
				}
				rest := historyTableText(b.String())
				for _, s := range want {
					_, after, ok := strings.Cut(rest, s)
					if !ok {
						t.Fatalf("missing or misplaced %q in:\n%s", s, b.String())
					}
					rest = after
				}
				if strings.Contains(b.String(), "ignored") {
					t.Fatal("both name and target shown")
				}
			})
		}
	}
	var b bytes.Buffer
	if err := renderHistory(output.NewWithWriter(&b, output.ModeText, false), &b, reg, "{"); err == nil || b.Len() != 0 {
		t.Fatalf("invalid journal: err=%v output=%q", err, b.String())
	}
}

// D6/D13/D14: late page failures (HTTP 403 or corrupt 2nd page) must preserve
// verified rows in human CLI with a localized warning, non-zero exit code,
// sanitized cloud cells, parity with CLI --json and MCP, and zero canary leaks.
func TestD6_D13_D14_VMHistoryPartialAndCanaries(t *testing.T) {
	const (
		first       = "00000000-0000-4000-8000-000000000011"
		second      = "00000000-0000-4000-8000-000000000012"
		started     = "2026-09-20T10:00:00Z"
		dirtyAction = "\x1b[31mStart\x1b[0m VM"
		userID      = "canary-user-id-9876"
		userEmail   = "canary-user@example.invalid"
		entityName  = "canary-entity-name-4321"
		errCanary   = "canary-error-body-5678"
	)
	cleanAction := output.SanitizeCell(dirtyAction)
	canaries := []string{userID, userEmail, entityName, errCanary}

	for _, tc := range []struct {
		scenario   string
		wantCode   int
		wantReason string
	}{
		{"late_403", 2, "AUTH_FAILED"},
		{"corrupt_second_page", 5, "API_ERROR"},
	} {
		scenario := tc.scenario
		t.Run(scenario, func(t *testing.T) {
			world, _ := withJSONWorld(t)
			world.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet || r.URL.Host != "compute.api.cloud.ru" || r.URL.Path != "/api/v1/tasks" {
					t.Fatalf("unexpected request %s %s", r.Method, r.URL)
				}
				switch r.URL.Query().Get("offset") {
				case "", "0":
					b, err := json.Marshal(map[string]any{
						"items": []map[string]any{{
							"entity_type":  "vm",
							"entity_id":    parityVM,
							"id":           first,
							"name":         dirtyAction,
							"status":       "complete",
							"created_time": started,
							"user_id":      userID,
							"user_email":   userEmail,
							"entity_name":  entityName,
						}},
						"total":  2,
						"offset": 0,
						"limit":  1,
					})
					if err != nil {
						t.Fatal(err)
					}
					return contractRT{status: 200, body: string(b)}.RoundTrip(r)
				case "1":
					if scenario == "late_403" {
						return contractRT{status: 403, body: fmt.Sprintf(`{"message":%q,"user_email":%q}`, errCanary, userEmail)}.RoundTrip(r)
					}
					b, err := json.Marshal(map[string]any{
						"items": []map[string]any{{
							"entity_type":  "vm",
							"entity_id":    parityVM,
							"id":           second,
							"name":         "",
							"status":       "complete",
							"created_time": started,
							"user_id":      userID,
							"user_email":   userEmail,
							"entity_name":  entityName,
						}},
						"total":  2,
						"offset": 1,
						"limit":  1,
					})
					if err != nil {
						t.Fatal(err)
					}
					return contractRT{status: 200, body: string(b)}.RoundTrip(r)
				default:
					t.Fatalf("unexpected offset %q", r.URL.Query().Get("offset"))
					return nil, nil
				}
			}

			mcpReply := callStdioTool(t, "vm_history", map[string]any{"vm_id": parityVM})
			mcpObj := parseObject(mcpReply.text)
			if mcpReply.rpcErr != "" || !mcpReply.isErr || mcpObj["partial"] != true || mcpObj["count"] != float64(1) {
				t.Fatalf("D13/D14 MCP %s: rpc=%q isErr=%t body=%s", scenario, mcpReply.rpcErr, mcpReply.isErr, mcpReply.text)
			}
			for _, c := range canaries {
				if strings.Contains(mcpReply.text, c) {
					t.Fatalf("D14 MCP %s leaked canary %q: %s", scenario, c, mcpReply.text)
				}
			}
			wantTasks := []any{
				map[string]any{"id": first, "action": dirtyAction, "state": "complete", "created_time": started},
			}
			if !reflect.DeepEqual(mcpObj["tasks"], wantTasks) {
				t.Fatalf("D13/D14 MCP tasks=%#v, want %#v", mcpObj["tasks"], wantTasks)
			}

			var firstJSON string
			for _, loc := range []struct {
				lang, warn, tasksHead, countLine, partialLine, errLine string
			}{
				{
					lang:        "en",
					warn:        "Warning: partial result — showing verified tasks only (1); the full history could not be verified.",
					tasksHead:   "TASKS:",
					countLine:   "Count 1",
					partialLine: "Partial true",
					errLine: map[string]string{
						"late_403":            "Error: Could not read the Compute Tasks page.",
						"corrupt_second_page": "Error: Compute Tasks returned an incomplete, unrelated or repeated task.",
					}[scenario],
				},
				{
					lang:        "ru",
					warn:        "Предупреждение: неполная выборка — показаны только проверенные записи (1); полную историю не удалось проверить.",
					tasksHead:   "ЗАДАЧИ:",
					countLine:   "Записей 1",
					partialLine: "Неполная выборка да",
					errLine: map[string]string{
						"late_403":            "Ошибка: Не удалось прочитать страницу задач Compute.",
						"corrupt_second_page": "Ошибка: Compute вернул неполную, постороннюю или повторную запись задачи.",
					}[scenario],
				},
			} {
				t.Run(loc.lang, func(t *testing.T) {
					defer i18n.SetLang(i18n.Lang())
					t.Setenv("EVO_LANG", loc.lang)
					i18n.SetLang(loc.lang)

					newProcess()
					code, out, stderr := runCLI(t, "", "vm", "history", parityVM)
					if code != tc.wantCode {
						t.Fatalf("D6/D13/D14 human %s/%s: exit=%d, want %d; stdout=%q stderr=%q", scenario, loc.lang, code, tc.wantCode, out, stderr)
					}
					norm := historyTableText(out)
					for _, must := range []string{loc.countLine, loc.partialLine, loc.warn, loc.tasksHead, first + " complete " + cleanAction + " " + started} {
						if !strings.Contains(norm, must) {
							t.Fatalf("D6/D13/D14 human %s/%s missing %q in stdout:\n%s", scenario, loc.lang, must, out)
						}
					}
					if strings.Contains(out, "later pages") || strings.Contains(out, "последующие страницы") {
						t.Fatalf("D6 human %s/%s unexpectedly claimed later pages:\n%s", scenario, loc.lang, out)
					}
					if strings.Contains(out, "\x1b") || strings.Contains(stderr, "\x1b") {
						t.Fatalf("D6/D14 human %s/%s kept raw ANSI escape: stdout=%q stderr=%q", scenario, loc.lang, out, stderr)
					}
					if strings.Contains(out, second) || !strings.Contains(stderr, loc.errLine) {
						t.Fatalf("D6/D13/D14 human %s/%s unexpected rows or error: stdout=%q stderr=%q", scenario, loc.lang, out, stderr)
					}
					if loc.lang == "ru" {
						for _, enLabel := range []string{"TASKS:", "count", "partial", "source"} {
							if strings.Contains(out, enLabel) {
								t.Fatalf("D6 human ru %s kept English label %q:\n%s", scenario, enLabel, out)
							}
						}
					}
					for _, c := range canaries {
						if strings.Contains(out+stderr, c) {
							t.Fatalf("D14 human %s/%s leaked canary %q: stdout=%q stderr=%q", scenario, loc.lang, c, out, stderr)
						}
					}

					newProcess()
					jCode, jOut, jErr := runCLI(t, "", "vm", "history", parityVM, "--json")
					env, ok := errorEnvelope(jErr)
					if jCode != tc.wantCode || jOut != "" || !ok || env.Code != tc.wantCode || env.Reason != tc.wantReason {
						t.Fatalf("D13/D14 json %s/%s: exit=%d stdout=%q stderr=%q", scenario, loc.lang, jCode, jOut, jErr)
					}
					if env.Details["partial"] != true || env.Details["count"] != float64(1) || !reflect.DeepEqual(env.Details["tasks"], mcpObj["tasks"]) {
						t.Fatalf("D13/D14 json/MCP mismatch %s/%s: json=%#v mcp=%#v", scenario, loc.lang, env.Details, mcpObj)
					}
					for _, c := range canaries {
						if strings.Contains(jOut+jErr, c) {
							t.Fatalf("D14 json %s/%s leaked canary %q: %s", scenario, loc.lang, c, jOut+jErr)
						}
					}
					wire := jOut + jErr
					if scenario == "late_403" {
						// Normalize per-request random X-Request-Id while preserving full byte comparison.
						if idx := strings.Index(wire, " (X-Request-Id "); idx >= 0 {
							if end := strings.Index(wire[idx:], ")"); end >= 0 {
								wire = wire[:idx] + wire[idx+end+1:]
							}
						}
					}
					if firstJSON != "" && wire != firstJSON {
						t.Fatalf("D6 json %s changed with locale:\n%s\nvs\n%s", scenario, wire, firstJSON)
					}
					firstJSON = wire
				})
			}
		})
	}
}

// D6: modified_time column must appear whenever any displayed row has it,
// regardless of whether it appears in the first or a later row.
func TestD6_VMHistoryModifiedTimeOrder(t *testing.T) {
	const (
		first   = "00000000-0000-4000-8000-000000000021"
		second  = "00000000-0000-4000-8000-000000000022"
		started = "2026-09-20T10:00:00Z"
		changed = "2026-09-20T10:05:00Z"
	)
	withMod := fmt.Sprintf(`{"entity_type":"vm","entity_id":%q,"id":%q,"name":"Start VM","status":"complete","created_time":%q,"modified_time":%q}`, parityVM, first, started, changed)
	withoutMod := fmt.Sprintf(`{"entity_type":"vm","entity_id":%q,"id":%q,"name":"Stop VM","status":"complete","created_time":%q}`, parityVM, second, started)

	for _, tc := range []struct {
		name  string
		items []string
	}{
		{"modified in first row", []string{withMod, withoutMod}},
		{"modified in second row", []string{withoutMod, withMod}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world, _ := withJSONWorld(t)
			body := fmt.Sprintf(`{"items":[%s],"total":2}`, strings.Join(tc.items, ","))
			world.rt.extra = func(r *http.Request) (*http.Response, error) {
				return contractRT{status: 200, body: body}.RoundTrip(r)
			}
			for _, loc := range []struct{ lang, modHeader string }{
				{"en", "MODIFIED_TIME"},
				{"ru", "Изменена"},
			} {
				t.Run(loc.lang, func(t *testing.T) {
					defer i18n.SetLang(i18n.Lang())
					t.Setenv("EVO_LANG", loc.lang)
					i18n.SetLang(loc.lang)
					newProcess()
					code, out, stderr := runCLI(t, "", "vm", "history", parityVM)
					if code != 0 || stderr != "" {
						t.Fatalf("D6 %s/%s: exit=%d stderr=%q", tc.name, loc.lang, code, stderr)
					}
					norm := historyTableText(out)
					if !strings.Contains(norm, loc.modHeader) || !strings.Contains(norm, changed) {
						t.Fatalf("D6 %s/%s missing modified_time header/value:\n%s", tc.name, loc.lang, out)
					}
				})
			}
		})
	}

	// Generic autoColumns must also discover optional keys introduced in later rows.
	cols := autoColumns([]any{
		map[string]any{"id": second, "state": "complete", "action": "Stop VM", "created_time": started},
		map[string]any{"id": first, "state": "complete", "action": "Start VM", "created_time": started, "modified_time": changed},
	})
	found := false
	for _, c := range cols {
		if c == "modified_time" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("autoColumns dropped modified_time present only in row 2: %v", cols)
	}
}

func TestVMHistoryRender_VisibleActionWidth(t *testing.T) {
	for _, tc := range []struct{ action, want string }{
		{"\x1b]0;pwn\x07resize_after_osc_bel_long_action_name_over_forty_runes_here", "resize_after_osc_bel_long_action_name_o…"},
		{"\x1b]8;;https://evil\x1b\\link_action_over_forty_runes_1234567890123456789", "link_action_over_forty_runes_1234567890…"},
		{"длинное_\x1b]0;текст\x07действие_с_кириллицей_и_дополнительным_текстом", "длинное_действие_с_кириллицей_и_дополни…"},
		{"start_vm_truncated_esc_\x1b[3", "start_vm_truncated_esc_"},
		{"bare_esc_at_end_\x1b", "bare_esc_at_end_"},
		{"action\x1b]0;unfinished", "action"},
	} {
		body, err := json.Marshal(vmHistoryAnswer{Count: 1, Tasks: []vmHistoryTask{{
			ID: "task", State: "done", Action: tc.action, CreatedTime: "now",
		}}})
		if err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		if err := renderVMHistory(output.NewWithWriter(&b, output.ModePlain, false), &b, string(body)); err != nil {
			t.Fatal(err)
		}
		if want := "\ntask done " + tc.want + " now"; !strings.HasSuffix(historyTableText(b.String()), want) {
			t.Errorf("action %q: want row %q, got %q", tc.action, want, b.String())
		}
	}
}

// D6/D14: long cloud cells (>40 runes) in vm history must truncate to 40 runes
// in human CLI tables (both complete and partial) while preserving ANSI/control
// sanitization and full untruncated values in CLI --json and MCP.
func TestD6_VMHistoryCellWidthTruncation(t *testing.T) {
	const (
		first   = "00000000-0000-4000-8000-000000000031"
		second  = "00000000-0000-4000-8000-000000000032"
		started = "2026-09-20T10:00:00Z"
	)
	longState := "state_" + strings.Repeat("s", 42)         // 48 runes
	longAction := "\x1b[31m" + strings.Repeat("A", 43)      // 48 runes with ANSI escape
	wantState := output.SanitizeCell(cell(longState, 40))   // 40 runes ending with "…"
	wantAction := output.SanitizeCell(cell(longAction, 40)) // 40 runes ending with "…"
	if utf8.RuneCountInString(wantState) != 40 || !strings.HasSuffix(wantState, "…") {
		t.Fatalf("unexpected truncated state %q", wantState)
	}
	if utf8.RuneCountInString(wantAction) != 40 || !strings.HasSuffix(wantAction, "…") {
		t.Fatalf("unexpected truncated action %q", wantAction)
	}
	fullSanitizedAction := output.SanitizeCell(longAction)

	for _, tc := range []struct {
		name     string
		partial  bool
		wantCode int
	}{
		{"complete", false, 0},
		{"partial", true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world, _ := withJSONWorld(t)
			world.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet || r.URL.Host != "compute.api.cloud.ru" || r.URL.Path != "/api/v1/tasks" {
					t.Fatalf("unexpected request %s %s", r.Method, r.URL)
				}
				switch r.URL.Query().Get("offset") {
				case "", "0":
					total := 2
					if tc.partial {
						total = 3
					}
					b, err := json.Marshal(map[string]any{
						"items": []map[string]any{
							{
								"entity_type":  "vm",
								"entity_id":    parityVM,
								"id":           first,
								"name":         longAction,
								"status":       longState,
								"created_time": started,
							},
							{
								"entity_type":  "vm",
								"entity_id":    parityVM,
								"id":           second,
								"name":         "Stop VM",
								"status":       "complete",
								"created_time": started,
							},
						},
						"total":  total,
						"offset": 0,
						"limit":  2,
					})
					if err != nil {
						t.Fatal(err)
					}
					return contractRT{status: 200, body: string(b)}.RoundTrip(r)
				case "2":
					if !tc.partial {
						t.Fatalf("unexpected second page for complete scenario")
					}
					return contractRT{status: 403, body: `{"message":"denied"}`}.RoundTrip(r)
				default:
					t.Fatalf("unexpected offset %q", r.URL.Query().Get("offset"))
					return nil, nil
				}
			}

			wantTasks := []any{
				map[string]any{"id": first, "action": longAction, "state": longState, "created_time": started},
				map[string]any{"id": second, "action": "Stop VM", "state": "complete", "created_time": started},
			}

			mcpReply := callStdioTool(t, "vm_history", map[string]any{"vm_id": parityVM})
			mcpObj := parseObject(mcpReply.text)
			if mcpReply.rpcErr != "" || mcpReply.isErr != tc.partial || mcpObj["partial"] != tc.partial || !reflect.DeepEqual(mcpObj["tasks"], wantTasks) {
				t.Fatalf("MCP %s: rpc=%q isErr=%t body=%s", tc.name, mcpReply.rpcErr, mcpReply.isErr, mcpReply.text)
			}

			for _, loc := range []struct{ lang, warn string }{
				{"en", "Warning: partial result — showing verified tasks only (2); the full history could not be verified."},
				{"ru", "Предупреждение: неполная выборка — показаны только проверенные записи (2); полную историю не удалось проверить."},
			} {
				t.Run(loc.lang, func(t *testing.T) {
					defer i18n.SetLang(i18n.Lang())
					t.Setenv("EVO_LANG", loc.lang)
					i18n.SetLang(loc.lang)

					newProcess()
					code, out, stderr := runCLI(t, "", "vm", "history", parityVM)
					if code != tc.wantCode {
						t.Fatalf("human %s/%s: exit=%d want=%d stdout=%q stderr=%q", tc.name, loc.lang, code, tc.wantCode, out, stderr)
					}
					if strings.Contains(out, "\x1b") || strings.Contains(stderr, "\x1b") {
						t.Fatalf("human %s/%s kept raw ANSI escape: stdout=%q stderr=%q", tc.name, loc.lang, out, stderr)
					}
					if strings.Contains(out, longState) || strings.Contains(out, fullSanitizedAction) {
						t.Fatalf("human %s/%s failed to truncate >40-rune cell:\n%s", tc.name, loc.lang, out)
					}
					norm := historyTableText(out)
					wantLongRow := first + " " + wantState + " " + wantAction + " " + started
					wantShortRow := second + " complete Stop VM " + started
					if !strings.Contains(norm, wantLongRow) || !strings.Contains(norm, wantShortRow) {
						t.Fatalf("human %s/%s missing expected rows:\nwant long:  %q\nwant short: %q\ngot:\n%s", tc.name, loc.lang, wantLongRow, wantShortRow, out)
					}
					if tc.partial && !strings.Contains(norm, loc.warn) {
						t.Fatalf("human %s/%s missing partial warning %q:\n%s", tc.name, loc.lang, loc.warn, out)
					}

					newProcess()
					jCode, jOut, jErr := runCLI(t, "", "vm", "history", parityVM, "--json")
					var answer map[string]any
					if tc.partial {
						env, ok := errorEnvelope(jErr)
						if jCode != tc.wantCode || jOut != "" || !ok || env.Code != tc.wantCode {
							t.Fatalf("json %s/%s: exit=%d stdout=%q stderr=%q", tc.name, loc.lang, jCode, jOut, jErr)
						}
						answer = env.Details
					} else {
						if jCode != 0 || jErr != "" {
							t.Fatalf("json %s/%s: exit=%d stdout=%q stderr=%q", tc.name, loc.lang, jCode, jOut, jErr)
						}
						answer = parseObject(jOut)
					}
					if !reflect.DeepEqual(answer["tasks"], wantTasks) {
						t.Fatalf("json %s/%s truncated or altered tasks:\ngot:  %#v\nwant: %#v", tc.name, loc.lang, answer["tasks"], wantTasks)
					}
				})
			}
		})
	}
}

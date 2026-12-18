// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

func TestPgBackupIdentity_D6_D13_D14_D35(t *testing.T) {
	const backup = "backup-42"
	const path = "/v1/clusters/" + parityVM + "/backups"
	modes := []string{"json ru", "json en", "mcp", "human ru", "human en"}

	t.Run("valid_uuid_operation_id", func(t *testing.T) {
		const op = "00000000-0000-4000-8000-000000000042"
		var machineAnswer map[string]any
		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				w := withParityWorld(t)
				t.Setenv("EVO_NO_UPDATE_CHECK", "1")
				lang := i18n.EN
				if strings.HasSuffix(mode, "ru") {
					lang = i18n.RU
				}
				t.Setenv("EVO_LANG", lang)
				defer i18n.SetLang(i18n.Lang())
				i18n.SetLang(lang)
				posted := false
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "postgresql.api.cloud.ru" && r.URL.Path == path {
						if r.Method == http.MethodPost {
							posted = true
							return httpFault(200, `{"id":`+strconv.Quote(op)+`,"resource_id":"`+parityVM+`"}`)(r)
						}
						if posted {
							return httpFault(200, `{"backups":[{"id":"`+backup+`","name":"nightly","status":"BACKUP_STATUS_STARTED"}]}`)(r)
						}
						return httpFault(200, `{"backups":[]}`)(r)
					}
					return nil, nil
				}
				var fields map[string]any
				if mode == "mcp" {
					s := newROServers(t)
					args := map[string]any{"cluster_id": parityVM, "name": "nightly"}
					params := map[string]any{"name": "pg_backup_create", "arguments": args}
					preview, _ := s.stdio(t, s.plain, "tools/call", params)
					if writes := w.rt.takeWrites(); parseObject(preview.text)["status"] != "confirmation_required" || len(writes) != 0 {
						t.Fatalf("D35 MCP preview: writes %v, %s", writes, preview.text)
					}
					args["confirmed"] = true
					answer, _ := s.stdio(t, s.plain, "tools/call", params)
					if answer.isErr {
						t.Fatal(answer.text)
					}
					fields = parseObject(answer.text)
				} else {
					args := []string{"pg", "backup-create", parityVM, "nightly"}
					code, stdout, stderr := runCLI(t, "", append(args, "--dry-run", "--json")...)
					if writes := w.rt.takeWrites(); code != 0 || len(writes) != 0 || !strings.Contains(stdout, "confirmation_required") {
						t.Fatalf("D35 CLI preview: exit %d, writes %v, %s%s", code, writes, stdout, stderr)
					}
					args = append(args, "--yes")
					if strings.HasPrefix(mode, "json") {
						args = append(args, "--json")
					}
					code, stdout, stderr = runCLI(t, "", args...)
					if code != 0 {
						t.Fatalf("CLI exit %d: %s%s", code, stdout, stderr)
					}
					if strings.HasPrefix(mode, "json") {
						fields = parseObject(stdout)
					} else {
						note := "poll pg_operation(operation_id)"
						if lang == i18n.RU {
							note = "evo pg operation " + strconv.Quote(op)
						}
						if !strings.Contains(stdout, note) || !strings.Contains(stdout, backup) || !strings.Contains(stdout, op) {
							t.Fatalf("D6 human output: %s", stdout)
						}
					}
				}
				if writes := w.rt.takeWrites(); !slices.Equal(writes, []string{"POST postgresql.api.cloud.ru" + path}) {
					t.Fatalf("D35 confirmed create: %v", writes)
				}
				if !strings.HasPrefix(mode, "human") {
					if fields["backup_id"] != backup || fields["operation_id"] != op || fields["next_tool"] != "pg_operation" {
						t.Fatalf("D13 D14 IDs: %v", fields)
					}
					nextArgs, _ := fields["next_args"].(map[string]any)
					if nextArgs["operation_id"] != op {
						t.Fatalf("next_args: %v", fields)
					}
					if fields["resource_status"] != "BACKUP_STATUS_STARTED" {
						t.Fatalf("resource_status: %v", fields)
					}
					marked, _ := fields["_untrusted"].([]any)
					for _, field := range []string{"backup_id", "operation_id", "resource_status"} {
						if !slices.Contains(marked, any(field)) {
							t.Fatalf("_untrusted %v is missing %s", marked, field)
						}
					}
					if machineAnswer == nil {
						machineAnswer = fields
					} else if !reflect.DeepEqual(fields, machineAnswer) {
						t.Fatalf("D13 D14 machine answers differ: %v / %v", fields, machineAnswer)
					}
				}
				code, stdout, stderr := runCLI(t, "", "history", "--json")
				var journal struct{ Lines []history.Line }
				if code != 0 || json.Unmarshal([]byte(stdout), &journal) != nil || len(journal.Lines) != 1 {
					t.Fatalf("history: exit %d, %s%s", code, stdout, stderr)
				}
				line := journal.Lines[0]
				if line.Tool != "pg_backup_create" || line.ResourceID != backup || line.OperationID != op || line.Outcome != history.Created {
					t.Fatalf("backup history: %+v", line)
				}
			})
		}
	})

	t.Run("control_char_operation_id", func(t *testing.T) {
		const op = "op-42\nsecond line"
		var machineAnswer map[string]any
		reg := tools.New(nil)
		pgBackupsTool, ok := reg.Lookup("pg_backups")
		if !ok {
			t.Fatal("missing pg_backups tool")
		}
		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				w := withParityWorld(t)
				t.Setenv("EVO_NO_UPDATE_CHECK", "1")
				lang := i18n.EN
				if strings.HasSuffix(mode, "ru") {
					lang = i18n.RU
				}
				t.Setenv("EVO_LANG", lang)
				defer i18n.SetLang(i18n.Lang())
				i18n.SetLang(lang)
				posted := false
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "postgresql.api.cloud.ru" && r.URL.Path == path {
						if r.Method == http.MethodPost {
							posted = true
							return httpFault(200, `{"id":`+strconv.Quote(op)+`,"resource_id":"`+parityVM+`"}`)(r)
						}
						if posted {
							return httpFault(200, `{"backups":[{"id":"`+backup+`","name":"nightly","status":"BACKUP_STATUS_STARTED"}]}`)(r)
						}
						return httpFault(200, `{"backups":[]}`)(r)
					}
					return nil, nil
				}
				var fields map[string]any
				var rawOutput string
				var mcpServer roServers
				if mode == "mcp" {
					mcpServer = newROServers(t)
					args := map[string]any{"cluster_id": parityVM, "name": "nightly"}
					params := map[string]any{"name": "pg_backup_create", "arguments": args}
					preview, _ := mcpServer.stdio(t, mcpServer.plain, "tools/call", params)
					if writes := w.rt.takeWrites(); parseObject(preview.text)["status"] != "confirmation_required" || len(writes) != 0 {
						t.Fatalf("D35 MCP preview: writes %v, %s", writes, preview.text)
					}
					args["confirmed"] = true
					answer, _ := mcpServer.stdio(t, mcpServer.plain, "tools/call", params)
					if answer.isErr {
						t.Fatal(answer.text)
					}
					rawOutput = answer.text
					fields = parseObject(answer.text)
				} else {
					args := []string{"pg", "backup-create", parityVM, "nightly"}
					code, stdout, stderr := runCLI(t, "", append(args, "--dry-run", "--json")...)
					if writes := w.rt.takeWrites(); code != 0 || len(writes) != 0 || !strings.Contains(stdout, "confirmation_required") {
						t.Fatalf("D35 CLI preview: exit %d, writes %v, %s%s", code, writes, stdout, stderr)
					}
					args = append(args, "--yes")
					if strings.HasPrefix(mode, "json") {
						args = append(args, "--json")
					}
					code, stdout, stderr = runCLI(t, "", args...)
					if code != 0 {
						t.Fatalf("CLI exit %d: %s%s", code, stdout, stderr)
					}
					rawOutput = stdout
					if strings.HasPrefix(mode, "json") {
						fields = parseObject(stdout)
					} else {
						note := "Poll pg_backups cluster_id=" + parityVM
						if lang == i18n.RU {
							note = "Статус — pg_backups cluster_id=" + parityVM
						}
						if !strings.Contains(stdout, note) || !strings.Contains(stdout, backup) || !strings.Contains(stdout, "pg_backups") {
							t.Fatalf("D6 human output: %s", stdout)
						}
					}
				}
				for _, leaked := range []string{op, "op-42", "second line"} {
					if strings.Contains(rawOutput, leaked) {
						t.Fatalf("raw invalid operation_id leaked into %s output: %s", mode, rawOutput)
					}
				}
				if writes := w.rt.takeWrites(); !slices.Equal(writes, []string{"POST postgresql.api.cloud.ru" + path}) {
					t.Fatalf("D35 confirmed create: %v", writes)
				}
				if !strings.HasPrefix(mode, "human") {
					if fields["backup_id"] != backup || fields["operation_id"] != nil || fields["next_tool"] != "pg_backups" {
						t.Fatalf("D13 D14 control-char op answer: %v", fields)
					}
					if fields["resource_status"] != "BACKUP_STATUS_STARTED" {
						t.Fatalf("resource_status: %v", fields)
					}
					nextArgs, _ := fields["next_args"].(map[string]any)
					if nextArgs["cluster_id"] != parityVM {
						t.Fatalf("next_args: %v", fields)
					}
					if _, hasConfirmed := nextArgs["confirmed"]; hasConfirmed {
						t.Fatalf("next_args carried confirmed: %v", fields)
					}
					if err := tools.CheckArgs(pgBackupsTool, maps.Clone(nextArgs)); err != nil {
						t.Fatalf("CheckArgs(pg_backups, %v) failed: %v", nextArgs, err)
					}
					marked, _ := fields["_untrusted"].([]any)
					for _, field := range []string{"backup_id", "resource_status", "warning"} {
						if !slices.Contains(marked, any(field)) {
							t.Fatalf("_untrusted %v is missing %s", marked, field)
						}
					}
					if machineAnswer == nil {
						machineAnswer = fields
					} else if !reflect.DeepEqual(fields, machineAnswer) {
						t.Fatalf("D13 D14 machine answers differ: %v / %v", fields, machineAnswer)
					}
					if mode == "mcp" {
						followUp, _ := mcpServer.stdio(t, mcpServer.plain, "tools/call", map[string]any{
							"name":      "pg_backups",
							"arguments": maps.Clone(nextArgs),
						})
						if followUp.isErr || !strings.Contains(followUp.text, backup) {
							t.Fatalf("callable pg_backups via MCP failed: isErr=%v text=%s", followUp.isErr, followUp.text)
						}
					} else {
						code, out, errOut := runCLI(t, "", "pg", "backups", parityVM, "--json")
						if code != 0 || !strings.Contains(out, backup) {
							t.Fatalf("callable pg backups via CLI failed: exit %d, %s%s", code, out, errOut)
						}
					}
					if writes := w.rt.takeWrites(); len(writes) != 0 {
						t.Fatalf("pg_backups follow-up performed unexpected writes: %v", writes)
					}
				}
				code, stdout, stderr := runCLI(t, "", "history", "--json")
				for _, leaked := range []string{op, "op-42", "second line"} {
					if strings.Contains(stdout, leaked) {
						t.Fatalf("raw invalid operation_id leaked into history: %s", stdout)
					}
				}
				var journal struct{ Lines []history.Line }
				if code != 0 || json.Unmarshal([]byte(stdout), &journal) != nil || len(journal.Lines) != 1 {
					t.Fatalf("history: exit %d, %s%s", code, stdout, stderr)
				}
				line := journal.Lines[0]
				if line.Tool != "pg_backup_create" || line.ResourceID != backup || line.OperationID != "" || line.Outcome != history.Created {
					t.Fatalf("backup history: %+v", line)
				}
			})
		}
	})

	t.Run("control_char_operation_id_with_valid_resource_uuid", func(t *testing.T) {
		const op = "op-42\nsecond line"
		const backupUUID = "33333333-3333-4333-8333-333333333333"
		reg := tools.New(nil)
		pgBackupsTool, ok := reg.Lookup("pg_backups")
		if !ok {
			t.Fatal("missing pg_backups tool")
		}
		assertNoLeak := func(t *testing.T, label, s string) {
			t.Helper()
			for _, leaked := range []string{op, "op-42", "second line"} {
				if strings.Contains(s, leaked) {
					t.Fatalf("raw invalid operation_id leaked into %s: %s", label, s)
				}
			}
		}
		scenarios := []struct {
			name               string
			afterStatus        int
			afterBody          string
			wantResourceStatus string
			wantStatusError    string
			wantENNote         string
			wantRUNote         string
		}{
			{
				name:               "empty_list",
				afterStatus:        http.StatusOK,
				afterBody:          `{"backups":[]}`,
				wantResourceStatus: "not_found",
				wantENNote:         "the reads do not find it yet: it may still be on its way; check the list again to follow its progress — do not create it again",
				wantRUNote:         "чтение его ещё не находит: он может быть ещё в пути; проверьте список снова — не создавайте его повторно",
			},
			{
				name:            "http_404",
				afterStatus:     http.StatusNotFound,
				afterBody:       `{"message":"Not Found"}`,
				wantStatusError: "ERROR",
				wantENNote:      "the create was accepted, but reading its current state failed; check the list again to follow its progress — do not create it again",
				wantRUNote:      "создание принято, но прочитать текущее состояние не удалось; проверьте список снова — не создавайте его повторно",
			},
			{
				name:            "http_403",
				afterStatus:     http.StatusForbidden,
				afterBody:       `{"message":"Forbidden"}`,
				wantStatusError: "ERROR",
				wantENNote:      "the create was accepted, but reading its current state failed; check the list again to follow its progress — do not create it again",
				wantRUNote:      "создание принято, но прочитать текущее состояние не удалось; проверьте список снова — не создавайте его повторно",
			},
			{
				name:            "http_500",
				afterStatus:     http.StatusInternalServerError,
				afterBody:       `{"message":"Internal Server Error"}`,
				wantStatusError: "ERROR",
				wantENNote:      "the create was accepted, but reading its current state failed; check the list again to follow its progress — do not create it again",
				wantRUNote:      "создание принято, но прочитать текущее состояние не удалось; проверьте список снова — не создавайте его повторно",
			},
			{
				name:            "found_without_status",
				afterStatus:     http.StatusOK,
				afterBody:       `{"backups":[{"id":"` + backupUUID + `","name":"nightly","cluster_id":"` + parityVM + `"}]}`,
				wantStatusError: "API_ERROR",
				wantENNote:      "the read finds the resource with no state; check the list again to follow its progress — do not create it again",
				wantRUNote:      "чтение находит ресурс без состояния; проверьте список снова — не создавайте его повторно",
			},
		}

		for _, sc := range scenarios {
			t.Run(sc.name, func(t *testing.T) {
				var machineAnswer map[string]any
				for _, mode := range modes {
					t.Run(mode, func(t *testing.T) {
						w := withParityWorld(t)
						t.Setenv("EVO_NO_UPDATE_CHECK", "1")
						t.Setenv("CLOUDRU_KEY_ID", "00000000000000000000000000000000")
						t.Setenv("CLOUDRU_SECRET", "00000000000000000000000000000000")
						lang := i18n.EN
						if strings.HasSuffix(mode, "ru") {
							lang = i18n.RU
						}
						t.Setenv("EVO_LANG", lang)
						defer i18n.SetLang(i18n.Lang())
						i18n.SetLang(lang)

						var mu sync.Mutex
						posted := false
						repeatActive := false
						repeatStatus := 0
						repeatBody := ""
						w.rt.extra = func(r *http.Request) (*http.Response, error) {
							if r.URL.Host == "postgresql.api.cloud.ru" && r.URL.Path == path {
								mu.Lock()
								if r.Method == http.MethodPost {
									posted = true
									mu.Unlock()
									return httpFault(200, `{"id":`+strconv.Quote(op)+`,"resource_id":"`+backupUUID+`"}`)(r)
								}
								if repeatActive {
									st, body := repeatStatus, repeatBody
									mu.Unlock()
									return httpFault(st, body)(r)
								}
								isPosted := posted
								mu.Unlock()
								if isPosted {
									return httpFault(sc.afterStatus, sc.afterBody)(r)
								}
								return httpFault(200, `{"backups":[]}`)(r)
							}
							return nil, nil
						}

						var fields map[string]any
						var rawOutput string
						if mode == "mcp" {
							s := newROServers(t)
							args := map[string]any{"cluster_id": parityVM, "name": "nightly", "confirmed": true}
							params := map[string]any{"name": "pg_backup_create", "arguments": args}
							answer, _ := s.stdio(t, s.plain, "tools/call", params)
							if answer.isErr {
								t.Fatalf("MCP first call failed: %s", answer.text)
							}
							rawOutput = answer.text
							fields = parseObject(answer.text)
						} else {
							args := []string{"pg", "backup-create", parityVM, "nightly", "--yes"}
							if strings.HasPrefix(mode, "json") {
								args = append(args, "--json")
							}
							code, stdout, stderr := runCLI(t, "", args...)
							if code != 0 {
								t.Fatalf("CLI exit %d: %s%s", code, stdout, stderr)
							}
							assertNoLeak(t, mode+" stderr", stderr)
							rawOutput = stdout
							if strings.HasPrefix(mode, "json") {
								fields = parseObject(stdout)
							} else {
								if !strings.Contains(stdout, backupUUID) || strings.Contains(stdout, `status ""`) || strings.Contains(stdout, `статус ""`) {
									t.Fatalf("human output missing backup_id or showing empty status: %s", stdout)
								}
								wantNote := sc.wantENNote
								if lang == i18n.RU {
									wantNote = sc.wantRUNote
								}
								if !strings.Contains(stdout, wantNote) {
									t.Fatalf("human output (%s) missing expected note %q: %s", lang, wantNote, stdout)
								}
							}
						}
						assertNoLeak(t, mode+" stdout", rawOutput)
						if writes := w.rt.takeWrites(); !slices.Equal(writes, []string{"POST postgresql.api.cloud.ru" + path}) {
							t.Fatalf("first create writes=%v, want 1 POST", writes)
						}

						if !strings.HasPrefix(mode, "human") {
							if fields["status"] != "backing_up" || fields["backup_id"] != backupUUID || fields["operation_id"] != nil || fields["next_tool"] != "pg_backups" {
								t.Fatalf("unexpected machine answer: %v", fields)
							}
							nextArgs, _ := fields["next_args"].(map[string]any)
							if nextArgs["cluster_id"] != parityVM {
								t.Fatalf("next_args=%v, want cluster_id=%q", nextArgs, parityVM)
							}
							if _, hasConfirmed := nextArgs["confirmed"]; hasConfirmed {
								t.Fatalf("next_args carried confirmed: %v", fields)
							}
							if err := tools.CheckArgs(pgBackupsTool, maps.Clone(nextArgs)); err != nil {
								t.Fatalf("CheckArgs(pg_backups, %v) failed: %v", nextArgs, err)
							}
							if sc.wantResourceStatus != "" {
								if fields["resource_status"] != sc.wantResourceStatus || fields["resource_status_error"] != nil {
									t.Fatalf("resource_status=%v resource_status_error=%v, want %q/nil",
										fields["resource_status"], fields["resource_status_error"], sc.wantResourceStatus)
								}
							} else {
								if _, hasStatus := fields["resource_status"]; hasStatus {
									t.Fatalf("unexpected resource_status=%v (must not be empty string)", fields["resource_status"])
								}
								if fields["resource_status_error"] != sc.wantStatusError {
									t.Fatalf("resource_status_error=%v, want %q", fields["resource_status_error"], sc.wantStatusError)
								}
							}
							if fields["resource_status_note"] != sc.wantENNote {
								t.Fatalf("resource_status_note=%v, want %q", fields["resource_status_note"], sc.wantENNote)
							}
							marked, _ := fields["_untrusted"].([]any)
							for _, field := range []string{"backup_id", "next_args"} {
								if !slices.Contains(marked, any(field)) {
									t.Fatalf("_untrusted=%v missing %q", marked, field)
								}
							}
							if slices.Contains(marked, any("resource_status")) {
								t.Fatalf("_untrusted=%v should not include resource_status without cloud state", marked)
							}
							if machineAnswer == nil {
								machineAnswer = fields
							} else if !reflect.DeepEqual(fields, machineAnswer) {
								t.Fatalf("machine answers differ across modes: %v / %v", fields, machineAnswer)
							}
						}

						// Verify history recorded backup_id and no raw operation_id.
						code, histOut, histErr := runCLI(t, "", "history", "--json")
						assertNoLeak(t, "history", histOut+histErr)
						var journal struct{ Lines []history.Line }
						if code != 0 || json.Unmarshal([]byte(histOut), &journal) != nil || len(journal.Lines) != 1 {
							t.Fatalf("history: exit %d, %s%s", code, histOut, histErr)
						}
						line := journal.Lines[0]
						if line.Tool != "pg_backup_create" || line.ResourceID != backupUUID || line.OperationID != "" || line.Outcome != history.Created {
							t.Fatalf("backup history: %+v", line)
						}

						// Verify durable made receipt was written and contains no raw operation_id.
						receipts, globErr := filepath.Glob(filepath.Join(tools.MadeDir(w.dir), "*.json"))
						if globErr != nil || len(receipts) != 1 {
							t.Fatalf("expected 1 made receipt in %s, got %v (%v)", tools.MadeDir(w.dir), receipts, globErr)
						}
						receiptBytes, readErr := os.ReadFile(receipts[0])
						if readErr != nil {
							t.Fatalf("read made receipt %s: %v", receipts[0], readErr)
						}
						assertNoLeak(t, "made receipt", string(receiptBytes))

						// Simulate restart and repeat across collection failures
						// (empty list, HTTP 404, 403, 500) for both confirmed=false and confirmed=true (CLI JSON and MCP).
						if !strings.HasPrefix(mode, "human") {
							restartCases := []struct {
								name   string
								status int
								body   string
							}{
								{name: "empty_list", status: http.StatusOK, body: `{"backups":[]}`},
								{name: "http_404", status: http.StatusNotFound, body: `{"message":"Not Found"}`},
								{name: "http_403", status: http.StatusForbidden, body: `{"message":"Forbidden"}`},
								{name: "http_500", status: http.StatusInternalServerError, body: `{"message":"Internal Server Error"}`},
							}
							for _, rc := range restartCases {
								mu.Lock()
								repeatActive = true
								repeatStatus = rc.status
								repeatBody = rc.body
								mu.Unlock()
								for _, confirmed := range []bool{false, true} {
									var repFields map[string]any
									var repRaw string
									if mode == "mcp" {
										fresh := newROServers(t)
										repArgs := map[string]any{"cluster_id": parityVM, "name": "nightly", "confirmed": confirmed}
										repAns, _ := fresh.stdio(t, fresh.plain, "tools/call", map[string]any{
											"name":      "pg_backup_create",
											"arguments": repArgs,
										})
										if repAns.isErr {
											t.Fatalf("MCP restart repeat %s confirmed=%v failed: %s", rc.name, confirmed, repAns.text)
										}
										repRaw = repAns.text
										repFields = parseObject(repAns.text)
									} else {
										repArgs := []string{"pg", "backup-create", parityVM, "nightly", "--json"}
										if confirmed {
											repArgs = append(repArgs, "--yes")
										}
										repCode, repStdout, repStderr := runCLI(t, "", repArgs...)
										if repCode != 0 {
											t.Fatalf("CLI restart repeat %s confirmed=%v exit %d: %s%s", rc.name, confirmed, repCode, repStdout, repStderr)
										}
										assertNoLeak(t, mode+" repeat "+rc.name+" stderr", repStderr)
										repRaw = repStdout
										repFields = parseObject(repStdout)
									}
									assertNoLeak(t, mode+" repeat "+rc.name, repRaw)
									if repFields["status"] != "waiting" || repFields["next_tool"] != "pg_backups" {
										t.Fatalf("restart repeat %s confirmed=%v unexpected answer: %v", rc.name, confirmed, repFields)
									}
									repNext, _ := repFields["next_args"].(map[string]any)
									if repNext["cluster_id"] != parityVM {
										t.Fatalf("restart repeat %s next_args=%v", rc.name, repNext)
									}
									if _, hasConfirmed := repNext["confirmed"]; hasConfirmed {
										t.Fatalf("restart repeat %s next_args carried confirmed: %v", rc.name, repFields)
									}
									if err := tools.CheckArgs(pgBackupsTool, maps.Clone(repNext)); err != nil {
										t.Fatalf("restart repeat %s CheckArgs(pg_backups, %v) failed: %v", rc.name, repNext, err)
									}
									repeatOf, _ := repFields["repeat_of"].(map[string]any)
									if repeatOf["id"] != backupUUID || repeatOf["operation_id"] != nil {
										t.Fatalf("restart repeat %s repeat_of=%v", rc.name, repeatOf)
									}
									if writes := w.rt.takeWrites(); len(writes) != 0 {
										t.Fatalf("restart repeat %s confirmed=%v sent unexpected write: %v", rc.name, confirmed, writes)
									}
									gotReceipts, gErr := filepath.Glob(filepath.Join(tools.MadeDir(w.dir), "*.json"))
									if gErr != nil || len(gotReceipts) != 1 || gotReceipts[0] != receipts[0] {
										t.Fatalf("restart repeat %s confirmed=%v changed receipt set: %v (%v)", rc.name, confirmed, gotReceipts, gErr)
									}
									gotBytes, rErr := os.ReadFile(gotReceipts[0])
									if rErr != nil || !bytes.Equal(gotBytes, receiptBytes) {
										t.Fatalf("restart repeat %s confirmed=%v mutated made receipt", rc.name, confirmed)
									}
								}
							}
						}
					})
				}
			})
		}
	})

	t.Run("empty_operation_id_with_valid_resource_uuid_keeps_api_error", func(t *testing.T) {
		const backupUUID = "33333333-3333-4333-8333-333333333333"
		opCases := []struct {
			name string
			opID string
		}{
			{name: "empty", opID: ""},
			{name: "whitespace", opID: " \t\n "},
		}
		for _, oc := range opCases {
			t.Run(oc.name, func(t *testing.T) {
				for _, mode := range modes {
					t.Run(mode, func(t *testing.T) {
						w := withParityWorld(t)
						t.Setenv("EVO_NO_UPDATE_CHECK", "1")
						t.Setenv("CLOUDRU_KEY_ID", "00000000000000000000000000000000")
						t.Setenv("CLOUDRU_SECRET", "00000000000000000000000000000000")
						lang := i18n.EN
						if strings.HasSuffix(mode, "ru") {
							lang = i18n.RU
						}
						t.Setenv("EVO_LANG", lang)
						defer i18n.SetLang(i18n.Lang())
						i18n.SetLang(lang)

						w.rt.extra = func(r *http.Request) (*http.Response, error) {
							if r.URL.Host == "postgresql.api.cloud.ru" && r.URL.Path == path {
								if r.Method == http.MethodPost {
									return httpFault(200, `{"id":`+strconv.Quote(oc.opID)+`,"resource_id":"`+backupUUID+`"}`)(r)
								}
								return httpFault(200, `{"backups":[]}`)(r)
							}
							return nil, nil
						}

						wantErr := "the API answered no operation id"
						if lang == i18n.RU {
							wantErr = "в ответе API нет идентификатора (тип «operation»)"
						}

						if mode == "mcp" {
							s := newROServers(t)
							ans, _ := s.stdio(t, s.plain, "tools/call", map[string]any{
								"name":      "pg_backup_create",
								"arguments": map[string]any{"cluster_id": parityVM, "name": "nightly", "confirmed": true},
							})
							fields := parseObject(ans.text)
							if !ans.isErr || fields["reason"] != clierrors.CodeAPIError || fields["status"] == "backing_up" {
								t.Fatalf("MCP expected API_ERROR, got isErr=%v text=%s", ans.isErr, ans.text)
							}
							if errStr, _ := fields["error"].(string); !strings.Contains(errStr, "the API answered no operation id") {
								t.Fatalf("MCP error=%q, want substring %q", errStr, "the API answered no operation id")
							}
						} else {
							args := []string{"pg", "backup-create", parityVM, "nightly", "--yes"}
							if strings.HasPrefix(mode, "json") {
								args = append(args, "--json")
							}
							code, stdout, stderr := runCLI(t, "", args...)
							if code != clierrors.ExitAPI {
								t.Fatalf("CLI %s expected exit %d, got %d: stdout=%q stderr=%q", mode, clierrors.ExitAPI, code, stdout, stderr)
							}
							if strings.HasPrefix(mode, "json") {
								c, reason, msg := cliJSONError(t, stderr)
								if c != clierrors.ExitAPI || reason != clierrors.CodeAPIError || strings.TrimSpace(stdout) != "" {
									t.Fatalf("CLI %s expected API_ERROR json error, got code=%d reason=%q msg=%q stdout=%q", mode, c, reason, msg, stdout)
								}
								if !strings.Contains(msg, "the API answered no operation id") {
									t.Fatalf("CLI %s json error=%q, want substring %q", mode, msg, "the API answered no operation id")
								}
							} else if !strings.Contains(stderr, wantErr) || !strings.Contains(stderr, "pg_backups") {
								t.Fatalf("CLI %s stderr=%q, want %q and pg_backups", mode, stderr, wantErr)
							}
						}

						if writes := w.rt.takeWrites(); !slices.Equal(writes, []string{"POST postgresql.api.cloud.ru" + path}) {
							t.Fatalf("expected 1 POST write, got %v", writes)
						}
						receipts, globErr := filepath.Glob(filepath.Join(tools.MadeDir(w.dir), "*.json"))
						if globErr != nil || len(receipts) != 0 {
							t.Fatalf("expected 0 made receipts on empty operation_id, got %v (%v)", receipts, globErr)
						}
					})
				}
			})
		}
	})
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestPgBackupIdentity_D6_D13_D14_D35(t *testing.T) {
	const op = "op-42\nsecond line"
	const backup = "backup-42"
	const path = "/v1/clusters/" + parityVM + "/backups"
	var machineAnswer map[string]any
	for _, mode := range []string{"json ru", "json en", "mcp", "human ru", "human en"} {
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
					if !strings.Contains(stdout, note) || !strings.Contains(stdout, backup) || strings.Contains(stdout, op) {
						t.Fatalf("D6 human output: %s", stdout)
					}
				}
			}
			if writes := w.rt.takeWrites(); !slices.Equal(writes, []string{"POST postgresql.api.cloud.ru" + path}) {
				t.Fatalf("D35 confirmed create: %v", writes)
			}
			if !strings.HasPrefix(mode, "human") {
				if fields["backup_id"] != backup || fields["operation_id"] != op {
					t.Fatalf("D13 D14 IDs: %v", fields)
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
}

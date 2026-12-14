// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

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
}

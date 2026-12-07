// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestPortsPreviewContextAcrossCLIAndMCP(t *testing.T) {
	const group = "00000000-0000-0000-0000-0000000000c1"
	world := withParityWorld(t)
	t.Setenv("CLOUDRU_REGION", "another-zone")
	servers := parityServers(t)
	_, restore := paritySetup["close_ports"](t, world) // one rule for port 80, none for 8080
	t.Cleanup(restore)

	for _, op := range []struct {
		command, tool, cidr string
		port                int
	}{
		{"open-ports", "open_ports", "192.0.2.1/32", 8080},
		{"close-ports", "close_ports", "0.0.0.0/0", 80},
	} {
		t.Run(op.tool, func(t *testing.T) {
			t.Cleanup(func() {
				if writes := world.rt.takeWrites(); len(writes) != 0 {
					t.Errorf("writes before consent: %v", writes)
				}
			})
			params := map[string]any{
				"security_group": group, "ports": []any{op.port}, "cidr": op.cidr,
			}
			answer := stdioDetails(t, servers.stdio, op.tool, params)
			if http := httpDetails(t, servers.http, op.tool, params); !reflect.DeepEqual(http, answer) {
				t.Errorf("MCP HTTP differs from stdio: %s", valueDiff(http, answer))
			}
			for key, value := range map[string]any{
				"status": "confirmation_required", "security_group": "SSH-access_ru.AZ-1",
				"project_id": pvProject, "project_from": "request_context",
				"target": map[string]any{
					"id": group, "name": "SSH-access_ru.AZ-1",
					"zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
				},
			} {
				if !reflect.DeepEqual(answer[key], value) {
					t.Errorf("MCP %s = %v, want %v", key, answer[key], value)
				}
			}
			marked, _ := answer["_untrusted"].([]any)
			cloudFields := []string{"security_group", "target", "project_id", "message"}
			if op.tool == "close_ports" {
				cloudFields = append(cloudFields, "rules")
			}
			for _, key := range cloudFields {
				if !slices.Contains(marked, any(key)) {
					t.Errorf("MCP _untrusted %v omits %q", marked, key)
				}
			}
			args := []string{"vpc", op.command, group, "--port", strconv.Itoa(op.port), "--cidr", op.cidr, "--dry-run"}
			for _, loc := range []struct{ lang, project, zone, groupID string }{
				{"ru", "Проект (запрос списка групп)", "зона", "ID группы"},
				{"en", "Project (group list request)", "zone", "group ID"},
			} {
				t.Run(loc.lang, func(t *testing.T) {
					t.Setenv("EVO_LANG", loc.lang)
					i18n.SetLang(loc.lang)
					t.Cleanup(func() { i18n.SetLang(i18n.EN) })
					newProcess()
					code, out, errOut := runCLI(t, "", args...)
					if code != 0 {
						t.Fatalf("dry run exit %d: %s", code, errOut)
					}
					lineWithContext := false
					for _, line := range strings.Split(strings.ReplaceAll(out, `"`, ""), "\n") {
						if strings.Contains(line, loc.project+": "+pvProject) && strings.Contains(line, loc.zone+": ru.AZ-1") &&
							strings.Contains(line, pvZone) && strings.Contains(line, loc.groupID+": "+group) {
							lineWithContext = true
							break
						}
					}
					if !lineWithContext {
						t.Errorf("human preview omits the labeled group context: %s", out)
					}
					newProcess()
					code, out, errOut = runCLI(t, "", append(args, "--json")...)
					details, ok := dryRunDetails(out)
					if code != 0 || !ok || !reflect.DeepEqual(details, answer) {
						t.Errorf("--dry-run --json exit %d: %s; MCP difference: %s", code, errOut, valueDiff(details, answer))
					}
				})
			}
		})
	}
}

func TestPortsConfirmedRuleTables(t *testing.T) {
	const group = "00000000-0000-0000-0000-0000000000c1"
	world, _ := withJSONWorld(t)
	for _, op := range []struct{ command, fixture, section, port, cidr, ruleID string }{
		{"open-ports", "sg_rule_create", "CREATED_RULES", "8443", "10.0.0.0/8", parityVM},
		{"close-ports", "sg_rule_delete", "DELETED_RULES", "8080", "0.0.0.0/0", parityNIC},
	} {
		for _, loc := range []struct{ lang, portHeader string }{{"ru", "Порт"}, {"en", "PORT"}} {
			t.Run(op.command+"/"+loc.lang, func(t *testing.T) {
				_, restore := paritySetup[op.fixture](t, world)
				t.Cleanup(restore)
				t.Setenv("EVO_LANG", loc.lang)
				i18n.SetLang(loc.lang)
				t.Cleanup(func() { i18n.SetLang(i18n.EN) })
				newProcess()
				code, out, errOut := runCLI(t, "", "vpc", op.command, group, "--port", op.port, "--cidr", op.cidr, "--yes")
				if code != 0 {
					t.Fatalf("exit %d: %s", code, errOut)
				}
				_, table, found := strings.Cut(out, op.section+":\n")
				lines := strings.Split(table, "\n")
				if !found || len(lines) < 2 ||
					!slices.Equal(strings.Fields(lines[0]), []string{"ID", loc.portHeader}) ||
					!slices.Equal(strings.Fields(lines[1]), []string{op.ruleID, op.port}) {
					t.Errorf("want %s table with %q header and rule %s for port %s:\n%s", op.section, loc.portHeader, op.ruleID, op.port, out)
				}
			})
		}
	}
}

func TestPortsConfirmedParityAcrossCLIAndMCP(t *testing.T) {
	const group = "00000000-0000-0000-0000-0000000000c1"
	world, _ := withJSONWorld(t)
	servers := parityServers(t)
	for _, op := range []struct {
		command, tool, fixture, field, cidr, ruleID string
		port                                        int
	}{
		{"open-ports", "open_ports", "sg_rule_create", "created_rules", "10.0.0.0/8", parityVM, 8443},
		{"close-ports", "close_ports", "sg_rule_delete", "deleted_rules", "0.0.0.0/0", parityNIC, 8080},
	} {
		t.Run(op.tool, func(t *testing.T) {
			params := map[string]any{
				"security_group": group, "ports": []any{op.port}, "cidr": op.cidr, "confirmed": true,
			}
			_, restoreStdio := paritySetup[op.fixture](t, world)
			forgetRun(world)
			stdioAns := stdioDetails(t, servers.stdio, op.tool, params)
			restoreStdio()

			_, restoreHTTP := paritySetup[op.fixture](t, world)
			forgetRun(world)
			httpAns := httpDetails(t, servers.http, op.tool, params)
			restoreHTTP()
			if !reflect.DeepEqual(httpAns, stdioAns) {
				t.Errorf("MCP HTTP differs from stdio: %s", valueDiff(httpAns, stdioAns))
			}

			_, restoreCLI := paritySetup[op.fixture](t, world)
			forgetRun(world)
			newProcess()
			code, out, errOut := runCLI(t, "", "vpc", op.command, group, "--port", strconv.Itoa(op.port), "--cidr", op.cidr, "--yes", "--json")
			restoreCLI()
			if code != 0 {
				t.Fatalf("--yes --json exit %d: %s", code, errOut)
			}
			var cliAns map[string]any
			if err := json.Unmarshal([]byte(out), &cliAns); err != nil {
				t.Fatalf("decode CLI --json: %v: %s", err, out)
			}
			if !reflect.DeepEqual(cliAns, stdioAns) {
				t.Errorf("CLI --yes --json differs from MCP: %s", valueDiff(cliAns, stdioAns))
			}
			wantRules := []any{map[string]any{"id": op.ruleID, "port": float64(op.port)}}
			if cliAns["security_group_id"] != group || !reflect.DeepEqual(cliAns[op.field], wantRules) {
				t.Errorf("unexpected %s or security_group_id: %v", op.field, cliAns)
			}
			marked, _ := cliAns["_untrusted"].([]any)
			for _, key := range []string{"security_group", "security_group_id", op.field} {
				if !slices.Contains(marked, any(key)) {
					t.Errorf("_untrusted %v omits %q", marked, key)
				}
			}
		})
	}
}

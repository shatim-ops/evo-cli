// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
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

func TestPortsRuleIDs_PartialRepeatAndForeignGroupAcrossCLIAndMCP(t *testing.T) {
	const (
		sgTarget   = "00000000-0000-4000-8000-0000000000a1"
		sgForeign  = "00000000-0000-4000-8000-0000000000a2"
		foreignID  = "00000000-0000-4000-8000-00000000f080"
		refusedDel = "00000000-0000-4000-8000-00000000d082"
	)

	type sgRuleState struct {
		ID             string `json:"id"`
		Direction      string `json:"direction"`
		EtherType      string `json:"ether_type"`
		IPProtocol     string `json:"ip_protocol"`
		PortRange      string `json:"port_range"`
		RemoteIPPrefix string `json:"remote_ip_prefix"`
		State          string `json:"state"`
	}

	type portsHTTPFake struct {
		mu             sync.Mutex
		rules          map[string][]sgRuleState
		postAttempts   int
		deleteAttempts int
		createdLog     []string // "group:id:port_range"
		deletedLog     []string // "group:id"
		refuseOpenPort string
		refuseDeleteID string
		omitCreatedID  bool
		stuckDelete    bool
		seq            int
	}

	newFake := func() *portsHTTPFake {
		return &portsHTTPFake{
			rules: map[string][]sgRuleState{
				sgTarget: nil,
				sgForeign: {{
					ID: foreignID, Direction: "ingress", EtherType: "IPv4",
					IPProtocol: "tcp", PortRange: "8080:8080", RemoteIPPrefix: "10.0.0.0/8", State: "created",
				}},
			},
			refuseOpenPort: "8081:8081",
			refuseDeleteID: refusedDel,
		}
	}

	mountFake := func(t *testing.T, f *portsHTTPFake) parityMCP {
		t.Helper()
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("CLOUDRU_CONFIG_DIR", home)
		t.Setenv("CLOUDRU_PROJECT_ID", pvProject)
		t.Setenv("CLOUDRU_REGION", pvZone)
		t.Setenv("EVO_LANG", "en")
		t.Chdir(home)

		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			p := r.URL.Path
			f.mu.Lock()
			defer f.mu.Unlock()
			switch {
			case r.Method == http.MethodGet && p == "/api/v1/security-groups":
				_, _ = io.WriteString(rec, fmt.Sprintf(`{"items":[`+
					`{"id":%q,"name":"app-sg","project_id":%q,"availability_zone":{"id":%q,"name":"ru.AZ-1"}},`+
					`{"id":%q,"name":"other-sg","project_id":%q,"availability_zone":{"id":%q,"name":"ru.AZ-1"}}`+
					`],"total":2}`, sgTarget, pvProject, pvZone, sgForeign, pvProject, pvZone))
				return rec.Result(), nil
			case r.Method == http.MethodGet && p == "/api/v1/interfaces":
				_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
				return rec.Result(), nil
			case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/security-groups/") && strings.HasSuffix(p, "/rules"):
				gid := strings.TrimSuffix(strings.TrimPrefix(p, "/api/v1/security-groups/"), "/rules")
				list := f.rules[gid]
				if list == nil {
					list = []sgRuleState{}
				}
				_ = json.NewEncoder(rec).Encode(map[string]any{"items": list, "total": len(list), "offset": 0})
				return rec.Result(), nil
			case r.Method == http.MethodPost && strings.HasPrefix(p, "/api/v1/security-groups/") && strings.HasSuffix(p, "/rules"):
				f.postAttempts++
				gid := strings.TrimSuffix(strings.TrimPrefix(p, "/api/v1/security-groups/"), "/rules")
				var req sgRuleState
				_ = json.NewDecoder(r.Body).Decode(&req)
				if req.PortRange == f.refuseOpenPort {
					rec.WriteHeader(http.StatusUnprocessableEntity)
					_, _ = io.WriteString(rec, `{"message":"rule quota exceeded"}`)
					return rec.Result(), nil
				}
				f.seq++
				req.ID = fmt.Sprintf("00000000-0000-4000-8000-%012d", f.seq)
				req.State = "created"
				f.rules[gid] = append(f.rules[gid], req)
				f.createdLog = append(f.createdLog, gid+":"+req.ID+":"+req.PortRange)
				rec.WriteHeader(http.StatusCreated)
				respRule := req
				if f.omitCreatedID {
					respRule.ID = ""
				}
				_ = json.NewEncoder(rec).Encode(respRule)
				return rec.Result(), nil
			case r.Method == http.MethodDelete && strings.Contains(p, "/rules/"):
				f.deleteAttempts++
				rest := strings.TrimPrefix(p, "/api/v1/security-groups/")
				gid, rid, _ := strings.Cut(rest, "/rules/")
				if rid == f.refuseDeleteID {
					rec.WriteHeader(http.StatusUnprocessableEntity)
					_, _ = io.WriteString(rec, `{"message":"rule protected"}`)
					return rec.Result(), nil
				}
				kept := make([]sgRuleState, 0, len(f.rules[gid]))
				found := false
				for _, existing := range f.rules[gid] {
					if existing.ID == rid {
						found = true
						if f.stuckDelete {
							existing.State = "deleting"
							kept = append(kept, existing)
						}
						continue
					}
					kept = append(kept, existing)
				}
				if !found {
					rec.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(rec, `{"message":"not found"}`)
					return rec.Result(), nil
				}
				f.rules[gid] = kept
				f.deletedLog = append(f.deletedLog, gid+":"+rid)
				rec.WriteHeader(http.StatusNoContent)
				return rec.Result(), nil
			}
			rec.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(rec, `{"message":"unexpected route"}`)
			return rec.Result(), nil
		})
		oldRT := httpretry.DefaultBase
		httpretry.DefaultBase = rt
		compute := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "")
		compute.SetToken("fake-token")
		oldEng := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			if o == nil {
				o = map[string]any{}
			}
			e, err := buildEngine(o)
			if err != nil {
				return nil, err
			}
			e.Auth, e.Cloud = previewToken{}, compute
			e.Timings = parityTimings
			return e, nil
		}
		t.Cleanup(func() {
			toolEngine, httpretry.DefaultBase = oldEng, oldRT
		})
		stoppedClock(t)
		return parityServers(t)
	}

	decodeCLIErrorDetails := func(t *testing.T, out string) map[string]any {
		t.Helper()
		dec := json.NewDecoder(strings.NewReader(out))
		for dec.More() {
			var env struct {
				Error *struct {
					Details map[string]any `json:"details"`
				} `json:"error"`
			}
			if err := dec.Decode(&env); err != nil {
				t.Fatalf("decode CLI error JSON: %v: %s", err, out)
			}
			if env.Error != nil {
				return env.Error.Details
			}
		}
		t.Fatalf("no error JSON object in stderr: %s", out)
		return nil
	}

	assertForeignIntact := func(t *testing.T, f *portsHTTPFake) {
		t.Helper()
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.rules[sgForeign]) != 1 || f.rules[sgForeign][0].ID != foreignID {
			t.Fatalf("foreign group rules changed: %+v", f.rules[sgForeign])
		}
	}

	// 1. Partial open_ports across CLI RU/EN, CLI --json, MCP stdio, and MCP HTTP.
	for _, channel := range []string{"cli-json", "mcp-stdio", "mcp-http", "cli-ru", "cli-en"} {
		t.Run("open_partial/"+channel, func(t *testing.T) {
			f := newFake()
			servers := mountFake(t, f)
			wantCreatedID := "00000000-0000-4000-8000-000000000001"
			wantRules := []any{map[string]any{"id": wantCreatedID, "port": float64(8080)}}

			switch channel {
			case "cli-json":
				newProcess()
				code, out, errOut := runCLI(t, "", "vpc", "open-ports", sgTarget, "--port", "8080,8081", "--cidr", "10.0.0.0/8", "--yes", "--json")
				if code == 0 {
					t.Fatalf("expected non-zero exit on partial open_ports: %s", out)
				}
				details := decodeCLIErrorDetails(t, errOut)
				if details["status"] != "partial" || details["security_group_id"] != sgTarget || !reflect.DeepEqual(details["created_rules"], wantRules) {
					t.Fatalf("cli-json details = %#v", details)
				}
			case "mcp-stdio":
				ans := stdioDetails(t, servers.stdio, "open_ports", map[string]any{
					"security_group": sgTarget, "ports": []any{8080, 8081}, "cidr": "10.0.0.0/8", "confirmed": true,
				})
				if ans["status"] != "partial" || ans["security_group_id"] != sgTarget || !reflect.DeepEqual(ans["created_rules"], wantRules) {
					t.Fatalf("mcp-stdio = %#v", ans)
				}
			case "mcp-http":
				ans := httpDetails(t, servers.http, "open_ports", map[string]any{
					"security_group": sgTarget, "ports": []any{8080, 8081}, "cidr": "10.0.0.0/8", "confirmed": true,
				})
				if ans["status"] != "partial" || ans["security_group_id"] != sgTarget || !reflect.DeepEqual(ans["created_rules"], wantRules) {
					t.Fatalf("mcp-http = %#v", ans)
				}
			case "cli-ru", "cli-en":
				lang := strings.TrimPrefix(channel, "cli-")
				t.Setenv("EVO_LANG", lang)
				i18n.SetLang(lang)
				t.Cleanup(func() { i18n.SetLang(i18n.EN) })
				newProcess()
				code, _, errOut := runCLI(t, "", "vpc", "open-ports", sgTarget, "--port", "8080,8081", "--cidr", "10.0.0.0/8", "--yes")
				if code == 0 {
					t.Fatalf("expected non-zero exit on partial open_ports (%s)", lang)
				}
				if !strings.Contains(errOut, sgTarget) || !strings.Contains(errOut, wantCreatedID) || strings.Contains(errOut, foreignID) {
					t.Fatalf("%s partial output must name group ID and created rule ID only:\n%s", lang, errOut)
				}
			}
			assertForeignIntact(t, f)
			if f.postAttempts != 2 || !slices.Equal(f.createdLog, []string{sgTarget + ":" + wantCreatedID + ":8080:8080"}) {
				t.Fatalf("postAttempts=%d createdLog=%v", f.postAttempts, f.createdLog)
			}
		})
	}

	// 2. Repeat open_ports with no changes -> 0 new POSTs and empty created_rules.
	t.Run("open_repeat_no_changes", func(t *testing.T) {
		f := newFake()
		f.rules[sgTarget] = []sgRuleState{{
			ID: "00000000-0000-4000-8000-000000000099", Direction: "ingress", EtherType: "IPv4",
			IPProtocol: "tcp", PortRange: "8080:8080", RemoteIPPrefix: "10.0.0.0/8", State: "created",
		}}
		servers := mountFake(t, f)
		stdioAns := stdioDetails(t, servers.stdio, "open_ports", map[string]any{
			"security_group": sgTarget, "ports": []any{8080}, "cidr": "10.0.0.0/8", "confirmed": true,
		})
		httpAns := httpDetails(t, servers.http, "open_ports", map[string]any{
			"security_group": sgTarget, "ports": []any{8080}, "cidr": "10.0.0.0/8", "confirmed": true,
		})
		newProcess()
		code, out, errOut := runCLI(t, "", "vpc", "open-ports", sgTarget, "--port", "8080", "--cidr", "10.0.0.0/8", "--yes", "--json")
		if code != 0 {
			t.Fatalf("exit %d: %s", code, errOut)
		}
		var cliAns map[string]any
		if err := json.Unmarshal([]byte(out), &cliAns); err != nil {
			t.Fatal(err)
		}
		for name, ans := range map[string]map[string]any{"cli": cliAns, "stdio": stdioAns, "http": httpAns} {
			if ans["security_group_id"] != sgTarget || !reflect.DeepEqual(ans["created_rules"], []any{}) {
				t.Fatalf("%s repeat answer = %#v", name, ans)
			}
		}
		if f.postAttempts != 0 || len(f.createdLog) != 0 {
			t.Fatalf("repeat sent POSTs: attempts=%d log=%v", f.postAttempts, f.createdLog)
		}
		assertForeignIntact(t, f)
	})

	// 3. Partial close_ports across CLI RU/EN, CLI --json, MCP stdio, and MCP HTTP.
	for _, channel := range []string{"cli-json", "mcp-stdio", "mcp-http", "cli-ru", "cli-en"} {
		t.Run("close_partial/"+channel, func(t *testing.T) {
			f := newFake()
			const delID = "00000000-0000-4000-8000-00000000d080"
			f.rules[sgTarget] = []sgRuleState{
				{ID: delID, Direction: "ingress", EtherType: "IPv4", IPProtocol: "tcp", PortRange: "8080:8080", RemoteIPPrefix: "10.0.0.0/8", State: "created"},
				{ID: refusedDel, Direction: "ingress", EtherType: "IPv4", IPProtocol: "tcp", PortRange: "8082:8082", RemoteIPPrefix: "10.0.0.0/8", State: "created"},
			}
			servers := mountFake(t, f)
			wantRules := []any{map[string]any{"id": delID, "port": float64(8080)}}

			switch channel {
			case "cli-json":
				newProcess()
				code, out, errOut := runCLI(t, "", "vpc", "close-ports", sgTarget, "--port", "8080,8082", "--cidr", "10.0.0.0/8", "--yes", "--json")
				if code == 0 {
					t.Fatalf("expected non-zero exit on partial close_ports: %s", out)
				}
				details := decodeCLIErrorDetails(t, errOut)
				if details["status"] != "partial" || details["security_group_id"] != sgTarget || !reflect.DeepEqual(details["deleted_rules"], wantRules) {
					t.Fatalf("cli-json details = %#v", details)
				}
			case "mcp-stdio":
				ans := stdioDetails(t, servers.stdio, "close_ports", map[string]any{
					"security_group": sgTarget, "ports": []any{8080, 8082}, "cidr": "10.0.0.0/8", "confirmed": true,
				})
				if ans["status"] != "partial" || ans["security_group_id"] != sgTarget || !reflect.DeepEqual(ans["deleted_rules"], wantRules) {
					t.Fatalf("mcp-stdio = %#v", ans)
				}
			case "mcp-http":
				ans := httpDetails(t, servers.http, "close_ports", map[string]any{
					"security_group": sgTarget, "ports": []any{8080, 8082}, "cidr": "10.0.0.0/8", "confirmed": true,
				})
				if ans["status"] != "partial" || ans["security_group_id"] != sgTarget || !reflect.DeepEqual(ans["deleted_rules"], wantRules) {
					t.Fatalf("mcp-http = %#v", ans)
				}
			case "cli-ru", "cli-en":
				lang := strings.TrimPrefix(channel, "cli-")
				t.Setenv("EVO_LANG", lang)
				i18n.SetLang(lang)
				t.Cleanup(func() { i18n.SetLang(i18n.EN) })
				newProcess()
				code, _, errOut := runCLI(t, "", "vpc", "close-ports", sgTarget, "--port", "8080,8082", "--cidr", "10.0.0.0/8", "--yes")
				if code == 0 {
					t.Fatalf("expected non-zero exit on partial close_ports (%s)", lang)
				}
				if !strings.Contains(errOut, sgTarget) || !strings.Contains(errOut, delID) || strings.Contains(errOut, refusedDel) || strings.Contains(errOut, foreignID) {
					t.Fatalf("%s partial close output must name group ID and confirmed deleted ID only:\n%s", lang, errOut)
				}
			}
			assertForeignIntact(t, f)
			if f.deleteAttempts != 2 || !slices.Equal(f.deletedLog, []string{sgTarget + ":" + delID}) {
				t.Fatalf("deleteAttempts=%d deletedLog=%v", f.deleteAttempts, f.deletedLog)
			}
		})
	}

	// 4. Repeat close_ports when target group has no matching rule -> already_deleted,
	// empty deleted_rules, 0 DELETEs, and foreign group's identical rule untouched.
	t.Run("close_repeat_foreign_untouched", func(t *testing.T) {
		f := newFake()
		servers := mountFake(t, f)
		stdioAns := stdioDetails(t, servers.stdio, "close_ports", map[string]any{
			"security_group": sgTarget, "ports": []any{8080}, "cidr": "10.0.0.0/8", "confirmed": true,
		})
		httpAns := httpDetails(t, servers.http, "close_ports", map[string]any{
			"security_group": sgTarget, "ports": []any{8080}, "cidr": "10.0.0.0/8", "confirmed": true,
		})
		newProcess()
		code, out, errOut := runCLI(t, "", "vpc", "close-ports", sgTarget, "--port", "8080", "--cidr", "10.0.0.0/8", "--yes", "--json")
		if code != 0 {
			t.Fatalf("exit %d: %s", code, errOut)
		}
		var cliAns map[string]any
		if err := json.Unmarshal([]byte(out), &cliAns); err != nil {
			t.Fatal(err)
		}
		for name, ans := range map[string]map[string]any{"cli": cliAns, "stdio": stdioAns, "http": httpAns} {
			if ans["status"] != "already_deleted" || ans["security_group_id"] != sgTarget || !reflect.DeepEqual(ans["deleted_rules"], []any{}) {
				t.Fatalf("%s repeat close = %#v", name, ans)
			}
		}
		if f.deleteAttempts != 0 || len(f.deletedLog) != 0 {
			t.Fatalf("repeat close sent DELETEs: attempts=%d log=%v", f.deleteAttempts, f.deletedLog)
		}
		assertForeignIntact(t, f)
	})

	// 5. Partial human CLI output (RU & EN) when accepted changes have no confirmed ID:
	// labels the list as confirmed IDs and prints the tool warning instead of dropping it.
	for _, loc := range []struct {
		lang, openLabel, openWarn, closeLabel, closeWarn string
	}{
		{
			lang:       "ru",
			openLabel:  "подтверждённые ID созданных правил: нет",
			openWarn:   "принял правило без ID",
			closeLabel: "подтверждённые ID удалённых правил: нет",
			closeWarn:  "Удаление части правил ещё не подтверждено",
		},
		{
			lang:       "en",
			openLabel:  "confirmed created rule IDs: none",
			openWarn:   "accepted a rule without returning its ID",
			closeLabel: "confirmed deleted rule IDs: none",
			closeWarn:  "Some deletions are still unconfirmed",
		},
	} {
		t.Run("open_partial_unconfirmed_warning/"+loc.lang, func(t *testing.T) {
			f := newFake()
			f.omitCreatedID = true
			mountFake(t, f)
			t.Setenv("EVO_LANG", loc.lang)
			i18n.SetLang(loc.lang)
			t.Cleanup(func() { i18n.SetLang(i18n.EN) })
			newProcess()
			code, _, errOut := runCLI(t, "", "vpc", "open-ports", sgTarget, "--port", "8080,8081", "--cidr", "10.0.0.0/8", "--yes")
			if code == 0 {
				t.Fatalf("expected non-zero exit on partial open_ports (%s)", loc.lang)
			}
			if !strings.Contains(errOut, sgTarget) || !strings.Contains(errOut, loc.openLabel) || !strings.Contains(errOut, loc.openWarn) {
				t.Fatalf("%s partial open_ports missing confirmed-IDs label or warning:\n%s", loc.lang, errOut)
			}
		})
		t.Run("close_partial_unconfirmed_warning/"+loc.lang, func(t *testing.T) {
			f := newFake()
			f.stuckDelete = true
			const delID = "00000000-0000-4000-8000-00000000d080"
			f.rules[sgTarget] = []sgRuleState{
				{ID: delID, Direction: "ingress", EtherType: "IPv4", IPProtocol: "tcp", PortRange: "8080:8080", RemoteIPPrefix: "10.0.0.0/8", State: "created"},
				{ID: refusedDel, Direction: "ingress", EtherType: "IPv4", IPProtocol: "tcp", PortRange: "8082:8082", RemoteIPPrefix: "10.0.0.0/8", State: "created"},
			}
			mountFake(t, f)
			t.Setenv("EVO_LANG", loc.lang)
			i18n.SetLang(loc.lang)
			t.Cleanup(func() { i18n.SetLang(i18n.EN) })
			newProcess()
			code, _, errOut := runCLI(t, "", "vpc", "close-ports", sgTarget, "--port", "8080,8082", "--cidr", "10.0.0.0/8", "--yes")
			if code == 0 {
				t.Fatalf("expected non-zero exit on partial close_ports (%s)", loc.lang)
			}
			if !strings.Contains(errOut, sgTarget) || !strings.Contains(errOut, loc.closeLabel) || !strings.Contains(errOut, loc.closeWarn) {
				t.Fatalf("%s partial close_ports missing confirmed-IDs label or warning:\n%s", loc.lang, errOut)
			}
		})
	}
}

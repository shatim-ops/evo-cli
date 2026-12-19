// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// The list and the local record identify the requested VM. Override only
// the first card so a retry could hide a conflict.
func withVMIdentityCard(t *testing.T, idField string, wantInterfaces bool) {
	t.Helper()
	w := withParityWorld(t)
	rec := state.DeploymentRecord{
		ID: "deployment", VMID: parityVM, VMName: "web", ProjectID: pvProject, Status: "running",
		CreatedAt: time.Unix(1, 0), FloatingIPID: parityRecordedFIP, VMIP: "203.0.113.5",
		OpenedRules: []state.SGRule{{
			ID: "00000000-0000-4000-8000-0000000000c2", SecurityGroupID: "00000000-0000-4000-8000-0000000000c1", Port: "53/udp",
		}},
	}
	if err := state.Write(state.DefaultPath(w.dir), &state.File{Deployments: []state.DeploymentRecord{rec}}); err != nil {
		t.Fatal(err)
	}
	var reads, interfaces atomic.Int32
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms" {
			if r.URL.Query().Get("project_id") != pvProject {
				t.Errorf("unexpected project lookup: %s", r.URL)
			}
			return consentJSON(http.StatusOK, `{"items":[{"id":"`+parityVM+`","name":"web","state":"running"}],"total":1}`), nil
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+parityVM && reads.Add(1) == 1 {
			return consentJSON(http.StatusOK, `{`+idField+`"name":"web","state":"running"}`), nil
		}
		if r.URL.Path == "/api/v1/interfaces" {
			if interfaces.Add(1) != 1 || !wantInterfaces || r.URL.Query().Get("vm_id") != parityVM {
				t.Errorf("unexpected interface lookup: %s", r.URL)
			}
			return consentJSON(http.StatusOK, `{"items":[],"total":0}`), nil
		}
		return nil, nil
	}
	t.Cleanup(func() {
		if n := reads.Load(); n != 1 {
			t.Errorf("VM reads=%d, want exactly one", n)
		}
		if wantInterfaces && interfaces.Load() != 1 {
			t.Errorf("want one interface lookup, got %d", interfaces.Load())
		}
		if writes := w.rt.takeWrites(); len(writes) != 0 {
			t.Errorf("unexpected writes: %v", writes)
		}
	})
}

const foreignVMIDField = `"id":"00000000-0000-4000-8000-000000009992",`

func TestVMIdentity_ReadCards(t *testing.T) {
	for _, tc := range []struct {
		tool, mode, key string
		cli             []string
		args            map[string]any
	}{
		{"vm_get", "default", "id", []string{"vm", "get", parityVM}, map[string]any{"vm_id": parityVM}},
		{"vm_get", "light", "id", []string{"vm", "get", parityVM, "--light"}, map[string]any{"vm_id": parityVM, "light": true}},
		{"vm_get", "diagnose", "id", []string{"vm", "get", parityVM, "--diagnose"}, map[string]any{"vm_id": parityVM, "diagnose": true}},
		{"vm_console", "default", "vm_id", []string{"vm", "console", parityVM}, map[string]any{"vm_id": parityVM}},
	} {
		for _, card := range []struct {
			name, field string
			valid       bool
		}{
			{"empty", `"id":"",`, false},
			{"missing", "", false},
			{"blank", `"id":"   ",`, false},
			{"foreign", foreignVMIDField, false},
			{"matching", `"id":"` + parityVM + `",`, true},
		} {
			for _, surface := range []string{"CLI", "tools-call", "stdio", "stdio-allow-project", "HTTP", "HTTP-allow-project"} {
				t.Run(tc.tool+"/"+tc.mode+"/"+card.name+"/"+surface, func(t *testing.T) {
					withVMIdentityCard(t, card.field, card.valid && tc.tool == "vm_get" && tc.mode != "light")
					var ans map[string]any
					var raw string
					var failed bool
					switch surface {
					case "CLI", "tools-call":
						args := tc.cli
						if surface == "tools-call" {
							b, err := json.Marshal(tc.args)
							if err != nil {
								t.Fatal(err)
							}
							args = []string{"tools", "call", tc.tool, "--args-json", string(b)}
						}
						if !card.valid {
							code, fields, stderr := runCLIJSONFailure(t, args...)
							if code != clerrors.ExitAPI || fields["reason"] != clerrors.CodeAPIError {
								t.Errorf("want API_ERROR, got exit %d: %s", code, stderr)
							}
							return
						}
						newProcess()
						code, out, stderr := runCLI(t, "", append([]string{"--json"}, args...)...)
						if code != 0 {
							t.Fatalf("exit %d: %s", code, stderr)
						}
						ans, raw = parseObject(out), out
					case "stdio", "stdio-allow-project":
						t.Setenv("CLOUDRU_KEY_ID", "00000000000000000000000000000000")
						t.Setenv("CLOUDRU_SECRET", "00000000000000000000000000000000")
						var flags []string
						if surface == "stdio-allow-project" {
							flags = []string{"--allow-project", pvProject}
						}
						a := callStdioTool(t, tc.tool, tc.args, flags...)
						ans, raw, failed = parseObject(a.text), a.text, a.isErr
					case "HTTP":
						ans, raw, failed = callHTTPMCPTool(t, newParityServer(), tc.tool, tc.args)
					case "HTTP-allow-project":
						ans, raw, failed = callParityMCP(t, "HTTP", tc.tool, tc.args)
					}
					if card.valid {
						if failed || ans[tc.key] != parityVM || ans["state"] != "running" {
							t.Errorf("want matching VM, got isError=%t: %s", failed, raw)
						}
					} else if !failed || ans["status"] != "error" || ans["reason"] != clerrors.CodeAPIError {
						t.Errorf("want API_ERROR, got isError=%t: %s", failed, raw)
					}
				})
			}
		}
	}
}

func TestVMIdentity_DestroyVMGetAndStatus(t *testing.T) {
	for _, tc := range []struct {
		name, tool string
		cli        []string
		args       map[string]any
	}{
		{"preview", "destroy", []string{"destroy", "--dry-run"}, map[string]any{}},
		{"confirmed", "destroy", []string{"destroy", "--yes"}, map[string]any{"vm_id": parityVM, "confirmed": true}},
		{"targeted", "destroy", []string{"vm", "delete", parityVM, "--dry-run"}, map[string]any{"vm_id": parityVM}},
		{"light", "vm_get", []string{"vm", "get", parityVM, "--light"}, map[string]any{"vm_id": parityVM, "light": true}},
		{"full", "vm_get", []string{"vm", "get", parityVM}, map[string]any{"vm_id": parityVM}},
	} {
		t.Run(tc.tool+"/"+tc.name+"/CLI", func(t *testing.T) {
			withVMIdentityCard(t, foreignVMIDField, false)
			code, fields, raw := runCLIJSONFailure(t, tc.cli...)
			if code != clerrors.ExitAPI || fields["reason"] != clerrors.CodeAPIError {
				t.Errorf("want API_ERROR, got exit %d: %s", code, raw)
			}
		})
		for _, surface := range []string{"stdio", "HTTP"} {
			t.Run(tc.tool+"/"+tc.name+"/"+surface, func(t *testing.T) {
				withVMIdentityCard(t, foreignVMIDField, false)
				ans, raw, isErr := callParityMCP(t, surface, tc.tool, tc.args)
				if !isErr || ans["status"] != "error" || ans["reason"] != clerrors.CodeAPIError {
					t.Errorf("want API_ERROR, got isError=%t: %s", isErr, raw)
				}
			})
		}
	}
	for _, field := range []string{"", `"id":"",`, `"id":"   ",`, foreignVMIDField} {
		for _, surface := range []string{"CLI", "stdio", "HTTP"} {
			t.Run("status/"+surface+"/"+field, func(t *testing.T) {
				withVMIdentityCard(t, field, false)
				var ans map[string]any
				if surface == "CLI" {
					code, fields, raw := runCLIJSONFailure(t, "status")
					ans = fields
					if code != clerrors.ExitAPI {
						t.Fatalf("status exit %d: %s", code, raw)
					}
				} else {
					var isErr bool
					ans, _, isErr = callParityMCP(t, surface, "status", map[string]any{})
					if !isErr || ans["status"] != "error" {
						t.Fatalf("want status error, got %v", ans)
					}
				}
				if ans["reason"] != clerrors.CodeAPIError || ans["cloud_checked"] != false || ans["cloud_reason"] != clerrors.CodeAPIError ||
					ans["cloud_state"] != nil || ans["vm_id"] != parityVM || ans["local_status"] != "running" {
					t.Errorf("want local status with failed cloud check: %v", ans)
				}
			})
		}
	}
}

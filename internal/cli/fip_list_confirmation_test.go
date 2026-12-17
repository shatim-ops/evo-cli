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

	"github.com/shatim-ops/evo-cli/internal/confirm"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func stubDeployUpdateList(t *testing.T, cause string, cleanReads int32) *httpBindingRoundTripper {
	t.Helper()
	w := withParityWorld(t)
	writeFile(t, "docker-compose.yml", "services:\n  web:\n    image: nginx\n    ports: ['8080:80']\n")
	sf := &state.File{Version: state.CurrentVersion, Deployments: []state.DeploymentRecord{{
		ID: "dep-no-ip", VMID: parityVM, VMName: "web", ProjectID: pvProject,
		Region: pvZone, Status: "provisioned", ComposeHash: "0000", SSHUser: "user1",
	}}}
	if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
		t.Fatal(err)
	}
	rt := stubFloatingIPList(t, w, "fip-"+parityVM, cause, 1, cleanReads)
	rt.vmID, rt.vmName, rt.primaryIface = parityVM, "web", "00000000-0000-4000-8000-000000000023"
	list := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+parityVM {
			return rt.RoundTrip(r)
		}
		return list(r)
	}
	return rt
}

func TestDeployUpdateFloatingIPList(t *testing.T) {
	for _, cause := range []string{"http_500", "conflicting_ids"} {
		// Native --yes reads the list at the gate, under the deployment
		// lock, and finally before creating the address.
		for _, tc := range []struct {
			surface    string
			cleanReads int32
		}{
			{"cli", 0}, {"cli_recheck", 1}, {"cli_before_create", 2},
			{"cli_token", 1}, {"stdio", 1}, {"stdio_attached", 1},
		} {
			t.Run(tc.surface+"/"+cause, func(t *testing.T) {
				rt := stubDeployUpdateList(t, cause, tc.cleanReads)
				if tc.surface == "stdio_attached" {
					// The VM card alone cannot replace a failed list lookup.
					rt.vmDetailResp = func(int32) (int, any) {
						return http.StatusOK, map[string]any{
							"id": parityVM, "name": "web", "state": "active",
							"interfaces": []any{map[string]any{
								"id": rt.primaryIface, "primary": true, "type": "regular", "state": "created",
								"floating_ip": map[string]any{"id": parityRecordedFIP, "name": "external", "ip_address": "203.0.113.12", "state": "in_use"},
							}},
						}
					}
				}
				checkUpdate := func(p map[string]any) {
					t.Helper()
					creates, _ := p["creates"].([]any)
					if p["update"] != true || len(creates) != 1 || creates[0] != "floating_ip" || !isValidDeployPreviewToken(p["preview_token"]) {
						t.Fatalf("expected a deploy update creating only a floating IP, got update=%v creates=%v", p["update"], creates)
					}
				}
				if tc.surface == "stdio" || tc.surface == "stdio_attached" {
					srv := mcp.New(toolEngine, "test")
					declareStateDir(srv)
					prev, _, failed := callStdioMCPTool(t, srv, "deploy", map[string]any{})
					if !failed || prev["status"] != "confirmation_required" {
						t.Fatalf("expected deploy preview, got %v", prev["status"])
					}
					checkUpdate(prev)
					checkFIPListMCPError(t, srv, "deploy", map[string]any{"confirmed": true, "preview_token": prev["preview_token"]})
				} else {
					args := []string{"deploy", "--yes"}
					if tc.surface == "cli_token" {
						newProcess()
						code, out, errOut := runCLI(t, "", "tools", "call", "deploy", "--json")
						if code != clerrors.ExitConfirmationRequired {
							t.Fatalf("expected deploy preview, exit %d: %s", code, errOut)
						}
						wrapper, _ := parseObject(out)["preview"].(map[string]any)
						prev, _ := wrapper["details"].(map[string]any)
						checkUpdate(prev)
						args = append(args, "--confirm-preview", prev["preview_token"].(string))
					}
					checkFIPListCLIError(t, args...)
				}
				if rt.fipListCalls.Load() <= tc.cleanReads {
					t.Error("did not reach the failing floating IP list")
				}
			})
		}
	}
}

// A failed first read must still bind the preview to the unchecked choice.
// Once the list recovers, a different name needs fresh consent before POST.
func TestDeployUpdateFloatingIPListRecovery(t *testing.T) {
	name := "fip-" + parityVM
	occupied := func(int32) (int, any) {
		taken := map[string]any{"id": parityRecordedFIP, "name": name, "ip_address": "203.0.113.12",
			"state": "in_use", "vm": map[string]any{"id": parityRunningVM}}
		return http.StatusOK, map[string]any{"items": []any{taken}, "total": 1}
	}
	t.Run("cli", func(t *testing.T) {
		rt := stubDeployUpdateList(t, "conflicting_ids", 0)
		first := rt.fipListResp
		rt.fipListResp = func(n int32) (int, any) {
			if n == 1 {
				return first(n)
			}
			return occupied(n)
		}
		newProcess()
		code, _, stderr := runCLI(t, "", "deploy", "--yes", "--json")
		env, ok := errorEnvelope(stderr)
		if !ok || code != clerrors.ExitConfirmationRequired || env.Reason != clerrors.CodeConfirmationRequired ||
			env.Details["floating_ip_name"] != provision.NextFIPName(name, 1) || !isValidDeployPreviewToken(env.Details["preview_token"]) {
			t.Fatalf("expected a fresh preview for the next free name, got exit=%d reason=%s name=%v", code, env.Reason, env.Details["floating_ip_name"])
		}
	})
	for _, cause := range []string{"http_500", "conflicting_ids"} {
		t.Run(cause, func(t *testing.T) {
			rt := stubDeployUpdateList(t, cause, 0)
			srv := mcp.New(toolEngine, "test")
			declareStateDir(srv)
			prev, _, failed := callStdioMCPTool(t, srv, "deploy", map[string]any{})
			token := prev["preview_token"]
			if !failed || prev["status"] != "confirmation_required" || prev["update"] != true ||
				prev["floating_ip_name_checked"] != false || !isValidDeployPreviewToken(token) {
				t.Fatalf("expected unchecked update preview, got %v", prev["status"])
			}
			rt.fipListResp = occupied
			next, _, failed := callStdioMCPTool(t, srv, "deploy", map[string]any{"confirmed": true, "preview_token": token})
			if !failed || next["status"] != "confirmation_required" || !isValidDeployPreviewToken(next["preview_token"]) ||
				next["preview_token"] == token || next["floating_ip_name"] != provision.NextFIPName(name, 1) {
				t.Fatalf("expected new consent for the next free name, got status=%v name=%v", next["status"], next["floating_ip_name"])
			}
		})
	}
}

func TestProvisionFloatingIPList(t *testing.T) {
	t.Run("cli_failed_initial_lookup", func(t *testing.T) {
		w := withParityWorld(t)
		stubFloatingIPList(t, w, provision.DefaultBootFIPName("app"), "http_500", -1, 0)
		checkFIPListCLIError(t, "vm", "create", "app", "--yes")
	})
	for _, surface := range []string{"cli", "cli_prompt", "stdio"} {
		for _, cause := range []string{"http_500", "conflicting_ids"} {
			t.Run(surface+"/"+cause, func(t *testing.T) {
				w := withParityWorld(t)
				name := provision.DefaultBootFIPName("app")
				rt := stubFloatingIPList(t, w, name, cause, 1, 1)
				switch surface {
				case "stdio":
					srv := mcp.New(toolEngine, "test")
					declareStateDir(srv)
					prev := provisionListPreview(t, srv, name, true)
					checkFIPListMCPError(t, srv, "provision", map[string]any{
						"name": "app", "ports": []string{"8080"}, "confirmed": true, "preview_token": prev,
					})
				case "cli_prompt":
					// vm create forwards the preview token after an interactive yes.
					oldTTY, oldIn := confirm.StdinIsTTY, confirm.Stdin
					confirm.StdinIsTTY = func() bool { return true }
					confirm.Stdin = strings.NewReader("y\n")
					t.Cleanup(func() { confirm.StdinIsTTY, confirm.Stdin = oldTTY, oldIn })
					checkFIPListCLIError(t, "vm", "create", "app", "--port", "8080")
				case "cli":
					// --yes alone keeps the first read as the anchor for the confirmed call.
					checkFIPListCLIError(t, "vm", "create", "app", "--port", "8080", "--yes")
				}
				if rt.fipListCalls.Load() < 2 {
					t.Error("expected a clean preview followed by a failed list")
				}
			})
		}
	}
	t.Run("unchecked_preview", func(t *testing.T) {
		w := withParityWorld(t)
		name := provision.DefaultBootFIPName("app")
		stubFloatingIPList(t, w, name, "http_500", -1, 0)
		provisionListPreview(t, nil, name, false)
		srv := mcp.New(toolEngine, "test")
		declareStateDir(srv)
		provisionListPreview(t, srv, name, false)
	})
	t.Run("name_taken", func(t *testing.T) {
		w := withParityWorld(t)
		name := provision.DefaultBootFIPName("app")
		stubFloatingIPList(t, w, name, "name_taken", -1, 1)
		srv := mcp.New(toolEngine, "test")
		declareStateDir(srv)
		token := provisionListPreview(t, srv, name, true)
		answer, _, failed := callStdioMCPTool(t, srv, "provision", map[string]any{
			"name": "app", "ports": []string{"8080"}, "confirmed": true, "preview_token": token,
		})
		if !failed || answer["status"] != "confirmation_required" || !isValidScopedPreviewToken(answer["preview_token"]) || answer["preview_token"] == token {
			t.Fatalf("expected fresh consent for a changed name, got %v", answer["status"])
		}
		checkProvisionListName(t, answer, provision.NextFIPName(name, 1), true)
	})
}

func provisionListPreview(t *testing.T, srv *mcp.Server, name string, checked bool) string {
	t.Helper()
	var prev map[string]any
	if srv == nil {
		newProcess()
		code, out, errOut := runCLI(t, "", "vm", "create", "app", "--port", "8080", "--dry-run", "--json")
		var ok bool
		if prev, ok = dryRunDetails(out); code != 0 || !ok {
			t.Fatalf("expected dry run, exit %d: %s", code, errOut)
		}
	} else {
		var failed bool
		prev, _, failed = callStdioMCPTool(t, srv, "provision", map[string]any{"name": "app", "ports": []string{"8080"}})
		if !failed || prev["status"] != "confirmation_required" {
			t.Fatalf("expected provision preview, got %v", prev["status"])
		}
	}
	if !isValidScopedPreviewToken(prev["preview_token"]) {
		t.Fatal("expected provision preview token")
	}
	checkProvisionListName(t, prev, name, checked)
	return prev["preview_token"].(string)
}

func checkProvisionListName(t *testing.T, answer map[string]any, name string, checked bool) {
	t.Helper()
	preview, _ := answer["preview"].(map[string]any)
	items, _ := preview["params"].([]any)
	fields := map[string]any{}
	for _, item := range items {
		entry, _ := item.(map[string]any)
		key, _ := entry["key"].(string)
		fields[key] = entry["value"]
	}
	gotChecked := fields["floating_ip_name_checked"] != false
	if fields["floating_ip_name"] != name || gotChecked != checked {
		t.Errorf("expected floating IP %q (checked=%t), got %v", name, checked, fields)
	}
}

func checkFIPListCLIError(t *testing.T, args ...string) {
	t.Helper()
	newProcess()
	code, out, errOut := runCLI(t, "", append(args, "--json")...)
	// No terminal echoes the simulated reply or its newline.
	if _, after, prompted := strings.Cut(errOut, confirm.Prompt()); prompted {
		errOut = after
	}
	if args[0] == "vm" && slices.Contains(args, "--yes") && (!json.Valid([]byte(errOut)) || strings.Contains(errOut, "preview_token") || strings.Contains(errOut, `"confirmed"`)) {
		t.Error("vm create should issue just one JSON error without a stale preview")
	}
	env, ok := errorEnvelope(errOut)
	if !ok || code != clerrors.ExitAPI || env.Code != clerrors.ExitAPI || env.Reason != clerrors.CodeAPIError ||
		strings.TrimSpace(out) != "" || env.Details["preview_token"] != nil || env.Details["warning"] != nil ||
		strings.Contains(env.Message, "changed since the previous preview") || strings.Contains(env.Message, "previous preview expired") {
		t.Errorf("expected API_ERROR without a new prompt, exit=%d code=%d reason=%s message=%s", code, env.Code, env.Reason, env.Message)
	}
}

func checkFIPListMCPError(t *testing.T, srv *mcp.Server, tool string, args map[string]any) {
	t.Helper()
	ans, _, failed := callStdioMCPTool(t, srv, tool, args)
	if !failed || ans["status"] != "error" || ans["reason"] != clerrors.CodeAPIError || ans["preview_token"] != nil || ans["warning"] != nil {
		t.Errorf("expected API_ERROR without a new prompt, isError=%t status=%v reason=%v warning=%v", failed, ans["status"], ans["reason"], ans["warning"])
	}
}

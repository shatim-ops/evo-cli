// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

type httpBindingRoundTripper struct {
	vmID         string
	otherVMID    string
	vmName       string
	primaryIface string
	secondIface  string
	foreignIface string
	fipID        string
	fipName      string
	fipIP        string

	// Configurable response builders (nil uses defaults).
	vmDetailResp func(call int32) (int, any)
	fipListResp  func(call int32) (int, any)
	fipGetResp   func(call int32) (int, any)

	vmDetailCalls atomic.Int32
	fipListCalls  atomic.Int32
	fipGetCalls   atomic.Int32

	vmPosts     atomic.Int32
	fipPosts    atomic.Int32
	fipPuts     atomic.Int32
	sgRulePosts atomic.Int32
	attached    atomic.Bool
}

func (rt *httpBindingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	jsonResp := func(status int, payload any) *http.Response {
		b, _ := json.Marshal(payload)
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(bytes.NewReader(b)),
			Request:    req,
		}
	}
	p := req.URL.Path
	switch {
	case req.Method == http.MethodPost && p == "/api/v1/vms":
		rt.vmPosts.Add(1)
		return jsonResp(http.StatusOK, map[string]any{"id": rt.vmID, "name": rt.vmName, "state": "active"}), nil
	case req.Method == http.MethodGet && p == "/api/v1/vms":
		return jsonResp(http.StatusOK, map[string]any{
			"items": []map[string]any{{
				"id":           rt.vmID,
				"name":         rt.vmName,
				"state":        "active",
				"created_time": time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
			}},
			"total": 1,
		}), nil
	case req.Method == http.MethodGet && p == "/api/v1/vms/"+rt.vmID:
		n := rt.vmDetailCalls.Add(1)
		if rt.vmDetailResp != nil {
			status, payload := rt.vmDetailResp(n)
			return jsonResp(status, payload), nil
		}
		ifaces := []map[string]any{{
			"id":      rt.primaryIface,
			"primary": true,
			"type":    "regular",
			"state":   "created",
		}}
		if rt.secondIface != "" {
			ifaces = append(ifaces, map[string]any{
				"id":      rt.secondIface,
				"primary": false,
				"type":    "regular",
				"state":   "created",
			})
		}
		return jsonResp(http.StatusOK, map[string]any{
			"id":         rt.vmID,
			"name":       rt.vmName,
			"state":      "active",
			"interfaces": ifaces,
		}), nil
	case req.Method == http.MethodGet && p == "/api/v1/floating-ips":
		n := rt.fipListCalls.Add(1)
		if rt.fipListResp != nil {
			status, payload := rt.fipListResp(n)
			return jsonResp(status, payload), nil
		}
		return jsonResp(http.StatusOK, map[string]any{"items": []any{}, "total": 0}), nil
	case req.Method == http.MethodGet && p == "/api/v1/floating-ips/"+rt.fipID:
		n := rt.fipGetCalls.Add(1)
		if rt.fipGetResp != nil {
			status, payload := rt.fipGetResp(n)
			return jsonResp(status, payload), nil
		}
		return jsonResp(http.StatusOK, map[string]any{
			"id":         rt.fipID,
			"name":       rt.fipName,
			"ip_address": rt.fipIP,
			"state":      "available",
		}), nil
	case req.Method == http.MethodPost && p == "/api/v1/floating-ips":
		rt.fipPosts.Add(1)
		return jsonResp(http.StatusOK, map[string]any{
			"id":         "00000000-0000-4000-8000-000000009991",
			"name":       rt.fipName + "-r1",
			"ip_address": "203.0.113.250",
			"state":      "in_use",
			"vm":         map[string]any{"id": rt.vmID},
			"interface":  map[string]any{"id": rt.primaryIface},
		}), nil
	case req.Method == http.MethodPut && p == "/api/v1/floating-ips/"+rt.fipID:
		rt.fipPuts.Add(1)
		rt.attached.Store(true)
		return jsonResp(http.StatusOK, map[string]any{
			"id":         rt.fipID,
			"name":       rt.fipName,
			"ip_address": rt.fipIP,
			"state":      "in_use",
			"vm":         map[string]any{"id": rt.vmID},
			"interface":  map[string]any{"id": rt.primaryIface},
		}), nil
	case req.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/security-groups"):
		return jsonResp(http.StatusOK, map[string]any{"items": []any{}, "total": 0}), nil
	case req.Method == http.MethodPost && strings.Contains(p, "/rules"):
		rt.sgRulePosts.Add(1)
		return jsonResp(http.StatusOK, map[string]any{"id": "rule-1"}), nil
	default:
		return jsonResp(http.StatusNotFound, map[string]any{"message": "not found"}), nil
	}
}

func (rt *httpBindingRoundTripper) assertZeroMutations(t *testing.T, label string) {
	t.Helper()
	if rt.vmPosts.Load() != 0 || rt.fipPosts.Load() != 0 || rt.fipPuts.Load() != 0 || rt.sgRulePosts.Load() != 0 {
		t.Fatalf("%s: unexpected writes: POST VM=%d POST FIP=%d PUT FIP=%d POST SG=%d, want 0/0/0/0",
			label, rt.vmPosts.Load(), rt.fipPosts.Load(), rt.fipPuts.Load(), rt.sgRulePosts.Load())
	}
}

func installHTTPRoundTripper(t *testing.T, rt http.RoundTripper) {
	t.Helper()
	stoppedClock(t)
	adapter := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "https://compute.fixture.invalid")
	base := toolEngine
	toolEngine = func(over map[string]any) (*engine.Engine, error) {
		e, err := base(over)
		if err != nil {
			return nil, err
		}
		e.Cloud = adapter
		return e, nil
	}
	t.Cleanup(func() { toolEngine = base })
}

func shortenSSHWait(t *testing.T) {
	t.Helper()
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return errors.New("test no dial") }
	t.Cleanup(func() {
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})
}

// Over the real HTTP CloudRuAdapter, if preflight reads confirm the target VM
// and a later GET /api/v1/vms/{id} before AttachFloatingIP returns a different
// VM ID with a foreign primary interface, both CLI and MCP must stop with
// API_ERROR and 0 POST VM / 0 POST FIP / 0 PUT FIP / 0 POST SG.
func TestCLIAndMCP_HTTPVMDetailLateIDMismatch_ZeroMutations(t *testing.T) {
	shortenSSHWait(t)

	const (
		vmID         = "00000000-0000-4000-8000-000000001101"
		otherVMID    = "00000000-0000-4000-8000-000000001109"
		primaryIface = "00000000-0000-4000-8000-000000001111"
		foreignIface = "00000000-0000-4000-8000-000000001199"
		fipID        = "00000000-0000-4000-8000-000000001121"
	)

	for _, surface := range []string{"cli", "mcp"} {
		t.Run(surface, func(t *testing.T) {
			world := withParityWorld(t)
			plan := makeCLIDeployPlan(t, world.dir, "plan-110111011101", "late-vm-swap", true, []int{80, 443, 8080})
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          plan.VM.Name,
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
				PlanID:          plan.PlanID,
				Source:          state.SourceDeployApply,
				ProjectID:       pvProject,
				Region:          pvZone,
				Status:          "creating",
				CreatedAt:       time.Now().Add(-time.Minute),
			})
			if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
				t.Fatal(err)
			}

			// Swap on the final GET /api/v1/vms/{id} inside ensureFloatingIP right
			// before AttachFloatingIP, after preflight GetVM/GetVMDetail reads
			// have already confirmed vmID.
			// CLI --yes: preview (GetVM + GetVMDetail), applyWithPlanLock (GetVM + GetVMDetail),
			// ApplyWithOptions (GetVM), ensureFloatingIP (GetVMDetail #6).
			// MCP confirmed: applyWithPlanLock (GetVM + GetVMDetail), ApplyWithOptions (GetVM),
			// ensureFloatingIP (GetVMDetail #4).
			swapAt := int32(4)
			if surface == "cli" {
				swapAt = 6
			}
			rt := &httpBindingRoundTripper{
				vmID:         vmID,
				otherVMID:    otherVMID,
				vmName:       plan.VM.Name,
				primaryIface: primaryIface,
				foreignIface: foreignIface,
				fipID:        fipID,
				fipName:      plan.VM.Name + "-fip",
				fipIP:        "203.0.113.111",
			}
			rt.vmDetailResp = func(call int32) (int, any) {
				if call >= swapAt {
					return http.StatusOK, map[string]any{
						"id":    otherVMID,
						"name":  "foreign-vm",
						"state": "active",
						"interfaces": []map[string]any{{
							"id":      foreignIface,
							"primary": true,
							"type":    "regular",
							"state":   "created",
						}},
					}
				}
				return http.StatusOK, map[string]any{
					"id":    vmID,
					"name":  plan.VM.Name,
					"state": "active",
					"interfaces": []map[string]any{{
						"id":      primaryIface,
						"primary": true,
						"type":    "regular",
						"state":   "created",
					}},
				}
			}
			rt.fipListResp = func(int32) (int, any) {
				return http.StatusOK, map[string]any{
					"items": []map[string]any{{
						"id":         fipID,
						"name":       plan.VM.Name + "-fip",
						"ip_address": "203.0.113.111",
						"state":      "available",
					}},
					"total": 1,
				}
			}
			installHTTPRoundTripper(t, rt)

			if surface == "cli" {
				newProcess()
				code, out, errOut := runCLI(t, "", "deploy", "apply", plan.PlanID, "--vm-id", vmID, "--yes", "--json")
				if code != clerrors.ExitAPI {
					t.Fatalf("CLI exit=%d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitAPI, out, errOut)
				}
				env := parseLastJSONLine(t, errOut)
				if env.Error.Reason != clerrors.CodeAPIError {
					t.Fatalf("CLI reason=%q, want %q\nstderr=%s", env.Error.Reason, clerrors.CodeAPIError, errOut)
				}
			} else {
				reg := tools.New(func(o map[string]any) (*engine.Engine, error) { return toolEngine(o) })
				reg.SetStateDir(world.dir)
				tl, _ := reg.Lookup("deploy_apply")
				text, isErr := tl.Handler(context.Background(), map[string]any{
					"plan_id":   plan.PlanID,
					"vm_id":     vmID,
					"confirmed": true,
				})
				if !isErr {
					t.Fatalf("MCP succeeded unexpectedly: %s", text)
				}
				var obj map[string]any
				if err := json.Unmarshal([]byte(text), &obj); err != nil {
					t.Fatalf("decode MCP response: %v (%s)", err, text)
				}
				if obj["reason"] != clerrors.CodeAPIError {
					t.Fatalf("MCP reason=%v, want %q (%s)", obj["reason"], clerrors.CodeAPIError, text)
				}
			}
			if rt.vmDetailCalls.Load() < swapAt {
				t.Fatalf("vmDetailCalls=%d, expected late swap at call >= %d", rt.vmDetailCalls.Load(), swapAt)
			}
			rt.assertZeroMutations(t, "late_vm_detail_mismatch/"+surface)
		})
	}
}

// Over the real HTTP CloudRuAdapter, when VMDetail carries a nested floating_ip
// without state/status, ListFloatingIPs is empty, and GetFloatingIP returns a
// self-contradictory card (target VM + interface absent from VMDetail), both
// CLI and MCP (with 3 ports) must fail with API_ERROR and 0 Attach / 0 SG.
func TestCLIAndMCP_HTTPNestedFIPNoState_ContradictoryFullCard_ZeroMutations(t *testing.T) {
	shortenSSHWait(t)

	const (
		vmID         = "00000000-0000-4000-8000-000000001201"
		primaryIface = "00000000-0000-4000-8000-000000001211"
		absentIface  = "00000000-0000-4000-8000-000000001299"
		fipID        = "00000000-0000-4000-8000-000000001221"
		fipIP        = "203.0.113.121"
	)

	for _, timing := range []string{"immediate", "late_in_apply"} {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run(timing+"/"+surface, func(t *testing.T) {
				world := withParityWorld(t)
				plan := makeCLIDeployPlan(t, world.dir, "plan-120112011201", "nested-nostate", true, []int{80, 443, 8080})
				sf := &state.File{Version: state.CurrentVersion}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:              vmID,
					VMID:            vmID,
					VMName:          plan.VM.Name,
					FloatingIPID:    fipID,
					FloatingIPOwned: true,
					PlanID:          plan.PlanID,
					Source:          state.SourceDeployApply,
					ProjectID:       pvProject,
					Region:          pvZone,
					Status:          "creating",
					CreatedAt:       time.Now().Add(-time.Minute),
				})
				if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
					t.Fatal(err)
				}

				contradictAt := int32(1)
				if timing == "late_in_apply" {
					if surface == "cli" {
						contradictAt = 3
					} else {
						contradictAt = 2
					}
				}
				rt := &httpBindingRoundTripper{
					vmID:         vmID,
					vmName:       plan.VM.Name,
					primaryIface: primaryIface,
					fipID:        fipID,
					fipName:      plan.VM.Name + "-fip",
					fipIP:        fipIP,
				}
				rt.vmDetailResp = func(int32) (int, any) {
					return http.StatusOK, map[string]any{
						"id":    vmID,
						"name":  plan.VM.Name,
						"state": "active",
						"interfaces": []map[string]any{{
							"id":      primaryIface,
							"primary": true,
							"type":    "regular",
							"state":   "created",
							"floating_ip": map[string]any{
								"id":         fipID,
								"ip_address": fipIP,
							},
						}},
					}
				}
				rt.fipListResp = func(int32) (int, any) {
					return http.StatusOK, map[string]any{"items": []any{}, "total": 0}
				}
				rt.fipGetResp = func(call int32) (int, any) {
					if call < contradictAt {
						return http.StatusOK, map[string]any{
							"id":         fipID,
							"name":       plan.VM.Name + "-fip",
							"ip_address": fipIP,
							"state":      "in_use",
							"vm":         map[string]any{"id": vmID},
							"interface":  map[string]any{"id": primaryIface},
						}
					}
					return http.StatusOK, map[string]any{
						"id":         fipID,
						"name":       plan.VM.Name + "-fip",
						"ip_address": fipIP,
						"state":      "in_use",
						"vm":         map[string]any{"id": vmID},
						"interface":  map[string]any{"id": absentIface},
					}
				}
				installHTTPRoundTripper(t, rt)

				if surface == "cli" {
					newProcess()
					code, out, errOut := runCLI(t, "", "deploy", "apply", plan.PlanID, "--vm-id", vmID, "--yes", "--json")
					if code != clerrors.ExitAPI {
						t.Fatalf("CLI exit=%d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitAPI, out, errOut)
					}
					env := parseLastJSONLine(t, errOut)
					if env.Error.Reason != clerrors.CodeAPIError {
						t.Fatalf("CLI reason=%q, want %q\nstderr=%s", env.Error.Reason, clerrors.CodeAPIError, errOut)
					}
				} else {
					reg := tools.New(func(o map[string]any) (*engine.Engine, error) { return toolEngine(o) })
					reg.SetStateDir(world.dir)
					tl, _ := reg.Lookup("deploy_apply")
					text, isErr := tl.Handler(context.Background(), map[string]any{
						"plan_id":   plan.PlanID,
						"vm_id":     vmID,
						"confirmed": true,
					})
					if !isErr {
						t.Fatalf("MCP succeeded unexpectedly: %s", text)
					}
					var obj map[string]any
					if err := json.Unmarshal([]byte(text), &obj); err != nil {
						t.Fatalf("decode MCP response: %v (%s)", err, text)
					}
					if obj["reason"] != clerrors.CodeAPIError {
						t.Fatalf("MCP reason=%v, want %q (%s)", obj["reason"], clerrors.CodeAPIError, text)
					}
				}
				rt.assertZeroMutations(t, "nested_nostate/"+timing+"/"+surface)
			})
		}
	}
}

// Over the real HTTP CloudRuAdapter, a single FIP card whose top-level vm.id
// matches the target VM while interface.vm_id, interface.vm.id, or
// interface.nat_gateway points elsewhere must fail with API_ERROR and 0/0/0/0
// writes in both CLI and MCP, whereas a consistent control card succeeds.
func TestCLIAndMCP_HTTPFIPCardNestedOwnerConflict_ZeroMutations(t *testing.T) {
	shortenSSHWait(t)

	const (
		vmID         = "00000000-0000-4000-8000-000000001301"
		otherVMID    = "00000000-0000-4000-8000-000000001309"
		natID        = "00000000-0000-4000-8000-000000001390"
		primaryIface = "00000000-0000-4000-8000-000000001311"
		fipID        = "00000000-0000-4000-8000-000000001321"
		fipIP        = "203.0.113.131"
	)

	cases := []struct {
		name    string
		iface   map[string]any
		wantErr bool
	}{
		{
			name:    "vm_id_vs_interface_vm_id",
			iface:   map[string]any{"id": primaryIface, "vm_id": otherVMID},
			wantErr: true,
		},
		{
			name:    "vm_id_vs_interface_vm_obj",
			iface:   map[string]any{"id": primaryIface, "vm": map[string]any{"id": otherVMID}},
			wantErr: true,
		},
		{
			name:    "vm_id_vs_interface_nat_gateway",
			iface:   map[string]any{"id": primaryIface, "nat_gateway": map[string]any{"id": natID}},
			wantErr: true,
		},
		{
			name:    "consistent_control",
			iface:   map[string]any{"id": primaryIface, "vm_id": vmID, "vm": map[string]any{"id": vmID}},
			wantErr: false,
		},
	}

	for _, tc := range cases {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run(tc.name+"/"+surface, func(t *testing.T) {
				world := withParityWorld(t)
				plan := makeCLIDeployPlan(t, world.dir, "plan-130113011301", "owner-refs", true, []int{80, 443})
				sf := &state.File{Version: state.CurrentVersion}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:              vmID,
					VMID:            vmID,
					VMName:          plan.VM.Name,
					FloatingIPID:    fipID,
					FloatingIPOwned: true,
					PlanID:          plan.PlanID,
					Source:          state.SourceDeployApply,
					ProjectID:       pvProject,
					Region:          pvZone,
					Status:          "creating",
					CreatedAt:       time.Now().Add(-time.Minute),
				})
				if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
					t.Fatal(err)
				}

				card := map[string]any{
					"id":         fipID,
					"name":       plan.VM.Name + "-fip",
					"ip_address": fipIP,
					"state":      "in_use",
					"vm":         map[string]any{"id": vmID},
					"interface":  tc.iface,
				}
				rt := &httpBindingRoundTripper{
					vmID:         vmID,
					vmName:       plan.VM.Name,
					primaryIface: primaryIface,
					fipID:        fipID,
					fipName:      plan.VM.Name + "-fip",
					fipIP:        fipIP,
					fipListResp: func(int32) (int, any) {
						return http.StatusOK, map[string]any{"items": []any{card}, "total": 1}
					},
					fipGetResp: func(int32) (int, any) {
						return http.StatusOK, card
					},
				}
				installHTTPRoundTripper(t, rt)

				if surface == "cli" {
					newProcess()
					code, out, errOut := runCLI(t, "", "deploy", "apply", plan.PlanID, "--vm-id", vmID, "--yes", "--json")
					if tc.wantErr {
						if code != clerrors.ExitAPI {
							t.Fatalf("CLI exit=%d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitAPI, out, errOut)
						}
						env := parseLastJSONLine(t, errOut)
						if env.Error.Reason != clerrors.CodeAPIError {
							t.Fatalf("CLI reason=%q, want %q\nstderr=%s", env.Error.Reason, clerrors.CodeAPIError, errOut)
						}
						rt.assertZeroMutations(t, tc.name+"/cli")
					} else {
						if code != 0 {
							t.Fatalf("CLI control exit=%d, want 0\nstdout=%s\nstderr=%s", code, out, errOut)
						}
					}
				} else {
					reg := tools.New(func(o map[string]any) (*engine.Engine, error) { return toolEngine(o) })
					reg.SetStateDir(world.dir)
					tl, _ := reg.Lookup("deploy_apply")
					text, isErr := tl.Handler(context.Background(), map[string]any{
						"plan_id":   plan.PlanID,
						"vm_id":     vmID,
						"confirmed": true,
					})
					var obj map[string]any
					if err := json.Unmarshal([]byte(text), &obj); err != nil {
						t.Fatalf("decode MCP response: %v (%s)", err, text)
					}
					if tc.wantErr {
						if !isErr || obj["reason"] != clerrors.CodeAPIError {
							t.Fatalf("MCP got isErr=%v reason=%v, want API_ERROR (%s)", isErr, obj["reason"], text)
						}
						rt.assertZeroMutations(t, tc.name+"/mcp")
					} else {
						if isErr || obj["status"] != "running" {
							t.Fatalf("MCP control got isErr=%v status=%v, want running (%s)", isErr, obj["status"], text)
						}
					}
				}
			})
		}
	}
}

// Over the real HTTP CloudRuAdapter with port 8080, preview and execution must
// agree on primary and valid secondary interfaces (with or without a nested
// floating_ip on VMDetail), while an unknown interface absent from VMDetail
// must fail with API_ERROR and 0/0/0/0 writes.
func TestCLIAndMCP_HTTPSecondaryInterfaceBinding_PreviewAndApplyParity(t *testing.T) {
	shortenSSHWait(t)

	const (
		vmID         = "00000000-0000-4000-8000-000000001401"
		primaryIface = "00000000-0000-4000-8000-000000001411"
		secondIface  = "00000000-0000-4000-8000-000000001412"
		unknownIface = "00000000-0000-4000-8000-000000001499"
		fipID        = "00000000-0000-4000-8000-000000001421"
		fipIP        = "203.0.113.141"
	)

	cases := []struct {
		name        string
		boundIface  string
		nestedOnSec bool
		wantAPIIdx  bool
	}{
		{name: "primary_without_nested_fip", boundIface: primaryIface, nestedOnSec: false, wantAPIIdx: false},
		{name: "secondary_with_nested_fip", boundIface: secondIface, nestedOnSec: true, wantAPIIdx: false},
		{name: "secondary_without_nested_fip", boundIface: secondIface, nestedOnSec: false, wantAPIIdx: false},
		{name: "unknown_interface_absent_from_vm", boundIface: unknownIface, nestedOnSec: false, wantAPIIdx: true},
	}

	for _, tc := range cases {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run(tc.name+"/"+surface, func(t *testing.T) {
				world := withParityWorld(t)
				plan := makeCLIDeployPlan(t, world.dir, "plan-140114011401", "sec-iface-vm", true, []int{8080})
				sf := &state.File{Version: state.CurrentVersion}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:              vmID,
					VMID:            vmID,
					VMName:          plan.VM.Name,
					FloatingIPID:    fipID,
					FloatingIPOwned: true,
					PlanID:          plan.PlanID,
					Source:          state.SourceDeployApply,
					ProjectID:       pvProject,
					Region:          pvZone,
					Status:          "creating",
					CreatedAt:       time.Now().Add(-time.Minute),
				})
				if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
					t.Fatal(err)
				}

				card := map[string]any{
					"id":         fipID,
					"name":       plan.VM.Name + "-fip",
					"ip_address": fipIP,
					"state":      "in_use",
					"vm":         map[string]any{"id": vmID},
					"interface":  map[string]any{"id": tc.boundIface},
				}
				rt := &httpBindingRoundTripper{
					vmID:         vmID,
					vmName:       plan.VM.Name,
					primaryIface: primaryIface,
					secondIface:  secondIface,
					fipID:        fipID,
					fipName:      plan.VM.Name + "-fip",
					fipIP:        fipIP,
					vmDetailResp: func(int32) (int, any) {
						sec := map[string]any{
							"id":      secondIface,
							"primary": false,
							"type":    "regular",
							"state":   "created",
						}
						if tc.nestedOnSec {
							sec["floating_ip"] = map[string]any{
								"id":         fipID,
								"name":       plan.VM.Name + "-fip",
								"ip_address": fipIP,
								"state":      "in_use",
							}
						}
						return http.StatusOK, map[string]any{
							"id":    vmID,
							"name":  plan.VM.Name,
							"state": "active",
							"interfaces": []map[string]any{
								{"id": primaryIface, "primary": true, "type": "regular", "state": "created"},
								sec,
							},
						}
					},
					fipListResp: func(int32) (int, any) {
						return http.StatusOK, map[string]any{"items": []any{card}, "total": 1}
					},
					fipGetResp: func(int32) (int, any) {
						return http.StatusOK, card
					},
				}
				installHTTPRoundTripper(t, rt)

				if surface == "cli" {
					// Preview (--dry-run --json)
					newProcess()
					pCode, pOut, pErr := runCLI(t, "", "deploy", "apply", plan.PlanID, "--vm-id", vmID, "--dry-run", "--json")
					if tc.wantAPIIdx {
						if pCode != clerrors.ExitAPI {
							t.Fatalf("CLI preview exit=%d, want %d\nstdout=%s\nstderr=%s", pCode, clerrors.ExitAPI, pOut, pErr)
						}
						newProcess()
						aCode, aOut, aErr := runCLI(t, "", "deploy", "apply", plan.PlanID, "--vm-id", vmID, "--yes", "--json")
						if aCode != clerrors.ExitAPI {
							t.Fatalf("CLI apply exit=%d, want %d\nstdout=%s\nstderr=%s", aCode, clerrors.ExitAPI, aOut, aErr)
						}
						rt.assertZeroMutations(t, tc.name+"/cli")
						return
					}
					if pCode != 0 {
						t.Fatalf("CLI preview exit=%d, want 0\nstdout=%s\nstderr=%s", pCode, pOut, pErr)
					}
					if !strings.Contains(pOut, `"floating_ip_action": "attached"`) && !strings.Contains(pOut, `"floating_ip_action":"attached"`) {
						t.Fatalf("CLI preview missing floating_ip_action=attached:\n%s", pOut)
					}

					// Apply (--yes --json)
					newProcess()
					aCode, aOut, aErr := runCLI(t, "", "deploy", "apply", plan.PlanID, "--vm-id", vmID, "--yes", "--json")
					if aCode != 0 {
						t.Fatalf("CLI apply exit=%d, want 0\nstdout=%s\nstderr=%s", aCode, aOut, aErr)
					}
					var res map[string]any
					if err := json.Unmarshal([]byte(aOut), &res); err != nil {
						t.Fatalf("decode CLI apply: %v\n%s", err, aOut)
					}
					if res["status"] != "running" {
						t.Fatalf("CLI apply status=%v, want running\n%s", res["status"], aOut)
					}
					if rt.fipPosts.Load() != 0 || rt.fipPuts.Load() != 0 {
						t.Fatalf("CLI apply writes: POST FIP=%d PUT FIP=%d, want 0/0", rt.fipPosts.Load(), rt.fipPuts.Load())
					}
				} else {
					reg := tools.New(func(o map[string]any) (*engine.Engine, error) { return toolEngine(o) })
					reg.SetStateDir(world.dir)
					tl, _ := reg.Lookup("deploy_apply")

					// Preview
					pText, pIsErr := tl.Handler(context.Background(), map[string]any{
						"plan_id": plan.PlanID,
						"vm_id":   vmID,
					})
					var pObj map[string]any
					if err := json.Unmarshal([]byte(pText), &pObj); err != nil {
						t.Fatalf("decode MCP preview: %v (%s)", err, pText)
					}
					if tc.wantAPIIdx {
						if !pIsErr || pObj["reason"] != clerrors.CodeAPIError {
							t.Fatalf("MCP preview got isErr=%v reason=%v, want API_ERROR (%s)", pIsErr, pObj["reason"], pText)
						}
						aText, aIsErr := tl.Handler(context.Background(), map[string]any{
							"plan_id":   plan.PlanID,
							"vm_id":     vmID,
							"confirmed": true,
						})
						var aObj map[string]any
						_ = json.Unmarshal([]byte(aText), &aObj)
						if !aIsErr || aObj["reason"] != clerrors.CodeAPIError {
							t.Fatalf("MCP apply got isErr=%v reason=%v, want API_ERROR (%s)", aIsErr, aObj["reason"], aText)
						}
						rt.assertZeroMutations(t, tc.name+"/mcp")
						return
					}
					pm, _ := pObj["preview"].(map[string]any)
					if pm["floating_ip_action"] != "attached" {
						t.Fatalf("MCP preview floating_ip_action=%v, want attached (%s)", pm["floating_ip_action"], pText)
					}
					tok, _ := pObj["preview_token"].(string)

					// Apply
					aText, aIsErr := tl.Handler(context.Background(), map[string]any{
						"plan_id":       plan.PlanID,
						"vm_id":         vmID,
						"confirmed":     true,
						"preview_token": tok,
					})
					var aObj map[string]any
					if err := json.Unmarshal([]byte(aText), &aObj); err != nil {
						t.Fatalf("decode MCP apply: %v (%s)", err, aText)
					}
					if aIsErr || aObj["status"] != "running" {
						t.Fatalf("MCP apply got isErr=%v status=%v, want running (%s)", aIsErr, aObj["status"], aText)
					}
					if rt.fipPosts.Load() != 0 || rt.fipPuts.Load() != 0 {
						t.Fatalf("MCP apply writes: POST FIP=%d PUT FIP=%d, want 0/0", rt.fipPosts.Load(), rt.fipPuts.Load())
					}
				}
			})
		}
	}
}

// Two sequential plans P1 -> P2 for the same existing VM in state.json (with
// recorded floating_ip_id and floating_ip_owned=true from P1): adopting the VM
// under P2 must recover and verify oldFIPID across free (reuse, 0 second POST
// FIP, preserve ID), attached, foreign, empty-list contradictory GetFloatingIP
// (API_ERROR, 0/0/0/0), and GetFloatingIP error (unchecked preview, API_ERROR
// on apply, 0/0/0/0).
func TestCLIAndMCP_HTTPPlanIDChange_PreservesRecordedOwnedFIP(t *testing.T) {
	shortenSSHWait(t)

	const (
		vmID         = "00000000-0000-4000-8000-000000001501"
		otherVMID    = "00000000-0000-4000-8000-000000001509"
		primaryIface = "00000000-0000-4000-8000-000000001511"
		unknownIface = "00000000-0000-4000-8000-000000001599"
		oldFIPID     = "00000000-0000-4000-8000-000000001521"
		oldFIPIP     = "203.0.113.151"
	)

	scenarios := []string{"free", "attached", "foreign", "empty_list_contradictory_get", "get_error"}

	for _, scenario := range scenarios {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run(scenario+"/"+surface, func(t *testing.T) {
				world := withParityWorld(t)
				plan1ID := "plan-151115111511"
				plan2 := makeCLIDeployPlan(t, world.dir, "plan-152215221522", "plan-switch-vm", true, []int{80, 443})

				// Seed unfinished deployment created under plan1 with its own billed floating IP.
				sf := &state.File{Version: state.CurrentVersion}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:              vmID,
					VMID:            vmID,
					VMName:          plan2.VM.Name,
					FloatingIPID:    oldFIPID,
					FloatingIPOwned: true,
					PlanID:          plan1ID,
					Source:          state.SourceDeployApply,
					ProjectID:       pvProject,
					Region:          pvZone,
					Status:          "creating",
					CreatedAt:       time.Now().Add(-2 * time.Minute),
				})
				if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
					t.Fatal(err)
				}

				rt := &httpBindingRoundTripper{
					vmID:         vmID,
					otherVMID:    otherVMID,
					vmName:       plan2.VM.Name,
					primaryIface: primaryIface,
					fipID:        oldFIPID,
					fipName:      plan2.VM.Name + "-fip",
					fipIP:        oldFIPIP,
				}
				switch scenario {
				case "free":
					rt.fipListResp = func(int32) (int, any) {
						card := map[string]any{"id": oldFIPID, "name": rt.fipName, "ip_address": oldFIPIP, "state": "available"}
						if rt.attached.Load() {
							card["state"] = "in_use"
							card["vm"] = map[string]any{"id": vmID}
							card["interface"] = map[string]any{"id": primaryIface}
						}
						return http.StatusOK, map[string]any{"items": []any{card}, "total": 1}
					}
					rt.fipGetResp = func(int32) (int, any) {
						card := map[string]any{"id": oldFIPID, "name": rt.fipName, "ip_address": oldFIPIP, "state": "available"}
						if rt.attached.Load() {
							card["state"] = "in_use"
							card["vm"] = map[string]any{"id": vmID}
							card["interface"] = map[string]any{"id": primaryIface}
						}
						return http.StatusOK, card
					}
				case "attached":
					card := map[string]any{
						"id": oldFIPID, "name": rt.fipName, "ip_address": oldFIPIP, "state": "in_use",
						"vm": map[string]any{"id": vmID}, "interface": map[string]any{"id": primaryIface},
					}
					rt.fipListResp = func(int32) (int, any) {
						return http.StatusOK, map[string]any{"items": []any{card}, "total": 1}
					}
					rt.fipGetResp = func(int32) (int, any) { return http.StatusOK, card }
				case "foreign":
					card := map[string]any{
						"id": oldFIPID, "name": rt.fipName, "ip_address": oldFIPIP, "state": "in_use",
						"vm": map[string]any{"id": otherVMID},
					}
					rt.fipListResp = func(int32) (int, any) {
						return http.StatusOK, map[string]any{"items": []any{card}, "total": 1}
					}
					rt.fipGetResp = func(int32) (int, any) { return http.StatusOK, card }
				case "empty_list_contradictory_get":
					rt.fipListResp = func(int32) (int, any) {
						return http.StatusOK, map[string]any{"items": []any{}, "total": 0}
					}
					rt.fipGetResp = func(int32) (int, any) {
						return http.StatusOK, map[string]any{
							"id": oldFIPID, "name": rt.fipName, "ip_address": oldFIPIP, "state": "in_use",
							"vm": map[string]any{"id": vmID}, "interface": map[string]any{"id": unknownIface},
						}
					}
				case "get_error":
					rt.fipListResp = func(int32) (int, any) {
						return http.StatusOK, map[string]any{"items": []any{}, "total": 0}
					}
					rt.fipGetResp = func(int32) (int, any) {
						return http.StatusInternalServerError, map[string]any{"message": "backend error"}
					}
				}
				installHTTPRoundTripper(t, rt)

				if surface == "cli" {
					// Step 1: preview plan2 without --vm-id (adopts by folder state + project VM list).
					newProcess()
					pCode, pOut, pErr := runCLI(t, "", "deploy", "apply", plan2.PlanID, "--dry-run", "--json")
					switch scenario {
					case "free":
						if pCode != 0 || (!strings.Contains(pOut, `"floating_ip_action": "reuse"`) && !strings.Contains(pOut, `"floating_ip_action":"reuse"`)) {
							t.Fatalf("CLI free preview exit=%d, want 0 with floating_ip_action=reuse\nstdout=%s\nstderr=%s", pCode, pOut, pErr)
						}
						newProcess()
						aCode, aOut, aErr := runCLI(t, "", "deploy", "apply", plan2.PlanID, "--yes", "--json")
						if aCode != 0 {
							t.Fatalf("CLI free apply exit=%d, want 0\nstdout=%s\nstderr=%s", aCode, aOut, aErr)
						}
						if rt.vmPosts.Load() != 0 || rt.fipPosts.Load() != 0 || rt.fipPuts.Load() != 1 {
							t.Fatalf("CLI free writes: POST VM=%d POST FIP=%d PUT FIP=%d, want 0/0/1", rt.vmPosts.Load(), rt.fipPosts.Load(), rt.fipPuts.Load())
						}
						after, err := state.Read(state.DefaultPath(world.dir))
						if err != nil {
							t.Fatal(err)
						}
						rec := after.FindDeployment(vmID)
						if rec == nil || rec.FloatingIPID != oldFIPID || !rec.FloatingIPOwned {
							t.Fatalf("CLI free state = %+v, want FloatingIPID=%q FloatingIPOwned=true", rec, oldFIPID)
						}
					case "attached":
						if pCode != 0 || (!strings.Contains(pOut, `"floating_ip_action": "attached"`) && !strings.Contains(pOut, `"floating_ip_action":"attached"`)) {
							t.Fatalf("CLI attached preview exit=%d, want 0 with floating_ip_action=attached\nstdout=%s\nstderr=%s", pCode, pOut, pErr)
						}
						newProcess()
						aCode, aOut, aErr := runCLI(t, "", "deploy", "apply", plan2.PlanID, "--yes", "--json")
						if aCode != 0 {
							t.Fatalf("CLI attached apply exit=%d, want 0\nstdout=%s\nstderr=%s", aCode, aOut, aErr)
						}
						if rt.vmPosts.Load() != 0 || rt.fipPosts.Load() != 0 || rt.fipPuts.Load() != 0 {
							t.Fatalf("CLI attached writes: POST VM=%d POST FIP=%d PUT FIP=%d, want 0/0/0", rt.vmPosts.Load(), rt.fipPosts.Load(), rt.fipPuts.Load())
						}
						after, err := state.Read(state.DefaultPath(world.dir))
						if err != nil {
							t.Fatal(err)
						}
						rec := after.FindDeployment(vmID)
						if rec == nil || rec.FloatingIPID != oldFIPID || !rec.FloatingIPOwned {
							t.Fatalf("CLI attached state = %+v, want FloatingIPID=%q FloatingIPOwned=true", rec, oldFIPID)
						}
					case "foreign":
						if pCode != 0 || (!strings.Contains(pOut, `"floating_ip_action": "foreign"`) && !strings.Contains(pOut, `"floating_ip_action":"foreign"`)) {
							t.Fatalf("CLI foreign preview exit=%d, want 0 with floating_ip_action=foreign\nstdout=%s\nstderr=%s", pCode, pOut, pErr)
						}
						newProcess()
						aCode, aOut, aErr := runCLI(t, "", "deploy", "apply", plan2.PlanID, "--yes", "--json")
						if aCode == 0 {
							t.Fatalf("CLI foreign apply succeeded unexpectedly:\nstdout=%s\nstderr=%s", aOut, aErr)
						}
						env := parseLastJSONLine(t, aErr)
						if env.Error.Reason != clerrors.CodeVMProvisionFailed {
							t.Fatalf("CLI foreign reason=%q, want %q\nstderr=%s", env.Error.Reason, clerrors.CodeVMProvisionFailed, aErr)
						}
						if rt.vmPosts.Load() != 0 || rt.fipPosts.Load() != 0 || rt.fipPuts.Load() != 0 {
							t.Fatalf("CLI foreign writes: POST VM=%d POST FIP=%d PUT FIP=%d, want 0/0/0", rt.vmPosts.Load(), rt.fipPosts.Load(), rt.fipPuts.Load())
						}
						after, err := state.Read(state.DefaultPath(world.dir))
						if err != nil {
							t.Fatal(err)
						}
						rec := after.FindDeployment(vmID)
						if rec == nil || rec.FloatingIPID != oldFIPID || !rec.FloatingIPOwned || !rec.FloatingIPConflict {
							t.Fatalf("CLI foreign state = %+v, want FloatingIPID=%q FloatingIPOwned=true FloatingIPConflict=true", rec, oldFIPID)
						}
					case "empty_list_contradictory_get":
						if pCode != clerrors.ExitAPI {
							t.Fatalf("CLI contradictory preview exit=%d, want %d\nstdout=%s\nstderr=%s", pCode, clerrors.ExitAPI, pOut, pErr)
						}
						newProcess()
						aCode, aOut, aErr := runCLI(t, "", "deploy", "apply", plan2.PlanID, "--yes", "--json")
						if aCode != clerrors.ExitAPI {
							t.Fatalf("CLI contradictory apply exit=%d, want %d\nstdout=%s\nstderr=%s", aCode, clerrors.ExitAPI, aOut, aErr)
						}
						env := parseLastJSONLine(t, aErr)
						if env.Error.Reason != clerrors.CodeAPIError {
							t.Fatalf("CLI contradictory reason=%q, want %q\nstderr=%s", env.Error.Reason, clerrors.CodeAPIError, aErr)
						}
						rt.assertZeroMutations(t, scenario+"/cli")
					case "get_error":
						if pCode != 0 {
							t.Fatalf("CLI get_error preview exit=%d, want 0\nstdout=%s\nstderr=%s", pCode, pOut, pErr)
						}
						if strings.Contains(pOut, `"floating_ip_action": "reuse"`) || strings.Contains(pOut, `"floating_ip_action":"reuse"`) {
							t.Fatalf("CLI get_error preview falsely promised reuse:\n%s", pOut)
						}
						if !strings.Contains(pOut, `"floating_ip_name_checked"`) {
							t.Fatalf("CLI get_error preview missing floating_ip_name_checked=false:\n%s", pOut)
						}
						newProcess()
						aCode, aOut, aErr := runCLI(t, "", "deploy", "apply", plan2.PlanID, "--yes", "--json")
						if aCode != clerrors.ExitAPI {
							t.Fatalf("CLI get_error apply exit=%d, want %d\nstdout=%s\nstderr=%s", aCode, clerrors.ExitAPI, aOut, aErr)
						}
						env := parseLastJSONLine(t, aErr)
						if env.Error.Reason != clerrors.CodeAPIError {
							t.Fatalf("CLI get_error reason=%q, want %q\nstderr=%s", env.Error.Reason, clerrors.CodeAPIError, aErr)
						}
						rt.assertZeroMutations(t, scenario+"/cli")
					}
					return
				}

				// MCP surface
				reg := tools.New(func(o map[string]any) (*engine.Engine, error) { return toolEngine(o) })
				reg.SetStateDir(world.dir)
				tl, _ := reg.Lookup("deploy_apply")

				pText, pIsErr := tl.Handler(context.Background(), map[string]any{"plan_id": plan2.PlanID})
				var pObj map[string]any
				if err := json.Unmarshal([]byte(pText), &pObj); err != nil {
					t.Fatalf("decode MCP preview: %v (%s)", err, pText)
				}
				pm, _ := pObj["preview"].(map[string]any)
				tok, _ := pObj["preview_token"].(string)

				switch scenario {
				case "free":
					if pm["floating_ip_action"] != "reuse" {
						t.Fatalf("MCP free preview floating_ip_action=%v, want reuse (%s)", pm["floating_ip_action"], pText)
					}
					aText, aIsErr := tl.Handler(context.Background(), map[string]any{
						"plan_id":       plan2.PlanID,
						"confirmed":     true,
						"preview_token": tok,
					})
					var aObj map[string]any
					_ = json.Unmarshal([]byte(aText), &aObj)
					if aIsErr || aObj["status"] != "running" {
						t.Fatalf("MCP free apply got isErr=%v status=%v (%s)", aIsErr, aObj["status"], aText)
					}
					if rt.vmPosts.Load() != 0 || rt.fipPosts.Load() != 0 || rt.fipPuts.Load() != 1 {
						t.Fatalf("MCP free writes: POST VM=%d POST FIP=%d PUT FIP=%d, want 0/0/1", rt.vmPosts.Load(), rt.fipPosts.Load(), rt.fipPuts.Load())
					}
					after, err := state.Read(state.DefaultPath(world.dir))
					if err != nil {
						t.Fatal(err)
					}
					rec := after.FindDeployment(vmID)
					if rec == nil || rec.FloatingIPID != oldFIPID || !rec.FloatingIPOwned {
						t.Fatalf("MCP free state = %+v, want FloatingIPID=%q FloatingIPOwned=true", rec, oldFIPID)
					}
				case "attached":
					if pm["floating_ip_action"] != "attached" {
						t.Fatalf("MCP attached preview floating_ip_action=%v, want attached (%s)", pm["floating_ip_action"], pText)
					}
					aText, aIsErr := tl.Handler(context.Background(), map[string]any{
						"plan_id":       plan2.PlanID,
						"confirmed":     true,
						"preview_token": tok,
					})
					var aObj map[string]any
					_ = json.Unmarshal([]byte(aText), &aObj)
					if aIsErr || aObj["status"] != "running" {
						t.Fatalf("MCP attached apply got isErr=%v status=%v (%s)", aIsErr, aObj["status"], aText)
					}
					if rt.vmPosts.Load() != 0 || rt.fipPosts.Load() != 0 || rt.fipPuts.Load() != 0 {
						t.Fatalf("MCP attached writes: POST VM=%d POST FIP=%d PUT FIP=%d, want 0/0/0", rt.vmPosts.Load(), rt.fipPosts.Load(), rt.fipPuts.Load())
					}
					after, err := state.Read(state.DefaultPath(world.dir))
					if err != nil {
						t.Fatal(err)
					}
					rec := after.FindDeployment(vmID)
					if rec == nil || rec.FloatingIPID != oldFIPID || !rec.FloatingIPOwned {
						t.Fatalf("MCP attached state = %+v, want FloatingIPID=%q FloatingIPOwned=true", rec, oldFIPID)
					}
				case "foreign":
					if pm["floating_ip_action"] != "foreign" {
						t.Fatalf("MCP foreign preview floating_ip_action=%v, want foreign (%s)", pm["floating_ip_action"], pText)
					}
					aText, aIsErr := tl.Handler(context.Background(), map[string]any{
						"plan_id":       plan2.PlanID,
						"confirmed":     true,
						"preview_token": tok,
					})
					var aObj map[string]any
					_ = json.Unmarshal([]byte(aText), &aObj)
					if !aIsErr || aObj["reason"] != clerrors.CodeVMProvisionFailed {
						t.Fatalf("MCP foreign apply got isErr=%v reason=%v, want VM_PROVISION_FAILED (%s)", aIsErr, aObj["reason"], aText)
					}
					if rt.vmPosts.Load() != 0 || rt.fipPosts.Load() != 0 || rt.fipPuts.Load() != 0 {
						t.Fatalf("MCP foreign writes: POST VM=%d POST FIP=%d PUT FIP=%d, want 0/0/0", rt.vmPosts.Load(), rt.fipPosts.Load(), rt.fipPuts.Load())
					}
					after, err := state.Read(state.DefaultPath(world.dir))
					if err != nil {
						t.Fatal(err)
					}
					rec := after.FindDeployment(vmID)
					if rec == nil || rec.FloatingIPID != oldFIPID || !rec.FloatingIPOwned || !rec.FloatingIPConflict {
						t.Fatalf("MCP foreign state = %+v, want FloatingIPID=%q FloatingIPOwned=true FloatingIPConflict=true", rec, oldFIPID)
					}
				case "empty_list_contradictory_get":
					if !pIsErr || pObj["reason"] != clerrors.CodeAPIError {
						t.Fatalf("MCP contradictory preview got isErr=%v reason=%v, want API_ERROR (%s)", pIsErr, pObj["reason"], pText)
					}
					aText, aIsErr := tl.Handler(context.Background(), map[string]any{
						"plan_id":   plan2.PlanID,
						"confirmed": true,
					})
					var aObj map[string]any
					_ = json.Unmarshal([]byte(aText), &aObj)
					if !aIsErr || aObj["reason"] != clerrors.CodeAPIError {
						t.Fatalf("MCP contradictory apply got isErr=%v reason=%v, want API_ERROR (%s)", aIsErr, aObj["reason"], aText)
					}
					rt.assertZeroMutations(t, scenario+"/mcp")
				case "get_error":
					if pm["floating_ip_action"] == "reuse" {
						t.Fatalf("MCP get_error preview falsely promised reuse (%s)", pText)
					}
					aText, aIsErr := tl.Handler(context.Background(), map[string]any{
						"plan_id":   plan2.PlanID,
						"confirmed": true,
					})
					var aObj map[string]any
					_ = json.Unmarshal([]byte(aText), &aObj)
					if !aIsErr || aObj["reason"] != clerrors.CodeAPIError {
						t.Fatalf("MCP get_error apply got isErr=%v reason=%v, want API_ERROR (%s)", aIsErr, aObj["reason"], aText)
					}
					rt.assertZeroMutations(t, scenario+"/mcp")
				}
			})
		}
	}
}

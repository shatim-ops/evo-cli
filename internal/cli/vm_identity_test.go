// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// The list and the local record identify the requested VM. Only the
// first card disagrees, so a retry could hide the conflict.
func withMismatchedVMCard(t *testing.T) {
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
	var reads atomic.Int32
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+parityVM && reads.Add(1) == 1 {
			return consentJSON(http.StatusOK, `{"id":"00000000-0000-4000-8000-000000009992","name":"web","state":"running"}`), nil
		}
		if r.URL.Path == "/api/v1/interfaces" {
			t.Errorf("unexpected interface lookup: %s", r.URL)
		}
		return nil, nil
	}
	t.Cleanup(func() {
		if n := reads.Load(); n != 1 {
			t.Errorf("VM reads=%d, want immediate refusal at first read", n)
		}
		if writes := w.rt.takeWrites(); len(writes) != 0 {
			t.Errorf("unexpected writes: %v", writes)
		}
	})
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
			withMismatchedVMCard(t)
			code, fields, raw := runCLIJSONFailure(t, tc.cli...)
			if code != clerrors.ExitAPI || fields["reason"] != clerrors.CodeAPIError {
				t.Errorf("want API_ERROR, got exit %d: %s", code, raw)
			}
		})
		for _, surface := range []string{"stdio", "HTTP"} {
			t.Run(tc.tool+"/"+tc.name+"/"+surface, func(t *testing.T) {
				withMismatchedVMCard(t)
				ans, raw, isErr := callParityMCP(t, surface, tc.tool, tc.args)
				if !isErr || ans["status"] != "error" || ans["reason"] != clerrors.CodeAPIError {
					t.Errorf("want API_ERROR, got isError=%t: %s", isErr, raw)
				}
			})
		}
	}
	for _, surface := range []string{"CLI", "stdio", "HTTP"} {
		t.Run("status/"+surface, func(t *testing.T) {
			withMismatchedVMCard(t)
			var ans map[string]any
			if surface == "CLI" {
				newProcess()
				code, out, errOut := runCLI(t, "", "status", "--json")
				if code != 0 {
					t.Fatalf("status exit %d: %s", code, errOut)
				}
				ans = parseObject(out)
			} else {
				var isErr bool
				ans, _, isErr = callParityMCP(t, surface, "status", map[string]any{})
				if isErr {
					t.Fatalf("status failed: %v", ans)
				}
			}
			if ans["cloud_checked"] != false || ans["cloud_reason"] != clerrors.CodeAPIError || ans["cloud_state"] != nil || ans["vm_id"] != parityVM {
				t.Errorf("want local status with failed cloud check: %v", ans)
			}
		})
	}
}

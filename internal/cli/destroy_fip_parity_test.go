// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// End-to-end CLI JSON (evo destroy, evo vm delete) and MCP destroy parity test
// for multi-FIP reconciliation, cleanup_pending alignment, and deliberate
// release_ip=false distinction.
func TestDestroyCleanupPendingAndMultiFIP_CLIAndMCP(t *testing.T) {
	const (
		vmID = "00000019-1111-4111-8111-000000000019"
		ifA  = "00000031-1111-4111-8111-000000000031"
		ifB  = "00000032-1111-4111-8111-000000000032"
		fipA = "00000021-1111-4111-8111-000000000021"
		fipB = "00000022-1111-4111-8111-000000000022"
		ipA  = "192.0.2.10"
		ipB  = "192.0.2.20"
	)

	type surface string
	const (
		surfEvoDestroy surface = "evo_destroy"
		surfVMDelete   surface = "evo_vm_delete"
		surfMCPDestroy surface = "mcp_destroy"
	)

	cases := []struct {
		name               string
		surface            surface
		hasUserB           bool
		twoInterfaces      bool
		failFIPList        bool
		failIfaceList      bool
		releaseIPFalse     bool
		wantStatus         string
		wantCleanupPending bool
		wantClosed         bool
		wantFIPDeleted     []string
		wantPreviewHas     []string
		wantResultHas      []string
	}{
		// Scenario 1: Only A, confirmed ownership -> A released, cleanup_pending=false, receipt closed.
		{
			name:               "1_only_A_evo_destroy",
			surface:            surfEvoDestroy,
			wantStatus:         "destroyed",
			wantCleanupPending: false,
			wantClosed:         true,
			wantFIPDeleted:     []string{fipA},
		},
		{
			name:               "1_only_A_evo_vm_delete",
			surface:            surfVMDelete,
			wantStatus:         "ok",
			wantCleanupPending: false,
			wantClosed:         true,
			wantFIPDeleted:     []string{fipA},
		},
		{
			name:               "1_only_A_mcp_destroy",
			surface:            surfMCPDestroy,
			wantStatus:         "ok",
			wantCleanupPending: false,
			wantClosed:         true,
			wantFIPDeleted:     []string{fipA},
		},
		// Scenario 2: A + user B on same VM/interface -> only A released, B in preview & result, cleanup_pending=true, receipt open.
		{
			name:               "2_A_and_user_B_same_iface_evo_destroy",
			surface:            surfEvoDestroy,
			hasUserB:           true,
			twoInterfaces:      false,
			wantStatus:         "partial",
			wantCleanupPending: true,
			wantClosed:         false,
			wantFIPDeleted:     []string{fipA},
			wantPreviewHas:     []string{fipA, fipB, ipB},
			wantResultHas:      []string{fipB, ipB},
		},
		{
			name:               "2_A_and_user_B_same_iface_evo_vm_delete",
			surface:            surfVMDelete,
			hasUserB:           true,
			twoInterfaces:      false,
			wantStatus:         "ok",
			wantCleanupPending: true,
			wantClosed:         false,
			wantFIPDeleted:     []string{fipA},
			wantPreviewHas:     []string{fipA, fipB, ipB},
			wantResultHas:      []string{fipB, ipB},
		},
		{
			name:               "2_A_and_user_B_same_iface_mcp_destroy",
			surface:            surfMCPDestroy,
			hasUserB:           true,
			twoInterfaces:      false,
			wantStatus:         "ok",
			wantCleanupPending: true,
			wantClosed:         false,
			wantFIPDeleted:     []string{fipA},
			wantPreviewHas:     []string{fipA, fipB, ipB},
			wantResultHas:      []string{fipB, ipB},
		},
		// Scenario 3: A + user B on different interfaces -> only A released, B in preview & result, cleanup_pending=true, receipt open.
		{
			name:               "3_A_and_B_two_ifaces_evo_destroy",
			surface:            surfEvoDestroy,
			hasUserB:           true,
			twoInterfaces:      true,
			wantStatus:         "partial",
			wantCleanupPending: true,
			wantClosed:         false,
			wantFIPDeleted:     []string{fipA},
			wantPreviewHas:     []string{fipA, fipB, ipB},
			wantResultHas:      []string{fipB, ipB},
		},
		{
			name:               "3_A_and_B_two_ifaces_evo_vm_delete",
			surface:            surfVMDelete,
			hasUserB:           true,
			twoInterfaces:      true,
			wantStatus:         "ok",
			wantCleanupPending: true,
			wantClosed:         false,
			wantFIPDeleted:     []string{fipA},
			wantPreviewHas:     []string{fipA, fipB, ipB},
			wantResultHas:      []string{fipB, ipB},
		},
		{
			name:               "3_A_and_B_two_ifaces_mcp_destroy",
			surface:            surfMCPDestroy,
			hasUserB:           true,
			twoInterfaces:      true,
			wantStatus:         "ok",
			wantCleanupPending: true,
			wantClosed:         false,
			wantFIPDeleted:     []string{fipA},
			wantPreviewHas:     []string{fipA, fipB, ipB},
			wantResultHas:      []string{fipB, ipB},
		},
		// Scenario 5: A released, B cannot be verified (interfaces error) -> cleanup_pending=true, receipt open.
		{
			name:               "5_B_unverifiable_evo_destroy",
			surface:            surfEvoDestroy,
			hasUserB:           true,
			failIfaceList:      true,
			wantStatus:         "partial",
			wantCleanupPending: true,
			wantClosed:         false,
			wantFIPDeleted:     []string{fipA},
			wantResultHas:      []string{fipB},
		},
		{
			name:               "5_B_unverifiable_evo_vm_delete",
			surface:            surfVMDelete,
			hasUserB:           true,
			failIfaceList:      true,
			wantStatus:         "ok",
			wantCleanupPending: true,
			wantClosed:         false,
			wantFIPDeleted:     []string{fipA},
			wantResultHas:      []string{fipB},
		},
		{
			name:               "5_B_unverifiable_mcp_destroy",
			surface:            surfMCPDestroy,
			hasUserB:           true,
			failIfaceList:      true,
			wantStatus:         "ok",
			wantCleanupPending: true,
			wantClosed:         false,
			wantFIPDeleted:     []string{fipA},
			wantResultHas:      []string{fipB},
		},
		// Deliberate release_ip=false on confirmed A vs unconfirmed FIP list failure.
		{
			name:               "deliberate_release_ip_false_evo_vm_delete_no_cleanup_pending",
			surface:            surfVMDelete,
			releaseIPFalse:     true,
			wantStatus:         "ok",
			wantCleanupPending: false,
			wantClosed:         false,
			wantFIPDeleted:     nil,
		},
		{
			name:               "deliberate_release_ip_false_mcp_destroy_no_cleanup_pending",
			surface:            surfMCPDestroy,
			releaseIPFalse:     true,
			wantStatus:         "ok",
			wantCleanupPending: false,
			wantClosed:         false,
			wantFIPDeleted:     nil,
		},
		{
			name:               "release_ip_false_with_fip_list_error_sets_cleanup_pending",
			surface:            surfMCPDestroy,
			releaseIPFalse:     true,
			failFIPList:        true,
			wantStatus:         "ok",
			wantCleanupPending: true,
			wantClosed:         false,
			wantFIPDeleted:     nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			prevEngine := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prevEngine(o)
				if err != nil {
					return nil, err
				}
				if jc, ok := e.Cloud.(jsonCloud); ok {
					e.Cloud = cutProvisionCloud{jsonCloud: jc}
				}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			var mu sync.Mutex
			vmAlive := true
			fipAAlive := true
			var deletedFIPs []string
			inner := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					p := r.URL.Path
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						mu.Lock()
						alive := vmAlive
						aAlive := fipAAlive
						mu.Unlock()
						items := []map[string]any{}
						if alive {
							ifaces := []map[string]any{
								{
									"id": ifA, "name": "eth0", "type": "regular",
									"ip_address": "10.0.0.10", "primary": true, "state": "created",
								},
							}
							if aAlive {
								ifaces[0]["floating_ip"] = map[string]any{"id": fipA, "name": "fip-app-vm-1", "ip_address": ipA, "state": "in_use"}
							}
							if tc.twoInterfaces && tc.hasUserB {
								ifaces = append(ifaces, map[string]any{
									"id": ifB, "name": "eth1", "type": "regular",
									"ip_address": "10.0.0.20", "primary": false, "state": "created",
									"floating_ip": map[string]any{"id": fipB, "name": "user-iface-b", "ip_address": ipB, "state": "in_use"},
								})
							}
							items = append(items, map[string]any{
								"id": vmID, "name": "app-vm", "state": "active",
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"interfaces":        ifaces,
							})
						}
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
						mu.Lock()
						alive := vmAlive
						aAlive := fipAAlive
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if !alive {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"detail":"vm not found"}`)
							return rec.Result(), nil
						}
						ifaces := []map[string]any{
							{
								"id": ifA, "name": "eth0", "type": "regular",
								"ip_address": "10.0.0.10", "primary": true, "state": "created",
							},
						}
						if aAlive {
							ifaces[0]["floating_ip"] = map[string]any{"id": fipA, "name": "fip-app-vm-1", "ip_address": ipA, "state": "in_use"}
						}
						if tc.twoInterfaces && tc.hasUserB {
							ifaces = append(ifaces, map[string]any{
								"id": ifB, "name": "eth1", "type": "regular",
								"ip_address": "10.0.0.20", "primary": false, "state": "created",
								"floating_ip": map[string]any{"id": fipB, "name": "user-iface-b", "ip_address": ipB, "state": "in_use"},
							})
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"id": vmID, "name": "app-vm", "state": "active",
							"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
							"interfaces":        ifaces,
						})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
						mu.Lock()
						vmAlive = false
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if tc.failFIPList {
							rec.WriteHeader(http.StatusServiceUnavailable)
							_, _ = io.WriteString(rec, `{"detail":"floating ip list unavailable"}`)
							return rec.Result(), nil
						}
						mu.Lock()
						aAlive := fipAAlive
						mu.Unlock()
						items := []map[string]any{}
						if aAlive {
							items = append(items, map[string]any{
								"id": fipA, "name": "fip-app-vm-1", "ip_address": ipA, "state": "in_use",
								"vm": map[string]any{"id": vmID, "name": "app-vm"},
							})
						}
						if tc.hasUserB {
							entryB := map[string]any{
								"id": fipB, "name": "user-iface-b", "ip_address": ipB, "state": "in_use",
								"interface": map[string]any{"id": ifB, "name": "eth1"},
							}
							if !tc.failIfaceList && !tc.twoInterfaces {
								entryB["vm"] = map[string]any{"id": vmID, "name": "app-vm"}
							}
							items = append(items, entryB)
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/interfaces":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if tc.failIfaceList {
							rec.WriteHeader(http.StatusServiceUnavailable)
							_, _ = io.WriteString(rec, `{"detail":"interfaces unavailable"}`)
							return rec.Result(), nil
						}
						items := []map[string]any{
							{"id": ifA, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "app-vm"}, "security_groups": []any{}},
						}
						if tc.twoInterfaces && tc.hasUserB {
							items = append(items, map[string]any{
								"id": ifB, "name": "eth1", "vm": map[string]any{"id": vmID, "name": "app-vm"},
								"security_groups": []any{},
								"floating_ip":     map[string]any{"id": fipB, "name": "user-iface-b", "ip_address": ipB, "state": "in_use"},
							})
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
						mu.Lock()
						aAlive := fipAAlive
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if !aAlive {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `[{"code":"floating_ip_not_found","message":"floating IP not found"}]`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipA, "name": "fip-app-vm-1", "ip_address": ipA, "state": "available"})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
						id := strings.TrimPrefix(p, "/api/v1/floating-ips/")
						mu.Lock()
						deletedFIPs = append(deletedFIPs, id)
						if id == fipA {
							fipAAlive = false
						}
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			eng, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			sf := &state.File{Version: 1}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "app-vm",
				ProjectID:    pvProject,
				VMIP:         ipA,
				FloatingIPID: fipA,
				Status:       "running",
				CreatedAt:    time.Now(),
				UpdatedAt:    time.Now(),
			})
			if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
				t.Fatal(err)
			}

			dir := intent.Dir(w.dir)
			opened, err := intent.Open(dir, intent.Intent{
				Tool:           "provision",
				Name:           "app-vm",
				ProjectID:      pvProject,
				Key:            eng.Maker(),
				KeyFingerprint: intent.KeyFingerprint(eng.Config.KeyID),
				PID:            999999,
				StartedAt:      clock.Now().Add(-2 * time.Minute),
				AcceptedID:     vmID,
				Sent:           true,
				Ended:          true,
			})
			if err != nil {
				t.Fatal(err)
			}

			// Preview step (when preview assertions are requested).
			if len(tc.wantPreviewHas) > 0 {
				var previewRaw string
				switch tc.surface {
				case surfEvoDestroy:
					newProcess()
					code, out, errOut := runCLI(t, "", "--json", "--dry-run", "destroy")
					if code != 0 {
						t.Fatalf("evo destroy --dry-run failed (code %d): %s %s", code, out, errOut)
					}
					previewRaw = out
				case surfVMDelete:
					newProcess()
					code, out, errOut := runCLI(t, "", "--json", "--dry-run", "vm", "delete", vmID)
					if code != 0 {
						t.Fatalf("evo vm delete --dry-run failed (code %d): %s %s", code, out, errOut)
					}
					previewRaw = out
				case surfMCPDestroy:
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "destroy",
						"arguments": map[string]any{"vm_id": vmID},
					})
					if !reply.isErr || reply.rpcErr != "" {
						t.Fatalf("MCP preview failed: %+v", reply)
					}
					previewRaw = reply.text
				}
				for _, want := range tc.wantPreviewHas {
					if !strings.Contains(previewRaw, want) {
						t.Errorf("preview missing %q:\n%s", want, previewRaw)
					}
				}
			}

			// Confirmed delete step.
			var outRaw string
			switch tc.surface {
			case surfEvoDestroy:
				newProcess()
				code, out, errOut := runCLI(t, "", "--json", "--yes", "destroy")
				if code != 0 {
					t.Fatalf("evo destroy failed (code %d):\nstdout: %s\nstderr: %s", code, out, errOut)
				}
				outRaw = out
			case surfVMDelete:
				newProcess()
				args := []string{"--json", "--yes", "vm", "delete", vmID}
				if tc.releaseIPFalse {
					args = append(args, "--release-ip=false")
				}
				code, out, errOut := runCLI(t, "", args...)
				if code != 0 {
					t.Fatalf("evo vm delete failed (code %d):\nstdout: %s\nstderr: %s", code, out, errOut)
				}
				outRaw = out
			case surfMCPDestroy:
				agent := mcp.New(toolEngine, "fixture")
				declareStateDir(agent)
				callArgs := map[string]any{"vm_id": vmID, "confirmed": true}
				if tc.releaseIPFalse {
					callArgs["release_ip"] = false
				}
				reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
					"name":      "destroy",
					"arguments": callArgs,
				})
				if reply.isErr || reply.rpcErr != "" {
					t.Fatalf("MCP destroy failed: %+v", reply)
				}
				outRaw = reply.text
			}

			var got map[string]any
			if err := json.Unmarshal([]byte(outRaw), &got); err != nil {
				t.Fatalf("decode output JSON: %v\n%s", err, outRaw)
			}
			if got["status"] != tc.wantStatus {
				t.Errorf("status = %v, want %q\n%s", got["status"], tc.wantStatus, outRaw)
			}
			gotPending, _ := got["cleanup_pending"].(bool)
			if gotPending != tc.wantCleanupPending {
				t.Errorf("cleanup_pending = %v, want %v\n%s", gotPending, tc.wantCleanupPending, outRaw)
			}
			fipField, _ := got["floating_ip"].(string)
			for _, want := range tc.wantResultHas {
				if !strings.Contains(fipField, want) {
					t.Errorf("result floating_ip = %q, want %q\n%s", fipField, want, outRaw)
				}
			}
			for _, leaked := range []string{"_floating_ip_retained", "_retained_floating_ip_ids", "_retained_floating_ip_unknown", "_released_floating_ip_ids", "_retained_fip_only_cleanup"} {
				if strings.Contains(outRaw, leaked) {
					t.Errorf("internal field %s leaked into output:\n%s", leaked, outRaw)
				}
			}

			mu.Lock()
			gotDel := slices.Clone(deletedFIPs)
			mu.Unlock()
			if !slices.Equal(gotDel, tc.wantFIPDeleted) {
				t.Errorf("deletedFIPs = %v, want %v", gotDel, tc.wantFIPDeleted)
			}

			left := intent.Pending(dir)
			if tc.wantClosed {
				if len(left) != 0 {
					t.Fatalf("expected create receipt closed, got %+v", left)
				}
			} else {
				hasCreate := slices.ContainsFunc(left, func(in intent.Intent) bool { return in.ID == opened.ID })
				if !hasCreate {
					t.Fatalf("expected create receipt %s to stay open, got %+v", opened.ID, left)
				}
				hasDestroy := slices.ContainsFunc(left, func(in intent.Intent) bool { return in.Tool == "destroy" && in.FloatingIPRetained })
				if !hasDestroy || len(left) != 2 {
					t.Fatalf("expected create receipt %s and retained-FIP destroy receipt to stay open, got %+v", opened.ID, left)
				}
			}
		})
	}
}

// Verify that s3_rm preview wording matches identically between CLI and MCP
// in both EN and RU, warning about bucket versioning rather than promising
// unconditional permanent deletion.
func TestS3RmPreview_CLIAndMCPParity(t *testing.T) {
	for _, tc := range []struct {
		lang       string
		wantSubstr []string
		forbid     []string
	}{
		{
			lang:       "en",
			wantSubstr: []string{"s3_rm deletes s3://demo-bucket/report.txt", "versioning", "billed"},
			forbid:     []string{"permanently deletes"},
		},
		{
			lang:       "ru",
			wantSubstr: []string{"s3_rm удалит s3://demo-bucket/report.txt", "версионирование", "тарифицироваться"},
			forbid:     []string{"безвозвратно удаляет"},
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			origLang := i18n.Lang()
			t.Cleanup(func() { i18n.SetLang(origLang) })
			w, _ := withJSONWorld(t)
			t.Setenv("EVO_LANG", tc.lang)
			i18n.SetLang(tc.lang)
			t.Setenv("CLOUDRU_S3_ACCESS_KEY", "s3-key")
			t.Setenv("CLOUDRU_S3_SECRET_KEY", "s3-secret")
			t.Setenv("CLOUDRU_S3_TENANT_ID", "tenant-1")
			inner := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Host, "s3.cloud.ru") && r.Method == http.MethodGet {
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/xml")
					_, _ = io.WriteString(rec, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>demo-bucket</Name><KeyCount>1</KeyCount><MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated><Contents><Key>report.txt</Key><Size>12</Size></Contents></ListBucketResult>`)
					return rec.Result(), nil
				}
				return inner(r)
			}

			newProcess()
			var cliMsg string
			if tc.lang == "en" {
				code, cliOut, cliErr := runCLI(t, "", "--json", "--dry-run", "s3", "rm", "demo-bucket", "report.txt")
				if code != 0 {
					t.Fatalf("CLI s3 rm --dry-run --json failed (code %d):\nstdout: %s\nstderr: %s", code, cliOut, cliErr)
				}
				var cliJSON map[string]any
				if err := json.Unmarshal([]byte(cliOut), &cliJSON); err != nil {
					t.Fatalf("decode CLI preview: %v\n%s", err, cliOut)
				}
				if pv, _ := cliJSON["preview"].(map[string]any); pv != nil {
					if details, _ := pv["details"].(map[string]any); details != nil {
						cliMsg, _ = details["message"].(string)
					}
				}
			} else {
				code, cliOut, cliErr := runCLI(t, "", "--dry-run", "s3", "rm", "demo-bucket", "report.txt")
				if code != 0 {
					t.Fatalf("CLI s3 rm --dry-run failed (code %d):\nstdout: %s\nstderr: %s", code, cliOut, cliErr)
				}
				cliMsg = cliOut
			}

			i18n.SetLang(tc.lang)
			agent := mcp.New(toolEngine, "fixture")
			declareStateDir(agent)
			reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
				"name":      "s3_rm",
				"arguments": map[string]any{"bucket": "demo-bucket", "key": "report.txt"},
			})
			if !reply.isErr || reply.rpcErr != "" {
				t.Fatalf("MCP s3_rm preview failed: %+v", reply)
			}
			var mcpJSON map[string]any
			if err := json.Unmarshal([]byte(reply.text), &mcpJSON); err != nil {
				t.Fatalf("decode MCP preview: %v\n%s", err, reply.text)
			}
			mcpMsg, _ := mcpJSON["message"].(string)

			if tc.lang == "en" {
				if cliMsg == "" || cliMsg != mcpMsg {
					t.Fatalf("CLI vs MCP preview message mismatch:\nCLI: %q\nMCP: %q", cliMsg, mcpMsg)
				}
			} else if mcpMsg == "" || !strings.Contains(cliMsg, mcpMsg) {
				t.Fatalf("CLI RU preview does not contain MCP RU preview:\nCLI: %q\nMCP: %q", cliMsg, mcpMsg)
			}
			for _, want := range tc.wantSubstr {
				if !strings.Contains(mcpMsg, want) {
					t.Errorf("%s preview %q missing %q", tc.lang, mcpMsg, want)
				}
			}
			for _, bad := range tc.forbid {
				if strings.Contains(mcpMsg, bad) || strings.Contains(cliMsg, bad) {
					t.Errorf("%s preview must not contain %q (CLI=%q MCP=%q)", tc.lang, bad, cliMsg, mcpMsg)
				}
			}
			_ = os.Setenv("EVO_LANG", tc.lang)
		})
	}
}

// Scenario 4 end-to-end across CLI evo destroy --json, CLI evo vm delete --json,
// and MCP destroy: A is actually released and its verifying response is lost
// while user FIP B remains; across process restart, preview, retry, and doctor,
// B is preserved with 0 DELETEs of B, and doctor closes the destroy receipt
// only after B is confirmed released (GET 404). Also verifies that GET A 404
// with {"detail":"floating IP not found"} cleanly confirms release of A.
func TestDestroyScenario4_AReleasedResponseLostPreservesB_CLIAndMCP(t *testing.T) {
	const (
		vmID = "00000019-2222-4222-8222-000000000019"
		ifA  = "00000031-2222-4222-8222-000000000031"
		ifB  = "00000032-2222-4222-8222-000000000032"
		fipA = "00000021-2222-4222-8222-000000000021"
		fipB = "00000022-2222-4222-8222-000000000022"
		ipA  = "192.0.2.31"
		ipB  = "192.0.2.32"
	)

	type surface string
	const (
		surfEvoDestroy surface = "evo_destroy"
		surfVMDelete   surface = "evo_vm_delete"
		surfMCPDestroy surface = "mcp_destroy"
	)

	for _, surf := range []surface{surfEvoDestroy, surfVMDelete, surfMCPDestroy} {
		t.Run(string(surf), func(t *testing.T) {
			w, _ := withJSONWorld(t)
			t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			prevClock := clock.Now
			clock.Now = func() time.Time { return t0 }
			t.Cleanup(func() { clock.Now = prevClock })

			prevEngine := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prevEngine(o)
				if err != nil {
					return nil, err
				}
				e.Timings = engine.Timings{
					DestroyPollInterval: 5 * time.Millisecond,
					DestroyPollTimeout:  200 * time.Millisecond,
					FIPRetryInterval:    5 * time.Millisecond,
				}
				if jc, ok := e.Cloud.(jsonCloud); ok {
					e.Cloud = cutProvisionCloud{jsonCloud: jc}
				}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			var mu sync.Mutex
			vmAlive := true
			fipAAlive := true
			fipBAlive := true
			cutAfterDeleteA := true
			var deletedFIPs []string
			inner := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					p := r.URL.Path
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						mu.Lock()
						alive := vmAlive
						aAlive := fipAAlive
						mu.Unlock()
						items := []map[string]any{}
						if alive {
							ifaces := []map[string]any{
								{"id": ifA, "name": "eth0", "type": "regular", "ip_address": "10.0.0.10", "primary": true, "state": "created"},
								{"id": ifB, "name": "eth1", "type": "regular", "ip_address": "10.0.0.20", "primary": false, "state": "created",
									"floating_ip": map[string]any{"id": fipB, "name": "user-b", "ip_address": ipB, "state": "in_use"}},
							}
							if aAlive {
								ifaces[0]["floating_ip"] = map[string]any{"id": fipA, "name": "fip-app-vm-1", "ip_address": ipA, "state": "in_use"}
							}
							items = append(items, map[string]any{
								"id": vmID, "name": "app-vm", "state": "active",
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"interfaces":        ifaces,
							})
						}
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
						mu.Lock()
						alive := vmAlive
						aAlive := fipAAlive
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if !alive {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"detail":"vm not found"}`)
							return rec.Result(), nil
						}
						ifaces := []map[string]any{
							{"id": ifA, "name": "eth0", "type": "regular", "ip_address": "10.0.0.10", "primary": true, "state": "created"},
							{"id": ifB, "name": "eth1", "type": "regular", "ip_address": "10.0.0.20", "primary": false, "state": "created",
								"floating_ip": map[string]any{"id": fipB, "name": "user-b", "ip_address": ipB, "state": "in_use"}},
						}
						if aAlive {
							ifaces[0]["floating_ip"] = map[string]any{"id": fipA, "name": "fip-app-vm-1", "ip_address": ipA, "state": "in_use"}
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"id": vmID, "name": "app-vm", "state": "active",
							"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
							"interfaces":        ifaces,
						})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
						mu.Lock()
						vmAlive = false
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						mu.Lock()
						aAlive := fipAAlive
						bAlive := fipBAlive
						alive := vmAlive
						mu.Unlock()
						items := []map[string]any{}
						if aAlive {
							items = append(items, map[string]any{
								"id": fipA, "name": "fip-app-vm-1", "ip_address": ipA, "state": "in_use",
								"vm": map[string]any{"id": vmID, "name": "app-vm"},
							})
						}
						if bAlive {
							entryB := map[string]any{"id": fipB, "name": "user-b", "ip_address": ipB, "state": "available"}
							if alive {
								entryB["state"] = "in_use"
								entryB["interface"] = map[string]any{"id": ifB, "name": "eth1"}
							}
							items = append(items, entryB)
						}
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/interfaces":
						mu.Lock()
						alive := vmAlive
						mu.Unlock()
						items := []map[string]any{}
						if alive {
							items = append(items,
								map[string]any{"id": ifA, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "app-vm"}, "security_groups": []any{}},
								map[string]any{"id": ifB, "name": "eth1", "vm": map[string]any{"id": vmID, "name": "app-vm"}, "security_groups": []any{},
									"floating_ip": map[string]any{"id": fipB, "name": "user-b", "ip_address": ipB, "state": "in_use"}},
							)
						}
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
						mu.Lock()
						aAlive := fipAAlive
						cut := cutAfterDeleteA
						mu.Unlock()
						if cut && !aAlive {
							return nil, io.ErrUnexpectedEOF
						}
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if !aAlive {
							rec.WriteHeader(http.StatusNotFound)
							// FastAPI-style service 404 body confirms release of A.
							_, _ = io.WriteString(rec, `{"detail":"floating IP not found"}`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipA, "name": "fip-app-vm-1", "ip_address": ipA, "state": "available"})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipB:
						mu.Lock()
						bAlive := fipBAlive
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if !bAlive {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"detail":"Floating IP `+fipB+` not found"}`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipB, "name": "user-b", "ip_address": ipB, "state": "available"})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
						id := strings.TrimPrefix(p, "/api/v1/floating-ips/")
						mu.Lock()
						deletedFIPs = append(deletedFIPs, id)
						if id == fipA {
							fipAAlive = false
						}
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			sf := &state.File{Version: 1}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "app-vm",
				ProjectID:    pvProject,
				VMIP:         ipA,
				FloatingIPID: fipA,
				Status:       "running",
				CreatedAt:    t0.Add(-5 * time.Minute),
				UpdatedAt:    t0.Add(-5 * time.Minute),
			})
			if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
				t.Fatal(err)
			}
			dir := intent.Dir(w.dir)

			// Attempt 1: VM deleted, A actually deleted, verifying GET A fails (lost response), B remains.
			newProcess()
			switch surf {
			case surfEvoDestroy:
				code, out, errOut := runCLI(t, "", "--json", "--yes", "destroy")
				if code != 0 || !strings.Contains(out, `"cleanup_pending": true`) {
					t.Fatalf("attempt 1 evo destroy: code=%d out=%s err=%s", code, out, errOut)
				}
			case surfVMDelete:
				code, out, errOut := runCLI(t, "", "--json", "--yes", "vm", "delete", vmID)
				if code != 0 || !strings.Contains(out, `"cleanup_pending": true`) {
					t.Fatalf("attempt 1 vm delete: code=%d out=%s err=%s", code, out, errOut)
				}
			case surfMCPDestroy:
				agent := mcp.New(toolEngine, "fixture")
				declareStateDir(agent)
				reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
					"name":      "destroy",
					"arguments": map[string]any{"vm_id": vmID, "confirmed": true},
				})
				if reply.isErr || !strings.Contains(reply.text, `"cleanup_pending": true`) {
					t.Fatalf("attempt 1 MCP destroy: %+v", reply)
				}
			}

			// Verify durable destroy receipt records B before restart and only A was deleted.
			mu.Lock()
			gotDel1 := slices.Clone(deletedFIPs)
			cutAfterDeleteA = false
			mu.Unlock()
			if !slices.Equal(gotDel1, []string{fipA}) {
				t.Fatalf("attempt 1 deletedFIPs = %v, want [%s]", gotDel1, fipA)
			}
			pending1 := intent.Pending(dir)
			if !slices.ContainsFunc(pending1, func(in intent.Intent) bool {
				return in.Tool == "destroy" && in.FloatingIPRetained && slices.Contains(in.RetainedFloatingIPIDs, fipB)
			}) {
				t.Fatalf("attempt 1 must persist destroy receipt with B (%s), got %+v", fipB, pending1)
			}

			// Process restart: Retry #2 sees VM & A gone (404), preserves B with cleanup_pending=true, sends 0 DELETEs of B.
			newProcess()
			var retry2Out string
			switch surf {
			case surfEvoDestroy:
				code, out, errOut := runCLI(t, "", "--json", "--yes", "destroy")
				if code != 0 || !strings.Contains(out, `"status": "partial"`) || !strings.Contains(out, `"cleanup_pending": true`) {
					t.Fatalf("attempt 2 evo destroy: code=%d out=%s err=%s", code, out, errOut)
				}
				retry2Out = out
			case surfVMDelete:
				code, out, errOut := runCLI(t, "", "--json", "--yes", "vm", "delete", vmID)
				if code != 0 || !strings.Contains(out, `"cleanup_pending": true`) {
					t.Fatalf("attempt 2 vm delete: code=%d out=%s err=%s", code, out, errOut)
				}
				retry2Out = out
			case surfMCPDestroy:
				agent := mcp.New(toolEngine, "fixture")
				declareStateDir(agent)
				reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
					"name":      "destroy",
					"arguments": map[string]any{"vm_id": vmID, "confirmed": true},
				})
				if reply.isErr || !strings.Contains(reply.text, `"cleanup_pending": true`) {
					t.Fatalf("attempt 2 MCP destroy: %+v", reply)
				}
				retry2Out = reply.text
			}
			if !strings.Contains(retry2Out, fipB) {
				t.Fatalf("attempt 2 output lost B (%s):\n%s", fipB, retry2Out)
			}
			if strings.Contains(retry2Out, "release not confirmed") || strings.Contains(retry2Out, "не подтверждено") {
				t.Fatalf("attempt 2 must confirm A release via GET 404 without unconfirmed-release warning:\n%s", retry2Out)
			}
			mu.Lock()
			gotDel2 := slices.Clone(deletedFIPs)
			mu.Unlock()
			if !slices.Equal(gotDel2, []string{fipA}) {
				t.Fatalf("attempt 2 deletedFIPs = %v, want [%s] only (never %s)", gotDel2, fipA, fipB)
			}

			// doctor while B still exists must keep destroy receipt open and warn about B.
			newProcess()
			docCode1, docOut1, docErr1 := runCLI(t, "", "--json", "doctor")
			if docCode1 != 0 || !doctorHasPending(t, docOut1) || !strings.Contains(docOut1, fipB) {
				t.Fatalf("doctor while B exists must keep pending warning naming %s (code=%d):\n%s\n%s", fipB, docCode1, docOut1, docErr1)
			}

			// Once B is released (GET B -> 404), doctor confirms absence and closes the receipt.
			mu.Lock()
			fipBAlive = false
			mu.Unlock()
			newProcess()
			docCode2, docOut2, docErr2 := runCLI(t, "", "--json", "doctor")
			if docCode2 != 0 {
				t.Fatalf("doctor after B release failed (code=%d):\n%s\n%s", docCode2, docOut2, docErr2)
			}
			if left := intent.Pending(dir); len(left) != 0 {
				t.Fatalf("doctor must close destroy receipt once B is confirmed gone, left=%+v\n%s", left, docOut2)
			}
		})
	}
}

const (
	destroyCrashModeEnv = "EVO_TEST_DESTROY_CRASH_MODE"
	destroyCrashURLEnv  = "EVO_TEST_DESTROY_CRASH_URL"
	destroyCrashDirEnv  = "EVO_TEST_DESTROY_CRASH_DIR"
	destroyCrashOutEnv  = "EVO_TEST_DESTROY_CRASH_OUT"

	destroyCrashVMID = "00000019-3333-4333-8333-000000000019"
	destroyCrashIfA  = "00000031-3333-4333-8333-000000000031"
	destroyCrashIfB  = "00000032-3333-4333-8333-000000000032"
	destroyCrashFIPA = "00000021-3333-4333-8333-000000000021"
	destroyCrashFIPB = "00000022-3333-4333-8333-000000000022"
	destroyCrashIPA  = "192.0.2.41"
	destroyCrashIPB  = "192.0.2.42"
)

type destroyCrashResult struct {
	Code   int    `json:"code"`
	Stdout string `json:"stdout"`
	Stderr string `json:"stderr"`
}

func runDestroyCrashChild(t *testing.T, mode string) {
	t.Helper()
	stoppedClock(t)
	dir := os.Getenv(destroyCrashDirEnv)
	serverURL := os.Getenv(destroyCrashURLEnv)
	outPath := os.Getenv(destroyCrashOutEnv)
	if dir == "" || serverURL == "" {
		t.Fatalf("missing child env: dir=%q url=%q", dir, serverURL)
	}

	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("CLOUDRU_CONFIG_DIR", dir)
	t.Setenv("CLOUDRU_PROJECT_ID", pvProject)
	t.Setenv("CLOUDRU_REGION", pvZone)
	t.Setenv("CLOUDRU_IMAGE_ID", pvImage)
	t.Setenv("CLOUDRU_KEY_ID", "00000000000000000000000000000000")
	t.Setenv("CLOUDRU_SECRET", "00000000000000000000000000000000")
	t.Setenv("EVO_LANG", "en")
	t.Chdir(dir)

	serverHost := strings.TrimPrefix(serverURL, "http://")
	oldBase := httpretry.DefaultBase
	httpretry.DefaultBase = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == serverHost {
			return http.DefaultTransport.RoundTrip(req)
		}
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(rec, `{}`)
		return rec.Result(), nil
	})
	t.Cleanup(func() { httpretry.DefaultBase = oldBase })

	oldIAM, oldCompute := auth.IAMEndpoint, tools.ComputeBaseURL
	auth.IAMEndpoint, tools.ComputeBaseURL = serverURL+"/token", serverURL
	t.Cleanup(func() { auth.IAMEndpoint, tools.ComputeBaseURL = oldIAM, oldCompute })

	adapter := provision.NewCloudRuAdapter(&http.Client{}, serverURL)
	adapter.Backoff = time.Millisecond
	adapter.SetToken("fake-token")

	oldEngine := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		if o == nil {
			o = map[string]any{}
		}
		e, err := buildEngine(o)
		if err != nil {
			return nil, err
		}
		e.Auth = previewToken{}
		e.Cloud = adapter
		e.Deployer = parityDeployer{}
		e.Probe = healthyProbe
		e.Timings = engine.Timings{
			DestroyPollInterval: 5 * time.Millisecond,
			DestroyPollTimeout:  200 * time.Millisecond,
			FIPRetryInterval:    5 * time.Millisecond,
		}
		return e, nil
	}
	t.Cleanup(func() { toolEngine = oldEngine })

	var args []string
	switch mode {
	case "destroy":
		args = []string{"--json", "--yes", "destroy"}
	case "vm_delete":
		args = []string{"--json", "--yes", "vm", "delete", destroyCrashVMID}
	case "doctor":
		args = []string{"--json", "doctor"}
	default:
		t.Fatalf("unknown child mode %q", mode)
	}

	code, out, errOut := runCLI(t, "", args...)
	if outPath != "" {
		raw, err := json.Marshal(destroyCrashResult{Code: code, Stdout: out, Stderr: errOut})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(outPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// End-to-end OS subprocess test: process #1 deletes the VM and releases A,
// then receives SIGKILL while blocked on the verifying GET of A (before
// returning or writing any final receipt). Verifies that retained user FIP B is
// already durably recorded before termination and preserved across independent
// child processes (retry destroy and doctor) until B is confirmed absent.
func TestDestroyScenario4_SubprocessCrashAfterAReleasePreservesB(t *testing.T) {
	if mode := os.Getenv(destroyCrashModeEnv); mode != "" {
		runDestroyCrashChild(t, mode)
		return
	}

	for _, mode := range []string{"destroy", "vm_delete"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			sf := &state.File{Version: 1}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:           destroyCrashVMID,
				VMID:         destroyCrashVMID,
				VMName:       "app-vm",
				ProjectID:    pvProject,
				VMIP:         destroyCrashIPA,
				FloatingIPID: destroyCrashFIPA,
				Status:       "running",
				CreatedAt:    time.Now().Add(-5 * time.Minute),
				UpdatedAt:    time.Now().Add(-5 * time.Minute),
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			vmAlive := true
			fipAAlive := true
			fipBAlive := true
			blockGetA := true
			var deletedFIPs []string
			reachedGetA := make(chan struct{})
			unblockGetA := make(chan struct{})
			var reachedOnce, unblockOnce sync.Once
			t.Cleanup(func() { unblockOnce.Do(func() { close(unblockGetA) }) })

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				p := r.URL.Path
				switch {
				case p == "/token":
					_, _ = io.WriteString(w, `{"access_token":"fake-token","expires_in":3600}`)
				case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
					mu.Lock()
					alive, aAlive := vmAlive, fipAAlive
					mu.Unlock()
					items := []map[string]any{}
					if alive {
						ifaces := []map[string]any{
							{"id": destroyCrashIfA, "name": "eth0", "type": "regular", "ip_address": "10.0.0.10", "primary": true, "state": "created"},
							{"id": destroyCrashIfB, "name": "eth1", "type": "regular", "ip_address": "10.0.0.20", "primary": false, "state": "created",
								"floating_ip": map[string]any{"id": destroyCrashFIPB, "name": "user-b", "ip_address": destroyCrashIPB, "state": "in_use"}},
						}
						if aAlive {
							ifaces[0]["floating_ip"] = map[string]any{"id": destroyCrashFIPA, "name": "fip-app-vm-1", "ip_address": destroyCrashIPA, "state": "in_use"}
						}
						items = append(items, map[string]any{
							"id": destroyCrashVMID, "name": "app-vm", "state": "active",
							"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
							"interfaces":        ifaces,
						})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "total": len(items)})
				case r.Method == http.MethodGet && p == "/api/v1/vms/"+destroyCrashVMID:
					mu.Lock()
					alive, aAlive := vmAlive, fipAAlive
					mu.Unlock()
					if !alive {
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, `{"code":5,"message":"resource not found"}`)
						return
					}
					ifaces := []map[string]any{
						{"id": destroyCrashIfA, "name": "eth0", "type": "regular", "ip_address": "10.0.0.10", "primary": true, "state": "created"},
						{"id": destroyCrashIfB, "name": "eth1", "type": "regular", "ip_address": "10.0.0.20", "primary": false, "state": "created",
							"floating_ip": map[string]any{"id": destroyCrashFIPB, "name": "user-b", "ip_address": destroyCrashIPB, "state": "in_use"}},
					}
					if aAlive {
						ifaces[0]["floating_ip"] = map[string]any{"id": destroyCrashFIPA, "name": "fip-app-vm-1", "ip_address": destroyCrashIPA, "state": "in_use"}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id": destroyCrashVMID, "name": "app-vm", "state": "active",
						"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
						"interfaces":        ifaces,
					})
				case r.Method == http.MethodDelete && p == "/api/v1/vms/"+destroyCrashVMID:
					mu.Lock()
					vmAlive = false
					mu.Unlock()
					w.WriteHeader(http.StatusNoContent)
				case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
					mu.Lock()
					aAlive, bAlive, alive := fipAAlive, fipBAlive, vmAlive
					mu.Unlock()
					items := []map[string]any{}
					if aAlive {
						items = append(items, map[string]any{
							"id": destroyCrashFIPA, "name": "fip-app-vm-1", "ip_address": destroyCrashIPA, "state": "in_use",
							"vm": map[string]any{"id": destroyCrashVMID, "name": "app-vm"},
						})
					}
					if bAlive {
						entryB := map[string]any{"id": destroyCrashFIPB, "name": "user-b", "ip_address": destroyCrashIPB, "state": "available"}
						if alive {
							entryB["state"] = "in_use"
							entryB["interface"] = map[string]any{"id": destroyCrashIfB, "name": "eth1"}
						}
						items = append(items, entryB)
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "total": len(items)})
				case r.Method == http.MethodGet && p == "/api/v1/interfaces":
					mu.Lock()
					alive := vmAlive
					mu.Unlock()
					items := []map[string]any{}
					if alive {
						items = append(items,
							map[string]any{"id": destroyCrashIfA, "name": "eth0", "vm": map[string]any{"id": destroyCrashVMID, "name": "app-vm"}, "security_groups": []any{}},
							map[string]any{"id": destroyCrashIfB, "name": "eth1", "vm": map[string]any{"id": destroyCrashVMID, "name": "app-vm"}, "security_groups": []any{},
								"floating_ip": map[string]any{"id": destroyCrashFIPB, "name": "user-b", "ip_address": destroyCrashIPB, "state": "in_use"}},
						)
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "total": len(items)})
				case r.Method == http.MethodGet && p == "/api/v1/security-groups":
					_, _ = io.WriteString(w, `{"items":[],"total":0}`)
				case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+destroyCrashFIPA:
					mu.Lock()
					aAlive, shouldBlock := fipAAlive, blockGetA
					mu.Unlock()
					if !aAlive && shouldBlock {
						reachedOnce.Do(func() { close(reachedGetA) })
						select {
						case <-r.Context().Done():
						case <-unblockGetA:
						}
						return
					}
					if !aAlive {
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, `{"detail":"Floating IP `+destroyCrashFIPA+` not found"}`)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"id": destroyCrashFIPA, "name": "fip-app-vm-1", "ip_address": destroyCrashIPA, "state": "available"})
				case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+destroyCrashFIPB:
					mu.Lock()
					bAlive := fipBAlive
					mu.Unlock()
					if !bAlive {
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, `{"detail":"Floating IP `+destroyCrashFIPB+` not found"}`)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"id": destroyCrashFIPB, "name": "user-b", "ip_address": destroyCrashIPB, "state": "available"})
				case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
					id := strings.TrimPrefix(p, "/api/v1/floating-ips/")
					mu.Lock()
					deletedFIPs = append(deletedFIPs, id)
					if id == destroyCrashFIPA {
						fipAAlive = false
					}
					mu.Unlock()
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"detail":"unexpected path"}`)
				}
			}))
			t.Cleanup(srv.Close)

			runChild := func(childMode string) destroyCrashResult {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				outPath := filepath.Join(t.TempDir(), childMode+".json")
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDestroyScenario4_SubprocessCrashAfterAReleasePreservesB$", "-test.count=1")
				cmd.Env = append(os.Environ(),
					destroyCrashModeEnv+"="+childMode,
					destroyCrashURLEnv+"="+srv.URL,
					destroyCrashDirEnv+"="+dir,
					destroyCrashOutEnv+"="+outPath,
				)
				combined, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("child %s failed: %v\n%s", childMode, err, string(combined))
				}
				raw, err := os.ReadFile(outPath)
				if err != nil {
					t.Fatalf("read child %s result: %v\n%s", childMode, err, string(combined))
				}
				var res destroyCrashResult
				if err := json.Unmarshal(raw, &res); err != nil {
					t.Fatalf("decode child %s result: %v\n%s", childMode, err, string(raw))
				}
				return res
			}

			// Process #1: start real child process and kill it abruptly (SIGKILL)
			// after DELETE A has succeeded and while verifying GET A is in flight.
			ctx1, cancel1 := context.WithTimeout(t.Context(), time.Minute)
			defer cancel1()
			cmd1 := exec.CommandContext(ctx1, os.Args[0], "-test.run=^TestDestroyScenario4_SubprocessCrashAfterAReleasePreservesB$", "-test.count=1")
			cmd1.Env = append(os.Environ(),
				destroyCrashModeEnv+"="+mode,
				destroyCrashURLEnv+"="+srv.URL,
				destroyCrashDirEnv+"="+dir,
			)
			var child1Logs strings.Builder
			cmd1.Stdout, cmd1.Stderr = &child1Logs, &child1Logs
			if err := cmd1.Start(); err != nil {
				t.Fatalf("start child 1: %v", err)
			}
			select {
			case <-reachedGetA:
			case <-time.After(30 * time.Second):
				_ = cmd1.Process.Kill()
				_ = cmd1.Wait()
				t.Fatalf("child 1 did not reach verifying GET A after releasing A:\n%s", child1Logs.String())
			}

			intentDir := intent.Dir(dir)
			// Before child 1 exits: retained B must already be durably persisted on disk.
			pendingBeforeKill := intent.Pending(intentDir)
			if !slices.ContainsFunc(pendingBeforeKill, func(in intent.Intent) bool {
				return in.Tool == "destroy" && in.FloatingIPRetained && slices.Contains(in.RetainedFloatingIPIDs, destroyCrashFIPB)
			}) {
				_ = cmd1.Process.Kill()
				_ = cmd1.Wait()
				t.Fatalf("before SIGKILL: destroy receipt must already record retained B (%s), got %+v", destroyCrashFIPB, pendingBeforeKill)
			}

			// Abruptly terminate OS process #1 (SIGKILL) — no graceful post-delete write possible.
			if err := cmd1.Process.Kill(); err != nil {
				t.Fatalf("kill child 1: %v", err)
			}
			if waitErr := cmd1.Wait(); waitErr == nil {
				t.Fatalf("expected child 1 to terminate abnormally on SIGKILL")
			}
			unblockOnce.Do(func() { close(unblockGetA) })

			mu.Lock()
			gotDel1 := slices.Clone(deletedFIPs)
			blockGetA = false
			mu.Unlock()
			if !slices.Equal(gotDel1, []string{destroyCrashFIPA}) {
				t.Fatalf("after process 1 crash: deletedFIPs = %v, want [%s]", gotDel1, destroyCrashFIPA)
			}
			pendingAfterKill := intent.Pending(intentDir)
			if !slices.ContainsFunc(pendingAfterKill, func(in intent.Intent) bool {
				return in.Tool == "destroy" && in.FloatingIPRetained && slices.Contains(in.RetainedFloatingIPIDs, destroyCrashFIPB)
			}) {
				t.Fatalf("after SIGKILL: destroy receipt must preserve retained B (%s), got %+v", destroyCrashFIPB, pendingAfterKill)
			}

			// Process #2: fresh independent OS child process retries destroy.
			res2 := runChild(mode)
			if res2.Code != 0 || !strings.Contains(res2.Stdout, `"cleanup_pending": true`) || !strings.Contains(res2.Stdout, destroyCrashFIPB) {
				t.Fatalf("process 2 retry (%s) must preserve B (%s) with cleanup_pending=true: code=%d\nstdout: %s\nstderr: %s",
					mode, destroyCrashFIPB, res2.Code, res2.Stdout, res2.Stderr)
			}
			if strings.Contains(res2.Stdout, "release not confirmed") || strings.Contains(res2.Stdout, "не подтверждено") {
				t.Fatalf("process 2 must confirm A absence via GET 404 without unconfirmed-release warning:\n%s", res2.Stdout)
			}
			mu.Lock()
			gotDel2 := slices.Clone(deletedFIPs)
			mu.Unlock()
			if !slices.Equal(gotDel2, []string{destroyCrashFIPA}) {
				t.Fatalf("process 2 must send 0 extra FIP DELETEs (never B), got %v", gotDel2)
			}

			// Process #3: independent doctor subprocess while B still exists keeps receipt open.
			doc1 := runChild("doctor")
			if doc1.Code != 0 || !doctorHasPending(t, doc1.Stdout) || !strings.Contains(doc1.Stdout, destroyCrashFIPB) {
				t.Fatalf("doctor subprocess while B exists must keep pending warning naming %s (code=%d):\nstdout: %s\nstderr: %s",
					destroyCrashFIPB, doc1.Code, doc1.Stdout, doc1.Stderr)
			}
			if left := intent.Pending(intentDir); !slices.ContainsFunc(left, func(in intent.Intent) bool {
				return in.Tool == "destroy" && in.FloatingIPRetained && slices.Contains(in.RetainedFloatingIPIDs, destroyCrashFIPB)
			}) {
				t.Fatalf("doctor must keep destroy receipt with B (%s) open while B exists, left=%+v", destroyCrashFIPB, left)
			}

			// Process #4: once B is confirmed absent (GET 404), independent doctor closes receipt.
			mu.Lock()
			fipBAlive = false
			mu.Unlock()
			doc2 := runChild("doctor")
			if doc2.Code != 0 {
				t.Fatalf("doctor subprocess after B release failed (code=%d):\nstdout: %s\nstderr: %s", doc2.Code, doc2.Stdout, doc2.Stderr)
			}
			if left := intent.Pending(intentDir); len(left) != 0 {
				t.Fatalf("doctor must close destroy receipt once B is confirmed gone, left=%+v\n%s", left, doc2.Stdout)
			}
			// Subsequent independent doctor subprocess sees no pending operations at all.
			doc3 := runChild("doctor")
			if doc3.Code != 0 || doctorHasPending(t, doc3.Stdout) {
				t.Fatalf("doctor after receipt closure must report no pending operations (code=%d):\nstdout: %s\nstderr: %s", doc3.Code, doc3.Stdout, doc3.Stderr)
			}
		})
	}
}

// Explicit release_ip=false deletes the VM (recording outcome=deleted and
// clearing local deployments with 0 floating IP DELETEs) while preserving the
// kept floating IP UUID in an open destroy intent receipt so doctor and
// subsequent previews keep surfacing the billed address until confirmed gone.
func TestDestroy_ReleaseIPFalseRecordsRetainedFIPForDoctorAndPreview_CLIAndMCP(t *testing.T) {
	const (
		vmID  = "00000018-4444-4444-8444-000000000061"
		ifID  = "00000038-4444-4444-8444-000000000061"
		fipID = "00000028-4444-4444-8444-000000000061"
		pubIP = "192.0.2.61"
	)

	for _, surface := range []string{"cli_vm_delete", "mcp_destroy"} {
		t.Run(surface, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			prevEngine := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prevEngine(o)
				if err != nil {
					return nil, err
				}
				if jc, ok := e.Cloud.(jsonCloud); ok {
					e.Cloud = cutProvisionCloud{jsonCloud: jc}
				}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			var mu sync.Mutex
			vmAlive := true
			fipAlive := true
			fipDeletes := 0
			inner := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					p := r.URL.Path
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						mu.Lock()
						alive := vmAlive
						mu.Unlock()
						items := []map[string]any{}
						if alive {
							items = append(items, map[string]any{
								"id": vmID, "name": "keep-fip-vm", "state": "running",
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
								"interfaces": []any{map[string]any{
									"id": ifID, "name": "eth0", "type": "regular",
									"ip_address": "10.0.0.61", "primary": true, "state": "created",
									"floating_ip": map[string]any{"id": fipID, "name": "fip-keep-vm", "ip_address": pubIP, "state": "in_use"},
								}},
							})
						}
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && (p == "/api/v1/vms/"+vmID || p == "/api/v1.1/vms/"+vmID):
						mu.Lock()
						alive := vmAlive
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if !alive {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"code":5,"message":"resource not found"}`)
							return rec.Result(), nil
						}
						_, _ = fmt.Fprintf(rec, `{"id":%q,"name":"keep-fip-vm","state":"running"}`, vmID)
						return rec.Result(), nil
					case r.Method == http.MethodDelete && (p == "/api/v1/vms/"+vmID || p == "/api/v1.1/vms/"+vmID):
						mu.Lock()
						vmAlive = false
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						mu.Lock()
						alive := vmAlive
						hasFIP := fipAlive
						mu.Unlock()
						items := []map[string]any{}
						if hasFIP {
							row := map[string]any{"id": fipID, "name": "fip-keep-vm", "ip_address": pubIP}
							if alive {
								row["state"] = "in_use"
								row["interface"] = map[string]any{"id": ifID, "name": "eth0"}
							} else {
								row["state"] = "available"
							}
							items = append(items, row)
						}
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipID:
						mu.Lock()
						hasFIP := fipAlive
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if !hasFIP {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `[{"code":"floating_ip_not_found","message":"floating IP not found"}]`)
							return rec.Result(), nil
						}
						_, _ = fmt.Fprintf(rec, `{"id":%q,"name":"fip-keep-vm","ip_address":%q,"state":"available"}`, fipID, pubIP)
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/floating-ips/"+fipID:
						mu.Lock()
						fipDeletes++
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/interfaces":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"items": []map[string]any{{
								"id": ifID, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "keep-fip-vm"},
								"security_groups": []any{},
								"floating_ip":     map[string]any{"id": fipID, "ip_address": pubIP},
							}},
							"total": 1,
						})
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			sf := &state.File{Version: 1, Deployments: []state.DeploymentRecord{{
				ID:           "dep-keep",
				ProjectID:    pvProject,
				VMID:         vmID,
				VMName:       "keep-fip-vm",
				VMIP:         pubIP,
				FloatingIPID: fipID,
				Status:       "running",
				CreatedAt:    clock.Now(),
			}}}
			if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
				t.Fatal(err)
			}

			// Step 1: delete VM with explicit release_ip=false.
			var outRaw string
			switch surface {
			case "cli_vm_delete":
				newProcess()
				code, out, errOut := runCLI(t, "", "--json", "--yes", "vm", "delete", vmID, "--release-ip=false")
				if code != 0 {
					t.Fatalf("vm delete --release-ip=false failed (code=%d):\nstdout: %s\nstderr: %s", code, out, errOut)
				}
				outRaw = out
			case "mcp_destroy":
				newProcess()
				agent := mcp.New(toolEngine, "fixture")
				declareStateDir(agent)
				reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
					"name":      "destroy",
					"arguments": map[string]any{"vm_id": vmID, "release_ip": false, "confirmed": true},
				})
				if reply.isErr || reply.rpcErr != "" {
					t.Fatalf("MCP destroy release_ip=false failed: %+v", reply)
				}
				outRaw = reply.text
			}
			var got map[string]any
			if err := json.Unmarshal([]byte(outRaw), &got); err != nil {
				t.Fatalf("decode output: %v\n%s", err, outRaw)
			}
			if got["status"] != "ok" {
				t.Fatalf("status = %v, want ok\n%s", got["status"], outRaw)
			}
			mu.Lock()
			gotFIPDeletes := fipDeletes
			mu.Unlock()
			if gotFIPDeletes != 0 {
				t.Fatalf("expected 0 FIP DELETE calls, got %d", gotFIPDeletes)
			}
			sfAfter, err := state.Read(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			if len(sfAfter.Deployments) != 0 {
				t.Fatalf("expected local deployments cleared, got %+v", sfAfter.Deployments)
			}

			// Step 2: history records outcome=deleted for VM, and open destroy receipt keeps fipID.
			dir := intent.Dir(w.dir)
			pending := intent.Pending(dir)
			if len(pending) != 1 || pending[0].Tool != "destroy" || !pending[0].FloatingIPRetained ||
				!slices.Equal(pending[0].RetainedFloatingIPIDs, []string{fipID}) || pending[0].RetainedFloatingIPUnknown {
				t.Fatalf("expected 1 open retained-FIP destroy receipt with [%s], got %+v", fipID, pending)
			}
			hist, err := history.ReadSelected(history.DirOf(dir), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(hist.Lines, func(l history.Line) bool {
				return l.Tool == "destroy" && l.Outcome == history.Deleted && l.ResourceID == vmID
			}) {
				t.Fatalf("expected outcome=deleted history line for %s, got %+v", vmID, hist.Lines)
			}

			// Step 3: doctor warns about kept fipID while it exists.
			newProcess()
			docCode, docOut, docErr := runCLI(t, "", "--json", "doctor")
			if docCode != 0 || !doctorHasPending(t, docOut) || !strings.Contains(docOut, fipID) {
				t.Fatalf("doctor must report retained FIP %s while alive (code=%d):\nstdout: %s\nstderr: %s", fipID, docCode, docOut, docErr)
			}

			// Step 4: repeat preview still surfaces the kept fipID on both CLI and MCP.
			switch surface {
			case "cli_vm_delete":
				newProcess()
				_, prevOut, prevErr := runCLI(t, "", "--json", "vm", "delete", vmID, "--release-ip=false", "--dry-run")
				if !strings.Contains(prevOut, fipID) {
					t.Fatalf("repeat CLI preview must surface kept FIP %s:\nstdout: %s\nstderr: %s", fipID, prevOut, prevErr)
				}
			case "mcp_destroy":
				newProcess()
				agent := mcp.New(toolEngine, "fixture")
				declareStateDir(agent)
				prevReply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
					"name":      "destroy",
					"arguments": map[string]any{"vm_id": vmID, "release_ip": false},
				})
				if !strings.Contains(prevReply.text, fipID) {
					t.Fatalf("repeat MCP preview must surface kept FIP %s:\n%s", fipID, prevReply.text)
				}
			}

			// Step 5: once fipID is confirmed absent (404), doctor closes the receipt.
			mu.Lock()
			fipAlive = false
			mu.Unlock()
			newProcess()
			docCode2, docOut2, docErr2 := runCLI(t, "", "--json", "doctor")
			if docCode2 != 0 {
				t.Fatalf("doctor after FIP absence failed (code=%d): %s %s", docCode2, docOut2, docErr2)
			}
			if left := intent.Pending(dir); len(left) != 0 {
				t.Fatalf("doctor must close receipt once kept FIP %s is gone, left=%+v\n%s", fipID, left, docOut2)
			}
		})
	}
}

// In destroy preview with release_ip=false, a floating IP reported by both
// ListFloatingIPs and the VM's interface/card must be shown once (deduplicated
// by UUID/address) across CLI RU/EN/JSON and MCP previews.
func TestDestroyPreview_ReleaseIPFalseDeduplicatesFloatingIP_CLIAndMCP(t *testing.T) {
	const (
		vmID  = "00000018-5555-4555-8555-000000000071"
		ifID  = "00000038-5555-4555-8555-000000000071"
		fipID = "00000028-5555-4555-8555-000000000071"
		pubIP = "192.0.2.71"
	)

	cases := []struct {
		name    string
		lang    string
		surface string
	}{
		{"CLI_JSON", "en", "cli_json"},
		{"CLI_EN", "en", "cli_text"},
		{"CLI_RU", "ru", "cli_text"},
		{"MCP_EN", "en", "mcp"},
		{"MCP_RU", "ru", "mcp"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origLang := i18n.Lang()
			t.Cleanup(func() { i18n.SetLang(origLang) })
			w, _ := withJSONWorld(t)
			t.Setenv("EVO_LANG", tc.lang)
			if tc.lang == "ru" {
				i18n.SetLang(i18n.RU)
			} else {
				i18n.SetLang(i18n.EN)
			}
			prevEngine := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prevEngine(o)
				if err != nil {
					return nil, err
				}
				if jc, ok := e.Cloud.(jsonCloud); ok {
					e.Cloud = cutProvisionCloud{jsonCloud: jc}
				}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			inner := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					p := r.URL.Path
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"items": []map[string]any{{
								"id": vmID, "name": "dedup-fip-vm", "state": "running",
								"floating_ip":       pubIP,
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
								"interfaces": []any{map[string]any{
									"id": ifID, "name": "eth0", "type": "regular",
									"ip_address": "10.0.0.71", "primary": true, "state": "created",
									"floating_ip": map[string]any{"id": fipID, "name": "fip-dedup-vm", "ip_address": pubIP, "state": "in_use"},
								}},
							}},
							"total": 1,
						})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"items": []map[string]any{{
								"id": fipID, "name": "fip-dedup-vm", "ip_address": pubIP,
								"state":     "in_use",
								"vm":        map[string]any{"id": vmID, "name": "dedup-fip-vm"},
								"interface": map[string]any{"id": ifID, "name": "eth0"},
							}},
							"total": 1,
						})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/interfaces":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"items": []map[string]any{{
								"id": ifID, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "keep-fip-vm"},
								"security_groups": []any{},
								"floating_ip":     map[string]any{"id": fipID, "ip_address": pubIP},
							}},
							"total": 1,
						})
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			switch tc.surface {
			case "cli_json":
				newProcess()
				_, out, _ := runCLI(t, "", "--json", "vm", "delete", vmID, "--release-ip=false", "--dry-run")
				var prev map[string]any
				if err := json.Unmarshal([]byte(out), &prev); err != nil {
					t.Fatalf("decode preview JSON: %v\n%s", err, out)
				}
				fipField, _ := prev["floating_ip"].(string)
				if fipField == "" {
					if nested, _ := prev["preview"].(map[string]any); nested != nil {
						if details, _ := nested["details"].(map[string]any); details != nil {
							fipField, _ = details["floating_ip"].(string)
						}
					}
				}
				if strings.Count(fipField, pubIP) != 1 || strings.Count(fipField, fipID) != 1 {
					t.Errorf("floating_ip must mention %s and %s exactly once, got %q", pubIP, fipID, fipField)
				}
				if strings.Contains(fipField, "additional floating IP") || strings.Contains(fipField, "дополнительный floating IP") {
					t.Errorf("floating_ip must not duplicate as additional floating IP: %q", fipField)
				}
			case "cli_text":
				newProcess()
				_, out, errOut := runCLI(t, "", "vm", "delete", vmID, "--release-ip=false", "--dry-run")
				text := out + "\n" + errOut
				if strings.Count(text, fipID) != 1 {
					t.Errorf("CLI text preview must mention %s exactly once, got:\n%s", fipID, text)
				}
				if strings.Contains(text, "additional floating IP") || strings.Contains(text, "дополнительный floating IP") {
					t.Errorf("CLI text preview must not duplicate as additional floating IP:\n%s", text)
				}
			case "mcp":
				newProcess()
				agent := mcp.New(toolEngine, "fixture")
				declareStateDir(agent)
				reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
					"name":      "destroy",
					"arguments": map[string]any{"vm_id": vmID, "release_ip": false},
				})
				var prev map[string]any
				if err := json.Unmarshal([]byte(reply.text), &prev); err != nil {
					t.Fatalf("decode MCP preview: %v\n%s", err, reply.text)
				}
				fipField, _ := prev["floating_ip"].(string)
				if fipField == "" {
					if nested, _ := prev["preview"].(map[string]any); nested != nil {
						if details, _ := nested["details"].(map[string]any); details != nil {
							fipField, _ = details["floating_ip"].(string)
						}
					}
				}
				if strings.Count(fipField, pubIP) != 1 || strings.Count(fipField, fipID) != 1 {
					t.Errorf("MCP floating_ip must mention %s and %s exactly once, got %q", pubIP, fipID, fipField)
				}
				if strings.Contains(fipField, "additional floating IP") || strings.Contains(fipField, "дополнительный floating IP") {
					t.Errorf("MCP floating_ip must not duplicate as additional floating IP: %q", fipField)
				}
			}
		})
	}
}

// Under evo mcp --allow-project, repeating confirmed destroy after a VM has
// already been deleted with a retained floating IP (either via release_ip=false
// or an external user-owned floating IP) returns NOT_FOUND with 0 extra DELETEs,
// preserves the open retained-FIP receipt for doctor, and never appends an
// unknown line that resurrects the deleted VM in history.live.
func TestDestroy_MCPAllowProject_RepeatConfirmedPreservesRetainedFIPAndHistory(t *testing.T) {
	const (
		vmID = "00000019-1111-4111-8111-000000000081"
		ifA  = "00000031-1111-4111-8111-000000000081"
		ifB  = "00000032-1111-4111-8111-000000000082"
		fipA = "00000021-1111-4111-8111-000000000081"
		fipB = "00000022-1111-4111-8111-000000000082"
		ipA  = "192.0.2.81"
		ipB  = "192.0.2.82"
	)

	cases := []struct {
		name           string
		releaseIP      bool
		withExternalB  bool
		wantRetainedID string
		wantFIPDeletes int
	}{
		{
			name:           "release_ip_false_keeps_fip_A",
			releaseIP:      false,
			withExternalB:  false,
			wantRetainedID: fipA,
			wantFIPDeletes: 0,
		},
		{
			name:           "external_fip_B_kept_on_default_release",
			releaseIP:      true,
			withExternalB:  true,
			wantRetainedID: fipB,
			wantFIPDeletes: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			prevEngine := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prevEngine(o)
				if err != nil {
					return nil, err
				}
				if jc, ok := e.Cloud.(jsonCloud); ok {
					e.Cloud = cutProvisionCloud{jsonCloud: jc}
				}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			var mu sync.Mutex
			vmAlive := true
			fipAAlive := true
			fipBAlive := tc.withExternalB
			vmDeletes := 0
			fipDeletes := 0

			inner := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "iam.api.cloud.ru" && r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/token" {
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(rec, `{"access_token":"test-token","expires_in":3600}`)
					return rec.Result(), nil
				}
				if r.URL.Host == "compute.api.cloud.ru" {
					p := r.URL.Path
					mu.Lock()
					alive := vmAlive
					aAlive := fipAAlive
					bAlive := fipBAlive
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						items := []map[string]any{}
						if alive {
							ifaces := []any{map[string]any{
								"id": ifA, "name": "eth0", "type": "regular",
								"ip_address": "10.0.0.81", "primary": true, "state": "created",
								"floating_ip": map[string]any{"id": fipA, "name": "fip-allow-vm", "ip_address": ipA, "state": "in_use"},
							}}
							if bAlive {
								ifaces = append(ifaces, map[string]any{
									"id": ifB, "name": "eth1", "type": "regular",
									"ip_address": "10.0.0.82", "primary": false, "state": "created",
									"floating_ip": map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "in_use"},
								})
							}
							items = append(items, map[string]any{
								"id": vmID, "name": "allow-vm", "state": "running",
								"floating_ip":       ipA,
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
								"interfaces":        ifaces,
							})
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if !alive {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = rec.WriteString(`{"message":"not found"}`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"id": vmID, "name": "allow-vm", "state": "running",
							"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
						})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
						mu.Lock()
						vmDeletes++
						vmAlive = false
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						var items []map[string]any
						if aAlive {
							row := map[string]any{"id": fipA, "name": "fip-allow-vm", "ip_address": ipA, "state": "available"}
							if alive {
								row["state"] = "in_use"
								row["vm"] = map[string]any{"id": vmID, "name": "allow-vm"}
								row["interface"] = map[string]any{"id": ifA, "name": "eth0"}
							}
							items = append(items, row)
						}
						if bAlive {
							row := map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "available"}
							if alive {
								row["state"] = "in_use"
								row["vm"] = map[string]any{"id": vmID, "name": "allow-vm"}
								row["interface"] = map[string]any{"id": ifB, "name": "eth1"}
							}
							items = append(items, row)
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if !aAlive {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `[{"code":"floating_ip_not_found","message":"floating IP not found"}]`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipA, "name": "fip-allow-vm", "ip_address": ipA, "state": "available"})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipB:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if !bAlive {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `[{"code":"floating_ip_not_found","message":"floating IP not found"}]`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "available"})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/security-groups":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/floating-ips/"+fipA:
						mu.Lock()
						fipDeletes++
						fipAAlive = false
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/floating-ips/"+fipB:
						mu.Lock()
						fipDeletes++
						fipBAlive = false
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/interfaces":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						var items []map[string]any
						if alive {
							items = append(items, map[string]any{
								"id": ifA, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "allow-vm"},
								"security_groups": []any{},
								"floating_ip":     map[string]any{"id": fipA, "ip_address": ipA},
							})
							if bAlive {
								items = append(items, map[string]any{
									"id": ifB, "name": "eth1", "vm": map[string]any{"id": vmID, "name": "allow-vm"},
									"security_groups": []any{},
									"floating_ip":     map[string]any{"id": fipB, "ip_address": ipB},
								})
							}
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			sf := &state.File{Version: 1, Deployments: []state.DeploymentRecord{{
				ID:           "dep-allow-vm",
				ProjectID:    pvProject,
				VMID:         vmID,
				VMName:       "allow-vm",
				VMIP:         ipA,
				FloatingIPID: fipA,
				Status:       "running",
				CreatedAt:    clock.Now(),
			}}}
			if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
				t.Fatal(err)
			}

			// Seed the initial VM creation line in history so Live() would catch any resurrection.
			dir := intent.Dir(w.dir)
			if err := history.Append(history.DirOf(dir), history.Line{
				Time:       clock.Now().UTC().Format(time.RFC3339),
				IntentID:   "0123456789abcdef",
				Tool:       "provision",
				Surface:    "mcp",
				ProjectID:  pvProject,
				Kind:       "VM",
				ResourceID: vmID,
				Outcome:    history.Created,
				StateDir:   w.dir,
			}); err != nil {
				t.Fatal(err)
			}

			destroyArgs := map[string]any{
				"vm_id":      vmID,
				"release_ip": tc.releaseIP,
				"confirmed":  true,
			}

			verifyInvariants := func(step string) {
				t.Helper()
				mu.Lock()
				gotVMDel := vmDeletes
				gotFIPDel := fipDeletes
				mu.Unlock()
				if gotVMDel != 1 {
					t.Fatalf("%s: VM DELETE count = %d, want 1", step, gotVMDel)
				}
				if gotFIPDel != tc.wantFIPDeletes {
					t.Fatalf("%s: FIP DELETE count = %d, want %d", step, gotFIPDel, tc.wantFIPDeletes)
				}
				pending := intent.Pending(dir)
				if len(pending) != 1 || pending[0].Tool != "destroy" || !pending[0].FloatingIPRetained ||
					!slices.Equal(pending[0].RetainedFloatingIPIDs, []string{tc.wantRetainedID}) || pending[0].RetainedFloatingIPUnknown {
					t.Fatalf("%s: expected 1 retained-FIP receipt for %s, got %+v", step, tc.wantRetainedID, pending)
				}
				histAns := callStdioTool(t, "history", map[string]any{}, "--allow-project", pvProject)
				if histAns.isErr {
					t.Fatalf("%s: history tool failed: %s", step, histAns.text)
				}
				var histOut struct {
					Live []map[string]any `json:"live"`
				}
				if err := json.Unmarshal([]byte(histAns.text), &histOut); err != nil {
					t.Fatalf("%s: decode history: %v\n%s", step, err, histAns.text)
				}
				if len(histOut.Live) != 0 {
					t.Fatalf("%s: expected history.live == [], got %+v\nfull: %s", step, histOut.Live, histAns.text)
				}
				docAns := callStdioTool(t, "doctor", map[string]any{}, "--allow-project", pvProject)
				if docAns.isErr || !doctorHasPending(t, docAns.text) || !strings.Contains(docAns.text, tc.wantRetainedID) {
					t.Fatalf("%s: doctor must keep reporting retained FIP %s: err=%v text=%s", step, tc.wantRetainedID, docAns.isErr, docAns.text)
				}
			}

			// Call 1: deletes VM, opens retained-FIP receipt.
			ans1 := callStdioTool(t, "destroy", destroyArgs, "--allow-project", pvProject)
			var out1 map[string]any
			if ans1.isErr || json.Unmarshal([]byte(ans1.text), &out1) != nil || out1["status"] != "ok" {
				t.Fatalf("call 1 want status=ok, got err=%v text=%s", ans1.isErr, ans1.text)
			}
			verifyInvariants("after call 1")

			// Calls 2 and 3 (including fresh MCP server restart on each call):
			// NOT_FOUND, 0 extra DELETEs, receipt and history.live preserved.
			for attempt := 2; attempt <= 3; attempt++ {
				newProcess()
				ans := callStdioTool(t, "destroy", destroyArgs, "--allow-project", pvProject)
				var out map[string]any
				if !ans.isErr || json.Unmarshal([]byte(ans.text), &out) != nil || out["reason"] != "NOT_FOUND" {
					t.Fatalf("call %d want NOT_FOUND error under --allow-project, got err=%v text=%s", attempt, ans.isErr, ans.text)
				}
				verifyInvariants(fmt.Sprintf("after call %d (restarted server)", attempt))
			}
		})
	}
}

// When release_ip=false has both a confirmed bound floating IP (B) and an
// unconfirmed candidate floating IP (A) — including when A matches the VM's
// primary external IP without a recorded FloatingIPID or shares an IP with a
// conflicting non-empty UUID — the preview must display BOTH B and A with their
// distinct statuses across CLI JSON, CLI EN/RU text, and MCP.
func TestDestroyPreview_ReleaseIPFalse_BoundsAndCandidatesBothShown(t *testing.T) {
	const (
		vmID    = "00000019-1111-4111-8111-000000000091"
		otherVM = "00000019-1111-4111-8111-000000000099"
		ifB     = "00000031-1111-4111-8111-000000000091"
		fipA    = "00000021-1111-4111-8111-000000000091"
		fipB    = "00000022-1111-4111-8111-000000000092"
		ipA     = "192.0.2.91"
		ipB     = "192.0.2.92"
	)

	scenarios := []struct {
		name    string
		candIP  string
		wantIDs []string
		wantIPs []string
	}{
		{
			name:    "distinct_bound_B_and_unconfirmed_candidate_A",
			candIP:  ipA,
			wantIDs: []string{fipB, fipA},
			wantIPs: []string{ipB, ipA},
		},
		{
			name:    "same_IP_conflicting_non_empty_UUIDs_kept",
			candIP:  ipB,
			wantIDs: []string{fipB, fipA},
			wantIPs: []string{ipB},
		},
	}

	surfaces := []struct {
		name string
		lang string
	}{
		{name: "cli_json", lang: "en"},
		{name: "cli_text_en", lang: "en"},
		{name: "cli_text_ru", lang: "ru"},
		{name: "mcp_en", lang: "en"},
		{name: "mcp_ru", lang: "ru"},
	}

	for _, sc := range scenarios {
		for _, sf := range surfaces {
			t.Run(sc.name+"/"+sf.name, func(t *testing.T) {
				origLang := i18n.Lang()
				t.Cleanup(func() { i18n.SetLang(origLang) })
				t.Setenv("EVO_LANG", sf.lang)
				if sf.lang == "ru" {
					i18n.SetLang(i18n.RU)
				} else {
					i18n.SetLang(i18n.EN)
				}

				w, _ := withJSONWorld(t)
				prevEngine := toolEngine
				toolEngine = func(o map[string]any) (*engine.Engine, error) {
					e, err := prevEngine(o)
					if err != nil {
						return nil, err
					}
					if jc, ok := e.Cloud.(jsonCloud); ok {
						e.Cloud = cutProvisionCloud{jsonCloud: jc}
					}
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prevEngine })

				mutatingCalls := 0
				inner := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						if r.Method != http.MethodGet {
							mutatingCalls++
						}
						p := r.URL.Path
						switch {
						case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"items": []map[string]any{{
									"id": vmID, "name": "mixed-fip-vm", "state": "running",
									"floating_ip":       sc.candIP,
									"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
									"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
									"interfaces": []any{map[string]any{
										"id": ifB, "name": "eth0", "type": "regular",
										"ip_address": "10.0.0.91", "primary": true, "state": "created",
										"floating_ip": map[string]any{"id": fipB, "name": "bound-b", "ip_address": ipB, "state": "in_use"},
									}},
								}},
								"total": 1,
							})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"items": []map[string]any{
									{
										"id": fipB, "name": "bound-b", "ip_address": ipB,
										"state":     "in_use",
										"vm":        map[string]any{"id": vmID, "name": "mixed-fip-vm"},
										"interface": map[string]any{"id": ifB, "name": "eth0"},
									},
									{
										// Contradictory binding: claims another VM while matching VM's primary IP.
										"id": fipA, "name": "unconfirmed-a", "ip_address": sc.candIP,
										"state": "in_use",
										"vm":    map[string]any{"id": otherVM, "name": "other-vm"},
									},
								},
								"total": 2,
							})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/interfaces":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"items": []map[string]any{{
									"id": ifB, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "mixed-fip-vm"},
									"security_groups": []any{},
									"floating_ip":     map[string]any{"id": fipB, "ip_address": ipB},
								}},
								"total": 1,
							})
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				extractFIPField := func(raw string) string {
					t.Helper()
					var prev map[string]any
					if err := json.Unmarshal([]byte(raw), &prev); err != nil {
						t.Fatalf("decode JSON preview: %v\n%s", err, raw)
					}
					fipField, _ := prev["floating_ip"].(string)
					if fipField == "" {
						if nested, _ := prev["preview"].(map[string]any); nested != nil {
							if details, _ := nested["details"].(map[string]any); details != nil {
								fipField, _ = details["floating_ip"].(string)
							}
						}
					}
					return fipField
				}

				var rendered string
				switch {
				case strings.HasPrefix(sf.name, "cli_json"):
					newProcess()
					_, out, _ := runCLI(t, "", "--json", "vm", "delete", vmID, "--release-ip=false", "--dry-run")
					rendered = extractFIPField(out)
				case strings.HasPrefix(sf.name, "cli_text"):
					newProcess()
					_, out, errOut := runCLI(t, "", "vm", "delete", vmID, "--release-ip=false", "--dry-run")
					rendered = out + "\n" + errOut
				case strings.HasPrefix(sf.name, "mcp_"):
					newProcess()
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "destroy",
						"arguments": map[string]any{"vm_id": vmID, "release_ip": false},
					})
					rendered = extractFIPField(reply.text)
				}

				if mutatingCalls != 0 {
					t.Fatalf("preview must make 0 mutating calls, got %d", mutatingCalls)
				}
				for _, id := range sc.wantIDs {
					if !strings.Contains(rendered, id) {
						t.Errorf("%s preview lost floating IP UUID %s:\n%s", sf.name, id, rendered)
					}
				}
				for _, ip := range sc.wantIPs {
					if !strings.Contains(rendered, ip) {
						t.Errorf("%s preview lost floating IP address %s:\n%s", sf.name, ip, rendered)
					}
				}
				wantConfirmed := "will be kept (release_ip=false)"
				wantUnconfirmed := "VM binding unconfirmed"
				if sf.lang == "ru" {
					wantConfirmed = "будет сохранён (release_ip=false"
					wantUnconfirmed = "привязка к ВМ не подтверждена"
				}
				if !strings.Contains(rendered, wantConfirmed) {
					t.Errorf("%s preview missing confirmed status %q:\n%s", sf.name, wantConfirmed, rendered)
				}
				if !strings.Contains(rendered, wantUnconfirmed) {
					t.Errorf("%s preview missing unconfirmed status %q:\n%s", sf.name, wantUnconfirmed, rendered)
				}
			})
		}
	}
}

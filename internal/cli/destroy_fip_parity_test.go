// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"testing/synctest"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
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
				ID:              vmID,
				VMID:            vmID,
				VMName:          "app-vm",
				ProjectID:       pvProject,
				VMIP:            ipA,
				FloatingIPID:    fipA,
				FloatingIPOwned: true,
				Status:          "running",
				CreatedAt:       time.Now(),
				UpdatedAt:       time.Now(),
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
			for _, leaked := range []string{"_floating_ip_retained", "_retained_floating_ip_ids", "_retained_floating_ip_unknown", "_released_floating_ip_ids", "_retained_fip_only_cleanup", "_bound_absent_confirmed", "_state_read_error"} {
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
		runDestroyPollCase(t, string(surf), func(t *testing.T) {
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
				ID:              vmID,
				VMID:            vmID,
				VMName:          "app-vm",
				ProjectID:       pvProject,
				VMIP:            ipA,
				FloatingIPID:    fipA,
				FloatingIPOwned: true,
				Status:          "running",
				CreatedAt:       t0.Add(-5 * time.Minute),
				UpdatedAt:       t0.Add(-5 * time.Minute),
			})
			if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
				t.Fatal(err)
			}
			dir := intent.Dir(w.dir)

			// Attempt 1: VM deleted, A actually deleted, verifying GET A fails (lost response), B remains.
			newProcess()
			switch surf {
			case surfEvoDestroy:
				code, out, errOut := runDestroyCLI(t, "--json", "--yes", "destroy")
				if code != 0 || !strings.Contains(out, `"cleanup_pending": true`) {
					t.Fatalf("attempt 1 evo destroy: code=%d out=%s err=%s", code, out, errOut)
				}
			case surfVMDelete:
				code, out, errOut := runDestroyCLI(t, "--json", "--yes", "vm", "delete", vmID)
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
				code, out, errOut := runDestroyCLI(t, "--json", "--yes", "destroy")
				if code != 0 || !strings.Contains(out, `"status": "partial"`) || !strings.Contains(out, `"cleanup_pending": true`) {
					t.Fatalf("attempt 2 evo destroy: code=%d out=%s err=%s", code, out, errOut)
				}
				retry2Out = out
			case surfVMDelete:
				code, out, errOut := runDestroyCLI(t, "--json", "--yes", "vm", "delete", vmID)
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
			docCode1, docOut1, docErr1 := runDestroyCLI(t, "--json", "doctor")
			if docCode1 != 0 || !doctorHasPending(t, docOut1) || !strings.Contains(docOut1, fipB) {
				t.Fatalf("doctor while B exists must keep pending warning naming %s (code=%d):\n%s\n%s", fipB, docCode1, docOut1, docErr1)
			}

			// Once B is released (GET B -> 404), doctor confirms absence and closes the receipt.
			mu.Lock()
			fipBAlive = false
			mu.Unlock()
			newProcess()
			docCode2, docOut2, docErr2 := runDestroyCLI(t, "--json", "doctor")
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
			DestroyPollTimeout:  parityTimings.DestroyPollTimeout,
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
				ID:              destroyCrashVMID,
				VMID:            destroyCrashVMID,
				VMName:          "app-vm",
				ProjectID:       pvProject,
				VMIP:            destroyCrashIPA,
				FloatingIPID:    destroyCrashFIPA,
				FloatingIPOwned: true,
				Status:          "running",
				CreatedAt:       time.Now().Add(-5 * time.Minute),
				UpdatedAt:       time.Now().Add(-5 * time.Minute),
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
					case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
						return consentJSON(http.StatusOK, `{"id":"`+vmID+`","name":"dedup-fip-vm","state":"running"}`), nil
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
// unconfirmed candidate floating IP (A) — including when B is recorded in state,
// when a second VM interface reports contradictory UUID A,
// or when A and B share an IP with conflicting non-empty UUIDs — the preview
// and final destroy answer must display BOTH B and A with their
// distinct statuses across CLI JSON, CLI EN/RU text, and MCP, without hiding
// uncertainty or promoting A to confirmed.
func TestDestroyPreview_ReleaseIPFalse_BoundsAndCandidatesBothShown(t *testing.T) {
	const (
		vmID    = "00000019-1111-4111-8111-000000000091"
		otherVM = "00000019-1111-4111-8111-000000000099"
		ifB     = "00000031-1111-4111-8111-000000000091"
		ifA     = "00000032-1111-4111-8111-000000000092"
		fipA    = "00000021-1111-4111-8111-000000000091"
		fipB    = "00000022-1111-4111-8111-000000000092"
		ipA     = "192.0.2.91"
		ipB     = "192.0.2.92"
	)

	scenarios := []struct {
		name               string
		candIP             string
		recordBInState     bool
		secondIfaceReports bool
		verifyConfirm      bool
		exactOnce          bool
		wantIDs            []string
		wantIPs            []string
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
		{
			name:           "recorded_primary_B_in_state_with_conflicting_A_same_IP",
			candIP:         ipB,
			recordBInState: true,
			verifyConfirm:  true,
			exactOnce:      true,
			wantIDs:        []string{fipB, fipA},
			wantIPs:        []string{ipB},
		},
		{
			name:               "second_iface_contradictory_A_distinct_IP",
			candIP:             ipA,
			secondIfaceReports: true,
			verifyConfirm:      true,
			exactOnce:          true,
			wantIDs:            []string{fipB, fipA},
			wantIPs:            []string{ipB, ipA},
		},
		{
			name:               "second_iface_contradictory_A_same_IP",
			candIP:             ipB,
			secondIfaceReports: true,
			exactOnce:          true,
			wantIDs:            []string{fipB, fipA},
			wantIPs:            []string{ipB},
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

				if sc.recordBInState {
					st := &state.File{Version: 1, Deployments: []state.DeploymentRecord{{
						ID:           "dep-mixed-b",
						ProjectID:    pvProject,
						VMID:         vmID,
						VMName:       "mixed-fip-vm",
						VMIP:         ipB,
						FloatingIPID: fipB,
						Status:       "running",
						CreatedAt:    clock.Now(),
					}}}
					if err := state.Write(state.DefaultPath(w.dir), st); err != nil {
						t.Fatal(err)
					}
				}

				var mu sync.Mutex
				vmAlive := true
				mutatingCalls := 0
				fipDeletes := 0
				inner := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						if r.Method != http.MethodGet {
							mu.Lock()
							mutatingCalls++
							mu.Unlock()
						}
						p := r.URL.Path
						mu.Lock()
						alive := vmAlive
						mu.Unlock()
						switch {
						case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							items := []map[string]any{}
							if alive {
								ifaces := []any{map[string]any{
									"id": ifB, "name": "eth0", "type": "regular",
									"ip_address": "10.0.0.91", "primary": true, "state": "created",
									"floating_ip": map[string]any{"id": fipB, "name": "bound-b", "ip_address": ipB, "state": "in_use"},
								}}
								if sc.secondIfaceReports {
									ifaces = append(ifaces, map[string]any{
										"id": ifA, "name": "eth1", "type": "regular",
										"ip_address": "10.0.0.92", "primary": false, "state": "created",
										"floating_ip": map[string]any{"id": fipA, "name": "unconfirmed-a", "ip_address": sc.candIP, "state": "in_use"},
									})
								}
								items = append(items, map[string]any{
									"id": vmID, "name": "mixed-fip-vm", "state": "running",
									"floating_ip":       sc.candIP,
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
								"id": vmID, "name": "mixed-fip-vm", "state": "running",
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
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
							rowB := map[string]any{
								"id": fipB, "name": "bound-b", "ip_address": ipB, "state": "available",
							}
							if alive {
								rowB["state"] = "in_use"
								rowB["vm"] = map[string]any{"id": vmID, "name": "mixed-fip-vm"}
								rowB["interface"] = map[string]any{"id": ifB, "name": "eth0"}
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"items": []map[string]any{
									rowB,
									{
										// Contradictory binding: claims another VM while matching target's IP/interface.
										"id": fipA, "name": "unconfirmed-a", "ip_address": sc.candIP,
										"state": "in_use",
										"vm":    map[string]any{"id": otherVM, "name": "other-vm"},
									},
								},
								"total": 2,
							})
							return rec.Result(), nil
						case r.Method == http.MethodGet && (p == "/api/v1/floating-ips/"+fipB || p == "/api/v1/floating-ips/"+fipA):
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							id := strings.TrimPrefix(p, "/api/v1/floating-ips/")
							ip := ipB
							if id == fipA {
								ip = sc.candIP
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"id": id, "ip_address": ip, "state": "available"})
							return rec.Result(), nil
						case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
							mu.Lock()
							fipDeletes++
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
									"id": ifB, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "mixed-fip-vm"},
									"security_groups": []any{},
									"floating_ip":     map[string]any{"id": fipB, "ip_address": ipB},
								})
								if sc.secondIfaceReports {
									items = append(items, map[string]any{
										"id": ifA, "name": "eth1", "vm": map[string]any{"id": vmID, "name": "mixed-fip-vm"},
										"security_groups": []any{},
										"floating_ip":     map[string]any{"id": fipA, "ip_address": sc.candIP},
									})
								}
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/security-groups":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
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

				mu.Lock()
				gotMut := mutatingCalls
				mu.Unlock()
				if gotMut != 0 {
					t.Fatalf("preview must make 0 mutating calls, got %d", gotMut)
				}
				for _, id := range sc.wantIDs {
					if sc.exactOnce {
						if strings.Count(rendered, id) != 1 {
							t.Errorf("%s preview must mention UUID %s exactly once, got count=%d:\n%s", sf.name, id, strings.Count(rendered, id), rendered)
						}
					} else if !strings.Contains(rendered, id) {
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
				// For contradictory A, A must appear after the unconfirmed status, never inside the confirmed segment.
				if sc.secondIfaceReports || sc.recordBInState {
					idxUnconf := strings.Index(rendered, wantUnconfirmed)
					idxA := strings.Index(rendered, fipA)
					if idxUnconf < 0 || idxA < idxUnconf {
						t.Errorf("%s preview must place contradictory %s under unconfirmed status (%q), got:\n%s", sf.name, fipA, wantUnconfirmed, rendered)
					}
				}

				if !sc.verifyConfirm {
					return
				}

				// Confirmed delete with release_ip=false: verify final answer consistency,
				// 0 FIP DELETEs, cleanup_pending=true, uncertain receipt preserved, and doctor keeps it open.
				var confirmRendered string
				var confirmJSON map[string]any
				switch {
				case strings.HasPrefix(sf.name, "cli_json"):
					newProcess()
					code, out, errOut := runCLI(t, "", "--json", "--yes", "vm", "delete", vmID, "--release-ip=false")
					if code != 0 {
						t.Fatalf("cli_json confirmed delete failed (code %d): %s %s", code, out, errOut)
					}
					if err := json.Unmarshal([]byte(out), &confirmJSON); err != nil {
						t.Fatalf("decode cli_json result: %v\n%s", err, out)
					}
					confirmRendered, _ = confirmJSON["floating_ip"].(string)
				case strings.HasPrefix(sf.name, "cli_text"):
					newProcess()
					code, out, errOut := runCLI(t, "", "--yes", "vm", "delete", vmID, "--release-ip=false")
					if code != 0 {
						t.Fatalf("cli_text confirmed delete failed (code %d): %s %s", code, out, errOut)
					}
					confirmRendered = out + "\n" + errOut
				case strings.HasPrefix(sf.name, "mcp_"):
					newProcess()
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "destroy",
						"arguments": map[string]any{"vm_id": vmID, "release_ip": false, "confirmed": true},
					})
					if reply.isErr {
						t.Fatalf("mcp confirmed delete failed: %s", reply.text)
					}
					if err := json.Unmarshal([]byte(reply.text), &confirmJSON); err != nil {
						t.Fatalf("decode mcp result: %v\n%s", err, reply.text)
					}
					confirmRendered, _ = confirmJSON["floating_ip"].(string)
				}

				mu.Lock()
				gotFIPDel := fipDeletes
				mu.Unlock()
				if gotFIPDel != 0 {
					t.Fatalf("%s confirmed delete with release_ip=false must send 0 FIP DELETEs, got %d", sf.name, gotFIPDel)
				}
				for _, id := range sc.wantIDs {
					if !strings.Contains(confirmRendered, id) {
						t.Errorf("%s final destroy answer lost floating IP UUID %s:\n%s", sf.name, id, confirmRendered)
					}
				}
				if confirmJSON != nil {
					if confirmJSON["cleanup_pending"] != true {
						t.Errorf("%s final destroy answer must set cleanup_pending=true when contradictory A exists, got %+v", sf.name, confirmJSON)
					}
				}
				dir := intent.Dir(w.dir)
				pending := intent.Pending(dir)
				if len(pending) != 1 || !pending[0].FloatingIPRetained || !pending[0].RetainedFloatingIPUnknown {
					t.Fatalf("%s receipt must preserve FloatingIPRetained=true and RetainedFloatingIPUnknown=true, got %+v", sf.name, pending)
				}
				// doctor must NOT auto-close the uncertain receipt.
				newProcess()
				docCode, docOut, docErr := runCLI(t, "", "--json", "doctor")
				if docCode != 0 || !doctorHasPending(t, docOut) {
					t.Fatalf("%s doctor must keep uncertain receipt open (code=%d): out=%s err=%s", sf.name, docCode, docOut, docErr)
				}
				if len(intent.Pending(dir)) != 1 {
					t.Fatalf("%s doctor unexpectedly closed uncertain receipt: %+v", sf.name, intent.Pending(dir))
				}
			})
		}
	}
}

// When an unconfirmed evo-named FIP A (fip-qa-vm-test,
// UUID 3333...) and a user-owned FIP B (user-ip, UUID 4444..., bound to the VM)
// share the exact same external IP 192.0.2.13, confirmed destroy with default
// release_ip=true MUST NEVER delete user FIP B (0 DELETE calls on B), regardless
// of FIP list order ([A, B] vs [B, A]) and whether a local state record exists,
// while surfacing BOTH UUIDs in preview and final answer across all 5 channels.
func TestDestroy_UUIDConflictSameIP_NeverDeletesUserFIP(t *testing.T) {
	const (
		vmID    = "00000019-1111-4111-8111-000000000113"
		ifaceID = "00000031-1111-4111-8111-000000000113"
		fipA    = "33333333-3333-4333-8333-333333333333"
		fipB    = "44444444-4444-4444-8444-444444444444"
		sameIP  = "192.0.2.13"
	)

	orders := []struct {
		name   string
		aFirst bool
	}{
		{name: "order_A_then_B", aFirst: true},
		{name: "order_B_then_A", aFirst: false},
	}
	stateModes := []struct {
		name           string
		hasState       bool
		recordedFIPID  string
		expectReleaseA bool
	}{
		{name: "no_local_state", hasState: false},
		{name: "with_legacy_state", hasState: true},
		{name: "with_recorded_fip_a", hasState: true, recordedFIPID: fipA, expectReleaseA: true},
	}
	channels := []struct {
		name string
		lang string
	}{
		{name: "cli_json", lang: "en"},
		{name: "cli_en", lang: "en"},
		{name: "cli_ru", lang: "ru"},
		{name: "mcp", lang: "en"},
		{name: "mcp_allow_project", lang: "en"},
	}

	for _, ord := range orders {
		for _, sm := range stateModes {
			for _, ch := range channels {
				t.Run(ord.name+"/"+sm.name+"/"+ch.name, func(t *testing.T) {
					origLang := i18n.Lang()
					t.Cleanup(func() { i18n.SetLang(origLang) })
					t.Setenv("EVO_LANG", ch.lang)
					if ch.lang == "ru" {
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

					if sm.hasState {
						st := &state.File{Version: 1, Deployments: []state.DeploymentRecord{{
							ID:              "dep-qa-vm",
							ProjectID:       pvProject,
							VMID:            vmID,
							VMName:          "qa-vm",
							VMIP:            sameIP,
							FloatingIPID:    sm.recordedFIPID,
							FloatingIPOwned: sm.recordedFIPID != "",
							Status:          "running",
							CreatedAt:       clock.Now(),
						}}}
						if err := state.Write(state.DefaultPath(w.dir), st); err != nil {
							t.Fatal(err)
						}
					}

					var mu sync.Mutex
					vmAlive := true
					fipADeleted := false
					var deletedFIPs []string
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
							aGone := fipADeleted
							mu.Unlock()
							switch {
							case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
								rec := httptest.NewRecorder()
								rec.Header().Set("Content-Type", "application/json")
								items := []map[string]any{}
								if alive {
									items = append(items, map[string]any{
										"id": vmID, "name": "qa-vm", "state": "running",
										"floating_ip":       sameIP,
										"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
										"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
										"interfaces": []any{map[string]any{
											"id": ifaceID, "name": "eth0", "type": "regular",
											"ip_address": "10.0.0.13", "primary": true, "state": "created",
											"floating_ip": map[string]any{"id": fipB, "name": "user-ip", "ip_address": sameIP, "state": "in_use"},
										}},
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
									"id": vmID, "name": "qa-vm", "state": "running",
									"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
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
								rowA := map[string]any{
									"id": fipA, "name": "fip-qa-vm-test", "ip_address": sameIP, "state": "available",
								}
								rowB := map[string]any{
									"id": fipB, "name": "user-ip", "ip_address": sameIP, "state": "available",
								}
								if alive {
									rowB["state"] = "in_use"
									rowB["interface"] = map[string]any{"id": ifaceID, "name": "eth0"}
								}
								var items []map[string]any
								if aGone {
									items = []map[string]any{rowB}
								} else if ord.aFirst {
									items = []map[string]any{rowA, rowB}
								} else {
									items = []map[string]any{rowB, rowA}
								}
								_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
								return rec.Result(), nil
							case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
								rec := httptest.NewRecorder()
								rec.Header().Set("Content-Type", "application/json")
								if aGone {
									rec.WriteHeader(http.StatusNotFound)
									_, _ = io.WriteString(rec, `{"message":"floating ip not found"}`)
									return rec.Result(), nil
								}
								_ = json.NewEncoder(rec).Encode(map[string]any{
									"id": fipA, "name": "fip-qa-vm-test", "ip_address": sameIP, "state": "available",
								})
								return rec.Result(), nil
							case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipB:
								rec := httptest.NewRecorder()
								rec.Header().Set("Content-Type", "application/json")
								rowB := map[string]any{
									"id": fipB, "name": "user-ip", "ip_address": sameIP, "state": "available",
								}
								if alive {
									rowB["state"] = "in_use"
									rowB["interface"] = map[string]any{"id": ifaceID, "name": "eth0"}
								}
								_ = json.NewEncoder(rec).Encode(rowB)
								return rec.Result(), nil
							case r.Method == http.MethodGet && p == "/api/v1/interfaces":
								rec := httptest.NewRecorder()
								rec.Header().Set("Content-Type", "application/json")
								var items []map[string]any
								if alive {
									items = append(items, map[string]any{
										"id": ifaceID, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "qa-vm"},
										"security_groups": []any{},
										"floating_ip":     map[string]any{"id": fipB, "ip_address": sameIP},
									})
								}
								_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
								return rec.Result(), nil
							case r.Method == http.MethodGet && p == "/api/v1/security-groups":
								rec := httptest.NewRecorder()
								rec.Header().Set("Content-Type", "application/json")
								_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
								return rec.Result(), nil
							case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
								id := strings.TrimPrefix(p, "/api/v1/floating-ips/")
								mu.Lock()
								deletedFIPs = append(deletedFIPs, id)
								if id == fipA {
									fipADeleted = true
								}
								mu.Unlock()
								rec := httptest.NewRecorder()
								rec.WriteHeader(http.StatusNoContent)
								return rec.Result(), nil
							}
						}
						return inner(r)
					}

					var previewOut, confirmOut string
					switch ch.name {
					case "cli_json":
						newProcess()
						_, out, _ := runCLI(t, "", "--json", "vm", "delete", vmID, "--dry-run")
						previewOut = out
						newProcess()
						code, out, errOut := runCLI(t, "", "--json", "--yes", "vm", "delete", vmID)
						if code != 0 {
							t.Fatalf("cli_json destroy failed (code %d): %s %s", code, out, errOut)
						}
						confirmOut = out
					case "cli_en", "cli_ru":
						newProcess()
						_, out, errOut := runCLI(t, "", "vm", "delete", vmID, "--dry-run")
						previewOut = out + "\n" + errOut
						newProcess()
						code, out, errOut := runCLI(t, "", "--yes", "vm", "delete", vmID)
						if code != 0 {
							t.Fatalf("%s destroy failed (code %d): %s %s", ch.name, code, out, errOut)
						}
						confirmOut = out
					case "mcp":
						newProcess()
						agent := mcp.New(toolEngine, "fixture")
						declareStateDir(agent)
						prev, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
							"name":      "destroy",
							"arguments": map[string]any{"vm_id": vmID},
						})
						previewOut = prev.text
						ans, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
							"name":      "destroy",
							"arguments": map[string]any{"vm_id": vmID, "confirmed": true},
						})
						if ans.isErr {
							t.Fatalf("mcp destroy failed: %s", ans.text)
						}
						confirmOut = ans.text
					case "mcp_allow_project":
						newProcess()
						prev := callStdioTool(t, "destroy", map[string]any{"vm_id": vmID}, "--allow-project", pvProject)
						previewOut = prev.text
						ans := callStdioTool(t, "destroy", map[string]any{"vm_id": vmID, "confirmed": true}, "--allow-project", pvProject)
						if ans.isErr {
							t.Fatalf("mcp --allow-project destroy failed: %s", ans.text)
						}
						confirmOut = ans.text
					}

					mu.Lock()
					gotDeletedFIPs := slices.Clone(deletedFIPs)
					mu.Unlock()
					if slices.Contains(gotDeletedFIPs, fipB) {
						t.Fatalf("CRITICAL REGRESSION: user FIP B (%s) was DELETED! deletedFIPs=%v", fipB, gotDeletedFIPs)
					}
					if sm.expectReleaseA {
						if !slices.Equal(gotDeletedFIPs, []string{fipA}) {
							t.Fatalf("expected exactly recorded FIP A (%s) deleted and 0 DELETE B, got %v", fipA, gotDeletedFIPs)
						}
						if ch.name == "cli_json" || ch.name == "mcp" || ch.name == "mcp_allow_project" {
							var resp map[string]any
							if err := json.Unmarshal([]byte(confirmOut), &resp); err != nil {
								t.Fatalf("decode %s destroy JSON: %v\n%s", ch.name, err, confirmOut)
							}
							if resp["released_floating_ip"] != sameIP || resp["released_floating_ip_id"] != fipA {
								t.Errorf("%s: want released_floating_ip=%q released_floating_ip_id=%q, got %v", ch.name, sameIP, fipA, resp)
							}
							if !slices.Contains(untrustedList(resp["_untrusted"]), "released_floating_ip_id") {
								t.Errorf("%s: _untrusted %v must contain released_floating_ip_id", ch.name, resp["_untrusted"])
							}
						}
					} else if len(gotDeletedFIPs) != 0 {
						t.Fatalf("expected 0 FIP DELETE calls on UUID conflict, got %v", gotDeletedFIPs)
					}
					for _, id := range []string{fipA, fipB} {
						if !strings.Contains(previewOut, id) {
							t.Errorf("preview must show both conflicting UUIDs; missing %s:\n%s", id, previewOut)
						}
						if !strings.Contains(confirmOut, id) {
							t.Errorf("final destroy response must show both conflicting UUIDs; missing %s:\n%s", id, confirmOut)
						}
					}
				})
			}
		}
	}
}

// Three consecutive confirmed destroy calls on CLI RU/EN/JSON,
// plain MCP, and MCP --allow-project must preserve the exact original retained-FIP
// receipt file (same filename, Intent ID, and SHA-256), send 0 repeat DELETEs,
// and keep history.live empty.
func TestDestroy_RepeatConfirmedPreservesOriginalReceiptFileAndSHA256(t *testing.T) {
	const (
		vmID = "00000019-1111-4111-8111-000000000171"
		ifA  = "00000031-1111-4111-8111-000000000171"
		fipA = "00000021-1111-4111-8111-000000000171"
		ipA  = "192.0.2.171"
	)

	channels := []struct {
		name string
		lang string
	}{
		{name: "cli_json", lang: "en"},
		{name: "cli_en", lang: "en"},
		{name: "cli_ru", lang: "ru"},
		{name: "mcp_plain", lang: "en"},
		{name: "mcp_allow_project", lang: "en"},
	}

	receiptSnapshot := func(t *testing.T, dir string) (filename, intentID, digest string) {
		t.Helper()
		pending := intent.Pending(dir)
		if len(pending) != 1 || !pending[0].FloatingIPRetained {
			t.Fatalf("expected 1 retained-FIP receipt in %s, got %+v", dir, pending)
		}
		intentID = pending[0].ID
		filename = intentID + ".json"
		raw, err := os.ReadFile(filepath.Join(dir, filename))
		if err != nil {
			t.Fatalf("read receipt %s: %v", filename, err)
		}
		sum := sha256.Sum256(raw)
		return filename, intentID, hex.EncodeToString(sum[:])
	}

	for _, ch := range channels {
		t.Run(ch.name, func(t *testing.T) {
			origLang := i18n.Lang()
			t.Cleanup(func() { i18n.SetLang(origLang) })
			t.Setenv("EVO_LANG", ch.lang)
			if ch.lang == "ru" {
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

			var mu sync.Mutex
			vmAlive := true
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
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						items := []map[string]any{}
						if alive {
							items = append(items, map[string]any{
								"id": vmID, "name": "repeat-vm", "state": "running",
								"floating_ip":       ipA,
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
								"interfaces": []any{map[string]any{
									"id": ifA, "name": "eth0", "type": "regular",
									"ip_address": "10.0.0.71", "primary": true, "state": "created",
									"floating_ip": map[string]any{"id": fipA, "name": "user-keep-a", "ip_address": ipA, "state": "in_use"},
								}},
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
							"id": vmID, "name": "repeat-vm", "state": "running",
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
						row := map[string]any{"id": fipA, "name": "user-keep-a", "ip_address": ipA, "state": "available"}
						if alive {
							row["state"] = "in_use"
							row["vm"] = map[string]any{"id": vmID, "name": "repeat-vm"}
							row["interface"] = map[string]any{"id": ifA, "name": "eth0"}
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": []map[string]any{row}, "total": 1})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/interfaces":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						var items []map[string]any
						if alive {
							items = append(items, map[string]any{
								"id": ifA, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "repeat-vm"},
								"security_groups": []any{},
								"floating_ip":     map[string]any{"id": fipA, "ip_address": ipA},
							})
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/security-groups":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
						mu.Lock()
						fipDeletes++
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			dir := intent.Dir(w.dir)
			runOnce := func(attempt int) {
				t.Helper()
				newProcess()
				switch ch.name {
				case "cli_json":
					code, out, errOut := runCLI(t, "", "--json", "--yes", "vm", "delete", vmID, "--release-ip=false")
					if code != 0 {
						t.Fatalf("attempt %d cli_json failed (code %d): %s %s", attempt, code, out, errOut)
					}
				case "cli_en", "cli_ru":
					code, out, errOut := runCLI(t, "", "--yes", "vm", "delete", vmID, "--release-ip=false")
					if code != 0 {
						t.Fatalf("attempt %d %s failed (code %d): %s %s", attempt, ch.name, code, out, errOut)
					}
				case "mcp_plain":
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "destroy",
						"arguments": map[string]any{"vm_id": vmID, "release_ip": false, "confirmed": true},
					})
					if reply.isErr {
						t.Fatalf("attempt %d mcp_plain failed: %s", attempt, reply.text)
					}
				case "mcp_allow_project":
					ans := callStdioTool(t, "destroy", map[string]any{"vm_id": vmID, "release_ip": false, "confirmed": true}, "--allow-project", pvProject)
					if attempt == 1 && ans.isErr {
						t.Fatalf("attempt 1 mcp_allow_project failed: %s", ans.text)
					}
					if attempt > 1 && (!ans.isErr || !strings.Contains(ans.text, "NOT_FOUND")) {
						t.Fatalf("attempt %d mcp_allow_project want NOT_FOUND, got err=%v text=%s", attempt, ans.isErr, ans.text)
					}
				}
			}

			runOnce(1)
			origFile, origID, origSHA := receiptSnapshot(t, dir)

			for attempt := 2; attempt <= 3; attempt++ {
				runOnce(attempt)
				gotFile, gotID, gotSHA := receiptSnapshot(t, dir)
				if gotFile != origFile || gotID != origID || gotSHA != origSHA {
					t.Fatalf("attempt %d replaced retained-FIP receipt! orig=(%s, %s, %s) got=(%s, %s, %s)",
						attempt, origFile, origID, origSHA, gotFile, gotID, gotSHA)
				}
				mu.Lock()
				gotVMDels, gotFIPDels := vmDeletes, fipDeletes
				mu.Unlock()
				if gotVMDels != 1 || gotFIPDels != 0 {
					t.Fatalf("attempt %d unexpected DELETE counts: vm=%d (want 1) fip=%d (want 0)", attempt, gotVMDels, gotFIPDels)
				}
				// history.live must be empty.
				newProcess()
				if ch.name == "mcp_allow_project" {
					hAns := callStdioTool(t, "history", map[string]any{}, "--allow-project", pvProject)
					var histOut struct {
						Live []map[string]any `json:"live"`
					}
					if hAns.isErr || json.Unmarshal([]byte(hAns.text), &histOut) != nil || len(histOut.Live) != 0 {
						t.Fatalf("attempt %d history.live must be empty, got err=%v text=%s", attempt, hAns.isErr, hAns.text)
					}
				} else {
					code, out, errOut := runCLI(t, "", "--json", "history")
					var histOut struct {
						Live []map[string]any `json:"live"`
					}
					if code != 0 || json.Unmarshal([]byte(out), &histOut) != nil || len(histOut.Live) != 0 {
						t.Fatalf("attempt %d history.live must be empty (code=%d): out=%s err=%s", attempt, code, out, errOut)
					}
				}
			}
		})
	}
}

// Two-step Held deletion (DELETE 202 ->
// deleting -> restart evo mcp --allow-project -> VM disappears from project
// list) with an external user FIP B must:
//   - return NOT_FOUND on step 2 (H9),
//   - keep the retained-FIP receipt open and intact for doctor,
//   - clear the stale unknown entry for the deleted VM from history.live with
//     exactly one terminal deleted line,
//   - keep foreign project VMs returning NOT_FOUND with 0 cloud mutations,
//     no disclosure of the foreign project, unchanged receipts, unchanged
//     history.live, and no false terminal deleted entry (H9).
func TestDestroy_MCPAllowProject_TwoStepHeldDeletingThenGoneClearsHistoryLive(t *testing.T) {
	const (
		vmID      = "00000019-1111-4111-8111-000000000172"
		foreignVM = "00000019-1111-4111-8111-000000000999"
		ifB       = "00000032-1111-4111-8111-000000000172"
		fipB      = "00000022-1111-4111-8111-000000000172"
		ipB       = "192.0.2.172"
	)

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
		// Short wait timeout on Step 1 so WaitVMGone hits call budget and returns deleting/Held.
		e.Timings.DestroyPollInterval = 10 * time.Millisecond
		e.Timings.DestroyPollTimeout = 5 * time.Second
		return e, nil
	}
	t.Cleanup(func() { toolEngine = prevEngine })

	var mu sync.Mutex
	vmState := "running" // "running" -> "deleting" -> "gone"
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
			st := vmState
			mu.Unlock()
			switch {
			case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				items := []map[string]any{}
				if st != "gone" {
					items = append(items, map[string]any{
						"id": vmID, "name": "held-allow-vm", "state": st,
						"floating_ip":       ipB,
						"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
						"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
						"interfaces": []any{map[string]any{
							"id": ifB, "name": "eth0", "type": "regular",
							"ip_address": "10.0.0.72", "primary": true, "state": "created",
							"floating_ip": map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "in_use"},
						}},
					})
				}
				_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
				return rec.Result(), nil
			case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				if st == "gone" {
					rec.WriteHeader(http.StatusNotFound)
					_, _ = rec.WriteString(`{"message":"not found"}`)
					return rec.Result(), nil
				}
				_ = json.NewEncoder(rec).Encode(map[string]any{
					"id": vmID, "name": "held-allow-vm", "state": st,
					"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
				})
				return rec.Result(), nil
			case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
				mu.Lock()
				vmDeletes++
				vmState = "deleting"
				mu.Unlock()
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusAccepted)
				return rec.Result(), nil
			case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				rowB := map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "available"}
				if st != "gone" {
					rowB["state"] = "in_use"
					rowB["vm"] = map[string]any{"id": vmID, "name": "held-allow-vm"}
					rowB["interface"] = map[string]any{"id": ifB, "name": "eth0"}
				}
				_ = json.NewEncoder(rec).Encode(map[string]any{"items": []map[string]any{rowB}, "total": 1})
				return rec.Result(), nil
			case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipB:
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "available"})
				return rec.Result(), nil
			case r.Method == http.MethodGet && p == "/api/v1/interfaces":
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				var items []map[string]any
				if st != "gone" {
					items = append(items, map[string]any{
						"id": ifB, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "held-allow-vm"},
						"security_groups": []any{},
						"floating_ip":     map[string]any{"id": fipB, "ip_address": ipB},
					})
				}
				_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
				return rec.Result(), nil
			case r.Method == http.MethodGet && p == "/api/v1/security-groups":
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
				return rec.Result(), nil
			case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
				mu.Lock()
				fipDeletes++
				mu.Unlock()
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusNoContent)
				return rec.Result(), nil
			}
		}
		return inner(r)
	}

	dir := intent.Dir(w.dir)
	// Seed initial provision history line so LiveByProject verifies both create and Held delete clear.
	if err := history.Append(history.DirOf(dir), history.Line{
		Time:       clock.Now().UTC().Format(time.RFC3339),
		IntentID:   "fedcba9876543210",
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

	// Step 1: DELETE 202 -> WaitVMGone hits MCP call budget -> status=deleting + Held receipt with fipB.
	reg := tools.New(toolEngine)
	reg.SetStateDir(w.dir)
	reg.SetProjectBound()
	reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
	reg.SetCallBudget(500 * time.Millisecond)
	destroyTool, ok := reg.Lookup("destroy")
	if !ok {
		t.Fatal("destroy tool not found in registry")
	}
	var ans1Text string
	var ans1Err bool
	synctest.Test(t, func(t *testing.T) {
		ans1Text, ans1Err = destroyTool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
	})
	var out1 map[string]any
	if ans1Err || json.Unmarshal([]byte(ans1Text), &out1) != nil || out1["status"] != "deleting" {
		t.Fatalf("step 1 want status=deleting, got err=%v text=%s", ans1Err, ans1Text)
	}
	pending1 := intent.Pending(dir)
	if len(pending1) != 1 || !pending1[0].Held || !pending1[0].FloatingIPRetained || !slices.Equal(pending1[0].RetainedFloatingIPIDs, []string{fipB}) {
		t.Fatalf("step 1 want 1 Held retained-FIP receipt for %s, got %+v", fipB, pending1)
	}
	heldRaw1, err := os.ReadFile(filepath.Join(dir, pending1[0].ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	heldSHA1 := sha256.Sum256(heldRaw1)

	// Between steps: VM disappears from the project list and MCP server restarts.
	mu.Lock()
	vmState = "gone"
	mu.Unlock()
	newProcess()

	// Snapshot live history and terminal deleted count before the foreign VM call.
	countDeletedLines := func(intentID, resourceID string) int {
		j, err := history.ReadAll(history.DirOf(dir), nil)
		if err != nil {
			t.Fatalf("history.Read: %v", err)
		}
		n := 0
		for _, l := range j.Lines {
			if l.Outcome == history.Deleted && (intentID != "" && l.IntentID == intentID || resourceID != "" && l.ResourceID == resourceID) {
				n++
			}
		}
		return n
	}
	readLive := func() []map[string]any {
		hAns := callStdioTool(t, "history", map[string]any{}, "--allow-project", pvProject)
		var out struct {
			Live []map[string]any `json:"live"`
		}
		if hAns.isErr || json.Unmarshal([]byte(hAns.text), &out) != nil {
			t.Fatalf("history call failed: err=%v text=%s", hAns.isErr, hAns.text)
		}
		return out.Live
	}
	liveBeforeForeign := readLive()
	if len(liveBeforeForeign) == 0 {
		t.Fatalf("expected live unknown entry for held destroy before step 2, got []")
	}
	if got := countDeletedLines(pending1[0].ID, vmID); got != 0 {
		t.Fatalf("expected 0 deleted lines before step 2, got %d", got)
	}

	// Foreign project VM must return NOT_FOUND with 0 cloud mutations, no
	// foreign project disclosure, unchanged receipts (same SHA-256), unchanged
	// history.live, and no false terminal deleted entry (H9).
	fAns := callStdioTool(t, "destroy", map[string]any{"vm_id": foreignVM, "confirmed": true}, "--allow-project", pvProject)
	if !fAns.isErr || !strings.Contains(fAns.text, "NOT_FOUND") {
		t.Fatalf("foreign VM want NOT_FOUND (H9), got err=%v text=%s", fAns.isErr, fAns.text)
	}
	lowerForeign := strings.ToLower(fAns.text)
	for _, forbidden := range []string{"other project", "another project", "другой проект", "_bound_absent_confirmed"} {
		if strings.Contains(lowerForeign, forbidden) {
			t.Fatalf("foreign VM response leaked %q: %s", forbidden, fAns.text)
		}
	}
	if pAfterForeign := intent.Pending(dir); len(pAfterForeign) != 1 || pAfterForeign[0].ID != pending1[0].ID {
		t.Fatalf("foreign VM call must not alter receipts, got %+v", pAfterForeign)
	}
	heldRawForeign, err := os.ReadFile(filepath.Join(dir, pending1[0].ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(heldRawForeign) != heldSHA1 {
		t.Fatalf("foreign VM call modified Held receipt file on disk")
	}
	mu.Lock()
	afterForeignVMDels, afterForeignFIPDels := vmDeletes, fipDeletes
	mu.Unlock()
	if afterForeignVMDels != 1 || afterForeignFIPDels != 0 {
		t.Fatalf("foreign VM call must send 0 mutations, got vmDeletes=%d fipDeletes=%d", afterForeignVMDels, afterForeignFIPDels)
	}
	liveAfterForeign := readLive()
	beforeLiveJSON, _ := json.Marshal(liveBeforeForeign)
	afterLiveJSON, _ := json.Marshal(liveAfterForeign)
	if string(beforeLiveJSON) != string(afterLiveJSON) {
		t.Fatalf("foreign VM call altered history.live: before=%s after=%s", beforeLiveJSON, afterLiveJSON)
	}
	if got := countDeletedLines(pending1[0].ID, vmID); got != 0 {
		t.Fatalf("foreign VM call wrote false deleted line for %s: count=%d", vmID, got)
	}
	if got := countDeletedLines("", foreignVM); got != 0 {
		t.Fatalf("foreign VM call wrote false deleted line for foreign VM %s: count=%d", foreignVM, got)
	}

	// Step 2: repeat destroy on the now-gone VM under --allow-project -> NOT_FOUND (H9),
	// preserves Held receipt untouched for doctor, and clears unknown from history.live!
	ans2 := callStdioTool(t, "destroy", map[string]any{"vm_id": vmID, "confirmed": true}, "--allow-project", pvProject)
	if !ans2.isErr || !strings.Contains(ans2.text, "NOT_FOUND") {
		t.Fatalf("step 2 want NOT_FOUND under --allow-project, got err=%v text=%s", ans2.isErr, ans2.text)
	}
	if strings.Contains(ans2.text, "_bound_absent_confirmed") {
		t.Fatalf("step 2 leaked internal _bound_absent_confirmed field: %s", ans2.text)
	}
	if got := countDeletedLines(pending1[0].ID, vmID); got != 1 {
		t.Fatalf("step 2 want exactly 1 deleted line for %s, got %d", pending1[0].ID, got)
	}
	mu.Lock()
	gotVMDels, gotFIPDels := vmDeletes, fipDeletes
	mu.Unlock()
	if gotVMDels != 1 || gotFIPDels != 0 {
		t.Fatalf("unexpected DELETE counts after step 2: vm=%d (want 1) fip=%d (want 0)", gotVMDels, gotFIPDels)
	}
	pending2 := intent.Pending(dir)
	if len(pending2) != 1 || pending2[0].ID != pending1[0].ID || !pending2[0].FloatingIPRetained {
		t.Fatalf("step 2 must preserve original Held receipt %s, got %+v", pending1[0].ID, pending2)
	}
	heldRaw2, err := os.ReadFile(filepath.Join(dir, pending2[0].ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(heldRaw2) != heldSHA1 {
		t.Fatalf("step 2 modified Held receipt file on disk")
	}

	// history.live must be empty (no lingering unknown entry for the deleted VM).
	histAns := callStdioTool(t, "history", map[string]any{}, "--allow-project", pvProject)
	var histOut struct {
		Live []map[string]any `json:"live"`
	}
	if histAns.isErr || json.Unmarshal([]byte(histAns.text), &histOut) != nil || len(histOut.Live) != 0 {
		t.Fatalf("expected history.live == [] after step 2, got err=%v live=%+v full=%s", histAns.isErr, histOut.Live, histAns.text)
	}

	// doctor must keep reporting the retained external FIP B.
	docAns := callStdioTool(t, "doctor", map[string]any{}, "--allow-project", pvProject)
	if docAns.isErr || !doctorHasPending(t, docAns.text) || !strings.Contains(docAns.text, fipB) {
		t.Fatalf("doctor must keep reporting retained FIP %s: err=%v text=%s", fipB, docAns.isErr, docAns.text)
	}
}

// A project-bound Held retained-FIP delete receipt may
// record a terminal history.Deleted outcome ONLY when the allowed project's
// full VM list is read completely without error and confirms the VM is absent.
// Covers all 5 complete-list absence scenarios with receipt SHA-256 immutability, 0 repeat
// DELETEs, and H9 public NOT_FOUND preservation.
func TestDestroy_MCPAllowProject_HeldSettledOnlyByFullListAbsence(t *testing.T) {
	const (
		vmID      = "00000019-aaaa-4111-8111-00000000017a"
		vmIDUpper = "00000019-AAAA-4111-8111-00000000017A"
		vmIDMixed = "00000019-AaAa-4111-8111-00000000017A"
		otherVM   = "00000019-1111-4111-8111-000000000176"
		otherVM2  = "00000019-1111-4111-8111-000000000177"
		ifB       = "00000032-1111-4111-8111-000000000175"
		fipB      = "00000022-1111-4111-8111-000000000175"
		ipB       = "192.0.2.175"
	)

	type listMode int
	const (
		listNormal listMode = iota
		listIncompletePage
		listHTTP404
		listBlankIDRow
		listInvalidIDRow
		listTwoValidPages
	)

	type scenario struct {
		name               string
		targetVMID         string
		listVMID           string
		afterStep1VMState  string
		afterStep1ListMode listMode
		corruptStateJSON   bool
		repeatAfterGone    bool
		wantErr            bool
		wantReason         string
		wantDeleting       bool
		wantLiveUnknown    bool
		wantDeletedLines   int
	}

	scenarios := []scenario{
		{
			name:              "1_absent_in_full_list_records_single_deleted",
			afterStep1VMState: "gone",
			wantErr:           true,
			wantReason:        "NOT_FOUND",
			wantLiveUnknown:   false,
			wantDeletedLines:  1,
		},
		{
			name:              "2_deleting_with_unreadable_state_keeps_unknown_live",
			afterStep1VMState: "deleting",
			corruptStateJSON:  true,
			wantErr:           true,
			wantReason:        "NOT_FOUND",
			wantLiveUnknown:   true,
			wantDeletedLines:  0,
		},
		{
			name:              "3_deleting_continues_keeps_unknown_live",
			afterStep1VMState: "deleting",
			wantErr:           false,
			wantDeleting:      true,
			wantLiveUnknown:   true,
			wantDeletedLines:  0,
		},
		{
			name:               "4a_incomplete_list_pagination_keeps_unknown_live",
			afterStep1VMState:  "deleting",
			afterStep1ListMode: listIncompletePage,
			wantErr:            true,
			wantLiveUnknown:    true,
			wantDeletedLines:   0,
		},
		{
			name:               "4b_list_404_keeps_unknown_live",
			afterStep1VMState:  "deleting",
			afterStep1ListMode: listHTTP404,
			wantErr:            true,
			wantReason:         "VM_NOT_FOUND",
			wantLiveUnknown:    true,
			wantDeletedLines:   0,
		},
		{
			name:              "5_repeat_after_confirmed_absence_writes_no_duplicate_deleted",
			afterStep1VMState: "gone",
			repeatAfterGone:   true,
			wantErr:           true,
			wantReason:        "NOT_FOUND",
			wantLiveUnknown:   false,
			wantDeletedLines:  1,
		},
		{
			name:               "6_blank_id_row_in_list_keeps_unknown_live",
			afterStep1VMState:  "gone",
			afterStep1ListMode: listBlankIDRow,
			wantErr:            true,
			wantReason:         "API_ERROR",
			wantLiveUnknown:    true,
			wantDeletedLines:   0,
		},
		{
			name:               "7_two_valid_pages_absent_records_single_deleted",
			afterStep1VMState:  "gone",
			afterStep1ListMode: listTwoValidPages,
			wantErr:            true,
			wantReason:         "NOT_FOUND",
			wantLiveUnknown:    false,
			wantDeletedLines:   1,
		},
		{
			name:              "8_uuid_case_target_lower_list_upper_keeps_unknown_live",
			targetVMID:        vmID,
			listVMID:          vmIDUpper,
			afterStep1VMState: "deleting",
			wantErr:           false,
			wantDeleting:      true,
			wantLiveUnknown:   true,
			wantDeletedLines:  0,
		},
		{
			name:              "9_uuid_case_target_mixed_list_lower_keeps_unknown_live",
			targetVMID:        vmIDMixed,
			listVMID:          vmID,
			afterStep1VMState: "deleting",
			wantErr:           false,
			wantDeleting:      true,
			wantLiveUnknown:   true,
			wantDeletedLines:  0,
		},
		{
			name:              "10_uuid_case_target_lower_list_upper_unreadable_state_keeps_unknown_live",
			targetVMID:        vmID,
			listVMID:          vmIDUpper,
			afterStep1VMState: "deleting",
			corruptStateJSON:  true,
			wantErr:           true,
			wantReason:        "NOT_FOUND",
			wantLiveUnknown:   true,
			wantDeletedLines:  0,
		},
		{
			name:               "11_invalid_non_uuid_row_in_list_keeps_unknown_live",
			afterStep1VMState:  "gone",
			afterStep1ListMode: listInvalidIDRow,
			wantErr:            true,
			wantReason:         "NOT_FOUND",
			wantLiveUnknown:    true,
			wantDeletedLines:   0,
		},
	}

	for _, sc := range scenarios {
		runDestroyPollCase(t, sc.name, func(t *testing.T) {
			reqVMID := sc.targetVMID
			if reqVMID == "" {
				reqVMID = vmID
			}
			listedVMID := sc.listVMID
			if listedVMID == "" {
				listedVMID = vmID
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
				e.Timings.DestroyPollInterval = 10 * time.Millisecond
				e.Timings.DestroyPollTimeout = 5 * time.Second
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			var mu sync.Mutex
			vmState := "running"
			mode := listNormal
			curListedID := reqVMID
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
					st := vmState
					curMode := mode
					rowVMID := curListedID
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						switch curMode {
						case listHTTP404:
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"message":"project not found"}`)
							return rec.Result(), nil
						case listIncompletePage:
							if r.URL.Query().Get("offset") != "" {
								rec.WriteHeader(http.StatusInternalServerError)
								_, _ = io.WriteString(rec, `{"message":"page 2 unavailable"}`)
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"items": []map[string]any{{
									"id": otherVM, "name": "other-vm", "state": "running",
									"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								}},
								"total": 2,
							})
							return rec.Result(), nil
						case listBlankIDRow:
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"items": []map[string]any{
									{
										"id": otherVM, "name": "other-vm", "state": "running",
										"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
									},
									{
										"id": "   ", "name": "blank-id-vm", "state": "deleting",
										"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
									},
								},
								"total": 2,
							})
							return rec.Result(), nil
						case listInvalidIDRow:
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"items": []map[string]any{
									{
										"id": otherVM, "name": "other-vm", "state": "running",
										"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
									},
									{
										"id": "not-a-valid-uuid", "name": "malformed-id-vm", "state": "deleting",
										"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
									},
								},
								"total": 2,
							})
							return rec.Result(), nil
						case listTwoValidPages:
							if r.URL.Query().Get("offset") == "1" {
								_ = json.NewEncoder(rec).Encode(map[string]any{
									"items": []map[string]any{{
										"id": otherVM2, "name": "other-vm-2", "state": "running",
										"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
									}},
									"total":  2,
									"offset": 1,
								})
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"items": []map[string]any{{
									"id": otherVM, "name": "other-vm-1", "state": "running",
									"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								}},
								"total":  2,
								"offset": 0,
							})
							return rec.Result(), nil
						}
						items := []map[string]any{}
						if st != "gone" {
							items = append(items, map[string]any{
								"id": rowVMID, "name": "held-vm", "state": st,
								"floating_ip":       ipB,
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
								"interfaces": []any{map[string]any{
									"id": ifB, "name": "eth0", "type": "regular",
									"ip_address": "10.0.0.75", "primary": true, "state": "created",
									"floating_ip": map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "in_use"},
								}},
							})
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/vms/") && strings.EqualFold(strings.TrimPrefix(p, "/api/v1/vms/"), vmID):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if st == "gone" {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"message":"not found"}`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"id": rowVMID, "name": "held-vm", "state": st,
							"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
						})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/vms/") && strings.EqualFold(strings.TrimPrefix(p, "/api/v1/vms/"), vmID):
						mu.Lock()
						vmDeletes++
						vmState = "deleting"
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusAccepted)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						rowB := map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "available"}
						if st != "gone" {
							rowB["state"] = "in_use"
							rowB["vm"] = map[string]any{"id": rowVMID, "name": "held-vm"}
							rowB["interface"] = map[string]any{"id": ifB, "name": "eth0"}
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": []map[string]any{rowB}, "total": 1})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/interfaces":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						var items []map[string]any
						if st != "gone" {
							items = append(items, map[string]any{
								"id": ifB, "name": "eth0", "vm": map[string]any{"id": rowVMID, "name": "held-vm"},
								"security_groups": []any{},
								"floating_ip":     map[string]any{"id": fipB, "ip_address": ipB},
							})
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/security-groups":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
						mu.Lock()
						fipDeletes++
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			dir := intent.Dir(w.dir)
			// Step 1: start destroy under project-bound registry -> DELETE 202 -> deleting + Held receipt with fipB.
			newBoundReg := func() *tools.Registry {
				reg := tools.New(toolEngine)
				reg.SetStateDir(w.dir)
				reg.SetProjectBound()
				reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
				reg.SetCallBudget(1200 * time.Millisecond)
				return reg
			}
			reg1 := newBoundReg()
			dTool1, ok := reg1.Lookup("destroy")
			if !ok {
				t.Fatal("destroy tool not found")
			}
			ans1Text, ans1Err := dTool1.Handler(context.Background(), map[string]any{"vm_id": reqVMID, "confirmed": true})
			var out1 map[string]any
			if ans1Err || json.Unmarshal([]byte(ans1Text), &out1) != nil || out1["status"] != "deleting" {
				t.Fatalf("step 1 want status=deleting, got err=%v text=%s", ans1Err, ans1Text)
			}
			pending1 := intent.Pending(dir)
			if len(pending1) != 1 || !pending1[0].Held || !pending1[0].FloatingIPRetained || !slices.Equal(pending1[0].RetainedFloatingIPIDs, []string{fipB}) {
				t.Fatalf("step 1 want 1 Held retained-FIP receipt for %s, got %+v", fipB, pending1)
			}
			heldID := pending1[0].ID
			heldPath := filepath.Join(dir, heldID+".json")
			heldRaw1, err := os.ReadFile(heldPath)
			if err != nil {
				t.Fatal(err)
			}
			heldSHA1 := sha256.Sum256(heldRaw1)

			// Configure Step 2 environment.
			mu.Lock()
			vmState = sc.afterStep1VMState
			mode = sc.afterStep1ListMode
			curListedID = listedVMID
			mu.Unlock()
			if sc.corruptStateJSON {
				if err := os.WriteFile(state.DefaultPath(w.dir), []byte("{corrupted-json"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			callStep := func() (string, bool) {
				newProcess()
				reg := newBoundReg()
				dTool, ok := reg.Lookup("destroy")
				if !ok {
					t.Fatal("destroy tool not found")
				}
				return dTool.Handler(context.Background(), map[string]any{"vm_id": reqVMID, "confirmed": true})
			}

			ans2Text, ans2Err := callStep()
			if sc.repeatAfterGone {
				// Step 3: repeat after already confirmed absent.
				ans2Text, ans2Err = callStep()
			}
			if ans2Err != sc.wantErr {
				t.Fatalf("step 2 isErr=%v, want %v; text=%s", ans2Err, sc.wantErr, ans2Text)
			}
			for _, leaked := range []string{"_bound_absent_confirmed", "_state_read_error"} {
				if strings.Contains(ans2Text, leaked) {
					t.Fatalf("internal %s field leaked into public response: %s", leaked, ans2Text)
				}
			}
			if sc.wantReason != "" {
				var errOut struct {
					Reason string `json:"reason"`
				}
				if err := json.Unmarshal([]byte(ans2Text), &errOut); err != nil {
					t.Fatalf("step 2 failed to decode error JSON: %v; text=%s", err, ans2Text)
				}
				if errOut.Reason != sc.wantReason {
					t.Fatalf("step 2 reason = %q, want %q; text=%s", errOut.Reason, sc.wantReason, ans2Text)
				}
			}
			if sc.wantDeleting {
				var out2 map[string]any
				if json.Unmarshal([]byte(ans2Text), &out2) != nil || out2["status"] != "deleting" {
					t.Fatalf("step 2 want status=deleting, got: %s", ans2Text)
				}
			}

			// 0 repeat DELETEs in all scenarios.
			mu.Lock()
			gotVMDels, gotFIPDels := vmDeletes, fipDeletes
			mu.Unlock()
			if gotVMDels != 1 || gotFIPDels != 0 {
				t.Fatalf("unexpected DELETE counts: vm=%d (want 1) fip=%d (want 0)", gotVMDels, gotFIPDels)
			}

			// Held receipt file must remain untouched on disk (same ID and SHA-256).
			pending2 := intent.Pending(dir)
			if len(pending2) != 1 || pending2[0].ID != heldID || !pending2[0].Held || !pending2[0].FloatingIPRetained {
				t.Fatalf("step 2 altered Held receipt: want %s, got %+v", heldID, pending2)
			}
			heldRaw2, err := os.ReadFile(heldPath)
			if err != nil {
				t.Fatal(err)
			}
			if sha256.Sum256(heldRaw2) != heldSHA1 {
				t.Fatalf("step 2 modified Held receipt file on disk")
			}

			// Verify journal deleted count and history.live state.
			j, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatalf("history.Read: %v", err)
			}
			deletedLines := 0
			errorLines := 0
			for _, l := range j.Lines {
				if l.IntentID == heldID && l.Outcome == history.Deleted {
					deletedLines++
				}
				if l.IntentID == heldID && l.Outcome == history.Error {
					errorLines++
				}
			}
			if errorLines != 0 {
				t.Fatalf("unexpected error journal lines for %s = %d (lines=%+v)", heldID, errorLines, j.Lines)
			}
			if deletedLines != sc.wantDeletedLines {
				t.Fatalf("deleted journal lines for %s = %d, want %d (lines=%+v)", heldID, deletedLines, sc.wantDeletedLines, j.Lines)
			}
			live := history.LiveByProject(j.Lines)
			hasLiveUnknown := false
			for _, l := range live {
				if l.IntentID == heldID && l.Outcome == history.Unknown {
					hasLiveUnknown = true
				}
			}
			if hasLiveUnknown != sc.wantLiveUnknown {
				t.Fatalf("history.live unknown for %s = %v, want %v (live=%+v)", heldID, hasLiveUnknown, sc.wantLiveUnknown, live)
			}
			if !sc.wantLiveUnknown && len(live) != 0 {
				t.Fatalf("expected history.live == [], got %+v", live)
			}
		})
	}
}

// Project-bound Held destroy receipts must survive unreadable local state.json
// (corrupted JSON and chmod 0000) and record terminal deletion without false
// error lines when the VM actually disappears — both when only the deployment's
// own recorded FIP A exists and when a separate user FIP B also exists.
func TestDestroy_MCPAllowProject_HeldSurvivesUnreadableState_OnlyAAndAB(t *testing.T) {
	const (
		vmID = "00000019-1111-4111-8111-000000000185"
		ifA  = "00000031-1111-4111-8111-000000000185"
		ifB  = "00000032-1111-4111-8111-000000000185"
		fipA = "00000021-1111-4111-8111-000000000185"
		fipB = "00000022-1111-4111-8111-000000000185"
		ipA  = "192.0.2.185"
		ipB  = "192.0.2.186"
	)

	type step2Mode int
	const (
		modeCorruptJSON step2Mode = iota
		modeChmod0000
		modeVMGone
	)

	fipSets := []struct {
		name string
		hasB bool
	}{
		{name: "only_fip_A", hasB: false},
		{name: "fip_A_and_user_B", hasB: true},
	}
	stepModes := []struct {
		name                    string
		mode                    step2Mode
		wantLiveUnknown         bool
		wantAlreadyDeletedLines int
		wantDoctorWarn          bool
	}{
		{name: "corrupt_state_json", mode: modeCorruptJSON, wantLiveUnknown: true, wantAlreadyDeletedLines: 0, wantDoctorWarn: true},
		{name: "chmod_0000_state_json", mode: modeChmod0000, wantLiveUnknown: true, wantAlreadyDeletedLines: 0, wantDoctorWarn: true},
		{name: "vm_actually_gone_and_repeat", mode: modeVMGone, wantLiveUnknown: false, wantAlreadyDeletedLines: 1, wantDoctorWarn: false},
	}

	for _, fs := range fipSets {
		for _, sm := range stepModes {
			runDestroyPollCase(t, fs.name+"/"+sm.name, func(t *testing.T) {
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
					e.Timings.DestroyPollInterval = 10 * time.Millisecond
					e.Timings.DestroyPollTimeout = 5 * time.Second
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prevEngine })

				// Seed local state.json with the deployment's recorded FIP A.
				statePath := state.DefaultPath(w.dir)
				sf := &state.File{
					Deployments: []state.DeploymentRecord{{
						ID:              "dep-held-state",
						VMID:            vmID,
						VMName:          "held-state-vm",
						VMIP:            ipA,
						FloatingIPID:    fipA,
						FloatingIPOwned: true,
						ProjectID:       pvProject,
						Status:          "active",
						CreatedAt:       time.Now(),
					}},
				}
				if err := state.Write(statePath, sf); err != nil {
					t.Fatal(err)
				}

				var mu sync.Mutex
				vmState := "running"
				vmDeletes := 0
				fipADeletes := 0
				fipBDeletes := 0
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
						st := vmState
						mu.Unlock()
						switch {
						case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							items := []map[string]any{}
							if st != "gone" {
								ifaces := []any{map[string]any{
									"id": ifA, "name": "eth0", "type": "regular",
									"ip_address": "10.0.0.85", "primary": true, "state": "created",
									"floating_ip": map[string]any{"id": fipA, "name": "evo-held-state-vm", "ip_address": ipA, "state": "in_use"},
								}}
								if fs.hasB {
									ifaces = append(ifaces, map[string]any{
										"id": ifB, "name": "eth1", "type": "regular",
										"ip_address": "10.0.0.86", "primary": false, "state": "created",
										"floating_ip": map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "in_use"},
									})
								}
								items = append(items, map[string]any{
									"id": vmID, "name": "held-state-vm", "state": st,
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
							if st == "gone" {
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `{"message":"not found"}`)
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"id": vmID, "name": "held-state-vm", "state": st,
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
							})
							return rec.Result(), nil
						case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
							mu.Lock()
							vmDeletes++
							vmState = "deleting"
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusAccepted)
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							mu.Lock()
							aDeleted := fipADeletes > 0
							mu.Unlock()
							var fips []map[string]any
							if !aDeleted {
								rowA := map[string]any{"id": fipA, "name": "evo-held-state-vm", "ip_address": ipA, "state": "available"}
								if st != "gone" {
									rowA["state"] = "in_use"
									rowA["vm"] = map[string]any{"id": vmID, "name": "held-state-vm"}
									rowA["interface"] = map[string]any{"id": ifA, "name": "eth0"}
								}
								fips = append(fips, rowA)
							}
							if fs.hasB {
								rowB := map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "available"}
								if st != "gone" {
									rowB["state"] = "in_use"
									rowB["vm"] = map[string]any{"id": vmID, "name": "held-state-vm"}
									rowB["interface"] = map[string]any{"id": ifB, "name": "eth1"}
								}
								fips = append(fips, rowB)
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": fips, "total": len(fips)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							mu.Lock()
							aDeleted := fipADeletes > 0
							mu.Unlock()
							if aDeleted {
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `[{"message":"floating IP not found"}]`)
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipA, "name": "evo-held-state-vm", "ip_address": ipA, "state": "available"})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipB:
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "available"})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/interfaces":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							var items []map[string]any
							if st != "gone" {
								items = append(items, map[string]any{
									"id": ifA, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "held-state-vm"},
									"security_groups": []any{},
									"floating_ip":     map[string]any{"id": fipA, "ip_address": ipA},
								})
								if fs.hasB {
									items = append(items, map[string]any{
										"id": ifB, "name": "eth1", "vm": map[string]any{"id": vmID, "name": "held-state-vm"},
										"security_groups": []any{},
										"floating_ip":     map[string]any{"id": fipB, "ip_address": ipB},
									})
								}
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/security-groups":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
							id := strings.TrimPrefix(p, "/api/v1/floating-ips/")
							mu.Lock()
							if id == fipA {
								fipADeletes++
							} else {
								fipBDeletes++
							}
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusNoContent)
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				dir := intent.Dir(w.dir)
				newBoundReg := func() *tools.Registry {
					reg := tools.New(toolEngine)
					reg.SetStateDir(w.dir)
					reg.SetProjectBound()
					reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
					reg.SetCallBudget(500 * time.Millisecond)
					return reg
				}

				// Step 1: start destroy under project-bound registry -> status=deleting + Held receipt.
				reg1 := newBoundReg()
				dTool1, ok := reg1.Lookup("destroy")
				if !ok {
					t.Fatal("destroy tool not found")
				}
				ans1Text, ans1Err := dTool1.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				var out1 map[string]any
				if ans1Err || json.Unmarshal([]byte(ans1Text), &out1) != nil || out1["status"] != "deleting" {
					t.Fatalf("step 1 want status=deleting, got err=%v text=%s", ans1Err, ans1Text)
				}
				pending1 := intent.Pending(dir)
				if len(pending1) != 1 || !pending1[0].Held || pending1[0].FloatingIPRetained != fs.hasB {
					t.Fatalf("step 1 want 1 Held receipt (FloatingIPRetained=%v), got %+v", fs.hasB, pending1)
				}
				heldID := pending1[0].ID
				heldPath := filepath.Join(dir, heldID+".json")
				heldRaw1, err := os.ReadFile(heldPath)
				if err != nil {
					t.Fatal(err)
				}
				heldSHA1 := sha256.Sum256(heldRaw1)

				// Prepare Step 2 condition.
				switch sm.mode {
				case modeCorruptJSON:
					if err := os.WriteFile(statePath, []byte("{corrupted-json"), 0o600); err != nil {
						t.Fatal(err)
					}
				case modeChmod0000:
					if err := os.Chmod(statePath, 0o000); err != nil {
						t.Fatal(err)
					}
					if _, rerr := os.ReadFile(statePath); rerr == nil {
						_ = os.Chmod(statePath, 0o600)
						if err := os.Remove(statePath); err != nil {
							t.Fatal(err)
						}
						if err := os.Mkdir(statePath, 0o700); err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { _ = os.RemoveAll(statePath) })
					} else {
						t.Cleanup(func() { _ = os.Chmod(statePath, 0o600) })
					}
				case modeVMGone:
					mu.Lock()
					vmState = "gone"
					mu.Unlock()
				}

				callDestroy := func() (string, bool) {
					newProcess()
					reg := newBoundReg()
					dTool, ok := reg.Lookup("destroy")
					if !ok {
						t.Fatal("destroy tool not found")
					}
					return dTool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				}

				ans2Text, ans2Err := callDestroy()
				if sm.mode == modeVMGone {
					// Step 2 completes deferred cleanup of project P's own deployment
					// (releasing FIP A while never touching user FIP B and retiring state.json).
					var out2 map[string]any
					if ans2Err || json.Unmarshal([]byte(ans2Text), &out2) != nil || out2["status"] != "already_deleted" || out2["released_floating_ip_id"] != fipA {
						t.Fatalf("step 2 want already_deleted releasing FIP A %s, got err=%v text=%s", fipA, ans2Err, ans2Text)
					}
					// Step 3: repeat after deferred cleanup completes returns NOT_FOUND (H9).
					ans3Text, ans3Err := callDestroy()
					if !ans3Err {
						t.Fatalf("step 3 expected error (NOT_FOUND), got text=%s", ans3Text)
					}
					var errOut3 struct {
						Reason string `json:"reason"`
					}
					if err := json.Unmarshal([]byte(ans3Text), &errOut3); err != nil || errOut3.Reason != "NOT_FOUND" {
						t.Fatalf("step 3 want exact reason=NOT_FOUND, got err=%v reason=%q text=%s", err, errOut3.Reason, ans3Text)
					}
					mu.Lock()
					gotVMDels, gotFIPADels, gotFIPBDels := vmDeletes, fipADeletes, fipBDeletes
					mu.Unlock()
					if gotVMDels != 1 || gotFIPADels != 1 || gotFIPBDels != 0 {
						t.Fatalf("unexpected DELETE counts: vm=%d (want 1) fipA=%d (want 1) fipB=%d (want 0)", gotVMDels, gotFIPADels, gotFIPBDels)
					}
					sfAfter, err := state.Read(statePath)
					if err != nil || sfAfter.ActiveDeployment() != nil {
						t.Fatalf("state.json must be retired after deferred cleanup, sf=%+v err=%v", sfAfter, err)
					}
					pending2 := intent.Pending(dir)
					if !fs.hasB {
						if len(pending2) != 0 {
							t.Fatalf("only_fip_A must close original receipt after FIP A release, left=%+v", pending2)
						}
					} else {
						if len(pending2) != 1 || pending2[0].ID != heldID || !pending2[0].FloatingIPRetained || !slices.Equal(pending2[0].RetainedFloatingIPIDs, []string{fipB}) {
							t.Fatalf("fip_A_and_user_B must keep only user FIP B %s in receipt, got %+v", fipB, pending2)
						}
					}
				} else {
					if !ans2Err {
						t.Fatalf("step 2 expected error (NOT_FOUND), got text=%s", ans2Text)
					}
					var errOut struct {
						Reason string `json:"reason"`
					}
					if err := json.Unmarshal([]byte(ans2Text), &errOut); err != nil || errOut.Reason != "NOT_FOUND" {
						t.Fatalf("step 2 want exact reason=NOT_FOUND, got err=%v reason=%q text=%s", err, errOut.Reason, ans2Text)
					}
					// 0 repeat DELETEs.
					mu.Lock()
					gotVMDels, gotFIPADels, gotFIPBDels := vmDeletes, fipADeletes, fipBDeletes
					mu.Unlock()
					if gotVMDels != 1 || gotFIPADels != 0 || gotFIPBDels != 0 {
						t.Fatalf("unexpected DELETE counts: vm=%d (want 1) fipA=%d (want 0) fipB=%d (want 0)", gotVMDels, gotFIPADels, gotFIPBDels)
					}
					// Held receipt file must remain intact on disk with identical SHA-256.
					pending2 := intent.Pending(dir)
					if len(pending2) != 1 || pending2[0].ID != heldID || !pending2[0].Held {
						t.Fatalf("Held receipt was lost or altered: want %s, got %+v", heldID, pending2)
					}
					heldRaw2, err := os.ReadFile(heldPath)
					if err != nil {
						t.Fatal(err)
					}
					if sha256.Sum256(heldRaw2) != heldSHA1 {
						t.Fatalf("Held receipt file SHA-256 changed on disk")
					}
				}

				// Verify history lines and history.live (0 error lines!).
				j, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil {
					t.Fatalf("history.ReadAll: %v", err)
				}
				alreadyDeletedLines := 0
				deletedLines := 0
				errorLines := 0
				for _, l := range j.Lines {
					if l.IntentID != heldID {
						continue
					}
					switch l.Outcome {
					case history.AlreadyDeleted:
						alreadyDeletedLines++
					case history.Deleted:
						deletedLines++
					case history.Error:
						errorLines++
					}
				}
				if errorLines != 0 || deletedLines != 0 || alreadyDeletedLines != sm.wantAlreadyDeletedLines {
					t.Fatalf("journal outcomes for %s: already_deleted=%d (want %d) deleted=%d (want 0) error=%d (want 0) lines=%+v",
						heldID, alreadyDeletedLines, sm.wantAlreadyDeletedLines, deletedLines, errorLines, j.Lines)
				}
				live := history.LiveByProject(j.Lines)
				hasLiveUnknown := false
				for _, l := range live {
					if l.IntentID == heldID && l.Outcome == history.Unknown {
						hasLiveUnknown = true
					}
				}
				if hasLiveUnknown != sm.wantLiveUnknown {
					t.Fatalf("history.live unknown for %s = %v, want %v (live=%+v)", heldID, hasLiveUnknown, sm.wantLiveUnknown, live)
				}
				if !sm.wantLiveUnknown && len(live) != 0 {
					t.Fatalf("expected history.live == [], got %+v", live)
				}

				// On unreadable state while VM is still deleting, doctor must keep reporting the pending operation.
				if sm.wantDoctorWarn {
					newProcess()
					regDoc := newBoundReg()
					docTool, ok := regDoc.Lookup("doctor")
					if !ok {
						t.Fatal("doctor tool not found")
					}
					docText, _ := docTool.Handler(context.Background(), map[string]any{})
					var docAns struct {
						Checks []struct {
							Name   string `json:"name"`
							Status string `json:"status"`
							Detail string `json:"detail"`
						} `json:"checks"`
					}
					if err := json.Unmarshal([]byte(docText), &docAns); err != nil {
						t.Fatalf("doctor JSON decode: %v; text=%s", err, docText)
					}
					pendingWarns := 0
					for _, c := range docAns.Checks {
						if c.Name == "pending operation" && c.Status == "warn" {
							pendingWarns++
						}
					}
					if pendingWarns != 1 {
						t.Fatalf("doctor pending operation warnings = %d, want 1; text=%s", pendingWarns, docText)
					}
				}
			})
		}
	}
}

// Repeated confirmed destroy calls for an already-deleted VM with no initial
// state.json (unconfirmed evo-named FIP A and user FIP B sharing the same IP)
// must reuse the single existing receipt across CLI and MCP in both AB and BA
// list orders without creating duplicate intent files or duplicate live unknown
// journal entries.
func TestDestroyRepeatAlreadyDeletedNoInitialState_NoDuplicateReceipts(t *testing.T) {
	const (
		vmID     = "00000019-1111-4111-8111-000000000195"
		ifA      = "00000031-1111-4111-8111-000000000195"
		fipA     = "00000021-1111-4111-8111-000000000195"
		fipB     = "00000022-1111-4111-8111-000000000195"
		sharedIP = "203.0.113.195"
	)

	surfaces := []string{"cli", "mcp"}
	orders := []string{"AB", "BA"}

	for _, surf := range surfaces {
		for _, order := range orders {
			t.Run(surf+"/"+order, func(t *testing.T) {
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
				// Ensure no initial state.json exists.
				_ = os.Remove(state.DefaultPath(w.dir))

				var mu sync.Mutex
				vmGone := false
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
						gone := vmGone
						mu.Unlock()
						switch {
						case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							items := []map[string]any{}
							if !gone {
								items = append(items, map[string]any{
									"id": vmID, "name": "dup-check-vm", "state": "running",
									"floating_ip":       sharedIP,
									"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
									"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
									"interfaces": []any{map[string]any{
										"id": ifA, "name": "eth0", "type": "regular",
										"ip_address": "10.0.0.95", "primary": true, "state": "created",
										"floating_ip": map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": sharedIP, "state": "in_use"},
									}},
								})
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							if gone {
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `{"message":"not found"}`)
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"id": vmID, "name": "dup-check-vm", "state": "running",
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
							})
							return rec.Result(), nil
						case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
							mu.Lock()
							vmDeletes++
							vmGone = true
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusNoContent)
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							rowA := map[string]any{"id": fipA, "name": "dup-check-vm-fip", "ip_address": sharedIP, "state": "available"}
							rowB := map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": sharedIP, "state": "available"}
							if !gone {
								rowB["state"] = "in_use"
								rowB["vm"] = map[string]any{"id": vmID, "name": "dup-check-vm"}
								rowB["interface"] = map[string]any{"id": ifA, "name": "eth0"}
							}
							rows := []map[string]any{rowA, rowB}
							if order == "BA" {
								rows = []map[string]any{rowB, rowA}
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": rows, "total": len(rows)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/interfaces":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							var items []map[string]any
							if !gone {
								items = append(items, map[string]any{
									"id": ifA, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "dup-check-vm"},
									"security_groups": []any{},
									"floating_ip":     map[string]any{"id": fipB, "ip_address": sharedIP},
								})
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/security-groups":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
							mu.Lock()
							fipDeletes++
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusNoContent)
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				dir := intent.Dir(w.dir)
				callOnce := func(attempt int) {
					newProcess()
					switch surf {
					case "cli":
						code, out, errOut := runCLI(t, "", "--json", "vm", "delete", vmID, "--yes")
						if code != 0 {
							t.Fatalf("attempt %d cli exit %d:\nstdout: %s\nstderr: %s", attempt, code, out, errOut)
						}
						if attempt > 1 {
							var ans map[string]any
							if err := json.Unmarshal([]byte(out), &ans); err != nil || ans["status"] != "already_deleted" {
								t.Fatalf("attempt %d cli want status=already_deleted, got err=%v out=%s", attempt, err, out)
							}
						}
					case "mcp":
						reg := tools.New(toolEngine)
						reg.SetStateDir(w.dir)
						dTool, ok := reg.Lookup("destroy")
						if !ok {
							t.Fatal("destroy tool not found")
						}
						text, isErr := dTool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
						if isErr {
							t.Fatalf("attempt %d mcp unexpected error: %s", attempt, text)
						}
						if attempt > 1 {
							var ans map[string]any
							if err := json.Unmarshal([]byte(text), &ans); err != nil || ans["status"] != "already_deleted" {
								t.Fatalf("attempt %d mcp want status=already_deleted, got err=%v text=%s", attempt, err, text)
							}
						}
					}
				}

				var origID string
				var origSHA [32]byte
				for attempt := 1; attempt <= 3; attempt++ {
					callOnce(attempt)

					// Exactly 1 intent file on disk with unchanged SHA-256.
					files, err := filepath.Glob(filepath.Join(dir, "*.json"))
					if err != nil {
						t.Fatal(err)
					}
					if len(files) != 1 {
						t.Fatalf("attempt %d: want 1 intent file, got %d (%v)", attempt, len(files), files)
					}
					pending := intent.Pending(dir)
					if len(pending) != 1 || pending[0].Tool != "destroy" {
						t.Fatalf("attempt %d: want 1 pending destroy intent, got %+v", attempt, pending)
					}
					raw, err := os.ReadFile(files[0])
					if err != nil {
						t.Fatal(err)
					}
					sum := sha256.Sum256(raw)
					if attempt == 1 {
						origID = pending[0].ID
						origSHA = sum
					} else {
						if pending[0].ID != origID {
							t.Fatalf("attempt %d replaced intent ID: got %s, want %s", attempt, pending[0].ID, origID)
						}
						if sum != origSHA {
							t.Fatalf("attempt %d modified intent file SHA-256 on disk", attempt)
						}
					}

					// Exactly 1 unknown entry in history.live.
					j, err := history.ReadAll(history.DirOf(dir), nil)
					if err != nil {
						t.Fatalf("attempt %d history.ReadAll: %v", attempt, err)
					}
					live := history.LiveByProject(j.Lines)
					unknownLive := 0
					for _, l := range live {
						if l.Outcome == history.Unknown {
							unknownLive++
						}
					}
					if len(live) != 1 || unknownLive != 1 {
						t.Fatalf("attempt %d: want exactly 1 unknown entry in history.live, got %+v", attempt, live)
					}

					// 0 repeat cloud DELETEs.
					mu.Lock()
					gotVMDels, gotFIPDels := vmDeletes, fipDeletes
					mu.Unlock()
					if gotVMDels != 1 || gotFIPDels != 0 {
						t.Fatalf("attempt %d: unexpected DELETE counts vm=%d (want 1) fip=%d (want 0)", attempt, gotVMDels, gotFIPDels)
					}
				}

				// Doctor must report exactly 1 pending operation warning.
				newProcess()
				regDoc := tools.New(toolEngine)
				regDoc.SetStateDir(w.dir)
				docTool, ok := regDoc.Lookup("doctor")
				if !ok {
					t.Fatal("doctor tool not found")
				}
				docText, _ := docTool.Handler(context.Background(), map[string]any{})
				var docAns struct {
					Checks []struct {
						Name   string `json:"name"`
						Status string `json:"status"`
						Detail string `json:"detail"`
					} `json:"checks"`
				}
				if err := json.Unmarshal([]byte(docText), &docAns); err != nil {
					t.Fatalf("doctor JSON decode: %v; text=%s", err, docText)
				}
				pendingWarns := 0
				for _, c := range docAns.Checks {
					if c.Name == "pending operation" && c.Status == "warn" {
						pendingWarns++
					}
				}
				if pendingWarns != 1 {
					t.Fatalf("doctor pending operation warnings = %d, want 1; text=%s", pendingWarns, docText)
				}
			})
		}
	}
}

// evo destroy --yes (without arguments) must print both the released deployment
// floating IP A UUID and the retained user floating IP B UUID directly to
// stdout in both RU and EN, without deleting B.
func TestDestroyNoArgs_StdoutIncludesReleasedAndRetainedFIPUUIDs(t *testing.T) {
	const (
		vmID = "00000019-1111-4111-8111-000000000205"
		ifA  = "00000031-1111-4111-8111-000000000205"
		ifB  = "00000032-1111-4111-8111-000000000205"
		fipA = "00000021-1111-4111-8111-000000000205"
		fipB = "00000022-1111-4111-8111-000000000205"
		ipA  = "203.0.113.205"
		ipB  = "203.0.113.206"
	)

	defer i18n.SetLang(i18n.Lang())

	langs := []struct {
		lang            string
		wantReleasedTxt string
		wantKeptTxt     string
	}{
		{lang: i18n.RU, wantReleasedTxt: "освобождён", wantKeptTxt: "сохранён"},
		{lang: i18n.EN, wantReleasedTxt: "released", wantKeptTxt: "was kept"},
	}

	for _, tc := range langs {
		t.Run(tc.lang, func(t *testing.T) {
			t.Setenv("EVO_LANG", tc.lang)
			i18n.SetLang(tc.lang)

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
			sf := &state.File{
				Deployments: []state.DeploymentRecord{{
					ID:              "dep-stdout-fip",
					VMID:            vmID,
					VMName:          "stdout-fip-vm",
					VMIP:            ipA,
					FloatingIPID:    fipA,
					FloatingIPOwned: true,
					ProjectID:       pvProject,
					Status:          "active",
					CreatedAt:       time.Now(),
				}},
			}
			if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			vmGone := false
			fipADeleted := 0
			fipBDeleted := 0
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
					gone := vmGone
					delA := fipADeleted > 0
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						items := []map[string]any{}
						if !gone {
							items = append(items, map[string]any{
								"id": vmID, "name": "stdout-fip-vm", "state": "running",
								"floating_ip":       ipA,
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
								"interfaces": []any{
									map[string]any{
										"id": ifA, "name": "eth0", "type": "regular",
										"ip_address": "10.0.0.205", "primary": true, "state": "created",
										"floating_ip": map[string]any{"id": fipA, "name": "evo-stdout-fip-vm", "ip_address": ipA, "state": "in_use"},
									},
									map[string]any{
										"id": ifB, "name": "eth1", "type": "regular",
										"ip_address": "10.0.0.206", "primary": false, "state": "created",
										"floating_ip": map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "in_use"},
									},
								},
							})
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if gone {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"message":"not found"}`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"id": vmID, "name": "stdout-fip-vm", "state": "running",
							"floating_ip":       ipA,
							"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
							"interfaces": []any{
								map[string]any{
									"id": ifA, "name": "eth0", "type": "regular",
									"ip_address": "10.0.0.205", "primary": true, "state": "created",
									"floating_ip": map[string]any{"id": fipA, "name": "evo-stdout-fip-vm", "ip_address": ipA, "state": "in_use"},
								},
								map[string]any{
									"id": ifB, "name": "eth1", "type": "regular",
									"ip_address": "10.0.0.206", "primary": false, "state": "created",
									"floating_ip": map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "in_use"},
								},
							},
						})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
						mu.Lock()
						vmGone = true
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						var rows []map[string]any
						if !delA {
							rowA := map[string]any{"id": fipA, "name": "evo-stdout-fip-vm", "ip_address": ipA, "state": "available"}
							if !gone {
								rowA["state"] = "in_use"
								rowA["vm"] = map[string]any{"id": vmID, "name": "stdout-fip-vm"}
								rowA["interface"] = map[string]any{"id": ifA, "name": "eth0"}
							}
							rows = append(rows, rowA)
						}
						rowB := map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "available"}
						if !gone {
							rowB["state"] = "in_use"
							rowB["vm"] = map[string]any{"id": vmID, "name": "stdout-fip-vm"}
							rowB["interface"] = map[string]any{"id": ifB, "name": "eth1"}
						}
						rows = append(rows, rowB)
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": rows, "total": len(rows)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if delA {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"code":5,"message":"resource not found"}`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipA, "name": "evo-stdout-fip-vm", "ip_address": ipA, "state": "available"})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/floating-ips/"+fipA:
						mu.Lock()
						fipADeleted++
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/floating-ips/"+fipB:
						mu.Lock()
						fipBDeleted++
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/interfaces":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						var items []map[string]any
						if !gone {
							items = append(items,
								map[string]any{
									"id": ifA, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "stdout-fip-vm"},
									"security_groups": []any{},
									"floating_ip":     map[string]any{"id": fipA, "ip_address": ipA},
								},
								map[string]any{
									"id": ifB, "name": "eth1", "vm": map[string]any{"id": vmID, "name": "stdout-fip-vm"},
									"security_groups": []any{},
									"floating_ip":     map[string]any{"id": fipB, "ip_address": ipB},
								},
							)
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/security-groups":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			code, stdout, stderr := runCLI(t, "", "destroy", "--yes")
			if code != 0 {
				t.Fatalf("evo destroy --yes exit %d:\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
			}
			if !strings.Contains(stdout, fipA) || !strings.Contains(stdout, tc.wantReleasedTxt) {
				t.Fatalf("stdout must include released FIP A UUID %s (%s):\nstdout:\n%s\nstderr:\n%s", fipA, tc.wantReleasedTxt, stdout, stderr)
			}
			if !strings.Contains(stdout, fipB) || !strings.Contains(stdout, tc.wantKeptTxt) {
				t.Fatalf("stdout must include retained user FIP B UUID %s (%s):\nstdout:\n%s\nstderr:\n%s", fipB, tc.wantKeptTxt, stdout, stderr)
			}
			mu.Lock()
			gotA, gotB := fipADeleted, fipBDeleted
			mu.Unlock()
			if gotA != 1 || gotB != 0 {
				t.Fatalf("FIP DELETE counts: A=%d (want 1), B=%d (want 0)", gotA, gotB)
			}
		})
	}
}

// Doctor (both CLI and project-bound MCP) must only close a Held destroy
// receipt when vm_list returns a complete valid list where every row carries a
// valid unique ID and none matches the target UUID (case-insensitively). Rows
// with empty or omitted IDs, incomplete pagination, or case-differing matching
// UUIDs must keep the receipt file untouched and warn about the pending delete
// under both intact and corrupted local state.json.
func TestDoctor_HeldDestroyReceipt_IncompleteOrCaseMismatchedVMList(t *testing.T) {
	const (
		vmID      = "00000019-bbbb-4111-8111-00000000021b"
		vmIDUpper = "00000019-BBBB-4111-8111-00000000021B"
		vmIDMixed = "00000019-BbBb-4111-8111-00000000021B"
		otherVM   = "00000019-1111-4111-8111-000000000216"
		ifA       = "00000031-1111-4111-8111-000000000215"
		fipA      = "00000021-1111-4111-8111-000000000215"
		ipA       = "192.0.2.215"
	)

	type docListMode int
	const (
		docListEmptyID docListMode = iota
		docListMissingID
		docListCaseTargetLowerListUpper
		docListCaseTargetMixedListLower
		docListPage2HTTP400
		docListBareEmptyArray
		docListItemsWithoutTotal
		docListItemsTotalWithError
		docListValidWithoutVM
	)

	cases := []struct {
		name         string
		mode         docListMode
		targetVMID   string
		wantClosed   bool
		wantDeleted  int
		wantLiveCnt  int
		wantDocState string
	}{
		{
			name:         "empty_id_row_keeps_held_receipt",
			mode:         docListEmptyID,
			targetVMID:   vmID,
			wantClosed:   false,
			wantDeleted:  0,
			wantLiveCnt:  1,
			wantDocState: "warn",
		},
		{
			name:         "missing_id_field_keeps_held_receipt",
			mode:         docListMissingID,
			targetVMID:   vmID,
			wantClosed:   false,
			wantDeleted:  0,
			wantLiveCnt:  1,
			wantDocState: "warn",
		},
		{
			name:         "uuid_case_target_lower_list_upper_keeps_held_receipt",
			mode:         docListCaseTargetLowerListUpper,
			targetVMID:   vmID,
			wantClosed:   false,
			wantDeleted:  0,
			wantLiveCnt:  1,
			wantDocState: "warn",
		},
		{
			name:         "uuid_case_target_mixed_list_lower_keeps_held_receipt",
			mode:         docListCaseTargetMixedListLower,
			targetVMID:   vmIDMixed,
			wantClosed:   false,
			wantDeleted:  0,
			wantLiveCnt:  1,
			wantDocState: "warn",
		},
		{
			name:         "incomplete_second_page_http_400_keeps_held_receipt",
			mode:         docListPage2HTTP400,
			targetVMID:   vmID,
			wantClosed:   false,
			wantDeleted:  0,
			wantLiveCnt:  1,
			wantDocState: "warn",
		},
		{
			name:         "bare_empty_array_keeps_held_receipt",
			mode:         docListBareEmptyArray,
			targetVMID:   vmID,
			wantClosed:   false,
			wantDeleted:  0,
			wantLiveCnt:  1,
			wantDocState: "warn",
		},
		{
			name:         "items_without_total_keeps_held_receipt",
			mode:         docListItemsWithoutTotal,
			targetVMID:   vmID,
			wantClosed:   false,
			wantDeleted:  0,
			wantLiveCnt:  1,
			wantDocState: "warn",
		},
		{
			name:         "items_total_zero_with_error_keeps_held_receipt",
			mode:         docListItemsTotalWithError,
			targetVMID:   vmID,
			wantClosed:   false,
			wantDeleted:  0,
			wantLiveCnt:  1,
			wantDocState: "warn",
		},
		{
			name:         "positive_control_full_valid_list_without_vm_closes_receipt",
			mode:         docListValidWithoutVM,
			targetVMID:   vmID,
			wantClosed:   true,
			wantDeleted:  1,
			wantLiveCnt:  0,
			wantDocState: "ok",
		},
	}

	surfaces := []string{"cli", "mcp_allow_project"}
	stateKinds := []struct {
		name    string
		corrupt bool
	}{
		{name: "intact_state", corrupt: false},
		{name: "corrupt_state", corrupt: true},
	}

	for _, surf := range surfaces {
		for _, sk := range stateKinds {
			for _, tc := range cases {
				runDestroyPollCase(t, surf+"/"+sk.name+"/"+tc.name, func(t *testing.T) {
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
						e.Timings.DestroyPollInterval = 10 * time.Millisecond
						e.Timings.DestroyPollTimeout = 5 * time.Second
						return e, nil
					}
					t.Cleanup(func() { toolEngine = prevEngine })

					statePath := state.DefaultPath(w.dir)
					sf := &state.File{
						Deployments: []state.DeploymentRecord{{
							ID:           "dep-doc-held",
							VMID:         vmID,
							VMName:       "doc-held-vm",
							VMIP:         ipA,
							FloatingIPID: fipA,
							ProjectID:    pvProject,
							Status:       "active",
							CreatedAt:    time.Now(),
						}},
					}
					if err := state.Write(statePath, sf); err != nil {
						t.Fatal(err)
					}

					var mu sync.Mutex
					vmState := "running"
					step2Active := false
					vmDeletes := 0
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
							st := vmState
							inStep2 := step2Active
							mu.Unlock()
							switch {
							case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
								rec := httptest.NewRecorder()
								rec.Header().Set("Content-Type", "application/json")
								if inStep2 {
									switch tc.mode {
									case docListEmptyID:
										_ = json.NewEncoder(rec).Encode(map[string]any{
											"items": []map[string]any{
												{
													"id": otherVM, "name": "other-vm", "state": "running",
													"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
												},
												{
													"id": "", "name": "empty-id-vm", "state": "deleting",
													"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
												},
											},
											"total": 2,
										})
										return rec.Result(), nil
									case docListMissingID:
										_ = json.NewEncoder(rec).Encode(map[string]any{
											"items": []map[string]any{
												{
													"id": otherVM, "name": "other-vm", "state": "running",
													"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
												},
												{
													"name": "missing-id-vm", "state": "deleting",
													"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
												},
											},
											"total": 2,
										})
										return rec.Result(), nil
									case docListCaseTargetLowerListUpper:
										_ = json.NewEncoder(rec).Encode(map[string]any{
											"items": []map[string]any{{
												"id": vmIDUpper, "name": "doc-held-vm", "state": "deleting",
												"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
											}},
											"total": 1,
										})
										return rec.Result(), nil
									case docListCaseTargetMixedListLower:
										_ = json.NewEncoder(rec).Encode(map[string]any{
											"items": []map[string]any{{
												"id": vmID, "name": "doc-held-vm", "state": "deleting",
												"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
											}},
											"total": 1,
										})
										return rec.Result(), nil
									case docListPage2HTTP400:
										if r.URL.Query().Get("offset") != "" {
											rec.WriteHeader(http.StatusBadRequest)
											_, _ = io.WriteString(rec, `{"message":"bad offset"}`)
											return rec.Result(), nil
										}
										_ = json.NewEncoder(rec).Encode(map[string]any{
											"items": []map[string]any{{
												"id": otherVM, "name": "other-vm", "state": "running",
												"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
											}},
											"total": 2,
										})
										return rec.Result(), nil
									case docListBareEmptyArray:
										_, _ = io.WriteString(rec, `[]`)
										return rec.Result(), nil
									case docListItemsWithoutTotal:
										_, _ = io.WriteString(rec, `{"items":[]}`)
										return rec.Result(), nil
									case docListItemsTotalWithError:
										_, _ = io.WriteString(rec, `{"items":[],"total":0,"error":"inventory unavailable"}`)
										return rec.Result(), nil
									case docListValidWithoutVM:
										_ = json.NewEncoder(rec).Encode(map[string]any{
											"items": []map[string]any{{
												"id": otherVM, "name": "other-vm", "state": "running",
												"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
											}},
											"total": 1,
										})
										return rec.Result(), nil
									}
								}
								initialID := vmID
								if tc.mode == docListCaseTargetMixedListLower {
									initialID = vmIDMixed
								}
								_ = json.NewEncoder(rec).Encode(map[string]any{
									"items": []map[string]any{{
										"id": initialID, "name": "doc-held-vm", "state": st,
										"floating_ip":       ipA,
										"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
										"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
										"interfaces": []any{map[string]any{
											"id": ifA, "name": "eth0", "type": "regular",
											"ip_address": "10.0.0.15", "primary": true, "state": "created",
											"floating_ip": map[string]any{"id": fipA, "name": "evo-doc-held-vm", "ip_address": ipA, "state": "in_use"},
										}},
									}},
									"total": 1,
								})
								return rec.Result(), nil
							case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/vms/") && strings.EqualFold(strings.TrimPrefix(p, "/api/v1/vms/"), vmID):
								rec := httptest.NewRecorder()
								rec.Header().Set("Content-Type", "application/json")
								_ = json.NewEncoder(rec).Encode(map[string]any{
									"id": vmID, "name": "doc-held-vm", "state": st,
									"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								})
								return rec.Result(), nil
							case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/vms/") && strings.EqualFold(strings.TrimPrefix(p, "/api/v1/vms/"), vmID):
								mu.Lock()
								vmDeletes++
								vmState = "deleting"
								mu.Unlock()
								rec := httptest.NewRecorder()
								rec.WriteHeader(http.StatusAccepted)
								return rec.Result(), nil
							case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
								rec := httptest.NewRecorder()
								rec.Header().Set("Content-Type", "application/json")
								_ = json.NewEncoder(rec).Encode(map[string]any{
									"items": []map[string]any{{
										"id": fipA, "name": "evo-doc-held-vm", "ip_address": ipA, "state": "in_use",
										"vm":        map[string]any{"id": vmID, "name": "doc-held-vm"},
										"interface": map[string]any{"id": ifA, "name": "eth0"},
									}},
									"total": 1,
								})
								return rec.Result(), nil
							case r.Method == http.MethodGet && p == "/api/v1/interfaces":
								rec := httptest.NewRecorder()
								rec.Header().Set("Content-Type", "application/json")
								_ = json.NewEncoder(rec).Encode(map[string]any{
									"items": []map[string]any{{
										"id": ifA, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "doc-held-vm"},
										"security_groups": []any{},
										"floating_ip":     map[string]any{"id": fipA, "ip_address": ipA},
									}},
									"total": 1,
								})
								return rec.Result(), nil
							case r.Method == http.MethodGet && p == "/api/v1/security-groups":
								rec := httptest.NewRecorder()
								rec.Header().Set("Content-Type", "application/json")
								_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
								return rec.Result(), nil
							}
						}
						return inner(r)
					}

					dir := intent.Dir(w.dir)
					newBoundReg := func() *tools.Registry {
						reg := tools.New(toolEngine)
						reg.SetStateDir(w.dir)
						reg.SetProjectBound()
						reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
						reg.SetCallBudget(1200 * time.Millisecond)
						return reg
					}

					// Step 1: create Held receipt (only FIP A -> FloatingIPRetained=false).
					reg1 := newBoundReg()
					dTool1, ok := reg1.Lookup("destroy")
					if !ok {
						t.Fatal("destroy tool not found")
					}
					ans1Text, ans1Err := dTool1.Handler(context.Background(), map[string]any{"vm_id": tc.targetVMID, "confirmed": true})
					var out1 map[string]any
					if ans1Err || json.Unmarshal([]byte(ans1Text), &out1) != nil || out1["status"] != "deleting" {
						t.Fatalf("step 1 want status=deleting, got err=%v text=%s", ans1Err, ans1Text)
					}
					pending1 := intent.Pending(dir)
					if len(pending1) != 1 || !pending1[0].Held || pending1[0].FloatingIPRetained {
						t.Fatalf("step 1 want 1 Held receipt without FloatingIPRetained, got %+v", pending1)
					}
					heldID := pending1[0].ID
					heldPath := filepath.Join(dir, heldID+".json")
					heldRaw1, err := os.ReadFile(heldPath)
					if err != nil {
						t.Fatal(err)
					}
					heldSHA1 := sha256.Sum256(heldRaw1)

					// Step 2: switch list mode, optionally corrupt state.json, and run doctor.
					mu.Lock()
					step2Active = true
					mu.Unlock()
					if sk.corrupt {
						if err := os.WriteFile(statePath, []byte("{corrupted-json"), 0o600); err != nil {
							t.Fatal(err)
						}
					}

					newProcess()
					var docText string
					switch surf {
					case "cli":
						_, stdout, stderr := runDestroyCLI(t, "--json", "doctor")
						docText = stdout
						if strings.TrimSpace(docText) == "" {
							t.Fatalf("cli doctor produced empty stdout; stderr=%s", stderr)
						}
					case "mcp_allow_project":
						regDoc := newBoundReg()
						docTool, ok := regDoc.Lookup("doctor")
						if !ok {
							t.Fatal("doctor tool not found")
						}
						docText, _ = docTool.Handler(context.Background(), map[string]any{})
					}

					var docAns struct {
						Checks []struct {
							Name   string `json:"name"`
							Status string `json:"status"`
							Detail string `json:"detail"`
						} `json:"checks"`
					}
					if err := json.Unmarshal([]byte(docText), &docAns); err != nil {
						t.Fatalf("doctor JSON decode failed: %v; text=%s", err, docText)
					}
					matchedCheck := 0
					for _, c := range docAns.Checks {
						if c.Name == "pending operation" && c.Status == tc.wantDocState {
							matchedCheck++
						}
					}
					if matchedCheck != 1 {
						t.Fatalf("doctor pending operation check with status=%q count=%d, want 1; text=%s", tc.wantDocState, matchedCheck, docText)
					}

					// Verify Held receipt file state on disk.
					pending2 := intent.Pending(dir)
					if tc.wantClosed {
						if len(pending2) != 0 {
							t.Fatalf("expected Held receipt to close on valid full list, got %+v", pending2)
						}
					} else {
						if len(pending2) != 1 || pending2[0].ID != heldID || !pending2[0].Held {
							t.Fatalf("expected Held receipt %s to remain open, got %+v", heldID, pending2)
						}
						heldRaw2, err := os.ReadFile(heldPath)
						if err != nil {
							t.Fatal(err)
						}
						if sha256.Sum256(heldRaw2) != heldSHA1 {
							t.Fatalf("doctor modified Held receipt file SHA-256 on disk")
						}
					}

					// Verify journal lines and history.live.
					j, err := history.ReadAll(history.DirOf(dir), nil)
					if err != nil {
						t.Fatalf("history.ReadAll: %v", err)
					}
					deletedLines := 0
					errorLines := 0
					for _, l := range j.Lines {
						if l.IntentID == heldID && l.Outcome == history.Deleted {
							deletedLines++
						}
						if l.IntentID == heldID && l.Outcome == history.Error {
							errorLines++
						}
					}
					if errorLines != 0 {
						t.Fatalf("unexpected error lines for %s = %d (lines=%+v)", heldID, errorLines, j.Lines)
					}
					if deletedLines != tc.wantDeleted {
						t.Fatalf("deleted lines for %s = %d, want %d (lines=%+v)", heldID, deletedLines, tc.wantDeleted, j.Lines)
					}
					live := history.LiveByProject(j.Lines)
					if len(live) != tc.wantLiveCnt {
						t.Fatalf("history.live len = %d, want %d (live=%+v)", len(live), tc.wantLiveCnt, live)
					}
					if tc.wantLiveCnt == 1 && (live[0].IntentID != heldID || live[0].Outcome != history.Unknown) {
						t.Fatalf("history.live[0] = %+v, want unknown for %s", live[0], heldID)
					}

					mu.Lock()
					gotDels := vmDeletes
					mu.Unlock()
					if gotDels != 1 {
						t.Fatalf("unexpected VM DELETE count = %d, want 1", gotDels)
					}
				})
			}
		}
	}
}

// An HTTP 400 (API_ERROR) on page 2 of ListVMsInProject during a project-bound
// destroy follow-up must never delete or settle a previously accepted Held
// receipt or write a terminal error/deleted line — for both only-FIP-A and
// FIP-A+user-B configurations. Once a subsequent complete valid list confirms
// the VM is gone, the receipt records a single terminal deleted outcome.
func TestDestroy_MCPAllowProject_HeldSurvivesSecondPageHTTP400_OnlyAAndAB(t *testing.T) {
	const (
		vmID     = "00000019-cccc-4111-8111-00000000022c"
		otherVM1 = "00000019-1111-4111-8111-000000000226"
		otherVM2 = "00000019-1111-4111-8111-000000000227"
		ifA      = "00000031-1111-4111-8111-000000000225"
		ifB      = "00000032-1111-4111-8111-000000000225"
		fipA     = "00000021-1111-4111-8111-000000000225"
		fipB     = "00000022-1111-4111-8111-000000000225"
		ipA      = "192.0.2.225"
		ipB      = "192.0.2.226"
	)

	type listPhase int
	const (
		phaseInitial listPhase = iota
		phasePage2HTTP400
		phaseValidTwoPagesAbsent
	)

	for _, fs := range []struct {
		name string
		hasB bool
	}{
		{name: "only_fip_A", hasB: false},
		{name: "fip_A_and_user_B", hasB: true},
	} {
		runDestroyPollCase(t, fs.name, func(t *testing.T) {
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
				e.Timings.DestroyPollInterval = 10 * time.Millisecond
				e.Timings.DestroyPollTimeout = 5 * time.Second
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			statePath := state.DefaultPath(w.dir)
			sf := &state.File{
				Deployments: []state.DeploymentRecord{{
					ID:              "dep-page2-400",
					VMID:            vmID,
					VMName:          "page2-400-vm",
					VMIP:            ipA,
					FloatingIPID:    fipA,
					FloatingIPOwned: true,
					ProjectID:       pvProject,
					Status:          "active",
					CreatedAt:       time.Now(),
				}},
			}
			if err := state.Write(statePath, sf); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			vmState := "running"
			phase := phaseInitial
			vmDeletes := 0
			fipADeletes := 0
			fipBDeletes := 0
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
					st := vmState
					curPhase := phase
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						switch curPhase {
						case phasePage2HTTP400:
							if r.URL.Query().Get("offset") != "" {
								rec.WriteHeader(http.StatusBadRequest)
								_, _ = io.WriteString(rec, `{"message":"invalid pagination offset"}`)
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"items": []map[string]any{{
									"id": otherVM1, "name": "other-vm-1", "state": "running",
									"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								}},
								"total": 2,
							})
							return rec.Result(), nil
						case phaseValidTwoPagesAbsent:
							if r.URL.Query().Get("offset") == "1" {
								_ = json.NewEncoder(rec).Encode(map[string]any{
									"items": []map[string]any{{
										"id": otherVM2, "name": "other-vm-2", "state": "running",
										"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
									}},
									"total":  2,
									"offset": 1,
								})
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"items": []map[string]any{{
									"id": otherVM1, "name": "other-vm-1", "state": "running",
									"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								}},
								"total":  2,
								"offset": 0,
							})
							return rec.Result(), nil
						}
						ifaces := []any{map[string]any{
							"id": ifA, "name": "eth0", "type": "regular",
							"ip_address": "10.0.0.25", "primary": true, "state": "created",
							"floating_ip": map[string]any{"id": fipA, "name": "evo-page2-400-vm", "ip_address": ipA, "state": "in_use"},
						}}
						if fs.hasB {
							ifaces = append(ifaces, map[string]any{
								"id": ifB, "name": "eth1", "type": "regular",
								"ip_address": "10.0.0.26", "primary": false, "state": "created",
								"floating_ip": map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "in_use"},
							})
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"items": []map[string]any{{
								"id": vmID, "name": "page2-400-vm", "state": st,
								"floating_ip":       ipA,
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
								"interfaces":        ifaces,
							}},
							"total": 1,
						})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if curPhase == phaseValidTwoPagesAbsent {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"message":"not found"}`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"id": vmID, "name": "page2-400-vm", "state": st,
							"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
						})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
						mu.Lock()
						vmDeletes++
						vmState = "deleting"
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusAccepted)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						mu.Lock()
						aDeleted := fipADeletes > 0
						mu.Unlock()
						var fips []map[string]any
						if !aDeleted {
							rowA := map[string]any{"id": fipA, "name": "evo-page2-400-vm", "ip_address": ipA, "state": "available"}
							if curPhase != phaseValidTwoPagesAbsent {
								rowA["state"] = "in_use"
								rowA["vm"] = map[string]any{"id": vmID, "name": "page2-400-vm"}
								rowA["interface"] = map[string]any{"id": ifA, "name": "eth0"}
							}
							fips = append(fips, rowA)
						}
						if fs.hasB {
							rowB := map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "available"}
							if curPhase != phaseValidTwoPagesAbsent {
								rowB["state"] = "in_use"
								rowB["vm"] = map[string]any{"id": vmID, "name": "page2-400-vm"}
								rowB["interface"] = map[string]any{"id": ifB, "name": "eth1"}
							}
							fips = append(fips, rowB)
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": fips, "total": len(fips)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						mu.Lock()
						aDeleted := fipADeletes > 0
						mu.Unlock()
						if aDeleted {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `[{"message":"floating IP not found"}]`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipA, "name": "evo-page2-400-vm", "ip_address": ipA, "state": "available"})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipB:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "available"})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/interfaces":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						var items []map[string]any
						if curPhase != phaseValidTwoPagesAbsent {
							items = append(items, map[string]any{
								"id": ifA, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "page2-400-vm"},
								"security_groups": []any{},
								"floating_ip":     map[string]any{"id": fipA, "ip_address": ipA},
							})
							if fs.hasB {
								items = append(items, map[string]any{
									"id": ifB, "name": "eth1", "vm": map[string]any{"id": vmID, "name": "page2-400-vm"},
									"security_groups": []any{},
									"floating_ip":     map[string]any{"id": fipB, "ip_address": ipB},
								})
							}
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/security-groups":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
						id := strings.TrimPrefix(p, "/api/v1/floating-ips/")
						mu.Lock()
						if id == fipA {
							fipADeletes++
						} else {
							fipBDeletes++
						}
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			dir := intent.Dir(w.dir)
			newBoundReg := func() *tools.Registry {
				reg := tools.New(toolEngine)
				reg.SetStateDir(w.dir)
				reg.SetProjectBound()
				reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
				reg.SetCallBudget(1200 * time.Millisecond)
				return reg
			}

			// Step 1: start destroy under project-bound MCP -> DELETE 202 -> Held receipt.
			reg1 := newBoundReg()
			dTool1, ok := reg1.Lookup("destroy")
			if !ok {
				t.Fatal("destroy tool not found")
			}
			ans1Text, ans1Err := dTool1.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			var out1 map[string]any
			if ans1Err || json.Unmarshal([]byte(ans1Text), &out1) != nil || out1["status"] != "deleting" {
				t.Fatalf("step 1 want status=deleting, got err=%v text=%s", ans1Err, ans1Text)
			}
			pending1 := intent.Pending(dir)
			if len(pending1) != 1 || !pending1[0].Held || pending1[0].FloatingIPRetained != fs.hasB {
				t.Fatalf("step 1 want 1 Held receipt (FloatingIPRetained=%v), got %+v", fs.hasB, pending1)
			}
			heldID := pending1[0].ID
			heldPath := filepath.Join(dir, heldID+".json")
			heldRaw1, err := os.ReadFile(heldPath)
			if err != nil {
				t.Fatal(err)
			}
			heldSHA1 := sha256.Sum256(heldRaw1)

			// Step 2: page 2 of ListVMsInProject returns HTTP 400 -> destroy must fail
			// with API_ERROR while keeping the Held receipt untouched.
			mu.Lock()
			phase = phasePage2HTTP400
			mu.Unlock()

			newProcess()
			reg2 := newBoundReg()
			dTool2, ok := reg2.Lookup("destroy")
			if !ok {
				t.Fatal("destroy tool not found")
			}
			ans2Text, ans2Err := dTool2.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			if !ans2Err {
				t.Fatalf("step 2 expected API_ERROR on page 2 HTTP 400, got text=%s", ans2Text)
			}
			for _, leaked := range []string{"_bound_absent_confirmed", "_state_read_error"} {
				if strings.Contains(ans2Text, leaked) {
					t.Fatalf("step 2 leaked internal field %s: %s", leaked, ans2Text)
				}
			}
			var errOut2 struct {
				Reason string `json:"reason"`
			}
			if err := json.Unmarshal([]byte(ans2Text), &errOut2); err != nil || errOut2.Reason != "API_ERROR" {
				t.Fatalf("step 2 want reason=API_ERROR, got err=%v reason=%q text=%s", err, errOut2.Reason, ans2Text)
			}

			// Verify Held receipt file untouched (same ID and SHA-256), 1 live unknown,
			// 0 terminal error/deleted lines, and 0 repeat DELETEs.
			pending2 := intent.Pending(dir)
			if len(pending2) != 1 || pending2[0].ID != heldID || !pending2[0].Held {
				t.Fatalf("step 2 altered or removed Held receipt: want %s, got %+v", heldID, pending2)
			}
			heldRaw2, err := os.ReadFile(heldPath)
			if err != nil {
				t.Fatal(err)
			}
			if sha256.Sum256(heldRaw2) != heldSHA1 {
				t.Fatalf("step 2 modified Held receipt file SHA-256 on disk")
			}
			j2, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatalf("step 2 history.ReadAll: %v", err)
			}
			for _, l := range j2.Lines {
				if l.IntentID == heldID && (l.Outcome == history.Error || l.Outcome == history.Deleted) {
					t.Fatalf("step 2 wrote terminal %s line for %s on page-2 HTTP 400 (lines=%+v)", l.Outcome, heldID, j2.Lines)
				}
			}
			live2 := history.LiveByProject(j2.Lines)
			if len(live2) != 1 || live2[0].IntentID != heldID || live2[0].Outcome != history.Unknown {
				t.Fatalf("step 2 history.live = %+v, want 1 unknown for %s", live2, heldID)
			}
			mu.Lock()
			gotVMDels2, gotFIPADels2, gotFIPBDels2 := vmDeletes, fipADeletes, fipBDeletes
			mu.Unlock()
			if gotVMDels2 != 1 || gotFIPADels2 != 0 || gotFIPBDels2 != 0 {
				t.Fatalf("step 2 DELETE counts: vm=%d (want 1) fipA=%d (want 0) fipB=%d (want 0)", gotVMDels2, gotFIPADels2, gotFIPBDels2)
			}

			// Doctor during page-2 HTTP 400 must keep reporting the pending operation warning.
			newProcess()
			regDoc := newBoundReg()
			docTool, ok := regDoc.Lookup("doctor")
			if !ok {
				t.Fatal("doctor tool not found")
			}
			docText, _ := docTool.Handler(context.Background(), map[string]any{})
			var docAns struct {
				Checks []struct {
					Name   string `json:"name"`
					Status string `json:"status"`
					Detail string `json:"detail"`
				} `json:"checks"`
			}
			if err := json.Unmarshal([]byte(docText), &docAns); err != nil {
				t.Fatalf("doctor JSON decode failed: %v; text=%s", err, docText)
			}
			docWarns := 0
			for _, c := range docAns.Checks {
				if c.Name == "pending operation" && c.Status == "warn" {
					docWarns++
				}
			}
			if docWarns != 1 {
				t.Fatalf("doctor pending operation warnings = %d, want 1; text=%s", docWarns, docText)
			}
			heldRawDoc, err := os.ReadFile(heldPath)
			if err != nil {
				t.Fatal(err)
			}
			if sha256.Sum256(heldRawDoc) != heldSHA1 {
				t.Fatalf("doctor during page-2 HTTP 400 modified Held receipt SHA-256")
			}

			// Step 3: full valid two-page list confirms VM absence -> complete deferred
			// cleanup of project P's own FIP A, retire state.json, and settle cleanly.
			mu.Lock()
			phase = phaseValidTwoPagesAbsent
			mu.Unlock()

			newProcess()
			reg3 := newBoundReg()
			dTool3, ok := reg3.Lookup("destroy")
			if !ok {
				t.Fatal("destroy tool not found")
			}
			ans3Text, ans3Err := dTool3.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			var out3 map[string]any
			if ans3Err || json.Unmarshal([]byte(ans3Text), &out3) != nil || out3["status"] != "already_deleted" || out3["released_floating_ip_id"] != fipA {
				t.Fatalf("step 3 want already_deleted releasing FIP A %s, got err=%v text=%s", fipA, ans3Err, ans3Text)
			}
			sfAfter3, err := state.Read(statePath)
			if err != nil || sfAfter3.ActiveDeployment() != nil {
				t.Fatalf("step 3 must retire deployment record, sf=%+v err=%v", sfAfter3, err)
			}
			pending3 := intent.Pending(dir)
			if !fs.hasB {
				if len(pending3) != 0 {
					t.Fatalf("step 3 only_fip_A must close receipt, left=%+v", pending3)
				}
			} else {
				if len(pending3) != 1 || pending3[0].ID != heldID || !pending3[0].FloatingIPRetained || !slices.Equal(pending3[0].RetainedFloatingIPIDs, []string{fipB}) {
					t.Fatalf("step 3 fip_A_and_user_B must keep only user FIP B %s, got %+v", fipB, pending3)
				}
			}
			j3, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatalf("step 3 history.ReadAll: %v", err)
			}
			alreadyDeletedLines := 0
			deletedLines := 0
			errorLines := 0
			for _, l := range j3.Lines {
				if l.IntentID != heldID {
					continue
				}
				switch l.Outcome {
				case history.AlreadyDeleted:
					alreadyDeletedLines++
				case history.Deleted:
					deletedLines++
				case history.Error:
					errorLines++
				}
			}
			if errorLines != 0 || deletedLines != 0 || alreadyDeletedLines != 1 {
				t.Fatalf("step 3 journal for %s: already_deleted=%d (want 1) deleted=%d (want 0) error=%d (want 0) lines=%+v",
					heldID, alreadyDeletedLines, deletedLines, errorLines, j3.Lines)
			}
			if live3 := history.LiveByProject(j3.Lines); len(live3) != 0 {
				t.Fatalf("step 3 expected history.live == [], got %+v", live3)
			}
			mu.Lock()
			gotVMDels3, gotFIPADels3, gotFIPBDels3 := vmDeletes, fipADeletes, fipBDeletes
			mu.Unlock()
			if gotVMDels3 != 1 || gotFIPADels3 != 1 || gotFIPBDels3 != 0 {
				t.Fatalf("step 3 DELETE counts: vm=%d (want 1) fipA=%d (want 1) fipB=%d (want 0)", gotVMDels3, gotFIPADels3, gotFIPBDels3)
			}

			// Step 4: repeat after deferred cleanup completes returns NOT_FOUND (H9) with 0 extra DELETEs.
			newProcess()
			reg4 := newBoundReg()
			dTool4, _ := reg4.Lookup("destroy")
			ans4Text, ans4Err := dTool4.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			var errOut4 struct {
				Reason string `json:"reason"`
			}
			if !ans4Err || json.Unmarshal([]byte(ans4Text), &errOut4) != nil || errOut4.Reason != "NOT_FOUND" {
				t.Fatalf("step 4 want NOT_FOUND after cleanup, got err=%v text=%s", ans4Err, ans4Text)
			}
			mu.Lock()
			gotVMDels4, gotFIPADels4, gotFIPBDels4 := vmDeletes, fipADeletes, fipBDeletes
			mu.Unlock()
			if gotVMDels4 != 1 || gotFIPADels4 != 1 || gotFIPBDels4 != 0 {
				t.Fatalf("step 4 DELETE counts: vm=%d (want 1) fipA=%d (want 1) fipB=%d (want 0)", gotVMDels4, gotFIPADels4, gotFIPBDels4)
			}
		})
	}
}

// An open destroy receipt created after HTTP 500 on the primary DELETE (without
// release_ip=false, without retained_floating_ip_ids, and not Held) must survive
// subsequent VM-list pagination errors (HTTP 400 / 500 on page 2) untouched on
// disk (same SHA-256), remain visible to doctor with 1 live unknown line, and
// close cleanly once doctor observes a complete valid list without the VM.
func TestDestroy_PrimaryDeleteHTTP500ReceiptSurvivesSecondPageHTTP400AndDoctorCloses(t *testing.T) {
	const (
		vmID     = "00000019-dddd-4111-8111-00000000023d"
		otherVM1 = "00000019-1111-4111-8111-000000000236"
		otherVM2 = "00000019-1111-4111-8111-000000000237"
		ifA      = "00000031-1111-4111-8111-000000000235"
		fipA     = "00000021-1111-4111-8111-000000000235"
		ipA      = "192.0.2.235"
	)

	type listPhase int
	const (
		phaseInitial listPhase = iota
		phasePage2HTTP400
		phasePage2HTTP500
		phaseValidTwoPagesAbsent
	)

	for _, tc := range []struct {
		name         string
		projectBound bool
		retryPhase   listPhase
	}{
		{name: "unrestricted_page2_http400", projectBound: false, retryPhase: phasePage2HTTP400},
		{name: "allow_project_page2_http400", projectBound: true, retryPhase: phasePage2HTTP400},
		{name: "allow_project_page2_http500", projectBound: true, retryPhase: phasePage2HTTP500},
	} {
		runDestroyPollCase(t, tc.name, func(t *testing.T) {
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
				e.Timings.DestroyPollInterval = 10 * time.Millisecond
				e.Timings.DestroyPollTimeout = 200 * time.Millisecond
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			statePath := state.DefaultPath(w.dir)
			sf := &state.File{
				Deployments: []state.DeploymentRecord{{
					ID:           "dep-http500-open",
					VMID:         vmID,
					VMName:       "http500-vm",
					VMIP:         ipA,
					FloatingIPID: fipA,
					ProjectID:    pvProject,
					Status:       "active",
					CreatedAt:    time.Now(),
				}},
			}
			if err := state.Write(statePath, sf); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			phase := phaseInitial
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
					curPhase := phase
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID && curPhase == phaseInitial:
						return consentJSON(http.StatusOK, `{"id":"`+vmID+`","name":"http500-vm","state":"running"}`), nil
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						switch curPhase {
						case phasePage2HTTP400, phasePage2HTTP500:
							if r.URL.Query().Get("offset") != "" {
								if curPhase == phasePage2HTTP500 {
									rec.WriteHeader(http.StatusInternalServerError)
									_, _ = io.WriteString(rec, `{"message":"backend error on page 2"}`)
								} else {
									rec.WriteHeader(http.StatusBadRequest)
									_, _ = io.WriteString(rec, `{"message":"invalid pagination offset"}`)
								}
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"items": []map[string]any{{
									"id": otherVM1, "name": "other-vm-1", "state": "running",
									"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								}},
								"total": 2,
							})
							return rec.Result(), nil
						case phaseValidTwoPagesAbsent:
							if r.URL.Query().Get("offset") == "1" {
								_ = json.NewEncoder(rec).Encode(map[string]any{
									"items": []map[string]any{{
										"id": otherVM2, "name": "other-vm-2", "state": "running",
										"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
									}},
									"total":  2,
									"offset": 1,
								})
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"items": []map[string]any{{
									"id": otherVM1, "name": "other-vm-1", "state": "running",
									"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								}},
								"total":  2,
								"offset": 0,
							})
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"items": []map[string]any{{
								"id": vmID, "name": "http500-vm", "state": "running",
								"floating_ip":       ipA,
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
								"interfaces": []any{map[string]any{
									"id": ifA, "name": "eth0", "type": "regular",
									"ip_address": "10.0.0.35", "primary": true, "state": "created",
									"floating_ip": map[string]any{"id": fipA, "name": "evo-http500-vm", "ip_address": ipA, "state": "in_use"},
								}},
							}},
							"total": 1,
						})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
						mu.Lock()
						vmDeletes++
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						rec.WriteHeader(http.StatusInternalServerError)
						_, _ = io.WriteString(rec, `{"message":"internal error"}`)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						rowA := map[string]any{"id": fipA, "name": "evo-http500-vm", "ip_address": ipA, "state": "in_use",
							"vm":        map[string]any{"id": vmID, "name": "http500-vm"},
							"interface": map[string]any{"id": ifA, "name": "eth0"},
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": []map[string]any{rowA}, "total": 1})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/interfaces":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"items": []map[string]any{{
								"id": ifA, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "http500-vm"},
								"security_groups": []any{},
								"floating_ip":     map[string]any{"id": fipA, "ip_address": ipA},
							}},
							"total": 1,
						})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/security-groups":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
						mu.Lock()
						fipDeletes++
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			dir := intent.Dir(w.dir)
			newReg := func() *tools.Registry {
				reg := tools.New(toolEngine)
				reg.SetStateDir(w.dir)
				if tc.projectBound {
					reg.SetProjectBound()
					reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
				}
				return reg
			}

			// Step 1: primary DELETE returns HTTP 500 -> open Ended receipt (not Held, no retained FIP).
			reg1 := newReg()
			dTool1, ok := reg1.Lookup("destroy")
			if !ok {
				t.Fatal("destroy tool not found")
			}
			ans1Text, ans1Err := dTool1.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			if !ans1Err {
				t.Fatalf("step 1 expected error on HTTP 500 DELETE, got text=%s", ans1Text)
			}
			pending1 := intent.Pending(dir)
			if len(pending1) != 1 || pending1[0].Held || pending1[0].FloatingIPRetained || len(pending1[0].RetainedFloatingIPIDs) != 0 {
				t.Fatalf("step 1 want 1 non-Held open receipt without retained FIPs, got %+v", pending1)
			}
			origID := pending1[0].ID
			origPath := filepath.Join(dir, origID+".json")
			origRaw1, err := os.ReadFile(origPath)
			if err != nil {
				t.Fatal(err)
			}
			origSHA1 := sha256.Sum256(origRaw1)
			j1, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatalf("step 1 history.ReadAll: %v", err)
			}
			if live1 := history.LiveByProject(j1.Lines); len(live1) != 1 || live1[0].IntentID != origID || live1[0].Outcome != history.Unknown {
				t.Fatalf("step 1 history.live = %+v, want 1 unknown for %s", live1, origID)
			}

			// Step 2: retry hits page-2 list failure -> receipt file SHA-256 unchanged,
			// journal keeps only the single unknown line (0 error, 0 extra unknown).
			mu.Lock()
			phase = tc.retryPhase
			mu.Unlock()

			newProcess()
			reg2 := newReg()
			dTool2, ok := reg2.Lookup("destroy")
			if !ok {
				t.Fatal("destroy tool not found")
			}
			ans2Text, ans2Err := dTool2.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			if !ans2Err {
				t.Fatalf("step 2 expected API_ERROR on page-2 failure, got text=%s", ans2Text)
			}
			for _, leaked := range []string{"_bound_absent_confirmed", "_state_read_error"} {
				if strings.Contains(ans2Text, leaked) {
					t.Fatalf("step 2 leaked internal field %s: %s", leaked, ans2Text)
				}
			}
			var errOut2 struct {
				Reason string `json:"reason"`
			}
			if err := json.Unmarshal([]byte(ans2Text), &errOut2); err != nil || errOut2.Reason != "API_ERROR" {
				t.Fatalf("step 2 want reason=API_ERROR, got err=%v reason=%q text=%s", err, errOut2.Reason, ans2Text)
			}
			pending2 := intent.Pending(dir)
			if len(pending2) != 1 || pending2[0].ID != origID {
				t.Fatalf("step 2 lost or replaced open receipt: want %s, got %+v", origID, pending2)
			}
			origRaw2, err := os.ReadFile(origPath)
			if err != nil {
				t.Fatal(err)
			}
			if sha256.Sum256(origRaw2) != origSHA1 {
				t.Fatalf("step 2 modified original receipt SHA-256 on disk")
			}
			j2, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatalf("step 2 history.ReadAll: %v", err)
			}
			if len(j2.Lines) != 1 || j2.Lines[0].IntentID != origID || j2.Lines[0].Outcome != history.Unknown {
				t.Fatalf("step 2 history.lines = %+v, want exactly 1 unknown for %s", j2.Lines, origID)
			}
			if live2 := history.LiveByProject(j2.Lines); len(live2) != 1 || live2[0].IntentID != origID || live2[0].Outcome != history.Unknown {
				t.Fatalf("step 2 history.live = %+v, want 1 unknown for %s", live2, origID)
			}

			// Step 3: doctor still sees the pending operation during page-2 failure.
			newProcess()
			regDocFail := newReg()
			docToolFail, ok := regDocFail.Lookup("doctor")
			if !ok {
				t.Fatal("doctor tool not found")
			}
			docTextFail, _ := docToolFail.Handler(context.Background(), map[string]any{})
			var docAnsFail struct {
				Checks []struct {
					Name   string `json:"name"`
					Status string `json:"status"`
				} `json:"checks"`
			}
			if err := json.Unmarshal([]byte(docTextFail), &docAnsFail); err != nil {
				t.Fatalf("doctor decode failed: %v; text=%s", err, docTextFail)
			}
			docWarnsFail := 0
			for _, c := range docAnsFail.Checks {
				if c.Name == "pending operation" && c.Status == "warn" {
					docWarnsFail++
				}
			}
			if docWarnsFail != 1 {
				t.Fatalf("doctor during page-2 error: pending warnings = %d, want 1; text=%s", docWarnsFail, docTextFail)
			}
			origRawDocFail, err := os.ReadFile(origPath)
			if err != nil {
				t.Fatal(err)
			}
			if sha256.Sum256(origRawDocFail) != origSHA1 {
				t.Fatalf("doctor during page-2 error modified receipt SHA-256")
			}

			// Step 4: full valid two-page list confirms VM absence -> doctor closes receipt cleanly.
			mu.Lock()
			phase = phaseValidTwoPagesAbsent
			mu.Unlock()

			newProcess()
			regDocOK := newReg()
			docToolOK, ok := regDocOK.Lookup("doctor")
			if !ok {
				t.Fatal("doctor tool not found")
			}
			docTextOK, _ := docToolOK.Handler(context.Background(), map[string]any{})
			var docAnsOK struct {
				Checks []struct {
					Name   string `json:"name"`
					Status string `json:"status"`
				} `json:"checks"`
			}
			if err := json.Unmarshal([]byte(docTextOK), &docAnsOK); err != nil {
				t.Fatalf("doctor OK decode failed: %v; text=%s", err, docTextOK)
			}
			for _, c := range docAnsOK.Checks {
				if c.Name == "pending operation" && c.Status == "warn" {
					t.Fatalf("doctor on full absent list left pending warning: %s", docTextOK)
				}
			}
			if pendingFinal := intent.Pending(dir); len(pendingFinal) != 0 {
				t.Fatalf("doctor on full absent list left open receipts: %+v", pendingFinal)
			}
			jFinal, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatalf("final history.ReadAll: %v", err)
			}
			if liveFinal := history.LiveByProject(jFinal.Lines); len(liveFinal) != 0 {
				t.Fatalf("final history.live = %+v, want empty", liveFinal)
			}
			deletedLines := 0
			for _, l := range jFinal.Lines {
				if l.IntentID == origID && l.Outcome == history.Deleted {
					deletedLines++
				}
			}
			if deletedLines != 1 {
				t.Fatalf("final deleted lines for %s = %d, want 1 (lines=%+v)", origID, deletedLines, jFinal.Lines)
			}
			mu.Lock()
			gotVMDels, gotFIPDels := vmDeletes, fipDeletes
			mu.Unlock()
			if gotVMDels != 1 || gotFIPDels != 0 {
				t.Fatalf("DELETE counts: vm=%d (want 1) fip=%d (want 0)", gotVMDels, gotFIPDels)
			}
		})
	}
}

// When the project VM list still shows the target VM in status "deleting"
// (matched case-insensitively by UUID) while GET /vms/<id> returns HTTP 404,
// retrying destroy over CLI (evo destroy, evo vm delete) or MCP (unrestricted
// and --allow-project) must never confirm deleted, release FIP A, send repeat
// DELETEs, or replace the original open A+B receipt file.
func TestDestroy_ContradictoryListDeletingAndGet404NeverConfirmsDeleted_CLIAndMCP(t *testing.T) {
	const (
		vmLower = "00000019-eeee-4111-8111-00000000024e"
		vmUpper = "00000019-EEEE-4111-8111-00000000024E"
		ifA     = "00000031-1111-4111-8111-000000000245"
		ifB     = "00000032-1111-4111-8111-000000000245"
		fipA    = "00000021-1111-4111-8111-000000000245"
		fipB    = "00000022-1111-4111-8111-000000000245"
		ipA     = "192.0.2.245"
		ipB     = "192.0.2.246"
	)

	type surfaceKind string
	const (
		surfMCPUnrestricted surfaceKind = "mcp_unrestricted"
		surfMCPAllowProject surfaceKind = "mcp_allow_project"
		surfCLIVMDelete     surfaceKind = "cli_vm_delete"
		surfCLIEvoDestroy   surfaceKind = "cli_evo_destroy"
	)

	uuidCases := []struct {
		name       string
		targetVMID string
		listVMID   string
	}{
		{name: "same_lower", targetVMID: vmLower, listVMID: vmLower},
		{name: "target_lower_list_upper", targetVMID: vmLower, listVMID: vmUpper},
		{name: "target_upper_list_lower", targetVMID: vmUpper, listVMID: vmLower},
	}

	for _, surf := range []surfaceKind{surfMCPUnrestricted, surfMCPAllowProject, surfCLIVMDelete, surfCLIEvoDestroy} {
		for _, uc := range uuidCases {
			runDestroyPollCase(t, string(surf)+"/"+uc.name, func(t *testing.T) {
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
					e.Timings.DestroyPollInterval = 15 * time.Millisecond
					if surf == surfCLIVMDelete || surf == surfCLIEvoDestroy {
						e.Timings.DestroyPollTimeout = 80 * time.Millisecond
					} else {
						e.Timings.DestroyPollTimeout = 5 * time.Second
					}
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prevEngine })

				statePath := state.DefaultPath(w.dir)
				sf := &state.File{
					Deployments: []state.DeploymentRecord{{
						ID:           "dep-contradict-404",
						VMID:         uc.targetVMID,
						VMName:       "contradict-vm",
						VMIP:         ipA,
						FloatingIPID: fipA,
						ProjectID:    pvProject,
						Status:       "active",
						CreatedAt:    time.Now(),
					}},
				}
				if err := state.Write(statePath, sf); err != nil {
					t.Fatal(err)
				}

				var mu sync.Mutex
				vmState := "running"
				getReturns404 := false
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
						st := vmState
						ret404 := getReturns404
						mu.Unlock()
						isTargetVMPath := strings.EqualFold(p, "/api/v1/vms/"+vmLower)
						switch {
						case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							listID := uc.targetVMID
							if ret404 {
								listID = uc.listVMID
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"items": []map[string]any{{
									"id": listID, "name": "contradict-vm", "state": st,
									"floating_ip":       ipA,
									"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
									"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
									"interfaces": []any{
										map[string]any{
											"id": ifA, "name": "eth0", "type": "regular",
											"ip_address": "10.0.0.45", "primary": true, "state": "created",
											"floating_ip": map[string]any{"id": fipA, "name": "evo-contradict-vm", "ip_address": ipA, "state": "in_use"},
										},
										map[string]any{
											"id": ifB, "name": "eth1", "type": "regular",
											"ip_address": "10.0.0.46", "primary": false, "state": "created",
											"floating_ip": map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "in_use"},
										},
									},
								}},
								"total": 1,
							})
							return rec.Result(), nil
						case r.Method == http.MethodGet && isTargetVMPath:
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							if ret404 {
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `{"message":"not found"}`)
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"id": uc.targetVMID, "name": "contradict-vm", "state": st,
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
							})
							return rec.Result(), nil
						case r.Method == http.MethodDelete && isTargetVMPath:
							mu.Lock()
							vmDeletes++
							vmState = "deleting"
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusAccepted)
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							listID := uc.targetVMID
							if ret404 {
								listID = uc.listVMID
							}
							fips := []map[string]any{
								{"id": fipA, "name": "evo-contradict-vm", "ip_address": ipA, "state": "in_use",
									"vm": map[string]any{"id": listID, "name": "contradict-vm"}, "interface": map[string]any{"id": ifA, "name": "eth0"}},
								{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "in_use",
									"vm": map[string]any{"id": listID, "name": "contradict-vm"}, "interface": map[string]any{"id": ifB, "name": "eth1"}},
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": fips, "total": len(fips)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/interfaces":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							listID := uc.targetVMID
							if ret404 {
								listID = uc.listVMID
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"items": []map[string]any{
									{"id": ifA, "name": "eth0", "vm": map[string]any{"id": listID, "name": "contradict-vm"},
										"security_groups": []any{}, "floating_ip": map[string]any{"id": fipA, "ip_address": ipA}},
									{"id": ifB, "name": "eth1", "vm": map[string]any{"id": listID, "name": "contradict-vm"},
										"security_groups": []any{}, "floating_ip": map[string]any{"id": fipB, "ip_address": ipB}},
								},
								"total": 2,
							})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/security-groups":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
							mu.Lock()
							fipDeletes++
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusNoContent)
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				dir := intent.Dir(w.dir)
				newMCPReg := func() *tools.Registry {
					reg := tools.New(toolEngine)
					reg.SetStateDir(w.dir)
					if surf == surfMCPAllowProject {
						reg.SetProjectBound()
						reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
					}
					reg.SetCallBudget(1200 * time.Millisecond)
					return reg
				}

				// Step 1: start destroy -> DELETE 202 -> open unfinished A+B receipt (1 unknown).
				switch surf {
				case surfMCPUnrestricted, surfMCPAllowProject:
					reg1 := newMCPReg()
					dTool1, ok := reg1.Lookup("destroy")
					if !ok {
						t.Fatal("destroy tool not found")
					}
					ans1, isErr1 := dTool1.Handler(context.Background(), map[string]any{"vm_id": uc.targetVMID, "confirmed": true})
					var out1 map[string]any
					if isErr1 || json.Unmarshal([]byte(ans1), &out1) != nil || out1["status"] != "deleting" {
						t.Fatalf("step 1 want status=deleting, got err=%v text=%s", isErr1, ans1)
					}
				case surfCLIVMDelete:
					code1, out1, err1 := runDestroyCLI(t, "--json", "--yes", "vm", "delete", uc.targetVMID)
					if code1 == 0 {
						t.Fatalf("step 1 CLI vm delete expected non-zero unconfirmed exit, got 0: out=%s err=%s", out1, err1)
					}
				case surfCLIEvoDestroy:
					code1, out1, err1 := runDestroyCLI(t, "--json", "--yes", "destroy")
					if code1 == 0 {
						t.Fatalf("step 1 CLI destroy expected non-zero unconfirmed exit, got 0: out=%s err=%s", out1, err1)
					}
				}

				pending1 := intent.Pending(dir)
				if len(pending1) != 1 || !pending1[0].FloatingIPRetained {
					t.Fatalf("step 1 want 1 open A+B receipt, got %+v", pending1)
				}
				origID := pending1[0].ID
				origPath := filepath.Join(dir, origID+".json")
				origRaw1, err := os.ReadFile(origPath)
				if err != nil {
					t.Fatal(err)
				}
				origSHA1 := sha256.Sum256(origRaw1)
				j1, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil {
					t.Fatalf("step 1 history.ReadAll: %v", err)
				}
				if live1 := history.LiveByProject(j1.Lines); len(live1) != 1 || live1[0].IntentID != origID || live1[0].Outcome != history.Unknown {
					t.Fatalf("step 1 history.live = %+v, want 1 unknown for %s", live1, origID)
				}

				// Step 2: cloud enters contradictory state — list shows VM in "deleting"
				// (possibly different UUID case), while GET /vms/<id> returns HTTP 404.
				mu.Lock()
				getReturns404 = true
				mu.Unlock()
				newProcess()

				switch surf {
				case surfMCPUnrestricted, surfMCPAllowProject:
					reg2 := newMCPReg()
					dTool2, ok := reg2.Lookup("destroy")
					if !ok {
						t.Fatal("destroy tool not found")
					}
					ans2, isErr2 := dTool2.Handler(context.Background(), map[string]any{"vm_id": uc.targetVMID, "confirmed": true})
					var out2 map[string]any
					if json.Unmarshal([]byte(ans2), &out2) != nil {
						t.Fatalf("step 2 invalid JSON: %s", ans2)
					}
					if out2["status"] == "ok" || out2["status"] == "already_deleted" {
						t.Fatalf("step 2 prematurely confirmed deletion on contradictory list+404 (err=%v): %s", isErr2, ans2)
					}
				case surfCLIVMDelete:
					code2, out2, err2 := runDestroyCLI(t, "--json", "--yes", "vm", "delete", uc.targetVMID)
					if code2 == 0 {
						t.Fatalf("step 2 CLI vm delete prematurely succeeded on contradictory list+404: out=%s err=%s", out2, err2)
					}
				case surfCLIEvoDestroy:
					code2, out2, err2 := runDestroyCLI(t, "--json", "--yes", "destroy")
					if code2 == 0 {
						t.Fatalf("step 2 CLI destroy prematurely succeeded on contradictory list+404: out=%s err=%s", out2, err2)
					}
				}

				// Verify original receipt SHA-256 unchanged, history.live == 1 unknown,
				// 0 deleted, 0 error, 0 repeat VM DELETEs, and 0 FIP A DELETEs.
				pending2 := intent.Pending(dir)
				if len(pending2) != 1 || pending2[0].ID != origID {
					t.Fatalf("step 2 altered open receipts: want [%s], got %+v", origID, pending2)
				}
				origRaw2, err := os.ReadFile(origPath)
				if err != nil {
					t.Fatal(err)
				}
				if sha256.Sum256(origRaw2) != origSHA1 {
					t.Fatalf("step 2 modified original receipt file SHA-256 on disk")
				}
				j2, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil {
					t.Fatalf("step 2 history.ReadAll: %v", err)
				}
				deletedLines, errorLines := 0, 0
				for _, l := range j2.Lines {
					if l.Outcome == history.Deleted || l.Outcome == history.AlreadyDeleted {
						deletedLines++
					}
					if l.Outcome == history.Error {
						errorLines++
					}
				}
				if deletedLines != 0 || errorLines != 0 {
					t.Fatalf("step 2 journal: deleted=%d (want 0) error=%d (want 0) lines=%+v", deletedLines, errorLines, j2.Lines)
				}
				if live2 := history.LiveByProject(j2.Lines); len(live2) != 1 || live2[0].IntentID != origID || live2[0].Outcome != history.Unknown {
					t.Fatalf("step 2 history.live = %+v, want 1 unknown for %s", live2, origID)
				}
				mu.Lock()
				gotVMDels, gotFIPDels := vmDeletes, fipDeletes
				mu.Unlock()
				if gotVMDels != 1 || gotFIPDels != 0 {
					t.Fatalf("step 2 DELETE counts: vm=%d (want 1) fip=%d (want 0)", gotVMDels, gotFIPDels)
				}
			})
		}
	}
}

// Consecutive MCP destroy retries hitting page-2 HTTP 400 on ListVMsInProject
// must preserve journal parity with CLI (no extra error lines in history.lines),
// leaving exactly 1 original receipt untouched (SHA-256 unchanged), 1 unknown
// in history.live, 0 error, 0 deleted, and 0 repeat DELETEs — for both only-A
// and A+B, with and without --allow-project, and for both Ended and Held receipts.
func TestDestroy_SecondPageHTTP400_ConsecutiveMCPRetriesJournalParity_AAndAB(t *testing.T) {
	const (
		vmID     = "00000019-ffff-4111-8111-00000000025f"
		otherVM1 = "00000019-1111-4111-8111-000000000256"
		ifA      = "00000031-1111-4111-8111-000000000255"
		ifB      = "00000032-1111-4111-8111-000000000255"
		fipA     = "00000021-1111-4111-8111-000000000255"
		fipB     = "00000022-1111-4111-8111-000000000255"
		ipA      = "192.0.2.255"
		ipB      = "192.0.2.254"
	)

	for _, tc := range []struct {
		name         string
		hasB         bool
		projectBound bool
		initialHeld  bool
	}{
		{name: "only_A_unrestricted_ended", hasB: false, projectBound: false, initialHeld: false},
		{name: "A_and_B_unrestricted_ended", hasB: true, projectBound: false, initialHeld: false},
		{name: "only_A_allow_project_ended", hasB: false, projectBound: true, initialHeld: false},
		{name: "A_and_B_allow_project_ended", hasB: true, projectBound: true, initialHeld: false},
		{name: "only_A_unrestricted_held", hasB: false, projectBound: false, initialHeld: true},
		{name: "A_and_B_allow_project_held", hasB: true, projectBound: true, initialHeld: true},
	} {
		runDestroyPollCase(t, tc.name, func(t *testing.T) {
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
				e.Timings.DestroyPollInterval = 15 * time.Millisecond
				if tc.initialHeld {
					e.Timings.DestroyPollTimeout = 5 * time.Second
				} else {
					e.Timings.DestroyPollTimeout = 80 * time.Millisecond
				}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			statePath := state.DefaultPath(w.dir)
			sf := &state.File{
				Deployments: []state.DeploymentRecord{{
					ID:           "dep-parity-400",
					VMID:         vmID,
					VMName:       "parity-400-vm",
					VMIP:         ipA,
					FloatingIPID: fipA,
					ProjectID:    pvProject,
					Status:       "active",
					CreatedAt:    time.Now(),
				}},
			}
			if err := state.Write(statePath, sf); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			vmState := "running"
			page2Fail := false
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
					st := vmState
					failP2 := page2Fail
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if failP2 {
							if r.URL.Query().Get("offset") != "" {
								rec.WriteHeader(http.StatusBadRequest)
								_, _ = io.WriteString(rec, `{"message":"invalid pagination offset"}`)
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"items": []map[string]any{{
									"id": otherVM1, "name": "other-vm-1", "state": "running",
									"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								}},
								"total": 2,
							})
							return rec.Result(), nil
						}
						ifaces := []any{map[string]any{
							"id": ifA, "name": "eth0", "type": "regular",
							"ip_address": "10.0.0.55", "primary": true, "state": "created",
							"floating_ip": map[string]any{"id": fipA, "name": "evo-parity-400-vm", "ip_address": ipA, "state": "in_use"},
						}}
						if tc.hasB {
							ifaces = append(ifaces, map[string]any{
								"id": ifB, "name": "eth1", "type": "regular",
								"ip_address": "10.0.0.56", "primary": false, "state": "created",
								"floating_ip": map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "in_use"},
							})
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"items": []map[string]any{{
								"id": vmID, "name": "parity-400-vm", "state": st,
								"floating_ip":       ipA,
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
								"interfaces":        ifaces,
							}},
							"total": 1,
						})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"id": vmID, "name": "parity-400-vm", "state": st,
							"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
						})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
						mu.Lock()
						vmDeletes++
						vmState = "deleting"
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusAccepted)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						fips := []map[string]any{{
							"id": fipA, "name": "evo-parity-400-vm", "ip_address": ipA, "state": "in_use",
							"vm": map[string]any{"id": vmID, "name": "parity-400-vm"}, "interface": map[string]any{"id": ifA, "name": "eth0"},
						}}
						if tc.hasB {
							fips = append(fips, map[string]any{
								"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "in_use",
								"vm": map[string]any{"id": vmID, "name": "parity-400-vm"}, "interface": map[string]any{"id": ifB, "name": "eth1"},
							})
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": fips, "total": len(fips)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/interfaces":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						items := []map[string]any{{
							"id": ifA, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "parity-400-vm"},
							"security_groups": []any{}, "floating_ip": map[string]any{"id": fipA, "ip_address": ipA},
						}}
						if tc.hasB {
							items = append(items, map[string]any{
								"id": ifB, "name": "eth1", "vm": map[string]any{"id": vmID, "name": "parity-400-vm"},
								"security_groups": []any{}, "floating_ip": map[string]any{"id": fipB, "ip_address": ipB},
							})
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/security-groups":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
						mu.Lock()
						fipDeletes++
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			dir := intent.Dir(w.dir)
			newMCPReg := func() *tools.Registry {
				reg := tools.New(toolEngine)
				reg.SetStateDir(w.dir)
				if tc.projectBound {
					reg.SetProjectBound()
					reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
				}
				if tc.initialHeld {
					reg.SetCallBudget(1200 * time.Millisecond)
				}
				return reg
			}

			// Step 1: establish the initial open receipt (Ended or Held).
			reg1 := newMCPReg()
			dTool1, ok := reg1.Lookup("destroy")
			if !ok {
				t.Fatal("destroy tool not found")
			}
			ans1, isErr1 := dTool1.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			if tc.initialHeld {
				var out1 map[string]any
				if isErr1 || json.Unmarshal([]byte(ans1), &out1) != nil || out1["status"] != "deleting" {
					t.Fatalf("step 1 want status=deleting, got err=%v text=%s", isErr1, ans1)
				}
			} else if !isErr1 {
				t.Fatalf("step 1 expected unconfirmed partial error, got text=%s", ans1)
			}

			pending1 := intent.Pending(dir)
			if len(pending1) != 1 || pending1[0].Held != tc.initialHeld || pending1[0].FloatingIPRetained != tc.hasB {
				t.Fatalf("step 1 want 1 open receipt (Held=%v FloatingIPRetained=%v), got %+v", tc.initialHeld, tc.hasB, pending1)
			}
			origID := pending1[0].ID
			origPath := filepath.Join(dir, origID+".json")
			origRaw1, err := os.ReadFile(origPath)
			if err != nil {
				t.Fatal(err)
			}
			origSHA1 := sha256.Sum256(origRaw1)

			// Step 2: page 2 of ListVMsInProject returns HTTP 400.
			mu.Lock()
			page2Fail = true
			mu.Unlock()

			// Run 2 consecutive MCP retries and check parity invariants after each one.
			for attempt := 1; attempt <= 2; attempt++ {
				newProcess()
				regRetry := newMCPReg()
				dTool, ok := regRetry.Lookup("destroy")
				if !ok {
					t.Fatal("destroy tool not found")
				}
				ansText, isErr := dTool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				if !isErr {
					t.Fatalf("retry %d expected API_ERROR on page-2 HTTP 400, got text=%s", attempt, ansText)
				}
				for _, leaked := range []string{"_bound_absent_confirmed", "_state_read_error"} {
					if strings.Contains(ansText, leaked) {
						t.Fatalf("retry %d leaked internal field %s: %s", attempt, leaked, ansText)
					}
				}
				var errOut struct {
					Reason string `json:"reason"`
				}
				if err := json.Unmarshal([]byte(ansText), &errOut); err != nil || errOut.Reason != "API_ERROR" {
					t.Fatalf("retry %d want reason=API_ERROR, got err=%v reason=%q text=%s", attempt, err, errOut.Reason, ansText)
				}

				pending := intent.Pending(dir)
				if len(pending) != 1 || pending[0].ID != origID {
					t.Fatalf("retry %d altered open receipts: want [%s], got %+v", attempt, origID, pending)
				}
				rawNow, err := os.ReadFile(origPath)
				if err != nil {
					t.Fatal(err)
				}
				if sha256.Sum256(rawNow) != origSHA1 {
					t.Fatalf("retry %d modified original receipt SHA-256", attempt)
				}
				j, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil {
					t.Fatalf("retry %d history.ReadAll: %v", attempt, err)
				}
				if len(j.Lines) != 1 || j.Lines[0].IntentID != origID || j.Lines[0].Outcome != history.Unknown {
					t.Fatalf("retry %d history.lines = %+v, want exactly [unknown] for %s (0 error, 0 deleted)", attempt, j.Lines, origID)
				}
				if live := history.LiveByProject(j.Lines); len(live) != 1 || live[0].IntentID != origID || live[0].Outcome != history.Unknown {
					t.Fatalf("retry %d history.live = %+v, want 1 unknown for %s", attempt, live, origID)
				}
				mu.Lock()
				gotVMDels, gotFIPDels := vmDeletes, fipDeletes
				mu.Unlock()
				if gotVMDels != 1 || gotFIPDels != 0 {
					t.Fatalf("retry %d DELETE counts: vm=%d (want 1) fip=%d (want 0)", attempt, gotVMDels, gotFIPDels)
				}
			}

			// In unrestricted mode, also verify CLI evo vm delete produces the exact same journal state.
			if !tc.projectBound {
				newProcess()
				codeCLI, outCLI, errCLI := runDestroyCLI(t, "--json", "--yes", "vm", "delete", vmID)
				if codeCLI == 0 {
					t.Fatalf("CLI retry expected API_ERROR on page-2 HTTP 400, got 0: out=%s err=%s", outCLI, errCLI)
				}
				jCLI, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil {
					t.Fatalf("CLI retry history.ReadAll: %v", err)
				}
				if len(jCLI.Lines) != 1 || jCLI.Lines[0].IntentID != origID || jCLI.Lines[0].Outcome != history.Unknown {
					t.Fatalf("CLI retry history.lines = %+v, want exactly [unknown] for %s", jCLI.Lines, origID)
				}
				rawCLI, err := os.ReadFile(origPath)
				if err != nil {
					t.Fatal(err)
				}
				if sha256.Sum256(rawCLI) != origSHA1 {
					t.Fatalf("CLI retry modified original receipt SHA-256")
				}
			}
		})
	}
}

// First delete of an active running VM with no prior open delete receipt must
// always cross-check the complete project VM list after GET 404 on every
// surface (MCP unrestricted, MCP --allow-project, CLI vm delete, CLI destroy).
// While the list still reports the VM, deletion must not conclude or release
// FIP A; once the list confirms absence with total=0, cleanup completes cleanly.
func TestDestroy_FirstRunningVM_Contradictory404RequiresCompleteList_FourSurfaces(t *testing.T) {
	const (
		vmID = "00000019-aaaa-4111-8111-000000000601"
		fipA = "00000021-1111-4111-8111-000000000621"
		ifA  = "00000022-1111-4111-8111-000000000621"
		ipA  = "192.0.2.61"
	)

	type surfaceKind string
	const (
		surfMCPUnrestricted surfaceKind = "mcp_unrestricted"
		surfMCPAllowProject surfaceKind = "mcp_allow_project"
		surfCLIVMDelete     surfaceKind = "cli_vm_delete"
		surfCLIEvoDestroy   surfaceKind = "cli_evo_destroy"
	)

	for _, surf := range []surfaceKind{surfMCPUnrestricted, surfMCPAllowProject, surfCLIVMDelete, surfCLIEvoDestroy} {
		runDestroyPollCase(t, string(surf), func(t *testing.T) {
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
				e.Timings.DestroyPollInterval = 15 * time.Millisecond
				e.Timings.FIPRetryInterval = 5 * time.Millisecond
				if surf == surfCLIVMDelete || surf == surfCLIEvoDestroy {
					e.Timings.DestroyPollTimeout = 80 * time.Millisecond
				} else {
					e.Timings.DestroyPollTimeout = 5 * time.Second
				}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			statePath := state.DefaultPath(w.dir)
			sf := &state.File{
				Deployments: []state.DeploymentRecord{{
					ID:              "dep-first-running-404",
					VMID:            vmID,
					VMName:          "first-running-vm",
					VMIP:            ipA,
					FloatingIPID:    fipA,
					FloatingIPOwned: true,
					ProjectID:       pvProject,
					Status:          "active",
					CreatedAt:       time.Now(),
				}},
			}
			if err := state.Write(statePath, sf); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			getReturns404 := false
			vmAbsentInList := false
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
					ret404 := getReturns404
					absent := vmAbsentInList
					fipGone := fipDeletes > 0
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if absent {
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"items": []map[string]any{{
								"id": vmID, "name": "first-running-vm", "state": "running",
								"floating_ip":       ipA,
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
								"interfaces": []any{
									map[string]any{
										"id": ifA, "name": "eth0", "type": "regular",
										"ip_address": "10.0.0.61", "primary": true, "state": "created",
										"floating_ip": map[string]any{"id": fipA, "name": "evo-first-running-vm", "ip_address": ipA, "state": "in_use"},
									},
								},
							}},
							"total": 1,
						})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if ret404 {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"message":"not found"}`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"id": vmID, "name": "first-running-vm", "state": "running",
							"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
						})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
						mu.Lock()
						vmDeletes++
						getReturns404 = true
						mu.Unlock()
						rec := httptest.NewRecorder()
						if absent {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"message":"not found"}`)
							return rec.Result(), nil
						}
						rec.WriteHeader(http.StatusAccepted)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if fipGone {
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						}
						fipObj := map[string]any{"id": fipA, "name": "evo-first-running-vm", "ip_address": ipA, "state": "in_use"}
						if !absent {
							fipObj["vm"] = map[string]any{"id": vmID, "name": "first-running-vm"}
							fipObj["interface"] = map[string]any{"id": ifA, "name": "eth0"}
						} else {
							fipObj["state"] = "available"
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": []map[string]any{fipObj}, "total": 1})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if fipGone {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `[{"message":"floating IP not found"}]`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipA, "name": "evo-first-running-vm", "ip_address": ipA, "state": "available"})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/floating-ips/"+fipA:
						mu.Lock()
						fipDeletes++
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/interfaces":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if absent {
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"items": []map[string]any{
								{"id": ifA, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "first-running-vm"},
									"security_groups": []any{}, "floating_ip": map[string]any{"id": fipA, "ip_address": ipA}},
							},
							"total": 1,
						})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/security-groups":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			dir := intent.Dir(w.dir)
			if pre := intent.Pending(dir); len(pre) != 0 {
				t.Fatalf("expected no prior open delete receipt, got %+v", pre)
			}
			newMCPReg := func() *tools.Registry {
				reg := tools.New(toolEngine)
				reg.SetStateDir(w.dir)
				if surf == surfMCPAllowProject {
					reg.SetProjectBound()
					reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
				}
				reg.SetCallBudget(1200 * time.Millisecond)
				return reg
			}

			// Step 1: initial delete of running VM (no prior receipt). DELETE returns 202,
			// GET returns 404, but the project VM list still contains the VM.
			switch surf {
			case surfMCPUnrestricted, surfMCPAllowProject:
				reg1 := newMCPReg()
				dTool1, ok := reg1.Lookup("destroy")
				if !ok {
					t.Fatal("destroy tool not found")
				}
				ans1, isErr1 := dTool1.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				var out1 map[string]any
				if json.Unmarshal([]byte(ans1), &out1) != nil {
					t.Fatalf("step 1 invalid JSON: %s", ans1)
				}
				if out1["status"] == "ok" || out1["status"] == "deleted" || out1["status"] == "already_deleted" {
					t.Fatalf("step 1 prematurely returned terminal status (err=%v): %s", isErr1, ans1)
				}
			case surfCLIVMDelete:
				code1, out1, err1 := runDestroyCLI(t, "--json", "--yes", "vm", "delete", vmID)
				if code1 == 0 {
					t.Fatalf("step 1 CLI vm delete prematurely succeeded: out=%s err=%s", out1, err1)
				}
			case surfCLIEvoDestroy:
				code1, out1, err1 := runDestroyCLI(t, "--json", "--yes", "destroy")
				if code1 == 0 {
					t.Fatalf("step 1 CLI destroy prematurely succeeded: out=%s err=%s", out1, err1)
				}
			}

			// Verify: 0 FIP A DELETEs, open receipt kept, no deleted/already_deleted journal line.
			mu.Lock()
			gotVMDels1, gotFIPDels1 := vmDeletes, fipDeletes
			mu.Unlock()
			if gotVMDels1 != 1 || gotFIPDels1 != 0 {
				t.Fatalf("step 1 DELETE counts: vm=%d (want 1) fip=%d (want 0)", gotVMDels1, gotFIPDels1)
			}
			pending1 := intent.Pending(dir)
			if len(pending1) != 1 {
				t.Fatalf("step 1 want 1 open receipt, got %+v", pending1)
			}
			j1, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatalf("step 1 history.ReadAll: %v", err)
			}
			for _, l := range j1.Lines {
				if l.Outcome == history.Deleted || l.Outcome == history.AlreadyDeleted {
					t.Fatalf("step 1 must not record terminal deleted/already_deleted outcome: %+v", j1.Lines)
				}
			}
			if live1 := history.LiveByProject(j1.Lines); len(live1) != 1 || live1[0].IntentID != pending1[0].ID || live1[0].Outcome != history.Unknown {
				t.Fatalf("step 1 history.live = %+v, want 1 unknown for %s", live1, pending1[0].ID)
			}
			sfAfter1, err := state.Read(statePath)
			if err != nil || sfAfter1.ActiveDeployment() == nil {
				t.Fatalf("step 1 must keep local deployment record: sf=%+v err=%v", sfAfter1, err)
			}

			// Step 2: once the project VM list confirms absence with total=0, cleanup completes.
			mu.Lock()
			vmAbsentInList = true
			mu.Unlock()
			newProcess()

			switch surf {
			case surfMCPUnrestricted, surfMCPAllowProject:
				reg2 := newMCPReg()
				dTool2, _ := reg2.Lookup("destroy")
				ans2, isErr2 := dTool2.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				var out2 map[string]any
				if isErr2 || json.Unmarshal([]byte(ans2), &out2) != nil || (out2["status"] != "ok" && out2["status"] != "already_deleted") {
					t.Fatalf("step 2 %s want completed cleanup, got err=%v text=%s", surf, isErr2, ans2)
				}
			case surfCLIVMDelete:
				code2, out2, err2 := runDestroyCLI(t, "--json", "--yes", "vm", "delete", vmID)
				if code2 != 0 {
					t.Fatalf("step 2 CLI vm delete failed after confirmed absence: code=%d out=%s err=%s", code2, out2, err2)
				}
			case surfCLIEvoDestroy:
				code2, out2, err2 := runDestroyCLI(t, "--json", "--yes", "destroy")
				if code2 != 0 {
					t.Fatalf("step 2 CLI destroy failed after confirmed absence: code=%d out=%s err=%s", code2, out2, err2)
				}
			}

			if left := intent.Pending(dir); len(left) != 0 {
				t.Fatalf("step 2 must settle open receipt after confirmed absence, left=%+v", left)
			}
			mu.Lock()
			gotVMDels2, gotFIPDels2 := vmDeletes, fipDeletes
			mu.Unlock()
			if gotVMDels2 != 1 || gotFIPDels2 != 1 {
				t.Fatalf("step 2 DELETE counts: vm=%d (want 1, no repeat VM DELETE) fip=%d (want 1)", gotVMDels2, gotFIPDels2)
			}
			sfAfter2, err := state.Read(statePath)
			if err != nil || sfAfter2.ActiveDeployment() != nil {
				t.Fatalf("step 2 must clear deployment record after confirmed absence: sf=%+v err=%v", sfAfter2, err)
			}
			j2, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatalf("step 2 history.ReadAll: %v", err)
			}
			if live2 := history.LiveByProject(j2.Lines); len(live2) != 0 {
				t.Fatalf("step 2 must resolve live journal after confirmed absence, got %+v", live2)
			}
			if surf == surfMCPAllowProject {
				// H9: subsequent repeat after cleanup completes AND unknown/foreign VM IDs return NOT_FOUND.
				for _, probeID := range []string{vmID, "00000019-9999-4111-8111-000000000999"} {
					newProcess()
					reg3 := newMCPReg()
					dTool3, _ := reg3.Lookup("destroy")
					ans3, isErr3 := dTool3.Handler(context.Background(), map[string]any{"vm_id": probeID, "confirmed": true})
					var out3 map[string]any
					if !isErr3 || json.Unmarshal([]byte(ans3), &out3) != nil || out3["reason"] != "NOT_FOUND" {
						t.Fatalf("H9 probe %s under --allow-project want NOT_FOUND, got err=%v text=%s", probeID, isErr3, ans3)
					}
				}
				mu.Lock()
				gotVMDels3, gotFIPDels3 := vmDeletes, fipDeletes
				mu.Unlock()
				if gotVMDels3 != 1 || gotFIPDels3 != 1 {
					t.Fatalf("H9 probes must send 0 extra mutations: vm=%d fip=%d", gotVMDels3, gotFIPDels3)
				}
			}
		})
	}
}

// When an open destroy receipt exists and evo destroy receives GET 404 followed
// by an incomplete or failing project VM list (missing total or page-2 error),
// checkedRecord must fail closed: the original open receipt file SHA-256 and
// live unknown journal entry stay untouched, no FIP DELETE is sent, and no
// terminal deleted/already_deleted outcome is recorded.
func TestDestroy_CheckedRecordUnknownList_PreservesOpenReceiptAndSkipsFIPRelease(t *testing.T) {
	const (
		vmID    = "00000019-bbbb-4111-8111-000000000701"
		otherID = "00000019-bbbb-4111-8111-000000000702"
		fipA    = "00000021-1111-4111-8111-000000000721"
		ifA     = "00000022-1111-4111-8111-000000000721"
		ipA     = "192.0.2.71"
	)

	listModes := []struct {
		name        string
		page1       string
		page2       string
		page2Status int
	}{
		{
			name:  "bare_empty_array",
			page1: `[]`,
		},
		{
			name:  "bare_non_empty_array",
			page1: `[{"id":"` + otherID + `","name":"other","state":"running"}]`,
		},
		{
			name:  "empty_items_without_total",
			page1: `{"items":[]}`,
		},
		{
			name:  "short_page_without_total",
			page1: `{"items":[{"id":"` + otherID + `","name":"other","state":"running"}]}`,
		},
		{
			name:        "page2_http_400",
			page1:       `{"items":[{"id":"` + otherID + `","name":"other","state":"running"}],"total":2,"offset":0}`,
			page2:       `{"message":"bad page 2"}`,
			page2Status: http.StatusBadRequest,
		},
		{
			name:        "page2_http_500",
			page1:       `{"items":[{"id":"` + otherID + `","name":"other","state":"running"}],"total":2,"offset":0}`,
			page2:       `{"message":"server error"}`,
			page2Status: http.StatusInternalServerError,
		},
	}

	for _, lm := range listModes {
		runDestroyPollCase(t, lm.name, func(t *testing.T) {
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
				e.Timings.DestroyPollInterval = 15 * time.Millisecond
				e.Timings.DestroyPollTimeout = 80 * time.Millisecond
				e.Timings.FIPRetryInterval = 5 * time.Millisecond
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			statePath := state.DefaultPath(w.dir)
			sf := &state.File{
				Deployments: []state.DeploymentRecord{{
					ID:              "dep-checked-unknown",
					VMID:            vmID,
					VMName:          "checked-unknown-vm",
					VMIP:            ipA,
					FloatingIPID:    fipA,
					FloatingIPOwned: true,
					ProjectID:       pvProject,
					Status:          "active",
					CreatedAt:       time.Now(),
				}},
			}
			if err := state.Write(statePath, sf); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			step := 1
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
					curStep := step
					fipGone := fipDeletes > 0
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						switch curStep {
						case 1:
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"items": []map[string]any{{
									"id": vmID, "name": "checked-unknown-vm", "state": "running",
									"floating_ip":       ipA,
									"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
									"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
									"interfaces": []any{
										map[string]any{
											"id": ifA, "name": "eth0", "type": "regular",
											"ip_address": "10.0.0.71", "primary": true, "state": "created",
											"floating_ip": map[string]any{"id": fipA, "name": "evo-checked-unknown-vm", "ip_address": ipA, "state": "in_use"},
										},
									},
								}},
								"total": 1,
							})
						case 2:
							offset := r.URL.Query().Get("offset")
							if offset == "" || offset == "0" {
								_, _ = io.WriteString(rec, lm.page1)
							} else {
								if lm.page2Status != 0 {
									rec.WriteHeader(lm.page2Status)
								}
								_, _ = io.WriteString(rec, lm.page2)
							}
						default:
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						}
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if curStep == 1 {
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"id": vmID, "name": "checked-unknown-vm", "state": "deleting",
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
							})
							return rec.Result(), nil
						}
						rec.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(rec, `{"message":"not found"}`)
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
						mu.Lock()
						vmDeletes++
						mu.Unlock()
						rec := httptest.NewRecorder()
						if curStep >= 3 {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"message":"not found"}`)
							return rec.Result(), nil
						}
						rec.WriteHeader(http.StatusAccepted)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if fipGone {
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"items": []map[string]any{{"id": fipA, "name": "evo-checked-unknown-vm", "ip_address": ipA, "state": "available"}},
							"total": 1,
						})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if fipGone {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `[{"message":"floating IP not found"}]`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipA, "name": "evo-checked-unknown-vm", "ip_address": ipA, "state": "available"})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/floating-ips/"+fipA:
						mu.Lock()
						fipDeletes++
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && (p == "/api/v1/interfaces" || p == "/api/v1/security-groups"):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			// Step 1: initial evo destroy times out while VM is deleting -> leaves 1 open receipt.
			code1, out1, err1 := runDestroyCLI(t, "--json", "--yes", "destroy")
			if code1 == 0 {
				t.Fatalf("step 1 expected non-zero unconfirmed exit, got 0: out=%s err=%s", out1, err1)
			}
			dir := intent.Dir(w.dir)
			pending1 := intent.Pending(dir)
			if len(pending1) != 1 {
				t.Fatalf("step 1 want 1 open receipt, got %+v", pending1)
			}
			origID := pending1[0].ID
			origPath := filepath.Join(dir, origID+".json")
			origRaw1, err := os.ReadFile(origPath)
			if err != nil {
				t.Fatal(err)
			}
			origSHA1 := sha256.Sum256(origRaw1)

			// Step 2: retry evo destroy when GET returns 404 and the project VM list is unknown.
			mu.Lock()
			step = 2
			mu.Unlock()
			newProcess()

			code2, out2, err2 := runDestroyCLI(t, "--json", "--yes", "destroy")
			if code2 == 0 {
				t.Fatalf("step 2 must fail closed on unknown VM list after GET 404, got 0: out=%s err=%s", out2, err2)
			}

			pending2 := intent.Pending(dir)
			if len(pending2) != 1 || pending2[0].ID != origID {
				t.Fatalf("step 2 altered open receipts: want [%s], got %+v", origID, pending2)
			}
			origRaw2, err := os.ReadFile(origPath)
			if err != nil {
				t.Fatal(err)
			}
			if sha256.Sum256(origRaw2) != origSHA1 {
				t.Fatalf("step 2 modified original receipt SHA-256 on disk")
			}
			j2, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatalf("step 2 history.ReadAll: %v", err)
			}
			if len(j2.Lines) != 1 || j2.Lines[0].IntentID != origID || j2.Lines[0].Outcome != history.Unknown {
				t.Fatalf("step 2 history.lines = %+v, want [unknown] for %s", j2.Lines, origID)
			}
			mu.Lock()
			gotVMDels2, gotFIPDels2 := vmDeletes, fipDeletes
			mu.Unlock()
			if gotVMDels2 != 1 || gotFIPDels2 != 0 {
				t.Fatalf("step 2 DELETE counts: vm=%d (want 1) fip=%d (want 0)", gotVMDels2, gotFIPDels2)
			}

			// Step 3: once list returns {"items":[],"total":0}, retry completes cleanup cleanly.
			mu.Lock()
			step = 3
			mu.Unlock()
			newProcess()

			code3, out3, err3 := runDestroyCLI(t, "--json", "--yes", "destroy")
			if code3 != 0 {
				t.Fatalf("step 3 expected cleanup success after total=0, got code=%d out=%s err=%s", code3, out3, err3)
			}
			if left := intent.Pending(dir); len(left) != 0 {
				t.Fatalf("step 3 must settle open receipt, left=%+v", left)
			}
			mu.Lock()
			gotVMDels3, gotFIPDels3 := vmDeletes, fipDeletes
			mu.Unlock()
			if gotVMDels3 != 1 || gotFIPDels3 != 1 {
				t.Fatalf("step 3 DELETE counts: vm=%d (want 1 total) fip=%d (want 1)", gotVMDels3, gotFIPDels3)
			}
		})
	}
}

// On every surface (MCP unrestricted, MCP --allow-project, CLI vm delete, CLI
// destroy), retrying after an open destroy receipt when the project VM list is
// incomplete (missing total, short page without total, bare JSON array, or
// page-2 error) must fail closed: original receipt SHA-256 unchanged, 0
// terminal journal entries, 0 floating IP DELETEs, and no repeat VM DELETE.
// Once the list returns {"items":[],"total":0}, retry releases FIP A cleanly
// without touching user FIP B or repeating DELETE VM.
func TestDestroy_IncompleteListOnRetry_PreservesReceiptAndSkipsFIP_FourSurfaces(t *testing.T) {
	const (
		vmID    = "00000019-cccc-4111-8111-000000000801"
		otherID = "00000019-cccc-4111-8111-000000000802"
		fipA    = "00000021-1111-4111-8111-000000000821"
		fipB    = "00000022-1111-4111-8111-000000000822"
		ifA     = "00000031-1111-4111-8111-000000000821"
		ifB     = "00000032-1111-4111-8111-000000000822"
		ipA     = "192.0.2.81"
		ipB     = "192.0.2.82"
	)

	type surfaceKind string
	const (
		surfMCPUnrestricted surfaceKind = "mcp_unrestricted"
		surfMCPAllowProject surfaceKind = "mcp_allow_project"
		surfCLIVMDelete     surfaceKind = "cli_vm_delete"
		surfCLIEvoDestroy   surfaceKind = "cli_evo_destroy"
	)

	listModes := []struct {
		name        string
		page1       string
		page2       string
		page2Status int
	}{
		{
			name:  "empty_items_without_total",
			page1: `{"items":[]}`,
		},
		{
			name:  "short_page_without_total",
			page1: `{"items":[{"id":"` + otherID + `","name":"other","state":"running"}]}`,
		},
		{
			name:  "bare_empty_array",
			page1: `[]`,
		},
		{
			name:        "page2_http_400",
			page1:       `{"items":[{"id":"` + otherID + `","name":"other","state":"running"}],"total":2,"offset":0}`,
			page2:       `{"message":"bad page 2"}`,
			page2Status: http.StatusBadRequest,
		},
	}

	for _, surf := range []surfaceKind{surfMCPUnrestricted, surfMCPAllowProject, surfCLIVMDelete, surfCLIEvoDestroy} {
		for _, lm := range listModes {
			runDestroyPollCase(t, string(surf)+"/"+lm.name, func(t *testing.T) {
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
					e.Timings.DestroyPollInterval = 15 * time.Millisecond
					e.Timings.FIPRetryInterval = 5 * time.Millisecond
					if surf == surfCLIVMDelete || surf == surfCLIEvoDestroy {
						e.Timings.DestroyPollTimeout = 80 * time.Millisecond
					} else {
						e.Timings.DestroyPollTimeout = 5 * time.Second
					}
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prevEngine })

				statePath := state.DefaultPath(w.dir)
				sf := &state.File{
					Deployments: []state.DeploymentRecord{{
						ID:              "dep-incomplete-retry",
						VMID:            vmID,
						VMName:          "incomplete-retry-vm",
						VMIP:            ipA,
						FloatingIPID:    fipA,
						FloatingIPOwned: true,
						ProjectID:       pvProject,
						Status:          "active",
						CreatedAt:       time.Now(),
					}},
				}
				if err := state.Write(statePath, sf); err != nil {
					t.Fatal(err)
				}

				var mu sync.Mutex
				step := 1
				vmDeletes, polls := 0, 0
				fipADeletes := 0
				fipBDeletes := 0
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
						curStep := step
						aGone := fipADeletes > 0
						mu.Unlock()
						switch {
						case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							switch curStep {
							case 1:
								_ = json.NewEncoder(rec).Encode(map[string]any{
									"items": []map[string]any{{
										"id": vmID, "name": "incomplete-retry-vm", "state": "running",
										"floating_ip":       ipA,
										"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
										"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
										"interfaces": []any{
											map[string]any{
												"id": ifA, "name": "eth0", "type": "regular",
												"ip_address": "10.0.0.81", "primary": true, "state": "created",
												"floating_ip": map[string]any{"id": fipA, "name": "evo-incomplete-retry-vm", "ip_address": ipA, "state": "in_use"},
											},
											map[string]any{
												"id": ifB, "name": "eth1", "type": "regular",
												"ip_address": "10.0.0.82", "primary": false, "state": "created",
												"floating_ip": map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "in_use"},
											},
										},
									}},
									"total": 1,
								})
							case 2:
								offset := r.URL.Query().Get("offset")
								if offset == "" || offset == "0" {
									_, _ = io.WriteString(rec, lm.page1)
								} else {
									if lm.page2Status != 0 {
										rec.WriteHeader(lm.page2Status)
									}
									_, _ = io.WriteString(rec, lm.page2)
								}
							default:
								_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							}
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
							mu.Lock()
							if curStep == 1 && vmDeletes > 0 {
								polls++
							}
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							if curStep == 1 {
								_ = json.NewEncoder(rec).Encode(map[string]any{
									"id": vmID, "name": "incomplete-retry-vm", "state": "deleting",
									"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								})
								return rec.Result(), nil
							}
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"message":"not found"}`)
							return rec.Result(), nil
						case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
							mu.Lock()
							vmDeletes++
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusAccepted)
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							var items []map[string]any
							if !aGone {
								rowA := map[string]any{"id": fipA, "name": "evo-incomplete-retry-vm", "ip_address": ipA, "state": "available"}
								if curStep == 1 {
									rowA["state"] = "in_use"
									rowA["vm"] = map[string]any{"id": vmID, "name": "incomplete-retry-vm"}
									rowA["interface"] = map[string]any{"id": ifA, "name": "eth0"}
								}
								items = append(items, rowA)
							}
							rowB := map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "available"}
							if curStep == 1 {
								rowB["state"] = "in_use"
								rowB["vm"] = map[string]any{"id": vmID, "name": "incomplete-retry-vm"}
								rowB["interface"] = map[string]any{"id": ifB, "name": "eth1"}
							}
							items = append(items, rowB)
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							if aGone {
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `[{"message":"floating IP not found"}]`)
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipA, "name": "evo-incomplete-retry-vm", "ip_address": ipA, "state": "available"})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipB:
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "available"})
							return rec.Result(), nil
						case r.Method == http.MethodDelete && p == "/api/v1/floating-ips/"+fipA:
							mu.Lock()
							fipADeletes++
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusNoContent)
							return rec.Result(), nil
						case r.Method == http.MethodDelete && p == "/api/v1/floating-ips/"+fipB:
							mu.Lock()
							fipBDeletes++
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusNoContent)
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/interfaces":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							if curStep == 1 {
								_ = json.NewEncoder(rec).Encode(map[string]any{
									"items": []map[string]any{
										{"id": ifA, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "incomplete-retry-vm"}, "security_groups": []any{}, "floating_ip": map[string]any{"id": fipA, "ip_address": ipA}},
										{"id": ifB, "name": "eth1", "vm": map[string]any{"id": vmID, "name": "incomplete-retry-vm"}, "security_groups": []any{}, "floating_ip": map[string]any{"id": fipB, "ip_address": ipB}},
									},
									"total": 2,
								})
								return rec.Result(), nil
							}
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/security-groups":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				newMCPReg := func() *tools.Registry {
					reg := tools.New(toolEngine)
					reg.SetStateDir(w.dir)
					if surf == surfMCPAllowProject {
						reg.SetProjectBound()
						reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
					}
					reg.SetCallBudget(500 * time.Millisecond)
					return reg
				}
				runStep := func() (ok bool, text string) {
					switch surf {
					case surfMCPUnrestricted, surfMCPAllowProject:
						reg := newMCPReg()
						dTool, _ := reg.Lookup("destroy")
						ans, isErr := dTool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
						return !isErr, ans
					case surfCLIVMDelete:
						code, out, errOut := runDestroyCLI(t, "--json", "--yes", "vm", "delete", vmID)
						return code == 0, out + errOut
					case surfCLIEvoDestroy:
						code, out, errOut := runDestroyCLI(t, "--json", "--yes", "destroy")
						return code == 0, out + errOut
					}
					return false, ""
				}

				// Step 1: initial delete times out / hits budget while VM is deleting -> leaves 1 open receipt.
				ok1, text1 := runStep()
				mu.Lock()
				gotPolls := polls
				mu.Unlock()
				if gotPolls == 0 {
					t.Fatalf("step 1 never polled the VM after DELETE: %s", text1)
				}
				if surf == surfMCPUnrestricted || surf == surfMCPAllowProject {
					if !ok1 || parseObject(text1)["status"] != "deleting" {
						t.Fatalf("step 1 want deleting at the MCP deadline: %s", text1)
					}
				} else if failure, found := errorEnvelope(text1); ok1 || !found || failure.Code != 5 || failure.Reason != "API_ERROR" {
					t.Fatalf("step 1 want unconfirmed deletion (API_ERROR/5): %s", text1)
				}
				dir := intent.Dir(w.dir)
				pending1 := intent.Pending(dir)
				if len(pending1) != 1 {
					t.Fatalf("step 1 want 1 open receipt, got %+v", pending1)
				}
				origID := pending1[0].ID
				origPath := filepath.Join(dir, origID+".json")
				origRaw1, err := os.ReadFile(origPath)
				if err != nil {
					t.Fatal(err)
				}
				origSHA1 := sha256.Sum256(origRaw1)

				// Step 2: retry when VM list is incomplete / missing total / bare array / page-2 error.
				mu.Lock()
				step = 2
				mu.Unlock()
				newProcess()

				ok2, text2 := runStep()
				if ok2 {
					t.Fatalf("step 2 must fail closed on incomplete list (%s), got success: %s", lm.name, text2)
				}
				pending2 := intent.Pending(dir)
				if len(pending2) != 1 || pending2[0].ID != origID {
					t.Fatalf("step 2 altered open receipts: want [%s], got %+v", origID, pending2)
				}
				origRaw2, err := os.ReadFile(origPath)
				if err != nil {
					t.Fatal(err)
				}
				if sha256.Sum256(origRaw2) != origSHA1 {
					t.Fatalf("step 2 modified original receipt SHA-256 on disk")
				}
				j2, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil {
					t.Fatalf("step 2 history.ReadAll: %v", err)
				}
				for _, l := range j2.Lines {
					if l.Outcome == history.Deleted || l.Outcome == history.AlreadyDeleted {
						t.Fatalf("step 2 must not record terminal outcome on incomplete list: %+v", j2.Lines)
					}
				}
				mu.Lock()
				gotVMDels2, gotFIPADels2, gotFIPBDels2 := vmDeletes, fipADeletes, fipBDeletes
				mu.Unlock()
				if gotVMDels2 != 1 || gotFIPADels2 != 0 || gotFIPBDels2 != 0 {
					t.Fatalf("step 2 DELETE counts: vm=%d (want 1) fipA=%d (want 0) fipB=%d (want 0)", gotVMDels2, gotFIPADels2, gotFIPBDels2)
				}

				// Step 3: once list returns {"items":[],"total":0}, retry releases FIP A,
				// never touches user FIP B, does not resend DELETE VM, and retires state.json.
				mu.Lock()
				step = 3
				mu.Unlock()
				newProcess()

				ok3, text3 := runStep()
				if !ok3 {
					t.Fatalf("step 3 expected cleanup success after total=0, got: %s", text3)
				}
				mu.Lock()
				gotVMDels3, gotFIPADels3, gotFIPBDels3 := vmDeletes, fipADeletes, fipBDeletes
				mu.Unlock()
				if gotVMDels3 != 1 || gotFIPADels3 != 1 || gotFIPBDels3 != 0 {
					t.Fatalf("step 3 DELETE counts: vm=%d (want 1 total) fipA=%d (want 1) fipB=%d (want 0)", gotVMDels3, gotFIPADels3, gotFIPBDels3)
				}
				sfAfter3, err := state.Read(statePath)
				if err != nil || sfAfter3.ActiveDeployment() != nil {
					t.Fatalf("step 3 must retire deployment record: sf=%+v err=%v", sfAfter3, err)
				}
				j3, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil {
					t.Fatalf("step 3 history.ReadAll: %v", err)
				}
				if live3 := history.LiveByProject(j3.Lines); len(live3) != 0 {
					t.Fatalf("step 3 expected history.live == [], got %+v", live3)
				}
			})
		}
	}
}

// First delete of an active VM where DELETE VM returns 404 while the project VM
// list still contains the VM (active -> GET 404 -> LIST running -> DELETE 404 ->
// LIST running) must NOT treat DELETE 404 as confirmed absence or release FIP A
// on any surface; once the list returns {"items":[],"total":0}, retry releases
// FIP A cleanly with 1 DELETE VM total and 0 DELETE FIP B.
func TestDestroy_ActiveVMDelete404StillListed_FourSurfaces(t *testing.T) {
	const (
		vmID = "00000019-dddd-4111-8111-000000000901"
		fipA = "00000021-1111-4111-8111-000000000921"
		fipB = "00000022-1111-4111-8111-000000000922"
		ifA  = "00000031-1111-4111-8111-000000000921"
		ifB  = "00000032-1111-4111-8111-000000000922"
		ipA  = "192.0.2.91"
		ipB  = "192.0.2.92"
	)

	type surfaceKind string
	const (
		surfMCPUnrestricted surfaceKind = "mcp_unrestricted"
		surfMCPAllowProject surfaceKind = "mcp_allow_project"
		surfCLIVMDelete     surfaceKind = "cli_vm_delete"
		surfCLIEvoDestroy   surfaceKind = "cli_evo_destroy"
	)

	for _, surf := range []surfaceKind{surfMCPUnrestricted, surfMCPAllowProject, surfCLIVMDelete, surfCLIEvoDestroy} {
		runDestroyPollCase(t, string(surf), func(t *testing.T) {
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
				e.Timings.DestroyPollInterval = 15 * time.Millisecond
				e.Timings.FIPRetryInterval = 5 * time.Millisecond
				if surf == surfCLIVMDelete || surf == surfCLIEvoDestroy {
					e.Timings.DestroyPollTimeout = 80 * time.Millisecond
				} else {
					e.Timings.DestroyPollTimeout = 5 * time.Second
				}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			statePath := state.DefaultPath(w.dir)
			sf := &state.File{
				Deployments: []state.DeploymentRecord{{
					ID:              "dep-delete-404-listed",
					VMID:            vmID,
					VMName:          "delete-404-vm",
					VMIP:            ipA,
					FloatingIPID:    fipA,
					FloatingIPOwned: true,
					ProjectID:       pvProject,
					Status:          "active",
					CreatedAt:       time.Now(),
				}},
			}
			if err := state.Write(statePath, sf); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			vmAbsentInList := false
			vmDeletes := 0
			fipADeletes := 0
			fipBDeletes := 0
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
					absent := vmAbsentInList
					aGone := fipADeletes > 0
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if absent {
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"items": []map[string]any{{
								"id": vmID, "name": "delete-404-vm", "state": "running",
								"floating_ip":       ipA,
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
								"interfaces": []any{
									map[string]any{
										"id": ifA, "name": "eth0", "type": "regular",
										"ip_address": "10.0.0.91", "primary": true, "state": "created",
										"floating_ip": map[string]any{"id": fipA, "name": "evo-delete-404-vm", "ip_address": ipA, "state": "in_use"},
									},
									map[string]any{
										"id": ifB, "name": "eth1", "type": "regular",
										"ip_address": "10.0.0.92", "primary": false, "state": "created",
										"floating_ip": map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "in_use"},
									},
								},
							}},
							"total": 1,
						})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						rec.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(rec, `{"message":"not found"}`)
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
						mu.Lock()
						vmDeletes++
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						rec.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(rec, `{"message":"not found"}`)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						var items []map[string]any
						if !aGone {
							rowA := map[string]any{"id": fipA, "name": "evo-delete-404-vm", "ip_address": ipA, "state": "available"}
							if !absent {
								rowA["state"] = "in_use"
								rowA["vm"] = map[string]any{"id": vmID, "name": "delete-404-vm"}
								rowA["interface"] = map[string]any{"id": ifA, "name": "eth0"}
							}
							items = append(items, rowA)
						}
						rowB := map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "available"}
						if !absent {
							rowB["state"] = "in_use"
							rowB["vm"] = map[string]any{"id": vmID, "name": "delete-404-vm"}
							rowB["interface"] = map[string]any{"id": ifB, "name": "eth1"}
						}
						items = append(items, rowB)
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if aGone {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `[{"message":"floating IP not found"}]`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipA, "name": "evo-delete-404-vm", "ip_address": ipA, "state": "available"})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipB:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "available"})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/floating-ips/"+fipA:
						mu.Lock()
						fipADeletes++
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/floating-ips/"+fipB:
						mu.Lock()
						fipBDeletes++
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/interfaces":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if absent {
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"items": []map[string]any{
								{"id": ifA, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "delete-404-vm"}, "security_groups": []any{}, "floating_ip": map[string]any{"id": fipA, "ip_address": ipA}},
								{"id": ifB, "name": "eth1", "vm": map[string]any{"id": vmID, "name": "delete-404-vm"}, "security_groups": []any{}, "floating_ip": map[string]any{"id": fipB, "ip_address": ipB}},
							},
							"total": 2,
						})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/security-groups":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			newMCPReg := func() *tools.Registry {
				reg := tools.New(toolEngine)
				reg.SetStateDir(w.dir)
				if surf == surfMCPAllowProject {
					reg.SetProjectBound()
					reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
				}
				reg.SetCallBudget(500 * time.Millisecond)
				return reg
			}

			// Step 1: active -> GET 404 -> LIST running -> DELETE 404 -> LIST running.
			switch surf {
			case surfMCPUnrestricted, surfMCPAllowProject:
				reg1 := newMCPReg()
				dTool1, _ := reg1.Lookup("destroy")
				ans1, isErr1 := dTool1.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				var out1 map[string]any
				if json.Unmarshal([]byte(ans1), &out1) != nil {
					t.Fatalf("step 1 invalid JSON: %s", ans1)
				}
				if out1["status"] == "ok" || out1["status"] == "deleted" || out1["status"] == "already_deleted" {
					t.Fatalf("step 1 prematurely returned terminal status on contradictory DELETE 404 (err=%v): %s", isErr1, ans1)
				}
				if !strings.Contains(ans1, "404") || strings.Contains(ans1, "accepted deletion") {
					t.Fatalf("step 1 contradictory DELETE 404 must report 404 contradiction rather than accepted deletion: %s", ans1)
				}
			case surfCLIVMDelete:
				code1, out1, err1 := runDestroyCLI(t, "--json", "--yes", "vm", "delete", vmID)
				if code1 == 0 {
					t.Fatalf("step 1 CLI vm delete prematurely succeeded on contradictory DELETE 404: out=%s err=%s", out1, err1)
				}
				combined1 := out1 + "\n" + err1
				if !strings.Contains(combined1, "404") || strings.Contains(combined1, "accepted deletion") || strings.Contains(combined1, "accepted the deletion") {
					t.Fatalf("step 1 CLI vm delete contradictory DELETE 404 must report 404 contradiction: out=%s err=%s", out1, err1)
				}
			case surfCLIEvoDestroy:
				code1, out1, err1 := runDestroyCLI(t, "--json", "--yes", "destroy")
				if code1 == 0 {
					t.Fatalf("step 1 CLI destroy prematurely succeeded on contradictory DELETE 404: out=%s err=%s", out1, err1)
				}
				combined1 := out1 + "\n" + err1
				if !strings.Contains(combined1, "404") || strings.Contains(combined1, "accepted deletion") || strings.Contains(combined1, "accepted the deletion") {
					t.Fatalf("step 1 CLI destroy contradictory DELETE 404 must report 404 contradiction: out=%s err=%s", out1, err1)
				}
			}

			dir := intent.Dir(w.dir)
			mu.Lock()
			gotVMDels1, gotFIPADels1, gotFIPBDels1 := vmDeletes, fipADeletes, fipBDeletes
			mu.Unlock()
			if gotVMDels1 != 1 || gotFIPADels1 != 0 || gotFIPBDels1 != 0 {
				t.Fatalf("step 1 DELETE counts: vm=%d (want 1) fipA=%d (want 0) fipB=%d (want 0)", gotVMDels1, gotFIPADels1, gotFIPBDels1)
			}
			pending1 := intent.Pending(dir)
			if len(pending1) != 1 {
				t.Fatalf("step 1 want 1 open receipt, got %+v", pending1)
			}
			sfAfter1, err := state.Read(statePath)
			if err != nil || sfAfter1.ActiveDeployment() == nil {
				t.Fatalf("step 1 must preserve deployment record: sf=%+v err=%v", sfAfter1, err)
			}
			j1, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatalf("step 1 history.ReadAll: %v", err)
			}
			for _, l := range j1.Lines {
				if l.Outcome == history.Deleted || l.Outcome == history.AlreadyDeleted {
					t.Fatalf("step 1 must not write terminal outcome on contradictory DELETE 404: %+v", j1.Lines)
				}
			}

			// Step 2: once list returns {"items":[],"total":0}, retry releases FIP A
			// without touching FIP B or sending a second DELETE VM.
			mu.Lock()
			vmAbsentInList = true
			mu.Unlock()
			newProcess()

			switch surf {
			case surfMCPUnrestricted, surfMCPAllowProject:
				reg2 := newMCPReg()
				dTool2, _ := reg2.Lookup("destroy")
				ans2, isErr2 := dTool2.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				var out2 map[string]any
				if isErr2 || json.Unmarshal([]byte(ans2), &out2) != nil || (out2["status"] != "ok" && out2["status"] != "already_deleted") {
					t.Fatalf("step 2 %s want completed cleanup after total=0, got err=%v text=%s", surf, isErr2, ans2)
				}
			case surfCLIVMDelete:
				code2, out2, err2 := runDestroyCLI(t, "--json", "--yes", "vm", "delete", vmID)
				if code2 != 0 {
					t.Fatalf("step 2 CLI vm delete failed after total=0: code=%d out=%s err=%s", code2, out2, err2)
				}
			case surfCLIEvoDestroy:
				code2, out2, err2 := runDestroyCLI(t, "--json", "--yes", "destroy")
				if code2 != 0 {
					t.Fatalf("step 2 CLI destroy failed after total=0: code=%d out=%s err=%s", code2, out2, err2)
				}
			}

			mu.Lock()
			gotVMDels2, gotFIPADels2, gotFIPBDels2 := vmDeletes, fipADeletes, fipBDeletes
			mu.Unlock()
			if gotVMDels2 != 1 || gotFIPADels2 != 1 || gotFIPBDels2 != 0 {
				t.Fatalf("step 2 DELETE counts: vm=%d (want 1 total) fipA=%d (want 1) fipB=%d (want 0)", gotVMDels2, gotFIPADels2, gotFIPBDels2)
			}
			sfAfter2, err := state.Read(statePath)
			if err != nil || sfAfter2.ActiveDeployment() != nil {
				t.Fatalf("step 2 must retire deployment record: sf=%+v err=%v", sfAfter2, err)
			}
			j2, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatalf("step 2 history.ReadAll: %v", err)
			}
			if live2 := history.LiveByProject(j2.Lines); len(live2) != 0 {
				t.Fatalf("step 2 expected history.live == [], got %+v", live2)
			}
			pending2 := intent.Pending(dir)
			if len(pending2) != 1 || !pending2[0].FloatingIPRetained || !slices.Equal(pending2[0].RetainedFloatingIPIDs, []string{fipB}) {
				t.Fatalf("step 2 must keep only user FIP B %s in receipt, got %+v", fipB, pending2)
			}
		})
	}
}

// Under project-bound MCP (--allow-project P), a temporary HTTP 400 or 500 error
// from ListFloatingIPs after VM absence is confirmed (total=0, GET 404) must
// preserve the original Held destroy receipt (including when only FIP A is
// tracked without user FIP B) so a subsequent retry after ListFloatingIPs
// recovers releases FIP A, retires state.json, records exact AlreadyDeleted,
// preserves any earlier cut deploy create receipt, and closes the Held receipt.
func TestDestroy_MCPAllowProject_HeldSurvivesTransientFIPListError_OnlyAAndAB(t *testing.T) {
	const (
		vmID = "00000019-1111-4111-8111-000000000601"
		ifA  = "00000031-1111-4111-8111-000000000601"
		ifB  = "00000032-1111-4111-8111-000000000601"
		fipA = "00000021-1111-4111-8111-000000000601"
		fipB = "00000022-1111-4111-8111-000000000601"
		ipA  = "192.0.2.201"
		ipB  = "192.0.2.202"
	)

	fipSets := []struct {
		name string
		hasB bool
	}{
		{name: "only_fip_A", hasB: false},
		{name: "fip_A_and_user_B", hasB: true},
	}
	fipErrStatuses := []struct {
		name   string
		status int
	}{
		{name: "fip_list_http_400", status: http.StatusBadRequest},
		{name: "fip_list_http_500", status: http.StatusInternalServerError},
	}

	for _, fs := range fipSets {
		for _, es := range fipErrStatuses {
			runDestroyPollCase(t, fs.name+"/"+es.name, func(t *testing.T) {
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
					e.Timings.DestroyPollInterval = 10 * time.Millisecond
					e.Timings.DestroyPollTimeout = 5 * time.Second
					e.Timings.FIPRetryInterval = time.Millisecond
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prevEngine })

				statePath := state.DefaultPath(w.dir)
				sf := &state.File{
					Deployments: []state.DeploymentRecord{{
						ID:              "dep-fip-list-err",
						VMID:            vmID,
						VMName:          "fip-err-vm",
						VMIP:            ipA,
						FloatingIPID:    fipA,
						FloatingIPOwned: true,
						ProjectID:       pvProject,
						Status:          "active",
						CreatedAt:       time.Now(),
					}},
				}
				if err := state.Write(statePath, sf); err != nil {
					t.Fatal(err)
				}

				// Seed an earlier cut deploy receipt for this VM to verify that
				// AlreadyDeleted continuation preserves it rather than closing it.
				dir := intent.Dir(w.dir)
				engSeed, err := toolEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				cutCreate, err := intent.Open(dir, intent.Intent{
					Tool:           "deploy",
					Name:           "fip-err-vm",
					Target:         "vm_id=" + vmID,
					AcceptedID:     vmID,
					ProjectID:      pvProject,
					Key:            engSeed.Maker(),
					KeyFingerprint: intent.KeyFingerprint(engSeed.Config.KeyID),
					PID:            999999,
					StartedAt:      time.Now().Add(-5 * time.Minute),
					Sent:           true,
					Ended:          true,
				})
				if err != nil {
					t.Fatal(err)
				}

				var mu sync.Mutex
				vmState := "running"
				fipListErrCode := 0
				vmDeletes := 0
				fipADeletes := 0
				fipBDeletes := 0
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
						st := vmState
						listErr := fipListErrCode
						mu.Unlock()
						switch {
						case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							items := []map[string]any{}
							if st != "gone" {
								ifaces := []any{map[string]any{
									"id": ifA, "name": "eth0", "type": "regular",
									"ip_address": "10.0.0.101", "primary": true, "state": "created",
									"floating_ip": map[string]any{"id": fipA, "name": "evo-fip-err-vm", "ip_address": ipA, "state": "in_use"},
								}}
								if fs.hasB {
									ifaces = append(ifaces, map[string]any{
										"id": ifB, "name": "eth1", "type": "regular",
										"ip_address": "10.0.0.102", "primary": false, "state": "created",
										"floating_ip": map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "in_use"},
									})
								}
								items = append(items, map[string]any{
									"id": vmID, "name": "fip-err-vm", "state": st,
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
							if st == "gone" {
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `{"message":"vm not found"}`)
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"id": vmID, "name": "fip-err-vm", "state": st,
								"floating_ip": ipA,
							})
							return rec.Result(), nil
						case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
							mu.Lock()
							vmDeletes++
							vmState = "deleting"
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusAccepted)
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							if listErr != 0 {
								rec.WriteHeader(listErr)
								_, _ = io.WriteString(rec, `{"message":"transient floating IP list error"}`)
								return rec.Result(), nil
							}
							var fips []map[string]any
							mu.Lock()
							aDeleted := fipADeletes > 0
							mu.Unlock()
							if !aDeleted {
								rowA := map[string]any{"id": fipA, "name": "evo-fip-err-vm", "ip_address": ipA, "state": "available"}
								if st != "gone" {
									rowA["state"] = "in_use"
									rowA["vm"] = map[string]any{"id": vmID, "name": "fip-err-vm"}
									rowA["interface"] = map[string]any{"id": ifA, "name": "eth0"}
								}
								fips = append(fips, rowA)
							}
							if fs.hasB {
								rowB := map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "available"}
								if st != "gone" {
									rowB["state"] = "in_use"
									rowB["vm"] = map[string]any{"id": vmID, "name": "fip-err-vm"}
									rowB["interface"] = map[string]any{"id": ifB, "name": "eth1"}
								}
								fips = append(fips, rowB)
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": fips, "total": len(fips)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							mu.Lock()
							aDeleted := fipADeletes > 0
							mu.Unlock()
							if aDeleted {
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `[{"message":"floating IP not found"}]`)
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipA, "name": "evo-fip-err-vm", "ip_address": ipA, "state": "available"})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipB:
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_ = json.NewEncoder(rec).Encode(map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "available"})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/interfaces":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							var items []map[string]any
							if st != "gone" {
								items = append(items, map[string]any{
									"id": ifA, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "fip-err-vm"},
									"security_groups": []any{},
									"floating_ip":     map[string]any{"id": fipA, "ip_address": ipA},
								})
								if fs.hasB {
									items = append(items, map[string]any{
										"id": ifB, "name": "eth1", "vm": map[string]any{"id": vmID, "name": "fip-err-vm"},
										"security_groups": []any{},
										"floating_ip":     map[string]any{"id": fipB, "ip_address": ipB},
									})
								}
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/security-groups":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
							id := strings.TrimPrefix(p, "/api/v1/floating-ips/")
							mu.Lock()
							if id == fipA {
								fipADeletes++
							} else {
								fipBDeletes++
							}
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusNoContent)
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				newBoundReg := func() *tools.Registry {
					reg := tools.New(toolEngine)
					reg.SetStateDir(w.dir)
					reg.SetProjectBound()
					reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
					reg.SetCallBudget(500 * time.Millisecond)
					return reg
				}
				findHeld := func(all []intent.Intent) (intent.Intent, bool) {
					for _, in := range all {
						if in.Tool == "destroy" && in.Held {
							return in, true
						}
					}
					return intent.Intent{}, false
				}
				hasCreate := func(all []intent.Intent) bool {
					for _, in := range all {
						if in.ID == cutCreate.ID {
							return true
						}
					}
					return false
				}

				// Step 1: initial destroy -> DELETE 202 -> budget ends -> status=deleting + Held receipt.
				reg1 := newBoundReg()
				dTool1, _ := reg1.Lookup("destroy")
				ans1, err1 := dTool1.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				var out1 map[string]any
				if err1 || json.Unmarshal([]byte(ans1), &out1) != nil || out1["status"] != "deleting" {
					t.Fatalf("step 1 want status=deleting, got err=%v text=%s", err1, ans1)
				}
				pending1 := intent.Pending(dir)
				held1, ok := findHeld(pending1)
				if !ok || held1.FloatingIPRetained != fs.hasB {
					t.Fatalf("step 1 want Held destroy receipt (FloatingIPRetained=%v), got %+v", fs.hasB, pending1)
				}
				heldID := held1.ID
				heldPath := filepath.Join(dir, heldID+".json")
				heldRaw1, err := os.ReadFile(heldPath)
				if err != nil {
					t.Fatal(err)
				}
				heldSHA1 := sha256.Sum256(heldRaw1)

				// Step 2: VM disappears (total=0, GET 404), ListFloatingIPs temporarily fails with 400/500.
				mu.Lock()
				vmState = "gone"
				fipListErrCode = es.status
				mu.Unlock()

				newProcess()
				reg2 := newBoundReg()
				dTool2, _ := reg2.Lookup("destroy")
				ans2, err2 := dTool2.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				var out2 map[string]any
				if err2 || json.Unmarshal([]byte(ans2), &out2) != nil || out2["status"] != "already_deleted" || out2["cleanup_pending"] != true {
					t.Fatalf("step 2 want already_deleted with cleanup_pending=true, got err=%v text=%s", err2, ans2)
				}
				for _, leaked := range []string{"_bound_absent_confirmed", "_bound_cleanup_pending", "_state_read_error"} {
					if strings.Contains(ans2, leaked) {
						t.Fatalf("step 2 leaked internal field %s: %s", leaked, ans2)
					}
				}
				// Original Held receipt must remain open with identical ID and SHA-256.
				pending2 := intent.Pending(dir)
				held2, ok := findHeld(pending2)
				if !ok || held2.ID != heldID || !held2.Held {
					t.Fatalf("step 2 lost or altered Held destroy receipt %s: got %+v", heldID, pending2)
				}
				if !hasCreate(pending2) {
					t.Fatalf("step 2 must keep cut deploy receipt %s open: got %+v", cutCreate.ID, pending2)
				}
				heldRaw2, err := os.ReadFile(heldPath)
				if err != nil {
					t.Fatal(err)
				}
				if sha256.Sum256(heldRaw2) != heldSHA1 {
					t.Fatalf("step 2 modified Held receipt SHA-256 during transient FIP list failure")
				}
				sf2, err := state.Read(statePath)
				if err != nil || sf2.ActiveDeployment() == nil || sf2.ActiveDeployment().FloatingIPID != fipA {
					t.Fatalf("step 2 must keep deployment with FIP A %s, got sf=%+v err=%v", fipA, sf2, err)
				}
				j2, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, l := range j2.Lines {
					if l.IntentID == heldID && (l.Outcome == history.Deleted || l.Outcome == history.AlreadyDeleted || l.Outcome == history.Error) {
						t.Fatalf("step 2 wrote premature %s line for %s: %+v", l.Outcome, heldID, j2.Lines)
					}
				}
				live2 := history.LiveByProject(j2.Lines)
				hasLiveHeld2 := false
				for _, l := range live2 {
					if l.IntentID == heldID && l.Outcome == history.Unknown {
						hasLiveHeld2 = true
					}
				}
				if !hasLiveHeld2 {
					t.Fatalf("step 2 expected live unknown journal line for %s, got %+v", heldID, live2)
				}
				mu.Lock()
				gotVM2, gotA2, gotB2 := vmDeletes, fipADeletes, fipBDeletes
				mu.Unlock()
				if gotVM2 != 1 || gotA2 != 0 || gotB2 != 0 {
					t.Fatalf("step 2 DELETE counts: vm=%d (want 1) fipA=%d (want 0) fipB=%d (want 0)", gotVM2, gotA2, gotB2)
				}

				// Step 3: ListFloatingIPs recovers -> retry releases FIP A, retires state.json,
				// records exact AlreadyDeleted (preserving cut deploy receipt), and settles Held receipt.
				mu.Lock()
				fipListErrCode = 0
				mu.Unlock()

				newProcess()
				reg3 := newBoundReg()
				dTool3, _ := reg3.Lookup("destroy")
				ans3, err3 := dTool3.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				var out3 map[string]any
				if err3 || json.Unmarshal([]byte(ans3), &out3) != nil || out3["status"] != "already_deleted" || out3["released_floating_ip_id"] != fipA {
					t.Fatalf("step 3 want already_deleted releasing FIP A %s, got err=%v text=%s", fipA, err3, ans3)
				}
				sf3, err := state.Read(statePath)
				if err != nil || sf3.ActiveDeployment() != nil {
					t.Fatalf("step 3 must retire deployment record, sf=%+v err=%v", sf3, err)
				}
				mu.Lock()
				gotVM3, gotA3, gotB3 := vmDeletes, fipADeletes, fipBDeletes
				mu.Unlock()
				if gotVM3 != 1 || gotA3 != 1 || gotB3 != 0 {
					t.Fatalf("step 3 DELETE counts: vm=%d (want 1) fipA=%d (want 1) fipB=%d (want 0)", gotVM3, gotA3, gotB3)
				}
				pending3 := intent.Pending(dir)
				if !hasCreate(pending3) {
					t.Fatalf("step 3 AlreadyDeleted continuation must preserve cut deploy receipt %s, got %+v", cutCreate.ID, pending3)
				}
				held3, hasHeld3 := findHeld(pending3)
				if !fs.hasB {
					if hasHeld3 {
						t.Fatalf("step 3 only_fip_A must close Held destroy receipt, left=%+v", pending3)
					}
				} else {
					if !hasHeld3 || held3.ID != heldID || !held3.FloatingIPRetained || !slices.Equal(held3.RetainedFloatingIPIDs, []string{fipB}) {
						t.Fatalf("step 3 fip_A_and_user_B must keep original Held receipt %s with only FIP B %s, got %+v", heldID, fipB, pending3)
					}
				}
				j3, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil {
					t.Fatal(err)
				}
				alreadyDeleted3, deleted3, error3 := 0, 0, 0
				for _, l := range j3.Lines {
					if l.IntentID != heldID {
						continue
					}
					switch l.Outcome {
					case history.AlreadyDeleted:
						alreadyDeleted3++
					case history.Deleted:
						deleted3++
					case history.Error:
						error3++
					}
				}
				if alreadyDeleted3 != 1 || deleted3 != 0 || error3 != 0 {
					t.Fatalf("step 3 journal for %s: already_deleted=%d (want 1) deleted=%d (want 0) error=%d (want 0) lines=%+v",
						heldID, alreadyDeleted3, deleted3, error3, j3.Lines)
				}
				for _, l := range history.LiveByProject(j3.Lines) {
					if l.IntentID == heldID {
						t.Fatalf("step 3 held destroy %s must not remain live after completion: %+v", heldID, j3.Lines)
					}
				}

				// Step 4: repeat after completion returns NOT_FOUND with 0 extra DELETEs.
				newProcess()
				reg4 := newBoundReg()
				dTool4, _ := reg4.Lookup("destroy")
				ans4, err4 := dTool4.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				var errOut4 struct {
					Reason string `json:"reason"`
				}
				if !err4 || json.Unmarshal([]byte(ans4), &errOut4) != nil || errOut4.Reason != "NOT_FOUND" {
					t.Fatalf("step 4 want NOT_FOUND after cleanup, got err=%v text=%s", err4, ans4)
				}
				mu.Lock()
				gotVM4, gotA4, gotB4 := vmDeletes, fipADeletes, fipBDeletes
				mu.Unlock()
				if gotVM4 != 1 || gotA4 != 1 || gotB4 != 0 {
					t.Fatalf("step 4 DELETE counts: vm=%d (want 1) fipA=%d (want 1) fipB=%d (want 0)", gotVM4, gotA4, gotB4)
				}
			})
		}
	}
}

// Under project-bound MCP (--allow-project P), when the VM disappears while
// unresolved local address records remain (LostFloatingIP or
// LegacyFloatingIPPending), destroy must preserve the H9 NOT_FOUND public
// contract without prematurely closing the original Held receipt, retiring the
// deployment record, or writing a terminal deleted line into history — both for
// only FIP A and for FIP A + user FIP B.
func TestDestroy_MCPAllowProject_HeldPreservedWithUnresolvedAddressReceipts_OnlyAAndAB(t *testing.T) {
	const (
		vmID         = "00000019-1111-4111-8111-000000000611"
		vmIDHexLower = "00000019-abcd-4111-8111-00000000061e"
		vmIDHexUpper = "00000019-ABCD-4111-8111-00000000061E"
		ifA          = "00000031-1111-4111-8111-000000000611"
		ifB          = "00000032-1111-4111-8111-000000000611"
		fipA         = "00000021-1111-4111-8111-000000000611"
		fipB         = "00000022-1111-4111-8111-000000000611"
		ipA          = "192.0.2.211"
		ipB          = "192.0.2.212"
	)

	type unresolvedKind int
	const (
		kindLostFloatingIP unresolvedKind = iota
		kindLegacyFloatingIPPending
	)

	fipSets := []struct {
		name string
		hasB bool
	}{
		{name: "only_fip_A", hasB: false},
		{name: "fip_A_and_user_B", hasB: true},
	}
	kinds := []struct {
		name      string
		kind      unresolvedKind
		caseVMID  string
		markVMID  string
		retryVMID string
	}{
		{name: "lost_floating_ip", kind: kindLostFloatingIP, caseVMID: vmID, markVMID: vmID, retryVMID: vmID},
		{name: "legacy_floating_ip_pending", kind: kindLegacyFloatingIPPending, caseVMID: vmID, markVMID: vmID, retryVMID: vmID},
		{name: "lost_floating_ip_upper_mark_vmid", kind: kindLostFloatingIP, caseVMID: vmIDHexLower, markVMID: vmIDHexUpper, retryVMID: vmIDHexLower},
		{name: "lost_floating_ip_upper_retry_vmid", kind: kindLostFloatingIP, caseVMID: vmIDHexLower, markVMID: vmIDHexLower, retryVMID: vmIDHexUpper},
	}

	for _, fs := range fipSets {
		for _, kd := range kinds {
			runDestroyPollCase(t, fs.name+"/"+kd.name, func(t *testing.T) {
				caseVMID := kd.caseVMID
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
					e.Timings.DestroyPollInterval = 10 * time.Millisecond
					e.Timings.DestroyPollTimeout = 5 * time.Second
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prevEngine })

				engSeed, err := toolEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				statePath := state.DefaultPath(w.dir)
				rec := state.DeploymentRecord{
					ID:           "dep-unresolved-addr",
					VMID:         caseVMID,
					VMName:       "unresolved-vm",
					VMIP:         ipA,
					FloatingIPID: fipA,
					ProjectID:    pvProject,
					CreatedBy:    engSeed.Maker(),
					Status:       "active",
					CreatedAt:    time.Now(),
				}
				sf := &state.File{Deployments: []state.DeploymentRecord{rec}}
				switch kd.kind {
				case kindLostFloatingIP:
					sf.LostFloatingIPs = []state.LostFloatingIP{{
						Name:        "evo-unresolved-lost",
						ProjectID:   pvProject,
						VMID:        kd.markVMID,
						VMName:      "unresolved-vm",
						RequestedAt: time.Now().Add(-2 * time.Minute),
					}}
				case kindLegacyFloatingIPPending:
					sf.Deployments[0].LegacyFloatingIPPending = true
				}
				if err := state.Write(statePath, sf); err != nil {
					t.Fatal(err)
				}

				dir := intent.Dir(w.dir)
				cutCreate, err := intent.Open(dir, intent.Intent{
					Tool:           "deploy",
					Name:           "unresolved-vm",
					Target:         "vm_id=" + caseVMID,
					AcceptedID:     caseVMID,
					ProjectID:      pvProject,
					Key:            engSeed.Maker(),
					KeyFingerprint: intent.KeyFingerprint(engSeed.Config.KeyID),
					PID:            999999,
					StartedAt:      time.Now().Add(-5 * time.Minute),
					Sent:           true,
					Ended:          true,
				})
				if err != nil {
					t.Fatal(err)
				}

				var mu sync.Mutex
				vmState := "running"
				vmDeletes := 0
				fipADeletes := 0
				fipBDeletes := 0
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
						st := vmState
						mu.Unlock()
						switch {
						case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							items := []map[string]any{}
							if st != "gone" {
								ifaces := []any{map[string]any{
									"id": ifA, "name": "eth0", "type": "regular",
									"ip_address": "10.0.0.111", "primary": true, "state": "created",
									"floating_ip": map[string]any{"id": fipA, "name": "evo-unresolved-vm", "ip_address": ipA, "state": "in_use"},
								}}
								if fs.hasB {
									ifaces = append(ifaces, map[string]any{
										"id": ifB, "name": "eth1", "type": "regular",
										"ip_address": "10.0.0.112", "primary": false, "state": "created",
										"floating_ip": map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "in_use"},
									})
								}
								items = append(items, map[string]any{
									"id": caseVMID, "name": "unresolved-vm", "state": st,
									"floating_ip":       ipA,
									"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
									"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
									"interfaces":        ifaces,
								})
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && strings.EqualFold(p, "/api/v1/vms/"+caseVMID):
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							if st == "gone" {
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `{"message":"vm not found"}`)
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"id": caseVMID, "name": "unresolved-vm", "state": st,
								"floating_ip": ipA,
							})
							return rec.Result(), nil
						case r.Method == http.MethodDelete && strings.EqualFold(p, "/api/v1/vms/"+caseVMID):
							mu.Lock()
							vmDeletes++
							vmState = "deleting"
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusAccepted)
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							fips := []map[string]any{
								{"id": fipA, "name": "evo-unresolved-vm", "ip_address": ipA, "state": "available"},
							}
							if st != "gone" {
								fips[0]["state"] = "in_use"
								fips[0]["vm"] = map[string]any{"id": caseVMID, "name": "unresolved-vm"}
								fips[0]["interface"] = map[string]any{"id": ifA, "name": "eth0"}
							}
							if fs.hasB {
								rowB := map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "available"}
								if st != "gone" {
									rowB["state"] = "in_use"
									rowB["vm"] = map[string]any{"id": caseVMID, "name": "unresolved-vm"}
									rowB["interface"] = map[string]any{"id": ifB, "name": "eth1"}
								}
								fips = append(fips, rowB)
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": fips, "total": len(fips)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/interfaces":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							var items []map[string]any
							if st != "gone" {
								items = append(items, map[string]any{
									"id": ifA, "name": "eth0", "vm": map[string]any{"id": caseVMID, "name": "unresolved-vm"},
									"security_groups": []any{},
									"floating_ip":     map[string]any{"id": fipA, "ip_address": ipA},
								})
								if fs.hasB {
									items = append(items, map[string]any{
										"id": ifB, "name": "eth1", "vm": map[string]any{"id": caseVMID, "name": "unresolved-vm"},
										"security_groups": []any{},
										"floating_ip":     map[string]any{"id": fipB, "ip_address": ipB},
									})
								}
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/security-groups":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
							id := strings.TrimPrefix(p, "/api/v1/floating-ips/")
							mu.Lock()
							if id == fipA {
								fipADeletes++
							} else {
								fipBDeletes++
							}
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusNoContent)
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				newBoundReg := func() *tools.Registry {
					reg := tools.New(toolEngine)
					reg.SetStateDir(w.dir)
					reg.SetProjectBound()
					reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
					reg.SetCallBudget(500 * time.Millisecond)
					return reg
				}
				findHeld := func(all []intent.Intent) (intent.Intent, bool) {
					for _, in := range all {
						if in.Tool == "destroy" && in.Held {
							return in, true
						}
					}
					return intent.Intent{}, false
				}

				// Step 1: destroy -> DELETE 202 -> budget ends -> status=deleting + Held receipt.
				reg1 := newBoundReg()
				dTool1, _ := reg1.Lookup("destroy")
				ans1, err1 := dTool1.Handler(context.Background(), map[string]any{"vm_id": caseVMID, "confirmed": true})
				var out1 map[string]any
				if err1 || json.Unmarshal([]byte(ans1), &out1) != nil || out1["status"] != "deleting" {
					t.Fatalf("step 1 want status=deleting, got err=%v text=%s", err1, ans1)
				}
				pending1 := intent.Pending(dir)
				held1, ok := findHeld(pending1)
				if !ok || held1.FloatingIPRetained != fs.hasB {
					t.Fatalf("step 1 want Held destroy receipt (FloatingIPRetained=%v), got %+v", fs.hasB, pending1)
				}
				heldID := held1.ID
				heldPath := filepath.Join(dir, heldID+".json")
				heldRaw1, err := os.ReadFile(heldPath)
				if err != nil {
					t.Fatal(err)
				}
				heldSHA1 := sha256.Sum256(heldRaw1)

				// Step 2: VM disappears in cloud (total=0, GET 404).
				mu.Lock()
				vmState = "gone"
				mu.Unlock()

				newProcess()
				reg2 := newBoundReg()
				dTool2, _ := reg2.Lookup("destroy")
				ans2, err2 := dTool2.Handler(context.Background(), map[string]any{"vm_id": kd.retryVMID, "confirmed": true})
				var errOut2 struct {
					Reason string `json:"reason"`
				}
				if !err2 || json.Unmarshal([]byte(ans2), &errOut2) != nil || errOut2.Reason != "NOT_FOUND" {
					t.Fatalf("step 2 want public H9 NOT_FOUND, got err=%v text=%s", err2, ans2)
				}
				for _, leaked := range []string{"_bound_absent_confirmed", "_bound_cleanup_pending", "_state_read_error"} {
					if strings.Contains(ans2, leaked) {
						t.Fatalf("step 2 leaked internal field %s: %s", leaked, ans2)
					}
				}

				// Deployment record and unresolved address receipt must be preserved.
				sf2, err := state.Read(statePath)
				if err != nil || sf2.ActiveDeployment() == nil || sf2.ActiveDeployment().VMID != caseVMID {
					t.Fatalf("step 2 must preserve deployment record, got sf=%+v err=%v", sf2, err)
				}
				switch kd.kind {
				case kindLostFloatingIP:
					if len(sf2.LostFloatingIPs) != 1 || sf2.LostFloatingIPs[0].VMID != kd.markVMID {
						t.Fatalf("step 2 must preserve LostFloatingIP (vm_id=%s), got %+v", kd.markVMID, sf2.LostFloatingIPs)
					}
				case kindLegacyFloatingIPPending:
					if !sf2.ActiveDeployment().LegacyFloatingIPPending {
						t.Fatalf("step 2 must preserve LegacyFloatingIPPending=true, got %+v", sf2.ActiveDeployment())
					}
				}

				// Original Held receipt and cut deploy receipt must remain open and untouched.
				pending2 := intent.Pending(dir)
				held2, ok := findHeld(pending2)
				if !ok || held2.ID != heldID || !held2.Held || held2.FloatingIPRetained != fs.hasB {
					t.Fatalf("step 2 lost or altered Held destroy receipt %s: got %+v", heldID, pending2)
				}
				if fs.hasB && !slices.Equal(held2.RetainedFloatingIPIDs, []string{fipB}) {
					t.Fatalf("step 2 altered RetainedFloatingIPIDs: want [%s], got %+v", fipB, held2.RetainedFloatingIPIDs)
				}
				heldRaw2, err := os.ReadFile(heldPath)
				if err != nil {
					t.Fatal(err)
				}
				if sha256.Sum256(heldRaw2) != heldSHA1 {
					t.Fatalf("step 2 modified Held receipt SHA-256 on disk")
				}
				hasCreate2 := false
				for _, in := range pending2 {
					if in.ID == cutCreate.ID {
						hasCreate2 = true
					}
				}
				if !hasCreate2 {
					t.Fatalf("step 2 prematurely closed cut deploy receipt %s: got %+v", cutCreate.ID, pending2)
				}

				// Journal must keep heldID live (unknown) with zero premature terminal lines.
				j2, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, l := range j2.Lines {
					if l.IntentID == heldID && (l.Outcome == history.Deleted || l.Outcome == history.AlreadyDeleted || l.Outcome == history.Error) {
						t.Fatalf("step 2 wrote premature %s line for %s: %+v", l.Outcome, heldID, j2.Lines)
					}
				}
				live2 := history.LiveByProject(j2.Lines)
				hasLiveUnknown := false
				for _, l := range live2 {
					if l.IntentID == heldID && l.Outcome == history.Unknown {
						hasLiveUnknown = true
					}
				}
				if !hasLiveUnknown || len(live2) == 0 {
					t.Fatalf("step 2 expected non-empty history.live with unknown for %s, got %+v", heldID, live2)
				}

				mu.Lock()
				gotVM, gotA, gotB := vmDeletes, fipADeletes, fipBDeletes
				mu.Unlock()
				if gotVM != 1 || gotA != 0 || gotB != 0 {
					t.Fatalf("step 2 DELETE counts: vm=%d (want 1) fipA=%d (want 0) fipB=%d (want 0)", gotVM, gotA, gotB)
				}
			})
		}
	}
}

// A local deployment record in destroying status whose created_at is absent or
// zero must verify VM existence before retrying DELETE VM: once the VM is gone
// (total=0, GET 404), CLI destroy --yes sends 0 additional DELETE VM, releases
// FIP A, retires the deployment, and reports destroyed with cleanup_pending=false.
func TestDestroy_CLI_DestroyingWithZeroCreatedAt_NoExtraDeleteVM(t *testing.T) {
	const (
		vmID = "00000019-1111-4111-8111-000000000621"
		fipA = "00000021-1111-4111-8111-000000000621"
		ipA  = "192.0.2.221"
	)

	w, _ := withJSONWorld(t)
	engSeed, err := toolEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	statePath := state.DefaultPath(w.dir)
	// Write state.json with a destroying record whose created_at is omitted (zero).
	rawState := map[string]any{
		"version": 1,
		"deployments": []map[string]any{{
			"id":                "dep-zero-created",
			"vm_id":             vmID,
			"vm_name":           "zero-created-vm",
			"vm_ip":             ipA,
			"floating_ip_id":    fipA,
			"floating_ip_owned": true,
			"project_id":        pvProject,
			"created_by":        engSeed.Maker(),
			"status":            "destroying",
		}},
	}
	b, err := json.MarshalIndent(rawState, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, b, 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	vmDeletes := 1 // 1 prior DELETE VM that put the record into destroying
	fipADeletes := 0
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
			switch {
			case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
				return rec.Result(), nil
			case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				rec.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(rec, `{"message":"vm not found"}`)
				return rec.Result(), nil
			case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
				mu.Lock()
				vmDeletes++
				mu.Unlock()
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				rec.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(rec, `{"message":"vm not found"}`)
				return rec.Result(), nil
			case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
				mu.Lock()
				delA := fipADeletes
				mu.Unlock()
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				if delA > 0 {
					_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
					return rec.Result(), nil
				}
				_ = json.NewEncoder(rec).Encode(map[string]any{
					"items": []map[string]any{{"id": fipA, "name": "evo-zero-created-vm", "ip_address": ipA, "state": "available"}},
					"total": 1,
				})
				return rec.Result(), nil
			case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
				mu.Lock()
				delA := fipADeletes
				mu.Unlock()
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				if delA > 0 {
					rec.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(rec, `[{"message":"floating IP not found"}]`)
					return rec.Result(), nil
				}
				_ = json.NewEncoder(rec).Encode(map[string]any{
					"id": fipA, "name": "evo-zero-created-vm", "ip_address": ipA, "state": "available",
				})
				return rec.Result(), nil
			case r.Method == http.MethodDelete && p == "/api/v1/floating-ips/"+fipA:
				mu.Lock()
				fipADeletes++
				mu.Unlock()
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusNoContent)
				return rec.Result(), nil
			case r.Method == http.MethodGet && (p == "/api/v1/interfaces" || p == "/api/v1/security-groups"):
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
				return rec.Result(), nil
			}
		}
		return inner(r)
	}

	code, stdout, stderr := runCLI(t, "", "destroy", "--yes", "--json")
	if code != 0 {
		t.Fatalf("evo destroy --yes --json exit %d:\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	var out struct {
		Status         string `json:"status"`
		CleanupPending bool   `json:"cleanup_pending"`
		VMID           string `json:"vm_id"`
	}
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("parse CLI destroy JSON: %v\nstdout:\n%s", err, stdout)
	}
	if out.Status != "destroyed" || out.CleanupPending || out.VMID != vmID {
		t.Fatalf("unexpected CLI destroy JSON: %+v", out)
	}
	mu.Lock()
	gotVM, gotA := vmDeletes, fipADeletes
	mu.Unlock()
	if gotVM != 1 || gotA != 1 {
		t.Fatalf("DELETE counts: vm=%d (want 1 total / 0 additional), fipA=%d (want 1)", gotVM, gotA)
	}
	sfAfter, err := state.Read(statePath)
	if err != nil || sfAfter.ActiveDeployment() != nil {
		t.Fatalf("deployment record must be retired, got sf=%+v err=%v", sfAfter, err)
	}
}

// When MCP destroy leaves a Held receipt (deleting), then the VM disappears
// and the user completes cleanup via CLI destroy --yes:
//   - when cleanup completes cleanly (cleanup_pending=false, no unresolved
//     address receipts), CLI must settle the original MCP Held receipt and
//     transition its journal entry from unknown to already_deleted (0 dangling
//     Held receipts);
//   - when cleanup remains pending (unresolved LostFloatingIP or retained user
//     FIP B), CLI must keep the original MCP Held receipt open.
func TestDestroy_MCPHeld_SettledByCLIDestroy(t *testing.T) {
	const (
		vmID = "00000019-abcd-4111-8111-00000000063a"
		ifA  = "00000031-1111-4111-8111-00000000063a"
		ifB  = "00000032-1111-4111-8111-00000000063b"
		fipA = "00000021-1111-4111-8111-00000000063a"
		fipB = "00000022-1111-4111-8111-00000000063b"
		ipA  = "192.0.2.231"
		ipB  = "192.0.2.232"
	)

	cases := []struct {
		name           string
		projectBound   bool
		hasB           bool
		unresolvedLost bool
		wantSettled    bool
	}{
		{name: "mcp_allow_project_then_cli_clean_settles_held", projectBound: true, wantSettled: true},
		{name: "mcp_unrestricted_then_cli_clean_settles_held", projectBound: false, wantSettled: true},
		{name: "mcp_allow_project_then_cli_unresolved_lost_fip_keeps_held", projectBound: true, unresolvedLost: true, wantSettled: false},
		{name: "mcp_allow_project_then_cli_retained_user_fip_B_keeps_held", projectBound: true, hasB: true, wantSettled: false},
	}

	for _, tc := range cases {
		runDestroyPollCase(t, tc.name, func(t *testing.T) {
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
				e.Timings.DestroyPollInterval = 10 * time.Millisecond
				e.Timings.DestroyPollTimeout = 5 * time.Second
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			engSeed, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			statePath := state.DefaultPath(w.dir)
			sf := &state.File{
				Deployments: []state.DeploymentRecord{{
					ID:              "dep-mcp-to-cli",
					VMID:            vmID,
					VMName:          "mcp-cli-vm",
					VMIP:            ipA,
					FloatingIPID:    fipA,
					FloatingIPOwned: true,
					ProjectID:       pvProject,
					CreatedBy:       engSeed.Maker(),
					Status:          "active",
					CreatedAt:       time.Now(),
				}},
			}
			if tc.unresolvedLost {
				sf.LostFloatingIPs = []state.LostFloatingIP{{
					Name:        "evo-unresolved-cli-lost",
					ProjectID:   pvProject,
					VMID:        strings.ToUpper(vmID),
					VMName:      "mcp-cli-vm",
					RequestedAt: time.Now().Add(-2 * time.Minute),
				}}
			}
			if err := state.Write(statePath, sf); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			vmState := "running"
			vmDeletes := 0
			fipADeletes := 0
			fipBDeletes := 0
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
					st := vmState
					delA := fipADeletes
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						items := []map[string]any{}
						if st != "gone" {
							ifaces := []any{map[string]any{
								"id": ifA, "name": "eth0", "type": "regular",
								"ip_address": "10.0.0.131", "primary": true, "state": "created",
								"floating_ip": map[string]any{"id": fipA, "name": "evo-mcp-cli-vm", "ip_address": ipA, "state": "in_use"},
							}}
							if tc.hasB {
								ifaces = append(ifaces, map[string]any{
									"id": ifB, "name": "eth1", "type": "regular",
									"ip_address": "10.0.0.132", "primary": false, "state": "created",
									"floating_ip": map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "in_use"},
								})
							}
							items = append(items, map[string]any{
								"id": vmID, "name": "mcp-cli-vm", "state": st,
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
						if st == "gone" {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"message":"vm not found"}`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"id": vmID, "name": "mcp-cli-vm", "state": st, "floating_ip": ipA,
						})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
						mu.Lock()
						vmDeletes++
						vmState = "deleting"
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusAccepted)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						var fips []map[string]any
						if delA == 0 {
							rowA := map[string]any{"id": fipA, "name": "evo-mcp-cli-vm", "ip_address": ipA, "state": "available"}
							if st != "gone" {
								rowA["state"] = "in_use"
								rowA["vm"] = map[string]any{"id": vmID, "name": "mcp-cli-vm"}
								rowA["interface"] = map[string]any{"id": ifA, "name": "eth0"}
							}
							fips = append(fips, rowA)
						}
						if tc.hasB {
							rowB := map[string]any{"id": fipB, "name": "user-ext-b", "ip_address": ipB, "state": "available"}
							if st != "gone" {
								rowB["state"] = "in_use"
								rowB["vm"] = map[string]any{"id": vmID, "name": "mcp-cli-vm"}
								rowB["interface"] = map[string]any{"id": ifB, "name": "eth1"}
							}
							fips = append(fips, rowB)
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": fips, "total": len(fips)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if delA > 0 {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `[{"message":"floating IP not found"}]`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"id": fipA, "name": "evo-mcp-cli-vm", "ip_address": ipA, "state": "available",
						})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
						id := strings.TrimPrefix(p, "/api/v1/floating-ips/")
						mu.Lock()
						if id == fipA {
							fipADeletes++
						} else {
							fipBDeletes++
						}
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/interfaces":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						var items []map[string]any
						if st != "gone" {
							items = append(items, map[string]any{
								"id": ifA, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "mcp-cli-vm"},
								"security_groups": []any{},
								"floating_ip":     map[string]any{"id": fipA, "ip_address": ipA},
							})
							if tc.hasB {
								items = append(items, map[string]any{
									"id": ifB, "name": "eth1", "vm": map[string]any{"id": vmID, "name": "mcp-cli-vm"},
									"security_groups": []any{},
									"floating_ip":     map[string]any{"id": fipB, "ip_address": ipB},
								})
							}
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/security-groups":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			// Step 1: MCP destroy -> DELETE 202 -> budget ends -> status=deleting + Held receipt.
			reg := tools.New(toolEngine)
			reg.SetStateDir(w.dir)
			if tc.projectBound {
				reg.SetProjectBound()
				reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
			}
			reg.SetCallBudget(500 * time.Millisecond)
			dTool, _ := reg.Lookup("destroy")
			ans1, err1 := dTool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			var out1 map[string]any
			if err1 || json.Unmarshal([]byte(ans1), &out1) != nil || out1["status"] != "deleting" {
				t.Fatalf("step 1 want status=deleting, got err=%v text=%s", err1, ans1)
			}
			dir := intent.Dir(w.dir)
			pending1 := intent.Pending(dir)
			var heldID string
			for _, in := range pending1 {
				if in.Tool == "destroy" && in.Held {
					heldID = in.ID
					break
				}
			}
			if heldID == "" {
				t.Fatalf("step 1 expected Held destroy receipt, got %+v", pending1)
			}

			// Step 2: VM disappears in cloud (total=0, GET 404).
			mu.Lock()
			vmState = "gone"
			mu.Unlock()

			// Step 3: CLI destroy --yes completes cleanup.
			newProcess()
			code, stdout, stderr := runDestroyCLI(t, "destroy", "--yes", "--json")
			if code != 0 {
				t.Fatalf("step 3 CLI destroy exit %d:\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
			}
			var cliOut struct {
				Status         string `json:"status"`
				CleanupPending bool   `json:"cleanup_pending"`
				VMID           string `json:"vm_id"`
			}
			if err := json.Unmarshal([]byte(stdout), &cliOut); err != nil {
				t.Fatalf("step 3 parse CLI JSON: %v\nstdout:\n%s", err, stdout)
			}
			mu.Lock()
			gotVM, gotA, gotB := vmDeletes, fipADeletes, fipBDeletes
			mu.Unlock()
			if gotVM != 1 || gotA != 1 || gotB != 0 {
				t.Fatalf("step 3 DELETE counts: vm=%d (want 1) fipA=%d (want 1) fipB=%d (want 0)", gotVM, gotA, gotB)
			}

			pending2 := intent.Pending(dir)
			j2, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatal(err)
			}

			if tc.wantSettled {
				if cliOut.Status != "destroyed" || cliOut.CleanupPending {
					t.Fatalf("step 3 want destroyed & cleanup_pending=false, got %+v", cliOut)
				}
				sf2, err := state.Read(statePath)
				if err != nil || sf2.ActiveDeployment() != nil {
					t.Fatalf("step 3 must retire deployment record, got sf=%+v err=%v", sf2, err)
				}
				if len(pending2) != 0 {
					t.Fatalf("step 3 must leave 0 dangling Held receipts, got %+v", pending2)
				}
				hasUnknown := false
				hasAlreadyDeleted := false
				for _, l := range j2.Lines {
					if l.IntentID != heldID {
						continue
					}
					if l.Outcome == history.Unknown {
						hasUnknown = true
					}
					if l.Outcome == history.AlreadyDeleted {
						hasAlreadyDeleted = true
					}
				}
				if !hasUnknown || !hasAlreadyDeleted {
					t.Fatalf("step 3 expected heldID %s to transition unknown -> already_deleted in history, got %+v", heldID, j2.Lines)
				}
				for _, l := range history.LiveByProject(j2.Lines) {
					if l.IntentID == heldID {
						t.Fatalf("step 3 heldID %s must not remain in history.live, got %+v", heldID, l)
					}
				}
				return
			}

			// Negative cases (cleanup_pending=true): original MCP Held receipt must stay open.
			if cliOut.Status != "partial" || !cliOut.CleanupPending {
				t.Fatalf("step 3 negative case want partial & cleanup_pending=true, got %+v", cliOut)
			}
			stillHeld := false
			for _, in := range pending2 {
				if in.ID == heldID && in.Held {
					stillHeld = true
					break
				}
			}
			if !stillHeld {
				t.Fatalf("step 3 negative case must keep original Held receipt %s open, got %+v", heldID, pending2)
			}
		})
	}
}

// When MCP destroy leaves a Held receipt (deleting), the VM disappears, and
// ListFloatingIPs fails with HTTP 400/500 while GET/DELETE FIP A still succeed,
// CLI destroy --yes --json must keep cleanup_pending=true, preserve the
// deployment record and original Held receipt (history remains unknown), and
// finish cleanly once ListFloatingIPs recovers without repeating DELETE VM or
// DELETE FIP A.
func TestDestroy_MCPHeld_CLIFIPListErrorPreservesStateAndRecovers(t *testing.T) {
	const (
		vmID = "00000019-abcd-4111-8111-00000000073a"
		ifA  = "00000031-1111-4111-8111-00000000073a"
		fipA = "00000021-1111-4111-8111-00000000073a"
		ipA  = "192.0.2.241"
	)

	for _, errStatus := range []int{http.StatusBadRequest, http.StatusInternalServerError} {
		runDestroyPollCase(t, fmt.Sprintf("list_fips_http_%d", errStatus), func(t *testing.T) {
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
				e.Timings.DestroyPollInterval = 10 * time.Millisecond
				e.Timings.DestroyPollTimeout = 5 * time.Second
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			engSeed, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			statePath := state.DefaultPath(w.dir)
			sf := &state.File{
				Deployments: []state.DeploymentRecord{{
					ID:              "dep-cli-fip-list-err",
					VMID:            vmID,
					VMName:          "cli-fip-list-vm",
					VMIP:            ipA,
					FloatingIPID:    fipA,
					FloatingIPOwned: true,
					ProjectID:       pvProject,
					CreatedBy:       engSeed.Maker(),
					Status:          "active",
					CreatedAt:       time.Now(),
				}},
			}
			if err := state.Write(statePath, sf); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			vmState := "running"
			fipListErrCode := 0
			vmDeletes := 0
			fipADeletes := 0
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
					st := vmState
					listErr := fipListErrCode
					delA := fipADeletes
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						items := []map[string]any{}
						if st != "gone" {
							items = append(items, map[string]any{
								"id": vmID, "name": "cli-fip-list-vm", "state": st,
								"floating_ip":       ipA,
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
								"interfaces": []any{map[string]any{
									"id": ifA, "name": "eth0", "type": "regular",
									"ip_address": "10.0.0.141", "primary": true, "state": "created",
									"floating_ip": map[string]any{"id": fipA, "name": "evo-cli-fip-list-vm", "ip_address": ipA, "state": "in_use"},
								}},
							})
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if st == "gone" {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"message":"vm not found"}`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"id": vmID, "name": "cli-fip-list-vm", "state": st, "floating_ip": ipA,
						})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
						mu.Lock()
						vmDeletes++
						vmState = "deleting"
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusAccepted)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if listErr != 0 {
							rec.WriteHeader(listErr)
							_, _ = io.WriteString(rec, `{"message":"floating ip list failed"}`)
							return rec.Result(), nil
						}
						fips := []map[string]any{}
						if delA == 0 {
							rowA := map[string]any{"id": fipA, "name": "evo-cli-fip-list-vm", "ip_address": ipA, "state": "available"}
							if st != "gone" {
								rowA["state"] = "in_use"
								rowA["vm"] = map[string]any{"id": vmID, "name": "cli-fip-list-vm"}
								rowA["interface"] = map[string]any{"id": ifA, "name": "eth0"}
							}
							fips = append(fips, rowA)
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": fips, "total": len(fips)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if delA > 0 {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `[{"message":"floating IP not found"}]`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"id": fipA, "name": "evo-cli-fip-list-vm", "ip_address": ipA, "state": "available",
						})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/floating-ips/"+fipA:
						mu.Lock()
						fipADeletes++
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/interfaces":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						var items []map[string]any
						if st != "gone" {
							items = append(items, map[string]any{
								"id": ifA, "name": "eth0", "vm": map[string]any{"id": vmID, "name": "cli-fip-list-vm"},
								"security_groups": []any{},
								"floating_ip":     map[string]any{"id": fipA, "ip_address": ipA},
							})
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/security-groups":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			// Step 1: MCP destroy with --allow-project -> deleting + Held receipt.
			reg := tools.New(toolEngine)
			reg.SetStateDir(w.dir)
			reg.SetProjectBound()
			reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
			reg.SetCallBudget(500 * time.Millisecond)
			dTool, _ := reg.Lookup("destroy")
			ans1, err1 := dTool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			var out1 map[string]any
			if err1 || json.Unmarshal([]byte(ans1), &out1) != nil || out1["status"] != "deleting" {
				t.Fatalf("step 1 want status=deleting, got err=%v text=%s", err1, ans1)
			}
			dir := intent.Dir(w.dir)
			pending1 := intent.Pending(dir)
			if len(pending1) != 1 || !pending1[0].Held || pending1[0].Tool != "destroy" {
				t.Fatalf("step 1 want 1 Held destroy receipt, got %+v", pending1)
			}
			heldID := pending1[0].ID
			heldPath := filepath.Join(dir, heldID+".json")
			heldRaw1, err := os.ReadFile(heldPath)
			if err != nil {
				t.Fatal(err)
			}
			heldSHA1 := sha256.Sum256(heldRaw1)

			// Step 2: VM vanishes; ListFloatingIPs fails with HTTP 400/500.
			mu.Lock()
			vmState = "gone"
			fipListErrCode = errStatus
			mu.Unlock()

			// Step 3: CLI destroy --yes --json must keep cleanup_pending=true,
			// preserve deployment and original Held receipt, and keep history unknown.
			newProcess()
			code2, stdout2, stderr2 := runDestroyCLI(t, "destroy", "--yes", "--json")
			if code2 != 0 {
				t.Fatalf("step 3 CLI destroy exit %d:\nstdout:\n%s\nstderr:\n%s", code2, stdout2, stderr2)
			}
			var cliOut2 struct {
				Status         string `json:"status"`
				CleanupPending bool   `json:"cleanup_pending"`
				FloatingIP     string `json:"floating_ip"`
			}
			if err := json.Unmarshal([]byte(stdout2), &cliOut2); err != nil {
				t.Fatalf("step 3 parse CLI JSON: %v\nstdout:\n%s", err, stdout2)
			}
			if !cliOut2.CleanupPending || cliOut2.Status == "destroyed" {
				t.Fatalf("step 3 must return cleanup_pending=true and non-destroyed status, got %+v\nstdout:\n%s", cliOut2, stdout2)
			}
			sf2, err := state.Read(statePath)
			if err != nil || sf2.ActiveDeployment() == nil || sf2.ActiveDeployment().FloatingIPID != fipA {
				t.Fatalf("step 3 must keep deployment record with FIP A %s, got sf=%+v err=%v", fipA, sf2, err)
			}
			pending2 := intent.Pending(dir)
			if len(pending2) != 1 || pending2[0].ID != heldID || !pending2[0].Held {
				t.Fatalf("step 3 must preserve original Held receipt %s only, got %+v", heldID, pending2)
			}
			heldRaw2, err := os.ReadFile(heldPath)
			if err != nil {
				t.Fatal(err)
			}
			if sha256.Sum256(heldRaw2) != heldSHA1 {
				t.Fatalf("step 3 must not alter original Held receipt on ListFloatingIPs error")
			}
			j2, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range j2.Lines {
				if l.IntentID == heldID && (l.Outcome == history.AlreadyDeleted || l.Outcome == history.Deleted || l.Outcome == history.Error) {
					t.Fatalf("step 3 must not close heldID %s history with %s: %+v", heldID, l.Outcome, j2.Lines)
				}
			}
			hasLiveUnknown := false
			for _, l := range history.LiveByProject(j2.Lines) {
				if l.IntentID == heldID && l.Outcome == history.Unknown {
					hasLiveUnknown = true
				}
			}
			if !hasLiveUnknown {
				t.Fatalf("step 3 expected heldID %s to remain live unknown in history, got %+v", heldID, history.LiveByProject(j2.Lines))
			}

			// Step 4: ListFloatingIPs recovers (HTTP 200).
			mu.Lock()
			fipListErrCode = 0
			mu.Unlock()

			// Step 5: repeat CLI destroy --yes --json completes cleanly with 0 extra DELETEs.
			newProcess()
			code3, stdout3, stderr3 := runDestroyCLI(t, "destroy", "--yes", "--json")
			if code3 != 0 {
				t.Fatalf("step 5 CLI destroy exit %d:\nstdout:\n%s\nstderr:\n%s", code3, stdout3, stderr3)
			}
			var cliOut3 struct {
				Status         string `json:"status"`
				CleanupPending bool   `json:"cleanup_pending"`
			}
			if err := json.Unmarshal([]byte(stdout3), &cliOut3); err != nil {
				t.Fatalf("step 5 parse CLI JSON: %v\nstdout:\n%s", err, stdout3)
			}
			if cliOut3.Status != "destroyed" || cliOut3.CleanupPending {
				t.Fatalf("step 5 want status=destroyed cleanup_pending=false, got %+v\nstdout:\n%s", cliOut3, stdout3)
			}
			sf3, err := state.Read(statePath)
			if err != nil || sf3.ActiveDeployment() != nil {
				t.Fatalf("step 5 must retire deployment record, got sf=%+v err=%v", sf3, err)
			}
			if pending3 := intent.Pending(dir); len(pending3) != 0 {
				t.Fatalf("step 5 must close Held receipt (0 open), got %+v", pending3)
			}
			j3, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatal(err)
			}
			hasAlreadyDeleted := false
			for _, l := range j3.Lines {
				if l.IntentID == heldID && l.Outcome == history.AlreadyDeleted {
					hasAlreadyDeleted = true
				}
			}
			if !hasAlreadyDeleted {
				t.Fatalf("step 5 expected heldID %s to transition to already_deleted in history, got %+v", heldID, j3.Lines)
			}
			for _, l := range history.LiveByProject(j3.Lines) {
				if l.IntentID == heldID {
					t.Fatalf("step 5 heldID %s must not stay live in history, got %+v", heldID, l)
				}
			}
			mu.Lock()
			gotVM, gotA := vmDeletes, fipADeletes
			mu.Unlock()
			if gotVM != 1 || gotA != 1 {
				t.Fatalf("total DELETE counts across series: vm=%d (want 1) fipA=%d (want 1)", gotVM, gotA)
			}
		})
	}
}

// When the initial MCP destroy sees FIP A attached to a VM interface and marks
// the Held receipt with retained_floating_ip_unknown=true (e.g. ListInterfaces
// failed during VM deletion), then the VM vanishes and FIP A becomes free:
//   - when ListFloatingIPs returns HTTP 200 containing only FIP A, both CLI and
//     MCP repeats release FIP A (DELETE VM=1, DELETE FIP A=1), return
//     cleanup_pending=false, retire the deployment, close Held (0 open), and
//     record already_deleted in history;
//   - when ListFloatingIPs returns HTTP 400 first, both CLI and MCP repeats
//     preserve Held, the deployment record, and unknown in history until
//     ListFloatingIPs recovers (HTTP 200), then finish cleanly;
//   - when ListFloatingIPs returns HTTP 200 with an additional unbound FIP B,
//     Held, deployment, and unknown in history remain consistently preserved
//     without deleting FIP B or writing a premature already_deleted.
func TestDestroy_MCPHeld_InterfaceBoundFIPUnknown_CLIAndMCPConsistency(t *testing.T) {
	const (
		vmID = "00000019-abcd-4111-8111-00000000074a"
		ifA  = "00000031-1111-4111-8111-00000000074a"
		fipA = "00000021-1111-4111-8111-00000000074a"
		fipB = "00000022-1111-4111-8111-00000000074b"
		ipA  = "192.0.2.242"
		ipB  = "192.0.2.243"
	)

	type mode int
	const (
		modeList200OnlyA mode = iota
		modeList400Then200
		modeList200WithExtraUnboundB
	)

	surfaces := []struct {
		name  string
		isCLI bool
	}{
		{name: "cli_repeat", isCLI: true},
		{name: "mcp_repeat", isCLI: false},
	}
	modes := []struct {
		name string
		mode mode
	}{
		{name: "list_200_only_fip_A", mode: modeList200OnlyA},
		{name: "list_400_then_200_recovery", mode: modeList400Then200},
		{name: "list_200_extra_unbound_fip_B", mode: modeList200WithExtraUnboundB},
	}

	for _, sfCase := range surfaces {
		for _, mCase := range modes {
			runDestroyPollCase(t, sfCase.name+"/"+mCase.name, func(t *testing.T) {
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
					e.Timings.DestroyPollInterval = 10 * time.Millisecond
					e.Timings.DestroyPollTimeout = 5 * time.Second
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prevEngine })

				engSeed, err := toolEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				statePath := state.DefaultPath(w.dir)
				sf := &state.File{
					Deployments: []state.DeploymentRecord{{
						ID:              "dep-iface-fip-unknown",
						VMID:            vmID,
						VMName:          "iface-fip-vm",
						VMIP:            ipA,
						FloatingIPID:    fipA,
						FloatingIPOwned: true,
						ProjectID:       pvProject,
						CreatedBy:       engSeed.Maker(),
						Status:          "active",
						CreatedAt:       time.Now(),
					}},
				}
				if err := state.Write(statePath, sf); err != nil {
					t.Fatal(err)
				}

				var mu sync.Mutex
				vmState := "running"
				fipListErrCode := 0
				hasExtraB := mCase.mode == modeList200WithExtraUnboundB
				vmDeletes := 0
				fipADeletes := 0
				fipBDeletes := 0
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
						st := vmState
						listErr := fipListErrCode
						delA := fipADeletes
						extraB := hasExtraB
						mu.Unlock()
						switch {
						case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							items := []map[string]any{}
							if st != "gone" {
								items = append(items, map[string]any{
									"id": vmID, "name": "iface-fip-vm", "state": st,
									"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
									"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
									"interfaces": []any{map[string]any{
										"id": ifA, "name": "eth0", "type": "regular",
										"ip_address": "10.0.0.142", "primary": true, "state": "created",
										"floating_ip": map[string]any{"id": fipA, "name": "evo-iface-fip-vm", "ip_address": ipA, "state": "in_use"},
									}},
								})
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							if st == "gone" {
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `{"message":"vm not found"}`)
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"id": vmID, "name": "iface-fip-vm", "state": st, "floating_ip": ipA,
							})
							return rec.Result(), nil
						case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
							mu.Lock()
							vmDeletes++
							vmState = "deleting"
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusAccepted)
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							if listErr != 0 {
								rec.WriteHeader(listErr)
								_, _ = io.WriteString(rec, `{"message":"floating ip list failed"}`)
								return rec.Result(), nil
							}
							fips := []map[string]any{}
							if delA == 0 {
								rowA := map[string]any{"id": fipA, "name": "evo-iface-fip-vm", "ip_address": ipA, "state": "available"}
								if st != "gone" {
									rowA["state"] = "in_use"
									rowA["interface"] = map[string]any{"id": ifA, "name": "eth0"}
								}
								fips = append(fips, rowA)
							}
							if extraB && st == "gone" {
								fips = append(fips, map[string]any{
									"id": fipB, "name": "extra-unbound-b", "ip_address": ipB, "state": "available",
								})
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": fips, "total": len(fips)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							if delA > 0 {
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `[{"message":"floating IP not found"}]`)
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"id": fipA, "name": "evo-iface-fip-vm", "ip_address": ipA, "state": "available",
							})
							return rec.Result(), nil
						case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
							id := strings.TrimPrefix(p, "/api/v1/floating-ips/")
							mu.Lock()
							if id == fipA {
								fipADeletes++
							} else {
								fipBDeletes++
							}
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusNoContent)
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/interfaces":
							// Simulate ListInterfaces unavailable during initial destroy so
							// Held records floating_ip_retained=true, retained_floating_ip_unknown=true.
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"message":"interfaces unavailable"}`)
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/security-groups":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				newBoundReg := func() *tools.Registry {
					reg := tools.New(toolEngine)
					reg.SetStateDir(w.dir)
					reg.SetProjectBound()
					reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
					reg.SetCallBudget(500 * time.Millisecond)
					return reg
				}

				// Step 1: initial MCP destroy -> deleting + Held receipt with retained_floating_ip_unknown=true.
				reg1 := newBoundReg()
				dTool1, _ := reg1.Lookup("destroy")
				ans1, err1 := dTool1.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				var out1 map[string]any
				if err1 || json.Unmarshal([]byte(ans1), &out1) != nil || out1["status"] != "deleting" {
					t.Fatalf("step 1 want status=deleting, got err=%v text=%s", err1, ans1)
				}
				dir := intent.Dir(w.dir)
				pending1 := intent.Pending(dir)
				if len(pending1) != 1 || !pending1[0].Held || !pending1[0].FloatingIPRetained || !pending1[0].RetainedFloatingIPUnknown {
					t.Fatalf("step 1 expected Held receipt with FloatingIPRetained=true & RetainedFloatingIPUnknown=true, got %+v", pending1)
				}
				heldID := pending1[0].ID

				runRepeat := func() (status string, cleanupPending bool, raw string) {
					newProcess()
					if sfCase.isCLI {
						code, stdout, stderr := runDestroyCLI(t, "destroy", "--yes", "--json")
						if code != 0 {
							t.Fatalf("CLI destroy exit %d:\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
						}
						var res map[string]any
						if err := json.Unmarshal([]byte(stdout), &res); err != nil {
							t.Fatalf("parse CLI JSON: %v\nstdout:\n%s", err, stdout)
						}
						st, _ := res["status"].(string)
						cp, _ := res["cleanup_pending"].(bool)
						return st, cp, stdout
					}
					reg := newBoundReg()
					dTool, _ := reg.Lookup("destroy")
					ans, isErr := dTool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
					if isErr {
						t.Fatalf("MCP destroy failed: %s", ans)
					}
					var res map[string]any
					if err := json.Unmarshal([]byte(ans), &res); err != nil {
						t.Fatalf("parse MCP JSON: %v\nans:\n%s", err, ans)
					}
					st, _ := res["status"].(string)
					cp, _ := res["cleanup_pending"].(bool)
					return st, cp, ans
				}

				assertConsistentPending := func(label string) {
					sfCur, err := state.Read(statePath)
					if err != nil || sfCur.ActiveDeployment() == nil || sfCur.ActiveDeployment().FloatingIPID != fipA {
						t.Fatalf("%s must preserve deployment with FIP A %s while Held stays open, got sf=%+v err=%v", label, fipA, sfCur, err)
					}
					pend := intent.Pending(dir)
					if len(pend) != 1 || pend[0].ID != heldID || !pend[0].Held {
						t.Fatalf("%s must keep single original Held receipt %s open, got %+v", label, heldID, pend)
					}
					jCur, err := history.ReadAll(history.DirOf(dir), nil)
					if err != nil {
						t.Fatal(err)
					}
					for _, l := range jCur.Lines {
						if l.IntentID == heldID && (l.Outcome == history.AlreadyDeleted || l.Outcome == history.Deleted) {
							t.Fatalf("%s must not write %s into history while Held stays open: %+v", label, l.Outcome, jCur.Lines)
						}
					}
					hasLiveUnknown := false
					for _, l := range history.LiveByProject(jCur.Lines) {
						if l.IntentID == heldID && l.Outcome == history.Unknown {
							hasLiveUnknown = true
						}
					}
					if !hasLiveUnknown {
						t.Fatalf("%s expected heldID %s to remain live unknown in history, got %+v", label, heldID, history.LiveByProject(jCur.Lines))
					}
				}

				assertConsistentSettled := func(label string) {
					sfCur, err := state.Read(statePath)
					if err != nil || sfCur.ActiveDeployment() != nil {
						t.Fatalf("%s must retire deployment record, got sf=%+v err=%v", label, sfCur, err)
					}
					if pend := intent.Pending(dir); len(pend) != 0 {
						t.Fatalf("%s must close Held receipt (0 open), got %+v", label, pend)
					}
					jCur, err := history.ReadAll(history.DirOf(dir), nil)
					if err != nil {
						t.Fatal(err)
					}
					hasAlreadyDeleted := false
					for _, l := range jCur.Lines {
						if l.IntentID == heldID && l.Outcome == history.AlreadyDeleted {
							hasAlreadyDeleted = true
						}
					}
					if !hasAlreadyDeleted {
						t.Fatalf("%s expected heldID %s to record already_deleted in history, got %+v", label, heldID, jCur.Lines)
					}
					for _, l := range history.LiveByProject(jCur.Lines) {
						if l.IntentID == heldID {
							t.Fatalf("%s heldID %s must not stay live in history, got %+v", label, heldID, l)
						}
					}
					mu.Lock()
					gotVM, gotA, gotB := vmDeletes, fipADeletes, fipBDeletes
					mu.Unlock()
					if gotVM != 1 || gotA != 1 || gotB != 0 {
						t.Fatalf("%s DELETE counts: vm=%d (want 1) fipA=%d (want 1) fipB=%d (want 0)", label, gotVM, gotA, gotB)
					}
				}

				// Step 2: VM disappears; FIP A is now free.
				mu.Lock()
				vmState = "gone"
				if mCase.mode == modeList400Then200 {
					fipListErrCode = http.StatusBadRequest
				}
				mu.Unlock()

				st2, cp2, raw2 := runRepeat()
				for _, leaked := range []string{"_unknown_retained_fip_cleared", "_floating_ip_retained", "_retained_floating_ip_unknown"} {
					if strings.Contains(raw2, leaked) {
						t.Fatalf("step 2 leaked internal field %s: %s", leaked, raw2)
					}
				}

				switch mCase.mode {
				case modeList200OnlyA:
					if cp2 {
						t.Fatalf("step 2 want cleanup_pending=false, got status=%q raw=%s", st2, raw2)
					}
					assertConsistentSettled("step 2")
				case modeList400Then200:
					if !cp2 {
						t.Fatalf("step 2 (HTTP 400) want cleanup_pending=true, got status=%q raw=%s", st2, raw2)
					}
					assertConsistentPending("step 2 (HTTP 400)")

					// Recover ListFloatingIPs -> HTTP 200 -> repeat completes cleanly.
					mu.Lock()
					fipListErrCode = 0
					mu.Unlock()

					st3, cp3, raw3 := runRepeat()
					if cp3 {
						t.Fatalf("step 3 (recovered 200) want cleanup_pending=false, got status=%q raw=%s", st3, raw3)
					}
					assertConsistentSettled("step 3 (recovered 200)")
				case modeList200WithExtraUnboundB:
					if !cp2 {
						t.Fatalf("step 2 (extra unbound FIP B) want cleanup_pending=true, got status=%q raw=%s", st2, raw2)
					}
					assertConsistentPending("step 2 (extra unbound FIP B)")
					mu.Lock()
					gotVM, gotA, gotB := vmDeletes, fipADeletes, fipBDeletes
					mu.Unlock()
					if gotVM != 1 || gotA != 1 || gotB != 0 {
						t.Fatalf("step 2 (extra unbound FIP B) DELETE counts: vm=%d (want 1) fipA=%d (want 1) fipB=%d (want 0)", gotVM, gotA, gotB)
					}
				}
			})
		}
	}
}

// When a Held destroy receipt carries Unknown=true and the post-deletion
// ListFloatingIPs HTTP 200 response includes an extra address B with
// contradictory or malformed ownership fields (available + other VM, invalid
// NAT gateway reference without a non-empty ID, or simultaneous binding to the
// deleted VM and a NAT gateway), both CLI and MCP must fail closed: release A
// without deleting B, preserve the deployment record, keep Held open with
// Unknown=true, and keep unknown live in history.
func TestDestroy_PriorUnknownContradictoryFIPB_FailClosed_CLIAndMCP(t *testing.T) {
	const (
		vmID      = "00000019-abcd-4111-8111-00000000075a"
		otherVMID = "00000019-abcd-4111-8111-00000000075b"
		ifA       = "00000031-1111-4111-8111-00000000075a"
		fipA      = "00000021-1111-4111-8111-00000000075a"
		fipB      = "00000022-1111-4111-8111-00000000075b"
		ipA       = "192.0.2.244"
		ipB       = "192.0.2.245"
	)

	contradictions := []struct {
		name string
		rowB map[string]any
	}{
		{
			name: "available_with_other_vm",
			rowB: map[string]any{
				"id": fipB, "name": "contradictory-avail-vm", "ip_address": ipB,
				"state": "available",
				"vm":    map[string]any{"id": otherVMID},
			},
		},
		{
			name: "invalid_nat_gateway_without_id",
			rowB: map[string]any{
				"id": fipB, "name": "contradictory-bad-nat", "ip_address": ipB,
				"state":       "in_use",
				"nat_gateway": map[string]any{"name": "nat-no-id"},
			},
		},
		{
			name: "simultaneous_target_vm_and_nat",
			rowB: map[string]any{
				"id": fipB, "name": "contradictory-vm-and-nat", "ip_address": ipB,
				"state":       "in_use",
				"vm":          map[string]any{"id": vmID},
				"nat_gateway": map[string]any{"id": "nat-gw-1"},
			},
		},
	}

	surfaces := []struct {
		name  string
		isCLI bool
	}{
		{name: "cli_repeat", isCLI: true},
		{name: "mcp_repeat", isCLI: false},
	}

	for _, sfCase := range surfaces {
		for _, tc := range contradictions {
			runDestroyPollCase(t, sfCase.name+"/"+tc.name, func(t *testing.T) {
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
					e.Timings.DestroyPollInterval = 10 * time.Millisecond
					e.Timings.DestroyPollTimeout = 5 * time.Second
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prevEngine })

				engSeed, err := toolEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				statePath := state.DefaultPath(w.dir)
				sf := &state.File{
					Deployments: []state.DeploymentRecord{{
						ID:              "dep-contradictory-fip",
						VMID:            vmID,
						VMName:          "contradictory-vm",
						VMIP:            ipA,
						FloatingIPID:    fipA,
						FloatingIPOwned: true,
						ProjectID:       pvProject,
						CreatedBy:       engSeed.Maker(),
						Status:          "active",
						CreatedAt:       time.Now(),
					}},
				}
				if err := state.Write(statePath, sf); err != nil {
					t.Fatal(err)
				}

				var mu sync.Mutex
				vmState := "running"
				vmDeletes, fipADeletes, fipBDeletes := 0, 0, 0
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
						st := vmState
						delA := fipADeletes
						mu.Unlock()
						switch {
						case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							items := []map[string]any{}
							if st != "gone" {
								items = append(items, map[string]any{
									"id": vmID, "name": "contradictory-vm", "state": st,
									"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
									"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
									"interfaces": []any{map[string]any{
										"id": ifA, "name": "eth0", "type": "regular",
										"ip_address": "10.0.0.144", "primary": true, "state": "created",
										"floating_ip": map[string]any{"id": fipA, "name": "evo-contradictory-vm", "ip_address": ipA, "state": "in_use"},
									}},
								})
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							if st == "gone" {
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `{"message":"vm not found"}`)
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"id": vmID, "name": "contradictory-vm", "state": st, "floating_ip": ipA,
							})
							return rec.Result(), nil
						case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
							mu.Lock()
							vmDeletes++
							vmState = "deleting"
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusAccepted)
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							fips := []map[string]any{}
							if delA == 0 {
								rowA := map[string]any{"id": fipA, "name": "evo-contradictory-vm", "ip_address": ipA, "state": "available"}
								if st != "gone" {
									rowA["state"] = "in_use"
									rowA["interface"] = map[string]any{"id": ifA, "name": "eth0"}
								}
								fips = append(fips, rowA)
							}
							if st == "gone" {
								fips = append(fips, tc.rowB)
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": fips, "total": len(fips)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							if delA > 0 {
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `[{"message":"floating IP not found"}]`)
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"id": fipA, "name": "evo-contradictory-vm", "ip_address": ipA, "state": "available",
							})
							return rec.Result(), nil
						case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
							id := strings.TrimPrefix(p, "/api/v1/floating-ips/")
							mu.Lock()
							if id == fipA {
								fipADeletes++
							} else {
								fipBDeletes++
							}
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusNoContent)
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/interfaces":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"message":"interfaces unavailable"}`)
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/security-groups":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				newBoundReg := func() *tools.Registry {
					reg := tools.New(toolEngine)
					reg.SetStateDir(w.dir)
					reg.SetProjectBound()
					reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
					reg.SetCallBudget(500 * time.Millisecond)
					return reg
				}

				// Step 1: initial MCP destroy -> deleting + Held with Unknown=true.
				reg1 := newBoundReg()
				dTool1, _ := reg1.Lookup("destroy")
				ans1, err1 := dTool1.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				var out1 map[string]any
				if err1 || json.Unmarshal([]byte(ans1), &out1) != nil || out1["status"] != "deleting" {
					t.Fatalf("step 1 want deleting, got err=%v text=%s", err1, ans1)
				}
				dir := intent.Dir(w.dir)
				pend1 := intent.Pending(dir)
				if len(pend1) != 1 || !pend1[0].Held || !pend1[0].FloatingIPRetained || !pend1[0].RetainedFloatingIPUnknown {
					t.Fatalf("step 1 want Held with Unknown=true, got %+v", pend1)
				}
				heldID := pend1[0].ID

				// Step 2: VM gone; ListFloatingIPs 200 has A + contradictory B.
				mu.Lock()
				vmState = "gone"
				mu.Unlock()

				newProcess()
				var raw2 string
				if sfCase.isCLI {
					code, stdout, stderr := runDestroyCLI(t, "destroy", "--yes", "--json")
					if code != 0 {
						t.Fatalf("CLI destroy exit %d:\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
					}
					raw2 = stdout
				} else {
					reg2 := newBoundReg()
					dTool2, _ := reg2.Lookup("destroy")
					ans2, err2 := dTool2.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
					if err2 {
						t.Fatalf("MCP destroy failed: %s", ans2)
					}
					raw2 = ans2
				}
				var out2 map[string]any
				if err := json.Unmarshal([]byte(raw2), &out2); err != nil || out2["cleanup_pending"] != true {
					t.Fatalf("step 2 want cleanup_pending=true, got err=%v raw=%s", err, raw2)
				}

				sf2, err := state.Read(statePath)
				if err != nil || sf2.ActiveDeployment() == nil || sf2.ActiveDeployment().FloatingIPID != fipA {
					t.Fatalf("step 2 must preserve deployment with FIP A, got sf=%+v err=%v", sf2, err)
				}
				pend2 := intent.Pending(dir)
				if len(pend2) != 1 || pend2[0].ID != heldID || !pend2[0].Held || !pend2[0].FloatingIPRetained || !pend2[0].RetainedFloatingIPUnknown {
					t.Fatalf("step 2 must preserve Held %s with Unknown=true, got %+v", heldID, pend2)
				}
				j2, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, l := range j2.Lines {
					if l.IntentID == heldID && (l.Outcome == history.AlreadyDeleted || l.Outcome == history.Deleted) {
						t.Fatalf("step 2 wrote premature %s line for %s: %+v", l.Outcome, heldID, j2.Lines)
					}
				}
				hasLiveUnknown := false
				for _, l := range history.LiveByProject(j2.Lines) {
					if l.IntentID == heldID && l.Outcome == history.Unknown {
						hasLiveUnknown = true
					}
				}
				if !hasLiveUnknown {
					t.Fatalf("step 2 expected heldID %s live unknown in history, got %+v", heldID, history.LiveByProject(j2.Lines))
				}
				mu.Lock()
				gotVM, gotA, gotB := vmDeletes, fipADeletes, fipBDeletes
				mu.Unlock()
				if gotVM != 1 || gotA != 1 || gotB != 0 {
					t.Fatalf("step 2 DELETE counts: vm=%d (want 1) fipA=%d (want 1) fipB=%d (want 0)", gotVM, gotA, gotB)
				}
			})
		}
	}
}

// When a deployment record carries BOTH a known FloatingIPID=A AND an explicit
// LegacyFloatingIPPending=true alongside a Held receipt with Unknown=true,
// CLI, ordinary MCP (without --allow-project), and project-bound MCP (with
// --allow-project) must all preserve the deployment record with
// LegacyFloatingIPPending=true, keep Held open with Unknown=true, and keep
// history live as unknown.
func TestDestroy_LegacyFloatingIPPendingWithFloatingIPID_CLIOrdinaryAndBoundMCP(t *testing.T) {
	const (
		vmID = "00000019-abcd-4111-8111-00000000076a"
		fipA = "00000021-1111-4111-8111-00000000076a"
		ipA  = "192.0.2.246"
	)

	type surfaceKind int
	const (
		surfCLI surfaceKind = iota
		surfMCPOrdinary
		surfMCPBound
	)

	surfaces := []struct {
		name string
		kind surfaceKind
	}{
		{name: "cli", kind: surfCLI},
		{name: "mcp_ordinary", kind: surfMCPOrdinary},
		{name: "mcp_allow_project", kind: surfMCPBound},
	}

	for _, sc := range surfaces {
		t.Run(sc.name, func(t *testing.T) {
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
				e.Timings.DestroyPollInterval = 10 * time.Millisecond
				e.Timings.DestroyPollTimeout = 5 * time.Second
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			engSeed, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			statePath := state.DefaultPath(w.dir)
			sf := &state.File{
				Deployments: []state.DeploymentRecord{{
					ID:                      "dep-legacy-fip-id",
					VMID:                    vmID,
					VMName:                  "legacy-fip-vm",
					VMIP:                    ipA,
					FloatingIPID:            fipA,
					LegacyFloatingIPPending: true,
					ProjectID:               pvProject,
					CreatedBy:               engSeed.Maker(),
					Status:                  "destroying",
					CreatedAt:               time.Now().Add(-5 * time.Minute),
				}},
			}
			if err := state.Write(statePath, sf); err != nil {
				t.Fatal(err)
			}

			dir := intent.Dir(w.dir)
			heldIn, err := intent.Open(dir, intent.Intent{
				Tool:                      "destroy",
				Target:                    "vm_id=" + vmID,
				ProjectID:                 pvProject,
				Key:                       engSeed.Maker(),
				KeyFingerprint:            intent.KeyFingerprint(engSeed.Config.KeyID),
				FloatingIPRetained:        true,
				RetainedFloatingIPUnknown: true,
				Sent:                      true,
				StartedAt:                 time.Date(2025, 12, 31, 23, 55, 0, 0, time.UTC),
			})
			if err != nil {
				t.Fatal(err)
			}
			intent.Hold(heldIn, history.Outcome{Result: history.Unknown, Kind: "VM", ResourceID: vmID, CleanupPending: true})
			heldID := heldIn.ID

			var mu sync.Mutex
			fipADeletes := 0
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
					delA := fipADeletes
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						rec.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(rec, `{"message":"vm not found"}`)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						fips := []map[string]any{}
						if delA == 0 {
							fips = append(fips, map[string]any{
								"id": fipA, "name": "evo-legacy-fip-vm", "ip_address": ipA, "state": "available",
							})
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": fips, "total": len(fips)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if delA > 0 {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `[{"message":"floating IP not found"}]`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"id": fipA, "name": "evo-legacy-fip-vm", "ip_address": ipA, "state": "available",
						})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/floating-ips/"+fipA:
						mu.Lock()
						fipADeletes++
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/security-groups":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			newProcess()
			switch sc.kind {
			case surfCLI:
				code, stdout, stderr := runCLI(t, "", "destroy", "--yes", "--json")
				if code != 0 {
					t.Fatalf("CLI destroy exit %d:\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
				}
				var out map[string]any
				if err := json.Unmarshal([]byte(stdout), &out); err != nil || out["cleanup_pending"] != true {
					t.Fatalf("CLI destroy want cleanup_pending=true, got err=%v stdout=%s", err, stdout)
				}
			case surfMCPOrdinary:
				reg := tools.New(toolEngine)
				reg.SetStateDir(w.dir)
				dTool, _ := reg.Lookup("destroy")
				ans, isErr := dTool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				var out map[string]any
				if isErr || json.Unmarshal([]byte(ans), &out) != nil || out["cleanup_pending"] != true {
					t.Fatalf("ordinary MCP destroy want cleanup_pending=true, got err=%v ans=%s", isErr, ans)
				}
			case surfMCPBound:
				reg := tools.New(toolEngine)
				reg.SetStateDir(w.dir)
				reg.SetProjectBound()
				reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
				dTool, _ := reg.Lookup("destroy")
				ans, isErr := dTool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				var errOut struct {
					Reason string `json:"reason"`
				}
				if !isErr || json.Unmarshal([]byte(ans), &errOut) != nil || errOut.Reason != "NOT_FOUND" {
					t.Fatalf("bound MCP destroy want H9 NOT_FOUND, got err=%v ans=%s", isErr, ans)
				}
				for _, leaked := range []string{"_bound_cleanup_pending", "_bound_absent_confirmed"} {
					if strings.Contains(ans, leaked) {
						t.Fatalf("bound MCP destroy leaked %s: %s", leaked, ans)
					}
				}
			}

			sfAfter, err := state.Read(statePath)
			if err != nil || sfAfter.ActiveDeployment() == nil || !sfAfter.ActiveDeployment().LegacyFloatingIPPending || sfAfter.ActiveDeployment().FloatingIPID != fipA {
				t.Fatalf("must preserve deployment with LegacyFloatingIPPending=true and FloatingIPID=%s, got sf=%+v err=%v", fipA, sfAfter, err)
			}
			pendAfter := intent.Pending(dir)
			if len(pendAfter) != 1 || pendAfter[0].ID != heldID || !pendAfter[0].Held || !pendAfter[0].FloatingIPRetained || !pendAfter[0].RetainedFloatingIPUnknown {
				t.Fatalf("must preserve original Held %s with Unknown=true, got %+v", heldID, pendAfter)
			}
			jAfter, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range jAfter.Lines {
				if l.IntentID == heldID && (l.Outcome == history.AlreadyDeleted || l.Outcome == history.Deleted) {
					t.Fatalf("wrote premature %s line for %s: %+v", l.Outcome, heldID, jAfter.Lines)
				}
			}
			hasLiveUnknown := false
			for _, l := range history.LiveByProject(jAfter.Lines) {
				if l.IntentID == heldID && l.Outcome == history.Unknown {
					hasLiveUnknown = true
				}
			}
			if !hasLiveUnknown {
				t.Fatalf("expected heldID %s to remain live unknown in history, got %+v", heldID, history.LiveByProject(jAfter.Lines))
			}
		})
	}
}

// When a Held destroy receipt carries BOTH a known retained address IDs=[B]
// AND Unknown=true, and a post-deletion ListFloatingIPs HTTP 200 returns only A
// (so B remains unresolved), CLI and MCP must NOT clear Unknown, must NOT
// retire the deployment record, must keep the original Held open with
// IDs=[B] and Unknown=true, must keep history live as unknown (never
// already_deleted), and must send 0 extra DELETEs on a subsequent repeat.
func TestDestroy_MixedHeldRetainedIDsAndUnknown_PreservedOnListOnlyA_CLIAndMCP(t *testing.T) {
	const (
		vmID = "00000019-abcd-4111-8111-00000000077a"
		fipA = "00000021-1111-4111-8111-00000000077a"
		fipB = "00000022-1111-4111-8111-00000000077b"
		ipA  = "192.0.2.247"
	)

	type surfaceKind int
	const (
		surfCLI surfaceKind = iota
		surfMCPOrdinary
		surfMCPBound
	)

	surfaces := []struct {
		name string
		kind surfaceKind
	}{
		{name: "cli", kind: surfCLI},
		{name: "mcp_ordinary", kind: surfMCPOrdinary},
		{name: "mcp_allow_project", kind: surfMCPBound},
	}

	for _, sc := range surfaces {
		t.Run(sc.name, func(t *testing.T) {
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
				e.Timings.DestroyPollInterval = 10 * time.Millisecond
				e.Timings.DestroyPollTimeout = 5 * time.Second
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			engSeed, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			statePath := state.DefaultPath(w.dir)
			sf := &state.File{
				Deployments: []state.DeploymentRecord{{
					ID:              "dep-mixed-held",
					VMID:            vmID,
					VMName:          "mixed-held-vm",
					VMIP:            ipA,
					FloatingIPID:    fipA,
					FloatingIPOwned: true,
					ProjectID:       pvProject,
					CreatedBy:       engSeed.Maker(),
					Status:          "destroying",
					CreatedAt:       time.Now().Add(-5 * time.Minute),
				}},
			}
			if err := state.Write(statePath, sf); err != nil {
				t.Fatal(err)
			}

			dir := intent.Dir(w.dir)
			heldIn, err := intent.Open(dir, intent.Intent{
				Tool:                      "destroy",
				Target:                    "vm_id=" + vmID,
				ProjectID:                 pvProject,
				Key:                       engSeed.Maker(),
				KeyFingerprint:            intent.KeyFingerprint(engSeed.Config.KeyID),
				FloatingIPRetained:        true,
				RetainedFloatingIPIDs:     []string{fipB},
				RetainedFloatingIPUnknown: true,
				Sent:                      true,
				StartedAt:                 time.Date(2025, 12, 31, 23, 55, 0, 0, time.UTC),
			})
			if err != nil {
				t.Fatal(err)
			}
			intent.Hold(heldIn, history.Outcome{Result: history.Unknown, Kind: "VM", ResourceID: vmID, CleanupPending: true})
			heldID := heldIn.ID

			var mu sync.Mutex
			vmDeletes, fipADeletes, fipBDeletes := 0, 0, 0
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
					delA := fipADeletes
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						rec.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(rec, `{"message":"vm not found"}`)
						return rec.Result(), nil
					case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
						mu.Lock()
						vmDeletes++
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNotFound)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						fips := []map[string]any{}
						if delA == 0 {
							fips = append(fips, map[string]any{
								"id": fipA, "name": "evo-mixed-held-vm", "ip_address": ipA, "state": "available",
							})
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": fips, "total": len(fips)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if delA > 0 {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `[{"message":"floating IP not found"}]`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"id": fipA, "name": "evo-mixed-held-vm", "ip_address": ipA, "state": "available",
						})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
						id := strings.TrimPrefix(p, "/api/v1/floating-ips/")
						mu.Lock()
						if id == fipA {
							fipADeletes++
						} else {
							fipBDeletes++
						}
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/security-groups":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			runOnce := func(label string) {
				newProcess()
				var raw string
				switch sc.kind {
				case surfCLI:
					code, stdout, stderr := runCLI(t, "", "destroy", "--yes", "--json")
					if code != 0 {
						t.Fatalf("%s CLI exit %d:\nstdout:\n%s\nstderr:\n%s", label, code, stdout, stderr)
					}
					raw = stdout
				case surfMCPOrdinary:
					reg := tools.New(toolEngine)
					reg.SetStateDir(w.dir)
					dTool, _ := reg.Lookup("destroy")
					ans, isErr := dTool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
					if isErr {
						t.Fatalf("%s ordinary MCP failed: %s", label, ans)
					}
					raw = ans
				case surfMCPBound:
					reg := tools.New(toolEngine)
					reg.SetStateDir(w.dir)
					reg.SetProjectBound()
					reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
					dTool, _ := reg.Lookup("destroy")
					ans, isErr := dTool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
					if isErr {
						t.Fatalf("%s bound MCP failed: %s", label, ans)
					}
					raw = ans
				}
				var out map[string]any
				if err := json.Unmarshal([]byte(raw), &out); err != nil || out["cleanup_pending"] != true {
					t.Fatalf("%s want cleanup_pending=true, got err=%v raw=%s", label, err, raw)
				}
				sfCur, err := state.Read(statePath)
				if err != nil || sfCur.ActiveDeployment() == nil || sfCur.ActiveDeployment().FloatingIPID != fipA {
					t.Fatalf("%s must preserve deployment with FIP A, got sf=%+v err=%v", label, sfCur, err)
				}
				pend := intent.Pending(dir)
				if len(pend) != 1 || pend[0].ID != heldID || !pend[0].Held || !pend[0].FloatingIPRetained ||
					!pend[0].RetainedFloatingIPUnknown || !slices.Equal(pend[0].RetainedFloatingIPIDs, []string{fipB}) {
					t.Fatalf("%s must keep original Held %s with IDs=[%s] and Unknown=true, got %+v", label, heldID, fipB, pend)
				}
				jCur, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, l := range jCur.Lines {
					if l.IntentID == heldID && (l.Outcome == history.AlreadyDeleted || l.Outcome == history.Deleted) {
						t.Fatalf("%s must not write %s into history for mixed Held %s: %+v", label, l.Outcome, heldID, jCur.Lines)
					}
				}
				hasLiveUnknown := false
				for _, l := range history.LiveByProject(jCur.Lines) {
					if l.IntentID == heldID && l.Outcome == history.Unknown {
						hasLiveUnknown = true
					}
				}
				if !hasLiveUnknown {
					t.Fatalf("%s expected heldID %s live unknown in history, got %+v", label, heldID, history.LiveByProject(jCur.Lines))
				}
			}

			// First retry releases A once, keeps B + Unknown preserved.
			runOnce("retry 1")
			mu.Lock()
			gotVM1, gotA1, gotB1 := vmDeletes, fipADeletes, fipBDeletes
			mu.Unlock()
			if gotVM1 != 0 || gotA1 != 1 || gotB1 != 0 {
				t.Fatalf("retry 1 DELETE counts: vm=%d (want 0) fipA=%d (want 1) fipB=%d (want 0)", gotVM1, gotA1, gotB1)
			}

			// Second retry must send 0 additional DELETEs while preserving everything.
			runOnce("retry 2")
			mu.Lock()
			gotVM2, gotA2, gotB2 := vmDeletes, fipADeletes, fipBDeletes
			mu.Unlock()
			if gotVM2 != 0 || gotA2 != 1 || gotB2 != 0 {
				t.Fatalf("retry 2 DELETE counts: vm=%d (want 0) fipA=%d (want 1) fipB=%d (want 0)", gotVM2, gotA2, gotB2)
			}
		})
	}
}

// End-to-end matrix for a deployment with known FloatingIPID=A attached to a VM
// interface: initial MCP destroy (--allow-project) returns deleting with 1 Held,
// VM disappears (total=0, GET 404), and ListFloatingIPs HTTP 200 returns two
// free addresses A and B in realistic Compute JSON formats. Covers both
// uncertain initial inventory (Unknown=true with free B shapes including
// evo-test, nat_gateway=false, and status=available) and complete initial
// inventory (Unknown=false with an evo-named B candidate vs an unrelated free B
// that settles cleanly with explicit cleanup_pending=false in both CLI and MCP).
func TestDestroy_InterfaceBoundFIPA_PostDeleteFreeFIPBMatrix_CLIAndMCP(t *testing.T) {
	const (
		vmID = "00000019-abcd-4111-8111-00000000078a"
		ifA  = "00000031-1111-4111-8111-00000000078a"
		sgID = "00000041-1111-4111-8111-00000000078a"
		fipA = "00000021-1111-4111-8111-00000000078a"
		fipB = "00000022-1111-4111-8111-00000000078b"
		ipA  = "192.0.2.248"
		ipB  = "192.0.2.249"
	)

	scenarios := []struct {
		name           string
		ifaceListOK    bool
		rowB           map[string]any
		wantPending    bool
		wantInitialUnk bool
	}{
		{
			name:           "unknown_with_free_evo_test_B",
			ifaceListOK:    false,
			rowB:           map[string]any{"id": fipB, "name": "evo-test", "ip_address": ipB, "state": "available", "vm": nil, "interface": nil, "nat_gateway": nil},
			wantPending:    true,
			wantInitialUnk: true,
		},
		{
			name:           "unknown_with_free_B_nat_gateway_false",
			ifaceListOK:    false,
			rowB:           map[string]any{"id": fipB, "name": "extra-free-b", "ip_address": ipB, "state": "available", "nat_gateway": false},
			wantPending:    true,
			wantInitialUnk: true,
		},
		{
			name:           "unknown_with_free_B_status_available_only",
			ifaceListOK:    false,
			rowB:           map[string]any{"id": fipB, "name": "extra-status-b", "ip_address": ipB, "status": "available"},
			wantPending:    true,
			wantInitialUnk: true,
		},
		{
			name:           "known_iface_with_post_delete_evo_named_B",
			ifaceListOK:    true,
			rowB:           map[string]any{"id": fipB, "name": "fip-" + vmID, "ip_address": ipB, "state": "available"},
			wantPending:    true,
			wantInitialUnk: false,
		},
		{
			name:           "known_iface_with_unrelated_free_B_settles_cleanly",
			ifaceListOK:    true,
			rowB:           map[string]any{"id": fipB, "name": "unrelated-free-b", "ip_address": ipB, "state": "available"},
			wantPending:    false,
			wantInitialUnk: false,
		},
	}

	surfaces := []struct {
		name  string
		isCLI bool
	}{
		{name: "cli_repeat", isCLI: true},
		{name: "mcp_repeat", isCLI: false},
	}

	for _, sfCase := range surfaces {
		for _, sc := range scenarios {
			runDestroyPollCase(t, sfCase.name+"/"+sc.name, func(t *testing.T) {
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
					e.Timings.DestroyPollInterval = 10 * time.Millisecond
					e.Timings.DestroyPollTimeout = 5 * time.Second
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prevEngine })

				engSeed, err := toolEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				statePath := state.DefaultPath(w.dir)
				sf := &state.File{
					Deployments: []state.DeploymentRecord{{
						ID:              "dep-f02b-matrix",
						VMID:            vmID,
						VMName:          "f02b-vm",
						VMIP:            ipA,
						FloatingIPID:    fipA,
						FloatingIPOwned: true,
						ProjectID:       pvProject,
						CreatedBy:       engSeed.Maker(),
						Status:          "active",
						CreatedAt:       time.Now(),
					}},
				}
				if err := state.Write(statePath, sf); err != nil {
					t.Fatal(err)
				}

				var mu sync.Mutex
				vmState := "running"
				vmDeletes, fipADeletes, fipBDeletes := 0, 0, 0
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
						st := vmState
						delA := fipADeletes
						mu.Unlock()
						switch {
						case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							items := []map[string]any{}
							if st != "gone" {
								items = append(items, map[string]any{
									"id": vmID, "name": "f02b-vm", "state": st,
									"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
									"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
									"interfaces": []any{map[string]any{
										"id": ifA, "name": "eth0", "type": "regular",
										"ip_address": "10.0.0.148", "primary": true, "state": "created",
										"floating_ip": map[string]any{"id": fipA, "name": "evo-f02b-vm", "ip_address": ipA, "state": "in_use"},
									}},
								})
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							if st == "gone" {
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `{"message":"vm not found"}`)
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"id": vmID, "name": "f02b-vm", "state": st, "floating_ip": ipA,
							})
							return rec.Result(), nil
						case r.Method == http.MethodDelete && p == "/api/v1/vms/"+vmID:
							mu.Lock()
							vmDeletes++
							vmState = "deleting"
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusAccepted)
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							fips := []map[string]any{}
							if delA == 0 {
								rowA := map[string]any{"id": fipA, "name": "evo-f02b-vm", "ip_address": ipA, "state": "available"}
								if st != "gone" {
									rowA["state"] = "in_use"
									rowA["interface"] = map[string]any{"id": ifA, "name": "eth0"}
								}
								fips = append(fips, rowA)
							}
							if st == "gone" {
								fips = append(fips, sc.rowB)
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": fips, "total": len(fips)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips/"+fipA:
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							if delA > 0 {
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `[{"message":"floating IP not found"}]`)
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"id": fipA, "name": "evo-f02b-vm", "ip_address": ipA, "state": "available",
							})
							return rec.Result(), nil
						case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
							id := strings.TrimPrefix(p, "/api/v1/floating-ips/")
							mu.Lock()
							if id == fipA {
								fipADeletes++
							} else {
								fipBDeletes++
							}
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusNoContent)
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/interfaces":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							if !sc.ifaceListOK {
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `{"message":"interfaces unavailable"}`)
								return rec.Result(), nil
							}
							items := []map[string]any{}
							if st != "gone" {
								items = append(items, map[string]any{
									"id": ifA, "name": "eth0", "ip_address": "10.0.0.148", "state": "created",
									"vm":              map[string]any{"id": vmID, "name": "f02b-vm", "state": st},
									"floating_ip":     map[string]any{"id": fipA, "name": "evo-f02b-vm", "ip_address": ipA, "state": "in_use"},
									"security_groups": []any{map[string]any{"id": sgID, "name": "default", "state": "created"}},
								})
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/security-groups":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				newBoundReg := func() *tools.Registry {
					reg := tools.New(toolEngine)
					reg.SetStateDir(w.dir)
					reg.SetProjectBound()
					reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
					reg.SetCallBudget(500 * time.Millisecond)
					return reg
				}

				// Step 1: initial MCP destroy -> deleting + 1 Held.
				reg1 := newBoundReg()
				dTool1, _ := reg1.Lookup("destroy")
				ans1, err1 := dTool1.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				var out1 map[string]any
				if err1 || json.Unmarshal([]byte(ans1), &out1) != nil || out1["status"] != "deleting" {
					t.Fatalf("step 1 want deleting, got err=%v text=%s", err1, ans1)
				}
				dir := intent.Dir(w.dir)
				pend1 := intent.Pending(dir)
				if len(pend1) != 1 || !pend1[0].Held || pend1[0].RetainedFloatingIPUnknown != sc.wantInitialUnk {
					t.Fatalf("step 1 want 1 Held (Unknown=%v), got %+v", sc.wantInitialUnk, pend1)
				}
				heldID := pend1[0].ID

				// Step 2: VM disappears; ListFloatingIPs 200 returns free A and B.
				mu.Lock()
				vmState = "gone"
				mu.Unlock()

				newProcess()
				var raw2 string
				if sfCase.isCLI {
					code, stdout, stderr := runDestroyCLI(t, "destroy", "--yes", "--json")
					if code != 0 {
						t.Fatalf("step 2 CLI exit %d:\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
					}
					raw2 = stdout
				} else {
					reg2 := newBoundReg()
					dTool2, _ := reg2.Lookup("destroy")
					ans2, err2 := dTool2.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
					if err2 {
						t.Fatalf("step 2 MCP failed: %s", ans2)
					}
					raw2 = ans2
				}
				var out2 map[string]any
				if err := json.Unmarshal([]byte(raw2), &out2); err != nil {
					t.Fatalf("parse step 2 JSON: %v\nraw=%s", err, raw2)
				}
				cpVal, hasCP := out2["cleanup_pending"]
				if !hasCP || cpVal != sc.wantPending {
					t.Fatalf("step 2 cleanup_pending=(%v, present=%v), want (%v, true)\nraw=%s", cpVal, hasCP, sc.wantPending, raw2)
				}

				mu.Lock()
				gotVM, gotA, gotB := vmDeletes, fipADeletes, fipBDeletes
				mu.Unlock()
				if gotVM != 1 || gotA != 1 || gotB != 0 {
					t.Fatalf("step 2 DELETE counts: vm=%d (want 1) fipA=%d (want 1) fipB=%d (want 0)", gotVM, gotA, gotB)
				}

				sf2, err := state.Read(statePath)
				if err != nil {
					t.Fatal(err)
				}
				pend2 := intent.Pending(dir)
				j2, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil {
					t.Fatal(err)
				}

				if sc.wantPending {
					if sf2.ActiveDeployment() == nil || sf2.ActiveDeployment().FloatingIPID != fipA {
						t.Fatalf("step 2 must preserve deployment with FIP A, got sf=%+v", sf2)
					}
					if len(pend2) != 1 || pend2[0].ID != heldID || !pend2[0].Held || !pend2[0].FloatingIPRetained || !pend2[0].RetainedFloatingIPUnknown {
						t.Fatalf("step 2 must keep original Held %s open with Unknown=true, got %+v", heldID, pend2)
					}
					for _, l := range j2.Lines {
						if l.IntentID == heldID && (l.Outcome == history.AlreadyDeleted || l.Outcome == history.Deleted) {
							t.Fatalf("step 2 wrote premature %s line for %s: %+v", l.Outcome, heldID, j2.Lines)
						}
					}
					hasLiveUnknown := false
					for _, l := range history.LiveByProject(j2.Lines) {
						if l.IntentID == heldID && l.Outcome == history.Unknown {
							hasLiveUnknown = true
						}
					}
					if !hasLiveUnknown {
						t.Fatalf("step 2 expected heldID %s live unknown in history, got %+v", heldID, history.LiveByProject(j2.Lines))
					}
				} else {
					if sf2.ActiveDeployment() != nil {
						t.Fatalf("step 2 must retire deployment on clean settle, got sf=%+v", sf2)
					}
					if len(pend2) != 0 {
						t.Fatalf("step 2 must close Held on clean settle, got %+v", pend2)
					}
					hasAlreadyDeleted := false
					for _, l := range j2.Lines {
						if l.IntentID == heldID && l.Outcome == history.AlreadyDeleted {
							hasAlreadyDeleted = true
						}
					}
					if !hasAlreadyDeleted {
						t.Fatalf("step 2 expected already_deleted in history for %s, got %+v", heldID, j2.Lines)
					}
				}
			})
		}
	}
}

func TestDestroy_MCPAllowProject_StateLockBusy_FailsClosedThenResolvesOrPreserves(t *testing.T) {
	const (
		vmID = "00000019-1111-4111-8111-000000000951"
	)

	unresolvedKinds := []struct {
		name string
		seed func(sf *state.File)
	}{
		{
			name: "lost_floating_ip",
			seed: func(sf *state.File) {
				sf.LostFloatingIPs = []state.LostFloatingIP{{
					Name:        "evo-lock-lost",
					ProjectID:   pvProject,
					VMID:        vmID,
					VMName:      "lock-vm",
					RequestedAt: time.Now().Add(-2 * time.Minute),
				}}
			},
		},
		{
			name: "legacy_floating_ip_pending",
			seed: func(sf *state.File) {
				sf.Deployments = []state.DeploymentRecord{{
					ID:                      "dep-lock-legacy",
					VMID:                    vmID,
					VMName:                  "lock-vm",
					ProjectID:               pvProject,
					Status:                  "destroying",
					LegacyFloatingIPPending: true,
					CreatedAt:               time.Now().Add(-2 * time.Minute),
				}}
			},
		},
	}

	for _, uk := range unresolvedKinds {
		t.Run(uk.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			engSeed, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			statePath := state.DefaultPath(w.dir)
			if err := state.Write(statePath, &state.File{Version: state.CurrentVersion, Deployments: []state.DeploymentRecord{}}); err != nil {
				t.Fatal(err)
			}

			dir := intent.Dir(w.dir)
			held, err := intent.Open(dir, intent.Intent{
				Tool:           "destroy",
				Target:         "vm_id=" + vmID,
				ProjectID:      pvProject,
				Key:            engSeed.Maker(),
				KeyFingerprint: intent.KeyFingerprint(engSeed.Config.KeyID),
				StartedAt:      clock.Now().Add(-3 * time.Minute),
				Sent:           true,
			})
			if err != nil {
				t.Fatal(err)
			}
			intent.Hold(held, history.Outcome{Result: history.Unknown, Kind: "VM", ResourceID: vmID, CleanupPending: true})

			inner := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "iam.api.cloud.ru" && r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/token" {
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(rec, `{"access_token":"test-token","expires_in":3600}`)
					return rec.Result(), nil
				}
				if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && (r.URL.Path == "/api/v1/vms" || r.URL.Path == "/api/v1.1/vms") {
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
					return rec.Result(), nil
				}
				return inner(r)
			}

			callBoundDestroy := func() (string, bool) {
				newProcess()
				reg := tools.New(toolEngine)
				reg.SetStateDir(w.dir)
				reg.SetProjectBound()
				reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
				dTool, _ := reg.Lookup("destroy")
				return dTool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			}

			assertNotFoundPublic := func(step, raw string, isErr bool) {
				t.Helper()
				var m map[string]any
				if !isErr || json.Unmarshal([]byte(raw), &m) != nil || m["reason"] != "NOT_FOUND" {
					t.Fatalf("%s: want public NOT_FOUND error, got err=%v raw=%s", step, isErr, raw)
				}
				for k := range m {
					if strings.HasPrefix(k, "_") && k != "_untrusted" {
						t.Fatalf("%s: internal field %q leaked in public response: %s", step, k, raw)
					}
				}
			}

			assertHeldOpenAndLiveUnknown := func(step string) {
				t.Helper()
				pend := intent.Pending(dir)
				if len(pend) != 1 || pend[0].ID != held.ID || !pend[0].Held {
					t.Fatalf("%s: want 1 original Held %s, got %+v", step, held.ID, pend)
				}
				j, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, l := range j.Lines {
					if l.IntentID == held.ID && (l.Outcome == history.AlreadyDeleted || l.Outcome == history.Deleted) {
						t.Fatalf("%s: unexpected terminal line %s for %s: %+v", step, l.Outcome, held.ID, j.Lines)
					}
				}
				liveUnknown := false
				for _, l := range history.LiveByProject(j.Lines) {
					if l.IntentID == held.ID && l.Outcome == history.Unknown {
						liveUnknown = true
					}
				}
				if !liveUnknown {
					t.Fatalf("%s: expected live unknown line for %s, got %+v", step, held.ID, history.LiveByProject(j.Lines))
				}
			}

			// Step 1: state.lock held -> --allow-project returns NOT_FOUND, preserves Held and live unknown.
			unlock, err := state.Lock(statePath)
			if err != nil {
				t.Fatalf("acquire state.lock: %v", err)
			}
			ans1, err1 := callBoundDestroy()
			assertNotFoundPublic("step 1 (state.lock held)", ans1, err1)
			assertHeldOpenAndLiveUnknown("step 1 (state.lock held)")

			// Step 2: unlock state.lock and seed unresolved address receipt -> still preserves Held and live unknown.
			unlock()
			unresolvedSF := &state.File{Version: state.CurrentVersion, Deployments: []state.DeploymentRecord{}}
			uk.seed(unresolvedSF)
			if err := state.Write(statePath, unresolvedSF); err != nil {
				t.Fatal(err)
			}
			ans2, err2 := callBoundDestroy()
			assertNotFoundPublic("step 2 (unresolved address receipt)", ans2, err2)
			assertHeldOpenAndLiveUnknown("step 2 (unresolved address receipt)")

			// Step 3: resolve state -> --allow-project still answers NOT_FOUND, closes Held, and writes terminal deleted line.
			if err := state.Write(statePath, &state.File{Version: state.CurrentVersion, Deployments: []state.DeploymentRecord{}}); err != nil {
				t.Fatal(err)
			}
			ans3, err3 := callBoundDestroy()
			assertNotFoundPublic("step 3 (resolved state)", ans3, err3)
			if pend3 := intent.Pending(dir); len(pend3) != 0 {
				t.Fatalf("step 3 (resolved state): expected Held closed, got %+v", pend3)
			}
			j3, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatal(err)
			}
			deletedCount := 0
			for _, l := range j3.Lines {
				if l.IntentID == held.ID && l.Outcome == history.Deleted {
					deletedCount++
				}
			}
			if deletedCount != 1 {
				t.Fatalf("step 3 (resolved state): want 1 deleted line for %s, got %d: %+v", held.ID, deletedCount, j3.Lines)
			}
			for _, l := range history.LiveByProject(j3.Lines) {
				if l.IntentID == held.ID {
					t.Fatalf("step 3 (resolved state): %s must not stay live in history: %+v", held.ID, j3.Lines)
				}
			}
		})
	}
}

func TestDestroy_MixedRetainedFIPMatrix_CLI_MCP_Bound(t *testing.T) {
	const (
		vmID      = "00000019-1111-4111-8111-000000000961"
		otherVMID = "00000019-1111-4111-8111-000000000969"
		fipA      = "00000021-abcd-4111-8111-000000000961"
		fipB      = "00000022-abcd-4111-8111-000000000962"
		fipFree   = "00000023-abcd-4111-8111-000000000963"
		ipA       = "192.0.2.161"
		ipB       = "192.0.2.162"
		ipFree    = "192.0.2.163"
	)

	surfaces := []struct {
		name  string
		isCLI bool
		bound bool
	}{
		{name: "cli", isCLI: true},
		{name: "mcp_unrestricted"},
		{name: "mcp_allow_project", bound: true},
	}

	matrix := []struct {
		name              string
		initIDs           []string
		initUnknown       bool
		listSafe          bool
		wantClosed        bool
		wantKeptIDs       []string
		wantKeptUnknown   bool
		wantDepRetired    bool
		wantCleanupPend   bool
		wantTermHistory   bool
		wantPreviewNoWarn bool
	}{
		{
			name:            "B_plus_Unknown_release_A_safe_list",
			initIDs:         []string{fipB},
			initUnknown:     true,
			listSafe:        true,
			wantClosed:      false,
			wantKeptIDs:     []string{fipB},
			wantKeptUnknown: true,
			wantDepRetired:  false,
			wantCleanupPend: true,
			wantTermHistory: false,
		},
		{
			name:              "A_plus_Unknown_release_A_safe_list",
			initIDs:           []string{strings.ToUpper(fipA)},
			initUnknown:       true,
			listSafe:          true,
			wantClosed:        true,
			wantDepRetired:    true,
			wantCleanupPend:   false,
			wantTermHistory:   true,
			wantPreviewNoWarn: true,
		},
		{
			name:            "A_and_B_plus_Unknown_release_A_safe_list",
			initIDs:         []string{strings.ToUpper(fipA), fipB},
			initUnknown:     true,
			listSafe:        true,
			wantClosed:      false,
			wantKeptIDs:     []string{fipB},
			wantKeptUnknown: true,
			wantDepRetired:  false,
			wantCleanupPend: true,
			wantTermHistory: false,
		},
		{
			name:            "A_plus_Unknown_release_A_unsafe_list",
			initIDs:         []string{strings.ToUpper(fipA)},
			initUnknown:     true,
			listSafe:        false,
			wantClosed:      false,
			wantKeptIDs:     nil,
			wantKeptUnknown: true,
			wantDepRetired:  false,
			wantCleanupPend: true,
			wantTermHistory: false,
		},
		{
			name:            "B_without_Unknown_release_A_safe_list",
			initIDs:         []string{fipB},
			initUnknown:     false,
			listSafe:        true,
			wantClosed:      false,
			wantKeptIDs:     []string{fipB},
			wantKeptUnknown: false,
			wantDepRetired:  true,
			wantCleanupPend: true,
			wantTermHistory: true,
		},
	}

	for _, sfCase := range surfaces {
		for _, tc := range matrix {
			t.Run(sfCase.name+"/"+tc.name, func(t *testing.T) {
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
					e.Timings.DestroyPollInterval = 10 * time.Millisecond
					e.Timings.DestroyPollTimeout = 5 * time.Second
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prevEngine })

				engSeed, err := toolEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				statePath := state.DefaultPath(w.dir)
				rec := state.DeploymentRecord{
					ID:              "dep-mixed-matrix",
					VMID:            vmID,
					VMName:          "mixed-vm",
					VMIP:            ipA,
					FloatingIPID:    fipA,
					FloatingIPOwned: true,
					ProjectID:       pvProject,
					CreatedBy:       engSeed.Maker(),
					Status:          "destroying",
					CreatedAt:       time.Now().Add(-4 * time.Minute),
				}
				if err := state.Write(statePath, &state.File{Deployments: []state.DeploymentRecord{rec}}); err != nil {
					t.Fatal(err)
				}

				dir := intent.Dir(w.dir)
				held, err := intent.Open(dir, intent.Intent{
					Tool:                      "destroy",
					Target:                    "vm_id=" + vmID,
					ProjectID:                 pvProject,
					Key:                       engSeed.Maker(),
					KeyFingerprint:            intent.KeyFingerprint(engSeed.Config.KeyID),
					StartedAt:                 clock.Now().Add(-3 * time.Minute),
					Sent:                      true,
					FloatingIPRetained:        true,
					RetainedFloatingIPIDs:     slices.Clone(tc.initIDs),
					RetainedFloatingIPUnknown: tc.initUnknown,
				})
				if err != nil {
					t.Fatal(err)
				}
				intent.Hold(held, history.Outcome{Result: history.Unknown, Kind: "VM", ResourceID: vmID, CleanupPending: true})

				var mu sync.Mutex
				fipAReleased := false
				fipADeletes := 0
				fipBDeletes := 0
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
						switch {
						case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						case r.Method == http.MethodGet && strings.EqualFold(p, "/api/v1/vms/"+vmID):
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"message":"vm not found"}`)
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							mu.Lock()
							aGone := fipAReleased
							mu.Unlock()
							items := []map[string]any{
								{
									"id": fipB, "name": "other-vm-fip", "ip_address": ipB, "state": "in_use",
									"vm": map[string]any{"id": otherVMID, "name": "other-vm", "state": "running"},
								},
							}
							if !aGone {
								items = append(items, map[string]any{
									"id": fipA, "name": "evo-mixed-vm", "ip_address": ipA, "state": "available",
								})
							}
							if !tc.listSafe {
								items = append(items, map[string]any{
									"id": fipFree, "name": "free-extra", "ip_address": ipFree, "state": "available",
								})
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
							return rec.Result(), nil
						case r.Method == http.MethodGet && strings.EqualFold(p, "/api/v1/floating-ips/"+fipA):
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							mu.Lock()
							aGone := fipAReleased
							mu.Unlock()
							if aGone {
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `[{"message":"floating IP not found"}]`)
								return rec.Result(), nil
							}
							_ = json.NewEncoder(rec).Encode(map[string]any{
								"id": fipA, "name": "evo-mixed-vm", "ip_address": ipA, "state": "available",
							})
							return rec.Result(), nil
						case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
							id := strings.TrimPrefix(p, "/api/v1/floating-ips/")
							mu.Lock()
							if strings.EqualFold(id, fipA) {
								fipADeletes++
								fipAReleased = true
							} else {
								fipBDeletes++
							}
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.WriteHeader(http.StatusNoContent)
							return rec.Result(), nil
						case r.Method == http.MethodGet && p == "/api/v1/security-groups":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				newReg := func() *tools.Registry {
					reg := tools.New(toolEngine)
					reg.SetStateDir(w.dir)
					if sfCase.bound {
						reg.SetProjectBound()
						reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
					}
					return reg
				}

				// Preview check on MCP (confirmed:false) before execution.
				if !sfCase.isCLI && tc.wantPreviewNoWarn {
					newProcess()
					regPrev := newReg()
					dPrev, _ := regPrev.Lookup("destroy")
					prevAns, _ := dPrev.Handler(context.Background(), map[string]any{"vm_id": vmID})
					var prevOut map[string]any
					if json.Unmarshal([]byte(prevAns), &prevOut) != nil || prevOut["status"] != "confirmation_required" {
						t.Fatalf("preview want confirmation_required, got %s", prevAns)
					}
					if _, hasWarn := prevOut["warning"]; hasWarn {
						t.Fatalf("preview for [A]+Unknown with safe list must not carry stale retained warning: %s", prevAns)
					}
				}

				// Execute destroy.
				newProcess()
				var raw string
				if sfCase.isCLI {
					code, stdout, stderr := runCLI(t, "", "destroy", "--yes", "--json")
					if code != 0 {
						t.Fatalf("CLI destroy exit %d:\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
					}
					raw = stdout
				} else {
					regExec := newReg()
					dExec, _ := regExec.Lookup("destroy")
					ans, isErr := dExec.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
					if isErr {
						t.Fatalf("MCP destroy failed: %s", ans)
					}
					raw = ans
				}

				var out map[string]any
				if err := json.Unmarshal([]byte(raw), &out); err != nil {
					t.Fatalf("parse destroy JSON: %v\nraw=%s", err, raw)
				}
				if gotCP, ok := out["cleanup_pending"].(bool); !ok || gotCP != tc.wantCleanupPend {
					t.Fatalf("cleanup_pending=(%v, %v), want %v\nraw=%s", out["cleanup_pending"], ok, tc.wantCleanupPend, raw)
				}

				mu.Lock()
				gotA, gotB := fipADeletes, fipBDeletes
				mu.Unlock()
				if gotA != 1 || gotB != 0 {
					t.Fatalf("DELETE counts: fipA=%d (want 1) fipB=%d (want 0)", gotA, gotB)
				}

				sfAfter, err := state.Read(statePath)
				if err != nil {
					t.Fatal(err)
				}
				if tc.wantDepRetired {
					if sfAfter.ActiveDeployment() != nil {
						t.Fatalf("expected deployment retired, got %+v", sfAfter)
					}
				} else {
					if sfAfter.ActiveDeployment() == nil || sfAfter.ActiveDeployment().VMID != vmID {
						t.Fatalf("expected deployment kept for vm %s, got %+v", vmID, sfAfter)
					}
				}

				pend := intent.Pending(dir)
				if tc.wantClosed {
					if len(pend) != 0 {
						t.Fatalf("expected Held closed, got %+v", pend)
					}
				} else {
					if len(pend) != 1 || pend[0].ID != held.ID || !pend[0].Held || !pend[0].FloatingIPRetained ||
						pend[0].RetainedFloatingIPUnknown != tc.wantKeptUnknown || !slices.Equal(pend[0].RetainedFloatingIPIDs, tc.wantKeptIDs) {
						t.Fatalf("want 1 Held %s (IDs=%v Unknown=%v), got %+v", held.ID, tc.wantKeptIDs, tc.wantKeptUnknown, pend)
					}
				}

				j, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil {
					t.Fatal(err)
				}
				if tc.wantTermHistory {
					adCount := 0
					for _, l := range j.Lines {
						if l.IntentID == held.ID && l.Outcome == history.AlreadyDeleted {
							adCount++
						}
					}
					if adCount != 1 {
						t.Fatalf("want 1 already_deleted line for %s, got %d: %+v", held.ID, adCount, j.Lines)
					}
					for _, l := range history.LiveByProject(j.Lines) {
						if l.IntentID == held.ID {
							t.Fatalf("expected %s not live in history, got %+v", held.ID, j.Lines)
						}
					}
				} else {
					for _, l := range j.Lines {
						if l.IntentID == held.ID && (l.Outcome == history.AlreadyDeleted || l.Outcome == history.Deleted) {
							t.Fatalf("unexpected premature terminal line %s for %s: %+v", l.Outcome, held.ID, j.Lines)
						}
					}
					liveUnknown := false
					for _, l := range history.LiveByProject(j.Lines) {
						if l.IntentID == held.ID && l.Outcome == history.Unknown {
							liveUnknown = true
						}
					}
					if !liveUnknown {
						t.Fatalf("expected live unknown line for %s, got %+v", held.ID, history.LiveByProject(j.Lines))
					}
				}
			})
		}
	}
}

func TestDestroy_ReleaseIPFalse_MixedAUnknown_ThenRetryReleaseA_CleanClose(t *testing.T) {
	const (
		vmID  = "00000019-1111-4111-8111-000000000971"
		ifA   = "00000031-1111-4111-8111-000000000971"
		fipA  = "00000021-abcd-4111-8111-000000000971"
		ipA   = "192.0.2.171"
		other = "00000019-1111-4111-8111-000000000979"
		fipO  = "00000022-abcd-4111-8111-000000000979"
		ipO   = "192.0.2.179"
	)

	modes := []struct {
		name     string
		bound    bool
		retryCLI bool
	}{
		{name: "mcp_unrestricted"},
		{name: "mcp_allow_project", bound: true},
		{name: "cli_retry", retryCLI: true},
	}

	for _, mode := range modes {
		runDestroyPollCase(t, mode.name, func(t *testing.T) {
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
				e.Timings.DestroyPollInterval = 10 * time.Millisecond
				e.Timings.DestroyPollTimeout = 5 * time.Second
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			engSeed, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			statePath := state.DefaultPath(w.dir)
			rec := state.DeploymentRecord{
				ID:              "dep-relip-false-a-unk",
				VMID:            vmID,
				VMName:          "relip-vm",
				VMIP:            ipA,
				FloatingIPID:    fipA,
				FloatingIPOwned: true,
				ProjectID:       pvProject,
				CreatedBy:       engSeed.Maker(),
				Status:          "active",
				CreatedAt:       time.Now(),
			}
			if err := state.Write(statePath, &state.File{Deployments: []state.DeploymentRecord{rec}}); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			vmState := "running"
			fipListFail := true
			fipAReleased := false
			fipADeletes := 0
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
					st := vmState
					listFail := fipListFail
					aGone := fipAReleased
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						items := []map[string]any{}
						if st != "gone" {
							items = append(items, map[string]any{
								"id": vmID, "name": "relip-vm", "state": st,
								"floating_ip":       ipA,
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
								"interfaces": []any{map[string]any{
									"id": ifA, "name": "eth0", "type": "regular",
									"ip_address": "10.0.0.171", "primary": true, "state": "created",
									"floating_ip": map[string]any{"id": fipA, "name": "evo-relip-vm", "ip_address": ipA, "state": "in_use"},
								}},
							})
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && strings.EqualFold(p, "/api/v1/vms/"+vmID):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if st == "gone" {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"message":"vm not found"}`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"id": vmID, "name": "relip-vm", "state": st, "floating_ip": ipA,
						})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && strings.EqualFold(p, "/api/v1/vms/"+vmID):
						mu.Lock()
						vmState = "deleting"
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusAccepted)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if listFail {
							rec.WriteHeader(http.StatusInternalServerError)
							_, _ = io.WriteString(rec, `{"message":"fip list failed"}`)
							return rec.Result(), nil
						}
						items := []map[string]any{
							{
								"id": fipO, "name": "other-vm-fip", "ip_address": ipO, "state": "in_use",
								"vm": map[string]any{"id": other, "name": "other-vm", "state": "running"},
							},
						}
						if !aGone {
							items = append(items, map[string]any{
								"id": fipA, "name": "evo-relip-vm", "ip_address": ipA, "state": "available",
							})
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{"items": items, "total": len(items)})
						return rec.Result(), nil
					case r.Method == http.MethodGet && strings.EqualFold(p, "/api/v1/floating-ips/"+fipA):
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if aGone {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `[{"message":"floating IP not found"}]`)
							return rec.Result(), nil
						}
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"id": fipA, "name": "evo-relip-vm", "ip_address": ipA, "state": "available",
						})
						return rec.Result(), nil
					case r.Method == http.MethodDelete && strings.EqualFold(p, "/api/v1/floating-ips/"+fipA):
						mu.Lock()
						fipADeletes++
						fipAReleased = true
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && p == "/api/v1/security-groups":
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			newReg := func(budget time.Duration) *tools.Registry {
				reg := tools.New(toolEngine)
				reg.SetStateDir(w.dir)
				if mode.bound {
					reg.SetProjectBound()
					reg.SetProjectPolicy(projectscope.New([]string{pvProject}))
				}
				if budget > 0 {
					reg.SetCallBudget(budget)
				}
				return reg
			}

			// Step 1: release_ip=false while ListFloatingIPs fails -> produces Held [A] + Unknown.
			reg1 := newReg(300 * time.Millisecond)
			d1, _ := reg1.Lookup("destroy")
			ans1, err1 := d1.Handler(context.Background(), map[string]any{"vm_id": vmID, "release_ip": false, "confirmed": true})
			var out1 map[string]any
			if err1 || json.Unmarshal([]byte(ans1), &out1) != nil || out1["status"] != "deleting" {
				t.Fatalf("step 1 want deleting, got err=%v text=%s", err1, ans1)
			}
			dir := intent.Dir(w.dir)
			pend1 := intent.Pending(dir)
			if len(pend1) != 1 || !pend1[0].Held || !pend1[0].FloatingIPRetained || !pend1[0].RetainedFloatingIPUnknown || !slices.Equal(pend1[0].RetainedFloatingIPIDs, []string{fipA}) {
				t.Fatalf("step 1 want 1 Held [A]+Unknown, got %+v", pend1)
			}
			heldID := pend1[0].ID

			// Step 2: VM is gone and ListFloatingIPs recovers (safe list) -> retry with release_ip=true releases A and closes cleanly.
			mu.Lock()
			vmState = "gone"
			fipListFail = false
			mu.Unlock()

			newProcess()
			var raw2 string
			if mode.retryCLI {
				code, stdout, stderr := runDestroyCLI(t, "destroy", "--yes", "--json")
				if code != 0 {
					t.Fatalf("step 2 CLI exit %d:\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
				}
				raw2 = stdout
			} else {
				reg2 := newReg(5 * time.Second)
				d2, _ := reg2.Lookup("destroy")
				ans2, err2 := d2.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				if err2 {
					t.Fatalf("step 2 MCP failed: %s", ans2)
				}
				raw2 = ans2
			}
			var out2 map[string]any
			if err := json.Unmarshal([]byte(raw2), &out2); err != nil {
				t.Fatalf("parse step 2 JSON: %v\nraw=%s", err, raw2)
			}
			if gotCP, ok := out2["cleanup_pending"].(bool); !ok || gotCP {
				t.Fatalf("step 2 want cleanup_pending=false, got %v (raw=%s)", out2["cleanup_pending"], raw2)
			}
			if !mode.retryCLI && out2["status"] != "already_deleted" {
				t.Fatalf("step 2 MCP want status=already_deleted, got %v (raw=%s)", out2["status"], raw2)
			}

			mu.Lock()
			gotADel := fipADeletes
			mu.Unlock()
			if gotADel != 1 {
				t.Fatalf("step 2 want 1 FIP A DELETE, got %d", gotADel)
			}
			sf2, err := state.Read(statePath)
			if err != nil || sf2.ActiveDeployment() != nil {
				t.Fatalf("step 2 must retire deployment, sf=%+v err=%v", sf2, err)
			}
			if pend2 := intent.Pending(dir); len(pend2) != 0 {
				t.Fatalf("step 2 must close Held [A]+Unknown receipt, got %+v", pend2)
			}
			j2, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatal(err)
			}
			adCount := 0
			for _, l := range j2.Lines {
				if l.IntentID == heldID && l.Outcome == history.AlreadyDeleted {
					adCount++
				}
			}
			if adCount != 1 {
				t.Fatalf("step 2 want 1 already_deleted line for %s, got %d: %+v", heldID, adCount, j2.Lines)
			}
			for _, l := range history.LiveByProject(j2.Lines) {
				if l.IntentID == heldID {
					t.Fatalf("step 2 %s must not remain live in history: %+v", heldID, j2.Lines)
				}
			}
		})
	}
}

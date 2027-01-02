// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

type networkDryRunAPI struct {
	writes      int
	polls       int
	ops         map[string]map[string]any
	dnsListed   []map[string]any
	routeListed []map[string]any
	natListed   []map[string]any
}

func (a *networkDryRunAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	out := httptest.NewRecorder()
	out.Header().Set("Content-Type", "application/json")
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		a.writes++
		out.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(out, `{"message":"unexpected mutating request in dry-run test"}`)
		return out.Result(), nil
	}
	path := req.URL.Path
	switch {
	case strings.HasPrefix(path, "/v1/operations/") || strings.HasPrefix(path, "/v1/vpcs/operations/"):
		a.polls++
		id := filepath.Base(path)
		op, ok := a.ops[id]
		if !ok {
			out.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(out, `{"message":"operation not found"}`)
			break
		}
		_ = json.NewEncoder(out).Encode(op)
	case path == "/v1/publicZones":
		_ = json.NewEncoder(out).Encode(map[string]any{
			"zones": []map[string]any{{"id": receiptZone, "domain": "east.example.", "projectId": raProject}},
		})
	case path == "/v1/privateZones":
		_, _ = io.WriteString(out, `{"zones":[]}`)
	case path == "/v1/publicRecordsSole":
		records := a.dnsListed
		if records == nil {
			records = []map[string]any{}
		}
		_ = json.NewEncoder(out).Encode(map[string]any{"records": records})
	case strings.HasPrefix(path, "/v1/publicRecordsSole/"):
		out.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(out, `{"message":"record not found"}`)
	case path == "/v1/vpcs/"+faultVPC:
		_ = json.NewEncoder(out).Encode(map[string]any{"id": faultVPC, "projectId": raProject})
	case strings.HasSuffix(path, "/routes/static"):
		routes := a.routeListed
		if routes == nil {
			routes = []map[string]any{}
		}
		_ = json.NewEncoder(out).Encode(map[string]any{"routes": routes})
	case path == "/api/v1/nat-gateways":
		items := a.natListed
		if items == nil {
			items = []map[string]any{}
		}
		_ = json.NewEncoder(out).Encode(map[string]any{"items": items, "total": len(items)})
	default:
		out.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(out, `{"message":"not found"}`)
	}
	return out.Result(), nil
}

func seedMadeReceipt(t *testing.T, dir string, eng *engine.Engine, mc madeCall) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mc.ProjectID = eng.Config.ProjectID
	mc.Key = eng.Maker()
	mc.KeyFingerprint = makerFingerprint(eng)
	if mc.OperationID != "" {
		mc.OperationMAC = mc.operationMAC(eng)
	}
	if mc.CreateDoneAt != 0 {
		mc.CreateDoneMAC = mc.createDoneMAC(eng)
	}
	if mc.DeleteOperation != "" || mc.DeleteStartedAt != 0 {
		mc.DeleteMAC = mc.deleteMAC(eng)
	}
	data, err := json.Marshal(mc)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, networkMadeKey(mc))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertNoNewCreateLocks(t *testing.T, label string, before, after map[string][]byte) {
	t.Helper()
	for k := range after {
		base := filepath.Base(k)
		if strings.HasPrefix(base, "create-") && strings.HasSuffix(base, ".lock") {
			if _, existed := before[k]; !existed {
				t.Errorf("%s: created unexpected create lock %q", label, k)
			}
		}
	}
}

// Polling dns_operation or vpc_operation with Caller{DryRun: true} must never
// acquire intent.LockCreate (no create-*.lock) or mutate/delete intents/made
// receipts on create completion, delete completion, or delete failure; SNAT
// read/preview with Caller{DryRun: true} must likewise keep intents untouched.
func TestNetworkDryRun_OperationPollDoesNotMutateMadeOrCreateLock(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	restore := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = restore })

	const createOp = "00000000-0000-4000-8000-0000000000c1"
	const deleteOp = "00000000-0000-4000-8000-0000000000d1"
	const resID = "00000000-0000-4000-8000-0000000000e1"

	families := []struct {
		name       string
		createTool string
		opTool     string
		resName    string
		target     string
	}{
		{
			name:       "dns",
			createTool: "dns_record_create",
			opTool:     "dns_operation",
			resName:    "www.east.example.\x00a",
			target:     "zone_id=" + receiptZone,
		},
		{
			name:       "vpc_route",
			createTool: "vpc_route_create",
			opTool:     "vpc_operation",
			resName:    "192.0.2.0/24",
			target:     "vpc_id=" + faultVPC,
		},
	}

	branches := []struct {
		name     string
		opID     string
		opResp   map[string]any
		seed     func(createTool, opTool, resName, target string) madeCall
		verifyOp func(t *testing.T, receiptPath string)
	}{
		{
			name:   "create_succeeded",
			opID:   createOp,
			opResp: map[string]any{"id": createOp, "done": true, "resource_id": resID, "resourceId": resID},
			seed: func(createTool, opTool, resName, target string) madeCall {
				return madeCall{
					Tool:        createTool,
					Name:        resName,
					Target:      target,
					OperationID: createOp,
					Next:        opTool,
					NextArgs:    map[string]any{"operation_id": createOp},
					StartedAt:   now.Add(-time.Minute),
				}
			},
			verifyOp: func(t *testing.T, receiptPath string) {
				t.Helper()
				data, err := os.ReadFile(receiptPath)
				if err != nil {
					t.Fatalf("normal poll should keep updated receipt: %v", err)
				}
				var mc madeCall
				if err := json.Unmarshal(data, &mc); err != nil {
					t.Fatal(err)
				}
				if mc.ID != resID || mc.CreateDoneAt == 0 || len(mc.CreateDoneMAC) == 0 {
					t.Fatalf("normal create_succeeded poll did not record completion: %+v", mc)
				}
			},
		},
		{
			name:   "delete_succeeded",
			opID:   deleteOp,
			opResp: map[string]any{"id": deleteOp, "done": true, "resource_id": resID, "resourceId": resID},
			seed: func(createTool, opTool, resName, target string) madeCall {
				return madeCall{
					Tool:            createTool,
					Name:            resName,
					Target:          target,
					ID:              resID,
					OperationID:     createOp,
					DeleteOperation: deleteOp,
					DeleteStartedAt: now.Add(-30 * time.Second).UnixNano(),
					Next:            opTool,
					NextArgs:        map[string]any{"operation_id": createOp},
					StartedAt:       now.Add(-time.Minute),
				}
			},
			verifyOp: func(t *testing.T, receiptPath string) {
				t.Helper()
				if _, err := os.Stat(receiptPath); !os.IsNotExist(err) {
					t.Fatalf("normal delete_succeeded poll should retire receipt, stat err=%v", err)
				}
			},
		},
		{
			name:   "delete_failed",
			opID:   deleteOp,
			opResp: map[string]any{"id": deleteOp, "done": true, "resource_id": resID, "resourceId": resID, "error": map[string]any{"code": 9, "message": "failed"}},
			seed: func(createTool, opTool, resName, target string) madeCall {
				return madeCall{
					Tool:            createTool,
					Name:            resName,
					Target:          target,
					ID:              resID,
					OperationID:     createOp,
					DeleteOperation: deleteOp,
					DeleteStartedAt: now.Add(-30 * time.Second).UnixNano(),
					Next:            opTool,
					NextArgs:        map[string]any{"operation_id": createOp},
					StartedAt:       now.Add(-time.Minute),
				}
			},
			verifyOp: func(t *testing.T, receiptPath string) {
				t.Helper()
				data, err := os.ReadFile(receiptPath)
				if err != nil {
					t.Fatalf("normal delete_failed poll should keep rolled-back receipt: %v", err)
				}
				var mc madeCall
				if err := json.Unmarshal(data, &mc); err != nil {
					t.Fatal(err)
				}
				if mc.DeleteOperation != "" || len(mc.DeleteMAC) != 0 {
					t.Fatalf("normal delete_failed poll should roll back DeleteOperation/DeleteMAC: %+v", mc)
				}
			},
		},
	}

	for _, fam := range families {
		for _, br := range branches {
			t.Run(fam.name+"/"+br.name, func(t *testing.T) {
				api := &networkDryRunAPI{ops: map[string]map[string]any{br.opID: br.opResp}}
				r := waitingRegistry(t, api)
				eng, err := r.newEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				root, _ := r.stateDir()
				intentsDir := intent.Dir(root)
				receiptPath := seedMadeReceipt(t, MadeDir(root), eng, br.seed(fam.createTool, fam.opTool, fam.resName, fam.target))
				before := snapshotDirBytes(t, intentsDir)

				out, text, failed := callNamedDryRun(t, r, fam.opTool, map[string]any{"operation_id": br.opID})
				if failed || out["id"] != br.opID || out["done"] != true || api.writes != 0 || api.polls == 0 {
					t.Fatalf("dry-run %s failed=%v writes=%d polls=%d text=%s", fam.opTool, failed, api.writes, api.polls, text)
				}
				after := snapshotDirBytes(t, intentsDir)
				assertSnapshotUnchanged(t, fam.name+"/"+br.name+"/dry-run", before, after)
				assertNoNewCreateLocks(t, fam.name+"/"+br.name+"/dry-run", before, after)

				// Normal mode without DryRun still performs the receipt update/retirement.
				out, text, failed = callNamed(t, r, fam.opTool, map[string]any{"operation_id": br.opID})
				if failed || out["id"] != br.opID || api.writes != 0 {
					t.Fatalf("normal %s failed=%v writes=%d text=%s", fam.opTool, failed, api.writes, text)
				}
				br.verifyOp(t, receiptPath)
			})
		}
	}

	t.Run("snat_list_and_create_dry_run_preserve_observed_receipt", func(t *testing.T) {
		const zoneID = "00000000-0000-4000-8000-0000000000z1"
		api := &networkDryRunAPI{
			natListed: []map[string]any{{
				"id":                resID,
				"name":              "nat-dryrun",
				"status":            "ACTIVE",
				"nat_type":          provision.NATTypePublicSNAT,
				"availability_zone": map[string]any{"id": zoneID, "name": "ru.AZ-1"},
			}},
		}
		r := waitingRegistry(t, api)
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}
		root, _ := r.stateDir()
		intentsDir := intent.Dir(root)
		seedMadeReceipt(t, readyGatewayDir(root), eng, madeCall{
			Tool:      "snat_create",
			Name:      "nat-dryrun",
			Target:    "availability_zone_id=" + zoneID,
			ID:        resID,
			Next:      "snat_list",
			StartedAt: now.Add(-time.Minute),
		})
		before := snapshotDirBytes(t, intentsDir)

		_, text, failed := callNamedDryRun(t, r, "snat_list", map[string]any{})
		if failed || api.writes != 0 {
			t.Fatalf("dry-run snat_list failed=%v writes=%d text=%s", failed, api.writes, text)
		}
		after := snapshotDirBytes(t, intentsDir)
		assertSnapshotUnchanged(t, "snat_list/dry-run", before, after)
		assertNoNewCreateLocks(t, "snat_list/dry-run", before, after)

		_, text, _ = callNamedDryRun(t, r, "snat_create", map[string]any{"name": "nat-dryrun", "availability_zone_id": zoneID})
		if api.writes != 0 {
			t.Fatalf("dry-run snat_create writes=%d text=%s", api.writes, text)
		}
		after = snapshotDirBytes(t, intentsDir)
		assertSnapshotUnchanged(t, "snat_create/dry-run", before, after)
		assertNoNewCreateLocks(t, "snat_create/dry-run", before, after)
	})
}

// Calling dns_record_delete, vpc_route_delete, or snat_delete when the target
// is already_deleted with Caller{DryRun: true} must never acquire
// intent.LockCreate (0 create-*.lock) or modify/delete intents/made or
// intents/observed receipts — including refused DeleteOperation rollback and
// receipt retirement branches.
func TestNetworkDryRun_AlreadyDeletedDoesNotMutateMadeOrCreateLock(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	restore := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = restore })

	const createOp = "00000000-0000-4000-8000-0000000000c2"
	const deleteOp = "00000000-0000-4000-8000-0000000000d2"
	const resID = "00000000-0000-4000-8000-0000000000e2"
	const zoneID = "00000000-0000-4000-8000-0000000000z2"

	cases := []struct {
		name       string
		deleteTool string
		args       map[string]any
		dirFn      func(root string) string
		ops        map[string]map[string]any
		seed       madeCall
		verifyNorm func(t *testing.T, receiptPath string)
	}{
		{
			name:       "dns_record_delete/retire_completed_create",
			deleteTool: "dns_record_delete",
			args:       map[string]any{"record_id": resID, "type": "public"},
			dirFn:      MadeDir,
			seed: madeCall{
				Tool:         "dns_record_create",
				Name:         "www.east.example.\x00a",
				Target:       "zone_id=" + receiptZone,
				ID:           resID,
				OperationID:  createOp,
				CreateDoneAt: now.Add(-(madeListGrace + time.Minute)).UnixNano(),
				Next:         "dns_operation",
				NextArgs:     map[string]any{"operation_id": createOp},
				StartedAt:    now.Add(-(madeListGrace + 2*time.Minute)),
			},
			verifyNorm: func(t *testing.T, receiptPath string) {
				t.Helper()
				if _, err := os.Stat(receiptPath); !os.IsNotExist(err) {
					t.Fatalf("normal dns_record_delete already_deleted should retire receipt, stat err=%v", err)
				}
			},
		},
		{
			name:       "dns_record_delete/refused_delete_operation",
			deleteTool: "dns_record_delete",
			args:       map[string]any{"record_id": resID, "type": "public"},
			dirFn:      MadeDir,
			ops: map[string]map[string]any{
				deleteOp: {"id": deleteOp, "done": true, "resource_id": resID, "resourceId": resID, "error": map[string]any{"code": 9, "message": "failed"}},
			},
			seed: madeCall{
				Tool:            "dns_record_create",
				Name:            "www.east.example.\x00a",
				Target:          "zone_id=" + receiptZone,
				ID:              resID,
				OperationID:     createOp,
				DeleteOperation: deleteOp,
				DeleteStartedAt: now.Add(-30 * time.Second).UnixNano(),
				Next:            "dns_operation",
				NextArgs:        map[string]any{"operation_id": createOp},
				StartedAt:       now.Add(-time.Minute),
			},
			verifyNorm: func(t *testing.T, receiptPath string) {
				t.Helper()
				data, err := os.ReadFile(receiptPath)
				if err != nil {
					t.Fatalf("normal dns_record_delete refused op should keep rolled-back receipt: %v", err)
				}
				var mc madeCall
				if err := json.Unmarshal(data, &mc); err != nil {
					t.Fatal(err)
				}
				if mc.DeleteOperation != "" || len(mc.DeleteMAC) != 0 {
					t.Fatalf("normal dns_record_delete refused op should clear DeleteOperation/DeleteMAC: %+v", mc)
				}
			},
		},
		{
			name:       "vpc_route_delete/retire_completed_create",
			deleteTool: "vpc_route_delete",
			args:       map[string]any{"vpc_id": faultVPC, "route_id": resID},
			dirFn:      MadeDir,
			seed: madeCall{
				Tool:         "vpc_route_create",
				Name:         "192.0.2.0/24",
				Target:       "vpc_id=" + faultVPC,
				ID:           resID,
				OperationID:  createOp,
				CreateDoneAt: now.Add(-(madeListGrace + time.Minute)).UnixNano(),
				Next:         "vpc_operation",
				NextArgs:     map[string]any{"operation_id": createOp},
				StartedAt:    now.Add(-(madeListGrace + 2*time.Minute)),
			},
			verifyNorm: func(t *testing.T, receiptPath string) {
				t.Helper()
				if _, err := os.Stat(receiptPath); !os.IsNotExist(err) {
					t.Fatalf("normal vpc_route_delete already_deleted should retire receipt, stat err=%v", err)
				}
			},
		},
		{
			name:       "vpc_route_delete/refused_delete_operation",
			deleteTool: "vpc_route_delete",
			args:       map[string]any{"vpc_id": faultVPC, "route_id": resID},
			dirFn:      MadeDir,
			ops: map[string]map[string]any{
				deleteOp: {"id": deleteOp, "done": true, "resource_id": resID, "resourceId": resID, "error": map[string]any{"code": 9, "message": "failed"}},
			},
			seed: madeCall{
				Tool:            "vpc_route_create",
				Name:            "192.0.2.0/24",
				Target:          "vpc_id=" + faultVPC,
				ID:              resID,
				OperationID:     createOp,
				DeleteOperation: deleteOp,
				DeleteStartedAt: now.Add(-30 * time.Second).UnixNano(),
				Next:            "vpc_operation",
				NextArgs:        map[string]any{"operation_id": createOp},
				StartedAt:       now.Add(-time.Minute),
			},
			verifyNorm: func(t *testing.T, receiptPath string) {
				t.Helper()
				data, err := os.ReadFile(receiptPath)
				if err != nil {
					t.Fatalf("normal vpc_route_delete refused op should keep rolled-back receipt: %v", err)
				}
				var mc madeCall
				if err := json.Unmarshal(data, &mc); err != nil {
					t.Fatal(err)
				}
				if mc.DeleteOperation != "" || len(mc.DeleteMAC) != 0 {
					t.Fatalf("normal vpc_route_delete refused op should clear DeleteOperation/DeleteMAC: %+v", mc)
				}
			},
		},
		{
			name:       "snat_delete/retire_observed_gateway",
			deleteTool: "snat_delete",
			args:       map[string]any{"id": resID},
			dirFn:      readyGatewayDir,
			seed: madeCall{
				Tool:      "snat_create",
				Name:      "nat-gone",
				Target:    "availability_zone_id=" + zoneID,
				ID:        resID,
				Next:      "snat_list",
				StartedAt: now.Add(-time.Minute),
			},
			verifyNorm: func(t *testing.T, receiptPath string) {
				t.Helper()
				if _, err := os.Stat(receiptPath); !os.IsNotExist(err) {
					t.Fatalf("normal snat_delete already_deleted should retire observed receipt, stat err=%v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := &networkDryRunAPI{ops: tc.ops}
			r := waitingRegistry(t, api)
			eng, err := r.newEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			root, _ := r.stateDir()
			intentsDir := intent.Dir(root)
			receiptPath := seedMadeReceipt(t, tc.dirFn(root), eng, tc.seed)
			before := snapshotDirBytes(t, intentsDir)

			out, text, failed := callNamedDryRun(t, r, tc.deleteTool, tc.args)
			if failed || out["status"] != "already_deleted" || api.writes != 0 {
				t.Fatalf("dry-run %s failed=%v writes=%d text=%s", tc.deleteTool, failed, api.writes, text)
			}
			after := snapshotDirBytes(t, intentsDir)
			assertSnapshotUnchanged(t, tc.name+"/dry-run", before, after)
			assertNoNewCreateLocks(t, tc.name+"/dry-run", before, after)

			// Unconfirmed preview without DryRun also leaves receipts untouched.
			out, text, failed = callNamed(t, r, tc.deleteTool, tc.args)
			if failed || out["status"] != "already_deleted" || api.writes != 0 {
				t.Fatalf("unconfirmed preview %s failed=%v writes=%d text=%s", tc.deleteTool, failed, api.writes, text)
			}
			afterPreview := snapshotDirBytes(t, intentsDir)
			assertSnapshotUnchanged(t, tc.name+"/preview", before, afterPreview)
			assertNoNewCreateLocks(t, tc.name+"/preview", before, afterPreview)

			// Confirmed normal mode without DryRun still retires or rolls back the receipt.
			confirmedArgs := maps.Clone(tc.args)
			confirmedArgs["confirmed"] = true
			out, text, failed = callNamed(t, r, tc.deleteTool, confirmedArgs)
			if failed || out["status"] != "already_deleted" || api.writes != 0 {
				t.Fatalf("normal %s failed=%v writes=%d text=%s", tc.deleteTool, failed, api.writes, text)
			}
			tc.verifyNorm(t, receiptPath)
		})
	}
}

// Unconfirmed preview calls (MCP without confirmed or with confirmed=false, and
// CLI --dry-run) for dns_record_create, vpc_route_create, and snat_create must
// leave the entire intents directory (including made/, observed/, and locks)
// byte-for-byte unchanged with 0 POSTs, while confirmed calls still settle
// observed receipts normally.
func TestNetworkCreate_UnconfirmedPreviewDoesNotMutateCreateReceipts(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	restore := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = restore })

	const (
		createOp = "00000000-0000-4000-8000-0000000000c3"
		resID    = "00000000-0000-4000-8000-0000000000e3"
		zoneAZ   = "00000000-0000-4000-8000-0000000000a3"
	)

	cases := []struct {
		name         string
		tool         string
		args         map[string]any
		api          func() *networkDryRunAPI
		seedMade     madeCall
		seedIntent   intent.Intent
		verifyNormal func(t *testing.T, root, receiptPath string)
	}{
		{
			name: "dns_record_create",
			tool: "dns_record_create",
			args: map[string]any{"zone_id": receiptZone, "type": "public", "name": "www", "record_type": "A", "value": "192.0.2.10"},
			api: func() *networkDryRunAPI {
				return &networkDryRunAPI{
					dnsListed: []map[string]any{
						{"id": resID, "name": "www.east.example.", "type": "A", "values": []string{"192.0.2.10"}},
					},
				}
			},
			seedMade: madeCall{
				Tool:        "dns_record_create",
				Name:        "www\x00a",
				Target:      "zone_id=" + receiptZone,
				ID:          resID,
				OperationID: createOp,
				Next:        "dns_operation",
				NextArgs:    map[string]any{"operation_id": createOp},
				StartedAt:   now.Add(-time.Minute),
			},
			seedIntent: intent.Intent{
				Tool:      "dns_record_create",
				Name:      "www\x00a",
				Target:    "zone_id=" + receiptZone,
				PID:       99999999,
				Counts:    true,
				Sent:      true,
				Ended:     true,
				StartedAt: now.Add(-time.Minute),
				EndedAt:   now.Add(-time.Minute),
			},
			verifyNormal: func(t *testing.T, _ string, receiptPath string) {
				t.Helper()
				if _, err := os.Stat(receiptPath); !os.IsNotExist(err) {
					t.Fatalf("confirmed dns_record_create should retire made receipt, stat err=%v", err)
				}
			},
		},
		{
			name: "vpc_route_create",
			tool: "vpc_route_create",
			args: map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine},
			api: func() *networkDryRunAPI {
				return &networkDryRunAPI{
					routeListed: []map[string]any{
						{"id": resID, "subnet": "192.0.2.0/24", "state": "ACTIVE"},
					},
				}
			},
			seedMade: madeCall{
				Tool:        "vpc_route_create",
				Name:        "192.0.2.0/24",
				Target:      "vpc_id=" + faultVPC,
				ID:          resID,
				OperationID: createOp,
				Next:        "vpc_operation",
				NextArgs:    map[string]any{"operation_id": createOp},
				StartedAt:   now.Add(-time.Minute),
			},
			seedIntent: intent.Intent{
				Tool:      "vpc_route_create",
				Name:      "192.0.2.0/24",
				Target:    "vpc_id=" + faultVPC,
				PID:       99999999,
				Counts:    true,
				Sent:      true,
				Ended:     true,
				StartedAt: now.Add(-time.Minute),
				EndedAt:   now.Add(-time.Minute),
			},
			verifyNormal: func(t *testing.T, _ string, receiptPath string) {
				t.Helper()
				if _, err := os.Stat(receiptPath); !os.IsNotExist(err) {
					t.Fatalf("confirmed vpc_route_create should retire made receipt, stat err=%v", err)
				}
			},
		},
		{
			name: "snat_create",
			tool: "snat_create",
			args: map[string]any{"name": "nat-preview", "availability_zone_id": zoneAZ},
			api: func() *networkDryRunAPI {
				return &networkDryRunAPI{
					natListed: []map[string]any{{
						"id":                resID,
						"name":              "nat-preview",
						"status":            "created",
						"nat_type":          provision.NATTypePublicSNAT,
						"availability_zone": map[string]any{"id": zoneAZ, "name": "ru.AZ-1"},
					}},
				}
			},
			seedMade: madeCall{
				Tool:      "snat_create",
				Name:      "nat-preview",
				Target:    "availability_zone_id=" + zoneAZ,
				ID:        resID,
				Next:      "snat_list",
				StartedAt: now.Add(-time.Minute),
			},
			seedIntent: intent.Intent{
				Tool:      "snat_create",
				Name:      "nat-preview",
				Target:    "availability_zone_id=" + zoneAZ,
				PID:       99999999,
				Counts:    true,
				Sent:      true,
				Ended:     true,
				StartedAt: now.Add(-time.Minute),
				EndedAt:   now.Add(-time.Minute),
			},
			verifyNormal: func(t *testing.T, root, receiptPath string) {
				t.Helper()
				if _, err := os.Stat(receiptPath); !os.IsNotExist(err) {
					t.Fatalf("confirmed snat_create should remove made receipt after saving observed/, stat err=%v", err)
				}
				obsEntries, err := os.ReadDir(readyGatewayDir(root))
				if err != nil || len(obsEntries) != 1 {
					t.Fatalf("confirmed snat_create should persist observed/ receipt: err=%v entries=%v", err, obsEntries)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/active_made_receipt", func(t *testing.T) {
			api := tc.api()
			r := waitingRegistry(t, api)
			eng, err := r.newEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			root, _ := r.stateDir()
			intentsDir := intent.Dir(root)
			receiptPath := seedMadeReceipt(t, MadeDir(root), eng, tc.seedMade)
			before := snapshotDirBytes(t, intentsDir)

			// 1. MCP preview without confirmed.
			out, text, failed := callNamed(t, r, tc.tool, maps.Clone(tc.args))
			if !failed || out["existing_id"] != resID || api.writes != 0 {
				t.Fatalf("unconfirmed omitted %s: failed=%v writes=%d text=%s", tc.tool, failed, api.writes, text)
			}
			afterOmitted := snapshotDirBytes(t, intentsDir)
			assertSnapshotUnchanged(t, tc.name+"/mcp-omitted", before, afterOmitted)
			assertNoNewCreateLocks(t, tc.name+"/mcp-omitted", before, afterOmitted)
			if _, err := os.Stat(readyGatewayDir(root)); !os.IsNotExist(err) {
				t.Fatalf("%s/mcp-omitted: observed/ must not be created during preview", tc.name)
			}

			// 2. MCP preview with confirmed=false.
			argsFalse := maps.Clone(tc.args)
			argsFalse["confirmed"] = false
			out, text, failed = callNamed(t, r, tc.tool, argsFalse)
			if !failed || out["existing_id"] != resID || api.writes != 0 {
				t.Fatalf("unconfirmed false %s: failed=%v writes=%d text=%s", tc.tool, failed, api.writes, text)
			}
			afterFalse := snapshotDirBytes(t, intentsDir)
			assertSnapshotUnchanged(t, tc.name+"/mcp-false", before, afterFalse)
			assertNoNewCreateLocks(t, tc.name+"/mcp-false", before, afterFalse)

			// 3. CLI --dry-run preview.
			out, text, failed = callNamedDryRun(t, r, tc.tool, maps.Clone(tc.args))
			if !failed || out["existing_id"] != resID || api.writes != 0 {
				t.Fatalf("dry-run %s: failed=%v writes=%d text=%s", tc.tool, failed, api.writes, text)
			}
			afterDryRun := snapshotDirBytes(t, intentsDir)
			assertSnapshotUnchanged(t, tc.name+"/dry-run", before, afterDryRun)
			assertNoNewCreateLocks(t, tc.name+"/dry-run", before, afterDryRun)

			// 4. Control: confirmed=true still performs receipt retirement / observed/ recording.
			argsConfirmed := maps.Clone(tc.args)
			argsConfirmed["confirmed"] = true
			out, text, failed = callWithoutNewApproval(t, r, tc.tool, argsConfirmed)
			if !failed || out["existing_id"] != resID || api.writes != 0 {
				t.Fatalf("confirmed %s: failed=%v writes=%d text=%s", tc.tool, failed, api.writes, text)
			}
			tc.verifyNormal(t, root, receiptPath)
		})

		t.Run(tc.name+"/active_sent_intent", func(t *testing.T) {
			api := tc.api()
			r := waitingRegistry(t, api)
			eng, err := r.newEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			root, _ := r.stateDir()
			intentsDir := intent.Dir(root)
			rec := tc.seedIntent
			rec.ProjectID = eng.Config.ProjectID
			rec.Key = eng.Maker()
			rec.KeyFingerprint = makerFingerprint(eng)
			if _, err := intent.Open(intentsDir, rec); err != nil {
				t.Fatal(err)
			}
			before := snapshotDirBytes(t, intentsDir)

			// Unconfirmed omitted, confirmed=false, and --dry-run all leave intents/ untouched.
			for _, mode := range []string{"omitted", "false", "dry-run"} {
				callArgs := maps.Clone(tc.args)
				var out map[string]any
				var text string
				var failed bool
				switch mode {
				case "omitted":
					out, text, failed = callNamed(t, r, tc.tool, callArgs)
				case "false":
					callArgs["confirmed"] = false
					out, text, failed = callNamed(t, r, tc.tool, callArgs)
				case "dry-run":
					out, text, failed = callNamedDryRun(t, r, tc.tool, callArgs)
				}
				if !failed || out["existing_id"] != resID || api.writes != 0 {
					t.Fatalf("%s [%s]: failed=%v writes=%d text=%s", tc.tool, mode, failed, api.writes, text)
				}
				after := snapshotDirBytes(t, intentsDir)
				assertSnapshotUnchanged(t, tc.name+"/intent-"+mode, before, after)
				assertNoNewCreateLocks(t, tc.name+"/intent-"+mode, before, after)
			}
		})
	}
}

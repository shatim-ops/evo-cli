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
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/stack"
)

// CLI and MCP parity: open receipts must be preserved across confirmation_required
// (k8s_add_nodepool without --zone, including same MCP session and MCP restart),
// USAGE name conflict without proven VPC/visibility match (private dns_zone_create),
// and persistent fsync EIO during stack_destroy (without appending unknown after
// an existing deleted journal line). Two consecutive doctor calls see the open
// receipts intact.
func TestOpenReceiptPreservation_ConfirmationUsageAndFsyncEIO_CLIAndMCP(t *testing.T) {
	prevBackoff := httpretry.DefaultBackoff
	httpretry.DefaultBackoff = time.Millisecond
	t.Cleanup(func() { httpretry.DefaultBackoff = prevBackoff })

	runDoctorTwice := func(t *testing.T, surface, dir string, wantPending int) {
		t.Helper()
		for attempt := 1; attempt <= 2; attempt++ {
			newProcess()
			var raw string
			if surface == "cli" {
				code, out, errOut := runCLI(t, "", "--json", "doctor")
				if code != 0 {
					t.Fatalf("cli doctor attempt %d failed (code=%d): out=%s err=%s", attempt, code, out, errOut)
				}
				raw = out
			} else {
				agent := mcp.New(toolEngine, "fixture")
				declareStateDir(agent)
				reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
					"name":      "doctor",
					"arguments": map[string]any{},
				})
				if reply.isErr || reply.rpcErr != "" {
					t.Fatalf("mcp doctor attempt %d failed: %+v", attempt, reply)
				}
				raw = reply.text
			}
			if !strings.Contains(raw, `"pending operation"`) {
				t.Fatalf("%s doctor attempt %d did not report pending operation:\n%s", surface, attempt, raw)
			}
			if left := intent.Pending(dir); len(left) != wantPending {
				t.Fatalf("%s doctor attempt %d: pending=%d, want %d", surface, attempt, len(left), wantPending)
			}
		}
	}

	t.Run("k8s_add_nodepool_without_zone_confirmation_required_preserves_receipt", func(t *testing.T) {
		const (
			clusterID = "00000019-b100-4100-8100-000000000011"
			subnetID  = "00000000-0000-0000-0000-0000000000d1"
			sgID      = "00000000-0000-0000-0000-0000000000c1"
			flavorID  = "00000019-b100-4100-8100-000000000066"
			zoneUUID  = pvZone
		)

		for _, failMode := range []string{"http202_empty", "eof"} {
			for _, surface := range []string{"cli", "mcp_same_session", "mcp_restarted"} {
				t.Run(failMode+"/"+surface, func(t *testing.T) {
					w, _ := withJSONWorld(t)
					prevEngine := toolEngine
					t.Cleanup(func() { toolEngine = prevEngine })
					toolEngine = func(o map[string]any) (*engine.Engine, error) {
						e, err := prevEngine(o)
						if err != nil {
							return nil, err
						}
						c := provision.NewCloudRuAdapter(&http.Client{Transport: w.rt}, "")
						c.SetToken("fake-token")
						e.Cloud = c
						return e, nil
					}
					eng, err := toolEngine(nil)
					if err != nil {
						t.Fatal(err)
					}
					projID := eng.Config.ProjectID
					var posts atomic.Int32
					inner := w.rt.extra
					w.rt.extra = func(r *http.Request) (*http.Response, error) {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						switch {
						case r.URL.Host == "mk8s.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools":
							_, _ = io.WriteString(rec, `{"nodePools":[]}`)
							return rec.Result(), nil
						case r.URL.Host == "mk8s.api.cloud.ru" && r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/clusters/"):
							fmt.Fprintf(rec, `{"id":%q,"name":"main","projectId":%q,"controlPlane":{"zones":[%q]}}`, clusterID, projID, zoneUUID)
							return rec.Result(), nil
						case r.URL.Host == "mk8s.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/v3/productConfiguration":
							fmt.Fprintf(rec, `{"defaultZone":%q,"defaultChannel":"RELEASE_CHANNEL_REGULAR","flavors":[{"flavorId":%q,"name":"mk8s-2-4","cpu":2,"ram":4}],"zones":[{"zoneId":%q,"name":"ru.AZ-1"}],"channels":[{"channel":"RELEASE_CHANNEL_REGULAR","availableVersions":["1.30"]}]}`, zoneUUID, flavorID, zoneUUID)
							return rec.Result(), nil
						case r.URL.Host == "mk8s.api.cloud.ru" && r.Method == http.MethodPost && r.URL.Path == "/v3/nodePools":
							posts.Add(1)
							if failMode == "eof" {
								return nil, io.ErrUnexpectedEOF
							}
							rec.WriteHeader(http.StatusAccepted)
							_, _ = io.WriteString(rec, `{}`)
							return rec.Result(), nil
						case r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
							fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneUUID)
							return rec.Result(), nil
						case r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/subnets":
							fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"sub-1","availability_zone":{"id":%q,"name":"ru.AZ-1"}}],"total":1}`, subnetID, zoneUUID)
							return rec.Result(), nil
						case r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups":
							fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"sg-1","availability_zone":{"id":%q,"name":"ru.AZ-1"}}],"total":1}`, sgID, zoneUUID)
							return rec.Result(), nil
						}
						return inner(r)
					}

					dir := intent.Dir(w.dir)
					var sharedMCP *mcp.Server
					if surface == "mcp_same_session" {
						sharedMCP = mcp.New(toolEngine, "fixture")
						declareStateDir(sharedMCP)
					}
					invoke := func() (int, string, bool) {
						t.Helper()
						if surface == "cli" {
							newProcess()
							code, out, errOut := runCLI(t, "", "--json", "--yes", "k8s", "add-nodepool", clusterID, "--name", "workers-1")
							return code, out + errOut, code != 0
						}
						agent := sharedMCP
						if agent == nil {
							newProcess()
							agent = mcp.New(toolEngine, "fixture")
							declareStateDir(agent)
						}
						params := map[string]any{
							"name":      "k8s_add_nodepool",
							"arguments": map[string]any{"cluster_id": clusterID, "name": "workers-1", "confirmed": true},
						}
						var reply roAnswer
						if posts.Load() == 0 {
							reply, _ = createWithApproval(t, agent, params)
						} else {
							reply, _ = (roServers{}).stdio(t, agent, "tools/call", params)
						}
						if reply.rpcErr != "" {
							t.Fatalf("mcp rpcErr=%q", reply.rpcErr)
						}
						return 0, reply.text, reply.isErr
					}

					// Call 1: API_ERROR / EOF -> 1 POST, 1 open receipt.
					_, text1, isErr1 := invoke()
					if !isErr1 || posts.Load() != 1 || len(intent.Pending(dir)) != 1 {
						t.Fatalf("call 1 want error + 1 POST + 1 pending, got err=%v posts=%d pending=%d\n%s", isErr1, posts.Load(), len(intent.Pending(dir)), text1)
					}

					// Calls 2 and 3: confirmation_required, 0 extra POSTs, receipt stays open.
					for attempt := 2; attempt <= 3; attempt++ {
						code, text, isErr := invoke()
						if surface == "cli" {
							if code != 3 {
								t.Fatalf("cli call %d exit=%d, want 3:\n%s", attempt, code, text)
							}
						} else {
							var m map[string]any
							if err := json.Unmarshal([]byte(text), &m); err != nil {
								t.Fatalf("mcp call %d invalid JSON: %v\n%s", attempt, err, text)
							}
							if !isErr || m["status"] != "confirmation_required" || m["interrupted"] == nil {
								t.Fatalf("mcp call %d want confirmation_required+interrupted, got err=%v\n%s", attempt, isErr, text)
							}
						}
						if posts.Load() != 1 {
							t.Fatalf("call %d sent extra POST (total=%d)", attempt, posts.Load())
						}
						if left := intent.Pending(dir); len(left) != 1 {
							t.Fatalf("call %d deleted open receipt (left=%d)", attempt, len(left))
						}
					}

					docSurface := "mcp"
					if surface == "cli" {
						docSurface = "cli"
					}
					runDoctorTwice(t, docSurface, dir, 1)
				})
			}
		}
	})

	t.Run("private_dns_zone_create_usage_conflict_preserves_receipt", func(t *testing.T) {
		const (
			vpcA   = "00000019-b200-4200-8200-00000000000a"
			vpcB   = "00000019-b200-4200-8200-00000000000b"
			zoneID = "00000019-b200-4200-8200-000000000011"
		)

		scenarios := []struct {
			name         string
			zonesPayload string
			legacy       bool
		}{
			{"foreign_vpc", fmt.Sprintf(`{"zones":[{"id":%q,"name":"priv.example.","domain":"priv.example.","state":"ACTIVE","linkedVpcIds":[%q]}]}`, zoneID, vpcB), false},
			{"missing_linked_vpc_ids", fmt.Sprintf(`{"zones":[{"id":%q,"name":"priv.example.","domain":"priv.example.","state":"ACTIVE"}]}`, zoneID), false},
			{"null_linked_vpc_ids", fmt.Sprintf(`{"zones":[{"id":%q,"name":"priv.example.","domain":"priv.example.","state":"ACTIVE","linkedVpcIds":null}]}`, zoneID), false},
			{"empty_linked_vpc_ids", fmt.Sprintf(`{"zones":[{"id":%q,"name":"priv.example.","domain":"priv.example.","state":"ACTIVE","linkedVpcIds":[]}]}`, zoneID), false},
			{"legacy_receipt_no_args", fmt.Sprintf(`{"zones":[{"id":%q,"name":"priv.example.","domain":"priv.example.","state":"ACTIVE","linkedVpcIds":[%q]}]}`, zoneID, vpcA), true},
		}

		for _, sc := range scenarios {
			for _, surface := range []string{"cli", "mcp"} {
				t.Run(sc.name+"/"+surface, func(t *testing.T) {
					w, _ := withJSONWorld(t)
					eng, err := toolEngine(nil)
					if err != nil {
						t.Fatal(err)
					}
					projID := eng.Config.ProjectID
					var posts atomic.Int32
					inner := w.rt.extra
					w.rt.extra = func(r *http.Request) (*http.Response, error) {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						switch {
						case r.URL.Host == "vpc.api.cloud.ru" && r.Method == http.MethodGet && (r.URL.Path == "/v1/vpcs/"+vpcA || r.URL.Path == "/v1/vpcs"):
							fmt.Fprintf(rec, `{"id":%q,"name":"vpc-a","projectId":%q}`, vpcA, projID)
							return rec.Result(), nil
						case r.URL.Host == "dns.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/v1/dnsServers":
							fmt.Fprintf(rec, `{"servers":[{"vpcId":%q}]}`, vpcA)
							return rec.Result(), nil
						case r.URL.Host == "dns.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/v1/privateZones":
							_, _ = io.WriteString(rec, sc.zonesPayload)
							return rec.Result(), nil
						case r.URL.Host == "dns.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/v1/publicZones":
							_, _ = io.WriteString(rec, `{"zones":[]}`)
							return rec.Result(), nil
						case r.URL.Host == "dns.api.cloud.ru" && r.Method == http.MethodPost && r.URL.Path == "/v1/privateZones":
							posts.Add(1)
							rec.WriteHeader(http.StatusInternalServerError)
							return rec.Result(), nil
						}
						return inner(r)
					}

					dir := intent.Dir(w.dir)
					rec := intent.Intent{
						Tool: "dns_zone_create", Name: "priv.example.", ProjectID: projID,
						Key: eng.Maker(), KeyFingerprint: intent.KeyFingerprint(eng.Config.KeyID),
						PID: deadProcessPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
						Sent: true, Ended: true, Counts: true,
					}
					if !sc.legacy {
						rec.Visibility = "private"
						rec.LinkedVPCID = vpcA
						rec.Args = []string{"domain", "type", "vpc_id"}
					}
					if _, err := intent.Open(dir, rec); err != nil {
						t.Fatal(err)
					}

					newProcess()
					if surface == "cli" {
						code, out, errOut := runCLI(t, "", "--json", "--yes", "dns", "zone-create", "priv.example.", "--type", "private", "--vpc-id", vpcA)
						if code == 0 || !strings.Contains(out+errOut, "USAGE") {
							t.Fatalf("cli want USAGE refusal, got code=%d out=%s err=%s", code, out, errOut)
						}
					} else {
						agent := mcp.New(toolEngine, "fixture")
						declareStateDir(agent)
						reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
							"name":      "dns_zone_create",
							"arguments": map[string]any{"domain": "priv.example.", "type": "private", "vpc_id": vpcA, "confirmed": true},
						})
						if !reply.isErr || !strings.Contains(reply.text, `"USAGE"`) {
							t.Fatalf("mcp want USAGE refusal, got %+v", reply)
						}
					}
					if posts.Load() != 0 {
						t.Fatalf("expected 0 POSTs, got %d", posts.Load())
					}
					if left := intent.Pending(dir); len(left) != 1 {
						t.Fatalf("%s/%s: USAGE conflict wrongly closed original receipt (left=%d)", sc.name, surface, len(left))
					}

					runDoctorTwice(t, surface, dir, 1)
				})
			}
		}
	})

	t.Run("stack_destroy_fsync_eio_preserves_receipt_and_no_unknown_after_deleted", func(t *testing.T) {
		for _, mode := range []string{"job_sync_eio", "journal_sync_eio"} {
			for _, surface := range []string{"cli", "mcp"} {
				t.Run(mode+"/"+surface, func(t *testing.T) {
					w, _ := withJSONWorld(t)
					eng, err := toolEngine(nil)
					if err != nil {
						t.Fatal(err)
					}
					projID := eng.Config.ProjectID

					job := &stack.Job{
						ID:        "stk-0123457701",
						ProjectID: projID,
						Status:    "destroyed",
						Outputs:   map[string]string{"s3:0": "app.env"},
						Steps: []*stack.Step{{
							Key: "s3:0", Tool: "s3_put", Args: map[string]any{"bucket": "demo-bucket", "key": "app.env"}, Status: "done",
						}},
					}
					if err := job.Save(); err != nil {
						t.Fatal(err)
					}

					dir := intent.Dir(w.dir)
					openRec, err := intent.Open(dir, intent.Intent{
						Tool: "stack_destroy", Target: "job_id=" + job.ID, ProjectID: projID,
						Key: eng.Maker(), KeyFingerprint: intent.KeyFingerprint(eng.Config.KeyID),
						PID: deadProcessPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
						Sent: true, Ended: false, Counts: true,
					})
					if err != nil {
						t.Fatal(err)
					}
					// Simulate prior stack_destroy having persisted its terminal "deleted" journal line before unlink failed.
					if err := history.Append(history.DirOf(dir), history.Line{
						Time:       "2026-12-16T12:00:05Z",
						Tool:       "stack_destroy",
						Surface:    surface,
						ProjectID:  projID,
						Target:     "job_id=" + job.ID,
						Kind:       "stack",
						ResourceID: job.ID,
						JobID:      job.ID,
						Outcome:    history.Deleted,
						IntentID:   openRec.ID,
						Key:        eng.Maker(),
					}); err != nil {
						t.Fatal(err)
					}

					var failSync atomic.Bool
					failSync.Store(true)
					if mode == "job_sync_eio" {
						prev := stack.DurableSyncFile
						stack.DurableSyncFile = func(f *os.File) error {
							if failSync.Load() {
								return syscall.EIO
							}
							return f.Sync()
						}
						t.Cleanup(func() { stack.DurableSyncFile = prev })
					} else {
						prev := history.DurableSyncFile
						history.DurableSyncFile = func(f *os.File) error {
							if failSync.Load() {
								return syscall.EIO
							}
							return f.Sync()
						}
						t.Cleanup(func() { history.DurableSyncFile = prev })
					}

					invoke := func() (string, bool) {
						t.Helper()
						newProcess()
						if surface == "cli" {
							code, out, errOut := runCLI(t, "", "--json", "--yes", "stack", "destroy", job.ID)
							return out + errOut, code != 0
						}
						agent := mcp.New(toolEngine, "fixture")
						declareStateDir(agent)
						reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
							"name":      "stack_destroy",
							"arguments": map[string]any{"job_id": job.ID, "confirmed": true},
						})
						return reply.text, reply.isErr || reply.rpcErr != ""
					}

					for attempt := 1; attempt <= 2; attempt++ {
						text, isErr := invoke()
						if !isErr || strings.Contains(text, `"already_destroyed"`) {
							t.Fatalf("%s/%s attempt %d: expected error under persistent EIO, got err=%v\n%s", mode, surface, attempt, isErr, text)
						}
						if left := intent.Pending(dir); len(left) != 1 || left[0].ID != openRec.ID {
							t.Fatalf("%s/%s attempt %d: original stack_destroy receipt lost: %+v", mode, surface, attempt, left)
						}
						j, err := history.ReadAll(history.DirOf(dir), nil)
						if err != nil {
							t.Fatal(err)
						}
						for _, line := range j.Lines {
							if line.Tool == "stack_destroy" && line.Outcome == history.Unknown {
								t.Fatalf("%s/%s attempt %d: wrote unknown after deleted in journal: %+v", mode, surface, attempt, j.Lines)
							}
						}
					}

					// Once EIO clears, stack_destroy settles cleanly and removes the receipt.
					failSync.Store(false)
					text3, isErr3 := invoke()
					if isErr3 || !strings.Contains(text3, `"already_destroyed"`) {
						t.Fatalf("%s/%s attempt 3 after EIO clears: want already_destroyed, got err=%v\n%s", mode, surface, isErr3, text3)
					}
					if left := intent.Pending(dir); len(left) != 0 {
						t.Fatalf("%s/%s attempt 3: receipt should close once EIO clears, left=%d", mode, surface, len(left))
					}
				})
			}
		}
	})
}

// CLI and MCP parity: disk_create repeated with uppercase UUID --zone and
// --disk-type must reuse the made/ receipt (1 POST total, waiting + repeat_of)
// both when the disk list is empty and when GET /api/v1/disks returns HTTP 404.
func TestDiskCreateUppercaseUUIDZoneAndDiskType_CLIAndMCP(t *testing.T) {
	const (
		zoneLower = "00000019-b300-4300-8300-0000000000aa"
		zoneUpper = "00000019-b300-4300-8300-0000000000AA"
		dtLower   = "00000019-b300-4300-8300-0000000000bb"
		dtUpper   = "00000019-b300-4300-8300-0000000000BB"
		diskID    = "00000019-b300-4300-8300-0000000000dd"
	)

	for _, listMode := range []string{"empty", "http404"} {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run(listMode+"/"+surface, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				prevEngine := toolEngine
				t.Cleanup(func() { toolEngine = prevEngine })
				toolEngine = func(o map[string]any) (*engine.Engine, error) {
					e, err := prevEngine(o)
					if err != nil {
						return nil, err
					}
					c := provision.NewCloudRuAdapter(&http.Client{Transport: w.rt}, "")
					c.SetToken("fake-token")
					e.Cloud = c
					e.Timings.VMPollInterval = time.Millisecond
					e.Timings.VMPollTimeout = 10 * time.Millisecond
					return e, nil
				}
				var posts atomic.Int32
				var phase2 atomic.Bool
				inner := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
							fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneLower)
							return rec.Result(), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disk-types":
							fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"SSD"}],"total":1}`, dtLower)
							return rec.Result(), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disks":
							if phase2.Load() && listMode == "http404" {
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `{"message":"not found"}`)
								return rec.Result(), nil
							}
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/price-calculation"):
							_, _ = io.WriteString(rec, `{"total":0}`)
							return rec.Result(), nil
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1/disks":
							posts.Add(1)
							fmt.Fprintf(rec, `{"id":%q,"name":"demo","size":10,"state":"creating"}`, diskID)
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				invoke := func(zone, diskType string) map[string]any {
					t.Helper()
					newProcess()
					var raw string
					if surface == "cli" {
						code, out, errOut := runCLI(t, "", "--json", "--yes", "disk", "create", "demo", "--size-gb", "10", "--zone", zone, "--disk-type", diskType)
						if code != 0 {
							t.Fatalf("cli disk create failed (code=%d): out=%s err=%s", code, out, errOut)
						}
						raw = out
					} else {
						agent := mcp.New(toolEngine, "fixture")
						declareStateDir(agent)
						params := map[string]any{
							"name":      "disk_create",
							"arguments": map[string]any{"name": "demo", "size_gb": 10, "zone": zone, "disk_type": diskType, "confirmed": true},
						}
						var reply roAnswer
						if !phase2.Load() {
							reply, _ = createWithApproval(t, agent, params)
						} else {
							reply, _ = (roServers{}).stdio(t, agent, "tools/call", params)
						}
						if reply.isErr || reply.rpcErr != "" {
							t.Fatalf("mcp disk_create failed: %+v", reply)
						}
						raw = reply.text
					}
					var m map[string]any
					if err := json.Unmarshal([]byte(raw), &m); err != nil {
						t.Fatalf("decode JSON: %v\n%s", err, raw)
					}
					return m
				}

				m1 := invoke(zoneLower, dtLower)
				if m1["status"] != "creating" {
					t.Fatalf("call 1 unexpected: %+v", m1)
				}
				phase2.Store(true)
				m2 := invoke(zoneUpper, dtUpper)
				if m2["status"] != "waiting" || m2["repeat_of"] == nil {
					t.Fatalf("call 2 want waiting+repeat_of, got %+v", m2)
				}
				if listMode == "http404" && m2["resource_status_error"] != "NOT_FOUND" {
					t.Fatalf("http404 call 2 missing resource_status_error=NOT_FOUND: %+v", m2)
				}
				if posts.Load() != 1 {
					t.Fatalf("expected 1 POST total, got %d", posts.Load())
				}
			})
		}
	}
}

// CLI and MCP parity: stack_apply interrupted immediately after POST
// /api/v1/nat-gateways (before job.json was updated, leaving open sent=true
// receipts for stack_apply and snat_create) must never let two consecutive
// stack_destroy calls report destroyed/already_destroyed without confirmed cleanup.
func TestStackDestroy_SNATInterruptedApplyBeforeJobSave_CLIAndMCP(t *testing.T) {
	const (
		gwID    = "00000019-b400-4400-8400-000000000011"
		gwID2   = "00000019-b400-4400-8400-000000000022"
		zoneID  = pvZone
		gwUpper = "00000019-B400-4400-8400-000000000011"
	)

	scenarios := []struct {
		name     string
		status   int
		gateways string
	}{
		{"valid_gateway", http.StatusOK, fmt.Sprintf(`{"items":[{"id":%q,"name":"evo-snat","nat_type":%q,"availability_zone":{"id":%q,"name":"ru.AZ-1"},"state":"created"}],"total":1}`, gwID, provision.NATTypePublicSNAT, zoneID)},
		{"corrupt_row", http.StatusOK, `{"items":[{"id":"bad id","name":"evo-snat","state":"???"}],"total":1}`},
		{"incomplete_list", http.StatusOK, `{"items":[]}`},
		{"duplicate_name", http.StatusOK, fmt.Sprintf(`{"items":[{"id":%q,"name":"evo-snat","nat_type":%q,"availability_zone":{"id":%q,"name":"ru.AZ-1"},"state":"created"},{"id":%q,"name":"evo-snat","nat_type":%q,"availability_zone":{"id":%q,"name":"ru.AZ-1"},"state":"created"}],"total":2}`, gwID, provision.NATTypePublicSNAT, zoneID, gwID2, provision.NATTypePublicSNAT, zoneID)},
		{"duplicate_id", http.StatusOK, fmt.Sprintf(`{"items":[{"id":%q,"name":"other","nat_type":%q,"availability_zone":{"id":%q,"name":"ru.AZ-1"},"state":"created"},{"id":%q,"name":"evo-snat","nat_type":%q,"availability_zone":{"id":%q,"name":"ru.AZ-1"},"state":"created"}],"total":2}`, gwUpper, provision.NATTypePublicSNAT, zoneID, gwID, provision.NATTypePublicSNAT, zoneID)},
		{"api_error", http.StatusServiceUnavailable, `{"message":"snat unavailable"}`},
	}

	prevBackoff := httpretry.DefaultBackoff
	httpretry.DefaultBackoff = time.Millisecond
	t.Cleanup(func() { httpretry.DefaultBackoff = prevBackoff })

	for _, sc := range scenarios {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run(sc.name+"/"+surface, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				prevEngine := toolEngine
				t.Cleanup(func() { toolEngine = prevEngine })
				toolEngine = func(o map[string]any) (*engine.Engine, error) {
					e, err := prevEngine(o)
					if err != nil {
						return nil, err
					}
					c := provision.NewCloudRuAdapter(&http.Client{Transport: w.rt}, "")
					c.SetToken("fake-token")
					e.Cloud = c
					return e, nil
				}
				eng, err := toolEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				projID := eng.Config.ProjectID
				var deletes atomic.Int32
				inner := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
							fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneID)
							return rec.Result(), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/nat-gateways":
							rec.WriteHeader(sc.status)
							_, _ = io.WriteString(rec, sc.gateways)
							return rec.Result(), nil
						case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/nat-gateways/"):
							deletes.Add(1)
							rec.WriteHeader(http.StatusNoContent)
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				job := &stack.Job{
					ID:        "stk-0123458801",
					ProjectID: projID,
					Status:    "planned",
					Outputs:   map[string]string{},
					Steps: []*stack.Step{{
						Key:    "snat",
						Tool:   "snat_create",
						Args:   map[string]any{"name": "evo-snat", "zone": "ru.AZ-1"},
						Status: "pending",
					}},
				}
				if err := job.Save(); err != nil {
					t.Fatal(err)
				}
				dir := intent.Dir(w.dir)
				for _, rec := range []intent.Intent{
					{
						Tool: "stack_apply", Target: "job_id=" + job.ID, ProjectID: projID,
						Key: eng.Maker(), KeyFingerprint: intent.KeyFingerprint(eng.Config.KeyID),
						PID: deadProcessPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
						Sent: true, Ended: true, Counts: true,
					},
					{
						Tool: "snat_create", Name: "evo-snat", Target: "availability_zone_id=" + zoneID, ProjectID: projID,
						Key: eng.Maker(), KeyFingerprint: intent.KeyFingerprint(eng.Config.KeyID),
						PID: deadProcessPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 1, 0, time.UTC),
						Sent: true, Ended: true, Counts: true,
					},
				} {
					if _, err := intent.Open(dir, rec); err != nil {
						t.Fatal(err)
					}
				}

				for attempt := 1; attempt <= 2; attempt++ {
					newProcess()
					var text string
					var isErr bool
					if surface == "cli" {
						code, out, errOut := runCLI(t, "", "--json", "--yes", "stack", "destroy", job.ID)
						text, isErr = out+errOut, code != 0
					} else {
						agent := mcp.New(toolEngine, "fixture")
						declareStateDir(agent)
						reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
							"name":      "stack_destroy",
							"arguments": map[string]any{"job_id": job.ID, "confirmed": true},
						})
						text, isErr = reply.text, reply.isErr || reply.rpcErr != ""
					}
					if !isErr || strings.Contains(text, `"status":"destroyed"`) || strings.Contains(text, `"status":"already_destroyed"`) {
						t.Fatalf("%s/%s attempt %d: must not falsely report destroyed, got err=%v\n%s", sc.name, surface, attempt, isErr, text)
					}
					reloaded, err := stack.LoadJob(job.ID)
					if err != nil {
						t.Fatal(err)
					}
					if reloaded.Destroyed() {
						t.Fatalf("%s/%s attempt %d: persisted job wrongly marked destroyed", sc.name, surface, attempt)
					}
				}
				if deletes.Load() != 0 {
					t.Fatalf("%s/%s: expected 0 unowned DELETEs, got %d", sc.name, surface, deletes.Load())
				}
			})
		}
	}
}

func destroyStackOver(t *testing.T, surface, jobID string) (map[string]any, string, bool) {
	t.Helper()
	newProcess()
	if surface == "cli" {
		code, out, errOut := runCLI(t, "", "--json", "--yes", "stack", "destroy", jobID)
		if code != 0 {
			e, ok := errorEnvelope(errOut)
			if !ok {
				t.Fatalf("expected JSON error: %s%s", out, errOut)
			}
			return e.Details, out + errOut, true
		}
		return parseObject(out), out + errOut, false
	}
	agent := mcp.New(toolEngine, "fixture")
	declareStateDir(agent)
	return callStdioMCPTool(t, agent, "stack_destroy", map[string]any{"job_id": jobID, "confirmed": true})
}

func TestStackDestroy_AlreadyDestroyedKeepsSingleDeletion_CLIAndMCP(t *testing.T) {
	for _, surface := range []string{"cli", "mcp"} {
		t.Run(surface, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			eng, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			job := &stack.Job{
				ID: "stk-0123457702", ProjectID: eng.Config.ProjectID, Status: "done",
				Outputs: map[string]string{"s3:0": "k.txt"},
				Steps: []*stack.Step{{
					Key: "s3:0", Tool: "s3_put", Args: map[string]any{"bucket": "bucket-web", "key": "k.txt"}, Status: "done",
				}},
			}
			if err := job.Save(); err != nil {
				t.Fatal(err)
			}
			dir := intent.Dir(w.dir)
			var firstID string
			for i, want := range []string{"destroyed", "already_destroyed", "already_destroyed"} {
				m, raw, failed := destroyStackOver(t, surface, job.ID)
				if failed || m["status"] != want {
					t.Fatalf("call %d: want %s, got %s", i+1, want, raw)
				}
				j, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil {
					t.Fatal(err)
				}
				if j.Skipped != 0 || len(j.Lines) != 1 {
					t.Fatalf("call %d: expected one journal line, got %+v", i+1, j)
				}
				line := j.Lines[0]
				if i == 0 {
					firstID = line.IntentID
				}
				if line.Tool != "stack_destroy" || line.Outcome != history.Deleted || line.JobID != job.ID || firstID == "" || line.IntentID != firstID {
					t.Fatalf("call %d: expected the original deletion, got %+v", i+1, line)
				}
				if left := intent.Pending(dir); len(left) != 0 {
					t.Fatalf("call %d: unexpected pending receipts: %+v", i+1, left)
				}
			}
			if got := w.rt.takeWrites(); len(got) != 1 || got[0] != "DELETE s3.cloud.ru/bucket-web/k.txt" {
				t.Fatalf("want one S3 DELETE, got %v", got)
			}
		})
	}
}

// CLI and MCP parity: two repeats of snat_create after GET /api/v1/nat-gateways
// returns HTTP 404 must keep status=waiting, resource_status_error=NOT_FOUND,
// original next_args.ids, repeat_of, and 0 extra POSTs.
func TestSNATMadeRepeat_HTTP404PreservesStatusErrorAndNextArgs_CLIAndMCP(t *testing.T) {
	checkGatewayRepeat(t, "creating", "creating")
}

func TestSNATMadeRepeat_CreatedGatewayKeepsID_CLIAndMCP(t *testing.T) {
	t.Run("created_by_post", func(t *testing.T) { checkGatewayRepeat(t, "created", "created") })
	t.Run("created_after_poll", func(t *testing.T) { checkGatewayRepeat(t, "creating", "created") })
	t.Run("recovered_after_eof", func(t *testing.T) { checkGatewayRepeat(t, "", "creating") })
}

func checkGatewayRepeat(t *testing.T, postState, listState string) {
	t.Helper()
	const (
		gwID   = "00000019-b500-4500-8500-000000000011"
		zoneID = pvZone
	)

	for _, surface := range []string{"cli", "mcp"} {
		t.Run(surface, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			prevEngine := toolEngine
			t.Cleanup(func() { toolEngine = prevEngine })
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prevEngine(o)
				if err != nil {
					return nil, err
				}
				c := provision.NewCloudRuAdapter(&http.Client{Transport: w.rt}, "")
				c.SetToken("fake-token")
				e.Cloud = c
				e.Timings.VMPollInterval = time.Millisecond
				e.Timings.VMPollTimeout = 10 * time.Millisecond
				return e, nil
			}
			var posts atomic.Int32
			var return404 atomic.Bool
			inner := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
						fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneID)
						return rec.Result(), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/nat-gateways":
						if return404.Load() {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"message":"not found"}`)
							return rec.Result(), nil
						}
						if posts.Load() > 0 {
							fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"gw-404","nat_type":%q,"availability_zone":{"id":%q,"name":"ru.AZ-1"},"state":%q}],"total":1}`, gwID, provision.NATTypePublicSNAT, zoneID, listState)
							return rec.Result(), nil
						}
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/nat-gateways":
						posts.Add(1)
						if postState == "" {
							return nil, io.ErrUnexpectedEOF
						}
						fmt.Fprintf(rec, `{"id":%q,"name":"gw-404","nat_type":%q,"availability_zone":{"id":%q,"name":"ru.AZ-1"},"state":%q}`, gwID, provision.NATTypePublicSNAT, zoneID, postState)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			invoke := func() map[string]any {
				t.Helper()
				newProcess()
				var raw string
				if surface == "cli" {
					code, out, errOut := runCLI(t, "", "--json", "--yes", "snat", "create", "gw-404", "--zone", "ru.AZ-1")
					if code != 0 {
						t.Fatalf("cli snat-create failed (code=%d): out=%s err=%s", code, out, errOut)
					}
					raw = out
				} else {
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					params := map[string]any{
						"name":      "snat_create",
						"arguments": map[string]any{"name": "gw-404", "zone": "ru.AZ-1", "confirmed": true},
					}
					var reply roAnswer
					if !return404.Load() {
						reply, _ = createWithApproval(t, agent, params)
					} else {
						reply, _ = (roServers{}).stdio(t, agent, "tools/call", params)
					}
					if reply.isErr || reply.rpcErr != "" {
						t.Fatalf("mcp snat_create failed: %+v", reply)
					}
					raw = reply.text
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(raw), &m); err != nil {
					t.Fatalf("decode JSON: %v\n%s", err, raw)
				}
				return m
			}

			m1 := invoke()
			if m1["status"] != listState {
				t.Fatalf("call 1 unexpected: %+v", m1)
			}
			return404.Store(true)
			for attempt := 2; attempt <= 3; attempt++ {
				m := invoke()
				ref, _ := m["repeat_of"].(map[string]any)
				if m["status"] != "waiting" || ref["id"] != gwID {
					t.Fatalf("repeat %d want waiting+repeat_of, got %+v", attempt, m)
				}
				if m["resource_status_error"] != "NOT_FOUND" {
					t.Fatalf("repeat %d missing resource_status_error=NOT_FOUND: %+v", attempt, m)
				}
				if m["next_tool"] != "snat_list" {
					t.Fatalf("repeat %d next_tool=%v, want snat_list", attempt, m["next_tool"])
				}
				nextArgs, _ := m["next_args"].(map[string]any)
				ids, _ := nextArgs["ids"].([]any)
				if len(ids) != 1 || ids[0] != gwID {
					t.Fatalf("repeat %d lost original next_args.ids (want [%s]): %+v", attempt, gwID, m["next_args"])
				}
				marked, _ := m["_untrusted"].([]any)
				if !slices.Contains(marked, any("next_args")) {
					t.Fatalf("repeat %d: next_args must be marked as cloud data: %+v", attempt, m)
				}
			}
			if posts.Load() != 1 {
				t.Fatalf("expected 1 POST total, got %d", posts.Load())
			}
		})
	}
}

// CLI and MCP parity: stack_destroy must refuse VM adoption and issue 0 DELETEs
// on duplicate canonical IDs across different names (both row orders), unknown
// VM states, invalid IDs (spaces/slashes/padded UUID/nil UUID), and doctor must
// keep open disk/VPC receipts with warn across two consecutive calls when listed
// rows have invalid IDs or statuses.
func TestStrictIDStateAndDuplicateIDValidation_CLIAndMCP(t *testing.T) {
	const (
		vmLower = "00000019-b600-4600-8600-0000000000aa"
		vmUpper = "00000019-B600-4600-8600-0000000000AA"
		nilUUID = "00000000-0000-0000-0000-000000000000"
	)

	stackCases := []struct {
		name      string
		itemsJSON string
	}{
		{"dup_id_foreign_first", fmt.Sprintf(`{"items":[{"id":%q,"name":"other","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":%q,"name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"}],"total":2}`, vmUpper, vmLower)},
		{"dup_id_target_first", fmt.Sprintf(`{"items":[{"id":%q,"name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":%q,"name":"other","state":"running","created_time":"2026-12-16T12:01:00Z"}],"total":2}`, vmLower, vmUpper)},
		{"state_question_marks", fmt.Sprintf(`{"items":[{"id":%q,"name":"alpha","state":"???","created_time":"2026-12-16T12:01:00Z"}],"total":1}`, vmLower)},
		{"state_bad_status", fmt.Sprintf(`{"items":[{"id":%q,"name":"alpha","state":"bad status","created_time":"2026-12-16T12:01:00Z"}],"total":1}`, vmLower)},
		{"id_with_space", `{"items":[{"id":"bad id","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"}],"total":1}`},
		{"id_with_slash", `{"items":[{"id":"bad/id","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"}],"total":1}`},
		{"padded_uuid", fmt.Sprintf(`{"items":[{"id":" %s ","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"}],"total":1}`, vmLower)},
		{"nil_uuid", fmt.Sprintf(`{"items":[{"id":%q,"name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"}],"total":1}`, nilUUID)},
	}

	for _, tc := range stackCases {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run("stack_destroy/"+tc.name+"/"+surface, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				prevEngine := toolEngine
				t.Cleanup(func() { toolEngine = prevEngine })
				toolEngine = func(o map[string]any) (*engine.Engine, error) {
					e, err := prevEngine(o)
					if err != nil {
						return nil, err
					}
					c := provision.NewCloudRuAdapter(&http.Client{Transport: w.rt}, "")
					c.SetToken("fake-token")
					e.Cloud = c
					return e, nil
				}
				eng, err := toolEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				var deletes atomic.Int32
				inner := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
							_, _ = io.WriteString(rec, tc.itemsJSON)
							return rec.Result(), nil
						case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/vms/"):
							deletes.Add(1)
							rec.WriteHeader(http.StatusNoContent)
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				job := &stack.Job{
					ID:        "stk-0123459901",
					ProjectID: eng.Config.ProjectID,
					Status:    "failed",
					Outputs:   map[string]string{},
					Steps: []*stack.Step{{
						Key:            "vm:0",
						Tool:           "provision",
						Args:           map[string]any{"name": "alpha"},
						Status:         "running",
						StartedAt:      time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
						UnknownOutcome: true,
					}},
				}
				if err := job.Save(); err != nil {
					t.Fatal(err)
				}

				newProcess()
				var text string
				var isErr bool
				if surface == "cli" {
					code, out, errOut := runCLI(t, "", "--json", "--yes", "stack", "destroy", job.ID)
					text, isErr = out+errOut, code != 0
				} else {
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "stack_destroy",
						"arguments": map[string]any{"job_id": job.ID, "confirmed": true},
					})
					text, isErr = reply.text, reply.isErr || reply.rpcErr != ""
				}
				if !isErr || !strings.Contains(text, "destroy_failed") {
					t.Fatalf("expected destroy_failed, got err=%v\n%s", isErr, text)
				}
				if deletes.Load() != 0 {
					t.Fatalf("expected 0 VM DELETEs, got %d", deletes.Load())
				}
				reloaded, err := stack.LoadJob(job.ID)
				if err != nil {
					t.Fatal(err)
				}
				if reloaded.Steps[0].ResourceID != "" || reloaded.Outputs["vm:0"] != "" {
					t.Fatalf("step must not adopt invalid/duplicate VM ID: %+v outputs=%v", reloaded.Steps[0], reloaded.Outputs)
				}
			})
		}
	}

	doctorCases := []struct {
		name  string
		tool  string
		host  string
		path  string
		reply string
	}{
		{"disk_bad_id", "disk_create", "compute.api.cloud.ru", "/api/v1/disks", `{"items":[{"id":"bad id","name":"alpha","state":"available"}],"total":1}`},
		{"disk_empty_state", "disk_create", "compute.api.cloud.ru", "/api/v1/disks", fmt.Sprintf(`{"items":[{"id":%q,"name":"alpha","state":""}],"total":1}`, vmLower)},
		{"disk_unknown_state", "disk_create", "compute.api.cloud.ru", "/api/v1/disks", fmt.Sprintf(`{"items":[{"id":%q,"name":"alpha","state":"???"}],"total":1}`, vmLower)},
		{"vpc_bad_id", "vpc_create", "vpc.api.cloud.ru", "/v1/vpcs", `{"vpcs":[{"id":"bad id","name":"alpha"}]}`},
		{"vpc_unknown_status", "vpc_create", "vpc.api.cloud.ru", "/v1/vpcs", fmt.Sprintf(`{"vpcs":[{"id":%q,"name":"alpha","status":"???"}]}`, vmLower)},
	}

	for _, tc := range doctorCases {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run("doctor/"+tc.name+"/"+surface, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				prevEngine := toolEngine
				t.Cleanup(func() { toolEngine = prevEngine })
				toolEngine = func(o map[string]any) (*engine.Engine, error) {
					e, err := prevEngine(o)
					if err != nil {
						return nil, err
					}
					c := provision.NewCloudRuAdapter(&http.Client{Transport: w.rt}, "")
					c.SetToken("fake-token")
					e.Cloud = c
					return e, nil
				}
				eng, err := toolEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				inner := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == tc.host && r.Method == http.MethodGet && r.URL.Path == tc.path {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, tc.reply)
						return rec.Result(), nil
					}
					return inner(r)
				}

				dir := intent.Dir(w.dir)
				if _, err := intent.Open(dir, intent.Intent{
					Tool: tc.tool, Name: "alpha", ProjectID: eng.Config.ProjectID,
					Key: eng.Maker(), KeyFingerprint: intent.KeyFingerprint(eng.Config.KeyID),
					PID: deadProcessPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
					Sent: true, Ended: true, Counts: true,
				}); err != nil {
					t.Fatal(err)
				}

				for attempt := 1; attempt <= 2; attempt++ {
					newProcess()
					var raw string
					if surface == "cli" {
						code, out, errOut := runCLI(t, "", "--json", "doctor")
						if code != 0 {
							t.Fatalf("cli doctor attempt %d failed (code=%d): out=%s err=%s", attempt, code, out, errOut)
						}
						raw = out
					} else {
						agent := mcp.New(toolEngine, "fixture")
						declareStateDir(agent)
						reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
							"name":      "doctor",
							"arguments": map[string]any{},
						})
						if reply.isErr || reply.rpcErr != "" {
							t.Fatalf("mcp doctor attempt %d failed: %+v", attempt, reply)
						}
						raw = reply.text
					}
					if !strings.Contains(raw, `"status": "warn"`) && !strings.Contains(raw, `"status":"warn"`) {
						t.Fatalf("attempt %d: doctor must warn on damaged row:\n%s", attempt, raw)
					}
					if left := intent.Pending(dir); len(left) != 1 {
						t.Fatalf("attempt %d: receipt must stay open, left=%d", attempt, len(left))
					}
				}
			})
		}
	}
}

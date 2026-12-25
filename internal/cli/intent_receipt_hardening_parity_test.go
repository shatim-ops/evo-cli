// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/stack"
)

func deadProcessPID(t *testing.T) int {
	t.Helper()
	var cmd *exec.Cmd
	if runtime.GOOS == "darwin" {
		// Avoid starting another race-instrumented test binary just to get a PID.
		if _, err := os.Stat("/usr/bin/true"); err == nil {
			cmd = exec.CommandContext(t.Context(), "/usr/bin/true")
		}
	}
	if cmd == nil {
		cmd = exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$")
	}
	if err := cmd.Run(); err != nil {
		t.Fatalf("spawn dead pid helper: %v", err)
	}
	return cmd.Process.Pid
}

func TestDeadProcessPID_ReturnsDistinctDeadPIDs(t *testing.T) {
	first, second := deadProcessPID(t), deadProcessPID(t)
	if first <= 0 || second <= 0 || first == second {
		t.Fatalf("want distinct positive PIDs, got %d and %d", first, second)
	}
	for _, pid := range []int{first, second} {
		owner := intent.Intent{PID: pid, StartedAt: clock.Now()}
		if pid == os.Getpid() || owner.InFlight() {
			t.Errorf("PID %d is still alive", pid)
		}
	}
}

// Two disk_create receipts (exact A with AcceptedID=D + ID-less B sharing the
// name): disk_delete(D) without prior doctor settles A with history.Deleted,
// then lagging disk_list still returns D (lowercase and mixed-case UUID); a new
// doctor (CLI and MCP) must not close B as Found(D).
func TestJournalDeletedClaimsBlockLaggingDoctor_CLIAndMCP(t *testing.T) {
	const (
		diskLower = "00000019-3301-4301-8301-00000000000d"
		diskMixed = "00000019-3301-4301-8301-00000000000D"
	)

	for _, uuidCase := range []struct {
		name     string
		listedID string
	}{
		{"lowercase_uuid", diskLower},
		{"mixed_case_uuid", diskMixed},
	} {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run(uuidCase.name+"/"+surface, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				eng, err := toolEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				projID := eng.Config.ProjectID
				now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
				prevClock := clock.Now
				clock.Now = func() time.Time { return now }
				t.Cleanup(func() { clock.Now = prevClock })

				var deleted atomic.Bool
				var dropCreate atomic.Bool
				dropCreate.Store(true)
				inner := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						switch {
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1/disks":
							return nil, io.ErrUnexpectedEOF
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disks":
							if dropCreate.Load() {
								_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
								return rec.Result(), nil
							}
							// Lagging list STILL returns disk D even after DELETE!
							_, _ = io.WriteString(rec, `{"items":[{"id":"`+uuidCase.listedID+`","name":"lag-disk","size":10,"state":"available"}],"total":1}`)
							return rec.Result(), nil
						case r.Method == http.MethodGet && strings.EqualFold(r.URL.Path, "/api/v1/disks/"+diskLower):
							if deleted.Load() {
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `{"message":"not found"}`)
								return rec.Result(), nil
							}
							_, _ = io.WriteString(rec, `{"id":"`+diskLower+`","name":"lag-disk","size":10,"state":"available","project_id":"`+projID+`"}`)
							return rec.Result(), nil
						case r.Method == http.MethodDelete && strings.EqualFold(r.URL.Path, "/api/v1/disks/"+diskLower):
							deleted.Store(true)
							rec.WriteHeader(http.StatusNoContent)
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				// Create Receipt B via real dropped disk_create so Key & KeyFingerprint match production.
				newProcess()
				if surface == "cli" {
					_, _, _ = runCLI(t, "", "--json", "--yes", "disk", "create", "lag-disk", "--size-gb", "10")
				} else {
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					_, _ = (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "disk_create",
						"arguments": map[string]any{"name": "lag-disk", "size_gb": 10, "confirmed": true},
					})
				}
				dropCreate.Store(false)

				dir := intent.Dir(w.dir)
				opened := intent.Pending(dir)
				if len(opened) != 1 {
					t.Fatalf("expected 1 open disk_create receipt B, got %d", len(opened))
				}
				recB := opened[0]
				// Open Receipt A (exact ID = D) with the exact same Key + KeyFingerprint.
				recA, err := intent.Open(dir, intent.Intent{
					Tool: "disk_create", Name: "lag-disk", ProjectID: projID,
					AcceptedID: diskLower, Key: recB.Key, KeyFingerprint: recB.KeyFingerprint,
					PID: deadProcessPID(t), StartedAt: now.Add(-time.Second),
					Sent: true, Ended: true, Counts: true,
				})
				if err != nil {
					t.Fatal(err)
				}

				now = now.Add(time.Minute)
				// Delete D WITHOUT prior doctor -> settles A with history.Deleted(D).
				newProcess()
				if surface == "cli" {
					code, out, errOut := runCLI(t, "", "--json", "--yes", "disk", "delete", diskLower)
					if code != 0 {
						t.Fatalf("CLI disk delete failed (code=%d): %s %s", code, out, errOut)
					}
				} else {
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "disk_delete",
						"arguments": map[string]any{"disk_id": diskLower, "confirmed": true},
					})
					if reply.isErr || reply.rpcErr != "" {
						t.Fatalf("MCP disk_delete failed: %+v", reply)
					}
				}

				// Verify A closed, B still open.
				pendingAfterDel := intent.Pending(dir)
				if len(pendingAfterDel) != 1 || pendingAfterDel[0].ID != recB.ID {
					t.Fatalf("after delete want only B (%s) open (A=%s closed), got %+v", recB.ID, recA.ID, pendingAfterDel)
				}

				// Run doctor while lagging disk_list STILL returns D.
				newProcess()
				if surface == "cli" {
					_, _, _ = runCLI(t, "", "--json", "doctor")
				} else {
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					_, _ = (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "doctor",
						"arguments": map[string]any{},
					})
				}

				// Receipt B MUST STILL BE OPEN!
				pendingAfterDoc := intent.Pending(dir)
				if len(pendingAfterDoc) != 1 || pendingAfterDoc[0].ID != recB.ID {
					t.Fatalf("doctor (%s/%s) closed ID-less receipt B against already-deleted disk D: pending=%+v", uuidCase.name, surface, pendingAfterDoc)
				}
			})
		}
	}
}

// Interrupted dns_zone_create (public -> private and private -> public, with
// known ID and without ID, CLI and MCP): doctor must not close the open receipt
// using an opposite-visibility zone, and repeating dns_zone_create remains
// protected (0 second POSTs).
func TestDNSVisibilityIsolation_DoctorAndRepeat_CLIAndMCP(t *testing.T) {
	const (
		otherZoneID = "00000019-4401-4401-8401-000000000099"
		knownZoneID = "00000019-4401-4401-8401-000000000011"
	)

	for _, tc := range []struct {
		name         string
		createVis    string
		withAccepted bool
	}{
		{"public_create_private_exists_no_id", "public", false},
		{"public_create_private_exists_known_id", "public", true},
		{"private_create_public_exists_no_id", "private", false},
		{"private_create_public_exists_known_id", "private", true},
	} {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run(tc.name+"/"+surface, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				var mu sync.Mutex
				posts := 0
				inner := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "dns.api.cloud.ru" {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/v1/publicZones":
							if tc.createVis == "private" {
								_, _ = io.WriteString(rec, `{"zones":[{"id":"`+otherZoneID+`","name":"iso.example.com.","domain":"iso.example.com.","state":"ZONE_STATUS_ACTIVE"}]}`)
							} else {
								_, _ = io.WriteString(rec, `{"zones":[]}`)
							}
							return rec.Result(), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v1/privateZones":
							if tc.createVis == "public" {
								_, _ = io.WriteString(rec, `{"zones":[{"id":"`+otherZoneID+`","name":"iso.example.com.","domain":"iso.example.com.","state":"ZONE_STATUS_ACTIVE"}]}`)
							} else {
								_, _ = io.WriteString(rec, `{"zones":[]}`)
							}
							return rec.Result(), nil
						case r.Method == http.MethodPost && (r.URL.Path == "/v1/publicZones" || r.URL.Path == "/v1/privateZones"):
							mu.Lock()
							posts++
							mu.Unlock()
							// Drop response mid-POST so open intent receipt stays on disk.
							return nil, io.ErrUnexpectedEOF
						}
					}
					return inner(r)
				}

				callZoneCreate := func() (int, string, string, bool) {
					newProcess()
					if surface == "cli" {
						cliArgs := []string{"--json", "--yes", "dns", "zone-create", "iso.example.com."}
						if tc.createVis == "private" {
							cliArgs = append(cliArgs, "--type", "private")
						}
						code, out, errOut := runCLI(t, "", cliArgs...)
						return code, out, errOut, code != 0
					}
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					mcpArgs := map[string]any{"domain": "iso.example.com.", "confirmed": true}
					if tc.createVis == "private" {
						mcpArgs["type"] = "private"
					}
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "dns_zone_create",
						"arguments": mcpArgs,
					})
					return 0, reply.text, reply.rpcErr, reply.isErr || reply.rpcErr != ""
				}

				// Step 1: First create POST drops mid-response -> leaves open intent with Visibility persisted.
				_, _, _, isErr := callZoneCreate()
				if !isErr {
					t.Fatalf("expected first interrupted create to fail")
				}
				dir := intent.Dir(w.dir)
				open := intent.Pending(dir)
				if len(open) != 1 {
					t.Fatalf("expected 1 open intent after dropped POST, got %d", len(open))
				}
				if open[0].Visibility != tc.createVis {
					t.Fatalf("open intent Visibility = %q, want %q", open[0].Visibility, tc.createVis)
				}
				if tc.createVis == "private" && open[0].LinkedVPCID == "" {
					t.Fatalf("private open intent missing LinkedVPCID: %+v", open[0])
				}
				if tc.withAccepted {
					open[0].AcceptedID = knownZoneID
					raw, err := json.MarshalIndent(open[0], "", "  ")
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, open[0].ID+".json"), raw, 0o600); err != nil {
						t.Fatal(err)
					}
				}

				// Step 2: Run doctor -> MUST NOT close receipt using opposite-visibility zone!
				newProcess()
				if surface == "cli" {
					_, _, _ = runCLI(t, "", "--json", "doctor")
				} else {
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					_, _ = (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "doctor",
						"arguments": map[string]any{},
					})
				}
				if left := intent.Pending(dir); len(left) != 1 {
					t.Fatalf("doctor closed %s intent using opposite-visibility zone: left=%d", tc.createVis, len(left))
				}

				// Step 3: Deleting the opposite-visibility zone MUST NOT close our open create receipt.
				delVis := "private"
				if tc.createVis == "private" {
					delVis = "public"
				}
				innerDel := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "dns.api.cloud.ru" {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/v1/privateZones/"+otherZoneID:
							_, _ = io.WriteString(rec, `{"id":"`+otherZoneID+`","name":"iso.example.com.","domain":"iso.example.com.","projectId":"`+pvProject+`","linkedVpcIds":[]}`)
							return rec.Result(), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v1/publicZones/"+otherZoneID:
							_, _ = io.WriteString(rec, `{"id":"`+otherZoneID+`","name":"iso.example.com.","domain":"iso.example.com.","projectId":"`+pvProject+`"}`)
							return rec.Result(), nil
						case r.Method == http.MethodDelete && (r.URL.Path == "/v1/publicZones/"+otherZoneID || r.URL.Path == "/v1/privateZones/"+otherZoneID):
							_, _ = io.WriteString(rec, `{"id":"00000019-4401-4401-8401-0000000000dd","done":true}`)
							return rec.Result(), nil
						}
					}
					return innerDel(r)
				}
				newProcess()
				if surface == "cli" {
					_, _, _ = runCLI(t, "", "--json", "--yes", "dns", "zone-delete", otherZoneID, "--type", delVis)
				} else {
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					_, _ = (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "dns_zone_delete",
						"arguments": map[string]any{"id": otherZoneID, "type": delVis, "confirmed": true},
					})
				}
				if left := intent.Pending(dir); len(left) != 1 {
					t.Fatalf("deleting opposite-visibility (%s) zone closed %s create intent: left=%d", delVis, tc.createVis, len(left))
				}

				// Step 4: Repeating create (unconfirmed preview) reports the interrupted receipt and sends 0 second POSTs.
				newProcess()
				var previewOut string
				if surface == "cli" {
					cliArgs := []string{"--json", "dns", "zone-create", "iso.example.com."}
					if tc.createVis == "private" {
						cliArgs = append(cliArgs, "--type", "private")
					}
					_, out, errOut := runCLI(t, "", cliArgs...)
					previewOut = out + errOut
				} else {
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					mcpArgs := map[string]any{"domain": "iso.example.com."}
					if tc.createVis == "private" {
						mcpArgs["type"] = "private"
					}
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "dns_zone_create",
						"arguments": mcpArgs,
					})
					previewOut = reply.text
				}
				if !strings.Contains(previewOut, "the cloud did not answer, the outcome is unknown") || !strings.Contains(previewOut, "confirmation_required") {
					t.Fatalf("repeat preview missing pending-operation warning / confirmation_required for open %s intent:\n%s", tc.createVis, previewOut)
				}
				mu.Lock()
				gotPosts := posts
				mu.Unlock()
				if gotPosts != 1 {
					t.Fatalf("POST count = %d, want 1 (0 second POSTs allowed)", gotPosts)
				}
			})
		}
	}
}

// Accepted dns_zone_create with UPPER-case resource_id, older than madeMaxAge
// (2h), whose operation returns done=false with the same UUID in lower-case
// returns status=waiting, repeat_of, and sends 1 POST across CLI and MCP.
func TestUppercaseResourceID_LowercaseOpRead_CLIAndMCP(t *testing.T) {
	const (
		opID      = "00000019-5501-4501-8501-000000000002"
		zoneUpper = "00000019-AAAA-4AAA-8AAA-000000000001"
		zoneLower = "00000019-aaaa-4aaa-8aaa-000000000001"
	)

	for _, surface := range []string{"cli_yes", "mcp_confirmed"} {
		t.Run(surface, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
			prevClock := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = prevClock })

			var mu sync.Mutex
			posts := 0
			inner := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "dns.api.cloud.ru" {
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodGet && (r.URL.Path == "/v1/publicZones" || r.URL.Path == "/v1/privateZones"):
						_, _ = io.WriteString(rec, `{"zones":[]}`)
						return rec.Result(), nil
					case r.Method == http.MethodPost && r.URL.Path == "/v1/publicZones":
						mu.Lock()
						posts++
						mu.Unlock()
						// Create returns UPPER-case resourceId.
						_, _ = io.WriteString(rec, `{"id":"`+opID+`","resourceId":"`+zoneUpper+`","done":false}`)
						return rec.Result(), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/"+opID:
						// Operation poll returns lower-case resourceId with done=false.
						_, _ = io.WriteString(rec, `{"id":"`+opID+`","resourceId":"`+zoneLower+`","done":false}`)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			callCreate := func() (int, string, string, bool) {
				newProcess()
				if surface == "cli_yes" {
					code, out, errOut := runCLI(t, "", "--json", "--yes", "dns", "zone-create", "case.example.com.")
					return code, out, errOut, code != 0
				}
				agent := mcp.New(toolEngine, "fixture")
				declareStateDir(agent)
				reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
					"name":      "dns_zone_create",
					"arguments": map[string]any{"domain": "case.example.com.", "confirmed": true},
				})
				return 0, reply.text, reply.rpcErr, reply.isErr || reply.rpcErr != ""
			}

			if code, out, errOut, isErr := callCreate(); isErr {
				t.Fatalf("initial create failed (code=%d): %s %s", code, out, errOut)
			}

			// Advance past madeMaxAge (2h + 5m).
			now = now.Add(2*time.Hour + 5*time.Minute)
			code, out, errOut, isErr := callCreate()
			if isErr {
				t.Fatalf("repeat create failed (code=%d): %s %s", code, out, errOut)
			}
			var parsed map[string]any
			if err := json.Unmarshal([]byte(out), &parsed); err != nil {
				t.Fatalf("decode repeat output: %v\n%s", err, out)
			}
			if parsed["status"] != "waiting" || parsed["repeat_of"] == nil {
				t.Fatalf("want status=waiting with repeat_of, got: %s", out)
			}
			mu.Lock()
			gotPosts := posts
			mu.Unlock()
			if gotPosts != 1 {
				t.Fatalf("POST count = %d, want 1", gotPosts)
			}
		})
	}
}

// End-to-end stack_destroy lifecycle:
//
//	destroy_failed -> cleanup_pending -> destroyed -> doctor
//	+ repeat already_destroyed (both CLI and MCP)
//
// All related open stack_destroy receipts for that job are closed upon reaching
// destroyed (and consistently on already_destroyed across CLI and MCP), doctor
// reports 0 pending operations, and another job's receipt stays untouched.
func TestStackDestroyLifecycleAndAlreadyDestroyedParity_CLIAndMCP(t *testing.T) {
	const (
		vmID  = "00000019-8801-4801-8801-00000000000a"
		fipID = "00000019-8801-4801-8801-00000000000f"
	)

	for _, surface := range []string{"cli", "mcp"} {
		t.Run(surface, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			// Route VM & FIP operations through the real HTTP CloudRuAdapter
			// backed by w.rt so our mock responses drive destroy_failed -> cleanup_pending -> destroyed.
			compute := provision.NewCloudRuAdapter(&http.Client{Transport: w.rt}, "")
			compute.SetToken("fake-token")
			prevEngine := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prevEngine(o)
				if err != nil {
					return nil, err
				}
				e.Cloud = compute
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			var mu sync.Mutex
			phase := 1 // 1: VM DELETE fails (destroy_failed); 2: VM deleted, FIP kept (cleanup_pending); 3: FIP gone (destroyed)
			vmExists := true
			fipExists := true
			inner := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					mu.Lock()
					curPhase := phase
					hasVM := vmExists
					hasFIP := fipExists
					mu.Unlock()
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
						if hasVM {
							_, _ = io.WriteString(rec, `{"items":[{"id":"`+vmID+`","name":"stk-vm","state":"running","floating_ip":"198.51.100.88"}],"total":1}`)
						} else {
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						}
						return rec.Result(), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmID:
						if hasVM {
							_, _ = io.WriteString(rec, `{"id":"`+vmID+`","name":"stk-vm","state":"running","floating_ip":"198.51.100.88"}`)
						} else {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"message":"not found"}`)
						}
						return rec.Result(), nil
					case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/vms/"+vmID:
						if curPhase == 1 {
							rec.WriteHeader(http.StatusServiceUnavailable)
							_, _ = io.WriteString(rec, `{"message":"transient 503"}`)
							return rec.Result(), nil
						}
						mu.Lock()
						vmExists = false
						mu.Unlock()
						rec.WriteHeader(http.StatusNoContent)
						return rec.Result(), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
						if hasFIP {
							if hasVM {
								_, _ = io.WriteString(rec, `{"items":[{"id":"`+fipID+`","name":"user-fip","ip_address":"198.51.100.88","vm":{"id":"`+vmID+`"}}],"total":1}`)
							} else {
								_, _ = io.WriteString(rec, `{"items":[{"id":"`+fipID+`","name":"user-fip","ip_address":"198.51.100.88"}],"total":1}`)
							}
						} else {
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						}
						return rec.Result(), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipID:
						if hasFIP {
							_, _ = io.WriteString(rec, `{"id":"`+fipID+`","name":"user-fip","ip_address":"198.51.100.88"}`)
						} else {
							rec.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(rec, `{"detail":"Floating IP not found"}`)
						}
						res := rec.Result()
						res.Request = r
						return res, nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/interfaces":
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups":
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			eng, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			projID := eng.Config.ProjectID
			jobID := "stk-0000000801"
			if surface == "mcp" {
				jobID = "stk-0000000802"
			}
			job := &stack.Job{
				ID:        jobID,
				ProjectID: projID,
				Status:    "done",
				Outputs:   map[string]string{"vm:0": vmID},
				Steps: []*stack.Step{{
					Key:        "vm:0",
					Tool:       "provision",
					Args:       map[string]any{"name": "stk-vm"},
					Status:     "done",
					ResourceID: vmID,
				}},
			}
			if err := job.Save(); err != nil {
				t.Fatal(err)
			}

			// Create an unrelated open stack_destroy receipt for another job to verify scoping.
			dir := intent.Dir(w.dir)
			otherRec, err := intent.Open(dir, intent.Intent{
				Tool: "stack_destroy", Target: "job_id=stk-0000000899", ProjectID: projID,
				Key: eng.Maker(), PID: deadProcessPID(t),
				StartedAt: time.Now().UTC().Add(-time.Minute), Sent: true, Ended: true, Counts: true,
			})
			if err != nil {
				t.Fatal(err)
			}

			callDestroy := func() (int, map[string]any, string, bool) {
				newProcess()
				if surface == "cli" {
					code, out, errOut := runCLI(t, "", "--json", "--yes", "stack", "destroy", job.ID)
					return code, parseObject(out), out + errOut, code != 0
				}
				agent := mcp.New(toolEngine, "fixture")
				declareStateDir(agent)
				reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
					"name":      "stack_destroy",
					"arguments": map[string]any{"job_id": job.ID, "confirmed": true},
				})
				return 0, parseObject(reply.text), reply.text, reply.isErr || reply.rpcErr != ""
			}

			countJobReceipts := func() int {
				n := 0
				for _, p := range intent.Pending(dir) {
					if p.Tool == "stack_destroy" && p.Target == "job_id="+job.ID {
						n++
					}
				}
				return n
			}

			// Phase 1: destroy_failed (leaves open stack_destroy receipt with FloatingIPRetained).
			_, _, raw1, isErr1 := callDestroy()
			if !isErr1 {
				t.Fatalf("phase 1 expected destroy_failed error, got: %s", raw1)
			}
			var capturedKeyFingerprint string
			var capturedKey = eng.Maker()
			for _, p := range intent.Pending(dir) {
				if p.Tool == "stack_destroy" && p.Target == "job_id="+job.ID {
					capturedKeyFingerprint = p.KeyFingerprint
					if p.Key != nil {
						capturedKey = p.Key
					}
					break
				}
			}
			if countJobReceipts() == 0 {
				t.Fatalf("phase 1 expected open stack_destroy receipt after destroy_failed")
			}

			// Phase 2: cleanup_pending (VM gone, user FIP still present).
			mu.Lock()
			phase = 2
			mu.Unlock()
			_, m2, raw2, isErr2 := callDestroy()
			if isErr2 || m2["status"] != "cleanup_pending" {
				t.Fatalf("phase 2 expected cleanup_pending, got isErr=%v raw=%s", isErr2, raw2)
			}

			// Phase 3: FIP released -> destroyed! ALL related stack_destroy receipts for job must close.
			mu.Lock()
			phase = 3
			fipExists = false
			mu.Unlock()
			_, m3, raw3, isErr3 := callDestroy()
			if isErr3 || m3["status"] != "destroyed" {
				t.Fatalf("phase 3 expected destroyed, got isErr=%v raw=%s", isErr3, raw3)
			}
			if got := countJobReceipts(); got != 0 {
				t.Fatalf("after destroyed (%s): %d open stack_destroy receipts remain for %s, want 0", surface, got, job.ID)
			}

			// Phase 4: Simulate a lingering open stack_destroy receipt for this already-destroyed job
			// and verify already_destroyed settles it consistently in BOTH CLI and MCP!
			if _, err := intent.Open(dir, intent.Intent{
				Tool: "stack_destroy", Target: "job_id=" + job.ID, ProjectID: projID,
				Key: capturedKey, KeyFingerprint: capturedKeyFingerprint, PID: deadProcessPID(t),
				StartedAt: time.Now().UTC().Add(-time.Minute), Sent: true, Ended: true, Counts: true,
				FloatingIPRetained: true,
			}); err != nil {
				t.Fatal(err)
			}
			_, m4, raw4, isErr4 := callDestroy()
			if isErr4 || m4["status"] != "already_destroyed" {
				t.Fatalf("phase 4 expected already_destroyed, got isErr=%v raw=%s", isErr4, raw4)
			}
			if got := countJobReceipts(); got != 0 {
				t.Fatalf("after already_destroyed (%s): %d open stack_destroy receipts remain for %s, want 0", surface, got, job.ID)
			}

			// Unrelated other job receipt MUST still be untouched, then remove it and verify doctor is clean.
			foundOther := false
			for _, p := range intent.Pending(dir) {
				if p.ID == otherRec.ID {
					foundOther = true
				}
			}
			if !foundOther {
				t.Fatalf("unrelated stack_destroy receipt %s was wrongly closed", otherRec.ID)
			}
			intent.Discard(otherRec)

			// Phase 5: doctor is clean (0 pending operations!).
			newProcess()
			var docOut string
			if surface == "cli" {
				_, out, _ := runCLI(t, "", "--json", "doctor")
				docOut = out
			} else {
				agent := mcp.New(toolEngine, "fixture")
				declareStateDir(agent)
				reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
					"name":      "doctor",
					"arguments": map[string]any{},
				})
				docOut = reply.text
			}
			if strings.Contains(docOut, "pending operation") {
				t.Fatalf("doctor (%s) still reports pending operation after full destroy:\n%s", surface, docOut)
			}
		})
	}
}

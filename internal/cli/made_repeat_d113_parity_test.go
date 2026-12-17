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
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// End-to-end CLI (--yes --json) and MCP (confirmed=true) matrix for D113
// accepted-create receipts past madeMaxAge (2h + 1m):
//   - ongoing operation (done=false) -> waiting, repeat_of, 1 POST, file kept
//   - done=true + list unavailable -> confirmation_required (CLI 3, MCP isError), 1 POST, file kept
//   - operation read error (503) -> confirmation_required (CLI 3, MCP isError), 1 POST, file kept
//   - non-read next step -> confirmation_required (CLI 3, MCP isError), 1 POST, file kept
//   - operation NOT_FOUND + list unavailable -> confirmation_required (CLI 3, MCP isError), 1 POST, file kept
//   - done=true + complete list confirms absence -> file retired, new POST sent (2 POSTs)
//   - direct list-by-id confirms absence (subnet_create) -> file retired, new POST sent (2 POSTs)
func TestMadeRepeat_PastMaxAge_D113Matrix_CLIAndMCP(t *testing.T) {
	prevBackoff := httpretry.DefaultBackoff
	httpretry.DefaultBackoff = time.Millisecond
	t.Cleanup(func() { httpretry.DefaultBackoff = prevBackoff })
	const (
		zoneID = "00000019-3333-4333-8333-000000000001"
		opID   = "00000019-3333-4333-8333-000000000002"
		subID  = "00000019-3333-4333-8333-000000000003"
	)

	type opMode string
	const (
		opRunning         opMode = "running_done_false"
		opDoneListFail    opMode = "done_true_list_unavailable"
		opReadError       opMode = "op_read_error"
		opNonReadNextStep opMode = "non_read_next_step"
		opNotFoundListErr opMode = "op_not_found_list_unavailable"
		opDoneListEmpty   opMode = "done_true_list_confirms_absence"
	)

	dnsCases := []struct {
		mode        opMode
		wantStatus  string
		wantReason  string
		wantCLICode int
		wantMCPErr  bool
		wantPosts   int
		wantFiles   int
	}{
		{mode: opRunning, wantStatus: "waiting", wantReason: "", wantCLICode: 0, wantMCPErr: false, wantPosts: 1, wantFiles: 1},
		{mode: opDoneListFail, wantStatus: "confirmation_required", wantReason: "CONFIRMATION_REQUIRED", wantCLICode: 3, wantMCPErr: true, wantPosts: 1, wantFiles: 1},
		{mode: opReadError, wantStatus: "confirmation_required", wantReason: "CONFIRMATION_REQUIRED", wantCLICode: 3, wantMCPErr: true, wantPosts: 1, wantFiles: 1},
		{mode: opNonReadNextStep, wantStatus: "confirmation_required", wantReason: "CONFIRMATION_REQUIRED", wantCLICode: 3, wantMCPErr: true, wantPosts: 1, wantFiles: 1},
		{mode: opNotFoundListErr, wantStatus: "confirmation_required", wantReason: "CONFIRMATION_REQUIRED", wantCLICode: 3, wantMCPErr: true, wantPosts: 1, wantFiles: 1},
		{mode: opDoneListEmpty, wantStatus: "creating", wantReason: "", wantCLICode: 0, wantMCPErr: false, wantPosts: 2, wantFiles: 1},
	}

	countMade := func(dir string) int {
		entries, err := os.ReadDir(tools.MadeDir(dir))
		if err != nil {
			return 0
		}
		n := 0
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".json") {
				n++
			}
		}
		return n
	}

	for _, tc := range dnsCases {
		for _, surface := range []string{"cli_yes", "mcp_confirmed"} {
			t.Run(string(tc.mode)+"/"+surface, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
				prevClock := clock.Now
				clock.Now = func() time.Time { return now }
				t.Cleanup(func() { clock.Now = prevClock })

				var mu sync.Mutex
				posts := 0
				phase2 := false
				inner := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "dns.api.cloud.ru" {
						mu.Lock()
						inPhase2 := phase2
						mu.Unlock()
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/v1/publicZones":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							if inPhase2 && (tc.mode == opDoneListFail || tc.mode == opNotFoundListErr) {
								rec.WriteHeader(http.StatusServiceUnavailable)
								_, _ = io.WriteString(rec, `{"message":"dns list unavailable"}`)
								return rec.Result(), nil
							}
							_, _ = io.WriteString(rec, `{"zones":[]}`)
							return rec.Result(), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v1/privateZones":
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(rec, `{"zones":[]}`)
							return rec.Result(), nil
						case r.Method == http.MethodPost && r.URL.Path == "/v1/publicZones":
							mu.Lock()
							posts++
							mu.Unlock()
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(rec, `{"id":"`+opID+`","resourceId":"`+zoneID+`","done":false}`)
							return rec.Result(), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/"+opID:
							rec := httptest.NewRecorder()
							rec.Header().Set("Content-Type", "application/json")
							switch tc.mode {
							case opRunning:
								_, _ = io.WriteString(rec, `{"id":"`+opID+`","resourceId":"`+zoneID+`","done":false}`)
							case opDoneListFail, opDoneListEmpty:
								_, _ = io.WriteString(rec, `{"id":"`+opID+`","resourceId":"`+zoneID+`","done":true}`)
							case opReadError:
								rec.WriteHeader(http.StatusServiceUnavailable)
								_, _ = io.WriteString(rec, `{"message":"operation read 503"}`)
							case opNotFoundListErr:
								rec.WriteHeader(http.StatusNotFound)
								_, _ = io.WriteString(rec, `{"code":5,"message":"not found"}`)
							default:
								_, _ = io.WriteString(rec, `{"id":"`+opID+`","resourceId":"`+zoneID+`","done":false}`)
							}
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				// Step 1: initial create accepted -> writes made/ receipt.
				newProcess()
				if surface == "cli_yes" {
					code, out, errOut := runCLI(t, "", "--json", "--yes", "dns", "zone-create", "d113.example.com.")
					if code != 0 {
						t.Fatalf("initial CLI create failed (code=%d):\n%s\n%s", code, out, errOut)
					}
				} else {
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "dns_zone_create",
						"arguments": map[string]any{"domain": "d113.example.com.", "confirmed": true},
					})
					if reply.isErr || reply.rpcErr != "" {
						t.Fatalf("initial MCP create failed: %+v", reply)
					}
				}
				if got := countMade(w.dir); got != 1 {
					t.Fatalf("expected 1 made receipt after initial create, got %d", got)
				}

				// For non_read_next_step, rewrite the made file's next step to a mutating tool.
				if tc.mode == opNonReadNextStep {
					entries, err := os.ReadDir(tools.MadeDir(w.dir))
					if err != nil {
						t.Fatal(err)
					}
					for _, e := range entries {
						if !strings.HasSuffix(e.Name(), ".json") {
							continue
						}
						p := filepath.Join(tools.MadeDir(w.dir), e.Name())
						raw, err := os.ReadFile(p)
						if err != nil {
							t.Fatal(err)
						}
						var m map[string]any
						if err := json.Unmarshal(raw, &m); err != nil {
							t.Fatal(err)
						}
						m["next"] = "dns_zone_delete"
						m["next_args"] = map[string]any{"id": zoneID}
						updated, err := json.Marshal(m)
						if err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(p, updated, 0o600); err != nil {
							t.Fatal(err)
						}
					}
				}

				// Advance clock past madeMaxAge (2h + 1m).
				now = now.Add(2*time.Hour + time.Minute)
				mu.Lock()
				phase2 = true
				mu.Unlock()

				// Step 2: repeat past madeMaxAge on CLI (--yes --json) or MCP (confirmed=true).
				newProcess()
				if surface == "cli_yes" {
					code, out, errOut := runCLI(t, "", "--json", "--yes", "dns", "zone-create", "d113.example.com.")
					if code != tc.wantCLICode {
						t.Fatalf("CLI exit code = %d, want %d\nstdout: %s\nstderr: %s", code, tc.wantCLICode, out, errOut)
					}
					if tc.wantReason != "" {
						if !strings.Contains(out+errOut, tc.wantReason) {
							t.Errorf("CLI output missing reason %q:\nstdout: %s\nstderr: %s", tc.wantReason, out, errOut)
						}
					} else {
						var parsed map[string]any
						if err := json.Unmarshal([]byte(out), &parsed); err != nil {
							t.Fatalf("decode CLI JSON: %v\n%s", err, out)
						}
						if parsed["status"] != tc.wantStatus {
							t.Errorf("CLI status = %v, want %q\n%s", parsed["status"], tc.wantStatus, out)
						}
						if tc.mode == opRunning && parsed["repeat_of"] == nil {
							t.Errorf("CLI waiting response missing repeat_of:\n%s", out)
						}
					}
				} else {
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "dns_zone_create",
						"arguments": map[string]any{"domain": "d113.example.com.", "confirmed": true},
					})
					if reply.isErr != tc.wantMCPErr || reply.rpcErr != "" {
						t.Fatalf("MCP isErr=%v rpcErr=%q, want isErr=%v\ntext=%s", reply.isErr, reply.rpcErr, tc.wantMCPErr, reply.text)
					}
					var parsed map[string]any
					if err := json.Unmarshal([]byte(reply.text), &parsed); err != nil {
						t.Fatalf("decode MCP JSON: %v\n%s", err, reply.text)
					}
					if parsed["status"] != tc.wantStatus {
						t.Errorf("MCP status = %v, want %q\n%s", parsed["status"], tc.wantStatus, reply.text)
					}
					if tc.wantReason != "" && parsed["reason"] != tc.wantReason {
						t.Errorf("MCP reason = %v, want %q\n%s", parsed["reason"], tc.wantReason, reply.text)
					}
					if tc.mode == opRunning && parsed["repeat_of"] == nil {
						t.Errorf("MCP waiting response missing repeat_of:\n%s", reply.text)
					}
				}

				mu.Lock()
				gotPosts := posts
				mu.Unlock()
				if gotPosts != tc.wantPosts {
					t.Errorf("POST count = %d, want %d", gotPosts, tc.wantPosts)
				}
				if gotFiles := countMade(w.dir); gotFiles != tc.wantFiles {
					t.Errorf("made receipt count = %d, want %d", gotFiles, tc.wantFiles)
				}
			})
		}
	}

	// Confirmed absent subnet past madeMaxAge (direct list-by-id count=0) retires receipt and allows new create.
	for _, surface := range []string{"cli_yes", "mcp_confirmed"} {
		t.Run("confirmed_absent_subnet/"+surface, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
			prevClock := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = prevClock })

			var mu sync.Mutex
			posts := 0
			inner := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" && r.URL.Path == "/api/v1/subnets" {
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					if r.Method == http.MethodPost {
						mu.Lock()
						posts++
						mu.Unlock()
						_, _ = io.WriteString(rec, `{"id":"`+subID+`","name":"sub-d113","subnet_address":"10.22.0.0/24","state":"creating"}`)
						return rec.Result(), nil
					}
					_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
					return rec.Result(), nil
				}
				return inner(r)
			}

			newProcess()
			if surface == "cli_yes" {
				code, out, errOut := runCLI(t, "", "--json", "--yes", "vpc", "subnet-create", "sub-d113", "--cidr", "10.22.0.0/24")
				if code != 0 {
					t.Fatalf("initial CLI subnet-create failed (code=%d):\n%s\n%s", code, out, errOut)
				}
			} else {
				agent := mcp.New(toolEngine, "fixture")
				declareStateDir(agent)
				reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
					"name":      "subnet_create",
					"arguments": map[string]any{"name": "sub-d113", "cidr": "10.22.0.0/24", "confirmed": true},
				})
				if reply.isErr || reply.rpcErr != "" {
					t.Fatalf("initial MCP subnet_create failed: %+v", reply)
				}
			}
			if got := countMade(w.dir); got != 1 {
				t.Fatalf("expected 1 made receipt, got %d", got)
			}

			now = now.Add(2*time.Hour + time.Minute)
			newProcess()
			if surface == "cli_yes" {
				code, out, errOut := runCLI(t, "", "--json", "--yes", "vpc", "subnet-create", "sub-d113", "--cidr", "10.22.0.0/24")
				if code != 0 {
					t.Fatalf("repeat CLI subnet-create failed (code=%d):\n%s\n%s", code, out, errOut)
				}
			} else {
				agent := mcp.New(toolEngine, "fixture")
				declareStateDir(agent)
				reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
					"name":      "subnet_create",
					"arguments": map[string]any{"name": "sub-d113", "cidr": "10.22.0.0/24", "confirmed": true},
				})
				if reply.isErr || reply.rpcErr != "" {
					t.Fatalf("repeat MCP subnet_create failed: %+v", reply)
				}
			}
			mu.Lock()
			gotPosts := posts
			mu.Unlock()
			if gotPosts != 2 {
				t.Errorf("POST /api/v1/subnets = %d, want 2 (retired absent receipt + new create)", gotPosts)
			}
			if gotFiles := countMade(w.dir); gotFiles != 1 {
				t.Errorf("made receipt count = %d, want 1", gotFiles)
			}
		})
	}

	// Verify disk_create repeat contract: after a lost create POST, a complete
	// list showing the disk refuses a second POST (USAGE), and an incomplete list
	// omitting total fails closed (API_ERROR) with 0 second POSTs.
	for _, surface := range []string{"cli_yes", "mcp_confirmed"} {
		for _, mode := range []string{"listed_blocks_duplicate", "incomplete_list_blocks_duplicate"} {
			t.Run("disk_create_"+mode+"/"+surface, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				var mu sync.Mutex
				posts := 0
				diskListed := false
				omitTotal := false
				inner := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" && r.URL.Path == "/api/v1/disks" {
						if r.Method == http.MethodPost {
							mu.Lock()
							posts++
							mu.Unlock()
							return nil, io.ErrUnexpectedEOF
						}
						mu.Lock()
						listed := diskListed
						badTotal := omitTotal
						mu.Unlock()
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if badTotal {
							_, _ = io.WriteString(rec, `{"items":[]}`)
							return rec.Result(), nil
						}
						if listed {
							_, _ = io.WriteString(rec, `{"items":[{"id":"00000019-4444-4444-8444-000000000011","name":"d107disk","size":10,"state":"available"}],"total":1}`)
							return rec.Result(), nil
						}
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					}
					return inner(r)
				}

				// First call: POST sent, connection drops before reply.
				newProcess()
				if surface == "cli_yes" {
					code, _, _ := runCLI(t, "", "--json", "--yes", "disk", "create", "d107disk", "--size-gb", "10")
					if code == 0 {
						t.Fatalf("first CLI disk create unexpectedly succeeded")
					}
				} else {
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "disk_create",
						"arguments": map[string]any{"name": "d107disk", "size_gb": 10, "confirmed": true},
					})
					if !reply.isErr {
						t.Fatalf("first MCP disk_create unexpectedly succeeded: %+v", reply)
					}
				}

				mu.Lock()
				if mode == "listed_blocks_duplicate" {
					diskListed = true
				} else {
					omitTotal = true
				}
				mu.Unlock()

				// Second call must NOT send a second POST.
				newProcess()
				if surface == "cli_yes" {
					code, out, errOut := runCLI(t, "", "--json", "--yes", "disk", "create", "d107disk", "--size-gb", "10")
					if code == 0 {
						t.Fatalf("second CLI disk create unexpectedly succeeded:\n%s\n%s", out, errOut)
					}
					if mode == "incomplete_list_blocks_duplicate" && !strings.Contains(out+errOut, "API_ERROR") {
						t.Errorf("incomplete disk list want API_ERROR:\n%s\n%s", out, errOut)
					}
				} else {
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "disk_create",
						"arguments": map[string]any{"name": "d107disk", "size_gb": 10, "confirmed": true},
					})
					if !reply.isErr {
						t.Fatalf("second MCP disk_create unexpectedly succeeded: %+v", reply)
					}
					if mode == "incomplete_list_blocks_duplicate" && !strings.Contains(reply.text, "API_ERROR") {
						t.Errorf("incomplete disk list want API_ERROR: %s", reply.text)
					}
				}
				mu.Lock()
				gotPosts := posts
				mu.Unlock()
				if gotPosts != 1 {
					t.Errorf("POST /api/v1/disks = %d, want 1", gotPosts)
				}
			})
		}
	}

	// Cross-visibility DNS zone isolation: a same-name zone in the
	// opposite visibility (private vs public) must never clear a pending
	// dns_zone_create receipt or allow a second POST — tested in both directions
	// across CLI and MCP, including when the operation omitted resourceId (mc.ID == "").
	const otherZoneID = "00000019-3333-4333-8333-000000000099"
	for _, tc := range []struct {
		name           string
		pendingVis     string
		clearReceiptID bool
	}{
		{name: "public_pending_private_same_name_exists", pendingVis: "public", clearReceiptID: false},
		{name: "public_pending_no_id_private_same_name_exists", pendingVis: "public", clearReceiptID: true},
		{name: "private_pending_public_same_name_exists", pendingVis: "private", clearReceiptID: false},
		{name: "private_pending_no_id_public_same_name_exists", pendingVis: "private", clearReceiptID: true},
	} {
		for _, surface := range []string{"cli_yes", "mcp_confirmed"} {
			t.Run("dns_visibility_"+tc.name+"/"+surface, func(t *testing.T) {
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
						case r.Method == http.MethodGet && r.URL.Path == "/v1/publicZones":
							if tc.pendingVis == "private" {
								_, _ = io.WriteString(rec, `{"zones":[{"id":"`+otherZoneID+`","name":"shared.example.com.","domain":"shared.example.com.","state":"ZONE_STATUS_ACTIVE"}]}`)
							} else {
								_, _ = io.WriteString(rec, `{"zones":[]}`)
							}
							return rec.Result(), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v1/privateZones":
							if tc.pendingVis == "public" {
								_, _ = io.WriteString(rec, `{"zones":[{"id":"`+otherZoneID+`","name":"shared.example.com.","domain":"shared.example.com.","state":"ZONE_STATUS_ACTIVE"}]}`)
							} else {
								_, _ = io.WriteString(rec, `{"zones":[]}`)
							}
							return rec.Result(), nil
						case r.Method == http.MethodPost && (r.URL.Path == "/v1/publicZones" || r.URL.Path == "/v1/privateZones"):
							mu.Lock()
							posts++
							mu.Unlock()
							_, _ = io.WriteString(rec, `{"id":"`+opID+`","resourceId":"`+zoneID+`","done":false}`)
							return rec.Result(), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/"+opID:
							_, _ = io.WriteString(rec, `{"id":"`+opID+`","resourceId":"`+zoneID+`","done":false}`)
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				callZoneCreate := func() (int, string, string, bool) {
					newProcess()
					if surface == "cli_yes" {
						cliArgs := []string{"--json", "--yes", "dns", "zone-create", "shared.example.com."}
						if tc.pendingVis == "private" {
							cliArgs = append(cliArgs, "--type", "private")
						}
						code, out, errOut := runCLI(t, "", cliArgs...)
						return code, out, errOut, code != 0
					}
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					mcpArgs := map[string]any{"domain": "shared.example.com.", "confirmed": true}
					if tc.pendingVis == "private" {
						mcpArgs["type"] = "private"
					}
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "dns_zone_create",
						"arguments": mcpArgs,
					})
					return 0, reply.text, reply.rpcErr, reply.isErr || reply.rpcErr != ""
				}

				// Step 1: initial create accepted -> writes made/ receipt.
				if code, out, errOut, isErr := callZoneCreate(); isErr {
					t.Fatalf("initial %s create failed (code=%d): %s %s", tc.pendingVis, code, out, errOut)
				}
				if got := countMade(w.dir); got != 1 {
					t.Fatalf("expected 1 made receipt after initial create, got %d", got)
				}
				if tc.clearReceiptID {
					entries, err := os.ReadDir(tools.MadeDir(w.dir))
					if err != nil {
						t.Fatal(err)
					}
					for _, e := range entries {
						if !strings.HasSuffix(e.Name(), ".json") {
							continue
						}
						p := filepath.Join(tools.MadeDir(w.dir), e.Name())
						raw, err := os.ReadFile(p)
						if err != nil {
							t.Fatal(err)
						}
						var m map[string]any
						if err := json.Unmarshal(raw, &m); err != nil {
							t.Fatal(err)
						}
						delete(m, "id")
						updated, err := json.Marshal(m)
						if err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(p, updated, 0o600); err != nil {
							t.Fatal(err)
						}
					}
				}

				// Step 2: repeat past madeMaxAge while same-name zone exists ONLY in opposite visibility.
				now = now.Add(2*time.Hour + time.Minute)
				code, out, errOut, isErr := callZoneCreate()
				if isErr {
					t.Fatalf("repeat %s create failed (code=%d): %s %s", tc.pendingVis, code, out, errOut)
				}
				var parsed map[string]any
				if err := json.Unmarshal([]byte(out), &parsed); err != nil {
					t.Fatalf("decode repeat output: %v\n%s", err, out)
				}
				if parsed["status"] != "waiting" || parsed["repeat_of"] == nil {
					t.Fatalf("expected status=waiting with repeat_of, got: %s", out)
				}
				mu.Lock()
				gotPosts := posts
				mu.Unlock()
				if gotPosts != 1 {
					t.Fatalf("POST count = %d, want 1 (opposite-visibility zone must not clear receipt)", gotPosts)
				}
				if gotFiles := countMade(w.dir); gotFiles != 1 {
					t.Fatalf("made receipt count = %d, want 1 (receipt must be preserved)", gotFiles)
				}
			})
		}
	}

	// subnet_create and disk_create with known ID and incomplete list
	// (missing total) on both reads past madeMaxAge must keep the receipt, send
	// only 1 POST, and return CONFIRMATION_REQUIRED (CLI exit 3 / MCP isError).
	const diskID = "00000019-3333-4333-8333-000000000004"
	for _, kind := range []string{"subnet_create", "disk_create"} {
		for _, surface := range []string{"cli_yes", "mcp_confirmed"} {
			t.Run("incomplete_list_known_id_"+kind+"/"+surface, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				// Route ListSubnets / ListDisks through the real HTTP CloudRuAdapter
				// (not previewCloud's static stub) so incomplete envelopes hit w.rt.extra.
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

				now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
				prevClock := clock.Now
				clock.Now = func() time.Time { return now }
				t.Cleanup(func() { clock.Now = prevClock })

				var mu sync.Mutex
				posts := 0
				phase2 := false
				inner := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					mu.Lock()
					inPhase2 := phase2
					mu.Unlock()
					if r.URL.Host == "compute.api.cloud.ru" {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
							_, _ = io.WriteString(rec, `[{"id":"`+pvZone+`","name":"ru.AZ-1"}]`)
							return rec.Result(), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disk-types":
							_, _ = io.WriteString(rec, `[{"id":"dt-1","name":"SSD"}]`)
							return rec.Result(), nil
						case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/price-calculation"):
							_, _ = io.WriteString(rec, `{"total_price":0}`)
							return rec.Result(), nil
						case kind == "subnet_create" && r.URL.Path == "/api/v1/subnets":
							if r.Method == http.MethodPost {
								mu.Lock()
								posts++
								mu.Unlock()
								_, _ = io.WriteString(rec, `{"id":"`+subID+`","name":"sub-inc","subnet_address":"10.23.0.0/24","state":"creating"}`)
								return rec.Result(), nil
							}
							if inPhase2 {
								_, _ = io.WriteString(rec, `{"items":[]}`)
								return rec.Result(), nil
							}
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						case kind == "disk_create" && r.URL.Path == "/api/v1/disks":
							if r.Method == http.MethodPost {
								mu.Lock()
								posts++
								mu.Unlock()
								_, _ = io.WriteString(rec, `{"id":"`+diskID+`","name":"disk-inc","size":10,"state":"creating"}`)
								return rec.Result(), nil
							}
							if inPhase2 {
								_, _ = io.WriteString(rec, `{"items":[]}`)
								return rec.Result(), nil
							}
							_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				invoke := func() (int, string, string, bool) {
					newProcess()
					if surface == "cli_yes" {
						var cliArgs []string
						if kind == "subnet_create" {
							cliArgs = []string{"--json", "--yes", "vpc", "subnet-create", "sub-inc", "--cidr", "10.23.0.0/24"}
						} else {
							cliArgs = []string{"--json", "--yes", "disk", "create", "disk-inc", "--size-gb", "10"}
						}
						code, out, errOut := runCLI(t, "", cliArgs...)
						return code, out, errOut, code != 0
					}
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					var mcpArgs map[string]any
					if kind == "subnet_create" {
						mcpArgs = map[string]any{"name": "sub-inc", "cidr": "10.23.0.0/24", "confirmed": true}
					} else {
						mcpArgs = map[string]any{"name": "disk-inc", "size_gb": 10, "confirmed": true}
					}
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      kind,
						"arguments": mcpArgs,
					})
					return 0, reply.text, reply.rpcErr, reply.isErr || reply.rpcErr != ""
				}

				if code, out, errOut, isErr := invoke(); isErr {
					t.Fatalf("initial %s failed (code=%d): %s %s", kind, code, out, errOut)
				}
				if got := countMade(w.dir); got != 1 {
					t.Fatalf("expected 1 made receipt after initial %s, got %d", kind, got)
				}

				now = now.Add(2*time.Hour + time.Minute)
				mu.Lock()
				phase2 = true
				mu.Unlock()

				code, out, errOut, isErr := invoke()
				if surface == "cli_yes" {
					if code != 3 {
						t.Fatalf("CLI exit code = %d, want 3\nstdout: %s\nstderr: %s", code, out, errOut)
					}
					if !strings.Contains(out+errOut, "CONFIRMATION_REQUIRED") {
						t.Fatalf("CLI output missing CONFIRMATION_REQUIRED:\nstdout: %s\nstderr: %s", out, errOut)
					}
				} else {
					if !isErr {
						t.Fatalf("MCP expected isError=true, got text=%s", out)
					}
					var parsed map[string]any
					if err := json.Unmarshal([]byte(out), &parsed); err != nil {
						t.Fatalf("decode MCP JSON: %v\n%s", err, out)
					}
					if parsed["status"] != "confirmation_required" || parsed["reason"] != "CONFIRMATION_REQUIRED" {
						t.Fatalf("MCP want confirmation_required/CONFIRMATION_REQUIRED, got %s", out)
					}
				}
				mu.Lock()
				gotPosts := posts
				mu.Unlock()
				if gotPosts != 1 {
					t.Fatalf("%s POST count = %d, want 1", kind, gotPosts)
				}
				if gotFiles := countMade(w.dir); gotFiles != 1 {
					t.Fatalf("%s made receipt count = %d, want 1", kind, gotFiles)
				}
			})
		}
	}
}

// HTTP 202 with {"id": "<operation-id>", "done": false} and no
// resource_id for dns_zone_create (public + private, CLI + MCP) must save a
// made/ receipt by operation_id; repeating the call polls the operation,
// returns status=waiting + repeat_of, and sends exactly 1 POST.
func TestMadeRepeat_HTTP202_OperationWithoutResourceID_DNSZone_CLIAndMCP(t *testing.T) {
	const opID = "00000019-5555-4555-8555-000000000001"
	for _, vis := range []string{"public", "private"} {
		for _, surface := range []string{"cli_yes", "mcp_confirmed"} {
			t.Run(vis+"/"+surface, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				now := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
				prevClock := clock.Now
				clock.Now = func() time.Time { return now }
				t.Cleanup(func() { clock.Now = prevClock })

				var mu sync.Mutex
				posts := 0
				opReads := 0
				inner := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "dns.api.cloud.ru" {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						switch {
						case r.Method == http.MethodGet && (r.URL.Path == "/v1/publicZones" || r.URL.Path == "/v1/privateZones"):
							_, _ = io.WriteString(rec, `{"zones":[]}`)
							return rec.Result(), nil
						case r.Method == http.MethodPost && (r.URL.Path == "/v1/publicZones" || r.URL.Path == "/v1/privateZones"):
							mu.Lock()
							posts++
							mu.Unlock()
							rec.WriteHeader(http.StatusAccepted)
							_, _ = io.WriteString(rec, `{"id":"`+opID+`","done":false}`)
							return rec.Result(), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/"+opID:
							mu.Lock()
							opReads++
							mu.Unlock()
							_, _ = io.WriteString(rec, `{"id":"`+opID+`","done":false}`)
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				callCreate := func() (int, string, string, bool) {
					newProcess()
					if surface == "cli_yes" {
						cliArgs := []string{"--json", "--yes", "dns", "zone-create", "noresid.example.com."}
						if vis == "private" {
							cliArgs = append(cliArgs, "--type", "private")
						}
						code, out, errOut := runCLI(t, "", cliArgs...)
						return code, out, errOut, code != 0
					}
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					mcpArgs := map[string]any{"domain": "noresid.example.com.", "confirmed": true}
					if vis == "private" {
						mcpArgs["type"] = "private"
					}
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "dns_zone_create",
						"arguments": mcpArgs,
					})
					return 0, reply.text, reply.rpcErr, reply.isErr || reply.rpcErr != ""
				}

				if code, out, errOut, isErr := callCreate(); isErr {
					t.Fatalf("initial %s create failed (code=%d): %s %s", vis, code, out, errOut)
				}
				entries, err := os.ReadDir(tools.MadeDir(w.dir))
				if err != nil {
					t.Fatalf("read made dir: %v", err)
				}
				if len(entries) != 1 {
					t.Fatalf("expected 1 made receipt for HTTP 202 without resource_id, got %d", len(entries))
				}

				// Repeat past madeMaxAge too to verify full D113 operation protection.
				now = now.Add(2*time.Hour + time.Minute)
				code, out, errOut, isErr := callCreate()
				if isErr {
					t.Fatalf("repeat %s create failed (code=%d): %s %s", vis, code, out, errOut)
				}
				var parsed map[string]any
				if err := json.Unmarshal([]byte(out), &parsed); err != nil {
					t.Fatalf("decode repeat output: %v\n%s", err, out)
				}
				if parsed["status"] != "waiting" {
					t.Fatalf("repeat status = %v, want waiting\n%s", parsed["status"], out)
				}
				rep, _ := parsed["repeat_of"].(map[string]any)
				if rep == nil || rep["operation_id"] != opID {
					t.Fatalf("repeat_of = %v, want operation_id=%s\n%s", parsed["repeat_of"], opID, out)
				}
				mu.Lock()
				gotPosts, gotOpReads := posts, opReads
				mu.Unlock()
				if gotPosts != 1 {
					t.Fatalf("POST count = %d, want 1", gotPosts)
				}
				if gotOpReads == 0 {
					t.Fatalf("expected repeat to poll GET /v1/operations/%s, got 0 reads", opID)
				}
			})
		}
	}
}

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
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/stack"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// CLI and MCP parity: stack_destroy with two running VMs sharing the step name
// where the second VM has missing, empty, or invalid created_time must return
// destroy_failed and issue 0 VM DELETE requests.
func TestStackDestroy_AmbiguousVMMissingCreatedTime_CLIAndMCP(t *testing.T) {
	const (
		vmA = "00000019-a100-4100-8100-00000000000a"
		vmB = "00000019-a100-4100-8100-00000000000b"
	)

	for _, tc := range []struct {
		name  string
		vm2CT string
	}{
		{"missing_created_time", ""},
		{"empty_created_time", `,"created_time":""`},
		{"broken_created_time", `,"created_time":"not-rfc3339"`},
	} {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run(tc.name+"/"+surface, func(t *testing.T) {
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

				var vmDeletes atomic.Int32
				inner := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						switch {
						case r.Method == http.MethodGet && (r.URL.Path == "/api/v1/vms" || r.URL.Path == "/api/v1.1/vms"):
							fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"dup-vm","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":%q,"name":"dup-vm","state":"running"%s}],"total":2}`, vmA, vmB, tc.vm2CT)
							return rec.Result(), nil
						case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/vms/"):
							vmDeletes.Add(1)
							rec.WriteHeader(http.StatusNoContent)
							return rec.Result(), nil
						}
					}
					return inner(r)
				}

				job := &stack.Job{
					ID:        "stk-0123456705",
					ProjectID: projID,
					Status:    "error",
					Outputs:   map[string]string{},
					Steps: []*stack.Step{{
						Key:       "vm",
						Tool:      "provision",
						Args:      map[string]any{"name": "dup-vm"},
						Status:    "error",
						Attempts:  1,
						WriteSent: true,
						StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
					}},
				}
				if err := job.Save(); err != nil {
					t.Fatal(err)
				}

				newProcess()
				if surface == "cli" {
					code, out, errOut := runCLI(t, "", "--json", "--yes", "stack", "destroy", job.ID)
					if code == 0 || (!strings.Contains(out+errOut, "destroy_failed") && !strings.Contains(out+errOut, "ambiguous")) {
						t.Fatalf("cli expected destroy_failed, got code=%d out=%s err=%s", code, out, errOut)
					}
				} else {
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "stack_destroy",
						"arguments": map[string]any{"job_id": job.ID, "confirmed": true},
					})
					var m map[string]any
					if !reply.isErr || json.Unmarshal([]byte(reply.text), &m) != nil || m["status"] != "destroy_failed" {
						t.Fatalf("mcp expected destroy_failed, got err=%v text=%s", reply.isErr, reply.text)
					}
				}
				if vmDeletes.Load() != 0 {
					t.Fatalf("%s sent %d VM DELETE requests, want 0", surface, vmDeletes.Load())
				}
			})
		}
	}
}

// CLI and MCP parity: k8s_add_nodepool without --zone (with resourceId, without
// resourceId, and HTTP 202 without resourceId) and k8s_create HTTP 202 without
// resourceId must send 1 POST, poll k8s_operation on repeats (waiting +
// repeat_of), and preserve the made receipt.
func TestK8sRepeatAndHTTP202_CLIAndMCP(t *testing.T) {
	const (
		clusterID  = "00000019-a200-4200-8200-000000000011"
		nodePoolID = "00000019-a200-4200-8200-000000000022"
		opID       = "00000019-a200-4200-8200-000000000033"
		subnetID   = "00000000-0000-0000-0000-0000000000d1"
		sgID       = "00000000-0000-0000-0000-0000000000c1"
		saID       = "00000019-a200-4200-8200-000000000056"
		flavorID   = "00000019-a200-4200-8200-000000000066"
		zoneUUID   = pvZone
	)

	for _, tc := range []struct {
		name       string
		tool       string
		postStatus int
		withResID  bool
	}{
		{"nodepool_200_with_id", "k8s_add_nodepool", http.StatusOK, true},
		{"nodepool_200_no_id", "k8s_add_nodepool", http.StatusOK, false},
		{"nodepool_202_no_id", "k8s_add_nodepool", http.StatusAccepted, false},
		{"cluster_202_no_id", "k8s_create", http.StatusAccepted, false},
	} {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run(tc.name+"/"+surface, func(t *testing.T) {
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

				var posts, opGets atomic.Int32
				inner := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					switch {
					case r.URL.Host == "mk8s.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools":
						_, _ = io.WriteString(rec, `{"nodePools":[]}`)
						return rec.Result(), nil
					case r.URL.Host == "mk8s.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+nodePoolID:
						fmt.Fprintf(rec, `{"id":%q,"clusterId":%q,"name":"workers-1","status":"CREATING"}`, nodePoolID, clusterID)
						return rec.Result(), nil
					case r.URL.Host == "mk8s.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/v3/clusters":
						_, _ = io.WriteString(rec, `{"clusters":[]}`)
						return rec.Result(), nil
					case r.URL.Host == "mk8s.api.cloud.ru" && r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/clusters/"):
						fmt.Fprintf(rec, `{"id":%q,"name":"main","projectId":%q,"controlPlane":{"zones":[%q]}}`, clusterID, projID, zoneUUID)
						return rec.Result(), nil
					case r.URL.Host == "mk8s.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/v3/productConfiguration":
						fmt.Fprintf(rec, `{"defaultZone":%q,"defaultChannel":"RELEASE_CHANNEL_REGULAR","flavors":[{"flavorId":%q,"name":"mk8s-2-4","cpu":2,"ram":4}],"zones":[{"zoneId":%q,"name":"ru.AZ-1"}],"channels":[{"channel":"RELEASE_CHANNEL_REGULAR","availableVersions":["1.30"]}]}`, zoneUUID, flavorID, zoneUUID)
						return rec.Result(), nil
					case r.URL.Host == "mk8s.api.cloud.ru" && r.Method == http.MethodPost && (r.URL.Path == "/v3/nodePools" || r.URL.Path == "/v3/clusters"):
						posts.Add(1)
						rec.WriteHeader(tc.postStatus)
						if tc.withResID {
							fmt.Fprintf(rec, `{"id":%q,"resourceId":%q,"done":false}`, opID, nodePoolID)
						} else {
							fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
						}
						return rec.Result(), nil
					case r.URL.Host == "mk8s.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/v3/operations/"+opID:
						opGets.Add(1)
						fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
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
					case r.URL.Host == "iam.api.cloud.ru" && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "service-accounts"):
						fmt.Fprintf(rec, `{"service_accounts":[{"id":%q,"name":"k8s-sa"}]}`, saID)
						return rec.Result(), nil
					}
					return inner(r)
				}

				invoke := func() map[string]any {
					t.Helper()
					newProcess()
					var raw string
					if surface == "cli" {
						var cliArgs []string
						if tc.tool == "k8s_add_nodepool" {
							cliArgs = []string{"--json", "--yes", "k8s", "add-nodepool", clusterID, "--name", "workers-1"}
						} else {
							cliArgs = []string{"--json", "--yes", "k8s", "create", "--name", "k8s-202", "--subnet-id", subnetID, "--cluster-sa-id", saID, "--zone", "ru.AZ-1"}
						}
						code, out, errOut := runCLI(t, "", cliArgs...)
						if code != 0 {
							t.Fatalf("cli %s failed (code=%d): out=%s err=%s", tc.tool, code, out, errOut)
						}
						raw = out
					} else {
						agent := mcp.New(toolEngine, "fixture")
						declareStateDir(agent)
						var mcpArgs map[string]any
						if tc.tool == "k8s_add_nodepool" {
							mcpArgs = map[string]any{"cluster_id": clusterID, "name": "workers-1", "confirmed": true}
						} else {
							mcpArgs = map[string]any{"name": "k8s-202", "subnet_id": subnetID, "cluster_sa_id": saID, "zone": "ru.AZ-1", "confirmed": true}
						}
						params := map[string]any{"name": tc.tool, "arguments": mcpArgs}
						var reply roAnswer
						if posts.Load() == 0 {
							reply, _ = createWithApproval(t, agent, params)
						} else {
							reply, _ = (roServers{}).stdio(t, agent, "tools/call", params)
						}
						if reply.isErr {
							t.Fatalf("mcp %s failed: %s", tc.tool, reply.text)
						}
						raw = reply.text
					}
					var m map[string]any
					if err := json.Unmarshal([]byte(raw), &m); err != nil {
						t.Fatalf("decode %s JSON: %v\n%s", surface, err, raw)
					}
					return m
				}

				m1 := invoke()
				if m1["status"] != "creating" || m1["operation_id"] != opID {
					t.Fatalf("call 1 want creating+opID, got %+v", m1)
				}
				for attempt := 2; attempt <= 3; attempt++ {
					m := invoke()
					if m["status"] != "waiting" || m["repeat_of"] == nil {
						t.Fatalf("call %d want waiting+repeat_of, got %+v", attempt, m)
					}
				}
				if posts.Load() != 1 {
					t.Fatalf("expected 1 POST, got %d", posts.Load())
				}
				if opGets.Load() != 2 {
					t.Fatalf("expected 2 operation GETs, got %d", opGets.Load())
				}
				entries, err := os.ReadDir(tools.MadeDir(w.dir))
				if err != nil || len(entries) != 1 {
					t.Fatalf("expected 1 preserved made receipt, got err=%v count=%d", err, len(entries))
				}
			})
		}
	}
}

// CLI and MCP parity: UUID case differences (vpc_id, cluster_id) and explicit
// vs default VPC on dns_zone_create must produce 1 POST and 0 duplicate receipts.
func TestUUIDCaseAndDefaultVPCCanonicalization_CLIAndMCP(t *testing.T) {
	const (
		vpcLower = "00000019-a300-4300-8300-0000000000aa"
		vpcUpper = "00000019-a300-4300-8300-0000000000AA"
		pgLower  = "00000019-a300-4300-8300-0000000000cc"
		pgUpper  = "00000019-a300-4300-8300-0000000000CC"
		opID     = "00000019-a300-4300-8300-0000000000bb"
	)

	for _, surface := range []string{"cli", "mcp"} {
		t.Run("dns_zone_default_then_explicit_upper/"+surface, func(t *testing.T) {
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
				case r.URL.Host == "vpc.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs":
					fmt.Fprintf(rec, `{"vpcs":[{"id":%q,"name":"default-vpc","default":true,"projectId":%q}]}`, vpcLower, projID)
					return rec.Result(), nil
				case r.URL.Host == "vpc.api.cloud.ru" && r.Method == http.MethodGet && (r.URL.Path == "/v1/vpcs/"+vpcLower || r.URL.Path == "/v1/vpcs/"+vpcUpper):
					fmt.Fprintf(rec, `{"id":%q,"name":"default-vpc","default":true,"projectId":%q}`, vpcLower, projID)
					return rec.Result(), nil
				case r.URL.Host == "dns.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/v1/dnsServers":
					fmt.Fprintf(rec, `{"servers":[{"vpcId":%q}]}`, vpcLower)
					return rec.Result(), nil
				case r.URL.Host == "dns.api.cloud.ru" && r.Method == http.MethodGet && (r.URL.Path == "/v1/publicZones" || r.URL.Path == "/v1/privateZones"):
					_, _ = io.WriteString(rec, `{"zones":[]}`)
					return rec.Result(), nil
				case r.URL.Host == "dns.api.cloud.ru" && r.Method == http.MethodPost && r.URL.Path == "/v1/privateZones":
					posts.Add(1)
					fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
					return rec.Result(), nil
				case r.URL.Host == "dns.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/v1/operations/"+opID:
					fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
					return rec.Result(), nil
				}
				return inner(r)
			}

			call := func(explicitVPC string) map[string]any {
				t.Helper()
				newProcess()
				var raw string
				if surface == "cli" {
					cliArgs := []string{"--json", "--yes", "dns", "zone-create", "priv.example.", "--type", "private"}
					if explicitVPC != "" {
						cliArgs = append(cliArgs, "--vpc-id", explicitVPC)
					}
					code, out, errOut := runCLI(t, "", cliArgs...)
					if code != 0 {
						t.Fatalf("cli dns zone-create failed (code=%d): out=%s err=%s", code, out, errOut)
					}
					raw = out
				} else {
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					mcpArgs := map[string]any{"domain": "priv.example.", "type": "private", "confirmed": true}
					if explicitVPC != "" {
						mcpArgs["vpc_id"] = explicitVPC
					}
					reply, _ := createWithApproval(t, agent, map[string]any{
						"name":      "dns_zone_create",
						"arguments": mcpArgs,
					})
					if reply.isErr {
						t.Fatalf("mcp dns_zone_create failed: %s", reply.text)
					}
					raw = reply.text
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(raw), &m); err != nil {
					t.Fatalf("decode JSON: %v\n%s", err, raw)
				}
				return m
			}

			m1 := call("")
			if m1["status"] != "creating" {
				t.Fatalf("call 1 want creating, got %+v", m1)
			}
			m2 := call(vpcUpper)
			if m2["status"] != "waiting" || m2["repeat_of"] == nil {
				t.Fatalf("call 2 want waiting+repeat_of, got %+v", m2)
			}
			if posts.Load() != 1 {
				t.Fatalf("expected 1 POST, got %d", posts.Load())
			}
			entries, err := os.ReadDir(tools.MadeDir(w.dir))
			if err != nil || len(entries) != 1 {
				t.Fatalf("expected 1 receipt (0 duplicates), got err=%v count=%d", err, len(entries))
			}
		})

		t.Run("pg_backup_create_cluster_uuid_case/"+surface, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			var posts atomic.Int32
			inner := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "postgresql.api.cloud.ru" {
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/backups"):
						_, _ = io.WriteString(rec, `{"backups":[]}`)
						return rec.Result(), nil
					case r.Method == http.MethodGet && (r.URL.Path == "/v1/clusters/"+pgLower || r.URL.Path == "/v1/clusters/"+pgUpper):
						fmt.Fprintf(rec, `{"id":%q,"name":"pg-main","status":"READY"}`, pgLower)
						return rec.Result(), nil
					case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/backups"):
						posts.Add(1)
						fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
						return rec.Result(), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/"+opID:
						fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			call := func(cid string) map[string]any {
				t.Helper()
				newProcess()
				var raw string
				if surface == "cli" {
					code, out, errOut := runCLI(t, "", "--json", "--yes", "pg", "backup-create", cid, "bk-1")
					if code != 0 {
						t.Fatalf("cli pg backup-create failed (code=%d): out=%s err=%s", code, out, errOut)
					}
					raw = out
				} else {
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
						"name":      "pg_backup_create",
						"arguments": map[string]any{"cluster_id": cid, "name": "bk-1", "confirmed": true},
					})
					if reply.isErr {
						t.Fatalf("mcp pg_backup_create failed: %s", reply.text)
					}
					raw = reply.text
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(raw), &m); err != nil {
					t.Fatalf("decode JSON: %v\n%s", err, raw)
				}
				return m
			}

			m1 := call(pgLower)
			if m1["status"] != "backing_up" && m1["status"] != "creating" {
				t.Fatalf("call 1 unexpected status: %+v", m1)
			}
			m2 := call(pgUpper)
			if m2["status"] != "waiting" || m2["repeat_of"] == nil {
				t.Fatalf("call 2 want waiting+repeat_of, got %+v", m2)
			}
			if posts.Load() != 1 {
				t.Fatalf("expected 1 POST, got %d", posts.Load())
			}
			entries, err := os.ReadDir(tools.MadeDir(w.dir))
			if err != nil || len(entries) != 1 {
				t.Fatalf("expected 1 receipt (0 duplicates), got err=%v count=%d", err, len(entries))
			}
		})
	}
}

// CLI and MCP parity: 2 consecutive doctor calls under persistent EIO on
// DurableSyncFile and DurableSyncDir must keep the receipt open after BOTH
// calls, and close cleanly on the 3rd call once EIO clears.
func TestDoctor_TwoConsecutiveCallsUnderPersistentSyncEIO_CLIAndMCP(t *testing.T) {
	const diskID = "00000019-a400-4400-8400-00000000000d"

	for _, mode := range []string{"file_eio", "dir_eio"} {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run(mode+"/"+surface, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				eng, err := toolEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				projID := eng.Config.ProjectID

				inner := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/disks" {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"sync-disk","state":"available","size":10}],"total":1}`, diskID)
						return rec.Result(), nil
					}
					return inner(r)
				}

				dir := intent.Dir(w.dir)
				if _, err := intent.Open(dir, intent.Intent{
					Tool: "disk_create", Name: "sync-disk", ProjectID: projID, AcceptedID: diskID,
					Key: eng.Maker(), KeyFingerprint: intent.KeyFingerprint(eng.Config.KeyID),
					PID: deadProcessPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
					Sent: true, Ended: true, Counts: true,
				}); err != nil {
					t.Fatal(err)
				}

				var failSync atomic.Bool
				failSync.Store(true)
				if mode == "file_eio" {
					prev := history.DurableSyncFile
					history.DurableSyncFile = func(f *os.File) error {
						if failSync.Load() {
							return syscall.EIO
						}
						return f.Sync()
					}
					t.Cleanup(func() { history.DurableSyncFile = prev })
				} else {
					prev := history.DurableSyncDir
					history.DurableSyncDir = func(d string) error {
						if failSync.Load() {
							return syscall.EIO
						}
						return config.SyncDir(d)
					}
					t.Cleanup(func() { history.DurableSyncDir = prev })
				}

				runDoctor := func() {
					t.Helper()
					newProcess()
					if surface == "cli" {
						code, out, errOut := runCLI(t, "", "--json", "doctor")
						if code != 0 {
							t.Fatalf("cli doctor failed (code=%d): out=%s err=%s", code, out, errOut)
						}
					} else {
						agent := mcp.New(toolEngine, "fixture")
						declareStateDir(agent)
						reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
							"name":      "doctor",
							"arguments": map[string]any{},
						})
						if reply.isErr {
							t.Fatalf("mcp doctor failed: %s", reply.text)
						}
					}
				}

				for attempt := 1; attempt <= 2; attempt++ {
					runDoctor()
					if left := intent.Pending(dir); len(left) != 1 {
						t.Fatalf("%s/%s attempt %d: receipt wrongly removed under persistent EIO (left=%d)", mode, surface, attempt, len(left))
					}
				}

				failSync.Store(false)
				runDoctor()
				if left := intent.Pending(dir); len(left) != 0 {
					t.Fatalf("%s/%s attempt 3: receipt should close once EIO clears (left=%d)", mode, surface, len(left))
				}
			})
		}
	}
}

// CLI and MCP parity: private DNS zone strict linkedVpcIds & legacy receipt
// checks in lostCreate, doctor, and delete settlement.
func TestDNSPrivateZoneStrictLinkedVPC_CLIAndMCP(t *testing.T) {
	const (
		vpcA   = "00000019-a500-4500-8500-00000000000a"
		vpcB   = "00000019-a500-4500-8500-00000000000b"
		zoneID = "00000019-a500-4500-8500-000000000011"
	)

	for _, surface := range []string{"cli", "mcp"} {
		t.Run("lostCreate_rejects_wrong_vpc/"+surface, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			eng, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			projID := eng.Config.ProjectID
			var posted atomic.Bool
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
					if posted.Load() {
						fmt.Fprintf(rec, `{"zones":[{"id":%q,"name":"priv.example.","domain":"priv.example.","state":"ACTIVE","linkedVpcIds":[%q]}]}`, zoneID, vpcB)
					} else {
						_, _ = io.WriteString(rec, `{"zones":[]}`)
					}
					return rec.Result(), nil
				case r.URL.Host == "dns.api.cloud.ru" && r.Method == http.MethodPost && r.URL.Path == "/v1/privateZones":
					posted.Store(true)
					_, _ = io.WriteString(rec, `{}`)
					return rec.Result(), nil
				}
				return inner(r)
			}

			newProcess()
			if surface == "cli" {
				code, out, errOut := runCLI(t, "", "--json", "--yes", "dns", "zone-create", "priv.example.", "--type", "private", "--vpc-id", vpcA)
				if code == 0 || strings.Contains(out, zoneID) {
					t.Fatalf("cli lostCreate wrongly adopted VPC_B zone: code=%d out=%s err=%s", code, out, errOut)
				}
			} else {
				agent := mcp.New(toolEngine, "fixture")
				declareStateDir(agent)
				reply, _ := createWithApproval(t, agent, map[string]any{
					"name":      "dns_zone_create",
					"arguments": map[string]any{"domain": "priv.example.", "type": "private", "vpc_id": vpcA, "confirmed": true},
				})
				if !reply.isErr || strings.Contains(reply.text, zoneID) {
					t.Fatalf("mcp lostCreate wrongly adopted VPC_B zone: err=%v text=%s", reply.isErr, reply.text)
				}
			}
		})

		t.Run("doctor_and_legacy_receipt_keep_open_without_vpc_proof/"+surface, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			eng, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			projID := eng.Config.ProjectID
			inner := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "dns.api.cloud.ru" && r.Method == http.MethodGet {
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/v1/publicZones":
						fmt.Fprintf(rec, `{"zones":[{"id":%q,"name":"legacy.example.","domain":"legacy.example.","state":"ACTIVE"}]}`, zoneID)
						return rec.Result(), nil
					case "/v1/privateZones":
						fmt.Fprintf(rec, `{"zones":[{"id":%q,"name":"priv.example.","domain":"priv.example.","state":"ACTIVE","linkedVpcIds":[]}]}`, zoneID)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			dir := intent.Dir(w.dir)
			// Private receipt with VPC_A against a listed zone with empty linkedVpcIds: [].
			if _, err := intent.Open(dir, intent.Intent{
				Tool: "dns_zone_create", Name: "priv.example.", ProjectID: projID,
				Visibility: "private", LinkedVPCID: vpcA, Args: []string{"domain", "type", "vpc_id"},
				Key: eng.Maker(), KeyFingerprint: intent.KeyFingerprint(eng.Config.KeyID),
				PID: deadProcessPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
				Sent: true, Ended: true, Counts: true,
			}); err != nil {
				t.Fatal(err)
			}
			// Legacy receipt without Args or Visibility.
			if _, err := intent.Open(dir, intent.Intent{
				Tool: "dns_zone_create", Name: "legacy.example.", ProjectID: projID,
				Key: eng.Maker(), KeyFingerprint: intent.KeyFingerprint(eng.Config.KeyID),
				PID: deadProcessPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
				Sent: true, Ended: true, Counts: true,
			}); err != nil {
				t.Fatal(err)
			}

			newProcess()
			if surface == "cli" {
				code, out, errOut := runCLI(t, "", "--json", "doctor")
				if code != 0 {
					t.Fatalf("cli doctor failed (code=%d): out=%s err=%s", code, out, errOut)
				}
			} else {
				agent := mcp.New(toolEngine, "fixture")
				declareStateDir(agent)
				reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{
					"name":      "doctor",
					"arguments": map[string]any{},
				})
				if reply.isErr {
					t.Fatalf("mcp doctor failed: %s", reply.text)
				}
			}
			if left := intent.Pending(dir); len(left) != 2 {
				t.Fatalf("%s doctor must keep both private(empty linkedVpcIds) and legacy(no Args) receipts open, left=%d", surface, len(left))
			}
		})
	}
}

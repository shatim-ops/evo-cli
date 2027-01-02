// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/stack"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// stack_destroy must treat a second live VM with the same name and missing,
// empty, null, or unparseable created_time as an obstacle to automatic VM
// selection (destroy_failed, 0 DELETEs, ResourceID left unset).
func TestStackDestroy_SameNameVMWithoutValidCreatedTimeForbidsAutoDelete(t *testing.T) {
	const (
		proj = "00000019-9100-4100-8100-000000000001"
		vmA  = "00000019-9100-4100-8100-00000000000a"
		vmB  = "00000019-9100-4100-8100-00000000000b"
	)

	cases := []struct {
		name    string
		vmsJSON string
	}{
		{
			name:    "second_missing_created_time",
			vmsJSON: `{"vms":[{"id":"` + vmA + `","name":"dup-vm","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"` + vmB + `","name":"dup-vm","state":"running"}]}`,
		},
		{
			name:    "second_empty_created_time",
			vmsJSON: `{"vms":[{"id":"` + vmA + `","name":"dup-vm","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"` + vmB + `","name":"dup-vm","state":"running","created_time":""}]}`,
		},
		{
			name:    "second_null_created_time",
			vmsJSON: `{"vms":[{"id":"` + vmA + `","name":"dup-vm","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"` + vmB + `","name":"dup-vm","state":"running","created_time":null}]}`,
		},
		{
			name:    "second_invalid_created_time",
			vmsJSON: `{"vms":[{"id":"` + vmA + `","name":"dup-vm","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"` + vmB + `","name":"dup-vm","state":"running","created_time":"not-a-timestamp"}]}`,
		},
		{
			name:    "first_missing_created_time_before_valid_second",
			vmsJSON: `{"vms":[{"id":"` + vmB + `","name":"dup-vm","state":"running"},{"id":"` + vmA + `","name":"dup-vm","state":"running","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stackHome(t)
			r, _ := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
			var deletes atomic.Int32
			r.Wrap("vm_list", func(Handler) Handler {
				return func(context.Context, map[string]any) (string, bool) { return tc.vmsJSON, false }
			})
			r.Wrap("destroy", func(Handler) Handler {
				return func(context.Context, map[string]any) (string, bool) {
					deletes.Add(1)
					return `{"status":"deleted"}`, false
				}
			})

			job := &stack.Job{
				ID:        "stk-0123456701",
				ProjectID: proj,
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

			out, text, isErr := callNamed(t, r, "stack_destroy", map[string]any{"job_id": job.ID, "confirmed": true})
			if !isErr || out["status"] != "destroy_failed" {
				t.Fatalf("expected destroy_failed, got isErr=%v text=%s", isErr, text)
			}
			if deletes.Load() != 0 {
				t.Fatalf("expected 0 VM deletes, got %d", deletes.Load())
			}
			reloaded, err := stack.LoadJob(job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if reloaded.Steps[0].ResourceID != "" || !reloaded.Steps[0].AmbiguousOutcome {
				t.Fatalf("step must keep empty ResourceID and AmbiguousOutcome=true, got %+v", reloaded.Steps[0])
			}
		})
	}
}

// asyncCreateOperation must be driven purely by Decl.Created.op and cover all
// async create tools, including k8s_add_nodepool.
func TestAsyncCreateOperation_DeclaredOnDecl(t *testing.T) {
	want := map[string]string{
		"ar_create":         "ar_operation",
		"cert_issue_le":     "cert_operation",
		"dns_zone_create":   "dns_operation",
		"dns_record_create": "dns_operation",
		"k8s_create":        "k8s_operation",
		"k8s_add_nodepool":  "k8s_operation",
		"k8s_add_addon":     "k8s_operation",
		"kafka_create":      "kafka_operation",
		"lb_create":         "lb_operation",
		"tg_create":         "lb_operation",
		"pg_create":         "pg_operation",
		"pg_backup_create":  "pg_operation",
		"redis_create":      "redis_operation",
		"vpc_create":        "vpc_operation",
		"vpc_route_create":  "vpc_operation",
	}
	for tool, op := range want {
		if got := asyncCreateOperation(tool); got != op {
			t.Errorf("asyncCreateOperation(%q) = %q, want %q", tool, got, op)
		}
	}
}

// k8s_add_nodepool without --zone (project resolved from cluster card) must
// send only 1 POST and poll k8s_operation on repeat, both when the POST returns
// resourceId and when it omits resourceId (including HTTP 202).
func TestK8sAddNodePool_WithoutZone_RepeatPollsOperationAndHandlesHTTP202(t *testing.T) {
	const (
		clusterID  = "00000019-9200-4200-8200-000000000011"
		nodePoolID = "00000019-9200-4200-8200-000000000022"
		opID       = "00000019-9200-4200-8200-000000000033"
		subnetID   = "00000019-9200-4200-8200-000000000044"
		sgID       = "00000019-9200-4200-8200-000000000055"
		flavorID   = "00000019-9200-4200-8200-000000000066"
		zoneUUID   = "00000019-9200-4200-8200-000000000077"
	)

	for _, tc := range []struct {
		name       string
		postStatus int
		withResID  bool
	}{
		{"http200_with_resource_id", http.StatusOK, true},
		{"http200_without_resource_id", http.StatusOK, false},
		{"http202_without_resource_id", http.StatusAccepted, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts, opGets atomic.Int32
			api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/v3/nodePools":
					_, _ = io.WriteString(rec, `{"nodePools":[]}`)
				case req.Method == http.MethodGet && req.URL.Path == "/v3/productConfiguration":
					fmt.Fprintf(rec, `{"defaultZone":%q,"defaultChannel":"RELEASE_CHANNEL_REGULAR","flavors":[{"flavorId":%q,"name":"mk8s-2-4","cpu":2,"ram":4}],"zones":[{"zoneId":%q,"name":"ru.AZ-1"}],"channels":[{"channel":"RELEASE_CHANNEL_REGULAR","availableVersions":["1.30"]}]}`, zoneUUID, flavorID, zoneUUID)
				case req.Method == http.MethodGet && req.URL.Path == "/v3/clusters/"+clusterID:
					fmt.Fprintf(rec, `{"id":%q,"name":"main","projectId":%q,"controlPlane":{"zones":[%q]}}`, clusterID, raProject, zoneUUID)
				case req.Method == http.MethodGet && req.URL.Path == "/api/v1/availability-zones":
					fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneUUID)
				case req.Method == http.MethodGet && req.URL.Path == "/api/v1/subnets":
					fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"sub-1","availability_zone":{"id":%q,"name":"ru.AZ-1"}}],"total":1}`, subnetID, zoneUUID)
				case req.Method == http.MethodGet && req.URL.Path == "/api/v1/security-groups":
					fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"sg-1","availability_zone":{"id":%q,"name":"ru.AZ-1"}}],"total":1}`, sgID, zoneUUID)
				case req.Method == http.MethodPost && req.URL.Path == "/v3/nodePools":
					posts.Add(1)
					rec.WriteHeader(tc.postStatus)
					if tc.withResID {
						fmt.Fprintf(rec, `{"id":%q,"resourceId":%q,"done":false}`, opID, nodePoolID)
					} else {
						fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
					}
				case req.Method == http.MethodGet && req.URL.Path == "/v3/operations/"+opID:
					opGets.Add(1)
					fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
				default:
					http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
				}
				return rec.Result(), nil
			})

			r := waitingRegistry(t, api)
			root, _ := r.stateDir()
			args := map[string]any{
				"cluster_id": clusterID,
				"name":       "workers-1",
				"confirmed":  true,
			}

			m1, text1, isErr1 := callNamed(t, r, "k8s_add_nodepool", args)
			if isErr1 || m1["status"] != "creating" || m1["operation_id"] != opID {
				t.Fatalf("call 1 failed: err=%v text=%s", isErr1, text1)
			}
			for attempt := 2; attempt <= 3; attempt++ {
				m, text, isErr := callNamed(t, r, "k8s_add_nodepool", args)
				if isErr || m["status"] != "waiting" || m["repeat_of"] == nil {
					t.Fatalf("call %d want waiting+repeat_of, got err=%v text=%s", attempt, isErr, text)
				}
			}
			if posts.Load() != 1 {
				t.Fatalf("expected exactly 1 POST, got %d", posts.Load())
			}
			if opGets.Load() != 2 {
				t.Fatalf("expected 2 operation GETs across 2 repeats, got %d", opGets.Load())
			}
			entries, err := os.ReadDir(MadeDir(root))
			if err != nil || len(entries) != 1 {
				t.Fatalf("expected 1 made receipt preserved, got err=%v count=%d", err, len(entries))
			}
		})
	}
}

// k8s_create with HTTP 202 and valid UUID (without resourceId) must save a made
// receipt and poll k8s_operation on repeat; an unsupported HTTP 202 body must
// keep unknown-outcome protection (no second POST).
func TestK8sCreate_HTTP202_ValidAndUnsupportedShapes(t *testing.T) {
	const (
		opID     = "00000019-9210-4210-8210-000000000033"
		subnetID = "00000019-9210-4210-8210-000000000044"
		saID     = "00000019-9210-4210-8210-000000000055"
		flavorID = "00000019-9210-4210-8210-000000000066"
		zoneUUID = "00000019-9210-4210-8210-000000000077"
	)

	makeAPI := func(postBody string, posts, opGets *atomic.Int32) roundTripFunc {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v3/clusters":
				_, _ = io.WriteString(rec, `{"clusters":[]}`)
			case req.Method == http.MethodGet && req.URL.Path == "/v3/productConfiguration":
				fmt.Fprintf(rec, `{"defaultZone":%q,"defaultChannel":"RELEASE_CHANNEL_REGULAR","flavors":[{"flavorId":%q,"name":"mk8s-2-4","cpu":2,"ram":4}],"zones":[{"zoneId":%q,"name":"ru.AZ-1"}],"channels":[{"channel":"RELEASE_CHANNEL_REGULAR","availableVersions":["1.30"]}]}`, zoneUUID, flavorID, zoneUUID)
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/availability-zones":
				fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneUUID)
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/subnets":
				fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"sub-1","availability_zone":{"id":%q,"name":"ru.AZ-1"}}],"total":1}`, subnetID, zoneUUID)
			case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "service-accounts"):
				fmt.Fprintf(rec, `{"service_accounts":[{"id":%q,"name":"k8s-sa"}]}`, saID)
			case req.Method == http.MethodPost && req.URL.Path == "/v3/clusters":
				posts.Add(1)
				rec.WriteHeader(http.StatusAccepted)
				_, _ = io.WriteString(rec, postBody)
			case req.Method == http.MethodGet && req.URL.Path == "/v3/operations/"+opID:
				opGets.Add(1)
				fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})
	}

	t.Run("accepted_202_without_resource_id_repeats_poll_operation", func(t *testing.T) {
		var posts, opGets atomic.Int32
		r := waitingRegistry(t, makeAPI(fmt.Sprintf(`{"id":%q,"done":false}`, opID), &posts, &opGets))
		args := map[string]any{
			"name": "k8s-202", "subnet_id": subnetID, "cluster_sa_id": saID,
			"zone": "ru.AZ-1", "confirmed": true,
		}
		m1, text1, isErr1 := callNamed(t, r, "k8s_create", args)
		if isErr1 || m1["status"] != "creating" || m1["operation_id"] != opID {
			t.Fatalf("call 1 failed: err=%v text=%s", isErr1, text1)
		}
		m2, text2, isErr2 := callNamed(t, r, "k8s_create", args)
		if isErr2 || m2["status"] != "waiting" || m2["repeat_of"] == nil {
			t.Fatalf("call 2 want waiting+repeat_of, got err=%v text=%s", isErr2, text2)
		}
		if posts.Load() != 1 || opGets.Load() != 1 {
			t.Fatalf("counts: posts=%d opGets=%d, want 1 and 1", posts.Load(), opGets.Load())
		}
	})

	t.Run("unsupported_202_body_keeps_unknown_outcome_protection", func(t *testing.T) {
		var posts, opGets atomic.Int32
		r := waitingRegistry(t, makeAPI(`{"accepted":true}`, &posts, &opGets))
		root, _ := r.stateDir()
		args := map[string]any{
			"name": "k8s-202-bad", "subnet_id": subnetID, "cluster_sa_id": saID,
			"zone": "ru.AZ-1", "confirmed": true,
		}
		_, _, isErr1 := callNamed(t, r, "k8s_create", args)
		if !isErr1 {
			t.Fatal("unsupported 202 body must return error")
		}
		if len(intent.Pending(intent.Dir(root))) != 1 {
			t.Fatalf("expected 1 open intent preserving protection, got %d", len(intent.Pending(intent.Dir(root))))
		}
		// Repeat without explicit fresh approval must not send a second POST.
		_, text2, isErr2 := callWithoutNewApproval(t, r, "k8s_create", args)
		if posts.Load() != 1 {
			t.Fatalf("unsupported 202 repeat sent %d POSTs, want 1 (err=%v text=%s)", posts.Load(), isErr2, text2)
		}
	})
}

// HTTP 404 on a collection list next_tool (e.g. disk_list or list_subnets) must
// never delete the made receipt or lift repeat protection.
func TestMadeRepeat_CollectionListHTTP404PreservesReceiptAndBlocksSecondPost(t *testing.T) {
	const (
		diskID   = "00000019-9300-4300-8300-000000000011"
		subnetID = "00000019-9300-4300-8300-000000000022"
	)

	for _, tc := range []struct {
		name     string
		tool     string
		listTool string
		resID    string
		args     map[string]any
	}{
		{
			name:     "disk_list_404",
			tool:     "disk_create",
			listTool: "disk_list",
			resID:    diskID,
			args:     map[string]any{"name": "d-404", "size_gb": 10, "confirmed": true},
		},
		{
			name:     "list_subnets_404",
			tool:     "subnet_create",
			listTool: "list_subnets",
			resID:    subnetID,
			args:     map[string]any{"name": "s-404", "subnet_address": "10.10.0.0/24", "confirmed": true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, root := targetRegistryWith(t, &namedDeleteCloud{}, config.Config{ProjectID: raProject, KeyID: "k-1", Secret: "s"})
			eng, _ := r.newEngine(nil)
			rec := intent.Intent{
				Tool:           tc.tool,
				Name:           stringArg(tc.args, "name"),
				ProjectID:      raProject,
				Key:            eng.Maker(),
				KeyFingerprint: makerFingerprint(eng),
				Canon:          r.canonArgs(tc.tool, tc.args),
			}
			ans := fmt.Sprintf(`{"status":"creating","disk":{"id":%q},"subnet_id":%q,"next_tool":%q}`, tc.resID, tc.resID, tc.listTool)
			if !r.rememberMade(t.Context(), rec, tc.args, ans, eng) {
				t.Fatalf("rememberMade failed for %s", tc.tool)
			}

			// Collection endpoint returns 404 (and also verify incomplete-list + 404 combination).
			var calls atomic.Int32
			r.Wrap(tc.listTool, func(Handler) Handler {
				return func(context.Context, map[string]any) (string, bool) {
					if calls.Add(1) == 1 {
						// First call (checkByListWithAbsence): incomplete / malformed list.
						return `{"items":"broken"}`, false
					}
					// Second call (next_tool read): HTTP 404 on collection endpoint.
					return `{"status":"error","reason":"NOT_FOUND","error":"404 collection not found"}`, true
				}
			})

			text, isErr, handled := r.repeatOfMade(context.Background(), tc.tool, tc.args)
			if !handled || isErr {
				t.Fatalf("expected handled waiting answer on collection 404, got handled=%v isErr=%v text=%s", handled, isErr, text)
			}
			var out map[string]any
			if err := json.Unmarshal([]byte(text), &out); err != nil || out["status"] != "waiting" || out["repeat_of"] == nil {
				t.Fatalf("unexpected repeat answer: %s", text)
			}
			entries, err := os.ReadDir(MadeDir(root))
			if err != nil || len(entries) != 1 {
				t.Fatalf("collection 404 must preserve made receipt, got err=%v entries=%d", err, len(entries))
			}
		})
	}
}

// UUID case differences (vpc_id, cluster_id) and explicit vs default VPC on
// dns_zone_create must resolve to the same made receipt (1 POST, 0 duplicate
// receipts), while opaque non-UUID IDs remain case-sensitive.
func TestMadeRepeat_UUIDCanonicalizationAndDefaultVPCMatch(t *testing.T) {
	const (
		vpcLower = "00000019-9400-4400-8400-0000000000aa"
		vpcUpper = "00000019-9400-4400-8400-0000000000AA"
		opID     = "00000019-9400-4400-8400-0000000000bb"
		pgLower  = "00000019-9400-4400-8400-0000000000cc"
		pgUpper  = "00000019-9400-4400-8400-0000000000CC"
	)

	t.Run("canonArgs_preserves_opaque_non_uuid_case", func(t *testing.T) {
		r := New(nil)
		k1 := madeKey("pg_backup_create", r.canonArgs("pg_backup_create", map[string]any{"cluster_id": "cluster-A", "name": "b1"}), "b1", "cluster_id=cluster-A")
		k2 := madeKey("pg_backup_create", r.canonArgs("pg_backup_create", map[string]any{"cluster_id": "cluster-a", "name": "b1"}), "b1", "cluster_id=cluster-a")
		if k1 == k2 {
			t.Fatal("opaque non-UUID cluster_id must remain case-sensitive in madeKey")
		}
		u1 := madeKey("pg_backup_create", r.canonArgs("pg_backup_create", map[string]any{"cluster_id": pgLower, "name": "b1"}), "b1", "cluster_id="+pgLower)
		u2 := madeKey("pg_backup_create", r.canonArgs("pg_backup_create", map[string]any{"cluster_id": pgUpper, "name": "b1"}), "b1", "cluster_id="+pgUpper)
		if u1 != u2 {
			t.Fatalf("UUID case difference produced distinct madeKeys: %s vs %s", u1, u2)
		}
	})

	for _, tc := range []struct {
		name  string
		args1 map[string]any
		args2 map[string]any
	}{
		{
			name:  "dns_zone_vpc_uuid_lower_then_upper",
			args1: map[string]any{"domain": "priv.example.", "type": "private", "vpc_id": vpcLower, "confirmed": true},
			args2: map[string]any{"domain": "priv.example.", "type": "private", "vpc_id": vpcUpper, "confirmed": true},
		},
		{
			name:  "dns_zone_default_vpc_then_explicit_upper",
			args1: map[string]any{"domain": "priv.example.", "type": "private", "confirmed": true},
			args2: map[string]any{"domain": "priv.example.", "type": "private", "vpc_id": vpcUpper, "confirmed": true},
		},
		{
			name:  "dns_zone_explicit_lower_then_default_vpc",
			args1: map[string]any{"domain": "priv.example.", "type": "private", "vpc_id": vpcLower, "confirmed": true},
			args2: map[string]any{"domain": "priv.example.", "type": "private", "confirmed": true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				switch {
				case req.Method == http.MethodGet && (req.URL.Path == "/v1/vpcs" || req.URL.Path == "/v1/vpcs/"+vpcLower || req.URL.Path == "/v1/vpcs/"+vpcUpper):
					if req.URL.Path == "/v1/vpcs" {
						fmt.Fprintf(rec, `{"vpcs":[{"id":%q,"name":"default-vpc","default":true,"projectId":%q}]}`, vpcLower, raProject)
					} else {
						fmt.Fprintf(rec, `{"id":%q,"name":"default-vpc","default":true,"projectId":%q}`, vpcLower, raProject)
					}
				case req.Method == http.MethodGet && req.URL.Path == "/v1/dnsServers":
					fmt.Fprintf(rec, `{"servers":[{"vpcId":%q}]}`, vpcLower)
				case req.Method == http.MethodGet && (req.URL.Path == "/v1/publicZones" || req.URL.Path == "/v1/privateZones"):
					_, _ = io.WriteString(rec, `{"zones":[]}`)
				case req.Method == http.MethodPost && req.URL.Path == "/v1/privateZones":
					posts.Add(1)
					fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
				case req.Method == http.MethodGet && req.URL.Path == "/v1/operations/"+opID:
					fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
				default:
					http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
				}
				return rec.Result(), nil
			})

			r := waitingRegistry(t, api)
			root, _ := r.stateDir()
			m1, text1, isErr1 := callNamed(t, r, "dns_zone_create", tc.args1)
			if isErr1 || m1["status"] != "creating" {
				t.Fatalf("call 1 failed: err=%v text=%s", isErr1, text1)
			}
			m2, text2, isErr2 := callNamed(t, r, "dns_zone_create", tc.args2)
			if isErr2 || m2["status"] != "waiting" || m2["repeat_of"] == nil {
				t.Fatalf("call 2 want waiting+repeat_of, got err=%v text=%s", isErr2, text2)
			}
			if posts.Load() != 1 {
				t.Fatalf("expected 1 POST, got %d", posts.Load())
			}
			entries, err := os.ReadDir(MadeDir(root))
			if err != nil || len(entries) != 1 {
				t.Fatalf("expected 1 made receipt (0 duplicates), got err=%v count=%d", err, len(entries))
			}
		})
	}
}

// Strict DNS visibility and linked_vpc_id checks in lostCreate, doctor,
// settleCreatedByDelete, and made receipt reconciliation, plus legacy receipts
// without recorded Args/visibility.
func TestDNSZone_StrictVisibilityAndLinkedVPCChecks(t *testing.T) {
	const (
		vpcA   = "00000019-9500-4500-8500-00000000000a"
		vpcB   = "00000019-9500-4500-8500-00000000000b"
		zoneID = "00000019-9500-4500-8500-000000000011"
	)

	// 1. lostCreate must reject a zone in VPC_B and zones with null/[]/missing linkedVpcIds.
	for _, tc := range []struct {
		name      string
		zonesJSON string
	}{
		{"wrong_vpc", fmt.Sprintf(`{"zones":[{"id":%q,"name":"priv.example.","domain":"priv.example.","state":"ACTIVE","linkedVpcIds":[%q]}]}`, zoneID, vpcB)},
		{"null_linked_vpcs", fmt.Sprintf(`{"zones":[{"id":%q,"name":"priv.example.","domain":"priv.example.","state":"ACTIVE","linkedVpcIds":null}]}`, zoneID)},
		{"empty_linked_vpcs", fmt.Sprintf(`{"zones":[{"id":%q,"name":"priv.example.","domain":"priv.example.","state":"ACTIVE","linkedVpcIds":[]}]}`, zoneID)},
		{"missing_linked_vpcs", fmt.Sprintf(`{"zones":[{"id":%q,"name":"priv.example.","domain":"priv.example.","state":"ACTIVE"}]}`, zoneID)},
	} {
		t.Run("lostCreate/"+tc.name, func(t *testing.T) {
			posted := false
			api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				switch {
				case req.Method == http.MethodGet && (req.URL.Path == "/v1/vpcs" || req.URL.Path == "/v1/vpcs/"+vpcA):
					fmt.Fprintf(rec, `{"id":%q,"name":"vpc-a","projectId":%q}`, vpcA, raProject)
				case req.Method == http.MethodGet && req.URL.Path == "/v1/dnsServers":
					fmt.Fprintf(rec, `{"servers":[{"vpcId":%q}]}`, vpcA)
				case req.Method == http.MethodGet && req.URL.Path == "/v1/privateZones":
					if posted {
						_, _ = io.WriteString(rec, tc.zonesJSON)
					} else {
						_, _ = io.WriteString(rec, `{"zones":[]}`)
					}
				case req.Method == http.MethodPost && req.URL.Path == "/v1/privateZones":
					posted = true
					_, _ = io.WriteString(rec, `{}`)
				default:
					http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
				}
				return rec.Result(), nil
			})
			r := waitingRegistry(t, api)
			m, text, isErr := callNamed(t, r, "dns_zone_create", map[string]any{
				"domain": "priv.example.", "type": "private", "vpc_id": vpcA, "confirmed": true,
			})
			if !isErr || m["zone_id"] != nil {
				t.Fatalf("lostCreate(%s) wrongly adopted zone: isErr=%v text=%s", tc.name, isErr, text)
			}
		})
	}

	// 2. doctor / dnsZoneMatchListedRow / dnsZoneMatchDeletedScope matrix.
	privIntent := intent.Intent{
		Tool: "dns_zone_create", Name: "priv.example.", ProjectID: raProject,
		Visibility: "private", LinkedVPCID: vpcA, Args: []string{"domain", "type", "vpc_id"},
	}
	for _, tc := range []struct {
		name      string
		row       map[string]any
		wantMatch bool
		wantValid bool
	}{
		{"matching_vpc_accepted", map[string]any{"id": zoneID, "name": "priv.example.", "visibility": "private", "linked_vpc_ids": []any{vpcA}}, true, true},
		{"wrong_vpc_rejected", map[string]any{"id": zoneID, "name": "priv.example.", "visibility": "private", "linked_vpc_ids": []any{vpcB}}, false, true},
		{"null_vpcs_fails_closed", map[string]any{"id": zoneID, "name": "priv.example.", "visibility": "private", "linked_vpc_ids": nil}, false, false},
		{"empty_vpcs_fails_closed", map[string]any{"id": zoneID, "name": "priv.example.", "visibility": "private", "linked_vpc_ids": []any{}}, false, false},
		{"missing_vpcs_fails_closed", map[string]any{"id": zoneID, "name": "priv.example.", "visibility": "private"}, false, false},
	} {
		t.Run("listed_row/"+tc.name, func(t *testing.T) {
			m, v := dnsZoneMatchListedRow(privIntent, tc.row)
			if m != tc.wantMatch || v != tc.wantValid {
				t.Fatalf("dnsZoneMatchListedRow = (%v, %v), want (%v, %v)", m, v, tc.wantMatch, tc.wantValid)
			}
		})
	}

	// Exact AcceptedID still allows closing even when linked_vpc_ids is empty after unlink.
	exactPriv := privIntent
	exactPriv.AcceptedID = zoneID
	if m, v := dnsZoneMatchListedRow(exactPriv, map[string]any{"id": zoneID, "name": "priv.example.", "visibility": "private", "linked_vpc_ids": []any{}}); !m || !v {
		t.Fatalf("exact AcceptedID should match even with empty linked_vpc_ids, got (%v, %v)", m, v)
	}

	// Delete scope: missing/empty/wrong VPC rejected; matching VPC accepted.
	if dnsZoneMatchDeletedScope(privIntent, "private", nil) {
		t.Fatal("nil deletedVPCIDs must not match private intent")
	}
	if dnsZoneMatchDeletedScope(privIntent, "private", []string{}) {
		t.Fatal("empty deletedVPCIDs must not match private intent")
	}
	if dnsZoneMatchDeletedScope(privIntent, "private", []string{vpcB}) {
		t.Fatal("mismatched deletedVPCIDs must not match private intent")
	}
	if !dnsZoneMatchDeletedScope(privIntent, "private", []string{vpcA}) {
		t.Fatal("matching deletedVPCIDs must match private intent")
	}

	// Legacy receipt without Args or Visibility stays open in both listed-row and delete-scope checks.
	legacyNoArgs := intent.Intent{Tool: "dns_zone_create", Name: "legacy.example.", ProjectID: raProject}
	if m, v := dnsZoneMatchListedRow(legacyNoArgs, map[string]any{"id": zoneID, "name": "legacy.example.", "visibility": "public"}); m || v {
		t.Fatalf("legacy receipt without Args must fail closed on listed row, got (%v, %v)", m, v)
	}
	if dnsZoneMatchDeletedScope(legacyNoArgs, "public", nil) {
		t.Fatal("legacy receipt without Args must stay open on delete scope")
	}
}

// Matrix test for missing/null/""/" "/wrong type/placeholder/duplicate IDs and
// statuses across doctor, settleCreatedByDelete, reviewProvisionRetry, and
// stack_destroy, while preserving exact-ID matching.
func TestListRowValidationMatrix_StrictIDAndStatusAndDuplicates(t *testing.T) {
	const (
		proj  = "00000019-9600-4600-8600-000000000001"
		idA   = "00000019-9600-4600-8600-00000000000a"
		idB   = "00000019-9600-4600-8600-00000000000b"
		idDel = "00000019-9600-4600-8600-00000000000d"
	)

	cases := []struct {
		name      string
		disksJSON string
		vmsJSON   string
	}{
		{
			name:      "status_missing",
			disksJSON: `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"id":"` + idB + `","name":"other"}]}`,
			vmsJSON:   `{"vms":[{"id":"` + idA + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"` + idB + `","name":"other","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:      "status_null",
			disksJSON: `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"id":"` + idB + `","name":"other","state":null}]}`,
			vmsJSON:   `{"vms":[{"id":"` + idA + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"` + idB + `","name":"other","state":null,"created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:      "status_empty",
			disksJSON: `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"id":"` + idB + `","name":"other","state":""}]}`,
			vmsJSON:   `{"vms":[{"id":"` + idA + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"` + idB + `","name":"other","state":"","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:      "status_blank",
			disksJSON: `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"id":"` + idB + `","name":"other","state":"   "}]}`,
			vmsJSON:   `{"vms":[{"id":"` + idA + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"` + idB + `","name":"other","state":"   ","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:      "status_wrong_type",
			disksJSON: `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"id":"` + idB + `","name":"other","state":123}]}`,
			vmsJSON:   `{"vms":[{"id":"` + idA + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"` + idB + `","name":"other","state":123,"created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:      "status_placeholder_nil",
			disksJSON: `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"id":"` + idB + `","name":"other","state":"<nil>"}]}`,
			vmsJSON:   `{"vms":[{"id":"` + idA + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"` + idB + `","name":"other","state":"<nil>","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:      "id_placeholder_nil",
			disksJSON: `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"id":"<nil>","name":"other","state":"available"}]}`,
			vmsJSON:   `{"vms":[{"id":"` + idA + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"<nil>","name":"other","state":"running","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:      "id_placeholder_null",
			disksJSON: `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"id":"null","name":"other","state":"available"}]}`,
			vmsJSON:   `{"vms":[{"id":"` + idA + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"null","name":"other","state":"running","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:      "id_placeholder_undefined",
			disksJSON: `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"id":"undefined","name":"other","state":"available"}]}`,
			vmsJSON:   `{"vms":[{"id":"` + idA + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"undefined","name":"other","state":"running","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:      "id_placeholder_bangs",
			disksJSON: `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"id":"!!","name":"other","state":"available"}]}`,
			vmsJSON:   `{"vms":[{"id":"` + idA + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"!!","name":"other","state":"running","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:      "id_control_newline",
			disksJSON: `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"id":"bad\nid","name":"other","state":"available"}]}`,
			vmsJSON:   `{"vms":[{"id":"` + idA + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"bad\nid","name":"other","state":"running","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:      "duplicate_same_id",
			disksJSON: `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"id":"` + idA + `","name":"other","state":"available"}]}`,
			vmsJSON:   `{"vms":[{"id":"` + idA + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"` + idA + `","name":"other","state":"running","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
	}

	for _, tc := range cases {
		t.Run("doctor_name_only/"+tc.name, func(t *testing.T) {
			r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
			r.Wrap("disk_list", func(Handler) Handler {
				return func(context.Context, map[string]any) (string, bool) { return tc.disksJSON, false }
			})
			eng, _ := r.newEngine(nil)
			dir := intent.Dir(root)
			if _, err := intent.Open(dir, intent.Intent{
				Tool: "disk_create", Name: "alpha", ProjectID: proj,
				Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
				PID: exitedPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
				Sent: true, Ended: true, Counts: true,
			}); err != nil {
				t.Fatal(err)
			}
			_, _ = r.doctorRecords(context.Background(), root, eng, proj)
			if left := intent.Pending(dir); len(left) != 1 {
				t.Fatalf("doctor closed name-only receipt despite %s: left=%d", tc.name, len(left))
			}
		})

		t.Run("settleCreatedByDelete/"+tc.name, func(t *testing.T) {
			r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
			remaining := strings.ReplaceAll(tc.disksJSON, idA, idDel)
			r.Wrap("disk_list", func(Handler) Handler {
				return func(context.Context, map[string]any) (string, bool) { return remaining, false }
			})
			eng, _ := r.newEngine(nil)
			dir := intent.Dir(root)
			if _, err := intent.Open(dir, intent.Intent{
				Tool: "disk_create", Name: "alpha", ProjectID: proj,
				Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
				PID: exitedPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
				Sent: true, Ended: true, Counts: true,
			}); err != nil {
				t.Fatal(err)
			}
			ctx := context.WithValue(context.Background(), callRecordsKey{}, &callRecords{})
			noteDeletedTarget(ctx, proj, []string{"alpha"}, "")
			r.settleCreatedByDelete(ctx, dir, intent.Intent{
				Tool: "disk_delete", ProjectID: proj, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			}, map[string]any{"disk_id": idDel}, history.Outcome{Kind: "disk", ResourceID: idDel, Result: history.Deleted}, eng)
			if left := intent.Pending(dir); len(left) != 1 {
				t.Fatalf("settleCreatedByDelete closed receipt despite %s: left=%d", tc.name, len(left))
			}
		})

		t.Run("listProvisionVMs/"+tc.name, func(t *testing.T) {
			r, _ := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
			r.Wrap("vm_list", func(Handler) Handler {
				return func(context.Context, map[string]any) (string, bool) { return tc.vmsJSON, false }
			})
			if _, ok, _ := listProvisionVMs(context.Background(), r, proj); ok {
				t.Fatalf("listProvisionVMs accepted %s", tc.name)
			}
		})
	}

	// Exact-ID doctor recovery still succeeds even when a neighbor row has invalid status/ID.
	t.Run("exact_id_preserved_despite_bad_neighbor", func(t *testing.T) {
		r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
		r.Wrap("disk_list", func(Handler) Handler {
			return func(context.Context, map[string]any) (string, bool) {
				return `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"id":"<nil>","name":"other","state":"<nil>"}]}`, false
			}
		})
		eng, _ := r.newEngine(nil)
		dir := intent.Dir(root)
		if _, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", ProjectID: proj, AcceptedID: idA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
			Sent: true, Ended: true, Counts: true,
		}); err != nil {
			t.Fatal(err)
		}
		_, _ = r.doctorRecords(context.Background(), root, eng, proj)
		if left := intent.Pending(dir); len(left) != 0 {
			t.Fatalf("exact AcceptedID receipt should still close, left=%d", len(left))
		}
	})
}

// Own Deleted(A) in the journal after an earlier unlink failure must lock in
// resource A across doctor, settleCreatedByDelete, reviewProvisionRetry, and
// callsOn so a later resource B with the same name is never recorded as Found(B).
func TestOwnDeletedOutcomeLocksResourceAndPreventsFoundB(t *testing.T) {
	const (
		proj = "00000019-9700-4700-8700-000000000001"
		resA = "00000019-9700-4700-8700-00000000000a"
		resB = "00000019-9700-4700-8700-00000000000b"
	)

	t.Run("doctor_removes_settled_receipt_without_writing_Found_B", func(t *testing.T) {
		r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
		r.Wrap("disk_list", func(Handler) Handler {
			return func(context.Context, map[string]any) (string, bool) {
				return `{"disks":[{"id":"` + resB + `","name":"shared","state":"available"}]}`, false
			}
		})
		eng, _ := r.newEngine(nil)
		dir := intent.Dir(root)
		in, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "shared", ProjectID: proj,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
			Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := history.AppendDurable(history.DirOf(dir), history.Line{
			Time: time.Date(2026, 12, 16, 12, 1, 0, 0, time.UTC).Format(time.RFC3339),
			Tool: "disk_create", ProjectID: proj, Name: "shared", Kind: "disk",
			IntentID: in.ID, ResourceID: resA, Outcome: history.Deleted,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
		}); err != nil {
			t.Fatal(err)
		}

		_, _ = r.doctorRecords(context.Background(), root, eng, proj)
		if left := intent.Pending(dir); len(left) != 0 {
			t.Fatalf("doctor should remove already-settled Deleted(A) receipt, left=%d", len(left))
		}
		j, err := history.ReadAll(history.DirOf(dir), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range j.Lines {
			if l.IntentID == in.ID && l.Outcome == history.Found && l.ResourceID == resB {
				t.Fatalf("doctor falsely wrote Found(B) after Deleted(A): %+v", l)
			}
		}
	})

	t.Run("callsOn_does_not_settle_to_Found_B_after_Deleted_A", func(t *testing.T) {
		r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
		r.Wrap("disk_list", func(Handler) Handler {
			return func(context.Context, map[string]any) (string, bool) {
				return `{"disks":[{"id":"` + resB + `","name":"shared","state":"available"}]}`, false
			}
		})
		eng, _ := r.newEngine(nil)
		dir := intent.Dir(root)
		in, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "shared", ProjectID: proj,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
			Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := history.AppendDurable(history.DirOf(dir), history.Line{
			Time: time.Date(2026, 12, 16, 12, 1, 0, 0, time.UTC).Format(time.RFC3339),
			Tool: "disk_create", ProjectID: proj, Name: "shared", Kind: "disk",
			IntentID: in.ID, ResourceID: resA, Outcome: history.Deleted,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
		}); err != nil {
			t.Fatal(err)
		}

		mine := r.callsOn(context.Background(), "disk_create", map[string]any{"name": "shared"}, false)
		if len(mine) != 0 {
			t.Fatalf("callsOn should settle already-Deleted(A) receipt cleanly, got mine=%+v", mine)
		}
		j, err := history.ReadAll(history.DirOf(dir), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range j.Lines {
			if l.IntentID == in.ID && l.Outcome == history.Found && l.ResourceID == resB {
				t.Fatalf("callsOn falsely wrote Found(B) after Deleted(A): %+v", l)
			}
		}
	})

	t.Run("settleCreatedByDelete_does_not_match_B_after_Deleted_A", func(t *testing.T) {
		r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
		r.Wrap("disk_list", func(Handler) Handler {
			return func(context.Context, map[string]any) (string, bool) { return `{"disks":[]}`, false }
		})
		eng, _ := r.newEngine(nil)
		dir := intent.Dir(root)
		in, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "shared", ProjectID: proj,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
			Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := history.AppendDurable(history.DirOf(dir), history.Line{
			Time: time.Date(2026, 12, 16, 12, 1, 0, 0, time.UTC).Format(time.RFC3339),
			Tool: "disk_create", ProjectID: proj, Name: "shared", Kind: "disk",
			IntentID: in.ID, ResourceID: resA, Outcome: history.Deleted,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
		}); err != nil {
			t.Fatal(err)
		}

		ctx := context.WithValue(context.Background(), callRecordsKey{}, &callRecords{})
		noteDeletedTarget(ctx, proj, []string{"shared"}, "")
		r.settleCreatedByDelete(ctx, dir, intent.Intent{
			Tool: "disk_delete", ProjectID: proj, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
		}, map[string]any{"disk_id": resB}, history.Outcome{Kind: "disk", ResourceID: resB, Result: history.Deleted}, eng)

		if left := intent.Pending(dir); len(left) != 1 {
			t.Fatalf("deleting B must not close receipt already locked to Deleted(A), left=%d", len(left))
		}
	})
}

// pgBackupID must compare UUIDs case-insensitively while keeping opaque non-UUID
// identifiers strictly case-sensitive.
func TestPgBackupID_UUIDVsOpaqueCaseSensitivity(t *testing.T) {
	const (
		clLower = "00000019-9800-4800-8800-0000000000aa"
		clUpper = "00000019-9800-4800-8800-0000000000AA"
		opLower = "00000019-9800-4800-8800-0000000000bb"
		opUpper = "00000019-9800-4800-8800-0000000000BB"
	)
	if pgBackupID(clUpper, clLower, opLower) {
		t.Fatal("UUID matching cluster_id in different case must be rejected as backup ID")
	}
	if pgBackupID(opUpper, clLower, opLower) {
		t.Fatal("UUID matching operation_id in different case must be rejected as backup ID")
	}
	if !pgBackupID("bak-A", "bak-a", "op-a") {
		t.Fatal("opaque ID differing only in case from cluster_id must be treated as distinct")
	}
	if pgBackupID("bak-A", "bak-A", "op-a") {
		t.Fatal("exact opaque match with cluster_id must be rejected")
	}
}

// Consecutive doctor calls under persistent EIO on DurableSyncFile or
// DurableSyncDir must keep the receipt open after BOTH calls, and close cleanly
// once EIO clears. Likewise, stack_destroy under persistent EIO on
// stack.DurableSyncDir must not flip to already_destroyed, and saveMade must
// use durable file+dir sync.
func TestDurableSync_RepeatCallsUnderPersistentEIO(t *testing.T) {
	const (
		proj  = "00000019-9900-4900-8900-000000000001"
		dskID = "00000019-9900-4900-8900-00000000000d"
	)

	for _, mode := range []string{"file_eio", "dir_eio"} {
		t.Run("doctor_two_consecutive_calls_under_EIO/"+mode, func(t *testing.T) {
			r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
			r.Wrap("disk_list", func(Handler) Handler {
				return func(context.Context, map[string]any) (string, bool) {
					return `{"disks":[{"id":"` + dskID + `","name":"sync-disk","state":"available"}]}`, false
				}
			})
			eng, _ := r.newEngine(nil)
			dir := intent.Dir(root)
			if _, err := intent.Open(dir, intent.Intent{
				Tool: "disk_create", Name: "sync-disk", ProjectID: proj, AcceptedID: dskID,
				Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
				PID: exitedPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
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

			for attempt := 1; attempt <= 2; attempt++ {
				_, _ = r.doctorRecords(context.Background(), root, eng, proj)
				if left := intent.Pending(dir); len(left) != 1 {
					t.Fatalf("attempt %d (%s): receipt was wrongly deleted while EIO persisted, left=%d", attempt, mode, len(left))
				}
			}

			failSync.Store(false)
			_, _ = r.doctorRecords(context.Background(), root, eng, proj)
			if left := intent.Pending(dir); len(left) != 0 {
				t.Fatalf("attempt 3 (%s): receipt should close once EIO clears, left=%d", mode, len(left))
			}
			j, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatal(err)
			}
			foundCount := 0
			for _, l := range j.Lines {
				if l.Outcome == history.Found && l.ResourceID == dskID {
					foundCount++
				}
			}
			if foundCount != 1 {
				t.Fatalf("expected exactly 1 Found line after retry, got %d", foundCount)
			}
		})
	}

	t.Run("stack_destroy_two_consecutive_calls_under_SyncDir_EIO", func(t *testing.T) {
		stackHome(t)
		r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
		r.Wrap("secret_delete", func(Handler) Handler {
			return func(context.Context, map[string]any) (string, bool) { return `{"status":"deleted"}`, false }
		})
		eng, _ := r.newEngine(nil)
		job := &stack.Job{
			ID:        "stk-0123456702",
			ProjectID: proj,
			Status:    "done",
			Outputs:   map[string]string{"secret:0": "app/key"},
			Steps: []*stack.Step{{
				Key:    "secret:0",
				Tool:   "secret_create",
				Args:   map[string]any{"path": "app/key"},
				Status: "done",
			}},
		}
		if err := job.Save(); err != nil {
			t.Fatal(err)
		}
		dir := intent.Dir(root)
		if _, err := intent.Open(dir, intent.Intent{
			Tool: "stack_destroy", Target: "job_id=" + job.ID, ProjectID: proj,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
			Sent: true, Ended: true, Counts: true,
		}); err != nil {
			t.Fatal(err)
		}

		var failDir atomic.Bool
		failDir.Store(true)
		prevDir := stack.DurableSyncDir
		stack.DurableSyncDir = func(d string) error {
			if failDir.Load() {
				return syscall.EIO
			}
			return config.SyncDir(d)
		}
		t.Cleanup(func() { stack.DurableSyncDir = prevDir })

		for attempt := 1; attempt <= 2; attempt++ {
			out, text, isErr := callNamed(t, r, "stack_destroy", map[string]any{"job_id": job.ID, "confirmed": true})
			if !isErr || out["status"] == "already_destroyed" {
				t.Fatalf("attempt %d: expected error (never already_destroyed) under SyncDir EIO, got err=%v text=%s", attempt, isErr, text)
			}
		}

		failDir.Store(false)
		out3, text3, isErr3 := callNamed(t, r, "stack_destroy", map[string]any{"job_id": job.ID, "confirmed": true})
		if isErr3 || out3["status"] != "already_destroyed" {
			t.Fatalf("attempt 3 after EIO clears: expected already_destroyed, got err=%v text=%s", isErr3, text3)
		}
	})

	t.Run("saveMade_uses_durable_file_and_dir_sync", func(t *testing.T) {
		r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
		eng, _ := r.newEngine(nil)
		var fileSynced, dirSynced atomic.Int32
		prevFile, prevDir := madeSyncFile, madeSyncDir
		madeSyncFile = func(f *os.File) error {
			fileSynced.Add(1)
			return f.Sync()
		}
		madeSyncDir = func(d string) error {
			dirSynced.Add(1)
			return config.SyncDir(d)
		}
		t.Cleanup(func() {
			madeSyncFile = prevFile
			madeSyncDir = prevDir
		})

		rec := intent.Intent{
			Tool: "disk_create", Name: "d-sync", ProjectID: proj,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			Canon: r.canonArgs("disk_create", map[string]any{"name": "d-sync"}),
		}
		if !r.rememberMade(t.Context(), rec, map[string]any{"name": "d-sync"}, fmt.Sprintf(`{"status":"creating","disk":{"id":%q},"next_tool":"disk_list"}`, dskID), eng) {
			t.Fatal("rememberMade failed when sync hooks succeed")
		}
		if fileSynced.Load() == 0 || dirSynced.Load() == 0 {
			t.Fatalf("expected both file and dir sync on saveMade, got file=%d dir=%d", fileSynced.Load(), dirSynced.Load())
		}

		// Injecting EIO on dir sync makes saveMade return false.
		madeSyncDir = func(string) error { return syscall.EIO }
		if r.rememberMade(t.Context(), rec, map[string]any{"name": "d-sync"}, fmt.Sprintf(`{"status":"creating","disk":{"id":%q},"next_tool":"disk_list"}`, dskID), eng) {
			t.Fatal("rememberMade must fail when dir sync returns EIO")
		}
		_ = root
	})
}

// Old stack_destroy receipts without proven project or owner must remain open
// on both "destroyed" and "already_destroyed", while a receipt with matching
// project and positive SameMaker proof closes cleanly.
func TestStackDestroy_LegacyReceiptsRequireProvenOwnerAndProject(t *testing.T) {
	const proj = "00000019-9a00-4a00-8a00-000000000001"
	stackHome(t)
	r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-real-1", Secret: "s"})
	r.Wrap("secret_delete", func(Handler) Handler {
		return func(context.Context, map[string]any) (string, bool) { return `{"status":"deleted"}`, false }
	})
	eng, _ := r.newEngine(nil)
	dir := intent.Dir(root)

	job := &stack.Job{
		ID:        "stk-0123456703",
		ProjectID: proj,
		Status:    "done",
		Outputs:   map[string]string{"secret:0": "app/k"},
		Steps: []*stack.Step{{
			Key: "secret:0", Tool: "secret_create", Args: map[string]any{"path": "app/k"}, Status: "done",
		}},
	}
	if err := job.Save(); err != nil {
		t.Fatal(err)
	}

	openOld := func(in intent.Intent) string {
		t.Helper()
		in.Tool = "stack_destroy"
		in.Target = "job_id=" + job.ID
		in.PID = exitedPID(t)
		in.StartedAt = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		in.Sent = true
		in.Ended = true
		in.Counts = true
		rec, err := intent.Open(dir, in)
		if err != nil {
			t.Fatal(err)
		}
		return rec.ID
	}

	noProjectID := openOld(intent.Intent{Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng)})
	noOwnerID := openOld(intent.Intent{ProjectID: proj})
	maskOnlyID := openOld(intent.Intent{ProjectID: proj, Key: &state.Maker{KeyID: eng.Maker().KeyID}})
	provenID := openOld(intent.Intent{ProjectID: proj, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng)})

	// 1. Transition to destroyed: closes ONLY provenID.
	out1, text1, isErr1 := callNamed(t, r, "stack_destroy", map[string]any{"job_id": job.ID, "confirmed": true})
	if isErr1 || out1["status"] != "destroyed" {
		t.Fatalf("expected destroyed, got err=%v text=%s", isErr1, text1)
	}
	remaining := map[string]bool{}
	for _, p := range intent.Pending(dir) {
		remaining[p.ID] = true
	}
	if remaining[provenID] {
		t.Fatalf("proven receipt %s should have closed on destroyed", provenID)
	}
	for _, keep := range []string{noProjectID, noOwnerID, maskOnlyID} {
		if !remaining[keep] {
			t.Fatalf("unproven legacy receipt %s was wrongly closed on destroyed", keep)
		}
	}

	// 2. Subsequent already_destroyed: also closes a fresh proven receipt and keeps unproven ones open.
	proven2ID := openOld(intent.Intent{ProjectID: proj, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng)})
	out2, text2, isErr2 := callNamed(t, r, "stack_destroy", map[string]any{"job_id": job.ID, "confirmed": true})
	if isErr2 || out2["status"] != "already_destroyed" {
		t.Fatalf("expected already_destroyed, got err=%v text=%s", isErr2, text2)
	}
	remaining2 := map[string]bool{}
	for _, p := range intent.Pending(dir) {
		remaining2[p.ID] = true
	}
	if remaining2[proven2ID] {
		t.Fatalf("proven receipt %s should have closed on already_destroyed", proven2ID)
	}
	for _, keep := range []string{noProjectID, noOwnerID, maskOnlyID} {
		if !remaining2[keep] {
			t.Fatalf("unproven legacy receipt %s was wrongly closed on already_destroyed", keep)
		}
	}
}

// stack_destroy must preserve s3_rm delete_marker=true and its billing warning
// in the destroy result, persisted cleanup state, stack_status, and subsequent
// already_destroyed answers, without deleting historical object versions.
func TestStackDestroy_PreservesS3DeleteMarkerWarning(t *testing.T) {
	const proj = "00000019-9b00-4b00-8b00-000000000001"
	stackHome(t)
	r, _ := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
	var s3Calls atomic.Int32
	r.Wrap("s3_rm", func(Handler) Handler {
		return func(context.Context, map[string]any) (string, bool) {
			s3Calls.Add(1)
			return `{"status":"deleted","bucket":"ver-bucket","key":"app.env","delete_marker":true,"message":"s3_rm placed a delete marker on s3://ver-bucket/app.env in a versioned bucket; earlier object versions remain stored and billed."}`, false
		}
	})

	job := &stack.Job{
		ID:        "stk-0123456704",
		ProjectID: proj,
		Status:    "done",
		Outputs:   map[string]string{"s3:0": "app.env"},
		Steps: []*stack.Step{{
			Key: "s3:0", Tool: "s3_put", Args: map[string]any{"bucket": "ver-bucket", "key": "app.env"}, Status: "done",
		}},
	}
	if err := job.Save(); err != nil {
		t.Fatal(err)
	}

	out, text, isErr := callNamed(t, r, "stack_destroy", map[string]any{"job_id": job.ID, "confirmed": true})
	if isErr || out["status"] != "destroyed" {
		t.Fatalf("stack_destroy failed: err=%v text=%s", isErr, text)
	}
	if out["delete_marker"] != true {
		t.Fatalf("stack_destroy output missing delete_marker=true: %s", text)
	}
	steps, _ := out["delete_marker_steps"].([]any)
	if len(steps) != 1 || steps[0] != "s3:0" {
		t.Fatalf("unexpected delete_marker_steps: %v", out["delete_marker_steps"])
	}
	warnings, _ := out["warnings"].([]any)
	if len(warnings) == 0 || !strings.Contains(fmt.Sprint(warnings[0]), "billed") {
		t.Fatalf("expected billing warning in warnings: %s", text)
	}
	if note, _ := out["note"].(string); !strings.Contains(note, "billed") && !strings.Contains(note, "тарифицироваться") {
		t.Fatalf("expected billing warning in note: %q", note)
	}
	if s3Calls.Load() != 1 {
		t.Fatalf("expected exactly 1 s3_rm call (no automatic historical version deletion), got %d", s3Calls.Load())
	}

	// Persisted CleanupState, stack_status, and already_destroyed all keep the warning.
	reloaded, err := stack.LoadJob(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.CleanupState["s3:0"].DeleteMarker {
		t.Fatalf("persisted CleanupState lost DeleteMarker: %+v", reloaded.CleanupState)
	}
	statusOut, statusText, statusErr := callNamed(t, r, "stack_status", map[string]any{"job_id": job.ID})
	if statusErr || statusOut["delete_marker"] != true {
		t.Fatalf("stack_status lost delete_marker: err=%v text=%s", statusErr, statusText)
	}
	againOut, againText, againErr := callNamed(t, r, "stack_destroy", map[string]any{"job_id": job.ID, "confirmed": true})
	if againErr || againOut["status"] != "already_destroyed" || againOut["delete_marker"] != true {
		t.Fatalf("already_destroyed lost delete_marker warning: err=%v text=%s", againErr, againText)
	}
}

// Legacy made/ receipts saved with non-canonical (uppercase) UUID argument keys
// must still be discovered after upgrading, and disk_create must canonicalize
// UUID zone/disk_type arguments while keeping opaque non-UUID values case-sensitive.
func TestMadeRepeat_LegacyKeyCompatibilityAndDiskUUIDArgs(t *testing.T) {
	const (
		subnetLower = "00000019-9500-4500-8500-0000000000ab"
		subnetUpper = "00000019-9500-4500-8500-0000000000AB"
		saID        = "00000019-9500-4500-8500-0000000000cd"
		opID        = "00000019-9500-4500-8500-0000000000ef"
		zoneLower   = "00000019-9500-4500-8500-0000000000aa"
		zoneUpper   = "00000019-9500-4500-8500-0000000000AA"
		dtLower     = "00000019-9500-4500-8500-0000000000bb"
		dtUpper     = "00000019-9500-4500-8500-0000000000BB"
		diskID      = "00000019-9500-4500-8500-0000000000dd"
	)

	t.Run("legacy_k8s_create_uppercase_subnet_key_discovered", func(t *testing.T) {
		for _, repeatSubnet := range []string{subnetUpper, subnetLower} {
			t.Run(repeatSubnet, func(t *testing.T) {
				var posts, opGets atomic.Int32
				api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					switch {
					case req.Method == http.MethodGet && req.URL.Path == "/v3/clusters":
						_, _ = io.WriteString(rec, `{"clusters":[]}`)
					case req.Method == http.MethodGet && req.URL.Path == "/v3/operations/"+opID:
						opGets.Add(1)
						fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
					case req.Method == http.MethodPost && req.URL.Path == "/v3/clusters":
						posts.Add(1)
						fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
					default:
						http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
					}
					return rec.Result(), nil
				})
				r := waitingRegistry(t, api)
				root, _ := r.stateDir()
				eng, _ := r.newEngine(nil)

				// Write a made receipt using the pre-canonicalization key format (uppercase UUIDs preserved).
				oldArgs := map[string]any{
					"name":          "legacy-k8s",
					"subnet_id":     subnetUpper,
					"cluster_sa_id": saID,
					"zone":          "ru.AZ-1",
					"confirmed":     true,
				}
				legacyCanon := r.canonArgsRawUUIDs("k8s_create", oldArgs)
				legacyKey := madeKeyRaw("k8s_create", legacyCanon, "legacy-k8s", "")
				mc := madeCall{
					Tool:           "k8s_create",
					Name:           "legacy-k8s",
					ProjectID:      raProject,
					Key:            eng.Maker(),
					KeyFingerprint: makerFingerprint(eng),
					OperationID:    opID,
					Next:           "k8s_operation",
					NextArgs:       map[string]any{"operation_id": opID},
					StartedAt:      clock.Now(),
				}
				if !r.saveMade(t.Context(), MadeDir(root), legacyKey, mc, eng) {
					t.Fatal("failed to persist legacy made receipt")
				}

				repeatArgs := map[string]any{
					"name":          "legacy-k8s",
					"subnet_id":     repeatSubnet,
					"cluster_sa_id": saID,
					"zone":          "ru.AZ-1",
					"confirmed":     true,
				}
				m, text, isErr := callNamed(t, r, "k8s_create", repeatArgs)
				if isErr || m["status"] != "waiting" || m["repeat_of"] == nil {
					t.Fatalf("repeat want waiting+repeat_of, got err=%v text=%s", isErr, text)
				}
				if posts.Load() != 0 {
					t.Fatalf("legacy made receipt missed: sent %d new POSTs", posts.Load())
				}
				if opGets.Load() != 1 {
					t.Fatalf("expected 1 operation GET, got %d", opGets.Load())
				}
				entries, err := os.ReadDir(MadeDir(root))
				if err != nil || len(entries) != 1 {
					t.Fatalf("expected 1 receipt preserved, got err=%v count=%d", err, len(entries))
				}
			})
		}
	})

	t.Run("disk_create_uuid_zone_and_disk_type_canonicalized_while_opaque_case_preserved", func(t *testing.T) {
		r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: raProject, KeyID: "k-1", Secret: "s"})
		eng, _ := r.newEngine(nil)

		lowerArgs := map[string]any{"name": "demo", "size_gb": float64(10), "zone": zoneLower, "disk_type": dtLower, "confirmed": true}
		upperArgs := map[string]any{"name": "demo", "size_gb": float64(10), "zone": zoneUpper, "disk_type": dtUpper, "confirmed": true}
		if !bytes.Equal(r.canonArgs("disk_create", lowerArgs), r.canonArgs("disk_create", upperArgs)) {
			t.Fatalf("UUID zone/disk_type should share canonical args: %s vs %s", r.canonArgs("disk_create", lowerArgs), r.canonArgs("disk_create", upperArgs))
		}
		opaqueLower := map[string]any{"name": "demo", "size_gb": float64(10), "zone": "ru.az-1", "disk_type": "ssd-fast", "confirmed": true}
		opaqueUpper := map[string]any{"name": "demo", "size_gb": float64(10), "zone": "RU.AZ-1", "disk_type": "SSD-FAST", "confirmed": true}
		if bytes.Equal(r.canonArgs("disk_create", opaqueLower), r.canonArgs("disk_create", opaqueUpper)) {
			t.Fatalf("opaque non-UUID zone/disk_type must preserve case sensitivity: %s", r.canonArgs("disk_create", opaqueLower))
		}

		for _, mode := range []string{"empty_list", "list_404"} {
			t.Run(mode, func(t *testing.T) {
				r2, root2 := targetRegistryWith(t, &namedDeleteCloud{}, config.Config{ProjectID: raProject, KeyID: "k-1", Secret: "s"})
				eng2, _ := r2.newEngine(nil)
				rec := intent.Intent{
					Tool: "disk_create", Name: "demo", ProjectID: raProject,
					Key: eng2.Maker(), KeyFingerprint: makerFingerprint(eng2),
					Canon: r2.canonArgs("disk_create", lowerArgs),
				}
				ans := fmt.Sprintf(`{"status":"creating","disk":{"id":%q},"next_tool":"disk_list","next_args":{"ids":[%q]}}`, diskID, diskID)
				if !r2.rememberMade(t.Context(), rec, lowerArgs, ans, eng2) {
					t.Fatal("rememberMade failed")
				}
				r2.Wrap("disk_list", func(Handler) Handler {
					return func(context.Context, map[string]any) (string, bool) {
						if mode == "list_404" {
							return `{"status":"error","reason":"NOT_FOUND","error":"404"}`, true
						}
						return `{"disks":[],"count":0,"total":0}`, false
					}
				})
				m, text, isErr := callNamed(t, r2, "disk_create", upperArgs)
				if isErr || m["status"] != "waiting" || m["repeat_of"] == nil {
					t.Fatalf("%s: repeat with uppercase zone/disk_type want waiting+repeat_of, got err=%v text=%s", mode, isErr, text)
				}
				if mode == "list_404" && m["resource_status_error"] != clierrors.CodeNotFound {
					t.Fatalf("list_404 missing resource_status_error=NOT_FOUND: %s", text)
				}
				entries, err := os.ReadDir(MadeDir(root2))
				if err != nil || len(entries) != 1 {
					t.Fatalf("expected 1 receipt, got err=%v count=%d", err, len(entries))
				}
			})
		}
		_ = root
		_ = eng
	})
}

// Strict VM ID/state validation and global canonical ID uniqueness across all
// live rows in stack_destroy (in both row orders), plus strict ID/status checks
// in doctor for disk_create and vpc_create across two consecutive calls.
func TestStrictIDStateAndDuplicateIDValidation_StackAndDoctor(t *testing.T) {
	const (
		proj    = "00000019-9600-4600-8600-000000000001"
		vmLower = "00000019-9600-4600-8600-0000000000aa"
		vmUpper = "00000019-9600-4600-8600-0000000000AA"
		nilUUID = "00000000-0000-0000-0000-000000000000"
	)

	stackCases := []struct {
		name    string
		vmsJSON string
	}{
		{
			name:    "dup_id_foreign_first",
			vmsJSON: `{"vms":[{"id":"` + vmUpper + `","name":"other","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"` + vmLower + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:    "dup_id_target_first",
			vmsJSON: `{"vms":[{"id":"` + vmLower + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"` + vmUpper + `","name":"other","state":"running","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:    "invalid_state_question_marks",
			vmsJSON: `{"vms":[{"id":"` + vmLower + `","name":"alpha","state":"???","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:    "invalid_state_xyz",
			vmsJSON: `{"vms":[{"id":"` + vmLower + `","name":"alpha","state":"xyz","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:    "invalid_state_with_space",
			vmsJSON: `{"vms":[{"id":"` + vmLower + `","name":"alpha","state":"bad status","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:    "invalid_id_with_space",
			vmsJSON: `{"vms":[{"id":"bad id","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:    "invalid_id_with_slash",
			vmsJSON: `{"vms":[{"id":"bad/id","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:    "padded_uuid_id",
			vmsJSON: `{"vms":[{"id":" ` + vmLower + ` ","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:    "nil_uuid_id",
			vmsJSON: `{"vms":[{"id":"` + nilUUID + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
	}

	for i, tc := range stackCases {
		t.Run("stack_destroy/"+tc.name, func(t *testing.T) {
			stackHome(t)
			r, _ := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
			r.Wrap("vm_list", func(Handler) Handler {
				return func(context.Context, map[string]any) (string, bool) { return tc.vmsJSON, false }
			})
			var deletes atomic.Int32
			r.Wrap("destroy", func(Handler) Handler {
				return func(context.Context, map[string]any) (string, bool) {
					deletes.Add(1)
					return `{"status":"deleted"}`, false
				}
			})
			job := &stack.Job{
				ID:        fmt.Sprintf("stk-00000096%02x", i),
				ProjectID: proj,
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
			out, text, isErr := callNamed(t, r, "stack_destroy", map[string]any{"job_id": job.ID, "confirmed": true})
			if !isErr || out["status"] != "destroy_failed" {
				t.Fatalf("%s: expected destroy_failed, got isErr=%v text=%s", tc.name, isErr, text)
			}
			if deletes.Load() != 0 {
				t.Fatalf("%s: expected 0 DELETEs, got %d", tc.name, deletes.Load())
			}
			reloaded, err := stack.LoadJob(job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if reloaded.Steps[0].ResourceID != "" || reloaded.Outputs["vm:0"] != "" || !reloaded.Steps[0].AmbiguousOutcome {
				t.Fatalf("%s: step must not adopt bad/duplicate ID: %+v outputs=%v", tc.name, reloaded.Steps[0], reloaded.Outputs)
			}
		})
	}

	doctorCases := []struct {
		name     string
		tool     string
		listTool string
		reply    string
	}{
		{"disk_bad_id", "disk_create", "disk_list", `{"disks":[{"id":"bad id","name":"alpha","state":"available"}]}`},
		{"disk_slash_id", "disk_create", "disk_list", `{"disks":[{"id":"bad/id","name":"alpha","state":"available"}]}`},
		{"disk_nil_uuid", "disk_create", "disk_list", `{"disks":[{"id":"` + nilUUID + `","name":"alpha","state":"available"}]}`},
		{"disk_padded_uuid", "disk_create", "disk_list", `{"disks":[{"id":" ` + vmLower + ` ","name":"alpha","state":"available"}]}`},
		{"disk_empty_state", "disk_create", "disk_list", `{"disks":[{"id":"` + vmLower + `","name":"alpha","state":""}]}`},
		{"disk_null_state", "disk_create", "disk_list", `{"disks":[{"id":"` + vmLower + `","name":"alpha","state":null}]}`},
		{"disk_unknown_state", "disk_create", "disk_list", `{"disks":[{"id":"` + vmLower + `","name":"alpha","state":"???"}]}`},
		{"vpc_bad_id", "vpc_create", "vpc_list", `{"vpcs":[{"id":"bad id","name":"alpha"}]}`},
		{"vpc_unknown_status", "vpc_create", "vpc_list", `{"vpcs":[{"id":"` + vmLower + `","name":"alpha","status":"???"}]}`},
		{"vpc_empty_status", "vpc_create", "vpc_list", `{"vpcs":[{"id":"` + vmLower + `","name":"alpha","status":""}]}`},
	}

	for _, tc := range doctorCases {
		t.Run("doctor/"+tc.name, func(t *testing.T) {
			r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
			r.Wrap(tc.listTool, func(Handler) Handler {
				return func(context.Context, map[string]any) (string, bool) { return tc.reply, false }
			})
			eng, _ := r.newEngine(nil)
			dir := intent.Dir(root)
			if _, err := intent.Open(dir, intent.Intent{
				Tool: tc.tool, Name: "alpha", ProjectID: proj,
				Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
				PID: exitedPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
				Sent: true, Ended: true, Counts: true,
			}); err != nil {
				t.Fatal(err)
			}
			for attempt := 1; attempt <= 2; attempt++ {
				checks, _ := r.doctorRecords(context.Background(), root, eng, proj)
				sawWarn := false
				for _, chk := range checks {
					if chk.Name == "pending operation" && chk.Status == CheckWarn {
						sawWarn = true
					}
					if chk.Name == "pending operation" && chk.Status == CheckOK {
						t.Fatalf("%s attempt %d: doctor must not mark damaged row OK: %+v", tc.name, attempt, chk)
					}
				}
				if !sawWarn {
					t.Fatalf("%s attempt %d: expected pending operation warn check, got %+v", tc.name, attempt, checks)
				}
				if left := intent.Pending(dir); len(left) != 1 {
					t.Fatalf("%s attempt %d: receipt must stay open, left=%d", tc.name, attempt, len(left))
				}
			}
		})
	}
}

// HTTP 202 on k8s_create and k8s_add_nodepool must require explicit done=false
// (rejecting omitted/null done with API_ERROR + open receipt) and must never
// persist an invalid resourceId ("bad id") in the receipt or journal.
func TestK8sHTTP202_StrictDoneAndInvalidResourceID(t *testing.T) {
	const (
		clusterID = "00000019-9700-4700-8700-000000000011"
		opID      = "00000019-9700-4700-8700-000000000033"
		subnetID  = "00000019-9700-4700-8700-000000000044"
		sgID      = "00000019-9700-4700-8700-000000000055"
		saID      = "00000019-9700-4700-8700-000000000056"
		flavorID  = "00000019-9700-4700-8700-000000000066"
		zoneUUID  = "00000019-9700-4700-8700-000000000077"
	)

	makeAPI := func(postBody string, posts, opGets *atomic.Int32) roundTripFunc {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v3/clusters":
				_, _ = io.WriteString(rec, `{"clusters":[]}`)
			case req.Method == http.MethodGet && req.URL.Path == "/v3/clusters/"+clusterID:
				fmt.Fprintf(rec, `{"id":%q,"name":"main","projectId":%q,"controlPlane":{"zones":[%q]}}`, clusterID, raProject, zoneUUID)
			case req.Method == http.MethodGet && req.URL.Path == "/v3/nodePools":
				_, _ = io.WriteString(rec, `{"nodePools":[]}`)
			case req.Method == http.MethodGet && req.URL.Path == "/v3/productConfiguration":
				fmt.Fprintf(rec, `{"defaultZone":%q,"defaultChannel":"RELEASE_CHANNEL_REGULAR","flavors":[{"flavorId":%q,"name":"mk8s-2-4","cpu":2,"ram":4}],"zones":[{"zoneId":%q,"name":"ru.AZ-1"}],"channels":[{"channel":"RELEASE_CHANNEL_REGULAR","availableVersions":["1.30"]}]}`, zoneUUID, flavorID, zoneUUID)
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/availability-zones":
				fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"ru.AZ-1"}],"total":1}`, zoneUUID)
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/subnets":
				fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"sub-1","availability_zone":{"id":%q,"name":"ru.AZ-1"}}],"total":1}`, subnetID, zoneUUID)
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/security-groups":
				fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"sg-1","availability_zone":{"id":%q,"name":"ru.AZ-1"}}],"total":1}`, sgID, zoneUUID)
			case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "service-accounts"):
				fmt.Fprintf(rec, `{"service_accounts":[{"id":%q,"name":"k8s-sa"}]}`, saID)
			case req.Method == http.MethodPost && (req.URL.Path == "/v3/clusters" || req.URL.Path == "/v3/nodePools"):
				posts.Add(1)
				rec.WriteHeader(http.StatusAccepted)
				_, _ = io.WriteString(rec, postBody)
			case req.Method == http.MethodGet && req.URL.Path == "/v3/operations/"+opID:
				opGets.Add(1)
				fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})
	}

	for _, tool := range []string{"k8s_create", "k8s_add_nodepool"} {
		argsFor := func() map[string]any {
			if tool == "k8s_create" {
				return map[string]any{"name": "k8s-strict", "subnet_id": subnetID, "cluster_sa_id": saID, "zone": "ru.AZ-1", "confirmed": true}
			}
			return map[string]any{"cluster_id": clusterID, "name": "workers-strict", "confirmed": true}
		}

		for _, badCase := range []struct {
			name string
			body string
		}{
			{"done_missing", fmt.Sprintf(`{"id":%q}`, opID)},
			{"done_null", fmt.Sprintf(`{"id":%q,"done":null}`, opID)},
		} {
			t.Run(tool+"/"+badCase.name, func(t *testing.T) {
				var posts, opGets atomic.Int32
				r := waitingRegistry(t, makeAPI(badCase.body, &posts, &opGets))
				root, _ := r.stateDir()
				m1, text1, isErr1 := callNamed(t, r, tool, argsFor())
				if !isErr1 || m1["reason"] != clierrors.CodeAPIError {
					t.Fatalf("call 1 want API_ERROR, got err=%v text=%s", isErr1, text1)
				}
				if len(intent.Pending(intent.Dir(root))) != 1 {
					t.Fatalf("expected 1 open intent, got %d", len(intent.Pending(intent.Dir(root))))
				}
				m2, text2, isErr2 := callWithoutNewApproval(t, r, tool, argsFor())
				if !isErr2 || m2["status"] != "confirmation_required" || posts.Load() != 1 {
					t.Fatalf("call 2 want confirmation_required with 1 POST, got posts=%d err=%v text=%s", posts.Load(), isErr2, text2)
				}
			})
		}

		t.Run(tool+"/bad_resource_id_not_persisted", func(t *testing.T) {
			var posts, opGets atomic.Int32
			body := fmt.Sprintf(`{"id":%q,"done":false,"resourceId":"bad id"}`, opID)
			r := waitingRegistry(t, makeAPI(body, &posts, &opGets))
			root, _ := r.stateDir()
			m1, text1, isErr1 := callNamed(t, r, tool, argsFor())
			if isErr1 || m1["status"] != "creating" || m1["operation_id"] != opID {
				t.Fatalf("call 1 want creating+opID, got err=%v text=%s", isErr1, text1)
			}
			if strings.Contains(text1, "bad id") {
				t.Fatalf("invalid resourceId leaked into response: %s", text1)
			}
			entries, err := os.ReadDir(MadeDir(root))
			if err != nil || len(entries) != 1 {
				t.Fatalf("expected 1 made receipt, got err=%v count=%d", err, len(entries))
			}
			rawMade, err := os.ReadFile(filepath.Join(MadeDir(root), entries[0].Name()))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(rawMade), "bad id") {
				t.Fatalf("invalid resourceId was persisted into made receipt: %s", rawMade)
			}
			j, err := history.ReadAll(history.DirOf(intent.Dir(root)), nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range j.Lines {
				if strings.Contains(line.ResourceID, "bad id") {
					t.Fatalf("invalid resourceId was persisted into journal: %+v", line)
				}
			}
			m2, text2, isErr2 := callWithoutNewApproval(t, r, tool, argsFor())
			if isErr2 || m2["status"] != "waiting" || m2["repeat_of"] == nil || posts.Load() != 1 || opGets.Load() != 1 {
				t.Fatalf("repeat want waiting+repeat_of with 1 POST and 1 op GET, got posts=%d opGets=%d err=%v text=%s", posts.Load(), opGets.Load(), isErr2, text2)
			}
		})
	}
}

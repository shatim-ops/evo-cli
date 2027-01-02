// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

func TestK8sAddNodePoolOperationWithoutPoolID(t *testing.T) {
	const opID = "00000000-0000-4000-8000-000000000f01"
	for _, tc := range []struct {
		name, op, zone, pool string
	}{
		{"explicit zone", opID, "ru.AZ-1", "workers"},
		{"default name", opID, "", ""},
		{"padded operation", "  " + opID + " ", "", "workers"},
		{"blank operation", "  ", "", "workers"},
		{"opaque operation", "opaque-op", "", "workers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts, reads atomic.Int32
			base := &faultAPI{}
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				switch {
				case req.Method == http.MethodPost && req.URL.Path == "/v3/nodePools":
					posts.Add(1)
					fmt.Fprintf(rec, `{"id":%q,"done":false}`, tc.op)
				case req.Method == http.MethodGet && req.URL.Path == "/v3/nodePools":
					io.WriteString(rec, `{"nodePools":[]}`)
				case req.Method == http.MethodGet && req.URL.Path == "/v3/operations/"+opID:
					reads.Add(1)
					fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
				default:
					return base.RoundTrip(req)
				}
				return rec.Result(), nil
			})
			r := waitingRegistry(t, rt)
			args := map[string]any{"cluster_id": faultK8sCluster, "confirmed": true}
			if tc.zone != "" {
				args["zone"] = tc.zone
			}
			if tc.pool != "" {
				args["name"] = tc.pool
			}
			for attempt := 0; attempt < 2; attempt++ {
				call := callNamed
				if attempt == 1 {
					call = callWithoutNewApproval
				}
				out, text, failed := call(t, r, "k8s_add_nodepool", args)
				next, _ := out["next_args"].(map[string]any)
				if posts.Load() != 1 || out["nodepool_id"] != nil {
					t.Fatalf("attempt %d, posts=%d: %s", attempt, posts.Load(), text)
				}
				switch strings.TrimSpace(tc.op) {
				case "":
					if !failed || next["operation_id"] != nil || out["operation_id"] != nil ||
						(attempt == 0 && out["reason"] != clierrors.CodeAPIError) ||
						(attempt == 1 && out["status"] != "confirmation_required") {
						t.Fatalf("attempt %d with blank ID: %s", attempt, text)
					}
				case opID:
					if failed || out["next_tool"] != "k8s_operation" || next["operation_id"] != opID ||
						reads.Load() != int32(attempt) || (attempt == 0 && out["operation_id"] != opID) ||
						(attempt == 1 && (out["status"] != "waiting" || out["repeat_of"] == nil)) {
						t.Fatalf("attempt %d, reads=%d: %s", attempt, reads.Load(), text)
					}
				default:
					if failed || out["next_tool"] != "k8s_nodepools" || next["cluster_id"] != faultK8sCluster || next["operation_id"] != nil ||
						(attempt == 1 && (out["status"] != "waiting" || out["repeat_of"] == nil)) {
						t.Fatalf("attempt %d with opaque ID: %s", attempt, text)
					}
				}
			}
		})
	}
}

func TestPGBackupOpaqueIDWithMalformedOperation(t *testing.T) {
	faultToolsIsolate(t)
	const backup = "opaque-copy"
	w := &pgBackupWorld{cluster: faultPGCluster, operation: "op\nunsafe", resource: backup}
	root := t.TempDir()
	r := asyncReceiptRegistry(t, root, raProject, "key-backup", "secret-backup", w)
	args := map[string]any{"name": "nightly", "cluster_id": w.cluster, "confirmed": true}
	m, text, failed := callNamed(t, r, "pg_backup_create", args)
	next, _ := m["next_args"].(map[string]any)
	marked, _ := m["_untrusted"].([]any)
	if failed || m["backup_id"] != backup || m["operation_id"] != nil || strings.Contains(text, "unsafe") || m["next_tool"] != "pg_backups" || next["cluster_id"] != w.cluster || !slices.Contains(marked, any("backup_id")) {
		t.Fatalf("first create: %s", text)
	}
	if mc := readSingleMadeCall(t, root); mc.ID != backup || mc.OperationID != "" || mc.NextArgs["operation_id"] != nil {
		t.Fatalf("unexpected receipt: %+v", mc)
	}
	again, text, failed := callNamed(t, r, "pg_backup_create", maps.Clone(args))
	rep, _ := again["repeat_of"].(map[string]any)
	if failed || again["status"] != "waiting" || rep["id"] != backup || w.posts != 1 || w.operationReads != 0 {
		t.Fatalf("repeat: posts=%d reads=%d: %s", w.posts, w.operationReads, text)
	}
}

func TestPGBackupBoundServerRestartFollowsAllowedList(t *testing.T) {
	faultToolsIsolate(t)
	w := &pgBackupWorld{cluster: faultPGCluster, operation: dnsDeleteOp, resource: "backup-1"}
	root := t.TempDir()
	newServer := func() *Registry {
		r := asyncReceiptRegistry(t, root, raProject, "key-backup", "secret-backup", w)
		r.SetProjectPolicy(projectscope.New([]string{raProject}))
		return r
	}
	args := map[string]any{"name": "nightly", "cluster_id": w.cluster, "confirmed": true}
	r := newServer()
	first, text, failed := callNamed(t, r, "pg_backup_create", args)
	if failed || first["next_tool"] != "pg_operation" || first["backup_id"] != w.resource {
		t.Fatalf("first create: %s", text)
	}
	if next, _ := first["next_args"].(map[string]any); next["operation_id"] != w.operation {
		t.Fatalf("first create: %s", text)
	}
	r = newServer()
	m, text, failed := callNamed(t, r, "pg_backup_create", args)
	next, _ := m["next_args"].(map[string]any)
	if failed || m["status"] != "waiting" || m["next_tool"] != "pg_backups" || next["cluster_id"] != w.cluster || len(next) != 1 || w.posts != 1 || w.operationReads != 0 {
		t.Fatalf("repeat: posts=%d reads=%d: %s", w.posts, w.operationReads, text)
	}
	if _, text, failed = callNamed(t, r, "pg_backups", next); failed {
		t.Fatalf("cannot follow backup list: %s", text)
	}
	if denied, text, failed := callNamed(t, r, "pg_operation", map[string]any{"operation_id": w.operation}); !failed || denied["reason"] != clierrors.CodeConfigInvalid || w.operationReads != 0 {
		t.Fatalf("foreign operation: HTTP reads=%d: %s", w.operationReads, text)
	}
}

func TestGoingOnNormalizesOperationID(t *testing.T) {
	r := &Registry{}
	for _, tc := range []struct {
		raw              string
		diagnostic, step any
	}{
		{"  ", nil, nil},
		{"null", nil, nil},
		{"id\nline", "id\nline", nil},
		{" " + dnsDeleteOp + " ", dnsDeleteOp, dnsDeleteOp},
	} {
		out := map[string]any{"operation_id": tc.raw}
		r.goingOn(context.Background(), out, "k8s_operation", tc.raw, "", nil)
		next, _ := out["next_args"].(map[string]any)
		if out["operation_id"] != tc.diagnostic || next["operation_id"] != tc.step || (out["next_tool"] == nil) != (tc.step == nil) {
			t.Fatalf("operation %q: %+v", tc.raw, out)
		}
	}
}

func TestDNSRecordAlreadyDeleting(t *testing.T) {
	for _, field := range []string{"status", "state"} {
		t.Run(field, func(t *testing.T) {
			faultToolsIsolate(t)
			var deletes atomic.Int32
			f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				switch req.URL.Path {
				case "/v1/publicZones":
					fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example."}]}`, receiptZone)
				case "/v1/publicRecordsSole/" + resMine:
					if req.Method == http.MethodDelete {
						deletes.Add(1)
						fmt.Fprintf(w, `{"id":%q,"done":false}`, dnsDeleteOp)
					} else {
						fmt.Fprintf(w, `{"id":%q,"publicZoneId":%q,"name":"www","type":"A",%q:"DeLeTiNg"}`, resMine, receiptZone, field)
					}
				default:
					return false
				}
				return true
			}}
			r := apiFakeRegistry(t, f)
			for _, confirmed := range []bool{false, true} {
				args := map[string]any{"record_id": resMine, "confirmed": confirmed, "wait": false}
				if confirmed {
					args["type"] = "public"
				}
				m, text, failed := callNamed(t, r, "dns_record_delete", args)
				next, _ := m["next_args"].(map[string]any)
				if failed || m["status"] != "deleting" || m["already_deleting"] != true || m["resource_status"] != "DeLeTiNg" || deletes.Load() != 0 || m["next_tool"] != "dns_record_get" || next["record_id"] != resMine || next["type"] != "public" {
					t.Fatalf("confirmed=%v deletes=%d: %s", confirmed, deletes.Load(), text)
				}
				if card, detail, refused := callNamed(t, r, "dns_record_get", next); refused || card["id"] != resMine {
					t.Fatalf("read: %s", detail)
				}
			}
		})
	}
}

func TestDeleteOperationIDNextRead(t *testing.T) {
	for _, tc := range []struct{ tool, arg, read, operation string }{
		{"dns_record_delete", "record_id", "dns_record_get", "dns_operation"},
		{"dns_zone_delete", "id", "dns_zone_get", "dns_operation"},
		{"vpc_delete", "id", "vpc_get", "vpc_operation"},
	} {
		for _, raw := range []string{"", "  ", " " + dnsDeleteOp + " "} {
			t.Run(tc.tool+"/"+strings.TrimSpace(raw), func(t *testing.T) {
				faultToolsIsolate(t)
				f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch req.URL.Path {
					case "/v1/publicZones":
						fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example."}]}`, receiptZone)
					case "/v1/publicZones/" + resMine, "/v1/publicRecordsSole/" + resMine, "/v1/vpcs/" + resMine:
						if req.Method == http.MethodDelete {
							fmt.Fprintf(w, `{"id":%q,"done":false}`, raw)
						} else {
							fmt.Fprintf(w, `{"id":%q,"publicZoneId":%q,"name":"www","type":"A","projectId":%q}`, resMine, receiptZone, dbaasProject)
						}
					default:
						return false
					}
					return true
				}}
				r := apiFakeRegistry(t, f)
				args := map[string]any{tc.arg: resMine, "confirmed": true, "wait": false}
				if strings.HasPrefix(tc.tool, "dns_") {
					args["type"] = "public"
				}
				m, text, failed := callNamed(t, r, tc.tool, args)
				next, _ := m["next_args"].(map[string]any)
				if tc.tool == "vpc_delete" && strings.TrimSpace(raw) == "" {
					if !failed || m["status"] != "error" || m["reason"] != clierrors.CodeAPIError || !answerOutcomeUnknown(text) || m["operation_id"] != nil || next["operation_id"] != nil {
						t.Fatalf("expected unknown VPC deletion without an operation ID: %s", text)
					}
					return
				}
				if failed || m["status"] != "deleting" {
					t.Fatal(text)
				}
				if strings.TrimSpace(raw) == "" {
					if m["next_tool"] != tc.read || next[tc.arg] != resMine || m["operation_id"] != nil || next["operation_id"] != nil || next["type"] != args["type"] {
						t.Fatalf("blank ID: %s", text)
					}
				} else if m["next_tool"] != tc.operation || next["operation_id"] != dnsDeleteOp || m["operation_id"] != dnsDeleteOp {
					t.Fatalf("padded ID: %s", text)
				}
				tl, ok := r.Lookup(stringArg(m, "next_tool"))
				if !ok || CheckArgs(tl, next) != nil {
					t.Fatalf("unusable step: %s", text)
				}
			})
		}
	}
}

func TestDNSZoneUnlinkHintsFollowCaller(t *testing.T) {
	for _, cli := range []bool{false, true} {
		ctx := context.Background()
		if cli {
			ctx = WithCaller(ctx, &Caller{})
		}
		check := func(tool, expected string, api *apiFake, args map[string]any) {
			t.Helper()
			r := apiFakeRegistry(t, api)
			tl, _ := r.Lookup(tool)
			text, failed := tl.Handler(ctx, args)
			if failed == (tool == "dns_zone_delete") && strings.Contains(text, expected) && strings.Contains(text, "evo dns ") == cli {
				return
			}
			t.Fatalf("cli=%t, %s: %s", cli, tool, text)
		}
		deleteArgs := map[string]any{"id": dnsPrivZone, "confirmed": true}
		unlinkName, opName := "dns_zone_unlink", "dns_operation"
		if cli {
			unlinkName, opName = "evo dns zone-unlink", "evo dns operation"
		}
		check("dns_zone_delete", unlinkName, dnsLinksFake(`"`+dnsLinkedVPC+`"`, ""), deleteArgs)
		check("dns_zone_delete", unlinkName, dnsLinksFake("", `{"id":"`+dnsDeleteOp+`","done":true,"error":{"code":9,"message":"linked"}}`), deleteArgs)
		zone := map[string]any{"id": dnsPrivZone, "projectId": dbaasProject, "state": "ok", "linkedVpcIds": []string{dnsLinkedVPC}}
		check("dns_zone_unlink", opName, dnsUnlinkFake(zone, map[string]any{"id": dnsDeleteOp, "done": false}), map[string]any{"zone_id": dnsPrivZone, "vpc_id": dnsLinkedVPC, "confirmed": true})
	}
}

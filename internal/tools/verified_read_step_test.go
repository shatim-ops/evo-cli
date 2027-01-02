// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestVerifiedReadStepPredicate(t *testing.T) {
	r := New(nil)
	ctx := context.Background()
	for _, name := range []string{"missing", "pg_delete", "secret_value", "stack_status", "k8s_kubeconfig", "history", "kafka_operation"} {
		out := map[string]any{"next_tool": name, "next_args": map[string]any{}, "note": "Call " + name, "next": "Check " + name}
		r.verifiedReadStep(ctx, "pg_create", nil, name, nil).put(out)
		if len(out) != 0 {
			t.Errorf("%s leaked: %v", name, out)
		}
	}
	// Isolate each predicate from the resource allowlist.
	for _, name := range []string{"pg_delete", "secret_value", "stack_status", "k8s_kubeconfig", "k8s_helm"} {
		tool, _ := r.Lookup(name)
		if r.stepAvailable(ctx, tool, map[string]any{"action": "uninstall"}) {
			t.Errorf("unsafe step available: %s", name)
		}
	}
	module, _ := r.Lookup("pg_list")
	module.Decl.External = true
	if module.MCPAnnotations().ReadOnlyHint || r.stepAvailable(ctx, module, nil) {
		t.Fatal("external read advertised")
	}
	raw := map[string]any{"confirmed": true, "preview_token": "old", "preview_id": "old", "project_id": "  ", "retry_confirmation": "old"}
	step := r.verifiedReadStep(ctx, "pg_create", nil, "pg_list", raw)
	if step.tool.Name != "pg_list" || len(step.args) != 0 || len(raw) != 5 {
		t.Fatalf("arguments: %v -> %v", raw, step.args)
	}
	for _, bad := range []map[string]any{{"password": "value"}, {"ids": []any{map[string]any{"password": "value"}}}} {
		if r.verifiedReadStep(ctx, "pg_create", nil, "pg_list", bad).tool.Name != "" {
			t.Fatal("credential argument accepted")
		}
	}
	ctx = WithStepAvailability(ctx, func(tool Tool, args map[string]any) bool { return tool.Name != "pg_list" })
	if r.verifiedReadStep(ctx, "pg_create", nil, "pg_list", nil).tool.Name != "" {
		t.Fatal("transport refusal ignored")
	}
}

func TestVerifiedReadStepRestart(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ source, op, list string }{
		{"k8s_create", "k8s_operation", "k8s_list"},
		{"pg_create", "pg_operation", "pg_list"},
		{"kafka_create", "kafka_operation", "kafka_list"},
		{"redis_create", "redis_operation", "redis_list"},
		{"lb_create", "lb_operation", "lb_list"},
		{"vpc_create", "vpc_operation", "vpc_list"},
		{"dns_zone_create", "dns_operation", "dns_zones"},
		{"cert_issue_le", "cert_operation", "cert_list"},
		{"ar_create", "ar_operation", "ar_list"},
		{"pg_delete", "pg_operation", "pg_list"},
		{"vpc_route_delete", "vpc_operation", "vpc_routes"},
		{"pg_backup_create", "pg_operation", "pg_backups"},
		{"k8s_upgrade", "k8s_operation", "k8s_get"},
	} {
		t.Run(tc.source, func(t *testing.T) {
			r := New(nil)
			r.SetProjectBound()
			r.SetStateDir(t.TempDir())
			args := map[string]any{"operation_id": dnsDeleteOp, "wait_seconds": 45}
			call := map[string]any{"cluster_id": faultK8sCluster, "vpc_id": dnsDeleteOp}
			check := func(want string) {
				t.Helper()
				out := map[string]any{"next_tool": tc.op, "next_args": args, "next": "Poll " + tc.op, "note": "Call " + tc.op}
				text := r.VerifyReadAnswer(ctx, tc.source, call, toJSON(out))
				var m map[string]any
				if json.Unmarshal([]byte(text), &m) != nil || stringArg(m, "next_tool") != want {
					t.Fatalf("want %q: %s", want, text)
				}
				if want != tc.op && (strings.Contains(text, tc.op) || strings.Contains(text, "operation_id")) || want == "" && (m["next_args"] != nil || m["next"] != nil || m["note"] != nil) {
					t.Fatalf("stale suggestion: %s", text)
				}
				if want == tc.list {
					next, _ := m["next_args"].(map[string]any)
					if (tc.list == "pg_backups" || tc.list == "k8s_get") && next["cluster_id"] != faultK8sCluster || tc.list == "vpc_routes" && next["vpc_id"] != dnsDeleteOp {
						t.Fatalf("missing parent: %s", text)
					}
				}
			}
			check(tc.list)
			op, _ := r.Lookup(tc.op)
			if _, ok := r.ops.lookup(op.Group, dnsDeleteOp); ok {
				t.Fatal("hint registered an owner")
			}
			r.SetServed(func(name string) bool { return name != tc.list })
			if tc.source == "pg_delete" {
				check("pg_get")
			}
			r.SetServed(func(name string) bool { return name == tc.op })
			check("")
			r.SetServed(nil)
			r.ops.remember(op.Group, dnsDeleteOp)
			check(tc.op)
			r.ops.rememberOwner(op.Group, dnsDeleteOp, operationOwner{conflict: true})
			check(tc.list)
		})
	}
}

func TestVerifiedReadStepInterrupted(t *testing.T) {
	r := New(nil)
	ctx := context.Background()
	call := map[string]any{"vm_id": dnsDeleteOp, "confirmed": true}
	for _, input := range []string{
		`{"interrupted":{"read_tool":"vm_get"},"message":"Check vm_get"}`,
		`{"going_on":{"read":"vm_get"},"message":"Check vm_get"}`,
	} {
		got := r.VerifyReadAnswer(ctx, "vm_stop", call, input)
		var out map[string]any
		if json.Unmarshal([]byte(got), &out) != nil || out["next_tool"] != "vm_get" || strings.Contains(got, "confirmed") {
			t.Fatal(got)
		}
		r.SetServed(func(name string) bool { return name != "vm_get" })
		got = r.VerifyReadAnswer(ctx, "vm_stop", call, input)
		if strings.Contains(got, "vm_get") || strings.Contains(got, "next_args") {
			t.Fatal(got)
		}
		r.SetServed(nil)
	}
}

func TestVerifiedReadStepNetworkDeleteReplay(t *testing.T) {
	r := New(nil)
	r.SetProjectBound()
	mc := madeCall{Tool: "dns_record_create", Target: "zone_id=" + receiptZone, DeleteOperation: dnsDeleteOp}
	got := r.deleteProgress(context.Background(), mc, "", "deleting")
	var out map[string]any
	if json.Unmarshal([]byte(got), &out) != nil || out["next_tool"] != "dns_records" || startedOperationID(got) != "" {
		t.Fatal(got)
	}
	args, _ := out["next_args"].(map[string]any)
	if args["zone_id"] != receiptZone || len(args) != 1 {
		t.Fatal(got)
	}
}

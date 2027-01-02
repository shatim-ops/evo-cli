// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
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
		{"k8s_nodepool_scale", "k8s_operation", "k8s_nodepool_get"},
		{"k8s_add_addon", "k8s_operation", "k8s_get"},
		{"dns_zone_unlink", "dns_operation", "dns_zone_get"},
	} {
		t.Run(tc.source, func(t *testing.T) {
			r := New(nil)
			r.SetProjectBound()
			r.SetStateDir(t.TempDir())
			args := map[string]any{"operation_id": dnsDeleteOp, "wait_seconds": 45}
			call := map[string]any{"cluster_id": faultK8sCluster, "vpc_id": dnsDeleteOp, "zone_id": receiptZone, "nodepool_id": resMine}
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
					if tc.list == "dns_zone_get" && next["id"] != receiptZone || tc.list == "k8s_nodepool_get" && next["nodepool_id"] != resMine {
						t.Fatal(text)
					}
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

func TestVerifiedReadStepCompletedRouteReceipt(t *testing.T) {
	for _, forged := range []bool{false, true} {
		t.Run(map[bool]string{true: "changed key and operation", false: "signed replay"}[forged], func(t *testing.T) {
			faultToolsIsolate(t)
			probing := false
			probes := 0
			api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != "GET" {
					t.Errorf("unexpected write: %s", req.Method)
				}
				switch req.URL.Path {
				case "/v1/vpcs/" + faultVPC:
					return jsonResponse(200, map[string]any{"id": faultVPC, "projectId": raProject}), nil
				case "/v1/vpcs/" + faultVPC + "/routes/static":
					return jsonResponse(200, map[string]any{"routes": []any{map[string]any{"id": resMine, "subnet": "192.0.2.0/24", "status": "ROUTE_STATUS_CREATED", "vpcId": faultVPC}}, "total": 1}), nil
				case "/v1/vpcs/operations/" + dnsDeleteOp:
					if probing {
						probes++
						until, ok := req.Context().Deadline()
						if !ok || time.Until(until) > goingOnLimit || !httpretry.IsOnce(req.Context()) {
							t.Error("unbounded ownership check")
						}
					}
					return jsonResponse(200, map[string]any{"id": dnsDeleteOp, "resourceId": faultVPC, "done": true}), nil
				}
				return jsonResponse(404, map[string]any{"code": 5}), nil
			})
			r := waitingRegistry(t, api)
			r.SetProjectPolicy(projectscope.New([]string{raProject}))
			eng, err := r.newEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			mc := r.newStandaloneDeleteReceipt(t.Context(), eng, raProject, "vpc_route_create", "vpc_id="+faultVPC, resMine, deleteSucceededMarker, receiptOperationID)
			if forged {
				rotateTestKey(r)
				mc.DeleteOperation = dnsDeleteOp
			}
			key := standaloneDeleteKey(mc.Tool, mc.ProjectID, mc.Target, mc.ID)
			if _, err := r.writeStandaloneDeleteLocked(r.StateDir(), true, key, mc); err != nil {
				t.Fatal(err)
			}
			out, text, bad := callNamed(t, r, "vpc_route_delete", map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true})
			if bad || out["status"] != "deleted" || forged && out["operation_id"] != nil || !forged && out["operation_id"] != receiptOperationID {
				t.Fatal(text)
			}
			if _, ok := r.ops.lookup("vpc", mc.DeleteOperation); ok {
				t.Fatal("replay registered ownership")
			}
			if forged {
				probing = true
				allowed := r.canReadOperation(t.Context(), "vpc", mc.DeleteOperation)
				probing = false
				if allowed || probes != 1 {
					t.Fatalf("owner check: allowed=%v probes=%d", allowed, probes)
				}
				if _, text, bad := callNamed(t, r, "vpc_operation", map[string]any{"operation_id": mc.DeleteOperation}); !bad {
					t.Fatal(text)
				}
			}
		})
	}
}

func TestVerifiedReadStepAddressQuestion(t *testing.T) {
	r := New(nil)
	ask := &floatingip.AskError{}
	ask.Mark.Name = "public-ip"
	for _, name := range []string{"provision", "deploy", "deploy_apply", "fip_attach", "release_floating_ip"} {
		text := addressQuestionReadOnly(t.Context(), name, ask, map[string]any{"message": "Approve another address?"})
		for _, enabled := range []bool{true, false} {
			r.SetServed(func(tool string) bool { return enabled || tool != "list_floating_ips" })
			got := r.VerifyReadAnswer(t.Context(), name, nil, text)
			var out map[string]any
			if json.Unmarshal([]byte(got), &out) != nil {
				t.Fatal(got)
			}
			info, _ := out["interrupted"].(map[string]any)
			if (info["read_tool"] == "list_floating_ips") != enabled || strings.Contains(got, "list_floating_ips") != enabled || info["floating_ip_monthly_rub"] == nil || !strings.Contains(got, "₽") || !strings.Contains(got, "Approve another address?") {
				t.Fatal(name, got)
			}
		}
	}
}

func TestVerifiedReadStepEmbedded(t *testing.T) {
	r := New(nil)
	for name, args := range gatewayworld.EmbeddedArgs() {
		tool, _ := r.Lookup(name)
		if !tool.Mutating {
			continue
		}
		read := tool.Decl.Op.RecoveryRead()
		if read == "" {
			t.Fatal(name)
		}
		args["project_id"] = raProject
		text := toJSON(map[string]any{"interrupted": map[string]any{"read_tool": read}})
		got := r.VerifyReadAnswer(t.Context(), name, args, text)
		var out map[string]any
		if json.Unmarshal([]byte(got), &out) != nil || out["next_tool"] != read || !strings.Contains(got, raProject) {
			t.Errorf("%s -> %s: %s", name, read, got)
		}
		if tool.Decl.Created.list == read {
			step, _ := out["next_args"].(map[string]any)
			if step["project_id"] != raProject || step["name"] != nil {
				t.Errorf("%s list scope: %s", name, got)
			}
		}
	}
}

func TestVerifiedReadStepLiveAnswers(t *testing.T) {
	r := New(nil)
	for _, tc := range []struct{ source, next, key string }{
		{"vm_reboot", "vm_start", "vm_id"}, {"vm_resize", "vm_start", "vm_id"},
		{"ca_start", "ca_get", "name"}, {"ca_stop", "ca_get", "name"},
		{"logs", "logs", "service"}, {"k8s_operation", "k8s_get", "cluster_id"}, {"k8s_operation", "k8s_nodepool_get", "nodepool_id"},
		{"disk_create", "disk_get", "disk_id"}, {"image_create", "image_get", "image_id"},
		{"pg_create", "pg_get", "id"}, {"k8s_create", "k8s_get", "cluster_id"}, {"kafka_create", "kafka_get", "cluster_id"},
		{"redis_create", "redis_get", "cluster_id"}, {"lb_create", "lb_get", "id"}, {"tg_create", "tg_get", "id"},
		{"ar_create", "ar_get", "id"}, {"secret_create", "secret_get", "path"}, {"cert_import", "cert_get", "id"},
	} {
		args := map[string]any{tc.key: dnsDeleteOp}
		text := toJSON(map[string]any{"reason": "unavailable", "next_tool": tc.next, "next_args": args})
		got := r.VerifyReadAnswer(t.Context(), tc.source, args, text)
		if !strings.Contains(got, tc.next) || !strings.Contains(got, dnsDeleteOp) {
			t.Errorf("%v: %s", tc, got)
		}
		if tc.next == "vm_start" {
			r.SetServed(func(tool string) bool { return tool != "vm_start" })
			got = r.VerifyReadAnswer(t.Context(), tc.source, args, text)
			if strings.Contains(got, "vm_start") || !strings.Contains(got, "vm_get") {
				t.Error(tc.source, got)
			}
			r.SetServed(nil)
		}
	}
}

func TestVerifiedReadStepScrub(t *testing.T) {
	r := New(nil)
	r.SetServed(func(name string) bool { return name == "k8s_list" })
	out := map[string]any{"interrupted": true, "read_tool": "k8s_nodepool_get", "next_tool": "k8s_nodepool_get", "next_args": map[string]any{"nodepool_id": resMine}, "_untrusted": []string{"next_args", "error"}, "error": "Check k8s_nodepool_get", "hint": "Use k8s_nodepool_get", "warning": "Read k8s_nodepool_get"}
	note := map[string]any{"note": "Check snat_list", "hint": "Use snat_list", "resource_status_note": "Check snat_list"}
	r.verifiedReadStep(t.Context(), "snat_create", nil, "snat_list", nil).put(note)
	if len(note) != 0 {
		t.Fatal(note)
	}
	got := r.VerifyReadAnswer(t.Context(), "k8s_nodepool_upgrade", nil, toJSON(out))
	if strings.Contains(got, "k8s_nodepool_get") || strings.Contains(got, "next_args") || strings.Contains(got, "read_tool") || !strings.Contains(got, `"error"`) {
		t.Fatal(got)
	}
	got = r.VerifyReadAnswer(t.Context(), "k8s_add_nodepool", nil, `{"note":"Poll k8s_nodepools","error":"Check k8s_nodepools"}`)
	if strings.Contains(got, "k8s_nodepools") {
		t.Fatal(got)
	}
	tool, _ := r.Lookup("k8s_create")
	ans := map[string]any{}
	outer(tool, func(ctx context.Context, _ map[string]any) (string, bool) {
		r.goingOn(ctx, ans, "k8s_operation", dnsDeleteOp, "", nil)
		return toJSON(ans), false
	})(t.Context(), map[string]any{"name": "web"})
	if ans["next_tool"] != "k8s_list" || strings.Contains(toJSON(ans), "k8s_operation") || ans["resource_status_note"] == nil || ans["resource_status_note"] == noStateRead(true) {
		t.Fatal(ans)
	}
}

func TestVerifiedReadStepRecoverySelectors(t *testing.T) {
	r := New(nil)
	for _, tc := range []struct {
		source, read string
		call, want   map[string]any
	}{
		{"provision", "list_floating_ips", map[string]any{"name": "web-1"}, map[string]any{}},
		{"dns_record_create", "dns_records", map[string]any{"zone_id": receiptZone, "name": "@"}, map[string]any{"zone_id": receiptZone}},
		{"k8s_add_nodepool", "k8s_nodepools", map[string]any{"cluster_id": faultK8sCluster, "name": "pool"}, map[string]any{"cluster_id": faultK8sCluster}},
		{"vm_stop", "vm_get", map[string]any{"name": "web-1"}, map[string]any{"name": "web-1"}},
		{"ca_delete", "ca_get", map[string]any{"name": "web-1"}, map[string]any{"name": "web-1"}},
		{"secret_delete", "secret_get", map[string]any{"path": "folder/item"}, map[string]any{"path": "folder/item"}},
	} {
		text := toJSON(map[string]any{"interrupted": map[string]any{"read_tool": tc.read}})
		got := r.VerifyReadAnswer(t.Context(), tc.source, tc.call, text)
		var out map[string]any
		if json.Unmarshal([]byte(got), &out) != nil || out["next_tool"] != tc.read || toJSON(out["next_args"]) != toJSON(tc.want) {
			t.Errorf("%s -> %s: want %v, got %s", tc.source, tc.read, tc.want, got)
		}
	}
}

func TestVerifiedReadStepDeploymentVM(t *testing.T) {
	for _, source := range []string{"deploy", "logs"} {
		r := New(nil)
		check := func(cause, proposed, want string, args map[string]any, id string) {
			t.Helper()
			out := map[string]any{"reason": "SSH_TIMEOUT", "cause": cause, "next_tool": proposed, "next_args": args, "hint": "Use " + proposed}
			if id != "" {
				out["vm_id"] = id
			}
			got := r.VerifyReadAnswer(t.Context(), source, nil, toJSON(out))
			var answer map[string]any
			if json.Unmarshal([]byte(got), &answer) != nil || stringArg(answer, "next_tool") != want || want != proposed && strings.Contains(got, proposed) {
				t.Fatal(source, got)
			}
			if want == "" {
				if answer["next_args"] != nil {
					t.Fatal(got)
				}
			} else if toJSON(answer["next_args"]) != toJSON(map[string]any{"vm_id": resMine}) {
				t.Fatal(got)
			}
		}
		args := map[string]any{"vm_id": resMine}
		check("vm_stopped", "vm_start", "vm_start", args, "")
		if source == "logs" {
			check("vm_in_transition", "vm_get", "vm_get", args, "")
		}
		r.SetServed(func(name string) bool { return name != "vm_start" })
		check("vm_stopped", "vm_start", "vm_get", args, "")
		check("vm_stopped", "vm_start", "vm_get", nil, resMine)
		r.SetServed(nil)
		r.SetReadOnly()
		check("vm_stopped", "vm_start", "vm_get", args, "")
		r.SetServed(func(string) bool { return false })
		check("vm_stopped", "vm_start", "", args, "")
	}
}

func TestVerifiedReadStepModuleFollowUp(t *testing.T) {
	create, get := sampleMutation("create"), sampleExternalRead()
	get.Kind, get.Module, get.ManifestSHA256 = "get", create.Module, create.ManifestSHA256
	r, err := NewWithExternal(nil, []ExternalOp{create, get})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	call := map[string]any{"project_id": sampleProject, "confirmed": true}
	args := map[string]any{"project_id": sampleProject, "id": "a"}
	out := map[string]any{"status": "created", "id": "a", "module_answer": map[string]any{"id": "a"}, "next_tool": get.Name, "next_args": args}
	check := func(ctx context.Context, want bool) {
		t.Helper()
		text := r.VerifyReadAnswer(ctx, create.Name, call, toJSON(out))
		var got map[string]any
		if json.Unmarshal([]byte(text), &got) != nil || (got["next_tool"] == get.Name) != want || (got["next_args"] != nil) != want {
			t.Fatal(text)
		}
	}
	check(ctx, true)
	if step := r.verifiedReadStep(ctx, create.Name, call, get.Name, args); step.tool.Name != "" {
		t.Fatal("automatic receipt read allowed")
	}
	check(WithStepAvailability(ctx, func(Tool, map[string]any) bool { return false }), false)
	args["project_id"] = raProject
	check(ctx, false)
	delete(call, "project_id")
	check(withCallProject(ctx, raProject), true)
	check(withCallProject(ctx, sampleProject), false)
	args["project_id"] = strings.ToUpper(raProject)
	check(ctx, false)
	args["project_id"] = "invalid"
	check(ctx, false)
	args["project_id"] = raProject
	r.SetProjectPolicy(projectscope.New([]string{sampleProject}))
	check(ctx, false)
	args["project_id"] = sampleProject
	check(ctx, true)
	out["repeat_of"] = map[string]any{"id": "a"}
	check(ctx, false)
	delete(out, "repeat_of")
	r.SetServed(func(name string) bool { return name != get.Name })
	check(ctx, false)
}

func TestVerifiedReadStepModuleRecovery(t *testing.T) {
	create, get := sampleMutation("create"), sampleExternalRead()
	get.Kind, get.Module, get.ManifestSHA256 = "get", create.Module, create.ManifestSHA256
	for _, mismatch := range []string{"matching", "manifest", "module", "declaration"} {
		t.Run(mismatch, func(t *testing.T) {
			source, read := create, get
			read.Handler = func(context.Context, map[string]any) (string, bool) {
				t.Fatal("automatic module read")
				return "", true
			}
			switch mismatch {
			case "manifest":
				read.ManifestSHA256 = strings.Repeat("b", 64)
			case "module":
				read.Module, read.Group, read.Name = "other", "other", "other_get"
				source.ReadAfter = read.Name
			case "declaration":
				source.ReadAfter = "sample_list"
			}
			r, err := NewWithExternal(nil, []ExternalOp{source, read})
			if err != nil {
				t.Fatal(err)
			}
			out := map[string]any{"status": "confirmation_required", "interrupted": map[string]any{"read_tool": read.Name}}
			text := r.VerifyReadAnswer(t.Context(), source.Name, nil, toJSON(out))
			var got map[string]any
			if json.Unmarshal([]byte(text), &got) != nil {
				t.Fatal(text)
			}
			info, _ := got["interrupted"].(map[string]any)
			if (info["read_tool"] == read.Name) != (mismatch == "matching") || got["next_tool"] != nil || got["next_args"] != nil {
				t.Fatal(text)
			}
			args := map[string]any{"project_id": sampleProject, "id": "a"}
			if step := r.verifiedReadStep(t.Context(), source.Name, nil, read.Name, args); step.tool.Name != "" {
				t.Fatal("automatic receipt read allowed")
			}
		})
	}
}

func TestVerifiedReadStepRedisFallback(t *testing.T) {
	for _, served := range []bool{true, false} {
		r := apiFakeRegistry(t, &apiFake{own: dbaasCreateOK})
		r.SetServed(func(name string) bool { return served || name != "redis_list" })
		out, text, failed := callNamed(t, r, "redis_create", map[string]any{"name": "cache", "cpu": 2, "ram": 4, "confirmed": true})
		args, ok := out["next_args"].(map[string]any)
		if failed || out["note"] == nil || strings.Contains(text, "redis_operation") ||
			(out["next_tool"] == "redis_list") != served || ok != served || len(args) != 0 ||
			slices.Contains(stringList(out["_untrusted"]), "next_args") != served {
			t.Fatal(text)
		}
	}
}

func TestVerifiedReadStepRedisRussianFallback(t *testing.T) {
	defer i18n.SetLang(i18n.Lang())
	i18n.SetLang(i18n.RU)
	for _, mode := range []string{"filtered", "project", "transport"} {
		t.Run(mode, func(t *testing.T) {
			r := apiFakeRegistry(t, &apiFake{own: dbaasCreateOK})
			ctx := t.Context()
			switch mode {
			case "filtered":
				r.SetServed(func(name string) bool { return name != "redis_operation" })
			case "project":
				r.SetProjectBound()
			case "transport":
				ctx = WithStepAvailability(ctx, func(tool Tool, _ map[string]any) bool { return tool.Name != "redis_operation" })
			}
			create, _ := r.Lookup("redis_create")
			text, failed := create.Handler(ctx, map[string]any{"name": "cache", "cpu": 2, "ram": 4, "confirmed": true})
			var out map[string]any
			if failed || json.Unmarshal([]byte(text), &out) != nil || out["next_tool"] != "redis_list" ||
				strings.Contains(text, "evo redis operation") || strings.Contains(text, "redis_operation") ||
				!strings.Contains(stringArg(out, "note"), "хостами шарда") {
				t.Fatal(text)
			}
		})
	}
}

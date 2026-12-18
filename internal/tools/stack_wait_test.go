// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/stack"
)

func TestStackNLBOperationRequiresOutput(t *testing.T) {
	for _, key := range []string{"tg", "lb"} {
		for _, mode := range []string{"ok", "zero", "error", "late", "missing", "operation ID"} {
			t.Run(key+"/"+mode, func(t *testing.T) {
				reg := newTestServer(t)
				step := &stack.Step{Key: key, Tool: key + "_create", Status: "waiting", ReadyKind: "op", PollTool: "lb_operation", OpID: "op1", Args: map[string]any{"name": "web"}}
				j := &stack.Job{Steps: []*stack.Step{step}, Outputs: map[string]string{}, Status: "running"}
				var creates, dependent int
				reg.handlers[step.Tool] = func(context.Context, map[string]any) (string, bool) { creates++; return "{}", true }
				dep := &stack.Step{Key: "vm", Tool: "provision", DependsOn: []string{key}, Status: "pending", Args: map[string]any{"id": "$" + key}}
				j.Steps = append(j.Steps, dep)
				reg.handlers["provision"] = func(_ context.Context, a map[string]any) (string, bool) {
					dependent++
					if a["id"] != "res1" {
						t.Error("dependent step received no ID")
					}
					return toJSON(map[string]any{"vm_id": "vm1"}), false
				}
				op := map[string]any{"done": true}
				switch mode {
				case "zero":
					op["error"] = map[string]any{"code": 0, "message": ""}
				case "error":
					op["error"] = map[string]any{"code": 7, "message": "denied"}
				case "operation ID":
					op["resource_id"] = "res1"
				}
				if mode == "ok" || mode == "zero" || mode == "error" {
					step.ResourceID = "res1"
				}
				reg.handlers[step.PollTool] = fakeOK(op)
				field := decls[step.Tool].Created.field
				reg.handlers[key+"_list"] = fakeOK(map[string]any{field: []any{}})
				card := map[string]any{"id": "res1", "name": "web", "status": "RUNNING"}
				reg.handlers[key+"_get"] = fakeOK(card)
				reg.advance(t.Context(), j)
				if mode == "missing" || mode == "late" {
					if _, published := j.Outputs[key]; published || !j.Running() || step.Status != "waiting" || step.Missing != 1 || dependent != 0 {
						t.Fatal("missing resource should keep dependent step blocked and output absent")
					}
					if mode == "late" {
						reg.handlers[key+"_list"] = fakeOK(map[string]any{field: []any{card}})
						reg.advance(t.Context(), j)
					} else {
						for range maxStepMissing {
							reg.advance(t.Context(), j)
						}
						if !j.Running() {
							t.Fatal("frequent polls consumed the time limit")
						}
						step.MissingSince = step.MissingSince.Add(-stepMissingFor)
						reg.advance(t.Context(), j)
					}
				}
				if creates != 0 {
					t.Fatal("retried a create during operation wait")
				}
				if mode == "error" || mode == "missing" {
					if _, published := j.Outputs[key]; published || !j.Failed() || step.Reason != "API_ERROR" || dependent != 0 {
						t.Error("failed operation published an output or ran dependent step")
					}
				} else if !j.Done() || j.Outputs[key] != "res1" || dependent != 1 {
					t.Errorf("status=%s output=%q dependent=%d", j.Status, j.Outputs[key], dependent)
				}
			})
		}
	}
}

func TestStackClusterReadyStatus(t *testing.T) {
	reg := newTestServer(t)
	for _, tc := range []struct{ tool, status, want string }{
		{"pg", "READY", "done"}, {"pg", "NOT_READY", "running"}, {"pg", "READY_FAILED", "error"}, {"pg", "DELETING", "error"},
		{"kafka", "READY", "done"}, {"kafka", "NOT_READY", "running"}, {"redis", "READY", "done"}, {"redis", "READY_SOON", "running"},
		{"k8s", "RUNNING", "done"}, {"k8s", "OBJECT_STATUS_RUNNING", "done"}, {"k8s", "OBJECT_STATUS_NOT_RUNNING", "running"}, {"k8s", "OBJECT_STATUS_ERROR", "error"},
	} {
		t.Run(tc.tool+"/"+tc.status, func(t *testing.T) {
			st := &stack.Step{Key: tc.tool, Tool: tc.tool + "_create", Status: "waiting", ReadyKind: "status", StatusTool: tc.tool + "_get", StatusField: "status", StatusArg: "cluster_id", ResourceID: "c1", ReadyValue: "READY"}
			if tc.tool == "k8s" {
				st.ReadyValue = "RUNNING"
			}
			j := &stack.Job{Steps: []*stack.Step{st}, Status: "running", Outputs: map[string]string{}}
			reg.handlers[st.StatusTool] = fakeOK(map[string]any{"id": "c1", "status": tc.status})
			reg.advance(t.Context(), j)
			if j.Status != tc.want || (j.Outputs[tc.tool] == "c1") != (tc.want == "done") {
				t.Errorf("job=%s output=%q, want %s", j.Status, j.Outputs[tc.tool], tc.want)
			}
		})
	}
}

func TestStackClusterOperationOnly(t *testing.T) {
	for _, mode := range []string{"active", "failed", "unreadable", "missing", "late", "done"} {
		t.Run(mode, func(t *testing.T) {
			reg := newTestServer(t)
			j := stack.Plan(stack.Manifest{Name: "app", Postgres: &stack.PGSpec{Name: "db"}})
			st := j.Steps[0]
			st.Status, st.OpID = "waiting", "op1"
			var creates, polls int
			reg.handlers[st.Tool] = func(context.Context, map[string]any) (string, bool) { creates++; return "{}", true }
			reg.handlers["pg_list"] = fakeOK(map[string]any{"clusters": []any{}})
			reg.handlers["pg_get"] = fakeOK(map[string]any{"id": "c1", "name": "db", "status": "READY"})
			reg.handlers["pg_operation"] = func(_ context.Context, a map[string]any) (string, bool) {
				polls++
				if a["operation_id"] != "op1" {
					t.Fatal("wrong operation")
				}
				switch mode {
				case "active":
					return `{"done":false}`, false
				case "failed":
					return `{"done":true,"error":{"code":7}}`, false
				case "unreadable":
					return `{"status":"error","reason":"AUTH_FAILED","error":"denied"}`, true
				case "done":
					return `{"done":true,"resource_id":"c1"}`, false
				default:
					return `{"done":true}`, false
				}
			}
			reg.advance(t.Context(), j)
			if polls != 1 || creates != 0 {
				t.Errorf("polls=%d creates=%d", polls, creates)
			}
			switch mode {
			case "failed":
				if !j.Failed() || st.Reason != "API_ERROR" {
					t.Error("failed operation did not end the step")
				}
			case "done":
				if !j.Done() || j.Outputs[st.Key] != "c1" {
					t.Error("operation's resource was not read")
				}
			case "late":
				if !j.Running() || st.Missing != 1 {
					t.Error("missing resource not counted")
				}
				reg.handlers["pg_list"] = fakeOK(map[string]any{"clusters": []any{map[string]any{"id": "c1", "name": "db", "status": "READY"}}})
				reg.advance(t.Context(), j)
				if !j.Done() || j.Outputs[st.Key] != "c1" || st.Missing != 0 || st.UnknownOutcome {
					t.Error("visible resource did not resolve the step")
				}
			default:
				st.MissingSince = st.MissingSince.Add(-stepMissingFor)
				for range maxStepMissing - 2 {
					reg.advance(t.Context(), j)
				}
				if !j.Running() {
					t.Fatal("age alone stopped polling")
				}
				reg.advance(t.Context(), j)
				if mode == "active" {
					if !j.Running() || st.Missing != 0 {
						t.Error("an active operation must not count as a miss")
					}
				} else if !j.Failed() || st.Missing != maxStepMissing || mode == "unreadable" && st.Reason != "AUTH_FAILED" {
					t.Errorf("job=%s reason=%s missing=%d", j.Status, st.Reason, st.Missing)
				}
			}
			if creates != 0 {
				t.Error("retried a create while polling")
			}
		})
	}
}

func TestStackNLBImmediateOperation(t *testing.T) {
	for _, tool := range []string{"tg_create", "lb_create"} {
		for _, code := range []int{0, 7} {
			t.Run(fmt.Sprintf("%s/code=%d", tool, code), func(t *testing.T) {
				a := &faultAPI{made: []faultResource{{host: "vpc.api.cloud.ru", path: "/v1/vpcs", ID: "vpc-1", Name: "net", before: true}}}
				var creates int
				reg := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
					if r.Method == http.MethodPost && r.URL.Host == "nlb.api.cloud.ru" {
						creates++
						fmt.Fprintf(w, `{"id":"op1","done":true,"resource_id":"%s","error":{"code":%d,"message":""}}`, faultPGCluster, code)
					} else {
						a.serve(w, r)
					}
					return true
				}})
				args := map[string]any{"name": "web-lb", "target_group_id": faultTG, "port": float64(80), "zone": "ru.AZ-1", "confirmed": true}
				if tool == "tg_create" {
					args = map[string]any{"name": "web-tg", "vm_id": faultTargetVM, "interface_id": faultNIC, "confirmed": true}
				}
				m, _, failed := callNamed(t, reg, tool, args)
				if creates != 1 || failed != (code != 0) || code != 0 && m["reason"] != "API_ERROR" || m["operation_id"] != "op1" || createdID(tool, m) != faultPGCluster {
					t.Fatalf("creates=%d failed=%t status=%v reason=%v", creates, failed, m["status"], m["reason"])
				}
			})
		}
	}
}

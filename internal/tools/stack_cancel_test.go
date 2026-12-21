// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/stack"
)

func TestStackCancelledPostReconcilesAcrossRestart(t *testing.T) {
	const clusterID = "55555555-2222-4333-8444-555555555501"
	for _, mode := range []string{"late", "ambiguous", "mismatch", "destroy"} {
		t.Run(mode, func(t *testing.T) {
			stackHome(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var posts, deletes atomic.Int32
			var visible atomic.Bool
			f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				if !strings.Contains(req.URL.Host, "postgresql") {
					return false
				}
				w.Header().Set("Content-Type", "application/json")
				p := req.URL.Path
				switch {
				case req.Method == http.MethodPost && strings.HasSuffix(p, "/v1/clusters"):
					posts.Add(1)
					cancel()
					http.Error(w, `{"message":"request timeout"}`, http.StatusRequestTimeout)
				case req.Method == http.MethodDelete:
					deletes.Add(1)
					http.Error(w, "unexpected delete", http.StatusBadRequest)
				case strings.HasSuffix(p, "/v1/clusters"):
					var rows string
					if visible.Load() {
						rows = `{"id":"` + clusterID + `","name":"db","status":"READY"}`
						if mode == "ambiguous" {
							rows += `,{"id":"55555555-2222-4333-8444-555555555502","name":"db","status":"READY"}`
						}
					}
					fmt.Fprint(w, `{"clusters":[`+rows+`]}`)
				case strings.HasSuffix(p, "/v1/clusters/"+clusterID):
					name := "db"
					if mode == "mismatch" {
						name = "other"
					}
					fmt.Fprint(w, `{"id":"`+clusterID+`","name":"`+name+`","status":"READY"}`)
				case strings.HasSuffix(p, "/versions"):
					fmt.Fprint(w, `{"versions":[{"name":"16"}]}`)
				case strings.HasSuffix(p, "/specifications"):
					fmt.Fprint(w, `{"specifications":[{"id":"11111111-1111-1111-1111-111111111111","cpu":2,"memory":4,"deployment_mode":"standard","min_storage_gb":50,"max_hosts":2}]}`)
				default:
					return false
				}
				return true
			}}
			j := planJob(t, `{"name":"app","postgres":{"name":"db","specification_id":"11111111-1111-1111-1111-111111111111","storage_gb":50}}`)
			j.Status = "running"
			if err := j.Save(); err != nil {
				t.Fatal(err)
			}
			reg := apiFakeRegistry(t, f)
			_, _ = reg.handlers["stack_status"](ctx, map[string]any{"job_id": j.ID, "wait_seconds": 1})
			saved, err := stack.LoadJob(j.ID)
			if err != nil {
				t.Fatal(err)
			}
			st := saved.Steps[0]
			if posts.Load() != 1 || !st.WriteSent || !st.UnknownOutcome || !st.Interrupted || st.Status != "pending" {
				t.Errorf("after cancellation posts=%d sent=%t unknown=%t interrupted=%t status=%s", posts.Load(), st.WriteSent, st.UnknownOutcome, st.Interrupted, st.Status)
			}
			reg = apiFakeRegistry(t, f)
			args := map[string]any{"job_id": j.ID, "confirmed": true}
			m, failed := stackCall(t, reg, "stack_apply", args)
			if failed || m["status"] != "running" || posts.Load() != 1 {
				t.Errorf("while invisible status=%v posts=%d", m["status"], posts.Load())
			}
			visible.Store(true)
			if mode != "destroy" {
				got, err := reg.crankJob(t.Context(), j.ID)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "late" && (!got.Done() || got.Outputs["postgres"] != clusterID) {
					t.Errorf("late cluster status=%s output=%q", got.Status, got.Outputs["postgres"])
				}
				if mode == "mismatch" && (!got.Steps[0].UnknownOutcome || got.Steps[0].ResourceID != "") {
					t.Error("accepted a different resource on an addressed read")
				}
				if mode == "ambiguous" && (!got.Steps[0].AmbiguousOutcome || got.Steps[0].ResourceID != "") {
					t.Error("accepted one of several candidates")
				}
			}
			if mode != "late" {
				m, _ = stackCall(t, reg, "stack_destroy", args)
				if m["status"] == "destroyed" {
					t.Error("destroyed with unresolved identity")
				}
			}
			if posts.Load() != 1 || deletes.Load() != 0 {
				t.Errorf("posts=%d deletes=%d, want 1/0", posts.Load(), deletes.Load())
			}
		})
	}
}

func TestStackCancelBeforeWriteOrAfterIdentity(t *testing.T) {
	for _, mode := range []string{"before", "before plan", "resource", "operation"} {
		t.Run(mode, func(t *testing.T) {
			stackHome(t)
			reg := newTestServer(t)
			j := planJob(t, `{"name":"app","postgres":{"name":"db"}}`)
			j.Status = "running"
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var posts, reads int
			reg.handlers["pg_list"] = fakeOK(map[string]any{"clusters": []any{}})
			reg.handlers["pg_create"] = func(ctx context.Context, _ map[string]any) (string, bool) {
				out := map[string]any{"reason": "API_ERROR", "error": "interrupted"}
				if mode != "before" {
					if err := httpretry.NoteWrite(ctx); err != nil {
						t.Fatal(err)
					}
					posts++
					if mode == "operation" {
						out["operation_id"] = "op1"
					} else {
						out["cluster_id"] = "pg1"
					}
				}
				cancel()
				return toJSON(out), true
			}
			if mode == "before plan" {
				reg.handlers["pg_create"] = reg.gated("pg_create", func(context.Context, map[string]any) (*Plan, error) {
					cancel()
					return nil, context.Canceled
				})
			}
			reg.handlers["pg_get"] = fakeOK(map[string]any{"id": "pg1", "status": "READY"})
			reg.handlers["pg_operation"] = func(_ context.Context, args map[string]any) (string, bool) {
				reads++
				if args["operation_id"] != "op1" {
					t.Fatal("wrong operation")
				}
				return toJSON(map[string]any{"done": false}), false
			}
			reg.advance(ctx, j)
			st := j.Steps[0]
			if strings.HasPrefix(mode, "before") {
				if st.MayHaveCreated() || posts != 0 {
					t.Fatal("cancellation before send recorded a possible write")
				}
				reg.handlers["pg_create"] = func(context.Context, map[string]any) (string, bool) {
					posts++
					return toJSON(map[string]any{"cluster_id": "pg1"}), false
				}
			}
			reg.advance(t.Context(), j)
			if posts != 1 {
				t.Errorf("posts=%d, want one", posts)
			}
			if mode == "operation" {
				if st.OpID != "op1" || reads != 1 || st.Status != "waiting" {
					t.Error("did not resume accepted operation")
				}
			} else if !j.Done() || j.Outputs["postgres"] != "pg1" {
				t.Error("did not finish accepted cluster")
			}
		})
	}
}

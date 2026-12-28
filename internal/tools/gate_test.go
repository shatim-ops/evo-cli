// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
)

// The gate (D35): the plan first — its refusal and an answer with nothing
// to consent to come with no question, whatever confirmed says; then the
// preview without consent; the execution runs only with it.
func TestGate_PlanQuestionExecution(t *testing.T) {
	r := New(nil)
	ran := 0
	exec := func(context.Context) (string, bool) { ran++; return toJSON(map[string]any{"status": "deleted"}), false }
	cases := []struct {
		name      string
		plan      Planner
		confirmed bool
		status    string
		isErr     bool
		runs      int
	}{
		{"refused", func(context.Context, map[string]any) (*Plan, error) {
			return nil, clierrors.New(clierrors.CodeUsage, "no", "")
		}, true, "error", true, 0},
		{"answered", func(context.Context, map[string]any) (*Plan, error) {
			return answered(toJSON(map[string]any{"status": "already_deleted"}), false), nil
		}, true, "already_deleted", false, 0},
		{"preview", func(context.Context, map[string]any) (*Plan, error) {
			return &Plan{Preview: map[string]any{"message": "x"}, Execute: exec}, nil
		}, false, "confirmation_required", true, 0},
		{"consented", func(context.Context, map[string]any) (*Plan, error) {
			return &Plan{Preview: map[string]any{"message": "x"}, Execute: exec}, nil
		}, true, "deleted", false, 1},
	}
	for _, c := range cases {
		ran = 0
		text, isErr := r.gated("tg_delete", c.plan)(context.Background(), map[string]any{"id": "x", "confirmed": c.confirmed})
		var m map[string]any
		if err := json.Unmarshal([]byte(text), &m); err != nil {
			t.Fatalf("%s: %s", c.name, text)
		}
		if m["status"] != c.status || isErr != c.isErr || ran != c.runs {
			t.Errorf("%s: status %v isErr %v runs %d, want %s %v %d", c.name, m["status"], isErr, ran, c.status, c.isErr, c.runs)
		}
	}
}

// A call that needs no consent (k8s_kubectl with a read verb) runs with no
// question (NeedsConsent).
func TestGate_NoConsentNeeded(t *testing.T) {
	r := New(nil)
	ran := false
	h := r.gated("k8s_kubectl", func(context.Context, map[string]any) (*Plan, error) {
		return &Plan{Preview: map[string]any{}, Execute: func(context.Context) (string, bool) { ran = true; return toJSON(map[string]any{"status": "ok"}), false }}, nil
	})
	if _, isErr := h(context.Background(), map[string]any{"cluster_id": "c", "args": "get pods"}); isErr || !ran {
		t.Errorf("a read verb asked for consent: isErr %v ran %v", isErr, ran)
	}
}

func TestGate_CreatePreviewBinding(t *testing.T) {
	for _, change := range []string{"unchanged", "session", "project", "price", "request", "argument", "missing", "replay"} {
		t.Run(change, func(t *testing.T) {
			r := New(nil)
			ctx := WithConsentSession(t.Context(), "mcp:client-a")
			project, request, price := "project-a", "subnet-a", 12
			reads, writes := 0, 0
			handler := r.gated("disk_create", func(ctx context.Context, args map[string]any) (*Plan, error) {
				if args["preview_id"] != nil || args["confirmed"] != nil {
					t.Fatal("consent fields reached planner")
				}
				return &Plan{createProject: project, createRequest: request, PreviewOf: func(context.Context) (map[string]any, error) {
					reads++
					return map[string]any{"preview": map[string]any{"price": price}}, nil
				}, Execute: func(context.Context) (string, bool) { writes++; return `{"status":"created"}`, false }}, nil
			})
			args := map[string]any{"name": "data", "size_gb": 10}
			text, failed := handler(ctx, args)
			var first map[string]any
			if !failed || json.Unmarshal([]byte(text), &first) != nil || first["preview_id"] == nil || writes != 0 || reads != 1 {
				t.Fatalf("preview %s, reads %d writes %d", text, reads, writes)
			}
			args["confirmed"] = true
			args["preview_id"] = first["preview_id"]
			switch change {
			case "session":
				ctx = WithConsentSession(ctx, "mcp:client-b")
			case "project":
				project = "project-b"
			case "price":
				price++
			case "request":
				request = "subnet-b"
			case "argument":
				args["size_gb"] = 20
			case "missing":
				delete(args, "preview_id")
			case "replay":
				if _, failed := handler(ctx, args); failed || writes != 1 {
					t.Fatal("initial confirmation failed")
				}
			}
			beforeReads, beforeWrites := reads, writes
			text, failed = handler(ctx, args)
			if reads != beforeReads+1 {
				t.Fatal("expected one price lookup per call")
			}
			if change == "unchanged" {
				if failed || writes != 1 {
					t.Fatalf("confirmation %s, writes %d", text, writes)
				}
			} else if !failed || answerStatus(text) != "confirmation_required" || writes != beforeWrites {
				t.Fatalf("drift %s, writes %d", text, writes)
			}
		})
	}
}

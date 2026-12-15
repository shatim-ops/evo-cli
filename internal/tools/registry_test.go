// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
)

// nilFactory is an EngineFactory that fails — for tests that must not reach
// the cloud.
func nilFactory(map[string]any) (*engine.Engine, error) {
	return nil, errors.New("no engine in tests")
}

// newTestServer keeps the name the handler tests had in internal/mcp.
func newTestServer(t testing.TB) *Registry {
	r := New(nilFactory)
	r.SetStateDir(t.TempDir())
	return r
}

// Every tool has exactly one handler and every handler belongs to a tool.
func TestRegistry_OneHandlerPerTool(t *testing.T) {
	r := newTestServer(t)
	seen := map[string]bool{}
	for _, tl := range r.Tools() {
		if seen[tl.Name] {
			t.Errorf("duplicate tool %q", tl.Name)
		}
		seen[tl.Name] = true
		if tl.Handler == nil {
			t.Errorf("tool %q has no handler", tl.Name)
		}
	}
	for name := range r.handlers {
		if !seen[name] {
			t.Errorf("handler %q has no tool definition", name)
		}
	}
}

func TestRegistry_EveryToolHasAKnownGroup(t *testing.T) {
	known := map[string]bool{}
	for _, g := range Groups() {
		known[g] = true
	}
	if len(known) != 25 {
		t.Errorf("%d groups, want 25: %v", len(known), Groups())
	}
	used := map[string]bool{}
	for _, tl := range newTestServer(t).Tools() {
		if !known[tl.Group] {
			t.Errorf("tool %q: group %q is not a known group", tl.Name, tl.Group)
		}
		used[tl.Group] = true
	}
	for g := range known {
		if !used[g] {
			t.Errorf("group %q has no tools", g)
		}
	}
}

func TestRegistry_Mutating(t *testing.T) {
	r := newTestServer(t)
	cases := map[string]bool{
		"disk_delete":      true,
		"deploy":           true,
		"s3_bucket_create": true,
		"cert_private_key": false,
		"secret_value":     false,
		"list_zones":       false,
		"vm_get":           false,
		"pg_list":          false,
	}
	for name, want := range cases {
		tl, ok := r.Lookup(name)
		if !ok {
			t.Fatalf("tool %q not found", name)
		}
		if tl.Mutating != want {
			t.Errorf("%s: mutating = %v, want %v", name, tl.Mutating, want)
		}
	}
	if _, ok := r.Lookup("nope"); ok {
		t.Error("Lookup found a tool that does not exist")
	}
}

// Wrap reaches every caller, including the in-process calls of the stack
// orchestrator (callTool), not only the transport's dispatch.
// Every confirmed argument has the one description (with a note where a
// tool asks only for some verbs): agents read the same rule everywhere.
func TestRegistry_ConfirmedHasOneDescription(t *testing.T) {
	n := 0
	for _, tl := range newTestServer(t).Tools() {
		props, _ := tl.InputSchema["properties"].(map[string]any)
		p, ok := props["confirmed"].(map[string]any)
		if !ok {
			continue
		}
		n++
		if d, _ := p["description"].(string); !strings.HasSuffix(d, confirmedDesc) {
			t.Errorf("%s: confirmed is %q, want confirmedProp()", tl.Name, d)
		}
	}
	if n < 60 {
		t.Errorf("only %d tools take confirmed", n)
	}
}

func TestRegistry_WrapReachesInProcessCalls(t *testing.T) {
	r := newTestServer(t)
	ok := r.Wrap("cert_private_key", func(Handler) Handler {
		return func(context.Context, map[string]any) (string, bool) {
			return ErrResult(errors.New("blocked by policy")), true
		}
	})
	if !ok {
		t.Fatal("Wrap: tool not found")
	}
	if _, err := r.callTool(context.Background(), "cert_private_key", map[string]any{"certificate_id": "00000000-0000-4000-8000-000000000001", "confirmed": true}); err == nil || !strings.Contains(err.Error(), "blocked by policy") {
		t.Errorf("in-process call bypassed the wrapper: %v", err)
	}
	tl, _ := r.Lookup("cert_private_key")
	if text, _ := tl.Handler(context.Background(), nil); !strings.Contains(text, "blocked by policy") {
		t.Errorf("Lookup returns the unwrapped handler: %s", text)
	}
	if r.Wrap("nope", func(h Handler) Handler { return h }) {
		t.Error("Wrap of an unknown tool reported success")
	}
}

// callTool reads the private handler table. Wrapping doctor must
// preserve the handler of every other entry in that table.
func TestRegistry_WrapIsolatesCallTool(t *testing.T) {
	r := newTestServer(t)
	for _, tool := range r.Tools() {
		if !r.Wrap(tool.Name, func(Handler) Handler {
			return func(context.Context, map[string]any) (string, bool) {
				return fmt.Sprintf(`{"tool":%q}`, tool.Name), false
			}
		}) {
			t.Fatalf("Wrap(%q) failed", tool.Name)
		}
	}
	if !r.Wrap("doctor", func(Handler) Handler {
		return func(context.Context, map[string]any) (string, bool) {
			return `{"tool":"wrapped doctor"}`, false
		}
	}) {
		t.Fatal("Wrap(doctor) failed")
	}
	for _, tool := range r.Tools() {
		want := tool.Name
		var args map[string]any
		switch tool.Name {
		case "doctor":
			want = "wrapped doctor"
		case "vm_list":
			args = map[string]any{"images": []any{"ubuntu-22.04"}, "name": "web"}
		}
		result, err := r.callTool(t.Context(), tool.Name, args)
		if err != nil || result["tool"] != want {
			t.Errorf("callTool(%q): got %v, %v; want tool %q", tool.Name, result, err, want)
		}
	}
}

// A call refused for its arguments says so with the USAGE reason, so the CLI
// exits 1 (bad input) rather than 5 (API error) — and nothing reaches the
// cloud. The code is in "reason", not in the text.
func TestUsageResult_MarksArgumentErrors(t *testing.T) {
	r := newTestServer(t)
	text, isErr := r.handlers["vm_get"](context.Background(), map[string]any{})
	if !isErr || !strings.Contains(text, `"reason": "USAGE"`) || !strings.Contains(text, `"error": "vm_id or name is required"`) {
		t.Fatalf("vm_get without arguments: %s", text)
	}
}

// Independent Registry instances must not share mutable maps or slices inside
// InputSchema (including nested property schemas and required slices), while
// SetProjectBound updates remain visible to tools already looked up on the
// same Registry.
func TestRegistry_SchemaIsolationAcrossInstances(t *testing.T) {
	t.Run("parallel_independent_SetProjectBound", func(t *testing.T) {
		const workers = 16
		var wg sync.WaitGroup
		wg.Add(workers)
		errs := make(chan string, workers)
		for i := range workers {
			go func(id int) {
				defer wg.Done()
				r := New(nilFactory)
				spBefore, ok := r.Lookup("stack_plan")
				if !ok {
					errs <- "stack_plan not found"
					return
				}
				if id%2 == 0 {
					r.SetProjectBound()
					props := spBefore.InputSchema["properties"].(map[string]any)
					if _, has := props["project_id"]; !has {
						errs <- fmt.Sprintf("worker %d: previously looked-up stack_plan missed SetProjectBound project_id", id)
						return
					}
					if _, has := props["retry_confirmation"]; has {
						errs <- fmt.Sprintf("worker %d: unexpected retry_confirmation on stack_plan", id)
						return
					}
				} else {
					props := spBefore.InputSchema["properties"].(map[string]any)
					if _, has := props["project_id"]; has {
						errs <- fmt.Sprintf("worker %d: unbound stack_plan saw project_id from another Registry", id)
						return
					}
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for msg := range errs {
			t.Error(msg)
		}
	})

	t.Run("stack_plan_nested_manifest_mutation_isolated", func(t *testing.T) {
		r1 := New(nilFactory)
		r2 := New(nilFactory)

		sp1, ok := r1.Lookup("stack_plan")
		if !ok {
			t.Fatal("stack_plan not found in r1")
		}
		props1 := sp1.InputSchema["properties"].(map[string]any)
		manifest1 := props1["manifest"].(map[string]any)
		origType := manifest1["type"]
		manifest1["type"] = "integer"

		sp2, _ := r2.Lookup("stack_plan")
		manifest2 := sp2.InputSchema["properties"].(map[string]any)["manifest"].(map[string]any)
		if manifest2["type"] != origType {
			t.Fatalf("r2 stack_plan.manifest.type mutated to %v, want %v", manifest2["type"], origType)
		}

		r3 := New(nilFactory)
		sp3, _ := r3.Lookup("stack_plan")
		manifest3 := sp3.InputSchema["properties"].(map[string]any)["manifest"].(map[string]any)
		if manifest3["type"] != origType {
			t.Fatalf("new r3 stack_plan.manifest.type mutated to %v, want %v", manifest3["type"], origType)
		}
	})

	t.Run("ca_deploy_image_schema_mutation_isolated", func(t *testing.T) {
		r1 := newTestServer(t)
		r2 := newTestServer(t)

		ca1, ok := r1.Lookup("ca_deploy")
		if !ok {
			t.Fatal("ca_deploy not found in r1")
		}
		img1 := ca1.InputSchema["properties"].(map[string]any)["image"].(map[string]any)
		img1["type"] = "integer"

		// Mutated r1 rejects valid string image at schema validation.
		text1, isErr1 := ca1.Handler(context.Background(), map[string]any{"name": "app", "image": "nginx:1.27"})
		if !isErr1 || !strings.Contains(text1, `"reason": "USAGE"`) {
			t.Fatalf("expected mutated r1 ca_deploy to reject string image with USAGE, got isErr=%v: %s", isErr1, text1)
		}

		// Independent r2 must still accept valid string image and reach confirmation preview (not USAGE).
		ca2, _ := r2.Lookup("ca_deploy")
		text2, _ := ca2.Handler(context.Background(), map[string]any{"name": "app", "image": "nginx:1.27"})
		if strings.Contains(text2, `"reason": "USAGE"`) || !strings.Contains(text2, `"status": "confirmation_required"`) {
			t.Fatalf("independent r2 ca_deploy rejected valid string image: %s", text2)
		}
	})

	t.Run("concurrent_required_slice_mutation_and_read_no_race", func(t *testing.T) {
		const workers = 16
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := range workers {
			go func(id int) {
				defer wg.Done()
				r := New(nilFactory)
				tl, ok := r.Lookup("ca_deploy")
				if !ok {
					t.Errorf("ca_deploy not found")
					return
				}
				req, ok := tl.InputSchema["required"].([]string)
				if !ok || len(req) == 0 {
					t.Errorf("ca_deploy.required unexpected: %T %v", tl.InputSchema["required"], tl.InputSchema["required"])
					return
				}
				if id%2 == 0 {
					for iter := range 200 {
						req[0] = fmt.Sprintf("mutated-%d-%d", id, iter)
					}
				} else {
					for range 200 {
						if req[0] != "name" {
							t.Errorf("worker %d saw mutated required[0]=%q", id, req[0])
							return
						}
					}
				}
			}(i)
		}
		wg.Wait()
	})
}

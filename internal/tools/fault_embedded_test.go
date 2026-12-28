// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

// A successful response names the result. Losing it may leave only
// the parent or the name of the requested object to check.
var embeddedReads = map[string]struct{ success, lost string }{
	"wf_app_create":   {"wf_app_get", "wf_app_list"},
	"wf_app_update":   {"wf_app_get", "wf_app_get"},
	"wf_app_delete":   {"wf_app_get", "wf_app_get"},
	"wf_app_deploy":   {"wf_run_get", "wf_app_deployments"},
	"wf_pipeline_run": {"wf_run_get", "wf_run_list"},
	"wf_run_stop":     {"wf_run_get", "wf_run_get"},
	"repo_git_create": {"repo_git_get", "repo_git_list"},
	"repo_git_delete": {"repo_git_get", "repo_git_get"},
}

// Include every module mutation, even the operations that change or stop
// an existing object. Count each accepted change, including a second send
// to the same target. Reads can keep returning the old view after a loss.
func embeddedFaultCases() []faultMatrixCase {
	inputs := gatewayworld.EmbeddedArgs()
	var cases []faultMatrixCase
	for _, tool := range slices.Sorted(maps.Keys(embeddedReads)) {
		args := inputs[tool]
		args["confirmed"] = true
		cases = append(cases, faultMatrixCase{tool: tool, args: args, world: func(t *testing.T, cancel context.CancelFunc) (faultWorld, *Registry, string) {
			faultToolsIsolate(t)
			op := decls[tool].Op
			name := stringArg(args, op.TargetArg)
			if op.MutationKind == "create" {
				name = stringArg(args, "name")
			}
			id := stringArg(inputs[embeddedReads[tool].success], "id")
			w := &faultEmbedded{faultAPI: faultAPI{cancel: cancel}, effect: faultBilled{what: tool, names: []string{id, name}}}
			r := waitingRegistry(t, w)
			dir, _ := r.stateDir()
			return w, r, dir
		}})
	}
	return cases
}

type faultEmbedded struct {
	faultAPI
	effect   faultBilled
	taken    []faultBilled
	approval string
}

func (w *faultEmbedded) billed() []faultBilled {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]faultBilled(nil), w.taken...)
}

func (w *faultEmbedded) RoundTrip(req *http.Request) (*http.Response, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.log = append(w.log, req.Method+" "+req.URL.Host+req.URL.Path)
	kind := ""
	if len(w.log) == w.n {
		kind = w.kind
	}
	resp, ok := gatewayworld.EmbeddedResponse(req, raProject)
	if !ok {
		return nil, errors.New("unexpected module request")
	}
	switch kind {
	case faultCancel:
		resp.Body.Close()
		w.cancel()
		return nil, context.Canceled
	case faultTransport:
		resp.Body.Close()
		return nil, errors.New("connection refused")
	case faultAuth, faultReject, faultHTTP500:
		resp.StatusCode = map[string]int{faultAuth: 401, faultReject: 409, faultHTTP500: 500}[kind]
		return resp, nil
	}
	if req.Method != http.MethodGet {
		w.taken = append(w.taken, w.effect)
	}
	switch kind {
	case faultLost:
		resp.Body.Close()
		return nil, errors.New("connection reset after accepting request")
	case faultSlow:
		resp.Body.Close()
		return nil, context.DeadlineExceeded
	case faultEmpty:
		resp.Body.Close()
		resp.Body = io.NopCloser(strings.NewReader("{}"))
		resp.StatusCode = http.StatusOK
		resp.Header.Set("Content-Type", "application/json")
		resp.ContentLength = 2
	}
	return resp, nil
}

// Arm the fault before the first preflight. Continue only with an actual
// approval for this preview. No consent or argument is reused across runs.
func (w *faultEmbedded) run(t *testing.T, ctx context.Context, c faultMatrixCase, r *Registry, dir string) string {
	t.Helper()
	handler := r.handlers[c.tool]
	text, failed := handler(ctx, withoutConsent(c.args))
	var preview map[string]any
	if !failed || json.Unmarshal([]byte(text), &preview) != nil || contractWrites(w.callLog()) != 0 {
		t.Fatalf("mutation before consent or malformed preview: %s", text)
	}
	w.approval = stringArg(preview, "preview_id")
	if preview["status"] == "confirmation_required" {
		if w.approval == "" {
			t.Fatal("missing preview binding")
		}
		args := maps.Clone(c.args)
		args["preview_id"] = w.approval
		text, failed = handler(ctx, args)
	}

	log := w.callLog()
	sent := contractWrites(log)
	var answer map[string]any
	if json.Unmarshal([]byte(text), &answer) != nil {
		t.Fatal(text)
	}
	op := decls[c.tool].Op
	if w.n == 0 {
		for _, key := range []string{"id", "module_answer", "next_args"} {
			if !slices.Contains(stringList(answer["_untrusted"]), key) {
				t.Errorf("%s: missing marker for %s", c.tool, key)
			}
		}
		want := map[string]string{"action": "accepted", "create": "created", "update": "updated", "delete": "deletion_requested"}
		next, _ := answer["next_args"].(map[string]any)
		if failed || sent != 1 || answer["status"] != want[op.MutationKind] || answer["id"] != w.effect.names[0] || answer["next_tool"] != op.ReadAfter ||
			op.ReadAfter != embeddedReads[c.tool].success || next["id"] != answer["id"] {
			t.Fatalf("unexpected successful dispatch: %v %s", log, text)
		}
	} else if !failed || stringArg(answer, "error") == "" || stringArg(answer, "reason") == "" || answer["id"] != nil ||
		(answer["status"] != nil && answer["status"] != "error") || len(log) != w.n || sent > 1 {
		t.Fatalf("expected an error at request %d and no retry, got %v %s", w.n, log, text)
	}
	records := intent.Pending(intent.Dir(dir))
	unknown := sent == 1 && w.kind != faultAuth && w.kind != faultReject && (w.n > 0 || op.MutationKind == "delete")
	if !unknown {
		if len(records) != 0 {
			t.Fatalf("unexpected receipt after %v: %s", log, text)
		}
		return text
	}
	if w.n > 0 {
		checkEmbeddedRecoveryHint(t, c.tool, stringArg(answer, "error"))
	}
	if len(records) != 1 {
		t.Fatalf("expected one open receipt after %v: %s", log, text)
	}
	rec := records[0]
	if !rec.External || !rec.Sent || !rec.Ended || rec.Operation != c.tool || rec.ProjectID != raProject ||
		rec.TargetID != stringArg(c.args, op.TargetArg) || rec.Name != stringArg(c.args, "name") {
		t.Fatal("unresolved effect is not named by its sent receipt")
	}
	return text
}

// With the fault gone, both a plain confirmed repeat and replay of an
// already consumed approval must present a fresh preview without dispatch.
// A receipt for an uncertain write stays open and is named in that preview.
func (w *faultEmbedded) checkRepeat(t *testing.T, c faultMatrixCase, r *Registry, dir, again string) {
	t.Helper()
	records := intent.Pending(intent.Dir(dir))
	check := func(text string) {
		t.Helper()
		var out map[string]any
		if json.Unmarshal([]byte(text), &out) != nil || out["status"] != "confirmation_required" || stringArg(out, "preview_id") == "" || out["preview_id"] == w.approval {
			t.Fatalf("expected a fresh preview: %s", text)
		}
		if len(records) == 1 {
			interrupted, _ := out["interrupted"].(map[string]any)
			if !strings.Contains(toJSON(interrupted), records[0].ID) || interrupted["read_tool"] != embeddedReads[c.tool].lost {
				t.Fatalf("missing prior receipt or wrong recovery read: %s", text)
			}
		}
	}
	check(again)
	// If the first plan failed before its approval was consumed, its
	// preview was not used. Replays here concern a dispatched write.
	if contractWrites(w.callLog()) == 1 {
		args := maps.Clone(c.args)
		args["preview_id"] = w.approval
		text, _ := r.handlers[c.tool](context.Background(), args)
		check(text)
		if contractWrites(w.callLog()) != 1 || len(intent.Pending(intent.Dir(dir))) != len(records) {
			t.Fatal("a stale approval sent another write or changed the receipt")
		}
	}
}

func checkEmbeddedRecoveryHint(t *testing.T, tool, text string) {
	t.Helper()
	want := embeddedReads[tool]
	if !strings.Contains(text, want.lost) || want.lost != want.success && strings.Contains(text, want.success) {
		t.Fatalf("%s: expected a recovery hint for %s, got %s", tool, want.lost, text)
	}
}

func TestEmbeddedUnknownOutcomeHints(t *testing.T) {
	for _, c := range embeddedFaultCases() {
		t.Run(c.tool, func(t *testing.T) {
			happy, _, _, _ := faultRun(t, c, 0, "")
			n := len(happy.callLog())
			w, _, dir, r := faultRun(t, c, n, faultLost)
			if len(w.billed()) != 1 {
				t.Fatal("fault did not lose the applied write's response")
			}
			rec := intent.Pending(intent.Dir(dir))[0]
			note, _ := r.pendingNote(rec, nil)
			checkEmbeddedRecoveryHint(t, c.tool, note)
			line := r.historyLineOf(history.Line{Tool: c.tool, Outcome: history.Unknown})
			if line.Check != embeddedReads[c.tool].lost || len(w.callLog()) != n {
				t.Fatalf("unexpected history check %q or extra provider call", line.Check)
			}
		})
	}
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

// paidCreateWorld is the world of a create of the fault matrix with its
// create request found: k is the number of that call in a clean run.
func paidCreateWorld(t *testing.T, c faultMatrixCase, lag int) (api *faultAPI, r *Registry, dir string, k int, ctx context.Context) {
	t.Helper()
	happy, _, _, _ := faultRun(t, c, 0, "")
	for i, call := range happy.callLog() {
		if strings.HasPrefix(call, http.MethodPost+" ") || strings.HasPrefix(call, http.MethodPut+" ") {
			k = i + 1
			break
		}
	}
	if k == 0 {
		t.Fatalf("%s sends no create request in a clean run", c.tool)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	w, r, _ := c.world(t, cancel)
	api = w.(*faultAPI)
	api.lag = lag
	root, _ := r.stateDir()
	return api, r, intent.Dir(root), k, ctx
}

// creates counts the create requests of the world's log.
func creates(w faultWorld) int {
	n := 0
	for _, call := range w.callLog() {
		if strings.HasPrefix(call, http.MethodPost+" ") || strings.HasPrefix(call, http.MethodPut+" ") {
			n++
		}
	}
	return n
}

// A create billed at the price of a cluster whose answer was lost, while
// the list does not show what it made yet: the repeat with the consent of
// the first call made a second cluster (the fault matrix, #1604; release
// plan 1.9, «Повтор платного создания после потерянного ответа спрашивает
// заново»; D107; «Риск», conclusion 179). The repeat asks instead and
// sends nothing — whatever its other arguments are; a call by another
// name is another call; the consented call after the question is sent.
func TestPaidCreate_TheRepeatAfterALostAnswerAsks(t *testing.T) {
	ran := 0
	for _, c := range faultMatrixCases {
		if !everySendIsAChange[c.tool].made {
			continue
		}
		ran++
		t.Run(c.tool, func(t *testing.T) {
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			oldNow := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = oldNow })
			api, r, dir, k, ctx := paidCreateWorld(t, c, 1000)
			api.failAt(k, faultLost)
			testToolHandler(r, c.tool)(ctx, maps.Clone(c.args))
			api.disarm()
			sent := creates(api)
			if left := intent.Pending(dir); len(left) != 1 || !left[0].Ended {
				t.Fatalf("the record of the call whose answer was lost: %+v", left)
			}
			// The same call with one more argument that does not matter.
			other := maps.Clone(c.args)
			tl, _ := r.Lookup(c.tool)
			if props, _ := tl.InputSchema["properties"].(map[string]any); props["description"] != nil {
				other["description"] = "another"
			}
			if networkCreate(c.tool) {
				earlyText, earlyErr := r.handlers[c.tool](WithConsentSession(t.Context(), "retry"), other)
				var early map[string]any
				_ = json.Unmarshal([]byte(earlyText), &early)
				earlyCut, _ := early["interrupted"].(map[string]any)
				if !earlyErr || early["status"] != "confirmation_required" || early["reason"] != "CONFIRMATION_REQUIRED" || earlyCut["wait_seconds"] == nil || stringArg(earlyCut, "retry_confirmation") != "" || creates(api) != sent {
					t.Fatalf("within visibility window: create requests %d (were %d)\n%s", creates(api), sent, earlyText)
				}
				now = now.Add(networkVisibilityWindow + time.Second)
			}
			text, isErr := r.handlers[c.tool](WithConsentSession(t.Context(), "retry"), other)
			var m map[string]any
			_ = json.Unmarshal([]byte(text), &m)
			if !isErr || m["status"] != "confirmation_required" || m["interrupted"] == nil || creates(api) != sent {
				t.Fatalf("the repeat after a lost answer: create requests %d (were %d), want the question\n%s", creates(api), sent, text)
			}
			msg, _ := m["message"].(string)
			for _, want := range []string{"may have been accepted", "may not be listed yet", "a second", everySendIsAChange[c.tool].read} {
				if !strings.Contains(msg, want) {
					t.Errorf("the question does not say %q: %s", want, msg)
				}
			}
			if strings.Contains(msg, "lags") || strings.Contains(msg, "delay") {
				t.Errorf("the question states of the platform what no run has shown: %s", msg)
			}
			// Only a new decision on the displayed arguments permits a guarded retry.
			retry := maps.Clone(c.args)
			if c.tool == "dns_record_create" || c.tool == "vpc_route_create" || c.tool == "snat_create" || c.tool == "disk_create" {
				retry = maps.Clone(other)
				recovery := m["interrupted"].(map[string]any)
				token := stringArg(recovery, "retry_confirmation")
				if token == "" {
					t.Fatal("missing one-use retry confirmation")
				}
				r.handlers[c.tool](WithConsentSession(t.Context(), "retry"), retry)
				if creates(api) != sent {
					t.Fatal("replayed consent sent another request")
				}
				retry["retry_confirmation"] = token
			}
			testToolHandler(r, c.tool)(context.Background(), retry)
			if creates(api) != sent+1 {
				t.Errorf("the consented call after the question: create requests %d, want %d", creates(api), sent+1)
			}
		})
	}
	if ran < 14 {
		t.Errorf("%d creates billed at the price of a cluster are in the matrix, want at least fourteen", ran)
	}
}

// One call of a create that asks after a cut sends one create request
// (Ут3 of «Риск», conclusion 179): the question names one resource that
// may be there; a call that sent two would leave a second unnamed. Every
// declared create, in a clean run of the matrix.
func TestPaidCreate_OneCallOneCreateRequest(t *testing.T) {
	ran := 0
	for _, c := range faultMatrixCases {
		if !everySendIsAChange[c.tool].made {
			continue
		}
		ran++
		t.Run(c.tool, func(t *testing.T) {
			happy, _, _, _ := faultRun(t, c, 0, "")
			if n := creates(happy); n != 1 {
				t.Errorf("a clean call sent %d create requests, want 1:\n%s", n, strings.Join(happy.callLog(), "\n"))
			}
		})
	}
	if ran < 14 {
		t.Errorf("%d declared creates checked, want at least 14", ran)
	}
}

// The question is asked only while the outcome cannot be read: once the
// list shows what the cut call made, the record closes and the repeat is
// answered as any call on a name that is taken — no question, no second
// request («Риск», conclusion 179, У1).
func TestPaidCreate_WhatIsListedIsNotAskedAbout(t *testing.T) {
	for _, c := range faultMatrixCases {
		if !everySendIsAChange[c.tool].made {
			continue
		}
		t.Run(c.tool, func(t *testing.T) {
			api, r, dir, k, ctx := paidCreateWorld(t, c, 1000)
			api.failAt(k, faultLost)
			testToolHandler(r, c.tool)(ctx, maps.Clone(c.args))
			api.disarm()
			sent := creates(api)
			if len(intent.Pending(dir)) != 1 {
				t.Fatalf("no record of the call whose answer was lost: %+v", intent.Pending(dir))
			}
			// The list shows it now.
			api.mu.Lock()
			api.unlisted = nil
			api.mu.Unlock()
			text, _ := r.handlers[c.tool](WithConsentSession(t.Context(), "retry"), maps.Clone(c.args))
			if strings.Contains(text, `"interrupted"`) || creates(api) != sent {
				t.Errorf("the repeat once the resource is listed: create requests %d (were %d)\n%s", creates(api), sent, text)
			}
			if left := intent.Pending(dir); len(left) != 0 {
				t.Errorf("the record of a call whose resource is listed stays: %+v", left)
			}
		})
	}
}

// A call that sent no create request leaves no record, whatever ended it
// without an outcome — the client gone at a read before the write: the
// repeat is
// not told that «the first request may have been accepted» when none went
// out («Риск», conclusion 179, У2).
func TestPaidCreate_NoRequestSentLeavesNoRecord(t *testing.T) {
	for _, c := range faultMatrixCases {
		if !everySendIsAChange[c.tool].made {
			continue
		}
		t.Run(c.tool, func(t *testing.T) {
			// The client is gone at a read before the create: the call
			// ends with no outcome, and nothing was sent. The read is the
			// last one before the create whose loss ends the call.
			var api *faultAPI
			var r *Registry
			var dir, text string
			cut := false
			for at := 1; !cut; at++ {
				var k int
				var ctx context.Context
				api, r, dir, k, ctx = paidCreateWorld(t, c, 0)
				if at >= k {
					t.Fatalf("no read before the create request (call %d) ends the call when the client is gone at it", k)
				}
				api.failAt(k-at, faultCancel)
				var isErr bool
				text, isErr = testToolHandler(r, c.tool)(ctx, maps.Clone(c.args))
				api.disarm()
				cut = isErr && creates(api) == 0
			}
			if left := intent.Pending(dir); len(left) != 0 {
				t.Errorf("a call that sent nothing left a record: %+v\n%s", left, text)
			}
			again, _ := testToolHandler(r, c.tool)(context.Background(), maps.Clone(c.args))
			if strings.Contains(again, `"interrupted"`) || creates(api) != 1 {
				t.Errorf("the repeat of a call that sent nothing: create requests %d, want 1 and no question\n%s", creates(api), again)
			}
		})
	}
}

// Why the repeat of a create is not asked about after a lost answer.
const repeatOutside = "covered by the name check and the fault matrix"

// repeatNotAsked is the closed list of the creates that are not in
// everySendIsAChange, each with the reason. A new create joins one of the
// two by a decision: a create billed at the price of a cluster with no
// declaration of how its outcome is read fails the build («Риск»,
// conclusion 179, У8).
var repeatNotAsked = map[string]string{
	"ca_deploy": repeatOutside, "cert_issue_le": repeatOutside, "deploy": repeatOutside, "deploy_apply": repeatOutside,
	"dns_zone_create": repeatOutside, "image_create": repeatOutside, "k8s_add_addon": repeatOutside,
	"provision": repeatOutside, "s3_bucket_create": repeatOutside,
	"s3_put": repeatOutside, "secret_create": repeatOutside, "subnet_create": repeatOutside,
}

// Each module create needs a new approval bound to its own interrupted
// receipt. Keep the preflight list independent of the declaration.
var repeatViaGateway = map[string]string{
	"wf_app_create":   "wf_app_list",
	"repo_git_create": "repo_git_list",
}

// An interrupted named create stays open even when the next list shows
// an object of the same name. Reading the list cannot establish who made
// it. A different name or project must not consume this receipt either.
func TestEmbeddedCreate_RepeatConsent(t *testing.T) {
	for name, listName := range repeatViaGateway {
		t.Run(name, func(t *testing.T) {
			rt := &contractRT{kind: "200", writeBody: `{"id":`}
			r, dir := newContractWorld(t, rt).newReg(t, nil)
			tl, ok := r.Lookup(name)
			if !ok || !tl.Decl.Embedded || tl.Decl.Op == nil || tl.Decl.Op.MutationKind != "create" || tl.Decl.Created.list != listName {
				t.Fatal("expected an embedded create")
			}
			args := contractArgs(tl)
			ctx := WithConsentSession(t.Context(), "mcp:stdio")
			call := func(approval string, writes int) map[string]any {
				t.Helper()
				input := maps.Clone(args)
				if approval != "" {
					input["confirmed"], input["preview_id"] = true, approval
				}
				text, failed := tl.Handler(ctx, input)
				var out map[string]any
				if json.Unmarshal([]byte(text), &out) != nil || failed != (out["status"] != "created") {
					t.Fatal(text)
				}
				if requests := rt.take(); contractWrites(requests) != writes {
					t.Fatalf("expected %d write(s), got %v: %s", writes, requests, text)
				}
				return out
			}
			first := call("", 0)
			id := stringArg(first, "preview_id")
			if first["status"] != "confirmation_required" || id == "" || first["interrupted"] != nil {
				t.Fatalf("first preview: %v", first)
			}
			if out := call(id, 1); out["reason"] != "API_ERROR" {
				t.Fatalf("truncated response: %v", out)
			}
			records := intent.Pending(dir)
			if len(records) != 1 {
				t.Fatalf("interrupted receipts: %d", len(records))
			}
			rec := records[0]
			if !rec.External || rec.TokenSource != "profile" || rec.Module != tl.Group || rec.Operation != name ||
				rec.Name != args["name"] || rec.ProjectID != contractID || rec.TargetID != "" || !rec.Sent || rec.InFlight() {
				t.Fatal("wrong receipt or owner after lost response")
			}
			for k, v := range map[string]string{"name": "other", "project_id": "00000000-0000-4000-8000-000000000077"} {
				other := maps.Clone(args)
				other[k] = v
				cut, running, err := r.externalCalls(ctx, name, other)
				if err != nil || len(cut)+len(running) > 0 {
					t.Fatalf("receipt crossed %s: %v", k, err)
				}
			}
			list, ok := r.Lookup(listName)
			if !ok {
				t.Fatal("no list")
			}
			text, failed := list.Handler(ctx, contractArgs(list))
			_, rows, err := listRows(text, tl.Decl.Created.field)
			if failed || err != nil || len(rows) != 1 || contractWrites(rt.take()) != 0 {
				t.Fatalf("expected the name in its list: %s", text)
			}
			if row, _ := rows[0].(map[string]any); row["name"] != rec.Name {
				t.Fatalf("the list did not show a matching name: %s", text)
			}
			again := call(id, 0)
			fresh := stringArg(again, "preview_id")
			if again["status"] != "confirmation_required" || fresh == "" || fresh == id ||
				!strings.Contains(toJSON(again["interrupted"]), rec.ID) || len(intent.Pending(dir)) != 1 {
				t.Fatalf("the same approval must not repeat or settle a create: %v", again)
			}
			rt.writeBody = ""
			if out := call(fresh, 1); out["status"] != "created" || len(intent.Pending(dir)) != 0 {
				t.Fatalf("new approval: %v", out)
			}
		})
	}
}

func TestPaidCreate_EveryCreateIsDeclaredOrNamedWithAReason(t *testing.T) {
	for tool := range allCreated() {
		_, asked := everySendIsAChange[tool]
		_, gateway := repeatViaGateway[tool]
		reason := repeatNotAsked[tool]
		switch {
		case gateway != decls[tool].Embedded:
			t.Errorf("%s: repeatViaGateway must cover exactly the embedded creates", tool)
		case gateway && (asked || reason != ""):
			t.Errorf("%s: a module create has more than one repeat policy", tool)
		case gateway:
			if d := decls[tool]; d.Op == nil || d.Op.ListOperation != repeatViaGateway[tool] || d.Created.list == "" || d.Created.list != d.Op.ListOperation {
				t.Errorf("%s: a module create must check its declared list before consent", tool)
			}
		case !asked && reason == "":
			t.Errorf("%s creates a resource and declares nothing of its repeat after a lost answer: add it to everySendIsAChange (paidCreate, when it is billed at the price of a cluster) or to repeatNotAsked with the reason", tool)
		case asked && reason != "":
			t.Errorf("%s is in everySendIsAChange and in repeatNotAsked: remove the line of the list", tool)
		}
	}
	for tool := range repeatViaGateway {
		if _, ok := createdOf(tool); !ok {
			t.Errorf("repeatViaGateway names %s, which creates nothing (Decl.Created)", tool)
		}
	}
	for tool := range repeatNotAsked {
		if _, ok := createdOf(tool); !ok {
			t.Errorf("repeatNotAsked names %s, which creates nothing (Decl.Created)", tool)
		}
	}
	// A create that asks tells its resource by the name its plan makes it
	// by and reads its own list.
	for tool, rule := range everySendIsAChange {
		if !rule.made {
			continue
		}
		if rule.read != decls[tool].Created.list || rule.read == "" || rule.target == nil {
			t.Errorf("%s: a create that asks reads %q (its list is %q), target set %v", tool, rule.read, decls[tool].Created.list, rule.target != nil)
		}
	}
}

// The cut call of a repeat is looked for in the project the repeat goes
// to: a resource of the same name in another project is another resource
// — no question there, and the record of the first stays for its own
// project. On a server bound to projects without its own (--allow-project),
// a call with project_id is recorded and asked about as any other
// («Риск», the conclusion on D107, Ут4; FB19I-32).
func TestIntent_ACutCallIsOfTheProjectOfTheCall(t *testing.T) {
	const a, b = "00000000-0000-0000-0000-0000000000a2", "00000000-0000-0000-0000-0000000000b2"
	const tool = "disk_create" // stands for a create of the list, with project_id
	// Exercise the real disk creation rule and its project scope.
	r := ownerRegistry(t, &ownerFake{}, true, a, b) // the profile's own project is not allowed
	if eng, err := r.newEngine(nil); err == nil || eng != nil {
		t.Fatal("the world builds an engine without a project: it is not a server without its own project")
	}
	root, _ := r.stateDir()
	dir := intent.Dir(root)
	sent := 0
	tl, _ := r.Lookup(tool)
	call := func(project, answer string) string {
		text, _ := r.intended(tl, func(ctx context.Context, args map[string]any) (string, bool) {
			// The layer asks the handler for the preview of its question
			// without the consent: only a consented call sends.
			if confirmed, _ := args["confirmed"].(bool); !confirmed {
				return `{"status":"error","reason":"USAGE"}`, true
			}
			_ = httpretry.NoteWrite(ctx)
			sent++
			return answer, strings.Contains(answer, `"error"`)
		})(context.Background(), map[string]any{"name": "db", "size_gb": 10.0, "project_id": project, "confirmed": true})
		return text
	}
	call(a, `{"status":"error","reason":"API_UNREACHABLE"}`)
	if left := intent.Pending(dir); len(left) != 1 || left[0].ProjectID != a {
		t.Fatalf("the record of the cut call in project A: %+v", left)
	}
	if text := call(b, `{"status":"created"}`); sent != 2 || strings.Contains(text, `"interrupted"`) {
		t.Errorf("the same name in project B after a cut call in A: sent %d, want 2 and no question\n%s", sent, text)
	}
	if left := intent.Pending(dir); len(left) != 1 || left[0].ProjectID != a {
		t.Errorf("the call in project B touched the record of project A: %+v", left)
	}
	if text := call(a, `{"status":"created"}`); sent != 2 || !strings.Contains(text, `"interrupted"`) {
		t.Errorf("the repeat in project A: sent %d, want 2 and the question\n%s", sent, text)
	}
}

// The question a consented repeat gets after a lost answer carries the
// preview of the create — its price, or that the resource is billable —
// as the question of a call without consent does: the person asked about
// «one more» sees what it costs («Риск», the conclusion on D107, У9). The
// plan is read for it no more than for a call without consent.
func TestPaidCreate_TheQuestionOfAConsentedRepeatCarriesThePreview(t *testing.T) {
	gets := func(w faultWorld) int { return len(w.callLog()) - creates(w) }
	for _, c := range faultMatrixCases {
		if !everySendIsAChange[c.tool].made {
			continue
		}
		t.Run(c.tool, func(t *testing.T) {
			// The repeat of each kind in a world of its own, after the
			// same lost answer.
			repeat := func(consented bool) (map[string]any, int) {
				now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
				oldNow := clock.Now
				clock.Now = func() time.Time { return now }
				defer func() { clock.Now = oldNow }()
				api, r, _, k, ctx := paidCreateWorld(t, c, 1000)
				api.failAt(k, faultLost)
				testToolHandler(r, c.tool)(ctx, maps.Clone(c.args))
				api.disarm()
				if networkCreate(c.tool) {
					now = now.Add(networkVisibilityWindow + time.Second)
				}
				args := maps.Clone(c.args)
				if !consented {
					delete(args, "confirmed")
				}
				before := gets(api)
				text, _ := r.handlers[c.tool](WithConsentSession(t.Context(), "retry"), args)
				var m map[string]any
				_ = json.Unmarshal([]byte(text), &m)
				if m["status"] != "confirmation_required" || m["interrupted"] == nil || creates(api) != 1 {
					t.Fatalf("the repeat (consented %v) after a lost answer: create requests %d\n%s", consented, creates(api), text)
				}
				return m, gets(api) - before
			}
			with, readsWith := repeat(true)
			without, readsWithout := repeat(false)
			for field, want := range without {
				if field == "preview_id" {
					// Independent sessions issue independent consent IDs.
					if stringArg(with, "preview_id") == "" || with[field] == want {
						t.Errorf("missing or reused preview id for %s", c.tool)
					}
					continue
				}
				if field == "interrupted" || field == "message" || field == "pending_operations" || field == "_untrusted" {
					continue
				}
				got, _ := json.Marshal(with[field])
				exp, _ := json.Marshal(want)
				if string(got) != string(exp) {
					t.Errorf("the question of the consented repeat: %s is %s, the question without consent has %s", field, got, exp)
				}
			}
			if len(without) < 4 {
				t.Errorf("the question without consent has no preview to compare: %v", without)
			}
			if readsWith > readsWithout {
				t.Errorf("the consented repeat read the cloud %d times for its question, a call without consent %d", readsWith, readsWithout)
			}
		})
	}
}

// A plan that does not answer a question — a read of it failed — leaves
// the question after a cut call as it is, with no preview: the failure of
// the preview is neither a refusal nor a send.
func TestIntent_TheQuestionStaysWhenThePreviewCannotBeMade(t *testing.T) {
	const tool = "cert_renew"
	r := ownerRegistry(t, &ownerFake{}, false, ownProject)
	r.tools[r.byName[tool]].Decl.Change = changeRule{read: "cert_get"}
	eng, _ := r.newEngine(nil)
	if _, err := intent.Open(intent.Dir(eng.StateDir), intent.Intent{Tool: tool, Target: "certificate_id=" + resMine, Key: eng.Maker()}); err != nil {
		t.Fatal(err)
	}
	sent := 0
	tl, _ := r.Lookup(tool)
	text, isErr := r.intended(tl, func(ctx context.Context, args map[string]any) (string, bool) {
		if confirmed, _ := args["confirmed"].(bool); confirmed {
			_ = httpretry.NoteWrite(ctx)
			sent++
			return `{"status":"ok"}`, false
		}
		return `{"status":"error","reason":"API_UNREACHABLE","error":"read the certificate: no route"}`, true
	})(context.Background(), map[string]any{"certificate_id": resMine, "confirmed": true})
	var m map[string]any
	_ = json.Unmarshal([]byte(text), &m)
	if !isErr || sent != 0 || m["status"] != "confirmation_required" || m["interrupted"] == nil || m["reason"] != nil {
		t.Errorf("the preview could not be made: sent %d, want the question about the cut call alone\n%s", sent, text)
	}
}

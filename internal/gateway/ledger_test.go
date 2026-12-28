// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

func newLedger(t *testing.T) (*bench, *TestRegistry) {
	t.Helper()
	return newLedgerModule(t, "example.invalid", ledger(t))
}

func newLedgerModule(t *testing.T, host string, b []byte) (*bench, *TestRegistry) {
	t.Helper()
	x := newBenchForHost(t, host)
	b = change(t, b, "example.invalid/mcp", host+"/connections/"+gatewayworld.C)
	x.f = newFixture(t, b)
	writeFixture(t, x.catalog.dir, x.f)
	t.Setenv("EVO_MODULE_LEDGER_TOKEN", x.creds.value)
	x.tokens = EnvTokenSource{}
	x.Configure(gatewayworld.Variant{Ledger: true})
	snap, ops, err := x.register()
	if err != nil || len(ops) != 6 {
		t.Fatalf("admission %v %v", snap.Rejected, err)
	}
	r, err := NewTestRegistry(nil, ops)
	if err != nil {
		t.Fatal(err)
	}
	r.SetStateDir(t.TempDir())
	return x, r
}

func compactLedger(text string) string {
	var b bytes.Buffer
	_ = json.Compact(&b, []byte(text))
	return b.String()
}

func ledgerPreview(t *testing.T, r *TestRegistry, verb string, args map[string]any) (testHandler, map[string]any) {
	t.Helper()
	tl, ok := r.Lookup("ledger_entry_" + verb)
	if !ok {
		t.Fatal(verb)
	}
	args = maps.Clone(args)
	args["project_id"] = gatewayworld.A
	text, _ := tl.Handler(t.Context(), args)
	var out map[string]any
	if json.Unmarshal([]byte(text), &out) != nil || out["status"] != "confirmation_required" || out["preview_id"] == nil || !strings.Contains(compactLedger(text), `"_untrusted":["preview"]`) {
		t.Fatalf("preview %s", text)
	}
	args["confirmed"], args["preview_id"] = true, out["preview_id"]
	return tl.Handler, args
}

func TestMutationOutcomeMatrix(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		v                         gatewayworld.Variant
		reason                    string
		attempts, writes, pending int
	}{
		{"success", gatewayworld.Variant{}, "", 1, 1, 0},
		{"initialize", gatewayworld.Variant{InitializeFault: true, Fault: gatewayworld.Drop}, "API_UNREACHABLE", 0, 0, 0},
		{"discover", gatewayworld.Variant{Drift: gatewayworld.Schema}, "API_ERROR", 0, 0, 0},
		{"invalid", gatewayworld.Variant{Reject: "invalid"}, "API_ERROR", 1, 0, 0},
		{"conflict", gatewayworld.Variant{Reject: "conflict"}, "API_ERROR", 1, 0, 0},
		{"forbidden", gatewayworld.Variant{Reject: "forbidden"}, "AUTH_FAILED", 1, 0, 0},
		{"rate", gatewayworld.Variant{Reject: "rate_limited"}, "API_RATE_LIMITED", 1, 0, 0},
		{"unknown rejection", gatewayworld.Variant{Reject: "other"}, "API_ERROR", 1, 0, 1},
		{"absent", gatewayworld.Variant{Reject: NotFoundOrHidden}, "NOT_FOUND", 1, 0, 0},
		{"unauthorized", gatewayworld.Variant{MutationHTTP: 401}, "API_ERROR", 1, 0, 0},
		{"refusal", gatewayworld.Variant{MutationHTTP: 403}, "API_ERROR", 1, 0, 0},
		{"throttle", gatewayworld.Variant{MutationHTTP: 429}, "API_RATE_LIMITED", 1, 0, 0},
		{"lost session", gatewayworld.Variant{MutationHTTP: 404}, "API_ERROR", 1, 0, 1},
		{"timeout status", gatewayworld.Variant{MutationHTTP: 408}, "API_ERROR", 1, 0, 1},
		{"unexpected status", gatewayworld.Variant{MutationHTTP: 202}, "API_ERROR", 1, 0, 1},
		{"server", gatewayworld.Variant{AfterStatus: 503}, "API_ERROR", 1, 1, 1},
		{"malformed", gatewayworld.Variant{AfterWrite: gatewayworld.Corrupt}, "API_ERROR", 1, 1, 1},
		{"missing result", gatewayworld.Variant{MissingResult: true}, "API_ERROR", 1, 1, 1},
		{"foreign", gatewayworld.Variant{ForeignProject: true}, "API_ERROR", 1, 1, 1},
		{"secret", gatewayworld.Variant{ReflectSecret: true}, "API_ERROR", 1, 1, 1},
		{"bearer", gatewayworld.Variant{ReflectBearer: true}, "API_ERROR", 1, 1, 1},
		{"cut before", gatewayworld.Variant{MutationFault: gatewayworld.Drop}, "API_UNREACHABLE", 1, 0, 1},
		{"cut after", gatewayworld.Variant{AfterWrite: gatewayworld.Drop}, "API_UNREACHABLE", 1, 1, 1},
		{"reads unavailable", gatewayworld.Variant{ReadFault: gatewayworld.Drop}, "", 1, 1, 0},
		{"cancel", gatewayworld.Variant{MutationFault: gatewayworld.Drop}, "INTERRUPTED", 1, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x, r := newLedger(t)
			const secret = "never-print-this"
			h, args := ledgerPreview(t, r, "create", map[string]any{"name": "one", "access_code": secret})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			v := tc.v
			v.Ledger = true
			v.BeforeMutation = func() {
				records, err := intent.ReadRecords(intent.Dir(r.StateDir()), nil)
				if err != nil || len(records) != 1 || !records[0].Sent || !records[0].External || records[0].TokenSource != "env" {
					t.Error("missing sent intent at provider")
				}
				if tc.name == "cancel" {
					cancel()
				}
			}
			x.Configure(v)
			text, bad := h(ctx, args)
			var response struct{ Reason, Status string }
			if json.Unmarshal([]byte(text), &response) != nil || bad != (tc.reason != "") || response.Reason != tc.reason || !bad && response.Status != "created" || strings.Contains(text, secret) || strings.Contains(text, x.creds.value) || strings.Contains(text, "_api_refused") {
				t.Fatalf("outcome %v, %s", bad, text)
			}
			pending := intent.Pending(intent.Dir(r.StateDir()))
			got := x.Snapshot()
			if got.Mutations != tc.attempts || got.Writes != tc.writes || len(pending) != tc.pending || tc.pending != 0 && !strings.Contains(text, "ledger_entry_get") {
				t.Fatalf("counts %+v pending %d: %s", got, len(pending), text)
			}
			err := filepath.WalkDir(r.StateDir(), func(path string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				data, err := os.ReadFile(path)
				if bytes.Contains(data, []byte(secret)) || bytes.Contains(data, []byte(x.creds.value)) {
					t.Error("credential on disk")
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMutationSentOnce(t *testing.T) {
	for _, fault := range []gatewayworld.Fault{"", gatewayworld.Drop, gatewayworld.Empty, gatewayworld.Corrupt} {
		t.Run(string(fault), func(t *testing.T) {
			x, r := newLedger(t)
			h, args := ledgerPreview(t, r, "create", map[string]any{"name": "one"})
			x.Configure(gatewayworld.Variant{Ledger: true, AfterWrite: fault})
			text, bad := h(t.Context(), args)
			if bad != (fault != "") || x.Snapshot().Writes != 1 {
				t.Fatal(text)
			}
			text, _ = h(t.Context(), args)
			if !strings.Contains(text, "confirmation_required") || x.Snapshot().Mutations != 1 || strings.Contains(text, "interrupted") != (fault != "") {
				t.Fatal(text)
			}
		})
	}
}

func TestLedgerRoundTrip(t *testing.T) {
	x, r := newLedger(t)
	get, _ := r.Lookup("ledger_entry_get")
	list, _ := r.Lookup("ledger_entry_list")
	first, bad := list.Handler(t.Context(), map[string]any{"project_id": gatewayworld.A, "limit": 1})
	if bad || !strings.Contains(compactLedger(first), `"next_page_token":"X"`) {
		t.Fatal(first)
	}
	second, bad := list.Handler(t.Context(), map[string]any{"project_id": gatewayworld.A, "page_token": "X"})
	if bad || !strings.Contains(compactLedger(second), `"id":"Y"`) || strings.Contains(second, "next_page_token") {
		t.Fatal(second)
	}
	x.Configure(gatewayworld.Variant{Ledger: true, ForeignProject: true})
	if text, bad := list.Handler(t.Context(), map[string]any{"project_id": gatewayworld.A}); !bad || !strings.Contains(text, "API_ERROR") || strings.Contains(text, "module_answer") {
		t.Fatal(text)
	}
	x.Configure(gatewayworld.Variant{Ledger: true, SSE: true})
	attempts := map[string]bool{}
	for _, tc := range []struct {
		verb, status string
		args         map[string]any
	}{
		{"create", "created", map[string]any{"name": "new", "tags": []any{"x,y", "z"}}},
		{"update", "updated", map[string]any{"id": "e-1", "amount": json.Number("9007199254740991"), "active": false}},
		{"run", "accepted", map[string]any{"id": "e-1"}},
		{"delete", "deletion_requested", map[string]any{"id": "e-1"}},
	} {
		h, args := ledgerPreview(t, r, tc.verb, tc.args)
		text, bad := h(t.Context(), args)
		attempt := x.Snapshot().LastAttempt
		if bad || !strings.Contains(compactLedger(text), `"status":"`+tc.status+`"`) || attempt == "" || attempts[attempt] {
			t.Fatal(text)
		}
		attempts[attempt] = true
		if tc.verb == "update" && (!strings.Contains(compactLedger(text), `"amount":9007199254740991`) || !strings.Contains(compactLedger(text), `"active":false`)) {
			t.Fatal(text)
		}
	}
	if text, bad := get.Handler(t.Context(), map[string]any{"project_id": gatewayworld.A, "id": "e-1"}); !bad || !strings.Contains(text, "NOT_FOUND") {
		t.Fatal(text)
	}
	if got := x.Snapshot(); got.Writes != 4 || got.Mutations != 4 {
		t.Fatal(got)
	}
}

func TestReadOnly_ExternalMutation(t *testing.T) {
	x, r := newLedger(t)
	// Seed an existing entry so update/run/delete have a valid target in the positive control.
	createH, createArgs := ledgerPreview(t, r, "create", map[string]any{"name": "seed"})
	if text, bad := createH(t.Context(), createArgs); bad || !strings.Contains(text, `"created"`) {
		t.Fatalf("seed create failed: %s", text)
	}
	baseAuth := x.Snapshot().AuthChecks
	baseWrites := x.Snapshot().Writes
	baseMutations := x.Snapshot().Mutations

	sRW := r.Server(core)
	sRO := r.Server(core)
	sRO.SetReadOnly()
	for _, s := range []TestServer{sRW, sRO} {
		if err := s.SetToolsets([]string{"ledger"}); err != nil {
			t.Fatal(err)
		}
	}
	listed := string(encode(t, sRO.ListTools()))
	validArgs := map[string]map[string]any{
		"ledger_entry_create": {"project_id": gatewayworld.A, "name": "two"},
		"ledger_entry_update": {"project_id": gatewayworld.A, "id": "e-1", "active": false},
		"ledger_entry_run":    {"project_id": gatewayworld.A, "id": "e-1"},
		"ledger_entry_delete": {"project_id": gatewayworld.A, "id": "e-1"},
	}
	checked := 0
	for _, tl := range r.Tools() {
		if !tl.Decl.External {
			continue
		}
		if tl.Decl.Embedded {
			if strings.Contains(listed, tl.Name) || strings.Contains(string(encode(t, sRW.ListTools())), tl.Name) {
				t.Errorf("directory-only selection exposed %s", tl.Name)
			}
			continue
		}
		if strings.Contains(listed, tl.Name) == tl.Mutating {
			t.Errorf("visibility %s", tl.Name)
		}
		if !tl.Mutating {
			continue
		}
		args, ok := validArgs[tl.Name]
		if !ok {
			t.Fatalf("missing valid args fixture for %s", tl.Name)
		}
		checked++
		// Positive control on read-write server: identical valid args reach confirmation_required.
		reqBytes, _ := json.Marshal(map[string]any{"name": tl.Name, "arguments": args})
		in := `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}
{"jsonrpc":"2.0","id":1,"method":"tools/call","params":` + string(reqBytes) + `}
`
		var rwBuf bytes.Buffer
		if err := sRW.RunContext(t.Context(), strings.NewReader(in), &rwBuf); err != nil || !strings.Contains(rwBuf.String(), "confirmation_required") {
			t.Fatalf("positive control %s failed: %v %s", tl.Name, err, rwBuf.String())
		}
		// Negative control on --read-only server with the exact same valid args (and with confirmed=true):
		// must fail without any upstream call or write.
		roAuthBefore := x.Snapshot().AuthChecks
		for _, withConfirm := range []bool{false, true} {
			a := maps.Clone(args)
			if withConfirm {
				a["confirmed"] = true
			}
			roReq, _ := json.Marshal(map[string]any{"name": tl.Name, "arguments": a})
			roIn := `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}
{"jsonrpc":"2.0","id":1,"method":"tools/call","params":` + string(roReq) + `}
`
			var roBuf bytes.Buffer
			if err := sRO.RunContext(t.Context(), strings.NewReader(roIn), &roBuf); err != nil {
				t.Fatalf("read-only %s: %v", tl.Name, err)
			}
			_, reply, _ := strings.Cut(roBuf.String(), "\n")
			if !strings.Contains(reply, `"isError":true`) && !strings.Contains(reply, `"error":{`) {
				t.Fatalf("read-only %s (confirmed=%v) did not return error: %s", tl.Name, withConfirm, reply)
			}
		}
		if x.Snapshot().AuthChecks != roAuthBefore {
			t.Fatalf("read-only %s contacted provider: %d -> %d", tl.Name, roAuthBefore, x.Snapshot().AuthChecks)
		}
	}
	if checked != len(validArgs) {
		t.Fatalf("checked %d mutating tools, want %d", checked, len(validArgs))
	}
	if got := x.Snapshot(); got.Writes != baseWrites || got.Mutations != baseMutations || got.AuthChecks < baseAuth {
		t.Fatalf("unexpected provider mutations under read-only: %+v", got)
	}
}

func TestMutationOutcomeMatrixBeforeSend(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{
		{"invalid", "USAGE"}, {"nested key", "USAGE"}, {"absent", "NOT_FOUND"},
		{"unrelated preview", "confirmation_required"}, {"changed secret", "confirmation_required"},
		{"token", "CONFIG_INVALID"}, {"manifest", "CONFIG_INVALID"}, {"signature", "CONFIG_INVALID"},
		{"during discovery", "CONFIG_INVALID"}, {"local limit", "API_RATE_LIMITED"}, {"iam", "AUTH_FAILED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x, r := newLedgerModule(t, "api.cloud.ru", ledger(t))
			h, args := ledgerPreview(t, r, "create", map[string]any{"name": "one", "access_code": "private-test-value"})
			switch tc.name {
			case "invalid":
				args["name"] = true
			case "nested key":
				args["settings"] = map[string]any{"nested": map[string]any{"password": "private-test-value"}}
			case "absent":
				op, _ := r.Lookup("ledger_entry_delete")
				h = op.Handler
				args = map[string]any{"project_id": gatewayworld.A, "id": "missing"}
			case "unrelated preview":
				args["preview_id"] = gatewayworld.B
			case "changed secret":
				args["access_code"] = "changed-test-value"
			case "token":
				t.Setenv("EVO_MODULE_LEDGER_TOKEN", "")
			case "manifest":
				next := x.f.replaceFile(t, append(bytes.Clone(x.f.files[0]), ' '))
				next.index = change(t, next.index, `"sequence":7`, `"sequence":8`)
				writeFixture(t, x.catalog.dir, next)
			case "signature":
				if err := os.WriteFile(filepath.Join(x.catalog.dir, "index.sig"), []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			case "during discovery":
				base := x.client.Transport
				x.client.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
					resp, err := base.RoundTrip(req)
					if x.Snapshot().DiscoveryCalls > 0 {
						x.catalog.trust = func() (TrustRoot, error) { return TrustRoot{}, errRoot }
					}
					return resp, err
				})
			case "local limit":
				x.limits.total = maxCalls
			case "iam":
				x.tokens = ProfileResolver(func() (ProfileTokenSource, string, error) {
					return nil, "", clerrors.New(clerrors.CodeAuthFailed, "private-test-value", "")
				})
			}
			text, bad := h(t.Context(), args)
			if !strings.Contains(text, tc.reason) || !bad || strings.Contains(text, "test-value") ||
				x.Snapshot().Mutations != 0 || len(intent.Pending(intent.Dir(r.StateDir()))) != 0 {
				t.Fatalf("unexpected outcome %v %s %+v", bad, text, x.Snapshot())
			}
		})
	}
}

func TestMutationTimeoutAfterCount(t *testing.T) {
	x, r := newLedger(t)
	h, args := ledgerPreview(t, r, "create", map[string]any{"name": "one"})
	base := x.client.Transport
	calls := 0
	x.client.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		if n, _ := httpretry.Writes(req.Context()); n != 0 && req.Method == http.MethodPost {
			calls++
			return nil, context.DeadlineExceeded
		}
		return base.RoundTrip(req)
	})
	text, bad := h(t.Context(), args)
	if !bad || !strings.Contains(text, "API_UNREACHABLE") || calls != 1 || len(intent.Pending(intent.Dir(r.StateDir()))) != 1 {
		t.Fatal(text, calls)
	}
}

func TestDeleteFollowUp(t *testing.T) {
	for _, tc := range []struct {
		name         string
		live, hidden bool
	}{
		{"hidden", true, true},
		{"absent", false, false},
		{"visible", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x, r := newLedger(t)
			h, args := ledgerPreview(t, r, "delete", doc{"id": "X"})
			x.Configure(variant{Ledger: true, DeferDelete: tc.live, BeforeMutation: func() {
				x.Configure(variant{Ledger: true, HideReads: tc.hidden})
			}})
			text, bad := h(t.Context(), args)
			out := parseDoc(t, text)
			next := doc{"project_id": gatewayworld.A, "id": "X"}
			if bad || out["status"] != "deletion_requested" || out["next_tool"] != "ledger_entry_get" || !maps.Equal(next, out["next_args"].(doc)) {
				t.Errorf("unconfirmed deletion: %s", text)
			}
			if got := x.Snapshot(); got.ToolCalls != 3 || got.Writes != 1 || (x.Entry(gatewayworld.A, "X") != nil) != tc.live {
				t.Fatalf("wrong provider state: %+v", got)
			}
			pending := intent.Pending(intent.Dir(r.StateDir()))
			if len(pending) != 1 || !pending[0].Sent || !pending[0].Ended || pending[0].TargetID != "X" {
				t.Fatal("missing open delete receipt")
			}
			get, _ := r.Lookup("ledger_entry_get")
			card, failed := get.Handler(t.Context(), next)
			if failed != (tc.hidden || !tc.live) || failed && parseDoc(t, card)["reason"] != "NOT_FOUND" {
				t.Fatal(card)
			}
			if tc.hidden {
				if text, bad := h(t.Context(), next); !bad || parseDoc(t, text)["reason"] != "NOT_FOUND" {
					t.Fatal(text)
				}
				x.Configure(variant{Ledger: true})
			}
			if tc.live {
				text, _ = h(t.Context(), next)
				if !strings.Contains(text, pending[0].ID) || parseDoc(t, text)["interrupted"] == nil || x.Snapshot().Mutations != 1 {
					t.Fatal("repeat did not warn about the same receipt")
				}
			}
		})
	}
}

func TestHiddenRetryKeepsEarlierReceipt(t *testing.T) {
	for _, verb := range []string{"delete", "update"} {
		t.Run(verb, func(t *testing.T) {
			x, r := newLedger(t)
			input := doc{"id": "X"}
			if verb == "update" {
				input["amount"] = 7
			}
			h, args := ledgerPreview(t, r, verb, input)
			x.Configure(variant{Ledger: true, MutationFault: gatewayworld.Drop})
			if text, bad := h(t.Context(), args); !bad || parseDoc(t, text)["reason"] != "API_UNREACHABLE" {
				t.Fatal(text)
			}
			dir := intent.Dir(r.StateDir())
			old := intent.Pending(dir)
			if len(old) != 1 {
				t.Fatal("missing interrupted call")
			}
			x.Configure(variant{Ledger: true, Reject: NotFoundOrHidden})
			h, args = ledgerPreview(t, r, verb, input)
			if text, bad := h(t.Context(), args); !bad || parseDoc(t, text)["reason"] != "NOT_FOUND" {
				t.Fatal(text)
			}
			if got := x.Snapshot(); got.Mutations != 2 || got.Writes != 0 {
				t.Fatal(got)
			}
			if left := intent.Pending(dir); len(left) != 1 || left[0].ID != old[0].ID {
				t.Fatal("rejected retry lost the original receipt")
			}
		})
	}
}

func TestDeleteVerification(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		x, r := newLedger(t)
		h, args := ledgerPreview(t, r, "delete", map[string]any{"id": "X"})
		v := gatewayworld.Variant{Ledger: true}
		if interrupted {
			v.AfterStatus = 503
		} else {
			v.BeforeMutation = func() { x.Configure(gatewayworld.Variant{Ledger: true, ReadFault: gatewayworld.Drop}) }
		}
		x.Configure(v)
		text, bad := h(t.Context(), args)
		if bad != interrupted || x.Snapshot().Writes != 1 {
			t.Fatal(text)
		}
		if !interrupted {
			if !strings.Contains(text, "deletion_requested") || !strings.Contains(text, "ledger_entry_get") || x.Snapshot().ToolCalls != 3 {
				t.Fatal(text, x.Snapshot())
			}
			get, _ := r.Lookup("ledger_entry_get")
			if reply, failed := get.Handler(t.Context(), parseDoc(t, text)["next_args"].(doc)); !failed || parseDoc(t, reply)["reason"] != "API_UNREACHABLE" {
				t.Fatal(reply)
			}
			if len(intent.Pending(intent.Dir(r.StateDir()))) != 1 {
				t.Fatal("failed follow-up lost the original receipt")
			}
			continue
		}
		if len(intent.Pending(intent.Dir(r.StateDir()))) != 1 {
			t.Fatal(text)
		}
		text, bad = h(t.Context(), args)
		if !bad || !strings.Contains(text, "NOT_FOUND") || x.Snapshot().Mutations != 1 || len(intent.Pending(intent.Dir(r.StateDir()))) != 1 {
			t.Fatal(text)
		}
	}
}

func TestLedgerParentPreview(t *testing.T) {
	b := change(t, ledger(t), `"kind": "create"`, `"kind":"create","parent_preflight":{"arg":"name","operation":"ledger_entry_get"}`)
	b = change(t, b, `"delete_operation": "ledger_entry_delete"`, `"no_delete_reason":{"en":"Permanent","ru":"Навсегда"}`)
	b = change(t, b, `"cost": "unknown"`, `"cost":"free","cost_source":"https://example.invalid/prices"`)
	b = bytes.ReplaceAll(b, []byte(`"project_proof": "object"`), []byte(`"project_proof":"path_only"`))
	x, r := newLedgerModule(t, "example.invalid", b)
	op, _ := r.Lookup("ledger_entry_create")
	for _, name := range []string{"missing", "X"} {
		text, _ := op.Handler(t.Context(), map[string]any{"project_id": gatewayworld.A, "name": name, "access_code": "private-test-value"})
		if name == "missing" {
			if !strings.Contains(text, "NOT_FOUND") || strings.Contains(text, "preview_id") {
				t.Fatal(text)
			}
			continue
		}
		for _, field := range []string{"warning", "no_delete_reason", "https://example.invalid/prices", "effects", "current", "***"} {
			if !strings.Contains(text, field) || strings.Contains(text, "private-test-value") {
				t.Fatal(field)
			}
		}
	}
	if x.Snapshot().ToolCalls != 2 || x.Snapshot().Mutations != 0 {
		t.Fatal(x.Snapshot())
	}
}

func TestLedgerStdioToTLS(t *testing.T) {
	x, r := newLedger(t)
	s := r.Server(core)
	if err := s.SetToolsets([]string{"ledger"}); err != nil {
		t.Fatal(err)
	}
	const secret = "secret-value-1234"
	call := func(verb string, args map[string]any) map[string]any {
		t.Helper()
		args["project_id"] = gatewayworld.A
		data := encode(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "ledger_entry_" + verb, "arguments": args}})
		input := `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
` + string(data) + "\n"
		var buf bytes.Buffer
		if err := s.RunContext(t.Context(), strings.NewReader(input), &buf); err != nil {
			t.Fatal(err)
		}
		_, reply, _ := strings.Cut(buf.String(), "\n")
		if strings.Contains(reply, secret) || strings.Contains(reply, x.creds.value) {
			t.Fatal("credential in stdio")
		}
		var wire struct {
			Result struct{ Content []struct{ Text string } }
		}
		var out map[string]any
		if json.Unmarshal([]byte(reply), &wire) != nil || len(wire.Result.Content) != 1 || json.Unmarshal([]byte(wire.Result.Content[0].Text), &out) != nil {
			t.Fatal(reply)
		}
		return out
	}
	for _, tc := range []struct {
		verb, status string
		args         map[string]any
	}{
		{"create", "created", map[string]any{"name": "one", "access_code": secret}},
		{"update", "updated", map[string]any{"id": "e-1", "active": false}},
		{"run", "accepted", map[string]any{"id": "e-1"}},
		{"delete", "deletion_requested", map[string]any{"id": "e-1"}},
	} {
		preview := call(tc.verb, tc.args)
		if preview["status"] != "confirmation_required" || preview["preview_id"] == nil || preview["preview"] == nil {
			t.Fatal(preview)
		}
		tc.args["preview_id"], tc.args["confirmed"] = preview["preview_id"], true
		out := call(tc.verb, tc.args)
		if out["status"] != tc.status || out["module_answer"] == nil || out["_untrusted"] == nil {
			t.Fatal(out)
		}
	}
	if out := call("get", map[string]any{"id": "e-1"}); out["reason"] != "NOT_FOUND" {
		t.Fatal(out)
	}
	if out := call("list", map[string]any{"limit": 1}); out["module_answer"] == nil || x.Snapshot().Mutations != 4 {
		t.Fatal(out)
	}
}

func TestScalarSecretReflection(t *testing.T) {
	// End-to-end TLS check: entry.create returns {"amount":0,"active":true}.
	for _, tc := range []struct {
		name     string
		secret   string
		wantFail bool
	}{
		{"short numeric reflected in integer amount=0", "0", true},
		{"boolean reflected in bool active=true", "true", true},
		{"close benign numeric value allowed", "1", false},
		{"close benign boolean word allowed", "false", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x, r := newLedger(t)
			h, args := ledgerPreview(t, r, "create", map[string]any{
				"name":        "scalar-check",
				"access_code": tc.secret,
			})
			text, bad := h(t.Context(), args)
			if tc.wantFail {
				if !bad || !strings.Contains(text, "API_ERROR") || (!strings.Contains(text, "Outcome unknown") && !strings.Contains(text, "Исход неизвестен")) {
					t.Fatalf("expected scalar secret reflection rejection, got bad=%v text=%s", bad, text)
				}
				if got := x.Snapshot(); got.Mutations != 1 || got.Writes != 1 {
					t.Fatalf("expected single attempt without retry: %+v", got)
				}
				if pending := intent.Pending(intent.Dir(r.StateDir())); len(pending) != 1 {
					t.Fatalf("expected 1 open intent after scalar reflection, got %d", len(pending))
				}
			} else {
				if bad || !strings.Contains(text, `"created"`) {
					t.Fatalf("benign close value wrongly rejected: bad=%v text=%s", bad, text)
				}
			}
		})
	}
	// Unit-level check on responseGuard & reflected for long numeric secrets (exact & substring)
	// and short numeric negative controls.
	g := responseGuard{secrets: []string{"987654321"}}
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"amount":987654321}}}`,
		`{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"amount":98765432199}}}`,
	} {
		if _, err := g.rpcResult([]byte(body), 1); err == nil {
			t.Fatalf("long numeric secret passed rpcResult: %s", body)
		}
	}
	if !reflected(map[string]any{"amount": json.Number("987654321")}, "", []string{"987654321"}) {
		t.Fatal("reflected missed json.Number secret")
	}
	if !reflected(map[string]any{"amount": int64(987654321)}, "", []string{"987654321"}) {
		t.Fatal("reflected missed int64 secret")
	}
	if !reflected(map[string]any{"active": true}, "", []string{"true"}) {
		t.Fatal("reflected missed bool secret")
	}
	if reflected(map[string]any{"amount": json.Number("420")}, "", []string{"42"}) {
		t.Fatal("short secret wrongly matched longer integer")
	}
}

func TestCreateWithoutParentRefusesForeignProfileHostBeforeConsent(t *testing.T) {
	x, _ := newLedgerModule(t, "example.invalid", ledger(t))
	// Switch to ProfileTokenSource: example.invalid is NOT *.cloud.ru.
	x.tokens = ProfileTokenSource(func(context.Context) (auth.Token, error) {
		t.Error("IAM must not be called for non-platform host")
		return auth.Token{Value: "should-not-happen"}, nil
	})
	snap, ops, err := x.register()
	if err != nil || len(ops) != 6 {
		t.Fatalf("admission %v %v", snap.Rejected, err)
	}
	r2, err := NewTestRegistry(nil, ops)
	if err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	r2.SetStateDir(stateDir)
	tl, ok := r2.Lookup("ledger_entry_create")
	if !ok {
		t.Fatal("missing ledger_entry_create")
	}
	text, bad := tl.Handler(t.Context(), map[string]any{"project_id": gatewayworld.A, "name": "one"})
	if !bad || !strings.Contains(text, "CONFIG_INVALID") || strings.Contains(text, "confirmation_required") {
		t.Fatalf("expected CONFIG_INVALID before consent, got bad=%v text=%s", bad, text)
	}
	if len(intent.Pending(intent.Dir(stateDir))) != 0 {
		t.Fatalf("intent must not be opened before host check")
	}
	if got := x.Snapshot(); got.AuthChecks != 0 || got.Mutations != 0 || got.Writes != 0 {
		t.Fatalf("provider contacted on forbidden host: %+v", got)
	}
}

// A second discovery cursor moves the call from ID 4 to ID 5 without
// changing the client. Only the matching envelope ID may equal the secret.
func TestScalarSecretCorrelation(t *testing.T) {
	for _, id := range []int{4, 5} {
		secret := strconv.Itoa(id)
		for _, mode := range []string{"honest", "wrong-id", "amount"} {
			t.Run(secret+"/"+mode, func(t *testing.T) {
				x, r := newLedger(t)
				v := gatewayworld.Variant{Ledger: true, ExtraLedgerPage: id == 5, SSE: id == 5, WrongMutationID: mode == "wrong-id"}
				if mode == "amount" {
					v.MutationAmount = id
				}
				x.Configure(v)
				h, args := ledgerPreview(t, r, "create", doc{"name": "one", "access_code": secret})
				text, bad := h(t.Context(), args)
				got := x.Snapshot()
				pending := intent.Pending(intent.Dir(r.StateDir()))
				var reply struct{ Status, Reason, Error string }
				if json.Unmarshal([]byte(text), &reply) != nil || got.Mutations != 1 || got.Writes != 1 || got.LastMutationID != id {
					t.Fatalf("expected one applied call, got %+v", got)
				}
				// A follow-up is advertised without opening another session.
				pages := id - 2
				if mode == "honest" {
					if bad || reply.Status != "created" || reply.Reason != "" || len(pending) != 0 || got.DiscoveryCalls != pages || got.ToolCalls != 1 {
						t.Fatalf("honest reply: status=%s reason=%s pending=%d calls=%d", reply.Status, reply.Reason, len(pending), got.ToolCalls)
					}
				} else if !bad || reply.Reason != "API_ERROR" || reply.Error != (Mutation{ReadAfter: "ledger_entry_get"}).unknownOutcome() || len(pending) != 1 || !pending[0].Sent || got.DiscoveryCalls != pages || got.ToolCalls != 1 {
					t.Fatalf("unsafe reply: reason=%s pending=%d calls=%d", reply.Reason, len(pending), got.ToolCalls)
				}
			})
		}
	}
}

func TestScalarSecretEnvelope(t *testing.T) {
	g := responseGuard{secrets: []string{"4"}}
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":5,"result":{}}`,
		`{"jsonrpc":"2.0","id":"4","result":{}}`,
		`{"jsonrpc":"2.0","id":4.0,"result":{}}`,
		`{"jsonrpc":"2.0","id":4e0,"result":{}}`,
		`{"jsonrpc":"2.0","id":4,"id":4,"result":{}}`,
		`{"jsonrpc":"2.0","id":4,"result":{"id":4}}`,
		`{"jsonrpc":"2.0","id":4,"result":{"nested":[{"id":"\u0034"}]}}`,
		`{"jsonrpc":"2.0","id":4,"result":{"4":"value"}}`,
		`{"jsonrpc":"2.0","id":4,"result":{},"_meta":{"value":4}}`,
		`{"jsonrpc":"2.0","id":4,"error":{"code":4}}`,
		`{"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{"id":4}}`,
	} {
		if _, err := g.rpcResult([]byte(body), 4); err == nil {
			t.Errorf("unsafe envelope accepted: %s", body)
		}
	}
	const honest = `{"jsonrpc":"2.0","id":4,"result":{"id":5}}`
	if result, err := g.rpcResult([]byte(honest), 4); err != nil || string(result["id"]) != "5" {
		t.Error("honest envelope rejected")
	}
	if _, err := (responseGuard{token: "4"}).rpcResult([]byte(honest), 4); err == nil {
		t.Error("raw bearer check bypassed")
	}
}

func TestExternalCutCreateFollowedBy429KeepsPriorReceipt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		v      gatewayworld.Variant
		reason string
		prior  bool
	}{
		{"success", gatewayworld.Variant{}, "", false},
		{"502", gatewayworld.Variant{MutationHTTP: 502}, "API_ERROR", false},
		{"timeout", gatewayworld.Variant{MutationHTTP: 408}, "API_ERROR", false},
		{"429", gatewayworld.Variant{MutationHTTP: 429}, "API_RATE_LIMITED", true},
		{"rate", gatewayworld.Variant{Reject: "rate_limited"}, "API_RATE_LIMITED", true},
		{"denied", gatewayworld.Variant{Reject: "forbidden"}, "AUTH_FAILED", true},
		{"invalid", gatewayworld.Variant{Reject: "invalid"}, "API_ERROR", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x, r := newLedger(t)
			dir := intent.Dir(r.StateDir())
			input := doc{"name": "one"}
			x.Configure(gatewayworld.Variant{Ledger: true, MutationFault: gatewayworld.Drop})
			h, args := ledgerPreview(t, r, "create", input)
			if _, bad := h(t.Context(), args); !bad {
				t.Fatal("expected interruption")
			}
			old := intent.Pending(dir)
			if len(old) != 1 {
				t.Fatal("missing prior receipt")
			}
			tc.v.Ledger = true
			x.Configure(tc.v)
			h, args = ledgerPreview(t, r, "create", input)
			text, bad := h(t.Context(), args)
			pending := intent.Pending(dir)
			if x.Snapshot().Mutations != 2 || bad != (tc.reason != "") {
				t.Fatal("unexpected retry")
			}
			if !bad {
				if len(pending) != 0 {
					t.Fatal("success did not settle")
				}
				return
			}
			if parseDoc(t, text)["reason"] != tc.reason || len(pending) != 1 || (pending[0].ID == old[0].ID) != tc.prior {
				t.Fatal("incorrect receipt after retry")
			}
			text, _ = h(t.Context(), doc{"name": "one", "project_id": gatewayworld.A})
			if !strings.Contains(text, "interrupted") || !strings.Contains(text, pending[0].ID) {
				t.Fatal("missing interruption on next preview")
			}
		})
	}
}

func TestModulePreviewCaller(t *testing.T) {
	for _, mode := range []string{"refresh", "key", "secret", "account", "file", "env"} {
		t.Run(mode, func(t *testing.T) {
			x, _ := newLedgerModule(t, "api.cloud.ru", ledger(t))
			key, secret, sa := "key-canary", profileSecret, "sa-canary"
			const ref = "EVO_MODULE_LEDGER_TOKEN"
			var file string
			switch mode {
			case "env":
			case "file":
				dir, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				file = filepath.Join(dir, ref)
				mustWrite(t, file, []byte(x.creds.value))
				x.tokens = FileTokenSource{Dir: dir}
			default:
				x.tokens = ProfileResolver(func() (ProfileTokenSource, string, error) {
					return func(context.Context) (auth.Token, error) { return auth.Token{Value: x.Token(gatewayworld.S1)}, nil }, ProfileFingerprint(sa, key, secret), nil
				})
			}
			_, ops, err := x.register()
			if err != nil {
				t.Fatal(err)
			}
			r, err := NewTestRegistry(func(map[string]any) (*engine.Engine, error) {
				e := &engine.Engine{}
				e.Config.ProjectID, e.Config.KeyID, e.Config.Secret, e.Config.ServiceAccountID = gatewayworld.A, key, secret, sa
				return e, nil
			}, ops)
			if err != nil {
				t.Fatal(err)
			}
			r.SetStateDir(t.TempDir())
			tl, _ := r.Lookup("ledger_entry_update")
			fp, err := tl.Decl.Op.CallerFingerprint(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			args := doc{"project_id": gatewayworld.A, "id": gatewayworld.X, "active": false}
			preview, _ := tl.Handler(t.Context(), args)
			args["preview_id"] = parseDoc(t, preview)["preview_id"]
			if args["preview_id"] == nil {
				t.Fatalf("missing preview %s", preview)
			}
			args["confirmed"] = true
			switch mode {
			case "refresh":
				x.Refresh(gatewayworld.S1)
			case "key":
				key += "2"
			case "secret":
				secret += "2"
			case "account":
				sa += "2"
			case "file":
				x.Refresh(gatewayworld.S1)
				mustWrite(t, file, []byte(x.Token(gatewayworld.S1)))
			case "env":
				x.Refresh(gatewayworld.S1)
				t.Setenv(ref, x.Token(gatewayworld.S1))
			}
			text, bad := tl.Handler(t.Context(), args)
			for _, v := range []string{fp, profileSecret, x.creds.value, x.Token(gatewayworld.S1)} {
				if strings.Contains(preview+text, v) {
					t.Fatal("credentials in response")
				}
			}
			if mode == "refresh" {
				if bad || x.Snapshot().Mutations != 1 {
					t.Fatalf("refresh lost approval: %s", text)
				}
			} else if !bad || parseDoc(t, text)["status"] != "confirmation_required" || x.Snapshot().Mutations != 0 {
				t.Fatalf("expected fresh approval: %s", text)
			}
		})
	}
}

func TestCallerRotationBetweenPlanAndDispatch(t *testing.T) {
	x, r := newLedger(t)
	tl, _ := r.Lookup("ledger_entry_create")
	h, args := ledgerPreview(t, r, "create", doc{"name": "one"})
	send := tl.Decl.Op.Send
	tl.Decl.Op.Send = func(ctx context.Context, args doc, begin func() error) (string, bool) {
		x.Refresh(gatewayworld.S1)
		t.Setenv("EVO_MODULE_LEDGER_TOKEN", x.Token(gatewayworld.S1))
		return send(ctx, args, begin)
	}
	text, bad := h(t.Context(), args)
	if !bad || parseDoc(t, text)["reason"] != "CONFIRMATION_REQUIRED" || x.Snapshot().AuthChecks != 0 || len(intent.Pending(intent.Dir(r.StateDir()))) != 0 {
		t.Fatal("credential changed before dispatch")
	}
}

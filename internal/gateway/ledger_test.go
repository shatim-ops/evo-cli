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
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/auth"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

func newLedger(t *testing.T) (*bench, *tools.Registry) {
	t.Helper()
	return newLedgerModule(t, "example.invalid", ledger(t))
}

func newLedgerModule(t *testing.T, host string, b []byte) (*bench, *tools.Registry) {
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
	r, err := tools.NewWithExternal(nil, ops)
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

func ledgerPreview(t *testing.T, r *tools.Registry, verb string, args map[string]any) (tools.Handler, map[string]any) {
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
		{"read back", gatewayworld.Variant{ReadFault: gatewayworld.Drop}, "", 1, 1, 0},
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
		{"delete", "deleted", map[string]any{"id": "e-1"}},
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
	s := mcp.NewWithRegistry(r, core)
	s.SetReadOnly()
	if err := s.SetToolsets([]string{"ledger"}); err != nil {
		t.Fatal(err)
	}
	listed := string(encode(t, s.ListTools()))
	for _, tl := range r.Tools() {
		if !tl.Decl.External {
			continue
		}
		if strings.Contains(listed, tl.Name) == tl.Mutating {
			t.Errorf("visibility %s", tl.Name)
		}
		if !tl.Mutating {
			continue
		}
		in := `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}
{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tl.Name + `","arguments":{"confirmed":true}}}
`
		var buf bytes.Buffer
		if err := s.RunContext(t.Context(), strings.NewReader(in), &buf); err != nil || !strings.Contains(buf.String(), "USAGE") {
			t.Fatal(err, buf.String())
		}
	}
	if x.Snapshot().AuthChecks != 0 {
		t.Fatal(x.Snapshot())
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
				x.tokens = ProfileTokenSource(func(context.Context) (auth.Token, error) {
					return auth.Token{}, clerrors.New(clerrors.CodeAuthFailed, "private-test-value", "")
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
			if !strings.Contains(text, "deletion_requested") || !strings.Contains(text, "ledger_entry_get") || x.Snapshot().ToolCalls != 4 {
				t.Fatal(text, x.Snapshot())
			}
			continue
		}
		if len(intent.Pending(intent.Dir(r.StateDir()))) != 1 {
			t.Fatal(text)
		}
		text, bad = h(t.Context(), args)
		if !bad || !strings.Contains(text, "NOT_FOUND") || x.Snapshot().Mutations != 1 || len(intent.Pending(intent.Dir(r.StateDir()))) != 0 {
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
	s := mcp.NewWithRegistry(r, core)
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
		{"delete", "deleted", map[string]any{"id": "e-1"}},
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

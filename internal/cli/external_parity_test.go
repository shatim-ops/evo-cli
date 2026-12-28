// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/gateway"
	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// Use the same manifest and registry as the wire tests. Capture validated
// inputs at the handler boundary, independently of the TLS provider.
type ledgerFixture struct {
	ops           []tools.ExternalOp
	reads, writes int
	sent          map[string]any
	reason        string
}

func parityLedger(t *testing.T) *ledgerFixture {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "gateway", "testdata", "ledger.json"))
	if err != nil {
		t.Fatal(err)
	}
	var mod gateway.Module
	if err := json.Unmarshal(data, &mod.Manifest); err != nil {
		t.Fatal(err)
	}
	mod.ManifestSHA256 = strings.Repeat("a", 64)
	setupCLI(t)
	t.Setenv("CLOUDRU_PROJECT_ID", gatewayworld.A)
	saved, lang := mountModules, i18n.Lang()
	t.Cleanup(func() { mountModules = saved; i18n.SetLang(lang) })
	i18n.SetLang(i18n.EN)
	f := &ledgerFixture{}
	for _, op := range mod.Tools {
		e := mod.Declaration(op)
		e.TokenSource = "env"
		if e.Kind == "mutation" {
			e.CallerFingerprint = func(context.Context) (string, error) { return "fixture", nil }
			e.Plan = func(ctx context.Context, args map[string]any) (map[string]any, error) {
				if e.MutationKind == "create" {
					return nil, nil
				}
				f.reads++
				if args["id"] == "missing" {
					return nil, clerrors.New(clerrors.CodeNotFound, "missing", "")
				}
				return map[string]any{"id": args["id"], "name": "old"}, nil
			}
			e.Send = func(ctx context.Context, args map[string]any, begin func() error) (string, bool) {
				if err := begin(); err != nil {
					t.Fatal(err)
				}
				if err := httpretry.NoteWriteStrict(ctx); err != nil {
					return tools.ErrResult(err), true
				}
				f.writes++
				f.sent = maps.Clone(args)
				if f.reason != "" {
					if f.reason == clerrors.CodeAPIError {
						return gateway.ExternalRefusal("refused"), true
					}
					if f.reason == clerrors.ReasonInterrupted {
						return tools.ErrResult(context.Canceled), true
					}
					return tools.ErrResult(clerrors.New(f.reason, "failed", "")), true
				}
				status := map[string]string{"create": "created", "update": "updated", "action": "accepted", "delete": "deletion_requested"}[e.MutationKind]
				return fmt.Sprintf(`{"status":%q,"id":"X"}`, status), false
			}
		} else {
			e.Handler = func(ctx context.Context, args map[string]any) (string, bool) {
				f.reads++
				f.sent = maps.Clone(args)
				if e.Kind == "list" {
					return `{"module_answer":{"items":[]},"_untrusted":["module_answer"]}`, false
				}
				return `{"module_answer":{"id":"X","name":"one"},"_untrusted":["module_answer"]}`, false
			}
		}
		f.ops = append(f.ops, e)
	}
	mountModules = func(_, _ string, _ gateway.Namespace, _ gateway.TokenSource) (gateway.Result, []tools.ExternalRead, error) {
		return gateway.Result{Modules: []gateway.Module{mod}}, f.ops, nil
	}
	return f
}

func (f *ledgerFixture) stdio(t *testing.T, name string, args map[string]any, consent bool) (map[string]any, bool) {
	t.Helper()
	srv, err := moduleServer([]string{gatewayworld.A}, f.ops)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.SetToolsets([]string{"ledger"}); err != nil {
		t.Fatal(err)
	}
	parseReply := func(line string) (map[string]any, bool) {
		var reply struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct{ Text string }
			}
		}
		var obj map[string]any
		if json.Unmarshal([]byte(line), &reply) != nil || len(reply.Result.Content) != 1 || json.Unmarshal([]byte(reply.Result.Content[0].Text), &obj) != nil {
			t.Fatal(line)
		}
		return obj, reply.Result.IsError
	}
	runSession := func(calls ...map[string]any) []string {
		var b strings.Builder
		b.WriteString(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}` + "\n")
		for i, c := range calls {
			data, _ := json.Marshal(c)
			fmt.Fprintf(&b, `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":%s}`+"\n", i+1, data)
		}
		var buf bytes.Buffer
		if err := srv.RunContext(t.Context(), strings.NewReader(b.String()), &buf); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		if len(lines) != len(calls)+1 {
			t.Fatalf("unexpected stdio lines %d: %s", len(lines), buf.String())
		}
		return lines[1:]
	}
	first := runSession(map[string]any{"name": name, "arguments": args})
	out, isErr := parseReply(first[0])
	if consent && out["status"] == "confirmation_required" {
		if out["preview_id"] == nil || out["preview"] == nil {
			t.Fatal(out)
		}
		// Reuse the same persistent MCP server session with the issued preview_id.
		confirmArgs := maps.Clone(args)
		confirmArgs["preview_id"], confirmArgs["confirmed"] = out["preview_id"], true
		// Issue preview + confirm inside a single persistent RunContext session.
		// Because preview_id is bound to the server session, confirm on the same srv succeeds.
		second := runSession(map[string]any{"name": name, "arguments": confirmArgs})
		out, isErr = parseReply(second[0])
	}
	return out, isErr
}

func ledgerCLI(t *testing.T, argv []string, extra ...string) (int, string, string) {
	t.Helper()
	args := []string{"--modules", "catalog", "--module-token-source", "env", "--project-id", gatewayworld.A, "--json"}
	code, out, diag := runCLI(t, "", append(append(args, argv...), extra...)...)
	if code == 0 && !json.Valid([]byte(out)) {
		t.Fatalf("%d: stdout=%q stderr=%q", code, out, diag)
	}
	return code, out, diag
}

func TestParity_ExternalMutation(t *testing.T) {
	f := parityLedger(t)
	for _, e := range f.ops {
		t.Run(e.Verb, func(t *testing.T) {
			a := map[string]any{"project_id": gatewayworld.A}
			tree := []string{"ledger", e.Verb}
			switch e.Verb {
			case "entry-list":
				a["limit"] = 1
				tree = append(tree, "--limit", "1")
			case "entry-create":
				a["name"] = "one"
				a["tags"] = []any{"x,y", "z"}
				tree = append(tree, "--name", "one", "--tags", "x,y", "--tags", "z")
			default:
				a["id"] = "X"
				tree = append(tree, "X")
				if e.Verb == "entry-update" {
					a["amount"] = 17
					a["active"] = false
					tree = append(tree, "--amount", "17", "--active=false")
				}
			}
			raw, _ := json.Marshal(a)
			generic := []string{"tools", "call", e.Name, "--args-json", string(raw)}
			check := func() {
				got, _ := json.Marshal(f.sent)
				if !bytes.Equal(got, raw) {
					t.Fatalf("arguments %s want %s", got, raw)
				}
				f.sent = nil
			}
			if e.Kind == "mutation" {
				preObj, preErr := f.stdio(t, e.Name, a, false)
				if !preErr || preObj["status"] != "confirmation_required" {
					t.Fatalf("preview isError=%v obj=%#v", preErr, preObj)
				}
				preview := preObj["preview"]
				expected, _ := json.Marshal(preview)
				for _, argv := range [][]string{tree, generic} {
					code, stdout, stderr := ledgerCLI(t, argv, "--dry-run")
					var obj struct {
						Status  string
						Preview struct {
							Details struct {
								Preview   map[string]any
								PreviewID string `json:"preview_id"`
							}
						}
					}
					if code != 0 || json.Unmarshal([]byte(stdout), &obj) != nil || obj.Status != "dry_run" || obj.Preview.Details.PreviewID == "" {
						t.Fatalf("dry-run code=%d stdout=%q stderr=%q", code, stdout, stderr)
					}
					got, _ := json.Marshal(obj.Preview.Details.Preview)
					if preview == nil || !bytes.Equal(expected, got) {
						t.Errorf("preview mismatch %s vs %s", expected, stdout)
					}
				}
			}
			out, isErr := f.stdio(t, e.Name, a, true)
			if isErr {
				t.Fatalf("stdio %s unexpected isError: %#v", e.Name, out)
			}
			check()
			for _, argv := range [][]string{tree, generic} {
				// Each surface starts with the same empty receipt directory.
				t.Chdir(t.TempDir())
				code, stdout, stderr := ledgerCLI(t, argv, "--yes")
				if code != 0 {
					t.Fatalf("%d: stdout=%q stderr=%q", code, stdout, stderr)
				}
				check()
				if status, ok := out["status"].(string); ok && !strings.Contains(stdout, status) {
					t.Fatalf("missing status %q in stdout=%q stderr=%q", status, stdout, stderr)
				}
				if e.MutationKind == "delete" {
					before := f.writes
					code, stdout, stderr = ledgerCLI(t, argv, "--yes")
					if code != 3 || !strings.Contains(stdout, `"interrupted"`) || !strings.Contains(stderr, "CONFIRMATION_REQUIRED") || f.writes != before {
						t.Fatalf("unsafe repeat: exit %d, stdout=%q stderr=%q", code, stdout, stderr)
					}
				}
			}
		})
	}
}

func TestParity_ExternalOutcomes(t *testing.T) {
	// Cover every B.3.8 exit code & reason across native CLI, tools call, and MCP stdio
	// (including INTERRUPTED -> exit 130, early vs post-send, and explicit isError/stdout/stderr).
	for _, tc := range []struct {
		name       string
		code       int
		reason, id string
		approve    bool
		wantWrites int
	}{
		{"usage_invalid_arg", 1, "USAGE", "", true, 0},
		{"confirmation_required", 3, "CONFIRMATION_REQUIRED", "X", false, 0},
		{"not_found_preflight", 4, "NOT_FOUND", "missing", true, 0},
		{"config_invalid", 2, "CONFIG_INVALID", "X", true, 1},
		{"api_unreachable", 1, "API_UNREACHABLE", "X", true, 1},
		{"auth_failed", 2, "AUTH_FAILED", "X", true, 1},
		{"api_error", 5, "API_ERROR", "X", true, 1},
		{"api_rate_limited", 5, "API_RATE_LIMITED", "X", true, 1},
		{"interrupted_130", 130, "INTERRUPTED", "X", true, 1},
		{"success_0", 0, "", "X", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := parityLedger(t)
			f.reason = tc.reason
			a := map[string]any{"project_id": gatewayworld.A, "id": tc.id}
			out, isErr := f.stdio(t, "ledger_entry_update", a, tc.approve)
			if tc.code == 0 {
				if isErr || out["status"] != "updated" {
					t.Fatalf("stdio success: isErr=%v out=%#v", isErr, out)
				}
			} else if tc.code == 3 {
				if !isErr || out["status"] != "confirmation_required" || out["preview"] == nil {
					t.Fatalf("stdio confirm: isErr=%v out=%#v", isErr, out)
				}
			} else if !isErr || out["reason"] != tc.reason {
				t.Fatalf("stdio %s: isErr=%v out=%#v", tc.reason, isErr, out)
			}
			if f.writes != tc.wantWrites {
				t.Fatalf("stdio %s writes=%d want %d", tc.name, f.writes, tc.wantWrites)
			}
			for _, argv := range [][]string{{"ledger", "entry-update", tc.id}, {"tools", "call", "ledger_entry_update", "--arg", "id=" + tc.id}} {
				t.Chdir(t.TempDir())
				f.writes = 0
				runArgs := append([]string{}, argv...)
				if tc.approve {
					runArgs = append(runArgs, "--yes")
				}
				code, stdout, stderr := ledgerCLI(t, runArgs)
				if code != tc.code {
					t.Errorf("%s code=%d want %d (stdout=%q stderr=%q)", tc.name, code, tc.code, stdout, stderr)
				}
				if f.writes != tc.wantWrites {
					t.Errorf("%s writes=%d want %d", tc.name, f.writes, tc.wantWrites)
				}
				if tc.code == 0 {
					if !strings.Contains(stdout, `"updated"`) {
						t.Errorf("%s missing updated in stdout=%q", tc.name, stdout)
					}
				} else {
					var errDoc map[string]any
					if json.Unmarshal([]byte(stdout), &errDoc) != nil && !strings.Contains(stdout+stderr, tc.reason) {
						t.Errorf("%s missing reason %s in stdout=%q stderr=%q", tc.name, tc.reason, stdout, stderr)
					}
					if !strings.Contains(stdout+stderr, tc.reason) {
						t.Errorf("%s missing reason %s", tc.name, tc.reason)
					}
				}
			}
		})
	}
}

func TestExternalDryRunSendsNothing(t *testing.T) {
	f := parityLedger(t)
	checked := 0
	for _, e := range f.ops {
		if e.Kind != "mutation" {
			continue
		}
		checked++
		args := []string{"ledger", e.Verb}
		if e.MutationKind == "create" {
			args = append(args, "--name", "new")
		} else {
			args = append(args, "X")
		}
		before := f.reads
		code, stdout, stderr := ledgerCLI(t, args, "--dry-run")
		if code != 0 || f.writes != 0 || f.reads-before > 1 || !strings.Contains(stdout, e.Name) {
			t.Fatalf("%s %d stdout=%q stderr=%q", e.Name, code, stdout, stderr)
		}
	}
	if checked != 4 {
		t.Fatalf("checked %d mutating ops, want 4", checked)
	}
}

func TestParity_ExternalSecretFiles(t *testing.T) {
	f := parityLedger(t)
	const secret = "private-test-value"
	for _, argv := range [][]string{{"ledger", "entry-create", "--name", "one"}, {"tools", "call", "ledger_entry_create", "--arg", "name=one"}} {
		args := append([]string{"--modules", "catalog", "--module-token-source", "env", "--project-id", gatewayworld.A, "--json"}, argv...)
		args = append(args, "--access-code-file", "-", "--yes")
		code, out, diag := runCLI(t, secret+"\n", args...)
		if code != 0 || f.sent["access_code"] != secret || strings.Contains(out+diag, secret) {
			t.Fatalf("secret input failure, exit %d", code)
		}
		f.sent = nil
	}
}

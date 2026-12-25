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
			e.Send = func(ctx context.Context, args map[string]any) (string, bool) {
				if err := httpretry.NoteWriteStrict(ctx); err != nil {
					return tools.ErrResult(err), true
				}
				f.writes++
				f.sent = maps.Clone(args)
				if f.reason != "" {
					if f.reason == clerrors.CodeAPIError {
						return tools.ExternalRefusal("refused"), true
					}
					return tools.ErrResult(clerrors.New(f.reason, "failed", "")), true
				}
				status := map[string]string{"create": "created", "update": "updated", "action": "accepted", "delete": "deleted"}[e.MutationKind]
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

func (f *ledgerFixture) stdio(t *testing.T, name string, args map[string]any, consent bool) map[string]any {
	t.Helper()
	srv, err := moduleServer([]string{gatewayworld.A}, f.ops)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.SetToolsets([]string{"ledger"}); err != nil {
		t.Fatal(err)
	}
	call := func() map[string]any {
		data, _ := json.Marshal(map[string]any{"name": name, "arguments": args})
		in := `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}
{"jsonrpc":"2.0","id":1,"method":"tools/call","params":` + string(data) + "}\n"
		var buf bytes.Buffer
		if err := srv.RunContext(t.Context(), strings.NewReader(in), &buf); err != nil {
			t.Fatal(err)
		}
		_, line, _ := strings.Cut(buf.String(), "\n")
		var reply struct {
			Result struct{ Content []struct{ Text string } }
		}
		var obj map[string]any
		if json.Unmarshal([]byte(line), &reply) != nil || len(reply.Result.Content) != 1 || json.Unmarshal([]byte(reply.Result.Content[0].Text), &obj) != nil {
			t.Fatal(line)
		}
		return obj
	}
	out := call()
	if consent && out["status"] == "confirmation_required" {
		if out["preview_id"] == nil || out["preview"] == nil {
			t.Fatal(out)
		}
		args = maps.Clone(args)
		args["preview_id"], args["confirmed"] = out["preview_id"], true
		out = call()
	}
	return out
}

func ledgerCLI(t *testing.T, argv []string, extra ...string) (int, string) {
	t.Helper()
	args := []string{"--modules", "catalog", "--module-token-source", "env", "--project-id", gatewayworld.A, "--json"}
	code, out, diag := runCLI(t, "", append(append(args, argv...), extra...)...)
	if code == 0 && !json.Valid([]byte(out)) {
		t.Fatalf("%d: %s %s", code, out, diag)
	}
	return code, out + diag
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
				preview := f.stdio(t, e.Name, a, false)["preview"]
				expected, _ := json.Marshal(preview)
				for _, argv := range [][]string{tree, generic} {
					code, text := ledgerCLI(t, argv, "--dry-run")
					var obj struct {
						Status  string
						Preview struct {
							Details struct {
								Preview   map[string]any
								PreviewID string `json:"preview_id"`
							}
						}
					}
					if code != 0 || json.Unmarshal([]byte(text), &obj) != nil || obj.Status != "dry_run" || obj.Preview.Details.PreviewID == "" {
						t.Fatal(text)
					}
					got, _ := json.Marshal(obj.Preview.Details.Preview)
					if preview == nil || !bytes.Equal(expected, got) {
						t.Errorf("preview mismatch %s vs %s", expected, text)
					}
				}
			}
			out := f.stdio(t, e.Name, a, true)
			check()
			for _, argv := range [][]string{tree, generic} {
				code, text := ledgerCLI(t, argv, "--yes")
				if code != 0 {
					t.Fatalf("%d: %s", code, text)
				}
				check()
				if status, ok := out["status"].(string); ok && !strings.Contains(text, status) {
					t.Fatal(text)
				}
			}
		})
	}
}

func TestParity_ExternalOutcomes(t *testing.T) {
	for _, tc := range []struct {
		code       int
		reason, id string
		approve    bool
	}{
		{1, "USAGE", "", true}, {3, "CONFIRMATION_REQUIRED", "X", false}, {4, "NOT_FOUND", "missing", true},
		{2, "CONFIG_INVALID", "X", true}, {1, "API_UNREACHABLE", "X", true}, {2, "AUTH_FAILED", "X", true}, {5, "API_ERROR", "X", true}, {5, "API_RATE_LIMITED", "X", true},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			f := parityLedger(t)
			f.reason = tc.reason
			a := map[string]any{"project_id": gatewayworld.A, "id": tc.id}
			out := f.stdio(t, "ledger_entry_update", a, tc.approve)
			if tc.code == 3 {
				if out["status"] != "confirmation_required" || out["preview"] == nil {
					t.Fatal(out)
				}
			} else if out["reason"] != tc.reason {
				t.Fatal(out)
			}
			for _, argv := range [][]string{{"ledger", "entry-update", tc.id}, {"tools", "call", "ledger_entry_update", "--arg", "id=" + tc.id}} {
				// Isolate pending records after an indeterminate send.
				t.Chdir(t.TempDir())
				if tc.approve {
					argv = append(argv, "--yes")
				}
				code, text := ledgerCLI(t, argv)
				if code != tc.code || !strings.Contains(text, tc.reason) {
					t.Errorf("%s %d %s", tc.reason, code, text)
				}
			}
		})
	}
}

func TestExternalDryRunSendsNothing(t *testing.T) {
	f := parityLedger(t)
	for _, e := range f.ops {
		if e.Kind != "mutation" {
			continue
		}
		args := []string{"ledger", e.Verb}
		if e.MutationKind == "create" {
			args = append(args, "--name", "new")
		} else {
			args = append(args, "X")
		}
		before := f.reads
		code, text := ledgerCLI(t, args, "--dry-run")
		if code != 0 || f.writes != 0 || f.reads-before > 1 || !strings.Contains(text, e.Name) {
			t.Fatalf("%s %d %s", e.Name, code, text)
		}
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

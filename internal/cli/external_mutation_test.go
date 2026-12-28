// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

func sampleCommandOp(send tools.Handler) tools.ExternalOp {
	return tools.ExternalOp{
		External: true, Group: "sample", Module: "sample", Name: "sample_create", Verb: "create",
		CallerFingerprint: func(context.Context) (string, error) { return "fixture", nil },
		Kind:              "mutation", MutationKind: "create", ObjectKind: "widget", Version: "1",
		ManifestSHA256: strings.Repeat("a", 64), Address: "https://example.invalid",
		TokenSource: "file", ProjectProof: "object", ReadAfter: "sample_get",
		Cost: "unknown", EffectsEN: "Creates", EffectsRU: "Создаёт",
		GroupHelpEN: "Widgets", GroupHelpRU: "Объекты", DescriptionEN: "Create", DescriptionRU: "Создать",
		SecretArgs: []string{"code"}, ObjectArgs: []string{"settings"},
		InputSchema: map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
			"project_id": map[string]any{"type": "string", "format": "uuid"},
			"tags":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"code":       map[string]any{"type": "string"}, "settings": map[string]any{"type": "object"},
			"enabled": map[string]any{"type": "boolean"},
			"size":    map[string]any{"type": "integer", "minimum": 1, "maximum": 9007199254740991},
		}},
		Plan: func(context.Context, map[string]any) (map[string]any, error) { return nil, nil },
		Send: func(ctx context.Context, args map[string]any, begin func() error) (string, bool) {
			if err := begin(); err != nil {
				panic(err)
			}
			return send(ctx, args)
		}, ValidateArgs: func(map[string]any) error { return nil }}
}

func sampleLeaf(t *testing.T, send tools.Handler) (*cobra.Command, tools.Tool, *tools.Registry) {
	t.Helper()
	op := sampleCommandOp(send)
	r, err := tools.NewWithExternal(nil, []tools.ExternalOp{op})
	if err != nil {
		t.Fatal(err)
	}
	r.SetStateDir(t.TempDir())
	tl, _ := r.Lookup(op.Name)
	cmd := newTreeLeaf(r, treeCmd{CLISpec: tl.CLI, Tool: tl.Name}, tl)
	cmd.SetContext(withRegistry(t.Context(), r))
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	return cmd, tl, r
}

func sampleFlags(t *testing.T, cmd *cobra.Command, tl tools.Tool, flags ...string) (map[string]any, error) {
	t.Helper()
	if err := cmd.ParseFlags(flags); err != nil {
		return nil, err
	}
	c := treeCmd{CLISpec: tl.CLI, Tool: tl.Name}
	return treeArgs(cmd, c, tl, nil, c.flagArgs(tl), nil)
}

func TestExternalArrayWithComma(t *testing.T) {
	cmd, tl, _ := sampleLeaf(t, func(context.Context, map[string]any) (string, bool) { panic("send") })
	a, err := sampleFlags(t, cmd, tl, "--tags", "a,b", "--tags", "c", "--settings", `{"x":9007199254740993}`, "--size", "9007199254740991")
	if err != nil {
		t.Fatal(err)
	}
	tags, _ := a["tags"].([]any)
	if !slices.Equal(tags, []any{"a,b", "c"}) || a["settings"].(map[string]any)["x"] != json.Number("9007199254740993") || a["size"] != json.Number("9007199254740991") {
		t.Fatalf("lost values: %v", a)
	}
	for _, source := range []string{"pair", "json"} {
		raw := ""
		var pairs []string
		if source == "pair" {
			pairs = []string{"size=9007199254740991"}
		} else {
			raw = `{"size":9007199254740991}`
		}
		got, err := buildToolArgs(tl, "", raw, pairs)
		if err != nil || got["size"] != json.Number("9007199254740991") {
			t.Errorf("%s: %v %v", source, got, err)
		}
	}
}

func TestExternalSecretOnlyFromFile(t *testing.T) {
	cmd, tl, _ := sampleLeaf(t, func(context.Context, map[string]any) (string, bool) { panic("send") })
	if cmd.Flags().Lookup("code") != nil || cmd.Flags().Lookup("code-file") == nil {
		t.Fatal("unsafe secret flag")
	}
	for _, pair := range []string{"code=never-print", "size=never-print", `settings={"password":"never-print"}`} {
		if _, err := buildToolArgs(tl, "", "", []string{pair}); err == nil || strings.Contains(err.Error(), "never-print") {
			t.Errorf("unsafe error %v", err)
		}
	}
	if _, err := buildToolArgs(tl, "", `{"code":"never-print"}`, nil); err == nil || strings.Contains(err.Error(), "never-print") {
		t.Errorf("unsafe JSON %v", err)
	}
	if _, err := sampleFlags(t, cmd, tl, "--enabled=never-print"); err == nil || strings.Contains(err.Error(), "never-print") || !strings.Contains(err.Error(), "enabled") {
		t.Errorf("unsafe boolean error %v", err)
	}
	cmd, tl, _ = sampleLeaf(t, func(context.Context, map[string]any) (string, bool) { panic("send") })
	file := filepath.Join(t.TempDir(), "settings")
	if err := os.WriteFile(file, []byte(`{"code":"never-print"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := buildToolArgs(tl, file, "", nil); err == nil || strings.Contains(err.Error(), "never-print") {
		t.Error("secret bypassed the dedicated file flag")
	}
	if err := os.WriteFile(file, []byte(`{"x":1.20}`), 0600); err != nil {
		t.Fatal(err)
	}
	cmd.SetIn(strings.NewReader("one\ntwo\n"))
	a, err := sampleFlags(t, cmd, tl, "--code-file", "-", "--settings-file", file)
	if err != nil || a["code"] != "one\ntwo" || a["settings"].(map[string]any)["x"] != json.Number("1.20") {
		t.Fatalf("file or stdin: %v", err)
	}
}

func TestExternalListTable(t *testing.T) {
	var b bytes.Buffer
	err := renderAnswer(output.NewWithWriter(&b, output.ModePlain, false), &b, `{"module_answer":{"items":[{"id":"a","name":"one"}],"next_page_token":"page2"},"_untrusted":["module_answer"]}`, tableView{})
	if err != nil || !strings.Contains(b.String(), "NAME") || !strings.HasSuffix(strings.TrimSpace(b.String()), "\nnext_page_token: page2") {
		t.Fatalf("table: %s %v", b.String(), err)
	}
}

func TestExternalYesDoesNotAnswerInterrupted(t *testing.T) {
	prev, js, dry := flagYes, flagJSON, flagDryRun
	defer func() { flagYes, flagJSON, flagDryRun = prev, js, dry }()
	flagYes, flagJSON, flagDryRun = true, true, false
	sent := 0
	cmd, tl, r := sampleLeaf(t, func(ctx context.Context, a map[string]any) (string, bool) {
		if err := httpretry.NoteWriteStrict(ctx); err != nil {
			t.Fatal(err)
		}
		sent++
		return `{"error":"cut","reason":"API_UNREACHABLE"}`, true
	})
	root := t.TempDir()
	r.SetStateDir(root)
	for _, code := range []int{1, 3} {
		_, err := invokeTool(cmd.Context(), cmd, tl, map[string]any{"project_id": "00000000-0000-0000-0000-000000000001"}, true, toolHints{})
		if clerrors.ExitCode(err) != code || sent != 1 || len(intent.Pending(intent.Dir(root))) != 1 {
			t.Fatalf("want %d, got %v, sent %d", code, err, sent)
		}
	}
}

func TestExternalFileReadOnce(t *testing.T) {
	prev, js, dry := flagYes, flagJSON, flagDryRun
	defer func() { flagYes, flagJSON, flagDryRun = prev, js, dry }()
	flagYes, flagJSON, flagDryRun = true, true, false
	path := filepath.Join(t.TempDir(), "value")
	if err := os.WriteFile(path, []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	plans, sends := 0, 0
	cmd, tl, _ := sampleLeaf(t, func(ctx context.Context, args map[string]any) (string, bool) {
		if args["code"] != "first" || httpretry.NoteWriteStrict(ctx) != nil {
			t.Fatal("send changed after preview")
		}
		sends++
		return `{"status":"created","id":"a"}`, false
	})
	tl.Decl.Op.Plan = func(ctx context.Context, args map[string]any) (map[string]any, error) {
		if args["code"] != "first" {
			t.Fatal("preview changed")
		}
		plans++
		return nil, os.WriteFile(path, []byte("second"), 0600)
	}
	args, err := sampleFlags(t, cmd, tl, "--code-file", path)
	if err != nil {
		t.Fatal(err)
	}
	args["project_id"] = "00000000-0000-0000-0000-000000000001"
	if _, err := invokeTool(cmd.Context(), cmd, tl, args, true, toolHints{}); err != nil || plans != 2 || sends != 1 {
		t.Fatalf("calls %d/%d, err %v", plans, sends, err)
	}
}

func TestExternalLegacyJSON(t *testing.T) {
	tl := tools.Tool{Decl: tools.Decl{External: true, Op: &tools.ExternalRead{}}}
	if err := mergeJSONArgs(tl, map[string]any{}, []byte(`{"id":1e400}`), "--args-json"); err == nil || !strings.Contains(err.Error(), "--args-json") {
		t.Fatalf("legacy parse error changed: %v", err)
	}
}

func TestExternalYesAfterUnsentRetry(t *testing.T) {
	prev, js, dry := flagYes, flagJSON, flagDryRun
	defer func() { flagYes, flagJSON, flagDryRun = prev, js, dry }()
	flagYes, flagJSON, flagDryRun = true, true, false
	for _, failure := range []string{"discovery", "budget"} {
		t.Run(failure, func(t *testing.T) {
			attempts := 0
			cmd, tl, r := sampleLeaf(t, func(ctx context.Context, _ map[string]any) (string, bool) {
				attempts++
				if attempts == 1 {
					if err := httpretry.NoteWriteStrict(ctx); err != nil {
						t.Fatal(err)
					}
				}
				return `{"error":"cut","reason":"API_UNREACHABLE"}`, true
			})
			root := t.TempDir()
			r.SetStateDir(root)
			args := func() map[string]any { return map[string]any{"project_id": "00000000-0000-0000-0000-000000000001"} }
			yes := func() int {
				_, err := invokeTool(cmd.Context(), cmd, tl, args(), true, toolHints{})
				return clerrors.ExitCode(err)
			}
			if yes() != 1 || attempts != 1 {
				t.Fatal("missing initial interruption")
			}
			ctx := tools.WithConsentSession(cmd.Context(), "mcp:sample")
			preview, failed := tl.Handler(ctx, args())
			var obj map[string]any
			if !failed || json.Unmarshal([]byte(preview), &obj) != nil || obj["interrupted"] == nil || obj["preview_id"] == nil {
				t.Fatal("no interrupted preview")
			}
			retry := args()
			retry["confirmed"], retry["preview_id"] = true, obj["preview_id"]
			if failure == "budget" {
				r.SetCallBudget(29 * time.Second)
			}
			if _, failed = tl.Handler(ctx, retry); !failed {
				t.Fatal("unsent retry succeeded")
			}
			r.SetCallBudget(0)
			before := attempts
			if code := yes(); code != 3 || attempts != before || len(intent.Pending(intent.Dir(root))) != 1 {
				t.Errorf("--yes bypassed interrupted question, code=%d calls=%d", code, attempts)
			}
		})
	}
}

func TestExternalReadOnlyToolsetsBudget(t *testing.T) {
	op := sampleCommandOp(func(context.Context, map[string]any) (string, bool) { panic("send") })
	read := tools.ExternalOp{
		External: true, Group: op.Group, Module: op.Module, GroupHelpRU: op.GroupHelpRU, GroupHelpEN: op.GroupHelpEN,
		Name: "sample_list", Verb: "list", Kind: "list", DescriptionEN: "List", DescriptionRU: "Список",
		InputSchema: map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
			"project_id": map[string]any{"type": "string", "format": "uuid"},
		}},
		ValidateArgs: op.ValidateArgs, Handler: func(context.Context, map[string]any) (string, bool) { panic("read") },
	}
	ops := []tools.ExternalOp{read}
	op.DescriptionEN = strings.Repeat("x", 400)
	for i := range 31 {
		op.Verb = fmt.Sprintf("create%d", i)
		op.Name = op.Group + "_" + op.Verb
		ops = append(ops, op)
	}
	for _, readOnly := range []bool{false, true} {
		r, err := tools.NewWithExternal(nil, ops)
		if err != nil {
			t.Fatal(err)
		}
		srv := mcp.NewWithRegistry(r, "test")
		err = configureMCPToolsets(srv, readOnly, []string{"sample"})
		if !readOnly {
			if err == nil || !strings.Contains(err.Error(), "32768") {
				t.Fatalf("missing budget error: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		got := []string{}
		for _, tool := range srv.ListTools() {
			if strings.HasPrefix(tool.Name, "sample_") {
				got = append(got, tool.Name)
			}
		}
		if !slices.Equal(got, []string{"sample_list"}) {
			t.Fatalf("read-only selection %v", got)
		}
	}
}

func TestExternalToolsCallStdin(t *testing.T) {
	prev, js, dry := flagYes, flagJSON, flagDryRun
	defer func() { flagYes, flagJSON, flagDryRun = prev, js, dry }()
	flagYes, flagJSON, flagDryRun = false, true, true
	leaf, tl, r := sampleLeaf(t, func(context.Context, map[string]any) (string, bool) { panic("send") })
	for _, tc := range []struct {
		name  string
		tree  bool
		args  []string
		input string
		valid bool
	}{
		{"args", false, []string{"--args-file", "-"}, `{"project_id":"00000000-0000-4000-8000-000000000001","size":17}`, true},
		{"object", false, []string{"--arg", "project_id=00000000-0000-4000-8000-000000000001", "--settings-file", "-"}, `{"size":17}`, true},
		{"args and secret", false, []string{"--args-file", "-", "--code-file", "-"}, "untouched", false},
		{"args and object", false, []string{"--args-file", "-", "--settings-file", "-"}, "untouched", false},
		{"secret and object", false, []string{"--code-file", "-", "--settings-file", "-"}, "untouched", false},
		{"named secret and object", true, []string{"--code-file", "-", "--settings-file", "-"}, "untouched", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := strings.NewReader(tc.input)
			if tc.tree {
				leaf.SetIn(input)
				_, err := sampleFlags(t, leaf, tl, tc.args...)
				if clerrors.Reason(err) != clerrors.CodeUsage || input.Len() != len(tc.input) {
					t.Fatalf("expected USAGE before reading input, got %v, %d bytes left", err, input.Len())
				}
				return
			}
			cmd := newToolsCallCmd(r)
			cmd.SetContext(withRegistry(t.Context(), r))
			cmd.SetIn(input)
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			if err := cmd.ParseFlags(tc.args); err != nil {
				t.Fatal(err)
			}
			err := cmd.RunE(cmd, []string{tl.Name})
			if tc.valid {
				var compact bytes.Buffer
				if err != nil || input.Len() != 0 || json.Compact(&compact, out.Bytes()) != nil || !strings.Contains(compact.String(), `"size":17`) {
					t.Fatalf("command input: %v, %d bytes left, %s", err, input.Len(), out.String())
				}
			} else if clerrors.Reason(err) != clerrors.CodeUsage || input.Len() != len(tc.input) || strings.Contains(out.String(), tc.input) {
				t.Fatalf("expected USAGE before reading input, got %v, %d bytes left", err, input.Len())
			}
		})
	}
}

func TestExternalStdinAcrossOperations(t *testing.T) {
	send := func(context.Context, map[string]any) (string, bool) { panic("send") }
	op, other := sampleCommandOp(send), sampleCommandOp(send)
	other.Name, other.Verb = "sample_second", "second"
	other.SecretArgs = append(other.SecretArgs, "other_code")
	other.InputSchema["properties"].(map[string]any)["other_code"] = map[string]any{"type": "string"}
	r, err := tools.NewWithExternal(nil, []tools.ExternalOp{op, other})
	if err != nil {
		t.Fatal(err)
	}
	cmd := newToolsCallCmd(r)
	cmd.SetContext(withRegistry(t.Context(), r))
	input := strings.NewReader("untouched")
	cmd.SetIn(input)
	if err := cmd.ParseFlags([]string{"--code-file", "-", "--other-code-file", "-"}); err != nil {
		t.Fatal(err)
	}
	if err := cmd.RunE(cmd, []string{op.Name}); clerrors.Reason(err) != clerrors.CodeUsage || input.Len() != len("untouched") {
		t.Fatalf("expected USAGE before reading input, got %v, %d bytes left", err, input.Len())
	}
}

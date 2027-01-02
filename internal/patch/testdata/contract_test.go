// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/patch"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// Borrow a slot in a private registry so Wrap installs the real argument
// check around the synthetic handler for MCP as well as both CLI paths.
func patchRegistry(t *testing.T) *tools.Registry {
	t.Helper()
	r := tools.New(nil)
	r.SetStateDir(t.TempDir())
	list := map[string]any{"type": "array", "minItems": 1, "items": map[string]any{"type": "string"}}
	props := map[string]any{
		"count": map[string]any{"type": "integer"},
		"label": map[string]any{"type": "string"}, "options": map[string]any{"type": "object"},
		"clear": list, "tags": list, "add": list, "remove": list,
	}
	for i, tool := range r.Tools() {
		if tool.Decl.StrictPatchArgs {
			t.Fatalf("unexpected opt-in: %s", tool.Name)
		}
		if tool.Name == "status" {
			r.Tools()[i] = tools.Tool{
				Name: tool.Name, CLI: tools.CLISpec{Verb: "edit"},
				Decl:        tools.Decl{StrictPatchArgs: true},
				InputSchema: map[string]any{"type": "object", "properties": props},
			}
		}
	}
	if !r.Wrap("status", func(tools.Handler) tools.Handler {
		return func(_ context.Context, args map[string]any) (string, bool) {
			if err := validateEdit(args); err != nil {
				return tools.ErrResult(err), true
			}
			return `{"ok":true}`, false
		}
	}) {
		t.Fatal("missing registry slot")
	}
	return r
}

func validateEdit(args map[string]any) error {
	c, err := patch.ParseClear(args, []string{"label", "tags"})
	if err != nil {
		return err
	}
	label, err := patch.ParseField[string](args, "label", c)
	if err != nil {
		return err
	}
	count, err := patch.ParseField[int](args, "count", c)
	if err != nil {
		return err
	}
	list := func(name string) []any { v, _ := args[name].([]any); return v }
	tags := patch.SetPatch[any]{Set: list("tags"), Add: list("add"), Remove: list("remove"), Clear: c.Has("tags")}
	if err := tags.Validate(); err != nil {
		return err
	}
	return patch.RequireChanges(label, count, tags)
}

func TestPatchContract(t *testing.T) {
	r := patchRegistry(t)
	tool, _ := r.Lookup("status")
	srv := mcp.NewWithRegistry(patchRegistry(t), "test")
	for _, tc := range []struct {
		name, raw string
		flags     []string
		ok, hint  bool
	}{
		{"empty", `{}`, []string{}, false, false},
		{"zero", `{"count":0}`, []string{"--count=0"}, true, false},
		{"unsafe integer", `{"count":9007199254740992}`, []string{"--count=9007199254740992"}, false, false},
		{"null", `{"label":null,"add":["a"]}`, nil, false, true},
		{"object null", `{"options":null,"add":["a"]}`, []string{"--options=null", "--add=a"}, false, true},
		{"nested null", `{"options":{"key":null},"add":["a"]}`, []string{`--options={"key":null}`, "--add=a"}, false, true},
		{"array null", `{"add":[null]}`, []string{"--add=[null]"}, false, true},
		{"blank", `{"label":""}`, []string{"--label="}, false, true},
		{"text", `{"label":"null"}`, []string{"--label=null"}, true, false},
		{"clear", `{"clear":["label","tags"]}`, []string{"--clear=label,tags"}, true, false},
		{"clear empty", `{"clear":[]}`, []string{"--clear=[]"}, false, false},
		{"blank item", `{"clear":["label",""]}`, []string{"--clear=label,"}, false, true},
		{"duplicate", `{"clear":["label","label"]}`, []string{"--clear=label", "--clear=label"}, false, false},
		{"unknown", `{"clear":["other"]}`, []string{"--clear=other"}, false, false},
		{"set clear", `{"label":"x","clear":["label"]}`, []string{"--label=x", "--clear=label"}, false, false},
		{"replace clear", `{"tags":["x"],"clear":["tags"]}`, []string{"--tags=x", "--clear=tags"}, false, false},
		{"add clear", `{"add":["x"],"clear":["tags"]}`, []string{"--add=x", "--clear=tags"}, false, false},
		{"remove clear", `{"remove":["x"],"clear":["tags"]}`, []string{"--remove=x", "--clear=tags"}, false, false},
		{"replace add", `{"tags":["x"],"add":["y"]}`, []string{"--tags=x", "--add=y"}, false, false},
		{"replace remove", `{"tags":["x"],"remove":["y"]}`, []string{"--tags=x", "--remove=y"}, false, false},
		{"overlap", `{"add":["x"],"remove":["x"]}`, []string{"--add=x", "--remove=x"}, false, false},
		{"edit", `{"add":["x"],"remove":["y"]}`, []string{"--add=x", "--remove=y"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A handler-side rejection alone would hide a missing schema gate.
			if tc.hint {
				var args map[string]any
				if err := json.Unmarshal([]byte(tc.raw), &args); err != nil {
					t.Fatal(err)
				}
				var ce *clierrors.CLIError
				err := tools.CheckArgs(tool, args)
				if !errors.As(err, &ce) || ce.Code != clierrors.CodeUsage || !strings.Contains(ce.Hint, "clear: [...]") {
					t.Errorf("CheckArgs: %v", err)
				}
			}
			run := func(cmd *cobra.Command, args ...string) {
				t.Helper()
				cmd.SetArgs(args)
				cmd.SetIn(strings.NewReader(tc.raw))
				cmd.SetOut(io.Discard)
				cmd.SetErr(io.Discard)
				err := cmd.ExecuteContext(withRegistry(t.Context(), r))
				if tc.ok {
					if err != nil {
						t.Errorf("%v: %v", args, err)
					}
					return
				}
				var ce *clierrors.CLIError
				if !errors.As(err, &ce) || ce.Code != clierrors.CodeUsage || tc.hint && !strings.Contains(ce.Hint, "clear: [...]") {
					t.Errorf("%v: want USAGE, clear hint=%v, got %+v", args, tc.hint, ce)
				}
			}
			if tc.flags != nil {
				run(newTreeLeaf(r, treeCmd{CLISpec: tool.CLI, Tool: tool.Name}, tool), tc.flags...)
			}
			run(newToolsCallCmd(r), tool.Name, "--args-json", tc.raw)
			run(newToolsCallCmd(r), tool.Name, "--args-file", "-")
			if tc.name == "null" {
				run(newToolsCallCmd(r), tool.Name, "--args-json", tc.raw, "--arg", "label=x")
			}
			if tc.name == "blank" {
				run(newToolsCallCmd(r), tool.Name, "--arg", "label=", "--arg", "label=x")
			}
			const init = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
			req := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"status","arguments":` + tc.raw + `}}`
			var out bytes.Buffer
			if err := srv.Run(strings.NewReader(init+"\n"+req+"\n"), &out); err != nil {
				t.Fatal(err)
			}
			_, reply, _ := bytes.Cut(out.Bytes(), []byte("\n"))
			var rpc struct {
				Result struct {
					IsError bool
					Content []struct{ Text string }
				}
			}
			if err := json.Unmarshal(reply, &rpc); err != nil || len(rpc.Result.Content) == 0 {
				t.Fatalf("MCP: %s", reply)
			}
			result := parseObject(rpc.Result.Content[0].Text)
			if rpc.Result.IsError == tc.ok ||
				tc.ok && result["ok"] != true ||
				!tc.ok && result["reason"] != clierrors.CodeUsage ||
				tc.hint && !strings.Contains(string(reply), "clear: [...]") {
				t.Errorf("MCP: %s", reply)
			}
		})
	}
	legacy := lookup(t, "backup_create")
	repeated, err := buildToolArgs(legacy, "", "", []string{"name=b", "disk_id=00000000-0000-4000-8000-000000000001", "description=", "description=x"})
	if err != nil || repeated["description"] != "x" {
		t.Errorf("legacy repeated --arg: %v %v", repeated, err)
	}
	args, err := buildToolArgs(legacy, "", `{"name":"b","disk_id":"00000000-0000-4000-8000-000000000001","description":null}`, nil)
	if _, present := args["description"]; err != nil || present {
		t.Errorf("legacy CLI: %v %v", args, err)
	}
	for _, value := range []any{nil, ""} {
		if err := tools.CheckArgs(legacy, map[string]any{"description": value}); err != nil {
			t.Errorf("legacy CheckArgs: %v", err)
		}
	}
}

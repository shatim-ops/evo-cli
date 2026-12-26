// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/tools"
)

func TestExternalAnnotations(t *testing.T) {
	for _, tc := range []struct {
		kind              string
		destructive, want bool
	}{{"", false, false}, {"update", false, false}, {"delete", false, true}, {"action", true, true}} {
		tl := tools.Tool{Decl: tools.Decl{External: true, Destructive: tc.destructive, Op: &tools.ExternalOp{MutationKind: tc.kind}}, Mutating: tc.kind != ""}
		a := tl.MCPAnnotations()
		if !a.OpenWorldHint || a.ReadOnlyHint || a.IdempotentHint || (a.DestructiveHint != nil) != tc.want || (tc.want && !*a.DestructiveHint) {
			t.Errorf("annotations %+v", a)
		}
	}
	if !strings.Contains(withApprovalNoteFor("sample_create", nil, `{"status":"confirmation_required","preview_id":"x"}`), "one-use preview_id") {
		t.Error("no preview approval note")
	}
}

func TestExternalToolsListBudget(t *testing.T) {
	var ops []tools.ExternalOp
	for _, group := range []string{"sample", "ledger"} {
		for i := range 24 {
			verb := fmt.Sprintf("list%d", i)
			ops = append(ops, tools.ExternalOp{
				External: true, Kind: "list", Group: group, Name: group + "_" + verb, Verb: verb,
				GroupHelpRU: "Записи", GroupHelpEN: "Entries",
				DescriptionEN: strings.Repeat("x", 400), DescriptionRU: "Список",
				InputSchema:  map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"project_id": map[string]any{"type": "string", "format": "uuid"}}},
				ValidateArgs: func(map[string]any) error { return nil }, Handler: func(context.Context, map[string]any) (string, bool) { panic("called") }})
		}
	}
	r, err := tools.NewWithExternal(nil, ops)
	if err != nil {
		t.Fatal(err)
	}
	s := NewWithRegistry(r, "test")
	if err := s.SetToolsets([]string{"all"}); err != nil || len(s.ListTools()) != len(newTestServer(t).ListTools()) {
		t.Fatal("all includes modules")
	}
	if err := s.SetToolsets([]string{"sample"}); err != nil {
		t.Fatal(err)
	}
	before := len(s.ListTools())
	err = s.SetToolsets([]string{"all", "sample", "ledger"})
	t.Log(err)
	if err == nil || !strings.Contains(err.Error(), "sample") || !strings.Contains(err.Error(), "ledger") || !strings.Contains(err.Error(), "32768") || len(s.ListTools()) != before {
		t.Fatalf("budget or partial selection: %v", err)
	}
}

func TestExternalCallJSON(t *testing.T) {
	op := tools.ExternalOp{
		External: true, Group: "sample", Name: "sample_get", Verb: "get", IDArgName: "id",
		GroupHelpRU: "Объекты", GroupHelpEN: "Objects", DescriptionRU: "Получить", DescriptionEN: "Get",
		InputSchema: map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id"},
			"properties": map[string]any{"id": map[string]any{"type": "string"}, "project_id": map[string]any{"type": "string", "format": "uuid"}}},
		ValidateArgs: func(map[string]any) error { return nil },
		Handler:      func(context.Context, map[string]any) (string, bool) { panic("invalid arguments reached handler") },
	}
	for _, kind := range []string{"", "get"} {
		op.Kind = kind
		reg, err := tools.NewWithExternal(nil, []tools.ExternalOp{op})
		if err != nil {
			t.Fatal(err)
		}
		s := NewWithRegistry(reg, "test")
		if err := s.SetToolsets([]string{"sample"}); err != nil {
			t.Fatal(err)
		}
		for _, args := range []string{`{"id":1e400}`, `{"id":"x","id":"y"}`} {
			call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sample_get","arguments":` + args + `}}`
			got := roundTrip(t, s, call)
			if kind == "" {
				if e, _ := got["error"].(map[string]any); e["code"] != float64(codeInvalidParams) {
					t.Errorf("legacy protocol error changed: %v", got)
				}
			} else if r, _ := got["result"].(map[string]any); r["isError"] != true || !strings.Contains(fmt.Sprint(r), "USAGE") {
				t.Errorf("missing usage error: %v", got)
			}
		}
	}
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

func TestExternalReadRegistration(t *testing.T) {
	b := change(t, sample(t), `"format": "uuid", "minLength": 36, "maxLength": 36`, `"minLength": 3, "maxLength": 6`)
	m := newFixture(t, b).valid(t).Modules[0]
	op := m.Tools[0]
	input := op.UserInputSchema()
	var schema map[string]any
	if err := json.Unmarshal(encode(t, input), &schema); err != nil {
		t.Fatal(err)
	}
	var factories, calls int
	factory := func(overrides map[string]any) (*engine.Engine, error) {
		factories++
		eng := &engine.Engine{}
		eng.Config.ProjectID = project
		if id, ok := overrides["ProjectID"].(string); ok {
			eng.Config.ProjectID = id
		}
		return eng, nil
	}
	note := op.Fields[1].Note
	read := tools.ExternalRead{
		External: true, Name: op.Name, Group: m.Group, GroupHelpEN: m.GroupHelp.EN, GroupHelpRU: m.GroupHelp.RU,
		Verb: op.CLI.Verb, Title: op.Title, DescriptionEN: op.Description.EN, DescriptionRU: op.Description.RU,
		IDArgName: "id", IDDescriptionRU: op.ID.RU, FieldNotesRU: []string{note.RU}, FieldNotesEN: []string{note.EN},
		InputSchema: schema, ValidateArgs: input.Validate,
		Handler: func(_ context.Context, args map[string]any) (string, bool) {
			calls++
			if op.ProviderInputSchema().Validate(args) != nil || args["id"] != "abc" || args["project_id"] != project {
				t.Errorf("unexpected provider arguments: %v", args)
			}
			args["id"] = "changed"
			return `{"module_answer":{"id":"abc"}}`, false
		},
	}
	other := read
	other.Name, other.Verb, other.Title = m.Group+"_details", "details", "Read details"
	r, err := tools.NewWithExternal(factory, []tools.ExternalRead{read, other})
	if err != nil {
		t.Fatal(err)
	}
	tool, ok := r.Lookup(op.Name)
	if !ok || !tool.Decl.External || !tool.Decl.Project || tool.Decl.ValidateArgs == nil || !tool.UntrustedOutput ||
		tool.ShortRU != op.Description.RU || tool.ArgDescriptionsRU["id"] != op.ID.RU ||
		!strings.Contains(tool.DescriptionRU, note.RU) || !strings.Contains(tool.Description, note.EN) || !strings.Contains(tool.Description, "untrusted") {
		t.Fatal("missing external metadata")
	}
	if card, ok := r.GroupCard(m.Group); !ok || !strings.Contains(card, note.EN) || !strings.Contains(card, m.GroupHelp.EN) {
		t.Errorf("group card: %s", card)
	}
	skill, _ := r.Lookup("agent_skill")
	if card, failed := skill.Handler(t.Context(), map[string]any{"group": m.Group}); failed || !strings.Contains(card, note.EN) {
		t.Errorf("MCP card: %s", card)
	}
	for _, args := range []map[string]any{
		{}, {"id": nil}, {"id": ""}, {"id": "ab"}, {"id": "abcdefg"}, {"id": "a\u202eb"},
		{"id": "abc", "project_id": nil}, {"id": "abc", "confirmed": true}, {"id": "abc", "unknown": "other"},
	} {
		if _, failed := tool.Handler(t.Context(), args); !failed || factories != 0 || calls != 0 {
			t.Fatalf("unvalidated call %v reached project/handler", args)
		}
	}
	for _, args := range []map[string]any{{"id": "abc"}, {"id": "abc", "project_id": project}} {
		before := maps.Clone(args)
		text, failed := tool.Handler(t.Context(), args)
		var result struct {
			Marks []string `json:"_untrusted"`
		}
		if failed || !maps.Equal(before, args) || json.Unmarshal([]byte(text), &result) != nil || !slices.Equal(result.Marks, []string{"module_answer"}) {
			t.Fatalf("call: %s", text)
		}
	}
	if calls != 2 || factories != 2 {
		t.Fatalf("calls=%d factories=%d", calls, factories)
	}
	server := mcp.NewWithRegistry(r, "test")
	listed := func(tool mcp.Tool) bool { return tool.Name == op.Name || tool.Name == other.Name }
	if slices.ContainsFunc(server.ListTools(), listed) {
		t.Fatal("module enabled by default")
	}
	if err := server.SetToolsets([]string{m.Group}); err != nil {
		t.Fatal(err)
	}
	for _, e := range []tools.ExternalRead{read, other} {
		i := slices.IndexFunc(server.ListTools(), func(t mcp.Tool) bool { return t.Name == e.Name })
		if i < 0 || server.ListTools()[i].Title != e.Title || server.ListTools()[i].Description != tool.Description {
			t.Fatalf("MCP lost registered read %s", e.Name)
		}
	}
}

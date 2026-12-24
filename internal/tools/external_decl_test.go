// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

func TestParseToolsetsValidatesAfterAll(t *testing.T) {
	for _, groups := range [][]string{{"all", "nosuch"}, {"vm", "ALL", "nosuch"}} {
		if _, err := ParseToolsets(groups); err == nil || strings.Contains(err.Error(), "nosuch") {
			t.Errorf("ParseToolsets(%q) should refuse the unknown group without echoing it, got %v", groups, err)
		}
	}
	for _, groups := range [][]string{nil, {"all"}, {"vm", "all", "VM"}} {
		if got, err := ParseToolsets(groups); err != nil || got != nil {
			t.Errorf("ParseToolsets(%q) = %v, %v, want all built-ins", groups, got, err)
		}
	}
}

func TestParseToolsetsRejectsEmptyItems(t *testing.T) {
	for _, tc := range []struct {
		spec, position string
	}{
		{"", "item 1"}, {",", "item 1"}, {" ", "item 1"},
		{"all,", "item 2"}, {",all", "item 1"}, {"all,,", "item 2"},
		{"all, ", "item 2"}, {"vm,,vpc", "item 2"}, {"vm,vm,\t", "item 3"},
	} {
		if got, err := ParseToolsets(strings.Split(tc.spec, ",")); err == nil || !strings.Contains(err.Error(), tc.position) {
			t.Errorf("ParseToolsets(%q) = %v, %v, want refusal at %s", tc.spec, got, err, tc.position)
		}
	}
	if got, err := ParseToolsets(strings.Split("vm, deploy", ",")); err != nil || !slices.Equal(got, []string{"vm", "deploy"}) {
		t.Errorf("valid spaced list: %v, %v", got, err)
	}
}

func TestDeclExplicitInstanceWins(t *testing.T) {
	// Even a non-external instance with a built-in name owns its rules.
	tl := Tool{Name: "vm_get", Decl: Decl{Group: "sample"}}
	tl.bindDecl()
	if tl.Group != "sample" || len(tl.Decl.IDArgs) != 0 || tl.CLI.Verb != "" {
		t.Fatal("built-in defaults overwrote or merged with the instance")
	}
}

// No registration in decls or the shared template index. Exercise the same
// binding and handler chain as New, including the outer argument check.
func TestExternalDecl(t *testing.T) {
	const (
		name    = "sample_object_get"
		project = "00000000-0000-0000-0000-000000000001"
		other   = "00000000-0000-0000-0000-000000000002"
	)
	if _, exists := decls[name]; exists {
		t.Fatal("fixture must be absent from the built-in declarations")
	}
	var configured string
	var factories, checks, calls int
	token := &countingAuthToken{}
	factory := func(overrides map[string]any) (*engine.Engine, error) {
		factories++
		eng := &engine.Engine{Auth: token}
		eng.Config.ProjectID = configured
		if id, ok := overrides["ProjectID"].(string); ok {
			eng.Config.ProjectID = id
		}
		return eng, nil
	}
	kind := &ownerKind{what: "sample object", listTool: "sample_objects",
		check: func(ctx context.Context, _ *ownerCall, k *ownerKind, id string) error {
			checks++
			if callProject(ctx) != project || id != "mine" {
				return notInProject(k, id)
			}
			return nil
		}}
	tl := Tool{
		Name: name,
		Decl: Decl{
			External: true, Group: "sample", Project: true,
			CLI:            CLISpec{Group: "sample", Verb: "get"},
			IDArgs:         []idArg{{name: "id", kind: kind}, {name: "project_id", why: whyProjectArg}},
			Completes:      map[string]completion{"id": {list: "vm_list", field: "id"}},
			ExclusiveFlags: []string{"a", "b"},
			ExclusiveArgs:  [][]string{{"id", "name"}},
			ArgAliases:     [][]string{{"id", "alias"}},
		},
		InputSchema: objSchema(map[string]any{
			"id": strProp(""), "name": strProp(""), "alias": strProp(""), "project_id": uuidProp(""),
			"a": map[string]any{"type": "boolean"}, "b": map[string]any{"type": "boolean"},
		}),
	}
	tl.Handler = func(ctx context.Context, _ map[string]any) (string, bool) {
		calls++
		if callProject(ctx) != project {
			t.Errorf("handler got project %q", callProject(ctx))
		}
		return `{"ok":true}`, false
	}
	templates, idx := staticToolTemplates()
	r := newRegistry(factory, append(slices.Clone(templates), tl), idx)
	r.SetStateDir(t.TempDir())
	tl, ok := r.Lookup(name)
	if !ok || !tl.Decl.External || tl.Group != "sample" || !slices.Contains(r.Groups(), "sample") {
		t.Fatal("registration lost the instance declaration")
	}
	if _, ok := New(nil).Lookup(name); ok || slices.Contains(Groups(), "sample") {
		t.Fatal("module escaped its registry")
	}
	card, ok := r.GroupCard("sample")
	if !ok || !strings.Contains(card, name) || !strings.Contains(card, "evo sample get") || !strings.Contains(card, "sample_objects") {
		t.Errorf("terminal card: %s", card)
	}
	skill, _ := r.Lookup("agent_skill")
	if text, failed := skill.Handler(t.Context(), map[string]any{"group": "sample"}); failed || !strings.Contains(text, "sample_objects") {
		t.Errorf("server card: %s", text)
	}
	for _, arg := range []string{"id", "project_id", "region", "vm_id"} {
		if r.Completes(name, arg) || len(r.Complete(t.Context(), name, arg, "")) != 0 {
			t.Errorf("cloud completion for %s", arg)
		}
	}
	if got := r.CompleteAny(t.Context(), name, []string{"name", "project_id"}, ""); len(got) != 0 {
		t.Errorf("external positional completion: %v", got)
	}
	if factories != 0 {
		t.Fatalf("card or Tab opened %d engines", factories)
	}
	for _, args := range []map[string]any{
		{"id": "mine", "name": "second"}, {"id": "mine", "alias": "different"}, {"a": true, "b": true},
	} {
		if text, failed := tl.Handler(t.Context(), args); !failed || parseAnswer(t, text)["reason"] != "USAGE" {
			t.Errorf("instance argument rules ignored: %s", text)
		}
	}
	if factories != 0 {
		t.Fatal("conflicting arguments reached project resolution")
	}
	call := func(args map[string]any, reason string) {
		t.Helper()
		text, failed := tl.Handler(t.Context(), args)
		if failed != (reason != "") || failed && parseAnswer(t, text)["reason"] != reason {
			t.Fatalf("want reason %q, got %s", reason, text)
		}
	}
	call(map[string]any{"id": "mine"}, "CONFIG_INVALID")
	call(map[string]any{"id": "mine", "project_id": project}, "")
	configured = project
	call(map[string]any{"id": "mine"}, "")
	r.SetProjectPolicy(projectscope.New([]string{project}))
	call(map[string]any{"id": "mine", "project_id": other}, "CONFIG_INVALID")
	call(map[string]any{"id": "hidden"}, "NOT_FOUND")
	call(map[string]any{"id": "mine"}, "")
	if checks != 2 || calls != 3 || token.calls.Load() != 0 {
		t.Fatalf("H9 checks=%d, handler calls=%d, IAM calls=%d", checks, calls, token.calls.Load())
	}
}

func sampleExternalRead() ExternalRead {
	schema := objSchema(map[string]any{"id": strProp("Object ID"), "project_id": uuidProp("Project ID")}, "id")
	schema["additionalProperties"] = false
	read := ExternalRead{
		External: true, Group: "sample", Name: "sample_get", Verb: "get",
		GroupHelpRU: "Объекты", GroupHelpEN: "Objects", DescriptionRU: "Получить объект", DescriptionEN: "Get object.",
		IDArgName: "id", InputSchema: schema, ValidateArgs: func(map[string]any) error { return nil },
		Handler: func(context.Context, map[string]any) (string, bool) { return "{}", false },
	}
	return read
}

func TestNewWithExternalRegistration(t *testing.T) {
	read := sampleExternalRead()
	for _, group := range []string{"login", "mcp", "version", "config", "tools", "intent"} {
		e := read
		e.Group, e.Name = group, group+"_get"
		if _, err := NewWithExternal(nil, []ExternalRead{e}); err == nil {
			t.Errorf("reserved %s", group)
		}
	}
	for _, change := range []func(*ExternalRead){
		func(e *ExternalRead) { *e = ExternalRead{} },
		func(e *ExternalRead) { e.External = false },
		func(e *ExternalRead) { e.ValidateArgs = nil },
		func(e *ExternalRead) { e.Handler = nil },
		func(e *ExternalRead) { e.InputSchema = nil },
		func(e *ExternalRead) { e.GroupHelpEN = "" },
		func(e *ExternalRead) { e.DescriptionRU = " " },
		func(e *ExternalRead) { e.IDArgName = "" },
		func(e *ExternalRead) { e.Name = "vm_get" },
		func(e *ExternalRead) { e.Group, e.Name, e.Verb = "vm", "vm_get_other", "get-other" },
		func(e *ExternalRead) { e.Group, e.Name = "all", "all_get" },
		func(e *ExternalRead) { e.FieldNotesEN = []string{"unpaired"} },
	} {
		bad := read
		change(&bad)
		if reg, err := NewWithExternal(nil, []ExternalRead{bad}); err == nil || reg != nil {
			t.Errorf("accepted incomplete or conflicting %q", bad.Name)
		}
	}
	other := read
	other.Name, other.Verb = "sample_read", "read"
	other.DescriptionEN, other.DescriptionRU = "Read details.", "Прочитать подробности"
	conflictRU, conflictEN := other, other
	conflictRU.GroupHelpRU = "Иная группа"
	conflictEN.GroupHelpEN = "Another group"
	for _, conflict := range []ExternalRead{read, conflictRU, conflictEN} {
		if reg, err := NewWithExternal(nil, []ExternalRead{read, conflict}); err == nil || reg != nil {
			t.Fatal("accepted duplicate name or conflicting group metadata")
		}
	}
	r, err := NewWithExternal(nil, []ExternalRead{read, other})
	if err != nil {
		t.Fatal(err)
	}
	card, ok := r.GroupCard(read.Group)
	if !ok || strings.Count(card, read.GroupHelpEN) != 1 {
		t.Fatalf("missing shared group help: %s", card)
	}
	skill, _ := r.Lookup("agent_skill")
	serverCard, failed := skill.Handler(t.Context(), map[string]any{"group": read.Group})
	if failed {
		t.Fatal(serverCard)
	}
	for _, e := range []ExternalRead{read, other} {
		tl, ok := r.Lookup(e.Name)
		if !ok || !tl.Decl.ProjectScopedIDs() || !strings.HasSuffix(tl.Description, untrustedOutputNote) ||
			!strings.Contains(tl.Description, "Arguments go to an external module. Its provider declares this operation read-only.") ||
			tl.DescriptionRU != "Аргументы передаются внешнему модулю. Поставщик заявляет операцию как чтение. "+untrustedOutputNoteRU || tl.CLI.Group != e.Group || tl.CLI.Verb != e.Verb {
			t.Fatalf("missing declaration for %s", e.Name)
		}
		if !strings.Contains(card, "evo "+e.Group+" "+e.Verb) || !strings.Contains(card, e.Name) ||
			!strings.Contains(serverCard, e.Name) || !strings.Contains(serverCard, e.DescriptionEN) {
			t.Fatalf("missing %s from CLI or MCP card", e.Name)
		}
	}
	tl, _ := r.Lookup(read.Name)
	if _, ok := New(nil).Lookup(read.Name); ok || slices.Contains(Groups(), read.Group) {
		t.Fatal("changed built-ins")
	}
	delete(read.InputSchema, "properties")
	if tl.InputSchema["properties"] == nil {
		t.Fatal("shared external schema")
	}
}

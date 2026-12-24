// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// ExternalRead registers one verified object-get/1 read. ValidateArgs must
// be the strict validator of the same schema the client sees. Handler gets
// a fresh provider request with the admitted project and the original ID.
type ExternalRead struct {
	External                     bool
	Name, Group, Verb, Title     string
	GroupHelpRU, GroupHelpEN     string
	DescriptionRU, DescriptionEN string
	FieldNotesRU, FieldNotesEN   []string
	IDArgName, IDDescriptionRU   string
	InputSchema                  map[string]any
	ValidateArgs                 func(map[string]any) error
	Handler                      Handler
}

var (
	externalGroup = regexp.MustCompile(`^[a-z][a-z0-9]{1,15}$`)
	externalVerb  = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z][a-z0-9]*)*$`)
)

// CheckExternalJSON checks each flat argument source before decoding into a
// map loses duplicate keys. Schema validation follows the CLI source merge.
func CheckExternalJSON(raw []byte) error {
	invalid := clierrors.New(clierrors.CodeUsage, i18n.T("expected a single JSON object with unique arguments", "ожидается один объект JSON без повторяющихся аргументов"), "")
	if len(raw) > 64<<10 || !utf8.Valid(raw) || !json.Valid(raw) {
		return invalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return invalid
	}
	seen := map[string]bool{}
	for d.More() {
		k, err := d.Token()
		name, ok := k.(string)
		if err != nil || !ok || seen[name] {
			return invalid
		}
		seen[name] = true
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return invalid
		}
	}
	return nil
}

// BuiltinNames snapshots the namespace before an instance is built. No
// shared schemas or handlers escape to callers.
func BuiltinNames() (names, commands []string) {
	templates, _ := staticToolTemplates()
	commands = append(Groups(), "all", "help", "completion", "login", "mcp", "version", "config", "tools", "intent", "agent")
	for _, t := range templates {
		names = append(names, t.Name)
		if t.CLI.Group != "" {
			commands = append(commands, t.CLI.Group)
		} else if t.CLI.Verb != "" {
			commands = append(commands, t.CLI.Verb)
		}
	}
	return names, commands
}

// NewWithExternal adds reads to this instance only. Never modify the
// templates or their shared lookup index, even on a partial failure.
func NewWithExternal(factory EngineFactory, ext []ExternalRead) (*Registry, error) {
	templates, idx := staticToolTemplates()
	if len(ext) == 0 {
		return newRegistry(factory, templates, idx), nil
	}
	templates, idx = slices.Clone(templates), maps.Clone(idx)
	builtinGroups := map[string]bool{}
	names, commands := BuiltinNames()
	for _, group := range commands {
		builtinGroups[group] = true
	}
	for _, name := range names {
		prefix, _, _ := strings.Cut(name, "_")
		builtinGroups[prefix] = true
	}
	// One module can have several verbs, all sharing a single group card.
	type groupHelp struct{ ru, en string }
	externalGroups := map[string]groupHelp{}
	for _, e := range ext {
		help := groupHelp{e.GroupHelpRU, e.GroupHelpEN}
		prior, registered := externalGroups[e.Group]
		if _, exists := idx[e.Name]; exists || builtinGroups[e.Group] || !e.valid() || (registered && prior != help) {
			return nil, i18n.Err("invalid or conflicting external read", "неполная или конфликтующая декларация внешнего чтения")
		}
		externalGroups[e.Group] = help
		idx[e.Name] = len(templates)
		templates = append(templates, e.tool())
	}
	return newRegistry(factory, templates, idx), nil
}

func (e ExternalRead) valid() bool {
	if !e.External || e.Handler == nil || e.ValidateArgs == nil || e.IDArgName != "id" ||
		!externalGroup.MatchString(e.Group) || !externalVerb.MatchString(e.Verb) || e.Verb == "help" ||
		e.Name != e.Group+"_"+strings.ReplaceAll(e.Verb, "-", "_") || len(e.Name) > 64 ||
		len(e.FieldNotesEN) != len(e.FieldNotesRU) {
		return false
	}
	for _, s := range []string{e.DescriptionEN, e.DescriptionRU, e.GroupHelpEN, e.GroupHelpRU} {
		if strings.TrimSpace(s) == "" {
			return false
		}
	}
	for i, en := range e.FieldNotesEN {
		if strings.TrimSpace(en) == "" || strings.TrimSpace(e.FieldNotesRU[i]) == "" {
			return false
		}
	}
	props, _ := e.InputSchema["properties"].(map[string]any)
	id, _ := props[e.IDArgName].(map[string]any)
	project, _ := props["project_id"].(map[string]any)
	if e.InputSchema["type"] != "object" || e.InputSchema["additionalProperties"] != false ||
		len(props) != 2 || id["type"] != "string" || project["type"] != "string" || project["format"] != "uuid" {
		return false
	}
	switch req := e.InputSchema["required"].(type) {
	case []string:
		return len(req) == 1 && req[0] == e.IDArgName
	case []any:
		return len(req) == 1 && req[0] == e.IDArgName
	}
	return false
}

func (e ExternalRead) tool() Tool {
	label := e.IDDescriptionRU
	if label == "" {
		label = "Идентификатор объекта"
	}
	t := Tool{
		Name: e.Name, Title: e.Title, InputSchema: e.InputSchema,
		Description: strings.Join(append([]string{e.DescriptionEN, "Arguments go to an external module. Its provider declares this operation read-only."}, e.FieldNotesEN...), " "),
		Decl: Decl{
			External: true, Project: true, Group: e.Group, GroupHelpEN: e.GroupHelpEN, GroupHelpRU: e.GroupHelpRU,
			CLI: CLISpec{Group: e.Group, Verb: e.Verb, Args: []string{e.IDArgName}},
			RU: toolRU{Short: strings.TrimSuffix(e.DescriptionRU, "."), Long: strings.Join(append([]string{"Аргументы передаются внешнему модулю. Поставщик заявляет операцию как чтение."}, e.FieldNotesRU...), " "),
				Args: map[string]string{e.IDArgName: label, "project_id": "Идентификатор проекта"}},
			IDArgs:       []idArg{{name: e.IDArgName, why: whyInProject}, {name: "project_id", why: whyProjectArg}},
			ValidateArgs: e.ValidateArgs,
			NoCompletion: map[string]string{"project_id": "external reads must not query cloud projects", "id": "object-get/1 has no list"},
			Untrusted:    untrustedAnswer{fields: []string{"module_answer"}, workload: true},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, bool) {
			project := callProject(ctx)
			if !projectscope.IsUUID(project) {
				return errResult(clierrors.ProjectRequired()), true
			}
			ctx, cancel := callCtx(ctx)
			defer cancel()
			return e.Handler(ctx, map[string]any{e.IDArgName: args[e.IDArgName], "project_id": project})
		},
	}
	t.deriveText()
	return t
}

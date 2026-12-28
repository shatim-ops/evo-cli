// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/gateway"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// ExternalRead preserves the object-get/1 registration API. An empty Kind
// selects that contract, including its original schema and validation.
type ExternalRead = ExternalOp
type ExternalOp = gateway.ExternalOp

func canonicalExternalTarget(target string) string {
	if projectscope.IsUUID(target) {
		return strings.ToLower(target)
	}
	return target
}

// CheckExternalSource preserves object-get/1 errors: the original validator
// handles invalid scalar values, the transport handles duplicate keys.
func (t Tool) CheckExternalSource(raw []byte) error {
	if op := t.Decl.Op; op != nil {
		return gateway.CheckSource(raw, op.Kind == "", op.SecretArgs)
	}
	return CheckExternalJSON(raw)
}

var (
	externalGroup = regexp.MustCompile(`^[a-z][a-z0-9]{1,15}$`)
	externalVerb  = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z][a-z0-9]*)*$`)
)

// CheckExternalJSON inspects each source before decoding can drop duplicate
// keys. Each object argument has its own structural and byte budgets.
func CheckExternalJSON(raw []byte, secretArgs ...string) error {
	return gateway.CheckExternalJSON(raw, secretArgs...)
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

// Registration and offline journal validation must reserve the same names.
// The immutable snapshot also covers built-in command and tool prefixes.
var reservedExternalGroups = sync.OnceValue(func() map[string]bool {
	builtinGroups := map[string]bool{}
	names, commands := BuiltinNames()
	for _, group := range commands {
		builtinGroups[group] = true
	}
	for _, name := range names {
		prefix, _, _ := strings.Cut(name, "_")
		builtinGroups[prefix] = true
	}
	return builtinGroups
})

// NewWithExternal adds operations to this instance only. Never modify the
// templates or their shared lookup index, even on a partial failure.
func NewWithExternal(factory EngineFactory, ext []ExternalOp) (*Registry, error) {
	templates, idx := staticToolTemplates()
	if len(ext) == 0 {
		return newRegistry(factory, templates, idx), nil
	}
	templates, idx = slices.Clone(templates), maps.Clone(idx)
	builtinGroups := reservedExternalGroups()
	// One module can have several verbs, all sharing a single group card.
	type groupHelp struct{ module, ru, en string }
	externalGroups := map[string]groupHelp{}
	for _, e := range ext {
		help := groupHelp{firstNonEmptyStr(e.Module, e.Group), e.GroupHelpRU, e.GroupHelpEN}
		prior, registered := externalGroups[e.Group]
		if _, exists := idx[e.Name]; exists || builtinGroups[e.Group] || gateway.IsEmbedded(e.Module) || gateway.IsEmbeddedTool(e.Module) || !validExternal(e) || (registered && prior != help) {
			if e.Kind == "" {
				return nil, i18n.Err("invalid or conflicting external read", "неполная или конфликтующая декларация внешнего чтения")
			}
			return nil, i18n.Err("invalid or conflicting external operation", "неполная или конфликтующая декларация внешней операции")
		}
		externalGroups[e.Group] = help
		idx[e.Name] = len(templates)
		templates = append(templates, externalTool(e, false))
	}
	return newRegistry(factory, templates, idx), nil
}

func validExternal(e ExternalOp) bool {
	if !e.External || e.ValidateArgs == nil ||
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
		project["type"] != "string" || project["format"] != "uuid" {
		return false
	}
	if e.IDArgName != "" && id["type"] != "string" {
		return false
	}
	if e.Kind == "mutation" {
		if e.Handler != nil || e.CallerFingerprint == nil || e.Send == nil || e.Plan == nil || e.Module == "" || e.Version == "" || e.ManifestSHA256 == "" || e.Address == "" || e.ObjectKind == "" || (!e.Keyless() && e.TokenSource != "profile") {
			return false
		}
		switch e.MutationKind {
		case "create":
			if e.TargetArg != "" {
				return false
			}
		case "delete", "update", "action":
			target, _ := props[e.TargetArg].(map[string]any)
			if target["type"] != "string" || e.TargetArg == "project_id" {
				return false
			}
		default:
			return false
		}
	} else if e.Handler == nil || e.Plan != nil || e.Send != nil || e.MutationKind != "" || len(e.SecretArgs) > 0 {
		return false
	}
	if takesConsent(Tool{InputSchema: e.InputSchema}) || props["preview_id"] != nil || props["retry_confirmation"] != nil {
		return false
	}
	for _, name := range e.SecretArgs {
		prop, _ := props[name].(map[string]any)
		if prop["type"] != "string" || name == e.IDArgName || name == e.TargetArg || name == "project_id" || props[name+"_file"] != nil {
			return false
		}
	}
	for _, name := range e.ObjectArgs {
		prop, _ := props[name].(map[string]any)
		if prop["type"] != "object" || props[name+"_file"] != nil {
			return false
		}
	}
	for name, raw := range props {
		if gateway.ReservedExternalCLIArg(name) {
			return false
		}
		prop, _ := raw.(map[string]any)
		if prop["type"] == "object" && !slices.Contains(e.ObjectArgs, name) {
			return false
		}
	}
	switch e.Kind {
	case "list", "mutation":
		return true
	case "", "get":
		if e.IDArgName != "id" || len(props) != 2 {
			return false
		}
	default:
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

func externalTool(e ExternalOp, embedded bool) Tool {
	e.InputSchema = deepCloneSchemaMap(e.InputSchema)
	e.SecretArgs = slices.Clone(e.SecretArgs)
	e.ObjectArgs = slices.Clone(e.ObjectArgs)
	cli := CLISpec{Group: e.Group, Verb: e.Verb}
	ru := map[string]string{"project_id": "Идентификатор проекта"}
	maps.Copy(ru, e.ArgDescriptionsRU)
	enNote, ruNote := e.Notices(embedded)
	fields := []string{"module_answer"}
	validate := e.ValidateArgs
	if embedded || e.Kind == "mutation" {
		validate = func(args map[string]any) error { return e.ValidateArgs(externalArgs(args)) }
	}
	if e.Kind == "mutation" {
		fields = append(fields, "preview")
		if embedded {
			// The message may repeat an input value. The result ID also
			// appears outside module_answer in follow-up instructions.
			fields = append(fields, "message", "id", "next_args")
		}
		cli.SecretFiles = map[string]bool{}
		for _, k := range e.SecretArgs {
			cli.SecretFiles[k] = true
		}
		declareExternalConsent(e.InputSchema)
	}
	if e.IDArgName != "" {
		cli.Args = []string{e.IDArgName}
		ru[e.IDArgName] = firstNonEmptyStr(e.IDDescriptionRU, ru[e.IDArgName], "Идентификатор объекта")
	}
	noCompletion := map[string]string{}
	for k := range e.InputSchema["properties"].(map[string]any) {
		noCompletion[k] = "external arguments must not query cloud resources"
	}

	t := Tool{
		Name: e.Name, Title: e.Title, InputSchema: e.InputSchema,
		Description: strings.TrimSpace(strings.Join(append([]string{e.DescriptionEN, enNote}, e.FieldNotesEN...), " ")),
		Decl: Decl{
			External: true, Embedded: embedded, Op: &e, Destructive: e.Destructive || e.MutationKind == "delete", Project: true, Group: e.Group, GroupHelpEN: e.GroupHelpEN, GroupHelpRU: e.GroupHelpRU,
			CLI: cli,
			RU: toolRU{Short: strings.TrimSuffix(e.DescriptionRU, "."), Long: strings.Join(append([]string{ruNote}, e.FieldNotesRU...), " "),
				Args: ru},
			IDArgs:       []idArg{{name: "project_id", why: whyProjectArg}},
			ValidateArgs: validate,
			NoCompletion: noCompletion,
			Untrusted:    untrustedAnswer{fields: fields, workload: true},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, bool) {
			project := callProject(ctx)
			if !projectscope.IsUUID(project) {
				return errResult(clierrors.ProjectRequired()), true
			}
			ctx, cancel := callCtx(ctx)
			defer cancel()
			input := externalArgs(args)
			input["project_id"] = project
			return e.Handler(ctx, input)
		},
	}
	for _, name := range slices.Sorted(maps.Keys(e.InputSchema["properties"].(map[string]any))) {
		if name == "project_id" || name != e.IDArgName && name != "id" && !strings.HasSuffix(name, "_id") && !strings.HasSuffix(name, "_ids") {
			continue
		}
		arg := idArg{name: name, why: whyInProject}
		if embedded {
			arg.listTool = e.IDLists[name]
			if name == "id" {
				arg.listTool = e.ListOperation
			}
		}
		t.Decl.IDArgs = append(t.Decl.IDArgs, arg)
	}
	if embedded {
		switch e.MutationKind {
		case "create":
			t.Decl.Created = created{id: "id", list: e.ListOperation, field: "module_answer.items", delete: e.DeleteOperation, read: e.ReadAfter}
			t.Decl.CreateName = createName{args: []string{"name"}, what: "resource", whRU: "ресурса"}
		case "delete":
			t.Decl.Delete = deleteTarget{arg: e.TargetArg, what: "resource", whRU: "ресурс"}
		}
	}
	if e.Kind == "mutation" {
		t.Decl.IDArgs = append(t.Decl.IDArgs, idArg{name: "preview_id", why: "one-use consent token, not a cloud resource"})
		t.Decl.NoCompletion["preview_id"] = "one-use consent token, not a cloud resource"
		t.Decl.CLI.Omit = map[string]bool{"preview_id": true}
		t.Handler = nil
	}
	prepareTemplate(&t)
	if e.Kind == "mutation" {
		t.ArgDescriptionsRU["preview_id"] = "Из одобренного превью"
	}
	return t
}

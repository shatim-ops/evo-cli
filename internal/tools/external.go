// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/secretsent"
)

// ExternalRead preserves the object-get/1 registration API. An empty Kind
// selects that contract, including its original schema and validation.
type ExternalRead = ExternalOp

// ExternalOp is verified by the module loader. Plan only reads the current
// object (nil for a create without a parent). Send owns discovery and must
// open the receipt after local admission, before discovery, and call
// httpretry.NoteWriteStrict immediately before the mutation RPC.
type ExternalOp struct {
	Kind, Module, Version, ManifestSHA256, Address, TokenSource  string
	ObjectKind, MutationKind, TargetArg, ProjectProof, ReadAfter string
	Destructive                                                  bool
	Cost, CostSource, EffectsEN, EffectsRU                       string
	NoDeleteReasonEN, NoDeleteReasonRU                           string
	SecretArgs, ObjectArgs                                       []string
	ArgDescriptionsRU                                            map[string]string
	CallerFingerprint                                            func(context.Context) (string, error) `json:"-"`
	Plan                                                         func(context.Context, map[string]any) (map[string]any, error)
	Send                                                         func(ctx context.Context, args map[string]any, begin func() error) (string, bool)
	External                                                     bool
	Name, Group, Verb, Title                                     string
	GroupHelpRU, GroupHelpEN                                     string
	DescriptionRU, DescriptionEN                                 string
	FieldNotesRU, FieldNotesEN                                   []string
	IDArgName, IDDescriptionRU                                   string
	InputSchema                                                  map[string]any
	ValidateArgs                                                 func(map[string]any) error
	Handler                                                      Handler
}

var (
	externalGroup = regexp.MustCompile(`^[a-z][a-z0-9]{1,15}$`)
	externalVerb  = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z][a-z0-9]*)*$`)
)

// CheckExternalJSON inspects each source before decoding can drop duplicate
// keys. Each object argument has its own structural and byte budgets.
func CheckExternalJSON(raw []byte, secretArgs ...string) error {
	return checkExternalJSON(raw, false, secretArgs)
}

// CheckExternalSource preserves object-get/1 errors: the original validator
// handles invalid scalar values, the transport handles duplicate keys.
func (t Tool) CheckExternalSource(raw []byte) error {
	if op := t.Decl.Op; op != nil {
		return checkExternalJSON(raw, op.Kind == "", op.SecretArgs)
	}
	return CheckExternalJSON(raw)
}

func checkExternalJSON(raw []byte, legacy bool, secretArgs []string) error {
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
		if err != nil || !ok || seen[name] || (!legacy && (strings.TrimSpace(name) == "" || !externalText(name, false))) {
			return invalid
		}
		seen[name] = true
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return invalid
		}
		if legacy {
			continue
		}
		obj := v[0] == '{'
		if obj && len(v) > 16<<10 {
			return invalid
		}
		check := externalValue{problem: invalid, d: json.NewDecoder(bytes.NewReader(v)), multiline: obj || slices.Contains(secretArgs, name), inObject: obj}
		check.d.UseNumber()
		if err := check.walk(1); err != nil {
			return err
		}
	}
	return nil
}

func externalText(s string, multiline bool) bool {
	if utf8.RuneCountInString(s) > 4096 {
		return false
	}
	for _, r := range s {
		if multiline && (r == '\n' || r == '\t') {
			continue
		}
		if r == utf8.RuneError || r == '\u2800' || unicode.IsControl(r) ||
			unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector) {
			return false
		}
	}
	return true
}

type externalValue struct {
	d           *json.Decoder
	problem     error
	nodes, keys int
	multiline   bool
	inObject    bool
}

func canonicalExternalTarget(target string) string {
	if projectscope.IsUUID(target) {
		return strings.ToLower(target)
	}
	return target
}

func externalSecretKey(key string) bool {
	if secretsent.HasRoot(key) || secretsent.PairNameSecret("", key, false) {
		return true
	}
	n := secretsent.NormKey(key)
	switch n {
	case "dsn", "pass", "pwd", "auth", "пароль":
		return true
	}
	if strings.Contains(n, "пароль") || strings.HasSuffix(n, "dsn") {
		return true
	}
	words := secretsent.KeyWords(key)
	for len(words) > 1 && isAllASCIIDigits(words[len(words)-1]) {
		words = words[:len(words)-1]
	}
	if len(words) == 0 {
		return false
	}
	if slices.Contains(words, "dsn") {
		return true
	}
	last := strings.TrimRight(words[len(words)-1], "0123456789")
	return last == "dsn" || last == "auth"
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func (v *externalValue) walk(depth int) error {
	v.nodes++
	x, err := v.d.Token()
	if err != nil || x == nil || v.nodes > 256 {
		return v.problem
	}
	switch token := x.(type) {
	case json.Number:
		if _, err := token.Int64(); err != nil {
			f, err := token.Float64()
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				return v.problem
			}
		}
	case string:
		if !externalText(token, v.multiline) {
			return v.problem
		}
		if v.inObject && secretsent.HasURLUserinfo(token) {
			return clierrors.New(clierrors.CodeUsage, i18n.T("Secret value in object", "Секретное значение в объекте"), "")
		}
	case json.Delim:
		if depth > 4 {
			return v.problem
		}
		seen := map[string]bool{}
		for i := 0; v.d.More(); i++ {
			if token == '{' {
				k, err := v.d.Token()
				key, ok := k.(string)
				v.keys++
				if err != nil || !ok || strings.TrimSpace(key) == "" || v.keys > 64 || seen[key] || !externalText(key, false) {
					return v.problem
				}
				if externalSecretKey(key) {
					return clierrors.New(clierrors.CodeUsage, i18n.Tf("Secret key %q in object", "Секретный ключ %q в объекте", key), "")
				}
				seen[key] = true
			} else if i >= 64 {
				return v.problem
			}
			if err := v.walk(depth + 1); err != nil {
				return err
			}
		}
		if _, err := v.d.Token(); err != nil {
			return v.problem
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
		if _, exists := idx[e.Name]; exists || builtinGroups[e.Group] || !e.valid() || (registered && prior != help) {
			if e.Kind == "" {
				return nil, i18n.Err("invalid or conflicting external read", "неполная или конфликтующая декларация внешнего чтения")
			}
			return nil, i18n.Err("invalid or conflicting external operation", "неполная или конфликтующая декларация внешней операции")
		}
		externalGroups[e.Group] = help
		idx[e.Name] = len(templates)
		templates = append(templates, e.tool())
	}
	return newRegistry(factory, templates, idx), nil
}

func (e ExternalOp) keyless() bool { return e.TokenSource == "env" || e.TokenSource == "file" }

// ReservedExternalCLIArg protects root and tools call flags in both
// signed manifests and directly registered operations. Cobra spells
// underscores as hyphens. A file input named args would claim --args-file.
func ReservedExternalCLIArg(name string) bool {
	switch strings.ReplaceAll(name, "-", "_") {
	case "dry_run", "yes", "json", "verbose", "no_color", "help", "version",
		"region", "profile", "wait", "wait_seconds", "modules", "module_token_source", "module_tokens_dir",
		"arg", "args", "args_json", "args_file", "confirm_preview":
		return true
	}
	return false
}

func (e ExternalOp) valid() bool {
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
		if e.Handler != nil || e.CallerFingerprint == nil || e.Send == nil || e.Plan == nil || e.Module == "" || e.Version == "" || e.ManifestSHA256 == "" || e.Address == "" || e.ObjectKind == "" || (!e.keyless() && e.TokenSource != "profile") {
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
		if ReservedExternalCLIArg(name) {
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

func (e ExternalOp) tool() Tool {
	e.InputSchema = deepCloneSchemaMap(e.InputSchema)
	e.SecretArgs = slices.Clone(e.SecretArgs)
	e.ObjectArgs = slices.Clone(e.ObjectArgs)
	cli := CLISpec{Group: e.Group, Verb: e.Verb}
	ru := map[string]string{"project_id": "Идентификатор проекта"}
	maps.Copy(ru, e.ArgDescriptionsRU)
	enNote, ruNote := "Arguments go to an external module. Its provider declares this operation read-only.", "Аргументы передаются внешнему модулю. Поставщик заявляет операцию как чтение."
	fields := []string{"module_answer"}
	validate := e.ValidateArgs
	if e.Kind == "mutation" {
		enNote, ruNote = "Arguments go to an external module.", "Аргументы передаются внешнему модулю. Требуется согласие."
		fields = append(fields, "preview")
		cli.SecretFiles = map[string]bool{}
		for _, k := range e.SecretArgs {
			cli.SecretFiles[k] = true
		}
		declareExternalConsent(e.InputSchema)
		validate = func(args map[string]any) error { return e.ValidateArgs(externalArgs(args)) }
	}
	if e.ProjectProof == "path_only" {
		enNote += " The provider does not confirm project ownership."
		ruNote += " Принадлежность проекту поставщик не подтверждает."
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
		Description: strings.Join(append([]string{e.DescriptionEN, enNote}, e.FieldNotesEN...), " "),
		Decl: Decl{
			External: true, Op: &e, Destructive: e.Destructive || e.MutationKind == "delete", Project: true, Group: e.Group, GroupHelpEN: e.GroupHelpEN, GroupHelpRU: e.GroupHelpRU,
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
	if e.IDArgName != "" {
		t.Decl.IDArgs = append(t.Decl.IDArgs, idArg{name: e.IDArgName, why: whyInProject})
	}
	if e.Kind == "mutation" {
		t.Handler = nil
	}
	prepareTemplate(&t)
	if e.Kind == "mutation" {
		t.ArgDescriptionsRU["preview_id"] = "Из одобренного превью"
	}
	return t
}

// ExternalRefusal preserves a definite refusal until the intent is
// settled. The outer handler removes the private marker before delivery.
func ExternalRefusal(message string) string {
	return toJSON(map[string]any{"error": message, "reason": clierrors.CodeAPIError, apiRefusedField: true})
}

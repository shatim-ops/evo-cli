// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/patch"
)

// checkedArgs refuses, before the handler, the arguments CheckArgs refuses.
func checkedArgs(t Tool, next Handler) Handler {
	return func(ctx context.Context, args map[string]any) (string, bool) {
		if err := CheckArgs(t, args); err != nil {
			return errResult(err), true
		}
		return next(ctx, args)
	}
}

// CheckArgs checks args against the schema of tool t, as every call of the
// tool does before its handler: the one check of the arguments of a tool,
// for MCP, 'evo tools call' and the commands of the CLI alike (spec.md
// REQ-8). It refuses an argument the schema does not declare, a scalar of
// another JSON type than the schema's (a handler read it as absent:
// confirmed:"true" made a preview, size_gb:"20" answered "size_gb is
// required" — release audit, R-09, A-013), and an enum value outside the
// schema's list (matched case-insensitively; args gets it in the schema's
// spelling). Unknown arguments were silently ignored: destroy
// {"vm": "orphan-1"} — the name disk_attach uses — fell through to "delete
// the current deployment" (release QA, D-mcp 4); dns_zone_create
// {"type": "Private"} made a public zone (D-mcp 7). confirmed is taken by
// every tool. Arrays and objects are not checked by type (docs/mcp.md): a
// handler takes them in more than one form ("80,443" for ports). The error
// is USAGE, naming the argument.
func CheckArgs(t Tool, args map[string]any) error {
	if t.Decl.StrictPatchArgs {
		if err := patch.CheckArgs(args); err != nil {
			return err
		}
	}
	if c := t.Decl.CreateName; t.Decl.Embedded && c.rule == "" {
		// Report the name defect before the stricter module decoder
		// turns a control character into a generic JSON failure.
		if err := c.checkPlain(args); err != nil {
			return err
		}
	}
	if t.Decl.External && args != nil && (t.Decl.Op == nil || t.Decl.Op.Kind != "") {
		// Enforce the combined size after merging CLI inputs as well.
		raw, err := json.Marshal(args)
		if err != nil {
			return clierrors.New(clierrors.CodeUsage, i18n.T("Invalid module arguments", "Некорректные аргументы модуля"), "")
		}
		if err := t.CheckExternalSource(raw); err != nil {
			return err
		}
	}
	return checkArgs(t, args)
}

// CheckUUIDArg validates an explicitly given UUID argument (such as the CLI's
// global --project-id flag) using the same schema rule CheckArgs enforces.
func CheckUUIDArg(name, value string) error {
	return ruleArg(name, uuidProp(""), value)
}

// legacyArgAliases maps tool -> legacy argument name -> canonical schema argument name.
// Legacy names stay outside InputSchema.properties (keeping CLI flags collision-free)
// and are admitted via patternProperties with the canonical scalar rules so both
// strict JSON Schema validators and CheckArgs accept them for backward compatibility.
var legacyArgAliases = map[string]map[string]string{
	"s3_bucket_create": {"region": "s3_region"},
}

// declareLegacyAliases publishes compatibility aliases in patternProperties
// (outside properties, keeping CLI flag collision checks clean) and forbids
// passing the alias alongside its canonical argument via dependentSchemas so
// strict JSON Schema validators on tools/list match CheckArgs without using
// top-level composition keywords.
func declareLegacyAliases(t *Tool) {
	aliases := legacyArgAliases[t.Name]
	if len(aliases) == 0 {
		return
	}
	props, _ := t.InputSchema["properties"].(map[string]any)
	patterns, _ := t.InputSchema["patternProperties"].(map[string]any)
	if patterns == nil {
		patterns = map[string]any{}
		t.InputSchema["patternProperties"] = patterns
	}
	deps, _ := t.InputSchema["dependentSchemas"].(map[string]any)
	for alias, canon := range aliases {
		p, ok := props[canon].(map[string]any)
		if !ok {
			continue
		}
		rule := map[string]any{}
		for _, k := range []string{"type", "minLength", "format", "enum", "minimum", "maximum", "minItems", "items"} {
			if v, ok := p[k]; ok {
				rule[k] = v
			}
		}
		patterns["^"+regexp.QuoteMeta(alias)+"$"] = rule
		if deps == nil {
			deps = map[string]any{}
			t.InputSchema["dependentSchemas"] = deps
		}
		deps[alias] = map[string]any{
			"properties": map[string]any{
				canon: false,
			},
		}
	}
}

// exclusiveGroups returns the mutually exclusive argument groups of tool
// derived from its declaration: RequiredOneOf (excluding ArgAliases, where
// blank values are reported before disagreement) plus optional ExclusiveArgs.
func (d Decl) exclusiveGroups() [][]string {
	var groups [][]string
	for _, g := range d.RequiredOneOf {
		if isAliasGroup(d.ArgAliases, g) {
			continue
		}
		groups = append(groups, g)
	}
	groups = append(groups, d.ExclusiveArgs...)
	return groups
}

func isAliasGroup(aliases [][]string, group []string) bool {
	for _, a := range aliases {
		if slices.Equal(a, group) {
			return true
		}
	}
	return false
}

// deferredBlankToOneOf reports whether k is a whitespace-only string in a
// mutually exclusive group of tool's declaration where another string
// argument in the same group is also given as a non-empty string, so
// checkedExclusiveArgs's "not both" refusal wins over ruleArg's empty-value
// refusal.
func (d Decl) deferredBlankToOneOf(args map[string]any, k string, v any) bool {
	s, ok := v.(string)
	if !ok || s == "" || strings.TrimSpace(s) != "" {
		return false
	}
	for _, group := range d.exclusiveGroups() {
		if !slices.Contains(group, k) {
			continue
		}
		for _, other := range group {
			if other == k {
				continue
			}
			if os, ok := args[other].(string); ok && os != "" {
				return true
			}
		}
	}
	return false
}

// checkedExclusiveArgs refuses mutually exclusive arguments and disagreeing
// alias pairs before reference resolution, project-ownership probes, and
// handler execution (D132, R4-11), while running after checkedCreateName and
// keeping evo tools call's tool-error JSON body on stdout.
func checkedExclusiveArgs(t Tool, next Handler) Handler {
	name := t.Name
	if len(t.Decl.exclusiveGroups()) == 0 && len(t.Decl.ArgAliases) == 0 &&
		name != "tg_create" && name != "dns_record_create" {
		return next
	}
	return func(ctx context.Context, args map[string]any) (string, bool) {
		if err := checkExclusiveStringArgs(t, args); err != nil {
			return errResult(err), true
		}
		if err := checkPostRuleConflicts(t, args); err != nil {
			return errResult(err), true
		}
		return next(ctx, args)
	}
}

// checkExclusiveStringArgs refuses calls that pass two or more non-empty
// strings in a mutually exclusive argument group of tool before ref
// resolution and project-ownership probes (D132, R4-11).
func checkExclusiveStringArgs(t Tool, args map[string]any) error {
	for _, group := range t.Decl.exclusiveGroups() {
		given := 0
		for _, k := range group {
			if s, ok := args[k].(string); ok && s != "" {
				given++
			}
		}
		if given >= 2 {
			return exclusiveConflictErr(t.Name, group)
		}
	}
	return nil
}

// exclusiveConflictErr returns the tool's R4-11 USAGE refusal for a mutually
// exclusive string argument group.
func exclusiveConflictErr(tool string, group []string) error {
	switch {
	case slices.Equal(group, []string{"image", "image_id"}):
		return imageRefNotBoth()
	case slices.Equal(group, []string{"vm_id", "name"}):
		return vmRefNotBoth()
	case slices.Equal(group, []string{"subnet_id", "name"}):
		return subnetRefNotBoth()
	case slices.Equal(group, []string{"vm_id", "disk_id"}):
		return backupSourceNotBoth()
	case slices.Equal(group, []string{"id", "ip_address"}):
		return fipRefNotBoth()
	case tool == "vpc_route_create":
		return routeNextHopNotBoth()
	default:
		return usageErr("pass only one of "+strings.Join(group, ", "),
			"укажите только один из: "+strings.Join(group, ", "))
	}
}

// checkPostRuleConflicts checks alias disagreements and mixed string/array
// exclusive arguments after ruleArg so blank IDs still report "empty value of
// <arg>" first (REL-10, REL-11), while conflicts still fail before ref
// resolution and project-ownership probes (0 HTTP).
func checkPostRuleConflicts(t Tool, args map[string]any) error {
	for _, pair := range t.Decl.ArgAliases {
		if len(pair) == 2 {
			if _, err := aliasArg(args, pair[0], pair[1]); err != nil {
				return err
			}
		}
	}
	switch t.Name {
	case "tg_create":
		if raw, _ := args["targets"].([]any); len(raw) > 0 && stringArg(args, "vm_id") != "" {
			return tgTargetNotBoth()
		}
	case "dns_record_create":
		if err := recordValueArgs(args); err != nil {
			return err
		}
	}
	return nil
}

// LegacyArgTarget returns the canonical schema argument name for a compatibility
// alias of tool, or "" when arg is not a compatibility alias.
func LegacyArgTarget(tool, arg string) string {
	return legacyArgAliases[tool][arg]
}

func checkArgs(t Tool, args map[string]any) error {
	name, schema := t.Name, t.InputSchema
	props, _ := schema["properties"].(map[string]any)
	propOf := func(k string) (map[string]any, bool) {
		if p, ok := props[k].(map[string]any); ok {
			return p, true
		}
		if canon := legacyArgAliases[name][k]; canon != "" {
			if p, ok := props[canon].(map[string]any); ok {
				return p, true
			}
		}
		if patterns, ok := schema["patternProperties"].(map[string]any); ok {
			if p, ok := patterns["^"+k+"$"].(map[string]any); ok {
				return p, true
			}
		}
		return nil, false
	}
	unknown := 0
	for k := range args {
		// confirmed on a read-only tool is harmless: agents send it
		// after an approval they got for another call.
		if _, ok := propOf(k); !ok && k != "confirmed" {
			unknown++
		}
	}
	if unknown > 0 {
		known := make([]string, 0, len(props))
		for k := range props {
			known = append(known, k)
		}
		sort.Strings(known)
		hint := i18n.Tf("%s takes: no arguments.", "%s не принимает аргументов.", name)
		if len(known) > 0 {
			hint = i18n.Tf("%s takes: %s.", "Аргументы %s: %s.", name, strings.Join(known, ", "))
		}
		// Counted, not named: a name the caller sent may be a value in the
		// wrong place, a secret included (Астра, #2386). The hint names
		// the arguments the tool takes.
		return clierrors.New(clierrors.CodeUsage,
			i18n.Tf("%d unknown argument(s)", "неизвестных аргументов: %d", unknown),
			hint)
	}
	for alias, canon := range legacyArgAliases[name] {
		if args[alias] != nil && args[canon] != nil {
			return clierrors.New(clierrors.CodeUsage,
				i18n.Tf("pass either %s or %s, not both", "укажите либо %s, либо %s, не оба сразу", canon, alias),
				i18n.Tf("Use %s (%s is a compatibility alias).", "Используйте %s (%s — алиас совместимости).", canon, alias))
		}
	}
	for k, v := range args {
		p, _ := propOf(k)
		typ, _ := p["type"].(string)
		if t.Decl.External && typ == "integer" {
			n, ok := asInt(v)
			if !ok || n < -9007199254740991 || n > 9007199254740991 {
				return ruleErr(k, p, i18n.Tf("%s must be a safe integer", "%s должен быть целым числом в допустимом диапазоне", k))
			}
			if min, ok := asInt(p["minimum"]); ok && n < min {
				return ruleErr(k, p, i18n.Tf("%s is below the minimum %d", "%s меньше минимума %d", k, min))
			}
			if max, ok := asInt(p["maximum"]); ok && n > max {
				return ruleErr(k, p, i18n.Tf("%s is above the maximum %d", "%s больше максимума %d", k, max))
			}
			continue
		}
		if v != nil && !scalarOfType(typ, v) {
			return clierrors.New(clierrors.CodeUsage,
				i18n.Tf("%s must be %s, got %s", "%s должен быть %s, получено: %s", k, typeName(typ), ValueKind(v)),
				i18n.Tf("Pass %s as a JSON %s (see the tool's inputSchema).",
					"Передайте %s как JSON %s (см. inputSchema инструмента).", k, typ))
		}
	}
	for k, v := range args {
		p, _ := propOf(k)
		if t.Decl.External && p["type"] == "integer" {
			continue
		}
		if t.Decl.deferredBlankToOneOf(args, k, v) {
			continue
		}
		if err := ruleArg(k, p, v); err != nil {
			return err
		}
	}
	for k, v := range args {
		p, _ := propOf(k)
		if t.Decl.External {
			if t.Decl.Op != nil && t.Decl.Op.Kind == "" {
				continue
			}
			if err := checkExternalValue(k, p, v); err != nil {
				return err
			}
			continue
		}
		if _, ruled := p["minItems"]; ruled {
			list, err := ruledList(k, p, v)
			if err != nil {
				return err
			}
			if list != nil {
				args[k] = list
			}
			continue
		}
		if s, isStr := v.(string); isStr {
			canon, err := enumValue(k, p, s)
			if err != nil {
				return err
			}
			if canon != s {
				args[k] = canon
			}
		}
	}
	var enabled string
	for _, flag := range t.Decl.ExclusiveFlags {
		if !boolArg(args, flag, false) {
			continue
		}
		if enabled != "" {
			return clierrors.New(clierrors.CodeUsage,
				i18n.Tf("%s and %s cannot both be true", "флаги %s и %s нельзя включить одновременно", enabled, flag),
				i18n.T("Choose one mode.", "Выберите один режим."))
		}
		enabled = flag
	}
	return nil
}

// External schemas have exact enums and no spelling corrections.
func checkExternalValue(k string, p map[string]any, v any) error {
	invalid := func() error {
		return ruleErr(k, p, i18n.Tf("Invalid argument %s", "Некорректный аргумент %s", k))
	}
	switch p["type"] {
	case "string":
		s, _ := v.(string)
		allowed := true
		switch enum := p["enum"].(type) {
		case []any:
			allowed = slices.Contains(enum, any(s))
		case []string:
			allowed = slices.Contains(enum, s)
		}
		if !allowed {
			return ruleErr(k, p, i18n.Tf("%s is not one of the allowed values", "%s не входит в список допустимых значений", k))
		}
		if n, ok := asInt(p["maxLength"]); ok && utf8.RuneCountInString(s) > n {
			return invalid()
		}
	case "object":
		if _, ok := v.(map[string]any); !ok {
			return invalid()
		}
	case "array":
		list, ok := v.([]any)
		if !ok {
			return invalid()
		}
		if n, ok := asInt(p["minItems"]); ok && len(list) < n {
			return invalid()
		}
		if n, ok := asInt(p["maxItems"]); ok && len(list) > n {
			return invalid()
		}
		item, _ := p["items"].(map[string]any)
		for _, element := range list {
			if _, ok := element.(string); !ok {
				return invalid()
			}
			if err := ruleArg(k, item, element); err != nil {
				return err
			}
			if err := checkExternalValue(k, item, element); err != nil {
				return err
			}
		}
	}
	return nil
}

// asInt reads schema bounds and exact integer input without rounding JSON.
func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), int64(int(n)) == n
	case float64:
		return int(n), float64(int(n)) == n
	case json.Number:
		i, err := strconv.Atoi(string(n))
		return i, err == nil
	}
	return 0, false
}

// enumValue is s in the spelling of the enum of its schema p (any case,
// no spaces around); s itself when p has no enum or s is empty.
func enumValue(k string, p map[string]any, s string) (string, error) {
	enum, _ := p["enum"].([]any)
	if len(enum) == 0 || s == "" {
		return s, nil
	}
	var allowed []string
	for _, e := range enum {
		es, _ := e.(string)
		allowed = append(allowed, es)
		// Spaces around the value are not part of it (" public ").
		if strings.EqualFold(es, strings.TrimSpace(s)) {
			return es, nil
		}
	}
	// The value is not repeated: a secret given in the wrong place would
	// reach the output before consent (#2437).
	return "", clierrors.New(clierrors.CodeUsage,
		i18n.Tf("%s: the value is not one of %s", "%s: значение не входит в список: %s", k, strings.Join(allowed, ", ")),
		i18n.Tf("Pass %s as one of: %s.", "Допустимые значения %s: %s.", k, strings.Join(allowed, ", ")))
}

// ruledList is list argument k checked against its schema p, with every
// value in the spelling of the items' enum, for a schema that declares
// minItems. Such a list is a list of strings by the rules of its items (ruleArg, enumValue): not a list, an empty
// one, an empty value in it are USAGE — never «not set» (D36; the filters
// of lists by several values, release plan 1.9). The lists released
// without minItems stay the handler's: it takes them in more than one
// form (CheckArgs).
func ruledList(k string, p map[string]any, v any) ([]any, error) {
	min, _ := asInt(p["minItems"])
	if v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, clierrors.New(clierrors.CodeUsage,
			i18n.Tf("%s must be a list, got %s", "%s должен быть списком, получено: %s", k, ValueKind(v)),
			i18n.Tf("Pass %s as a JSON array of strings.", "Передайте %s как JSON-массив строк.", k))
	}
	if len(list) < min {
		return nil, ruleErr(k, p, i18n.Tf("%s is empty", "%s пустой", k),
			i18n.Tf("Give %s a value or drop the argument: an empty list is not read as «not set».",
				"Задайте %s значение или уберите аргумент: пустой список не читается как «не задано».", k))
	}
	items, _ := p["items"].(map[string]any)
	out := make([]any, len(list))
	for i, it := range list {
		name := fmt.Sprintf("%s[%d]", k, i)
		s, ok := it.(string)
		if !ok {
			return nil, clierrors.New(clierrors.CodeUsage,
				i18n.Tf("%s must be a string, got %s", "%s должен быть строкой, получено: %s", name, ValueKind(it)),
				i18n.Tf("Pass %s as a JSON array of strings.", "Передайте %s как JSON-массив строк.", k))
		}
		if strings.TrimSpace(s) == "" {
			return nil, ruleErr(k, p, i18n.Tf("%s is empty", "%s пустой", name),
				i18n.Tf("Take the empty value out of %s: it is not read as «not set».",
					"Уберите пустое значение из %s: оно не читается как «не задано».", k))
		}
		if err := ruleArg(name, items, s); err != nil {
			return nil, err
		}
		canon, err := enumValue(name, items, s)
		if err != nil {
			return nil, err
		}
		out[i] = canon
	}
	return out, nil
}

// ruleArg checks v against the static rules of its schema p (D36): the
// minimum and maximum of a number, the 32-bit range of an integer that has
// no narrower one, the format of a string — uuid (an id
// the API takes only as a UUID; another form was a 400 that read as
// API_ERROR, release audit L-15, or "already deleted" of a repeated delete,
// D26), plan-id, stack-job-id (D132), and cidr. The handlers checked these
// themselves, each in its own words (minIntArg, portArg, uuidArg,
// checkedDelete). An explicitly passed empty string for an ID format
// (uuid, plan-id, stack-job-id) is refused as "<arg> is empty" (D132), and
// a non-empty whitespace string for a formatted argument is refused as
// "empty value of <arg>" so empty or blank IDs never reach the cloud; an
// omitted optional argument is absent from args and is not passed here.
func ruleArg(k string, p map[string]any, v any) error {
	if n, ok := numberValue(v); ok {
		// The refusals name the argument and the bound, not the number: a
		// secret given where a size goes would reach the output, a model
		// and a log before consent (Астра #2576; the owner's rule of
		// #2459).
		if min, ok := asInt(p["minimum"]); ok && n < float64(min) {
			return ruleErr(k, p, i18n.Tf("%s is below the minimum %d", "%s меньше минимума %d", k, min))
		}
		if max, ok := asInt(p["maximum"]); ok && n > float64(max) {
			return ruleErr(k, p, i18n.Tf("%s is above the maximum %d", "%s больше максимума %d", k, max))
		}
		// An integer of no narrower rule still has the range of the
		// cloud's own: one outside it reached a handler as a number of
		// no meaning (1e30 as a negative int) and went on to the cloud.
		if p["type"] == "integer" && (n < math.MinInt32 || n > math.MaxInt32) {
			return ruleErr(k, p, i18n.Tf("%s is out of range: an integer is between %d and %d",
				"%s вне диапазона: целое число — от %d до %d", k, math.MinInt32, math.MaxInt32))
		}
	}
	// The integers of a list, by the rule of its items.
	if list, isList := v.([]any); isList {
		if items, _ := p["items"].(map[string]any); items["type"] == "integer" {
			for i, it := range list {
				if _, isNumber := numberValue(it); isNumber {
					if err := ruleArg(fmt.Sprintf("%s[%d]", k, i), items, it); err != nil {
						return err
					}
				}
			}
		}
	}
	s, ok := v.(string)
	if !ok {
		return nil
	}
	if min, ok := asInt(p["minLength"]); ok && len(strings.TrimSpace(s)) < min {
		if strings.TrimSpace(s) != "" {
			return ruleErr(k, p, i18n.Tf("%s is shorter than %d characters", "Значение %s короче %d символов", k, min))
		}
		return ruleErr(k, p, i18n.Tf("%s is empty", "%s пустой", k),
			i18n.Tf("Give %s a value or drop the argument: an empty value is not read as «not set».",
				"Задайте %s значение или уберите аргумент: пустое значение не читается как «не задано».", k))
	}
	format, _ := p["format"].(string)
	if s == "" {
		switch format {
		case "uuid", "plan-id", "stack-job-id":
			return ruleErr(k, p, i18n.Tf("%s is empty", "%s пустой", k),
				i18n.Tf("Give %s a value or drop the argument: an empty value is not read as «not set».",
					"Задайте %s значение или уберите аргумент: пустое значение не читается как «не задано».", k))
		default:
			return nil
		}
	}
	switch format {
	case "uuid", "cidr", "plan-id", "stack-job-id":
		if strings.TrimSpace(s) == "" {
			return ruleErr(k, p,
				i18n.Tf("empty value of %s: it is only spaces", "пустое значение %s: в нём только пробелы", k),
				i18n.Tf("Pass a value or leave %s out.", "Передайте значение или не передавайте %s вовсе.", k))
		}
	}
	// The refusals name the argument and the rule, not the value (#2437).
	switch format {
	case "uuid":
		if !isUUID(s) {
			return ruleErr(k, p, i18n.Tf("%s: the value is not an id: it is a UUID", "%s: значение — не id: он задаётся UUID", k))
		}
	case "cidr":
		if _, err := netip.ParsePrefix(s); err != nil {
			return ruleErr(k, p, i18n.Tf("%s: the value is not a CIDR (address/prefix length, e.g. 10.0.0.0/16)", "%s: значение — не CIDR (адрес/длина префикса, например 10.0.0.0/16)", k))
		}
	case "plan-id":
		if !isPlanID(s) {
			return ruleErr(k, p, i18n.Tf("%s: the value is not a plan id: a plan_id looks like plan-0123456789ab", "%s: значение — не id плана: plan_id выглядит как plan-0123456789ab", k))
		}
	case "stack-job-id":
		if !isStackJobID(s) {
			return ruleErr(k, p, i18n.Tf("invalid %s: the value is not a job id: a job_id looks like stk-0123456789", "неверный %s: значение — не id задачи: job_id выглядит как stk-0123456789", k))
		}
	}
	return nil
}

// ruleError is a USAGE refusal of a schema rule (D36). errAnswer is the
// only place that turns Arg and Format into answer fields, so the CLI can
// name its flag or positional without parsing the text (G130-35).
type ruleError struct {
	Arg, Format string
	ce          *clierrors.CLIError
}

func (e *ruleError) Error() string { return e.ce.Error() }
func (e *ruleError) Unwrap() error { return e.ce }

// ruleErr is the refusal of argument k by a rule of its schema p; hint,
// when given, replaces the one that points at the argument's description.
func ruleErr(k string, p map[string]any, msg string, hint ...string) error {
	h := ruleHint(k)
	if len(hint) > 0 {
		h = hint[0]
	}
	re := &ruleError{
		Arg: k,
		ce:  clierrors.New(clierrors.CodeUsage, msg, h),
	}
	if f, ok := p["format"].(string); ok && f != "" {
		re.Format = f
	}
	return re
}

// argRefused reports whether the static rules of tool's schema refuse v
// as its argument arg (ruleArg).
func (r *Registry) argRefused(tool, arg string, v any) bool {
	t, _ := r.Lookup(tool)
	props, _ := t.InputSchema["properties"].(map[string]any)
	p, _ := props[arg].(map[string]any)
	return ruleArg(arg, p, v) != nil
}

// scopeArgs name where a call works: the project, the region, the zone.
// An empty one moved the call to the project or the zone of the profile;
// it is USAGE by the schema of every tool that takes one (D100), as the
// flags of the CLI are since D89 (cli.scopeFlags).
var scopeArgs = []string{"project_id", "region", "s3_region", "zone", "availability_zone_id"}

// noEmptyValue declares that the string arguments of t named take no empty
// value (minLength, D36): the one place a scope argument and a handler's
// own filter get the rule a filter of the registry has (listFilter.prop).
func noEmptyValue(t *Tool, names ...string) {
	props, _ := t.InputSchema["properties"].(map[string]any)
	for _, n := range names {
		if p, ok := props[n].(map[string]any); ok && p["type"] == "string" {
			withMinLength(p)
		}
	}
}

// withMinLength is p with no empty value (minLength, D36): an empty
// string is refused USAGE before the call, not read as «not given» (D100).
// The one place the rule is set: noEmptyValue sets it through here, and a
// schema whose argument is neither a scope nor a filter (agent_skill's
// group) declares it with it.
func withMinLength(p map[string]any) map[string]any {
	p["minLength"] = 1
	return p
}

// manifestChoiceArgs are the optional choice fields inside a stack manifest
// that follow the same no-empty-string rule as Decl.Choice on direct tools
// (D100): omitted selects the default, while "" or whitespace is refused USAGE.
var manifestChoiceArgs = []string{"flavor", "specification_id", "kms_key_id"}

// emptyScopeField is the path of the first scope (scopeArgs) or choice
// (manifestChoiceArgs) field with an empty or whitespace-only string value in
// the object v, a manifest of steps: "" when there is none. path names v itself.
func emptyScopeField(v any, path string) string {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if s, ok := x[k].(string); ok && strings.TrimSpace(s) == "" &&
				(slices.Contains(scopeArgs, k) || slices.Contains(manifestChoiceArgs, k)) {
				return path + "." + k
			}
			if p := emptyScopeField(x[k], path+"."+k); p != "" {
				return p
			}
		}
	case []any:
		for i, e := range x {
			if p := emptyScopeField(e, path+"["+strconv.Itoa(i)+"]"); p != "" {
				return p
			}
		}
	}
	return ""
}

// ruleHint points at the argument's description, which says where the
// value comes from.
func ruleHint(k string) string {
	return i18n.Tf("See %s in the tool's inputSchema.", "См. %s в inputSchema инструмента.", k)
}

// numberValue is v as a number, when it is one.
func numberValue(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// scalarOfType reports whether v fits a scalar schema type: boolean,
// integer, number or string. Arrays and objects are not checked: handlers
// take them in more than one form (a comma-separated string for an array,
// a JSON string for k8s_add_addon's config). Numbers come as float64 or
// json.Number from JSON, as Go integers from the stack orchestrator.
func scalarOfType(typ string, v any) bool {
	switch typ {
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "integer", "number":
		var f float64
		switch n := v.(type) {
		case float64:
			f = n
		case float32:
			f = float64(n)
		case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
			return true
		case json.Number:
			var err error
			if f, err = n.Float64(); err != nil {
				return false
			}
		default:
			return false
		}
		return typ == "number" || f == math.Trunc(f)
	}
	return true
}

func typeName(typ string) string {
	switch typ {
	case "integer":
		return i18n.T("an integer", "целым числом")
	case "number":
		return i18n.T("a number", "числом")
	case "string":
		return i18n.T("a string", "строкой")
	case "boolean":
		return i18n.T("a boolean (true or false)", "логическим значением (true или false)")
	}
	return "a " + typ
}

// ValueKind names the JSON type of v, never its value: an argument
// may be a secret, and a refusal reaches a model and a log (Астра, #2241).
func ValueKind(v any) string {
	kind := i18n.T("a number", "число")
	switch v.(type) {
	case string:
		kind = i18n.T("a string", "строка")
	case bool:
		kind = i18n.T("a boolean", "логическое значение")
	case []any:
		kind = i18n.T("an array", "массив")
	case map[string]any:
		kind = i18n.T("an object", "объект")
	}
	return kind
}

// manifestFree are the parts of the manifest of stack_plan free by their
// meaning — a map whose keys the caller names, as labels or variables —
// each with why; unknownFields does not look into them. Every other part
// is closed: a field its type does not have is refused (D108; «Риск»,
// conclusion 186, У4). The manifest has none today: each of its parts is a
// struct of known fields (TestStackPlan_FreePartsOfTheManifestAreDeclared
// holds every map of the type to a line here).
var manifestFree = map[string]string{}

// manifestField is a field of a struct of the manifest as JSON names it.
type manifestField struct {
	name string
	typ  reflect.Type
}

// manifestFields are the fields of the struct rt that encoding/json reads:
// by the name of their tag, or of the field.
func manifestFields(rt reflect.Type) []manifestField {
	var out []manifestField
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out = append(out, manifestField{name, f.Type})
	}
	return out
}

// unknownField is a field of a manifest its type does not have: its path,
// the nearest field of its level, when one is near, and the level with its
// fields (named once per level in the answer, «Риск», 186, У9).
type unknownField struct {
	Path    string `json:"path"`
	Nearest string `json:"nearest,omitempty"`
	level   string
	known   []string
}

// plainField is a name of a field a path gives as it is: one word of the
// manifest's own form. Any other name is the caller's text, which a
// manifest a cloned repository brings may make an instruction: quoted on
// one line and cut (D108; «Риск», 186, У8).
var plainField = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// fieldSegment is name k as a path names it.
func fieldSegment(k string) string {
	if plainField.MatchString(k) {
		return k
	}
	if r := []rune(k); len(r) > 64 {
		k = string(r[:64]) + "…"
	}
	return quoteCloud(k)
}

// unknownFields are the fields of v, a manifest as the caller gave it,
// that the type rt does not have, in the order of their paths: the
// decoding drops them, and a typo in a section or a limiting field would
// plan a stack other than the one meant (D108). A name is matched as
// encoding/json matches it — in any case (У5). path names v itself.
func unknownFields(v any, rt reflect.Type, path string) []unknownField {
	for rt.Kind() == reflect.Pointer {
		rt = rt.Elem()
	}
	var out []unknownField
	switch x := v.(type) {
	case map[string]any:
		if rt.Kind() != reflect.Struct || manifestFree[path] != "" {
			return nil
		}
		fields := manifestFields(rt)
		known := make([]string, 0, len(fields))
		for _, f := range fields {
			known = append(known, f.name)
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			i := slices.IndexFunc(fields, func(f manifestField) bool { return strings.EqualFold(f.name, k) })
			if i < 0 {
				out = append(out, unknownField{Path: path + "." + fieldSegment(k), Nearest: nearestName(k, known), level: path, known: known})
				continue
			}
			out = append(out, unknownFields(x[k], fields[i].typ, path+"."+k)...)
		}
	case []any:
		if rt.Kind() != reflect.Slice && rt.Kind() != reflect.Array {
			return nil
		}
		for i, e := range x {
			out = append(out, unknownFields(e, rt.Elem(), path+"["+strconv.Itoa(i)+"]")...)
		}
	}
	return out
}

// canonicalizeManifest rejects conflicting case-variants of the same logical
// field at any level of a manifest (e.g. "kafka" and "Kafka", or "cpu" and
// "CPU") with USAGE and returns a normalized copy whose struct keys match
// their canonical JSON tag names. Using this single canonical representation
// for presence checks, JSON decoding and value validation prevents split-brain
// between raw maps and encoding/json case-insensitive merging.
func canonicalizeManifest(v any, rt reflect.Type, path string) (any, error) {
	for rt.Kind() == reflect.Pointer {
		rt = rt.Elem()
	}
	switch x := v.(type) {
	case map[string]any:
		if rt.Kind() != reflect.Struct || manifestFree[path] != "" {
			return v, nil
		}
		fields := manifestFields(rt)
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		canon := make(map[string]any, len(x))
		seen := make(map[string]string, len(x))
		for _, k := range keys {
			i := slices.IndexFunc(fields, func(f manifestField) bool { return strings.EqualFold(f.name, k) })
			if i < 0 {
				continue
			}
			cname := fields[i].name
			if prev, dup := seen[cname]; dup {
				return nil, clierrors.New(clierrors.CodeUsage,
					i18n.Tf("invalid manifest: %s is specified more than once with different letter cases (%s and %s); nothing was planned",
						"неверный манифест: поле %s указано несколько раз в разном регистре (%s и %s); план не создан",
						path+"."+cname, fieldSegment(prev), fieldSegment(k)),
					i18n.T("Keep one spelling of the field in the manifest and try again.",
						"Оставьте одно написание поля в манифесте и повторите попытку."))
			}
			seen[cname] = k
			child, err := canonicalizeManifest(x[k], fields[i].typ, path+"."+cname)
			if err != nil {
				return nil, err
			}
			canon[cname] = child
		}
		return canon, nil
	case []any:
		if rt.Kind() != reflect.Slice && rt.Kind() != reflect.Array {
			return v, nil
		}
		out := make([]any, len(x))
		for i, e := range x {
			child, err := canonicalizeManifest(e, rt.Elem(), path+"["+strconv.Itoa(i)+"]")
			if err != nil {
				return nil, err
			}
			out[i] = child
		}
		return out, nil
	default:
		return v, nil
	}
}

// nearestName is the name of known nearest to name by its letters, when
// it is within a third of its length: a typo, not another word.
func nearestName(name string, known []string) string {
	best, bestD := "", len(name)/3+1
	for _, k := range known {
		if d := editDistance(strings.ToLower(name), strings.ToLower(k)); d < bestD {
			best, bestD = k, d
		}
	}
	return best
}

// editDistance is the Levenshtein distance of a and b.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

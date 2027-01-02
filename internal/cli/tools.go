// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/gateway"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/jsoncheck"
	"github.com/shatim-ops/evo-cli/internal/login"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/sgrules"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// cliEngineFactory builds engines with the same configuration as the
// MCP server: credentials, profile, project and region resolve exactly as
// for every other command. A run builds it once (newRootCmd, registryOf);
// tests count the builds.
func cliEngineFactory(overrides map[string]any) (*engine.Engine, error) {
	if overrides == nil {
		overrides = map[string]any{}
	}
	return toolEngine(overrides)
}

var newRegistry = func() *tools.Registry {
	reg := tools.New(cliEngineFactory)
	declareStateDir(reg)
	return reg
}

// declareStateDir tells a registry the directory its engines are built
// with (stateDir). Without a working directory none is declared: no engine
// is built either, and a call that would write is refused.
func declareStateDir(reg interface{ SetStateDir(string) }) {
	if dir, err := stateDir(); err == nil {
		reg.SetStateDir(dir)
	}
}

// registryKey is the context key of the registry of a run (withRegistry).
type registryKey struct{}

// withRegistry is ctx carrying reg: the root command builds the registry
// once for a run and hands it to the command that runs.
func withRegistry(ctx context.Context, reg *tools.Registry) context.Context {
	return context.WithValue(ctx, registryKey{}, reg)
}

// registryOf is the registry of the run cmd belongs to; a command run
// outside a root builds its own.
func registryOf(cmd *cobra.Command) *tools.Registry {
	if ctx := cmd.Context(); ctx != nil {
		if reg, ok := ctx.Value(registryKey{}).(*tools.Registry); ok {
			return reg
		}
	}
	return newRegistry()
}

// toolEngine builds the engines of the tools and of their previews
// (tests replace it to reach a fake cloud).
var toolEngine = buildEngine

// cmdPrinter is output.New writing to the command's streams (tests replace
// them with buffers).
func cmdPrinter(cmd *cobra.Command) *output.Printer {
	if cmd.OutOrStdout() == os.Stdout && cmd.ErrOrStderr() == os.Stderr {
		return output.New(flagJSON, flagNoColor)
	}
	mode := output.ModePlain
	if flagJSON {
		mode = output.ModeJSON
	}
	return output.NewWithWriters(cmd.OutOrStdout(), cmd.ErrOrStderr(), mode, false)
}

func newToolsCmd(reg *tools.Registry) *cobra.Command {
	cmd := asGroup(&cobra.Command{
		Use: "tools",
		Short: i18n.T("List, describe and call any of the evo tools (the same ones the MCP server exposes)",
			"Список, описание и вызов инструментов evo (тех же, что у MCP-сервера)"),
		Long: i18n.T(`Every operation the MCP server exposes is available here as a tool.

  evo tools list [--group vm]
  evo tools describe vm_get
  evo tools call vm_get --arg name=web

Tools that create paid resources or delete data ask for confirmation the same
way as the other commands: a prompt on a terminal, --yes to confirm in
advance, --dry-run to see the preview only; without a terminal and without
--yes the call stops with exit code 3. The CLI uses Russian by default and
English with EVO_LANG=en for tool descriptions, result messages and diagnostics.
With --json, evo's messages are in English; JSON keys and status codes stay the
same. The service's own text is passed through in its original language.`, `Любая операция MCP-сервера доступна здесь как инструмент.

  evo tools list [--group vm]
  evo tools describe vm_get
  evo tools call vm_get --arg name=web

Инструменты, которые создают платные ресурсы или удаляют данные, спрашивают
подтверждение так же, как остальные команды: вопрос на терминале, --yes —
согласие заранее, --dry-run — только превью; без терминала и без --yes вызов
завершается с кодом 3. Описания инструментов, сообщения в результатах
и диагностика evo по умолчанию русские, с EVO_LANG=en — английские.
С --json сообщения evo английские. Ключи JSON и коды статусов одинаковы
в обоих языках. Собственный текст сервиса передаётся на языке источника.`),
	})
	cmd.AddCommand(newToolsListCmd(reg), newToolsDescribeCmd(), newToolsCallCmd(reg))
	return cmd
}

// --- tools list ---

// toolInfo is the JSON form of a tool in 'tools list' and 'tools describe'.
type toolInfo struct {
	Name     string `json:"name"`
	Group    string `json:"group"`
	Mutating bool   `json:"mutating"`
	// SideEffects: not a read although it takes no consent
	// (tools.HasSideEffects: stack_status advances the stack).
	SideEffects bool           `json:"side_effects,omitempty"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema,omitempty"`
	// line is the 'tools list' table's description (toolSummary); not
	// in the JSON.
	line string
}

func newToolsListCmd(reg *tools.Registry) *cobra.Command {
	var group, search string
	cmd := &cobra.Command{
		Use: "list",
		Short: i18n.T("List the tools: name, group, whether it changes anything, description",
			"Список инструментов: имя, группа, меняет ли что-то, описание"),
		Args: noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			p := cmdPrinter(cmd)
			if group != "" && !slices.Contains(reg.Groups(), group) {
				return moduleLookupError(cmd, i18n.T("unknown group", "неизвестная группа"),
					i18n.T("Groups: ", "Группы: ")+strings.Join(reg.Groups(), ", "))
			}
			words := strings.Fields(strings.ToLower(search))
			if cmd.Flags().Changed("search") && len(words) == 0 {
				return clerrors.New(clerrors.CodeUsage, i18n.T("--search needs at least one word", "укажите хотя бы одно слово для --search"), "")
			}
			list := make([]toolInfo, 0)
			for _, t := range registryOf(cmd).Tools() {
				if group != "" && t.Group != group {
					continue
				}
				line := toolSummary(t)
				if len(words) > 0 && !matchesTool(t, line, words) {
					continue
				}
				list = append(list, toolInfo{Name: t.Name, Group: t.Group, Mutating: t.Mutating, SideEffects: tools.HasSideEffects(t),
					Description: t.Description, line: line})
			}
			// Registration order scatters a group over the list; by group,
			// then by name, a group reads as one block.
			sort.Slice(list, func(i, j int) bool {
				if list[i].Group != list[j].Group {
					return list[i].Group < list[j].Group
				}
				return list[i].Name < list[j].Name
			})
			if p.IsJSON() {
				return p.JSON(list)
			}
			if len(list) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), i18n.T("No matching tools.", "Подходящих инструментов не найдено."))
				return nil
			}
			rows := make([][]string, len(list))
			for i, t := range list {
				mut := yesNo(t.Mutating)
				if t.SideEffects {
					mut = i18n.T("side effects", "побочно")
				}
				rows[i] = []string{output.SanitizeCell(t.Name), output.SanitizeCell(t.Group), mut, output.SanitizeCell(t.line)}
			}
			p.Table([]string{i18n.T("NAME", "ИМЯ"), i18n.T("GROUP", "ГРУППА"), i18n.T("MUTATING", "МЕНЯЕТ"),
				i18n.T("DESCRIPTION", "ОПИСАНИЕ")}, rows)
			return nil
		},
	}
	cmd.Flags().StringVar(&search, "search", "", i18n.T("Match all words in the name, group or descriptions (English and Russian)",
		"Найти все слова в имени, группе или описаниях на русском и английском языках"))
	_ = cmd.RegisterFlagCompletionFunc("search", cobra.NoFileCompletions)
	cmd.Flags().StringVar(&group, "group", "", i18n.T("Show only this group (", "Только эта группа (")+strings.Join(reg.Groups(), ", ")+")")
	_ = cmd.RegisterFlagCompletionFunc("group", func(cmd *cobra.Command, _ []string, _ string) ([]string, cobra.ShellCompDirective) {
		return registryOf(cmd).Groups(), cobra.ShellCompDirectiveNoFileComp
	})
	return cmd
}

func matchesTool(t tools.Tool, line string, words []string) bool {
	text := strings.ToLower(strings.Join([]string{t.Name, t.Group, t.Description, t.ShortRU, t.DescriptionRU, line}, " "))
	for _, word := range words {
		if !strings.Contains(text, word) {
			return false
		}
	}
	return true
}

// abbreviations end with a dot that does not end the sentence.
var abbreviations = []string{"e.g", "i.e", "incl", "etc"}

// endsWithAbbreviation reports whether s ends with one of abbreviations as
// a whole word ("incl", not "…pincl").
func endsWithAbbreviation(s string) bool {
	for _, a := range abbreviations {
		if rest, ok := strings.CutSuffix(s, a); ok && (rest == "" || strings.ContainsAny(rest[len(rest)-1:], " ([")) {
			return true
		}
	}
	return false
}

// summary returns the first sentence of s, cut to max runes.
func summary(s string, max int) string {
	for i := 0; i+1 < len(s); i++ {
		if s[i] == '.' && s[i+1] == ' ' && !endsWithAbbreviation(s[:i]) {
			s = s[:i+1]
			break
		}
	}
	r := []rune(s)
	if len(r) > max {
		return string(r[:max-1]) + "…"
	}
	return s
}

// toolDescription is the tool's description in the language of the CLI:
// the English one (as MCP sends it), or the Russian summary and the rest of
// the Russian description. --json keeps the English one: it is the tool's
// definition, as the agent gets it.
func toolDescription(t tools.Tool) string {
	if i18n.Lang() == i18n.RU && t.ShortRU != "" && t.DescriptionRU != "" {
		return t.ShortRU + ".\n\n" + t.DescriptionRU
	}
	return t.Description
}

// toolSummary is the line of a tool in 'tools list': the first sentence of
// its description in the language of the CLI.
func toolSummary(t tools.Tool) string {
	if i18n.Lang() == i18n.RU && t.ShortRU != "" {
		return summary(t.ShortRU, 80)
	}
	return summary(t.Description, 80)
}

// --- tools describe ---

func newToolsDescribeCmd() *cobra.Command {
	var field string
	cmd := &cobra.Command{
		Use:               "describe <name>",
		Short:             i18n.T("Show a tool's description and arguments", "Описание и аргументы инструмента"),
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeToolNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			t, err := lookupTool(cmd, args[0])
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("field") {
				return describeField(cmd, t, field)
			}
			p := cmdPrinter(cmd)
			if p.IsJSON() {
				return p.JSON(toolInfo{Name: t.Name, Group: t.Group, Mutating: t.Mutating, SideEffects: tools.HasSideEffects(t),
					Description: t.Description, InputSchema: t.InputSchema})
			}
			w := cmd.OutOrStdout()
			fmt.Fprintf(w, i18n.T("%s (group %s", "%s (группа %s"), t.Name, t.Group)
			if t.Mutating {
				fmt.Fprint(w, i18n.T(", mutating: asks for confirmation", ", меняет ресурсы: спрашивает подтверждение"))
			} else if tools.IsSensitive(t) {
				fmt.Fprint(w, i18n.T(", reveals a secret: asks for confirmation", ", показывает секрет: спрашивает подтверждение"))
			} else if tools.HasSideEffects(t) {
				fmt.Fprint(w, i18n.T(", side effects without confirmation", ", побочные эффекты без подтверждения"))
			}
			fmt.Fprintf(w, ")\n\n%s\n\n", toolDescription(t))
			params := schemaParams(t)
			if len(params) == 0 {
				fmt.Fprintln(w, i18n.T("No arguments.", "Аргументов нет."))
				return nil
			}
			fmt.Fprintln(w, i18n.T("Arguments (--arg name=value):", "Аргументы (--arg имя=значение):"))
			rows := make([][]string, len(params))
			for i, a := range params {
				req := ""
				if a.Required {
					req = i18n.T("required", "обязателен")
				}
				desc, _ := flagDesc(t, a)
				rows[i] = []string{a.Name, a.Type, req, desc}
			}
			p.Table([]string{i18n.T("NAME", "ИМЯ"), i18n.T("TYPE", "ТИП"), i18n.T("REQUIRED", "ОБЯЗАТЕЛЬНЫЙ"),
				i18n.T("DESCRIPTION", "ОПИСАНИЕ")}, rows)
			return nil
		},
	}
	cmd.Flags().StringVar(&field, "field", "", i18n.T("Describe one field by its dot-separated path, including fields of array items",
		"Показать поле по пути через точку, в том числе внутри элемента массива"))
	_ = cmd.RegisterFlagCompletionFunc("field", cobra.NoFileCompletions)
	return cmd
}

// param is one argument of a tool, from its JSON schema.
type param struct {
	Name     string
	Type     string // string, integer, number, boolean, array, object
	ItemType string // for arrays
	// ItemsNotEmpty: the schema refuses an empty item (minLength of the
	// items), so an empty value between commas goes to the tool's check
	// and is USAGE there, as over MCP — it is not dropped.
	ItemsNotEmpty bool
	Required      bool
	Description   string
	Default       any // the schema's "default", when it declares one
}

// schemaParams lists the tool's arguments, required first, then by name.
// confirmed is left out: consent is given with --yes or at the prompt.
func schemaParams(t tools.Tool) []param {
	return slices.DeleteFunc(schemaFields(t.InputSchema), func(p param) bool { return p.Name == "confirmed" })
}

func requiredFields(schema map[string]any) map[string]bool {
	required := map[string]bool{}
	switch r := schema["required"].(type) {
	case []string:
		for _, n := range r {
			required[n] = true
		}
	case []any:
		for _, n := range r {
			if s, ok := n.(string); ok {
				required[s] = true
			}
		}
	}
	return required
}

func schemaFields(schema map[string]any) []param {
	props, _ := schema["properties"].(map[string]any)
	required := requiredFields(schema)
	var out []param
	for name, v := range props {
		m, _ := v.(map[string]any)
		a := param{Name: name, Required: required[name]}
		a.Type, _ = m["type"].(string)
		a.Description, _ = m["description"].(string)
		a.Default = m["default"]
		if items, ok := m["items"].(map[string]any); ok {
			a.ItemType, _ = items["type"].(string)
			min, _ := items["minLength"].(int)
			a.ItemsNotEmpty = min > 0
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Required != out[j].Required {
			return out[i].Required
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func lookupTool(cmd *cobra.Command, name string) (tools.Tool, error) {
	t, ok := registryOf(cmd).Lookup(name)
	if !ok {
		// The name is not repeated: it may be anything typed, a secret in
		// the wrong place included (#2353).
		return tools.Tool{}, moduleLookupError(cmd, i18n.T("unknown tool", "неизвестный инструмент"),
			i18n.T("Run 'evo tools list' to see the tools.", "Список инструментов: 'evo tools list'."))
	}
	return t, nil
}

func completeToolNames(cmd *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	var names []string
	for _, t := range registryOf(cmd).Tools() {
		names = append(names, t.Name)
	}
	return names, cobra.ShellCompDirectiveNoFileComp
}

// --- tools call ---

func addConfirmPreviewFlag(cmd *cobra.Command) {
	cmd.Flags().StringVar(&flagConfirmPreview, "confirm-preview", "", i18n.T("Confirm a previous preview", "Подтвердить предыдущее превью"))
	_ = cmd.RegisterFlagCompletionFunc("confirm-preview", cobra.NoFileCompletions)
}

func newToolsCallCmd(reg *tools.Registry) *cobra.Command {
	files := map[string]string{}
	var (
		argPairs []string
		argsJSON string
		argsFile string
		wait     bool
	)
	cmd := &cobra.Command{
		Use:               "call <name>",
		Short:             i18n.T("Call a tool and print its JSON result", "Вызвать инструмент и напечатать его ответ (JSON)"),
		Long:              i18n.T(toolsCallHelpEN, toolsCallHelpRU),
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeToolNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runToolsCall(cmd, args[0], argsFile, argsJSON, argPairs, wait, files)
		},
	}
	addConfirmPreviewFlag(cmd)
	cmd.Flags().StringArrayVar(&argPairs, "arg", nil, i18n.T("Tool argument as name=value (repeatable)", "Аргумент инструмента: имя=значение (флаг повторяется)"))
	cmd.Flags().StringVar(&argsJSON, "args-json", "", i18n.T("Tool arguments as a JSON object", "Аргументы инструмента объектом JSON"))
	cmd.Flags().StringVar(&argsFile, "args-file", "", i18n.T("Read tool arguments from a JSON file or stdin (-)", "Прочитать аргументы инструмента из файла JSON или stdin (-)"))
	cmd.Flags().BoolVar(&wait, "wait", false, i18n.T("For tools that take wait (provision, deploy_apply, the deletes): their wait argument, --wait=false answers at once. For tools that take wait_seconds (*_operation, stack_status): wait for the final state, polling with backoff up to the tool's limit",
		"Для инструментов с wait (provision, deploy_apply, удаления) — их аргумент wait, --wait=false отвечает сразу. Для инструментов с wait_seconds (*_operation, stack_status) — ждать конечного состояния, опрашивая с нарастающей паузой до предела инструмента"))
	// Only named file flags can supply an external secret, including
	// when the generic call command is used instead of a group command.
	for _, t := range reg.Tools() {
		op := t.Decl.Op
		if !t.Decl.External || op == nil {
			continue
		}
		for _, arg := range slices.Concat(op.SecretArgs, op.ObjectArgs) {
			flag := secretFileFlag(strings.ReplaceAll(arg, "_", "-"))
			if cmd.Flags().Lookup(flag) == nil {
				files[flag] = arg
				cmd.Flags().String(flag, "", i18n.T("Module argument file or '-' for stdin", "Файл аргумента модуля или '-' для stdin"))
			}
		}
	}
	return cmd
}

const toolsCallHelpRU = `Вызвать инструмент и напечатать его ответ (JSON) как есть.
Сообщения evo и диагностика по умолчанию русские, с EVO_LANG=en — английские.
Если инструмент вернул ошибку, его ответ идёт в stdout, а диагностика evo —
в stderr. С --json тексты evo английские, JSON ошибки идёт только в stderr.
Ключи JSON, коды и текст самого сервиса сохраняются.

Аргументы берутся из --args-file, затем из --args-json, затем из --arg
(более поздние перекрывают ранние). Значения --arg приводятся к типам схемы
инструмента: integer, number и boolean разбираются; array — список через
запятую (или массив JSON); object — JSON. Имена и типы из JSON
сверяются со схемой так же, как в MCP (массив можно передать и строкой
через запятую); null означает «не задан».

  evo tools call list_zones
  evo tools call vm_get --arg name=web
  evo tools call open_ports --arg security_group=web-sg --arg ports=80,443 --yes
  evo tools call pg_operation --arg operation_id=OP --wait

Коды выхода: 0 — успех; 3 — нет подтверждения; ошибка инструмента с кодом
(API_UNREACHABLE, AUTH_FAILED, …) — код выхода этого кода, как у других
команд (см. docs/exit-codes.md); без кода — 4, если инструмент сообщил, что
объект не найден, иначе 5.`

const toolsCallHelpEN = `Call a tool and print its JSON result as is.
By default evo's messages and diagnostics are in Russian; EVO_LANG=en selects
English. If the tool returns an error, its result goes to stdout and evo's
diagnostic goes to stderr. With --json evo uses English and sends the JSON
error to stderr only. Keys, codes and service text are preserved.

Arguments come from --args-file, then --args-json, then --arg (later ones
win). --arg values are converted by the tool's schema: integer, number and
boolean are parsed; an array is a comma-separated list (or a JSON array);
an object is JSON. Names and types from the JSON sources are checked
against the schema as MCP checks them (an array may also be a
comma-separated string); null means "not given".

  evo tools call list_zones
  evo tools call vm_get --arg name=web
  evo tools call open_ports --arg security_group=web-sg --arg ports=80,443 --yes
  evo tools call pg_operation --arg operation_id=OP --wait

Exit codes: 0 success; 3 confirmation not given; an error the tool reports
with a code (API_UNREACHABLE, AUTH_FAILED, ...) exits as that code does for
any other command (see docs/exit-codes.md); without a code, 4 when the tool
reported that something was not found, 5 otherwise.`

func runToolsCall(cmd *cobra.Command, name, argsFile, argsJSON string, argPairs []string, wait bool, files map[string]string) error {
	t, err := lookupTool(cmd, name)
	if err != nil {
		return err
	}
	if cmd.Flags().Changed("args-file") && argsFile == "" {
		return externalArgError("--args-file")
	}
	// File flags are registered across operations. Count all of them
	// before an unsupported flag can compete for the selected tool's input.
	if err := checkExternalStdin(cmd, argsFile, slices.Collect(maps.Values(files))); err != nil {
		return err
	}
	input := toolFileInput{stdin: cmd.InOrStdin(), values: map[string]any{}}
	for _, flag := range slices.Sorted(maps.Keys(files)) {
		arg := files[flag]
		if !cmd.Flags().Changed(flag) {
			continue
		}
		p := param{Name: arg, Type: "string"}
		secret := t.CLI.SecretFiles[arg]
		if !t.Decl.External || t.Decl.Op == nil {
			return externalArgError(arg)
		}
		if !secret {
			if !slices.Contains(t.Decl.Op.ObjectArgs, arg) {
				return externalArgError(arg)
			}
			p.Type = "object"
		}
		value, _, err := externalFlag(cmd, p, strings.TrimSuffix(flag, "-file"), secret)
		if err != nil {
			return err
		}
		input.values[arg] = value
	}
	callArgs, err := buildToolArgs(t, argsFile, argsJSON, argPairs, input)
	if err != nil {
		if unknown, ok := err.(*unknownGroupError); ok {
			return moduleLookupError(cmd, unknown.Message, unknown.Hint)
		}
		return err
	}
	if cmd.Flags().Changed("confirm-preview") && flagConfirmPreview == "" && !hasPreviewToken(t) {
		return clerrors.New(clerrors.CodeUsage, i18n.T("Provide a non-empty --confirm-preview value.", "Укажите непустое значение --confirm-preview."), helpHint(cmd))
	}
	if cmd.Flags().Changed("confirm-preview") && (callArgs["preview_token"] != nil || flagConfirmPreview == "") {
		return clerrors.New(clerrors.CodeUsage, i18n.T("Pass a non-empty preview_token either as an argument or with --confirm-preview, only once.", "Укажите непустой preview_token один раз, в аргументах или через --confirm-preview."), helpHint(cmd))
	}
	if cmd.Flags().Changed("wait") {
		if err := applyWait(t, wait, callArgs); err != nil {
			return err
		}
	}
	text, err := invokeTool(cmd.Context(), cmd, t, callArgs, false, callHints(t.Name))
	// With --json a tool error goes to stderr only, as {"error":…}, and
	// stdout stays empty, as in the command trees: pg_get without an id
	// printed its error body to stdout too, ar_get did not (QA-12).
	if text != "" && (err == nil || !flagJSON) {
		fmt.Fprintln(cmd.OutOrStdout(), text)
	}
	return err
}

// agent_skill checks its group enum before the tool is invoked. Preserve
// that specific lookup failure without matching localized error text.
type unknownGroupError struct{ *clerrors.CLIError }

func (e *unknownGroupError) Unwrap() error { return e.CLIError }

type toolFileInput struct {
	stdin  io.Reader
	values map[string]any
}

// buildToolArgs merges the argument sources and checks them against the
// tool's schema.
func buildToolArgs(t tools.Tool, file, rawJSON string, pairs []string, files ...toolFileInput) (map[string]any, error) {
	args := map[string]any{}
	var input toolFileInput
	if len(files) != 0 {
		input = files[0]
	}
	if file != "" {
		var data []byte
		var err error
		if t.Decl.External {
			data, err = externalFile(file, input.stdin)
			if err != nil {
				return nil, err
			}
		} else {
			data, _, err = localSource(file, input.stdin, true).Read(manifestLimit)
			if err != nil {
				return nil, inputError("--args-file", "", err)
			}
		}
		if err := mergeJSONArgs(t, args, data, "--args-file"); err != nil {
			return nil, err
		}
	}
	if rawJSON != "" {
		if err := mergeJSONArgs(t, args, []byte(rawJSON), "--args-json"); err != nil {
			return nil, err
		}
	}
	params := map[string]param{}
	for _, p := range schemaParams(t) {
		params[p.Name] = p
	}
	paramOf := func(name string) (param, bool) {
		if p, ok := params[name]; ok {
			return p, true
		}
		if canon := tools.LegacyArgTarget(t.Name, name); canon != "" {
			if p, ok := params[canon]; ok {
				return p, true
			}
		}
		return param{}, false
	}
	// A misspelt name in JSON is refused as one of --arg is; its types are
	// checked below, by the tool's own check.
	unknown := 0
	for name, v := range args {
		if name == "confirmed" {
			continue // refused below with a hint
		}
		if v == nil && !t.Decl.External {
			delete(args, name) // null: as if not given
			continue
		}
		if _, known := paramOf(name); !known {
			unknown++
		}
	}
	if unknown > 0 {
		// Counted, not named: a key of the JSON may be a value typed in
		// the wrong place, as a pair of --arg may (Астра, #2386).
		return nil, unknownArgError(t, i18n.Tf("%s does not take %d argument(s) of the JSON", "%s не принимает аргументов JSON: %d", t.Name, unknown))
	}
	for i, pair := range pairs {
		name, value, ok := strings.Cut(pair, "=")
		if !ok || name == "" {
			// The pair is named by its place, not its text: the text may be
			// a value, and a value may be a secret (Астра, #2256).
			return nil, clerrors.New(clerrors.CodeUsage, i18n.Tf("--arg number %d: want name=value", "--arg номер %d: нужно имя=значение", i+1), "")
		}
		p, known := paramOf(name)
		if !known {
			// What stands before the first "=" is a name only when the
			// tool takes it: else it may be part of a value (a secret in
			// Base64 ends with "="), so the pair is named by its place
			// (Астра, #2316).
			return nil, unknownArgError(t, i18n.Tf("%s has no argument named by --arg number %d", "у %s нет аргумента, названного в --arg номер %d", t.Name, i+1))
		}
		if t.Name == "k8s_helm" && name == "set" && !strings.HasPrefix(strings.TrimSpace(value), "[") {
			if value != "" {
				prev, _ := args[name].([]any)
				args[name] = append(prev, value)
			}
			continue
		}
		if t.Decl.External {
			if t.CLI.SecretFiles[name] {
				return nil, externalArgError(name)
			}
			v, err := externalArg(p, value)
			if err != nil {
				return nil, err
			}
			args[name] = v
			continue
		}
		v, err := coerceArg(p, value)
		if err != nil {
			return nil, clerrors.New(clerrors.CodeUsage, fmt.Sprintf("--arg %s: %v", name, err), "")
		}
		args[name] = v
	}
	for name, value := range input.values {
		if _, exists := args[name]; exists {
			return nil, externalArgError(name)
		}
		args[name] = value
	}
	if _, ok := args["confirmed"]; ok {
		return nil, clerrors.New(clerrors.CodeUsage, i18n.T("confirmed is not an argument here", "confirmed здесь не аргумент"),
			i18n.T("Confirm with --yes or at the prompt; --dry-run shows the preview only.",
				"Подтвердите флагом --yes или ответом на вопрос; --dry-run покажет только превью."))
	}
	// The types of the arguments and the enum values: the check every call
	// of the tool makes, MCP included (tools.CheckArgs, spec.md REQ-8) — a
	// string where the schema wants a number would otherwise reach the
	// handler, which silently takes its default; a string for an array is
	// the form MCP takes ("80,443").
	if err := tools.CheckArgs(t, args); err != nil {
		if t.Name == "agent_skill" {
			_, group := args["group"].(string)
			if ce, ok := err.(*clerrors.CLIError); ok && group && ce.Code == clerrors.CodeUsage {
				return nil, &unknownGroupError{ce}
			}
		}
		return nil, err
	}
	for name, v := range args {
		if items, ok := v.([]any); ok {
			p, _ := paramOf(name)
			if err := checkItems(p, items); err != nil {
				return nil, clerrors.New(clerrors.CodeUsage, i18n.Tf("argument %s: %v", "аргумент %s: %v", name, err), describeHint(t.Name))
			}
		}
	}
	var missing []string
	for _, p := range schemaParams(t) {
		// An empty string is no value: the handler would answer
		// "required" as a tool error (exit 5) instead of a usage error.
		if v, ok := args[p.Name]; p.Required && (!ok || v == "") {
			missing = append(missing, p.Name)
		}
	}
	if len(missing) > 0 {
		return nil, clerrors.New(clerrors.CodeUsage,
			i18n.Tf("%s: missing required argument(s): %s", "%s: не заданы обязательные аргументы: %s", t.Name, strings.Join(missing, ", ")),
			describeHint(t.Name))
	}
	return args, nil
}

func describeHint(tool string) string {
	return i18n.Tf("Run 'evo tools describe %s'.", "Аргументы инструмента: 'evo tools describe %s'.", tool)
}

func mergeJSONArgs(t tools.Tool, dst map[string]any, data []byte, from string) error {
	if !jsoncheck.ValidUnicode(data) {
		return tools.JSONEncodingError()
	}
	var m map[string]any
	if t.Decl.External {
		if err := t.CheckExternalSource(data); err != nil {
			return err
		}
	}
	if op := t.Decl.Op; op != nil && op.Kind != "" {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if dec.Decode(&m) != nil {
			return externalArgError(from)
		}
		for name := range t.CLI.SecretFiles {
			if _, ok := m[name]; ok {
				return externalArgError(name)
			}
		}
	} else if err := json.Unmarshal(data, &m); err != nil {
		return clerrors.New(clerrors.CodeUsage, from+": "+tools.JSONProblem(err), "")
	}
	for k, v := range m {
		dst[k] = v
	}
	return nil
}

func externalArgError(name string) error {
	return clerrors.New(clerrors.CodeUsage, i18n.Tf("Invalid argument %s", "Некорректный аргумент %s", name), "")
}

// Parse an external value without echoing it or converting numbers through
// float64. Validate object bytes before decoding loses duplicate keys.
func externalArg(p param, raw string) (any, error) {
	switch p.Type {
	case "integer":
		if _, err := strconv.ParseInt(raw, 10, 64); err != nil || !json.Valid([]byte(raw)) {
			return nil, externalArgError(p.Name)
		}
		return json.Number(raw), nil
	case "object", "array":
		if !json.Valid([]byte(raw)) {
			return nil, externalArgError(p.Name)
		}
		if err := tools.CheckExternalJSON([]byte(`{"arg":` + raw + `}`)); err != nil {
			return nil, clerrors.New(clerrors.CodeUsage, fmt.Sprintf("%s: %v", p.Name, err), "")
		}
		d := json.NewDecoder(strings.NewReader(raw))
		d.UseNumber()
		var v any
		if d.Decode(&v) != nil {
			return nil, externalArgError(p.Name)
		}
		return v, nil
	default:
		v, err := coerceArg(p, raw)
		if err != nil {
			return nil, externalArgError(p.Name)
		}
		return v, nil
	}
}

// unknownArgError refuses an argument the tool does not take: msg names it
// (a key of JSON by its name, a pair of --arg by its place), the hint lists
// the arguments the tool takes.
func unknownArgError(t tools.Tool, msg string) error {
	var names []string
	for _, p := range schemaParams(t) {
		names = append(names, p.Name)
	}
	takes := i18n.T("no arguments", "нет аргументов")
	if len(names) > 0 {
		takes = strings.Join(names, ", ")
	}
	return clerrors.New(clerrors.CodeUsage, msg,
		i18n.Tf("%s takes: %s. See 'evo tools describe %s'.", "Аргументы %s: %s. Подробнее: 'evo tools describe %s'.", t.Name, takes, t.Name))
}

// coerceArg converts a --arg value to the type the schema declares, in the
// form a JSON decoder would produce (numbers as float64, arrays as []any).
func coerceArg(p param, value string) (any, error) {
	switch p.Type {
	case "integer":
		n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if stderrors.Is(err, strconv.ErrRange) {
			// Digits too long for the parser are an integer out of range:
			// the tool's check refuses it in its own words, as over MCP.
			if f, ferr := strconv.ParseFloat(strings.TrimSpace(value), 64); ferr == nil && !math.IsInf(f, 0) {
				return f, nil
			}
		}
		if err != nil {
			return nil, stderrors.New(i18n.T("the value is not an integer", "значение — не целое число"))
		}
		return float64(n), nil
	case "number":
		f, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		// NaN and ±Inf parse, but JSON cannot carry them.
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, stderrors.New(i18n.T("the value is not a number", "значение — не число"))
		}
		return f, nil
	case "boolean":
		b, err := strconv.ParseBool(strings.TrimSpace(value))
		if err != nil {
			return nil, stderrors.New(i18n.T("the value is not true or false", "значение — не true и не false"))
		}
		return b, nil
	case "array":
		if strings.HasPrefix(strings.TrimSpace(value), "[") {
			if !jsoncheck.ValidUnicode([]byte(value)) {
				return nil, tools.JSONEncodingError()
			}
			var a []any
			if err := json.Unmarshal([]byte(value), &a); err != nil {
				return nil, stderrors.New(i18n.T("the value is not a JSON array", "значение — не массив JSON"))
			}
			if err := checkItems(p, a); err != nil {
				return nil, err
			}
			return a, nil
		}
		if p.ItemType == "object" || p.ItemType == "array" {
			// JSON items contain commas themselves: one value, one item.
			v, err := coerceArg(param{Type: p.ItemType}, value)
			if err != nil {
				return nil, err
			}
			return []any{v}, nil
		}
		out := []any{}
		for _, part := range strings.Split(value, ",") {
			part = strings.TrimSpace(part)
			if part == "" && !p.ItemsNotEmpty {
				continue
			}
			v, err := coerceArg(param{Type: p.ItemType}, part)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case "object":
		if !jsoncheck.ValidUnicode([]byte(value)) {
			return nil, tools.JSONEncodingError()
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(value), &m); err != nil {
			// The kind and place of the error, not the decoder's text: it
			// quotes the value (release audit rc.1, A19-28).
			return nil, stderrors.New(tools.JSONProblem(err))
		}
		return m, nil
	}
	return value, nil
}

// checkItems checks the items of a JSON array against the item type of p
// by the rule of the tool's own check for a scalar (tools.CheckArgs):
// ports=[80,"x"] is refused as ports=80,x is, and so is ports [80,"x"] in
// --args-json, as the CLI always did. It is the one check the CLI makes
// beyond the tool's: MCP leaves the items to the handler (docs/mcp.md:
// "arrays are not checked by type"), which refuses a port "x" but drops a
// domain 1 of cert_issue_le dns_names silently. Checking the items in
// tools.CheckArgs would refuse over MCP what MCP takes in 1.1 — a question
// to the owner (report of PR 6, spec.md REQ-8); until then the CLI keeps
// its check, and nothing the CLI took is refused.
func checkItems(p param, items []any) error {
	if p.ItemType == "" {
		return nil
	}
	for i, v := range items {
		name := fmt.Sprintf("%s[%d]", p.Name, i)
		// The tool's check takes any array or object (above); an item of
		// an array of objects is an object, as the CLI always required.
		_, isObject := v.(map[string]any)
		_, isArray := v.([]any)
		if p.ItemType == "object" && !isObject || p.ItemType == "array" && !isArray {
			return fmt.Errorf(i18n.T("%s must be a JSON %s, got %s", "%s должен быть JSON %s, получено: %s"), name, p.ItemType, tools.ValueKind(v))
		}
		item := tools.Tool{Name: p.Name, InputSchema: map[string]any{"type": "object",
			"properties": map[string]any{name: map[string]any{"type": p.ItemType}}}}
		if err := tools.CheckArgs(item, map[string]any{name: v}); err != nil {
			var ce *clerrors.CLIError
			if stderrors.As(err, &ce) {
				return stderrors.New(ce.Message)
			}
			return err
		}
	}
	return nil
}

// applyWait is --wait of evo tools call, given explicitly. A tool with its
// own wait argument (provision, deploy_apply, the deletes of D74) gets it,
// both ways, as --wait of the command trees (FB170-4). A tool that takes
// wait_seconds gets the longest wait it allows with --wait; it polls with
// capped backoff itself. The caller's own --arg wins in both. --wait=false
// on a tool that takes neither changes nothing, as before.
func applyWait(t tools.Tool, wait bool, args map[string]any) error {
	props, _ := t.InputSchema["properties"].(map[string]any)
	if p, ok := props["wait"].(map[string]any); ok && p["type"] == "boolean" {
		if _, given := args["wait"]; !given {
			args["wait"] = wait
		}
		return nil
	}
	if !wait {
		return nil
	}
	if _, ok := props["wait_seconds"]; !ok {
		return clerrors.New(clerrors.CodeUsage, i18n.Tf("%s does not support --wait", "%s не поддерживает --wait", t.Name),
			i18n.T("--wait works with tools that take wait (provision, deploy_apply, the deletes) or wait_seconds (the *_operation tools, stack_status).",
				"--wait работает с инструментами, у которых есть wait (provision, deploy_apply, удаления) или wait_seconds (*_operation, stack_status)."))
	}
	if _, ok := args["wait_seconds"]; !ok {
		args["wait_seconds"] = float64(tools.OpWaitMaxSeconds)
	}
	return nil
}

// invokeTool calls the tool. When the tool answers confirmation_required
// (or is mutating but has no gate of its own), consent goes through
// confirm.Ask and, once given, the tool is called again with
// confirmed=true. It returns the tool's final JSON text ("" when the call
// stopped at a --dry-run preview) and an error carrying the exit code.
// human (the command trees) shows the structured preview of a billable
// tool in the words of deploy; 'evo tools call' shows the answer as is.
// hints word a refusal for the caller (toolError).
func invokeTool(ctx context.Context, cmd *cobra.Command, t tools.Tool, args map[string]any, human bool, hints toolHints) (string, error) {
	var stamp string
	if flagConfirmPreview != "" {
		if !supportsConfirmPreview(t) {
			return "", clerrors.New(clerrors.CodeUsage,
				i18n.Tf("%s: --confirm-preview is not supported by this command", "%s: флаг --confirm-preview не поддерживается этой командой", cmd.CommandPath()),
				helpHint(cmd))
		}
		if hasPreviewToken(t) {
			args["preview_token"] = flagConfirmPreview
		} else {
			stamp = flagConfirmPreview
		}
	}
	var binding string
	if human && !t.Decl.External {
		if cfg, err := configOf(nil); err == nil && (loginStore{name: cfg.Profile}).Refuses(login.ForMe) == nil {
			binding = cfg.PersonalLoginBinding()
		}
	}
	ctx = tools.WithPersonalVMAccess(ctx, binding)
	ctx = tools.WithConsentSession(ctx, tools.NewEphemeralConsentSession("cli"))
	if t.Decl.External && flagVerbose && !flagJSON {
		ctx = gateway.WithNetworkDiagnostic(ctx, func(class string) {
			hints.networkCause = stderrors.New(class)
		})
	}
	// The stages of a long call go to stderr as it works (evo vm create:
	// the wait for the VM); stdout gets only the tool's answer, unchanged.
	ctx = tools.WithCaller(ctx, &tools.Caller{ConfirmPreview: stamp, Progress: cmdPrinter(cmd).OnStderr(), Yes: flagYes, DryRun: flagDryRun, JSON: flagJSON})
	opts := confirm.Options{Yes: flagYes, DryRun: flagDryRun, JSON: flagJSON,
		Out: cmd.OutOrStdout(), Err: cmd.ErrOrStderr()}

	cmdLabel := ""
	if human {
		cmdLabel = toolCommandPath(t)
	}
	if t.Mutating && !takesConfirmed(t) {
		ok, err := confirm.Ask(ctx, confirm.Preview{Action: t.Name, Label: cmdLabel, Summary: callSummary(t.Name),
			Lines: argLines(args), Details: args}, opts)
		if !ok {
			return "", err
		}
	}

	explicitDeployToken := false
	if t.Name == "deploy" {
		if v, ok := args["preview_token"]; ok && v != nil {
			explicitDeployToken = true
		}
	}
	if explicitDeployToken && flagYes && !flagDryRun {
		confirmed := make(map[string]any, len(args)+1)
		maps.Copy(confirmed, args)
		confirmed["confirmed"] = true
		text, isErr := t.Handler(ctx, confirmed)
		if isErr {
			if flagJSON {
				if resp := parseObject(text); resp["status"] == "confirmation_required" {
					return "", confirmDeployReconfirm(ctx, t.Name, resp, opts)
				}
			}
			return text, toolError(text, hints)
		}
		return text, nil
	}

	text, isErr := t.Handler(ctx, args)
	if isErr && human {
		// A command at a terminal asks for the zone the call lacks and
		// calls again with it (askMissingZone); a script keeps the refusal.
		arg, zone, ok, err := askMissingZone(ctx, cmd, text)
		if err != nil {
			return "", err
		}
		if ok {
			args[arg] = zone
			text, isErr = t.Handler(ctx, args)
		}
	}
	var resp map[string]any
	if t.Decl.External {
		dec := json.NewDecoder(strings.NewReader(text))
		dec.UseNumber()
		_ = dec.Decode(&resp)
	} else {
		resp = parseObject(text)
	}
	if resp["status"] == "confirmation_required" {
		interrupted := resp["interrupted"]
		recovery, _ := interrupted.(map[string]any)
		retryToken, _ := recovery["retry_confirmation"].(string)
		props, _ := t.InputSchema["properties"].(map[string]any)
		blocked, _ := recovery["blocked"].(bool)
		// A running operation, an expired accepted create with unknown outcome
		// (repeat_of), or an interruption for which the server cannot authorize
		// a retry cannot proceed on a terminal answer or --yes.
		blockedRetry := interrupted != nil && retryToken == "" && (recovery == nil || blocked || props["retry_confirmation"] != nil)
		if resp["going_on"] != nil || resp["repeat_of"] != nil || blockedRetry {
			err := toolError(text, hints)
			if human {
				var ce *clerrors.CLIError
				if stderrors.As(err, &ce) && ce.Hint == "" {
					if hint := blockedRetryHint(cmd, resp, args); hint != "" {
						ce.Hint = hint
					}
				}
			}
			return text, err
		}
		confirmed := make(map[string]any, len(args)+1)
		maps.Copy(confirmed, args)
		if t.Name == "subnet_delete" && args["name"] != nil {
			// A subnet name can move while the prompt is open. The
			// confirmation and the journal must use the UUID shown here.
			target, _ := resp["target"].(map[string]any)
			id, _ := target["id"].(string)
			if !uuidPattern.MatchString(id) {
				return "", clerrors.New(clerrors.CodeUsage, i18n.T("the subnet preview has no target UUID", "в превью подсети отсутствует UUID цели"),
					i18n.T("Select the subnet by UUID from 'evo vpc subnets'.", "Выберите подсеть по UUID в «evo vpc subnets»."))
			}
			delete(confirmed, "name")
			confirmed["subnet_id"] = id
		}
		if t.Name == "deploy_apply" {
			if cont, _ := resp["continue_existing_vm"].(bool); cont {
				// Bind continuation consent to the exact existing VM shown in the preview
				// so a vanished VM + cleared state can never silently create a new paid VM.
				if vmID, _ := resp["vm_id"].(string); uuidPattern.MatchString(vmID) {
					confirmed["vm_id"] = vmID
				}
			}
		}
		if t.Name == "deploy" && !explicitDeployToken {
			if tok, _ := resp["preview_token"].(string); tok != "" {
				confirmed["preview_token"] = tok
			}
		}
		if t.Name == "destroy" && args["name"] != nil && args["vm_id"] == nil {
			// A VM name can move while the prompt is open. The confirmation
			// and the journal must use the UUID shown here.
			target, _ := resp["target"].(map[string]any)
			id, _ := target["id"].(string)
			if !uuidPattern.MatchString(id) {
				return "", clerrors.New(clerrors.CodeUsage, i18n.T("the VM preview has no target UUID", "в превью ВМ отсутствует UUID цели"),
					i18n.T("Select the VM by UUID from 'evo vm list'.", "Выберите ВМ по UUID в «evo vm list»."))
			}
			delete(confirmed, "name")
			confirmed["vm_id"] = id
		}
		var preview confirm.Preview
		if t.Decl.External {
			preview = toolPreview(t.Name, resp)
			preview.Summary = toolSummary(t)
		} else if !human {
			preview = toolPreview(t.Name, resp)
		} else if p, ok := createPreview(t.Name, resp); ok {
			preview = p
			if interrupted != nil && !(t.Name == "deploy_apply" && resp["continue_existing_vm"] == true) {
				if warning, _ := resp["message"].(string); warning != "" {
					preview.Lines = append(preview.Lines, warning)
				}
			}
		} else {
			preview = toolPreviewForView(t.Name, resp, t.CLI.Render)
		}
		if cmdLabel != "" {
			preview.Label = cmdLabel
		}
		ask := opts
		if t.Decl.RequiresConfirmPreview() && (stamp == "" || resp["reason"] == clerrors.CodeConfirmationRequired) {
			ask.PersonOnly = true
			ask.NoPrompt = stamp != ""
			ask.Hint = i18n.T("Review the change and repeat with --yes --confirm-preview and the fingerprint shown.", "Проверьте изменение и повторите команду с --yes --confirm-preview и показанным отпечатком.")
		}
		if interrupted != nil {
			// The question names a call of this tool that was cut with
			// its outcome unknown: a call now is one more change, and
			// only a person says whether to send it. --yes was given
			// before the cut was known, so it does not answer; the
			// record of the cut call stays until a person does («Риск»,
			// conclusion 176, У1 and У2).
			ask.PersonOnly = true
			ask.Hint = cutCallHint(cmd, interrupted, args)
			if retryToken != "" {
				confirmed["retry_confirmation"] = retryToken
			} else if m, _ := interrupted.(map[string]any); !t.Decl.External && (t.Name != "deploy" || m["floating_ip"] == nil) {
				ask.Answered = func() { registryOf(cmd).CutCallAnswered(ctx, t.Name, confirmed, interrupted) }
			}
		}
		// VM creation rechecks the floating IP list after consent. A failed
		// check must leave just the JSON error, with no stale preview token.
		var notice strings.Builder
		if human && t.Name == "provision" && ask.Yes && ask.JSON && !ask.PersonOnly {
			ask.Err = &notice
		}
		ok, err := confirm.Ask(ctx, preview, ask)
		if !ok {
			return "", err
		}
		if previewID, _ := resp["preview_id"].(string); previewID != "" && props["preview_id"] != nil {
			confirmed["preview_id"] = previewID
		}
		if !opts.Yes {
			if previewTok, _ := resp["preview_token"].(string); previewTok != "" && confirmed["preview_token"] == nil {
				confirmed["preview_token"] = previewTok
			}
		}
		confirmed["confirmed"] = true
		text, isErr = t.Handler(ctx, confirmed)
		if notice.Len() != 0 {
			result := parseObject(text)
			if !isErr || result["reason"] != clerrors.CodeAPIError || result["status"] != "error" || result["vm_id"] != nil {
				fmt.Fprint(opts.Err, notice.String())
			}
		}
	}
	if isErr {
		if t.Decl.RequiresConfirmPreview() {
			if latest := parseObject(text); latest["status"] == "confirmation_required" {
				opts.NoPrompt, opts.PersonOnly = true, true
				opts.Hint = i18n.T("Review the new preview and confirm again.", "Проверьте новое превью и подтвердите снова.")
				preview := toolPreview(t.Name, latest)
				preview.Label = cmdLabel
				_, err := confirm.Ask(ctx, preview, opts)
				return "", err
			}
		}
		if human && !flagJSON && t.Name == "provision" {
			if resp := parseObject(text); resp["status"] == "confirmation_required" && resp["preview"] != nil {
				renderUpdatedPreview(cmd.ErrOrStderr(), t.Name, resp)
			}
		}
		if flagJSON && t.Name == "deploy" {
			if resp := parseObject(text); resp["status"] == "confirmation_required" {
				return "", confirmDeployReconfirm(ctx, t.Name, resp, opts)
			}
		}
		return text, toolError(text, hints)
	}
	return text, nil
}

func confirmDeployReconfirm(ctx context.Context, name string, resp map[string]any, opts confirm.Options) error {
	ask := opts
	ask.NoPrompt = true
	ask.PersonOnly = true
	if w, _ := resp["warning"].(string); w != "" {
		ask.Hint = w
	} else {
		ask.Hint = i18n.T("Review the updated preview and re-run with the new preview_token and --yes.",
			"Проверьте обновлённое превью и повторите вызов с новым preview_token и --yes.")
	}
	_, err := confirm.Ask(ctx, toolPreview(name, resp), ask)
	return err
}

// toolCommandPath is the command CLISpec gives the tool ("evo vm create";
// Group "": a command at the root), "" for a tool without one.
func toolCommandPath(t tools.Tool) string {
	if t.CLI.Verb == "" {
		return ""
	}
	return strings.Join(strings.Fields("evo "+t.CLI.Group+" "+t.CLI.Verb), " ")
}

func readCommandForCLI(cmd *cobra.Command, readTool string, args map[string]any) string {
	if readTool == "" {
		return ""
	}
	rt, ok := registryOf(cmd).Lookup(readTool)
	if !ok {
		return ""
	}
	base := toolCommandPath(rt)
	if base == "" {
		return ""
	}
	for _, arg := range rt.CLI.Args {
		if v, _ := args[arg].(string); uuidPattern.MatchString(v) {
			base += " " + v
		} else {
			base += " <" + strings.ReplaceAll(arg, "_", "-") + ">"
		}
	}
	return base
}

func blockedRetryHint(cmd *cobra.Command, resp, args map[string]any) string {
	if recovery, _ := resp["interrupted"].(map[string]any); recovery != nil {
		readName, _ := recovery["read_tool"].(string)
		readCmd := readCommandForCLI(cmd, readName, args)
		if readCmd != "" {
			if wait, ok := recovery["wait_seconds"].(float64); ok && wait > 0 {
				return i18n.Tf("Wait %d s, check the resource with '%s', then run the command again at a terminal.",
					"Подождите %d с, проверьте ресурс командой «%s», затем повторите команду в терминале.", int(wait), readCmd)
			}
			return i18n.Tf("Check the resource with '%s', then run the command again at a terminal.",
				"Проверьте ресурс командой «%s», затем повторите команду в терминале.", readCmd)
		}
	}
	if going, _ := resp["going_on"].(map[string]any); going != nil {
		readName, _ := going["read"].(string)
		if readCmd := readCommandForCLI(cmd, readName, args); readCmd != "" {
			return i18n.Tf("Wait for the earlier command to finish and check the resource with '%s'.",
				"Дождитесь окончания предыдущей команды и проверьте ресурс командой «%s».", readCmd)
		}
	}
	return ""
}

// cutCallHint is the hint of the refusal to answer a question about a cut
// call with --yes: the command that shows the resource — the read the
// question names by its tool (interrupted.read_tool) — and where the
// answer is given.
func cutCallHint(cmd *cobra.Command, interrupted any, args map[string]any) string {
	read := ""
	if m, _ := interrupted.(map[string]any); m != nil {
		name, _ := m["read_tool"].(string)
		if name == "dns_records" || name == "vpc_routes" {
			read = readCommandForCLI(cmd, name, args)
		} else if t, ok := registryOf(cmd).Lookup(name); ok {
			read = toolCommandPath(t)
		}
	}
	if read == "" {
		return i18n.T("--yes does not answer a question about a call that was cut. Look at the resource, then run the command at a terminal and answer the question.",
			"--yes не отвечает на вопрос об оборванном вызове. Посмотрите ресурс, затем запустите команду в терминале и ответьте на вопрос.")
	}
	return i18n.Tf("--yes does not answer a question about a call that was cut. Look at the resource with '%s', then run the command at a terminal and answer the question.",
		"--yes не отвечает на вопрос об оборванном вызове. Посмотрите ресурс командой «%s», затем запустите команду в терминале и ответьте на вопрос.", read)
}

func takesConfirmed(t tools.Tool) bool {
	props, _ := t.InputSchema["properties"].(map[string]any)
	_, ok := props["confirmed"]
	return ok
}

func parseObject(text string) map[string]any {
	var m map[string]any
	if json.Unmarshal([]byte(text), &m) != nil {
		return nil
	}
	return m
}

func changeLines(resp map[string]any) []string {
	var lines []string
	if diff, ok := resp["diff"].([]any); ok {
		for _, v := range diff {
			if line, ok := v.(string); ok {
				lines = append(lines, engine.PreviewText(line))
			}
		}
	}
	if stamp, _ := resp["confirm_preview"].(string); stamp != "" {
		lines = append(lines, "--confirm-preview "+engine.PreviewText(stamp))
	}
	return lines
}

// toolPreview turns a confirmation_required answer into a confirm.Preview:
// the message first, then every other field.
func toolPreview(name string, resp map[string]any) confirm.Preview {
	return toolPreviewForView(name, resp, "")
}

func toolPreviewForView(name string, resp map[string]any, view string) confirm.Preview {
	p := confirm.Preview{Action: name, Summary: callSummary(name), Details: resp}
	if name == "destroy" {
		if target, _ := resp["target"].(map[string]any); target != nil {
			vmID, _ := target["id"].(string)
			vmName, _ := target["name"].(string)
			switch {
			case vmName != "" && vmID != "":
				p.Summary = i18n.Tf("delete VM %s (%s)", "удалить ВМ %s (%s)", engine.PreviewText(vmName), engine.PreviewText(vmID))
			case vmID != "":
				p.Summary = i18n.Tf("delete VM %s", "удалить ВМ %s", engine.PreviewText(vmID))
			case vmName != "":
				p.Summary = i18n.Tf("delete VM %s", "удалить ВМ %s", engine.PreviewText(vmName))
			default:
				p.Summary = i18n.T("delete VM", "удалить ВМ")
			}
			p.JSONSummary = i18n.T("delete VM", "удалить ВМ")
		} else {
			p.Summary = i18n.T("delete deployment", "удалить развёртывание")
			p.JSONSummary = i18n.T("delete deployment", "удалить развёртывание")
		}
	}
	if name == "deploy_apply" {
		if cont, _ := resp["continue_existing_vm"].(bool); cont {
			if vmID, _ := resp["vm_id"].(string); vmID != "" {
				p.Summary = i18n.Tf("continue existing VM %s", "продолжить настройку существующей ВМ %s", engine.PreviewText(vmID))
				p.JSONSummary = i18n.T("continue existing VM", "продолжить настройку существующей ВМ")
			}
			p.Lines = deployApplyContinuationLines(resp, true)
			return p
		}
	}
	if msg, ok := resp["message"].(string); ok && msg != "" {
		if name == "destroy" {
			msg = cliDestroyPreviewMessage(msg)
		}
		p.Lines = append(p.Lines, msg)
	}
	rest := map[string]any{}
	for k, v := range resp {
		// _untrusted: for a client of the JSON, as in renderAnswer.
		if k != "status" && k != "message" && k != "_untrusted" {
			rest[k] = v
		}
	}
	if lines := changeLines(resp); len(lines) > 0 {
		p.Lines = append(p.Lines, lines...)
		delete(rest, "diff")
		delete(rest, "confirm_preview")
	}
	if lines := deployPortRuleLines(name, rest["port_rules"]); len(lines) > 0 {
		p.Lines = append(p.Lines, lines...)
		delete(rest, "port_rules")
	}
	if left, ok := openLeftOf(resp); ok {
		for _, line := range left.Lines() {
			p.Lines = append(p.Lines, engine.PreviewText(line))
		}
		delete(rest, "open_to_internet_left")
	}
	if view == "dns-unlink" {
		dnsUnlinkLabels(rest)
	}
	// Whether evo made what a delete takes (P3), in words.
	if prov, ok := provenanceOf(resp); ok {
		p.Lines = append(p.Lines, engine.ProvenanceLine(prov))
		delete(rest, "provenance")
	}
	p.Lines = append(p.Lines, argLines(rest)...)
	return p
}

// A continuation may include the original plan preview as well. In that
// case its parameters already show the approved user keys.
func deployApplyContinuationLines(resp map[string]any, showKeys bool) []string {
	var lines []string
	if msg, ok := resp["message"].(string); ok && msg != "" {
		lines = append(lines, msg)
	}
	if planID, _ := resp["plan_id"].(string); planID != "" {
		line := i18n.Tf("plan: %s", "план: %s", engine.PreviewText(planID))
		if exp, _ := resp["expires_at"].(string); exp != "" {
			line += i18n.Tf(" (expires %s)", " (действует до %s)", engine.PreviewText(exp))
		}
		lines = append(lines, line)
	}
	if projectID, _ := resp["project_id"].(string); projectID != "" {
		lines = append(lines, i18n.Tf("project: %s", "проект: %s", engine.PreviewText(projectID)))
	}
	if vmID, _ := resp["vm_id"].(string); vmID != "" {
		lines = append(lines, i18n.Tf("vm_id: %s", "vm_id: %s", engine.PreviewText(vmID)))
	}
	if fipID, _ := resp["floating_ip_id"].(string); fipID != "" {
		lines = append(lines, i18n.Tf("floating_ip_id: %s", "floating_ip_id: %s", engine.PreviewText(fipID)))
	}
	if keys := previewStringSlice(resp["user_ssh_public_keys"]); showKeys && len(keys) > 0 {
		safe := make([]string, 0, len(keys))
		for _, k := range keys {
			safe = append(safe, engine.PreviewText(k))
		}
		lines = append(lines, engine.ParamLabel("user_ssh_public_keys")+": "+strings.Join(safe, ", "))
	}
	for _, s := range previewStringSlice(resp["actions"]) {
		lines = append(lines, "- "+s)
	}
	return lines
}

// cliDestroyPreviewMessage adapts MCP destroy preview prose for human-readable
// CLI output so the internal MCP tool name "destroy" is not shown to CLI users.
func cliDestroyPreviewMessage(msg string) string {
	replacer := strings.NewReplacer(
		"destroy permanently deletes the VM in target and all data on its disks (irreversible).",
		"This permanently deletes the VM and all data on its disks (irreversible).",
		"destroy безвозвратно удаляет ВМ из поля target и все данные на её дисках.",
		"ВМ и все данные на её дисках будут удалены безвозвратно.",
		"The VM in target is recorded here but is no longer in the cloud: destroy cleans up its local record and releases what is listed below.",
		"This VM is recorded locally but is no longer in the cloud: this cleans up its local record and releases what is listed below.",
		"ВМ из поля target записана здесь, но в облаке её уже нет: destroy удаляет её локальную запись и освобождает перечисленное ниже.",
		"Эта ВМ записана локально, но в облаке её уже нет: команда удалит её локальную запись и освободит перечисленное ниже.",
		"destroy permanently deletes the current deployment VM and all its data (irreversible).",
		"This permanently deletes the current deployment VM and all its data (irreversible).",
		"destroy безвозвратно удаляет ВМ текущего развёртывания и все её данные.",
		"ВМ текущего развёртывания и все её данные будут удалены безвозвратно.",
	)
	return replacer.Replace(msg)
}

// openLeftOf is the "open_to_internet_left" of a destroy preview resp, when it
// holds recognized OpenLeft data (engine.OpenLeft).
func openLeftOf(resp map[string]any) (*engine.OpenLeft, bool) {
	raw, ok := resp["open_to_internet_left"]
	if !ok || raw == nil {
		return nil, false
	}
	var left engine.OpenLeft
	b, err := json.Marshal(raw)
	if err != nil || json.Unmarshal(b, &left) != nil || (len(left.Groups) == 0 && left.Unread == "") {
		return nil, false
	}
	return &left, true
}

// provenanceOf is the "provenance" of a delete preview resp, when it has
// one (engine.ProvenanceOf).
func provenanceOf(resp map[string]any) (engine.Provenance, bool) {
	var prov engine.Provenance
	b, err := json.Marshal(resp["provenance"])
	if err != nil || json.Unmarshal(b, &prov) != nil || prov.CreatedByEvo == "" {
		return engine.Provenance{}, false
	}
	return prov, true
}

// createPreview is the human preview of a billable tool: the "preview"
// object of its answer, shown in the words of deploy. The tool has
// completed it (zone names, the flavor, the image, the price: spec REQ-7);
// the CLI only shows it, so the command, 'evo tools call' and MCP give one
// preview. --json gets the same answer with the object as the tool gave it.
func createPreview(name string, resp map[string]any) (confirm.Preview, bool) {
	raw, ok := resp["preview"]
	if !ok {
		return confirm.Preview{}, false
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return confirm.Preview{}, false
	}
	var cp engine.CreatePreview
	if json.Unmarshal(b, &cp) != nil || cp.Resource == "" {
		return confirm.Preview{}, false
	}
	adopts, _ := resp["adopts"].(map[string]any)
	adoptVMID, _ := adopts["vm_id"].(string)
	if cp.AdoptingVMID == "" {
		cp.AdoptingVMID, _ = resp["vm_id"].(string)
		if cp.AdoptingVMID == "" {
			cp.AdoptingVMID = adoptVMID
		}
	}
	if name == "provision" && adoptVMID != "" {
		cp.AdoptContinuation = true
		cp.AdoptFloatingIPID, _ = adopts["floating_ip_id"].(string)
	}
	continuingPlan := name == "deploy_apply" && resp["continue_existing_vm"] == true
	shown := cp
	if continuingPlan {
		shown.AdoptContinuation = true
		shown.AdoptFloatingIPID, _ = resp["floating_ip_id"].(string)
		shown.ProjectID = "" // the continuation names the project
	}
	p := engine.ShowCreatePreview(name, shown)
	if continuingPlan {
		// The message includes the exact command and the incremental cost.
		p.Lines = append(deployApplyContinuationLines(resp, false), p.Lines[1:]...)
	}
	if cp.AdoptContinuation {
		adoptVMStatus, _ := adopts["vm_status"].(string)
		safeID := engine.PreviewText(adoptVMID)
		if resp["vm_id"] == nil {
			p.Summary = i18n.Tf("continue existing VM %s", "продолжить настройку существующей ВМ %s", safeID)
		}
		p.JSONSummary = i18n.T("continue existing VM", "продолжить настройку существующей ВМ")
		header := i18n.Tf("Will continue existing VM %s: no new VM or boot disk is created",
			"Будет продолжена существующая ВМ %s: новая ВМ и загрузочный диск не создаются", safeID)
		if adoptVMStatus != "" {
			header = i18n.Tf("Will continue existing VM %s (%s): no new VM or boot disk is created",
				"Будет продолжена существующая ВМ %s (%s): новая ВМ и загрузочный диск не создаются",
				safeID, engine.PreviewText(adoptVMStatus))
		}
		actions := []string{
			i18n.T("- wait for the existing VM to become ready", "- дождаться готовности существующей ВМ"),
		}
		if (cp.PublicIP == nil || *cp.PublicIP) && cp.FloatingIPAction != "attached" && cp.FloatingIPAction != "foreign" {
			if strings.TrimSpace(cp.AdoptFloatingIPID) != "" {
				actions = append(actions, i18n.Tf("- confirm or attach recorded floating IP %s (without creating a second address)",
					"- подтвердить или привязать сохранённый floating IP %s (без создания второго адреса)",
					engine.PreviewText(cp.AdoptFloatingIPID)))
			} else {
				actions = append(actions, i18n.T("- confirm or attach a floating IP if needed", "- подтвердить или привязать floating IP при необходимости"))
			}
		}
		for _, prm := range cp.Params {
			if prm.Key == "ports" && fmt.Sprint(prm.Value) != "" {
				actions = append(actions, i18n.T("- open requested ports in the security group", "- открыть запрошенные порты в группе безопасности"))
				break
			}
		}
		restLines := p.Lines
		if len(restLines) > 0 {
			restLines = restLines[1:]
		}
		nextLines := make([]string, 0, 1+len(actions)+len(restLines))
		nextLines = append(nextLines, header)
		nextLines = append(nextLines, actions...)
		nextLines = append(nextLines, restLines...)
		p.Lines = nextLines
	}
	if name == "deploy" {
		if upd, ok := resp["update"].(bool); ok {
			val := i18n.T("no (creates a new VM)", "нет (создаст новую ВМ)")
			if upd {
				val = i18n.T("yes (existing VM)", "да (существующая ВМ)")
			}
			p.Lines = append(p.Lines, engine.ParamLabel("update")+": "+val)
		}
	}
	if name == "deploy_apply" && !continuingPlan {
		if planID, _ := resp["plan_id"].(string); planID != "" {
			line := i18n.Tf("plan: %s", "план: %s", engine.PreviewText(planID))
			if exp, _ := resp["expires_at"].(string); exp != "" {
				line += i18n.Tf(" (expires %s)", " (действует до %s)", engine.PreviewText(exp))
			}
			p.Lines = append(p.Lines, line)
		}
	}
	if resp["preview_reason"] != nil {
		if warning, _ := resp["warning"].(string); warning != "" {
			p.Lines = append(p.Lines, engine.PreviewText(warning))
		}
	}
	p.Lines = append(p.Lines, changeLines(resp)...)
	p.Lines = append(p.Lines, deployPortRuleLines(name, resp["port_rules"])...)
	if tok, _ := resp["preview_token"].(string); tok != "" {
		p.Lines = append(p.Lines, i18n.Tf("preview token: %s", "токен превью: %s", engine.PreviewText(tok)))
	}
	details := make(map[string]any, len(resp))
	for k, v := range resp {
		details[k] = v
	}
	// The object as the tool's struct orders it, as before (the JSON of the
	// command keeps its key order).
	details["preview"] = cp
	p.Details = details
	return p, true
}

// Targeted destroy already returns port_rules as human-readable strings.
// Only a recognized deploy object replaces the generic field in the preview.
func deployPortRuleLines(name string, raw any) []string {
	obj, ok := raw.(map[string]any)
	if name != "deploy" || !ok {
		return nil
	}
	var ports sgrules.PortPreview
	b, err := json.Marshal(obj)
	if err != nil || json.Unmarshal(b, &ports) != nil {
		return nil
	}
	switch ports.Status {
	case "checked", "not_checked", "not_applicable":
		return ports.HumanLines()
	}
	return nil
}

func previewStringSlice(v any) []string {
	switch xs := v.(type) {
	case []string:
		out := make([]string, 0, len(xs))
		for _, s := range xs {
			if s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(xs))
		for _, x := range xs {
			if s, ok := x.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func callSummary(tool string) string { return i18n.T("call ", "вызвать ") + tool }

// argLines renders a map as "key: value" lines in key order.
func argLines(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		var v string
		if s, ok := m[k].(string); ok {
			v = s
		} else {
			b, _ := json.Marshal(m[k])
			v = string(b)
		}
		// The line as printed: JSON escapes a line break, not a format
		// character («Риск», conclusion 234).
		lines = append(lines, k+": "+engine.PreviewText(v))
	}
	return lines
}

// toolHints are the CLI's words for a refused call of a tool, by what
// called it. 'evo tools call' passes the tool's arguments (--arg), so the
// tool's own hint fits them, and a USAGE refusal without one points to
// 'evo tools describe'. A command passes its flags: a USAGE refusal points
// to its help, and an input the call lacks — the "missing" of the answer,
// by argument — is named by the command's flag. A schema-rule refusal
// ("argument" of the answer) is named by the flag or positional and
// --help, not by inputSchema (G130-35). 'evo vm create' without a zone was
// sent to 'evo tools describe provision' and told about the MCP server's
// CLOUDRU_REGION (dogfood 1.2.0). The reason and the exit code are the
// tool's either way: only the hint is the surface's.
type toolHints struct {
	// networkCause is a local diagnostic, never part of a tool answer.
	networkCause error
	// usage is the hint of a USAGE refusal that has none of its own.
	usage string
	// help is the command's help path ("evo vpc fip-release --help"); ""
	// keeps the tool's hint for a schema-rule refusal.
	help string
	// flag is the command's flag name for a tool argument ("region" →
	// used as "--region"); nil keeps the tool's hint.
	flag func(arg string) string
	// how names a tool argument for a schema-rule hint: "--subnet-id" or
	// the positional "id"; nil keeps the tool's hint.
	how func(arg string) string
	// prefix heads the message: the tool for 'evo tools call <tool>', which
	// the person typed; "" for a command, whose error is in the words of
	// the CLI, not of MCP (dogfood 28.10: "provision: no availability
	// zone…" for evo vm create).
	prefix string
}

// callHints are the hints of 'evo tools call <tool>'.
func callHints(tool string) toolHints {
	return toolHints{usage: argsHint("evo tools describe " + tool), prefix: tool}
}

// commandHints are the hints of the command cmd; flag names its flag for a
// tool argument (nil: the tool's hint stays).
func commandHints(cmd *cobra.Command, flag func(arg string) string) toolHints {
	help := cmd.CommandPath() + " --help"
	return toolHints{
		usage: argsHint(help),
		help:  help,
		flag:  flag,
		how: func(arg string) string {
			if flag == nil {
				return arg
			}
			return "--" + flag(arg)
		},
	}
}

// treeCommandHints are commandHints with positionals named without a
// leading "--" (fip-release's id is [id], not --id).
func treeCommandHints(cmd *cobra.Command, c treeCmd) toolHints {
	pos := map[string]bool{}
	for _, p := range parsePositionals(c.Args) {
		for _, n := range p.names {
			pos[n] = true
		}
	}
	help := cmd.CommandPath() + " --help"
	return toolHints{
		usage: argsHint(help),
		help:  help,
		flag:  c.flagName,
		how: func(arg string) string {
			if pos[arg] {
				return strings.ReplaceAll(arg, "_", "-")
			}
			return "--" + c.flagName(arg)
		},
	}
}

func argsHint(help string) string {
	return i18n.Tf("Check the arguments: '%s'.", "Проверьте аргументы: '%s'.", help)
}

// missingInputHints are the CLI's hints for an input a call lacks, by the
// tool argument, with the command's flag for it: what the tool's hint says
// to an agent (the argument, the server's settings), in the CLI's terms.
var missingInputHints = map[string]func(flag string, answer map[string]any) string{
	"region": zoneHint,
	// disk_create's zone (D86): the same setting by another argument.
	"zone": zoneHint,
	"image": func(flag string, _ map[string]any) string {
		return i18n.Tf("Pass %[1]s (list: evo image list), e.g. %[1]s Ubuntu-24.04.",
			"Задайте %[1]s (список: evo image list), например %[1]s Ubuntu-24.04.", flag)
	},
	"subnet_id": func(flag string, _ map[string]any) string {
		return i18n.Tf("Pass %[1]s (list: evo vpc subnets) or another zone with --region; if the project has no subnet in any zone, create one: evo vpc subnet-create.",
			"Задайте %[1]s (список: evo vpc subnets) или другую зону через --region; если в проекте нет подсети ни в одной зоне — создайте её: evo vpc subnet-create.", flag)
	},
}

// zoneHint is the CLI's hint for the zone a call lacks, by its flag: with
// the default zone the answer names (default_zone), the exact flag and the
// command that keeps it.
func zoneHint(flag string, answer map[string]any) string {
	if z, _ := answer["default_zone"].(string); z != "" {
		// The cloud's name goes into commands to copy: one shell word, its
		// line breaks and format characters gone («Риск» 286).
		z = images.ShellQuote(output.SanitizeCell(z))
		return i18n.Tf("The default zone is %[1]s (evo vm zones): add %[2]s %[1]s, or keep it in the profile: evo configure --region %[1]s.",
			"Зона по умолчанию — %[1]s (evo vm zones): добавьте %[2]s %[1]s или запомните её в профиле: evo configure --region %[1]s.", z, flag)
	}
	return i18n.Tf("Pass %s (list: evo vm zones), or keep a zone in the profile: evo configure --region <zone>.",
		"Задайте %s (список: evo vm zones) или evo configure --region <зона>.", flag)
}

// missingInputHint is the CLI's hint for each input of missing (the
// "missing" of an answer) it has one for, one after another — a call that
// lacks several names them all (Refusals) — "" when it has none.
func missingInputHint(answer map[string]any, h toolHints) string {
	missing := answer["missing"]
	if h.flag == nil {
		return ""
	}
	args, _ := missing.([]any)
	var hints []string
	for _, a := range args {
		name, _ := a.(string)
		if hint, ok := missingInputHints[name]; ok {
			hints = append(hints, hint("--"+h.flag(name), answer))
		}
	}
	return strings.Join(hints, " ")
}

// argumentHint is the CLI's hint for a schema-rule refusal that names the
// argument (and optionally its format) in the answer: the tool's hint
// points at inputSchema, which the CLI user has not (G130-35).
func argumentHint(argument, format string, h toolHints) string {
	if h.how == nil || h.help == "" || argument == "" {
		return ""
	}
	how := h.how(argument)
	switch format {
	case "uuid":
		return i18n.Tf("Pass a UUID in %s; see '%s'.", "Передайте UUID в %s; см. '%s'.", how, h.help)
	case "cidr":
		return i18n.Tf("Pass a CIDR in %s; see '%s'.", "Передайте CIDR в %s; см. '%s'.", how, h.help)
	case "plan-id":
		return i18n.Tf("Pass a plan_id (plan-0123456789ab) in %s; see '%s'.", "Передайте plan_id (plan-0123456789ab) в %s; см. '%s'.", how, h.help)
	case "stack-job-id":
		return i18n.Tf("Pass a job_id (stk-<10 hex digits>) in %s; see '%s'.", "Передайте job_id (stk-<10 шестнадцатеричных цифр>) в %s; см. '%s'.", how, h.help)
	default:
		return i18n.Tf("Check %s; see '%s'.", "Проверьте %s; см. '%s'.", how, h.help)
	}
}

// toolError maps a tool's error answer to a CLIError, as the same failure
// of any other command would be: the code ("reason" of the answer, else the
// "API_UNREACHABLE: …" prefix of its message) keeps its exit code — 1 for
// API_UNREACHABLE, 2 for credentials, 4 for not found — and the hint of the
// answer is kept, unless the CLI names the input the call lacks in its own
// terms (toolHints). An answer without a code gives 4 when it says
// something was not found, and API_ERROR (5) otherwise.
func toolError(text string, h toolHints) error {
	msg := text
	var reason, hint string
	var details map[string]any
	if m := parseObject(text); m != nil {
		msgKey := ""
		for _, k := range []string{"error", "message"} {
			if s, ok := m[k].(string); ok && s != "" {
				msg, msgKey = s, k
				break
			}
		}
		reason, _ = m["reason"].(string)
		if reason == "" && m["status"] == "confirmation_required" {
			reason = clerrors.CodeConfirmationRequired
			if w, ok := m["warning"].(string); ok && w != "" {
				msg, msgKey = w, "warning"
			}
		}
		hint, _ = m["hint"].(string)
		if cli := missingInputHint(m, h); cli != "" {
			hint = cli
		}
		arg, _ := m["argument"].(string)
		format, _ := m["format"].(string)
		if cli := argumentHint(arg, format, h); cli != "" {
			hint = cli
		}
		details = answerDetails(m, msgKey)
	}
	code := ""
	if clerrors.IsCode(reason) {
		code = reason
	}
	if prefix, rest, ok := strings.Cut(msg, ": "); ok && clerrors.IsCode(prefix) && (code == "" || code == prefix) {
		code, msg = prefix, rest
	}
	if code == "" {
		if m := parseObject(text); m != nil && m["status"] == "confirmation_required" {
			code = clerrors.CodeConfirmationRequired
		} else {
			code = clerrors.CodeAPIError
			if low := strings.ToLower(text); strings.Contains(low, "not found") || strings.Contains(low, "не найден") {
				code = clerrors.CodeNotFound
			}
		}
	}
	if hint == "" {
		switch {
		case code == clerrors.CodeUsage: // the tool refused its arguments; nothing reached the cloud
			hint = h.usage
		case code == clerrors.CodeConfigInvalid: // the message names what to set
		case code == clerrors.CodeAuthRequired: // no key at all
			hint = auth.NoKeyHint()
		case clerrors.ExitCode(clerrors.New(code, "", "")) == clerrors.ExitAuth: // a key set but refused or expired
			hint = auth.RefusedKeyHint()
		}
	}
	if h.prefix != "" {
		msg = h.prefix + ": " + msg
	}
	ce := clerrors.Wrap(code, msg, hint, h.networkCause)
	ce.Details = details
	if reason == clerrors.ReasonInterrupted {
		// The tool was cancelled (D69): exit code 130, reason INTERRUPTED,
		// as a command the person interrupted.
		return fmt.Errorf(i18n.T("%w: %w", "%w: %w"), context.Canceled, ce)
	}
	return ce
}

// answerDetails are the fields of a tool's error answer m beyond the error
// itself — the status "error", the message (msgKey), reason and hint — or
// nil when there are none.
func answerDetails(m map[string]any, msgKey string) map[string]any {
	var details map[string]any
	for k, v := range m {
		switch {
		case k == msgKey, k == "reason", k == "hint", k == "status" && v == "error":
			continue
		}
		if details == nil {
			details = map[string]any{}
		}
		details[k] = v
	}
	return details
}

// Root flags that pick the project and the zone for every command that
// talks to the cloud. A command's own flag of the same name (deploy,
// configure) takes precedence; so does an argument a tool passes.
var (
	flagProjectID string
	flagRegion    string
)

func addScopeFlags(root *cobra.Command) {
	root.PersistentFlags().StringVar(&flagProjectID, "project-id", "", i18n.T("Cloud.ru project UUID (default: from the profile or $CLOUDRU_PROJECT_ID)",
		"UUID проекта Cloud.ru (по умолчанию из профиля или $CLOUDRU_PROJECT_ID)"))
	root.PersistentFlags().StringVar(&flagRegion, "region", "", i18n.T("Availability zone UUID (default: from the profile or $CLOUDRU_REGION)",
		"UUID зоны доступности (по умолчанию из профиля или $CLOUDRU_REGION)"))
	noEmptyScope(root.PersistentFlags())
}

// applyScopeFlags adds --project-id and --region to the engine overrides
// unless the caller already set them.
func applyScopeFlags(overrides map[string]any) {
	if _, ok := overrides["ProjectID"]; !ok && flagProjectID != "" {
		overrides["ProjectID"] = flagProjectID
	}
	if _, ok := overrides["Region"]; !ok && flagRegion != "" {
		overrides["Region"] = flagRegion
	}
}

// checkGlobalProjectID validates an explicitly passed global --project-id flag
// against the UUID schema rule before an engine is built or any HTTP call runs.
func checkGlobalProjectID(h toolHints) error {
	if flagProjectID == "" {
		return nil
	}
	if err := tools.CheckUUIDArg("project_id", flagProjectID); err != nil {
		return toolError(tools.ErrResult(err), h)
	}
	return nil
}

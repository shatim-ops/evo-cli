// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

type fieldInfo struct {
	Tool        string         `json:"tool"`
	Field       string         `json:"field"`
	Type        string         `json:"type"`
	Required    bool           `json:"required"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"schema"`
}

// Only declared properties are addressable. An open object permits other
// keys at call time, but the schema has no field to describe for those keys.
func lookupField(t tools.Tool, path string) (fieldInfo, bool) {
	parent := t.InputSchema
	parts := strings.Split(path, ".")
	for i, part := range parts {
		name, array := strings.CutSuffix(part, "[]")
		if name == "" || strings.ContainsAny(name, "[]") {
			return fieldInfo{}, false
		}
		// Start from the same public arguments as the full description.
		if i == 0 && !slices.ContainsFunc(schemaParams(t), func(p param) bool { return p.Name == name }) {
			return fieldInfo{}, false
		}
		props, _ := parent["properties"].(map[string]any)
		field, ok := props[name].(map[string]any)
		if !ok || field == nil || (array && field["type"] != "array") {
			return fieldInfo{}, false
		}
		if i == len(parts)-1 {
			typ, _ := field["type"].(string)
			desc, _ := field["description"].(string)
			return fieldInfo{
				Tool: t.Name, Field: path, Type: typ, Required: requiredFields(parent)[name],
				Description: desc, Schema: field,
			}, true
		}
		parent = field
		if field["type"] == "array" {
			parent, _ = field["items"].(map[string]any)
		}
	}
	return fieldInfo{}, false
}

func describeField(cmd *cobra.Command, t tools.Tool, path string) error {
	hint := argsHint(cmd.CommandPath() + " " + output.SanitizeCell(t.Name))
	if len(path) > 256 || strings.Count(path, ".") >= 16 {
		return clerrors.New(clerrors.CodeUsage, i18n.T("--field accepts at most 256 bytes and 16 path segments", "для --field допустимо до 256 байт и 16 частей пути"), hint)
	}
	if path == "" || !utf8.ValidString(path) || strings.ContainsFunc(path, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}) {
		return clerrors.New(clerrors.CodeUsage, i18n.T("--field needs a path without spaces or control characters", "укажите в --field путь без пробелов и управляющих символов"), hint)
	}
	field, ok := lookupField(t, path)
	if !ok {
		return clerrors.New(clerrors.CodeUsage, i18n.T("field not declared in the schema", "поле не объявлено в схеме"), hint)
	}
	p := cmdPrinter(cmd)
	if p.IsJSON() {
		return p.JSON(field)
	}
	if ru := t.ArgDescriptionsRU[strings.TrimSuffix(path, "[]")]; i18n.Lang() == i18n.RU && ru != "" {
		field.Description = ru
	}
	field.print(cmd.OutOrStdout(), p)
	return nil
}

func (f fieldInfo) print(w io.Writer, p *output.Printer) {
	nested := f.Schema
	var itemType string
	if f.Type == "array" {
		nested, _ = f.Schema["items"].(map[string]any)
		itemType, _ = nested["type"].(string)
	}
	fmt.Fprintf(w, i18n.T("Field: %s\nType: %s\nRequired: %s\n", "Поле: %s\nТип: %s\nОбязательное поле: %s\n"),
		output.SanitizeCell(f.Field), fieldType(f.Type, itemType), yesNo(f.Required))
	if f.Description != "" {
		fmt.Fprintln(w, output.SanitizeCell(f.Description))
	}
	printFieldConstraints(w, "", f.Schema)
	if f.Type == "array" {
		printFieldConstraints(w, "items.", nested)
	}
	fields := schemaFields(nested)
	additional, hasAdditional := nested["additionalProperties"]
	if nested["type"] == "object" && additional != false && (hasAdditional || len(fields) == 0) {
		fmt.Fprintln(w, i18n.T("Open object (additionalProperties allowed).", "Открытый объект (разрешены дополнительные поля, additionalProperties)."))
	}
	if len(fields) != 0 {
		rows := make([][]string, 0, len(fields))
		for _, child := range fields {
			rows = append(rows, []string{output.SanitizeCell(child.Name), fieldType(child.Type, child.ItemType),
				yesNo(child.Required), output.SanitizeCell(child.Description)})
		}
		p.Table([]string{i18n.T("NAME", "ИМЯ"), i18n.T("TYPE", "ТИП"), i18n.T("REQUIRED", "ОБЯЗАТЕЛЬНЫЙ"), i18n.T("DESCRIPTION", "ОПИСАНИЕ")}, rows)
	}
}

func printFieldConstraints(w io.Writer, prefix string, schema map[string]any) {
	for _, key := range []string{
		"default", "enum", "const", "format", "pattern", "minLength", "maxLength",
		"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf",
		"minItems", "maxItems", "uniqueItems", "minProperties", "maxProperties", "additionalProperties",
	} {
		if value, ok := schema[key]; ok {
			if b, err := json.Marshal(value); err == nil {
				fmt.Fprintf(w, "%s%s: %s\n", prefix, key, output.SanitizeCell(string(b)))
			}
		}
	}
}

func fieldType(typ, itemType string) string {
	if typ == "array" && itemType != "" {
		return i18n.Tf("array of %s", "массив элементов типа %s", output.SanitizeCell(itemType))
	}
	return output.SanitizeCell(typ)
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package patch

import (
	"slices"
	"strings"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func usage(message string) error {
	return clierrors.New(clierrors.CodeUsage, message, "")
}

// CheckArgs rejects implicit clears before any schema defaults or conversions.
// Do not echo arbitrary keys or values from untrusted input.
func CheckArgs(args map[string]any) error {
	for _, v := range args {
		if err := checkValue(v); err != nil {
			return err
		}
	}
	return nil
}

func checkValue(v any) error {
	switch x := v.(type) {
	case string:
		if strings.TrimSpace(x) != "" {
			return nil
		}
	case map[string]any:
		// Decoding a JSON null into an object flag yields a typed nil map.
		if x != nil {
			return CheckArgs(x)
		}
	case []any:
		if x != nil {
			for _, item := range x {
				if err := checkValue(item); err != nil {
					return err
				}
			}
			return nil
		}
	case nil:
	default:
		return nil
	}
	return clierrors.New(clierrors.CodeUsage,
		i18n.T("An update argument cannot be null or blank.", "Аргумент обновления не может быть null или пустой строкой."),
		i18n.T("To clear fields, use clear: [...].", "Для очистки полей используйте clear: [...]."))
}

// ClearList contains the explicitly requested, allowlisted field names.
type ClearList struct{ names map[string]bool }

func (c ClearList) Has(name string) bool { return c.names[name] }

// ParseClear checks raw arguments before a handler reads any current values.
// Absence is distinct from an explicitly empty list.
func ParseClear(args map[string]any, allowed []string) (ClearList, error) {
	if err := CheckArgs(args); err != nil {
		return ClearList{}, err
	}
	raw, ok := args["clear"]
	if !ok {
		return ClearList{}, nil
	}
	var names []string
	switch list := raw.(type) {
	case []string:
		names = list
	case []any:
		for _, item := range list {
			name, _ := item.(string)
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ClearList{}, usage(i18n.T("Pass a non-empty list of field names in clear.", "Передайте в clear непустой список имён полей."))
	}
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if strings.TrimSpace(name) == "" || !slices.Contains(allowed, name) {
			return ClearList{}, usage(i18n.T("The clear list contains a blank or unsupported field name.", "В clear есть пустое или недопустимое имя поля."))
		}
		if seen[name] {
			return ClearList{}, usage(i18n.Tf("Field %s occurs twice in clear.", "Поле %s повторяется в clear.", name))
		}
		if _, given := args[name]; given {
			return ClearList{}, usage(i18n.Tf("Cannot both set and clear %s.", "Нельзя одновременно задать и очистить поле %s.", name))
		}
		seen[name] = true
	}
	return ClearList{names: seen}, nil
}

// ParseField reads a typed argument after ParseClear, preserving false and zero.
func ParseField[T any](args map[string]any, name string, clear ClearList) (Field[T], error) {
	v, ok := args[name]
	if !ok {
		if clear.Has(name) {
			return Clear[T](), nil
		}
		return Field[T]{}, nil
	}
	if err := checkValue(v); err != nil {
		return Field[T]{}, err
	}
	value, ok := v.(T)
	if !ok || clear.Has(name) {
		return Field[T]{}, usage(i18n.Tf("Invalid update for field %s.", "Некорректное обновление поля %s.", name))
	}
	return Set(value), nil
}

// RequireChanges checks for an empty request before reading the resource.
// An explicit change can still be a no-op once current values are known.
func RequireChanges(changes ...interface{ IsKeep() bool }) error {
	for _, c := range changes {
		if !c.IsKeep() {
			return nil
		}
	}
	return usage(i18n.T("Specify at least one field to update or clear.", "Укажите хотя бы одно поле для изменения или очистки."))
}

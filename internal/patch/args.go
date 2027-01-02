// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package patch

import (
	"encoding/json"
	"math"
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
	value, ok := fieldValue[T](v)
	if !ok || clear.Has(name) {
		return Field[T]{}, usage(i18n.Tf("Invalid update for field %s.", "Некорректное обновление поля %s.", name))
	}
	return Set(value), nil
}

// JSON and CLI arguments usually arrive as float64, while a decoder using
// UseNumber preserves the token and stack calls can pass Go integers.
func fieldValue[T any](v any) (T, bool) {
	var value T
	switch dst := any(&value).(type) {
	case *int:
		n, ok := integerValue(v)
		if !ok || n < math.MinInt || n > math.MaxInt {
			return value, false
		}
		*dst = int(n)
	case *int64:
		n, ok := integerValue(v)
		if !ok {
			return value, false
		}
		*dst = n
	case *float64:
		f, ok := floatValue(v)
		if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
			return value, false
		}
		*dst = f
	default:
		typed, ok := v.(T)
		return typed, ok
	}
	return value, true
}

func integerValue(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		// Avoid rounding an overflowing or fractional token through float64.
		i, err := n.Int64()
		return i, err == nil
	case float64:
		const maxSafe = 1<<53 - 1
		if !math.IsNaN(n) && !math.IsInf(n, 0) && math.Trunc(n) == n && math.Abs(n) <= maxSafe {
			return int64(n), true
		}
	}
	return 0, false
}

func floatValue(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case json.Number:
		if strings.ContainsAny(string(n), ".eE") {
			f, err := n.Float64()
			return f, err == nil
		}
	}
	i, ok := integerValue(v)
	f := float64(i)
	// MaxInt64 rounds up to 2^63. Check the bound before converting back.
	return f, ok && f < 1<<63 && int64(f) == i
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

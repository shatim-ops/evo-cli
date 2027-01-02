// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package patch

import (
	"maps"
	"reflect"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// SetPatch represents replacement, incremental edits, or an explicit clear.
// Leave omitted slices nil and take Clear from ClearList.Has.
type SetPatch[T comparable] struct {
	Set    []T
	Add    []T
	Remove []T
	Clear  bool
}

func (p SetPatch[T]) IsKeep() bool {
	return !p.Clear && p.Set == nil && p.Add == nil && p.Remove == nil
}

// Validate rejects conflicts and empty operations before any cloud request.
func (p SetPatch[T]) Validate() error { return p.ValidateWith(nil) }

// ValidateWith also checks each element against an optional domain rule.
func (p SetPatch[T]) ValidateWith(accept func(T) bool) error {
	if p.Clear && (p.Set != nil || p.Add != nil || p.Remove != nil) {
		return usage(i18n.T("Cannot combine clear with set, add or remove for the same field.", "Нельзя сочетать clear с set, add или remove для одного поля."))
	}
	if p.Set != nil && (p.Add != nil || p.Remove != nil) {
		return usage(i18n.T("Cannot combine set with add or remove.", "Нельзя сочетать set с add или remove."))
	}
	for _, list := range [][]T{p.Set, p.Add, p.Remove} {
		if list != nil && len(list) == 0 {
			return usage(i18n.T("Pass a non-empty list. To clear a field, use clear: [...].", "Передайте непустой список. Для очистки поля используйте clear: [...]."))
		}
		for _, item := range list {
			v := reflect.ValueOf(item)
			// Interface elements can hold unhashable values. NaN cannot
			// be found again by a membership lookup, even in its own set.
			if !v.Comparable() || item != item ||
				(v.Kind() == reflect.String && strings.TrimSpace(v.String()) == "") ||
				(accept != nil && !accept(item)) {
				return usage(i18n.T("The list contains a blank or invalid element.", "В списке есть пустой или недопустимый элемент."))
			}
		}
	}
	removed := members(p.Remove)
	for _, item := range p.Add {
		if removed[item] {
			return usage(i18n.T("The same element occurs in add and remove.", "Один и тот же элемент есть в add и remove."))
		}
	}
	return nil
}

func members[T comparable](items []T) map[T]bool {
	m := make(map[T]bool, len(items))
	for _, x := range items {
		m[x] = true
	}
	return m
}

// EqualSet ignores ordering and duplicates. Nil and empty are equivalent.
func EqualSet[T comparable](a, b []T) bool { return maps.Equal(members(a), members(b)) }

// Apply takes a validated patch. Replacement follows the input order.
// Incremental edits retain surviving members, then append additions in
// first-seen order. A reordered or deduplicated set alone is unchanged.
func (p SetPatch[T]) Apply(current []T) (next []T, changed bool) {
	if p.Clear {
		return []T{}, len(current) > 0
	}
	base := current
	if p.Set != nil {
		base = p.Set
	}
	skip := members(p.Remove)
	next = make([]T, 0, len(base)+len(p.Add))
	for _, list := range [][]T{base, p.Add} {
		for _, item := range list {
			if !skip[item] {
				next = append(next, item)
				skip[item] = true
			}
		}
	}
	return next, !EqualSet(current, next)
}

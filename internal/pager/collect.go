// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package pager

import (
	"context"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

type inventoryKey struct{}

// InventoryRead requests complete project lists and strict empty-page checks.
func InventoryRead(ctx context.Context) context.Context {
	if IsInventoryRead(ctx) {
		return ctx
	}
	return context.WithValue(WithStrictEmpty(ctx), inventoryKey{}, true)
}

// IsInventoryRead reports whether the caller needs an unfiltered inventory.
func IsInventoryRead(ctx context.Context) bool {
	v, _ := ctx.Value(inventoryKey{}).(bool)
	return v
}

// Inventory contains only the result of a walk that reached the end.
type Inventory[T any] struct {
	Items []T
}

// History retains the validated prefix on failure. Pages counts complete
// pages. LimitHit distinguishes a depth bound from a failed read.
type History[T any] struct {
	Items     []T
	Pages     int
	Truncated bool
	LimitHit  bool
}

// CollectInventory discards all rows unless the final page confirms the end.
func CollectInventory[T any, C comparable](ctx context.Context, limit int, fetch func(context.Context, C) ([]T, C, error)) (Inventory[T], error) {
	var start C
	h, err := Collect(InventoryRead(ctx), start, limit, fetch)
	if err != nil {
		return Inventory[T]{}, err
	}
	if h.Truncated {
		return Inventory[T]{}, TooManyPages(h.Pages)
	}
	return Inventory[T]{Items: h.Items}, nil
}

// CollectHistory starts at the initial cursor and stops at the requested depth.
func CollectHistory[T any, C comparable](ctx context.Context, limit int, fetch func(context.Context, C) ([]T, C, error)) (History[T], error) {
	var start C
	return Collect(ctx, start, limit, fetch)
}

// Collect walks from start. The zero next cursor ends the walk ("" for
// tokens, 0 for offsets). A fetch error may carry a validated prefix of
// the failed page. Only history consumers may use that prefix.
func Collect[T any, C comparable](ctx context.Context, start C, limit int, fetch func(context.Context, C) ([]T, C, error)) (History[T], error) {
	var end C
	h := History[T]{Items: make([]T, 0), Truncated: true}
	seen := map[C]bool{start: true}
	cursor := start
	for h.Pages < min(limit, MaxPages) {
		if err := ctx.Err(); err != nil {
			return h, err
		}
		items, next, err := fetch(ctx, cursor)
		if err != nil {
			h.Items = append(h.Items, items...)
			return h, err
		}
		if err := ctx.Err(); err != nil {
			return h, err
		}
		if next != end {
			if seen[next] {
				return h, Incomplete(i18n.T("the page cursor repeats", "повторяется указатель страницы"))
			}
			if len(items) == 0 && isStrictEmpty(ctx) {
				return h, emptyContinuation()
			}
			seen[next] = true
		}
		h.Items = append(h.Items, items...)
		h.Pages++
		if next == end {
			h.Truncated = false
			return h, nil
		}
		cursor = next
	}
	h.LimitHit = true
	return h, nil
}

func emptyContinuation() error {
	return Incomplete(i18n.T("an empty page has a continuation", "пустая страница содержит указатель на следующую"))
}

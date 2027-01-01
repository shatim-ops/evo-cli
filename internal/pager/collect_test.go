// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package pager

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
)

func TestCollectInventoryDiscardsUnconfirmedRows(t *testing.T) {
	lastErr := errors.New("last page failed")
	for _, tc := range []struct {
		name         string
		limit, calls int
		wantErr      error
	}{
		{"page limit", MaxPages + 1, MaxPages, errIncomplete},
		{"smaller budget", 2, 2, errIncomplete},
		{"no budget", 0, 0, errIncomplete},
		{"last page", 3, 3, lastErr},
		{"same cursor", 3, 2, errIncomplete},
		{"cycle", 3, 3, errIncomplete},
		{"empty continuation", 3, 2, errIncomplete},
		{"cancelled on last page", 3, 2, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			got, err := CollectInventory(ctx, tc.limit, func(ctx context.Context, offset int) ([]int, int, error) {
				if !IsInventoryRead(ctx) || !isStrictEmpty(ctx) || offset != calls {
					t.Fatalf("page %d: unexpected mode or offset %d", calls, offset)
				}
				calls++
				if calls == tc.calls {
					switch tc.name {
					case "last page":
						return []int{calls}, 0, lastErr
					case "same cursor", "cycle":
						return []int{calls}, 1, nil
					case "empty continuation":
						return nil, calls, nil
					case "cancelled on last page":
						cancel()
						return []int{calls}, 0, nil
					}
				}
				return []int{calls}, calls, nil
			})
			if !errors.Is(err, tc.wantErr) || got.Items != nil || calls != tc.calls {
				t.Fatalf("rows=%d calls=%d err=%v, want no inventory after %d calls and %v", len(got.Items), calls, err, tc.calls, tc.wantErr)
			}
		})
	}
}

func TestCollectInventoryConfirmedEndAtLimit(t *testing.T) {
	got, err := CollectInventory(t.Context(), 2, func(_ context.Context, token string) ([]int, string, error) {
		switch token {
		case "":
			return []int{1}, "next", nil
		case "next":
			return nil, "", nil
		default:
			t.Fatalf("unexpected token %q", token)
			return nil, "", nil
		}
	})
	if err != nil || !slices.Equal(got.Items, []int{1}) {
		t.Fatalf("inventory=%+v err=%v", got, err)
	}
}

func TestCollectHistoryBoundary(t *testing.T) {
	fetch := func(_ context.Context, offset int) ([]int, int, error) {
		if offset == 2 {
			return []int{3}, 0, nil
		}
		return []int{1, 2}, 2, nil
	}
	h, err := CollectHistory(t.Context(), 1, fetch)
	if err != nil || !h.Truncated || !h.LimitHit || h.Pages != 1 || !slices.Equal(h.Items, []int{1, 2}) {
		t.Fatalf("limited history=%+v err=%v", h, err)
	}
	h, err = CollectHistory(t.Context(), 2, fetch)
	if err != nil || h.Truncated || h.LimitHit || h.Pages != 2 || !slices.Equal(h.Items, []int{1, 2, 3}) {
		t.Fatalf("complete history=%+v err=%v", h, err)
	}
	history, inventory := reflect.TypeOf(h), reflect.TypeFor[Inventory[int]]()
	if history.AssignableTo(inventory) || history.ConvertibleTo(inventory) {
		t.Fatal("history can be used as an inventory")
	}
}

func TestCollectStrictEmptyStopsBeforeFollowingCursor(t *testing.T) {
	ctx := WithStrictEmpty(t.Context())
	if _, _, err := ObjectPageCtx[map[string]any](ctx, []byte(`{"rows":[],"next":"a"}`), "rows", "next"); !IsIncomplete(err) {
		t.Fatalf("strict decoder accepted an empty page with a continuation: %v", err)
	}
	calls := 0
	h, err := CollectHistory(ctx, 3, func(_ context.Context, token string) ([]int, string, error) {
		calls++
		if token == "" {
			return []int{1}, "a", nil
		}
		return nil, "b", nil
	})
	if !IsIncomplete(err) || calls != 2 || !h.Truncated || h.LimitHit || h.Pages != 1 || !slices.Equal(h.Items, []int{1}) {
		t.Fatalf("history=%+v calls=%d err=%v", h, calls, err)
	}
}

func TestInventoryReadObjectPageRejectsGaps(t *testing.T) {
	for _, body := range []string{`{"next":"p2"}`, `{"rows":[],"next":"p2"}`, `{"unrelated":[]}`} {
		if _, _, err := ObjectPageCtx[map[string]any](InventoryRead(t.Context()), []byte(body), "rows", "next"); !IsIncomplete(err) {
			t.Errorf("inventory accepted %s: %v", body, err)
		}
		if _, _, err := ObjectPageCtx[map[string]any](t.Context(), []byte(body), "rows", "next"); err != nil {
			t.Errorf("ordinary page %s: %v", body, err)
		}
	}
}

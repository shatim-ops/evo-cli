// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package patch

import (
	"errors"
	"strings"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
)

func wantUsage(t *testing.T, err error) *clierrors.CLIError {
	t.Helper()
	var ce *clierrors.CLIError
	if !errors.As(err, &ce) || ce.Code != clierrors.CodeUsage {
		t.Fatalf("want USAGE, got %v", err)
	}
	return ce
}

func TestClearList(t *testing.T) {
	allowed := []string{"name", "tags"}
	for _, raw := range []any{nil, true, "name", []any{}, []any{nil}, []any{42}, []string{""}, []any{" \t"}, []any{"name", "name"}, []string{"tags", "secret-value"}, []string{" name "}} {
		c, err := ParseClear(map[string]any{"clear": raw}, allowed)
		wantUsage(t, err)
		if c.Has("tags") || strings.Contains(err.Error(), "secret-value") {
			t.Errorf("partial clear or leaked input: %v, %v", c, err)
		}
	}
	for _, v := range []any{"x", false, 0} {
		_, err := ParseClear(map[string]any{"name": v, "clear": []string{"name"}}, allowed)
		wantUsage(t, err)
	}
	args := map[string]any{"clear": []any{"name", "tags"}, "enabled": false}
	c, err := ParseClear(args, allowed)
	if err != nil || !c.Has("tags") || !c.Has("name") || c.Has("enabled") {
		t.Fatalf("%v %v", c, err)
	}
	name, err := ParseField[string](args, "name", c)
	if err != nil || !name.IsClear() {
		t.Fatal(name, err)
	}
	enabled, err := ParseField[bool](args, "enabled", c)
	if v, ok := enabled.Value(); err != nil || !ok || v {
		t.Fatal(enabled, err)
	}
	count, err := ParseField[int](args, "count", c)
	if err != nil || !count.IsKeep() {
		t.Fatal(count, err)
	}
	_, err = ParseField[string](args, "enabled", c)
	wantUsage(t, err)
}

func TestRejectImplicitClear(t *testing.T) {
	for _, v := range []any{nil, "", " \t", map[string]any(nil), []any{nil}} {
		args := map[string]any{"name": v}
		_, err := ParseClear(args, []string{"name"})
		if ce := wantUsage(t, err); !strings.Contains(ce.Hint, "clear: [...]") {
			t.Fatal(ce.Hint)
		}
		_, err = ParseField[any](args, "name", ClearList{})
		wantUsage(t, err)
	}
}

func TestRequireChanges(t *testing.T) {
	wantUsage(t, RequireChanges())
	wantUsage(t, RequireChanges(Field[string]{}, SetPatch[int]{}))
	for _, err := range []error{
		RequireChanges(Set(0)), RequireChanges(Clear[string]()), RequireChanges(Field[int]{}, SetPatch[int]{Clear: true}), RequireChanges(SetPatch[int]{Remove: []int{1}}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
}

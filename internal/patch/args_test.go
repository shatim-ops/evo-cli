// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package patch

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"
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

func TestParseFieldIntegers(t *testing.T) {
	var args map[string]any
	if err := json.Unmarshal([]byte(`{"count":0}`), &args); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []any{args["count"], json.Number("0"), int(0), int64(0)} {
		checkNumber(t, raw, int(0))
		checkNumber(t, raw, int64(0))
		checkNumber(t, raw, float64(0))
	}
	for _, raw := range []any{1.5, math.NaN(), math.Inf(1), math.Inf(-1),
		float64(1 << 53), -float64(1 << 53), float64(1 << 63), -float64(1 << 63),
		json.Number("1.5"), json.Number("9007199254740991.1"),
		json.Number("9223372036854775808"), json.Number("-9223372036854775809"), "0"} {
		rejectNumber[int](t, raw)
		rejectNumber[int64](t, raw)
	}
	checkNumber(t, float64(1<<53-1), int64(1<<53-1))
	checkNumber(t, -float64(1<<53-1), -int64(1<<53-1))
	checkNumber(t, json.Number("9223372036854775807"), int64(math.MaxInt64))
	checkNumber(t, int64(math.MinInt64), int64(math.MinInt64))
	checkNumber(t, int64(-42), -42)
	checkNumber(t, 42, int64(42))
	if strconv.IntSize == 32 {
		rejectNumber[int](t, int64(math.MaxInt32)+1)
		rejectNumber[int](t, int64(math.MinInt32)-1)
	}
}

func TestParseFieldFloat(t *testing.T) {
	checkNumber(t, 1.5, 1.5)
	checkNumber(t, json.Number("-1.5"), -1.5)
	checkNumber(t, int64(42), 42.0)
	for _, raw := range []any{math.NaN(), math.Inf(-1), math.Inf(1), json.Number("NaN"),
		json.Number("1e999"), json.Number("9007199254740993"), int64(1<<53 + 1), int64(math.MaxInt64), "1.5"} {
		rejectNumber[float64](t, raw)
	}
}

func checkNumber[T comparable](t *testing.T, raw any, want T) {
	t.Helper()
	f, err := ParseField[T](map[string]any{"count": raw}, "count", ClearList{})
	if v, ok := f.Value(); err != nil || !ok || v != want {
		t.Errorf("%T(%v) as %T: got %+v, %v, want Set(%v)", raw, raw, want, f, err, want)
	}
}

func rejectNumber[T any](t *testing.T, raw any) {
	t.Helper()
	_, err := ParseField[T](map[string]any{"count": raw}, "count", ClearList{})
	if err == nil {
		t.Errorf("accepted %T(%v) as %T", raw, raw, *new(T))
		return
	}
	wantUsage(t, err)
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

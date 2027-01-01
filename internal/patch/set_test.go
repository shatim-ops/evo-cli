// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package patch

import (
	"slices"
	"testing"
)

func TestSetPatchValidation(t *testing.T) {
	a, b := []string{"a"}, []string{"b"}
	for _, p := range []SetPatch[string]{
		{Set: a, Add: b}, {Set: a, Remove: b}, {Set: a, Clear: true}, {Add: a, Clear: true}, {Remove: a, Clear: true},
		{Add: []string{"a", "b"}, Remove: b},
		{Set: []string{}}, {Add: []string{}}, {Remove: []string{}},
		{Set: []string{""}}, {Add: []string{"a", " "}}, {Remove: []string{"\t"}},
	} {
		wantUsage(t, p.Validate())
	}
	positive := func(v int) bool { return v > 0 }
	for _, p := range []SetPatch[int]{{Add: []int{0}}, {Set: []int{-1}}, {Remove: []int{-1}}} {
		wantUsage(t, p.ValidateWith(positive))
	}
	type tag string
	wantUsage(t, SetPatch[tag]{Add: []tag{" "}}.Validate())
	wantUsage(t, SetPatch[any]{Remove: []any{[]int{1}}}.Validate())
}

func TestSetPatchApply(t *testing.T) {
	for _, tc := range []struct {
		p       SetPatch[int]
		want    []int
		changed bool
	}{
		{SetPatch[int]{}, []int{3, 1, 2}, false},
		{SetPatch[int]{Set: []int{2, 1, 2, 3}}, []int{2, 1, 3}, false},
		{SetPatch[int]{Set: []int{4, 5, 4}}, []int{4, 5}, true},
		{SetPatch[int]{Add: []int{3, 1}, Remove: []int{7}}, []int{3, 1, 2}, false},
		{SetPatch[int]{Add: []int{5, 1, 4, 5}, Remove: []int{3, 7, 3}}, []int{1, 2, 5, 4}, true},
		{SetPatch[int]{Clear: true}, []int{}, true},
	} {
		p := tc.p
		if err := p.Validate(); err != nil {
			t.Fatal(err)
		}
		current := []int{3, 1, 2, 3}
		next, changed := p.Apply(current)
		if next == nil || !slices.Equal(next, tc.want) || changed != tc.changed {
			t.Errorf("%+v: got %v, changed=%v", p, next, changed)
		}
		if again, changed := p.Apply(next); changed || !slices.Equal(again, next) {
			t.Errorf("repeat = %v, changed=%v", again, changed)
		}
		if len(next) > 0 {
			next[0] = 99
		}
		if !slices.Equal(current, []int{3, 1, 2, 3}) {
			t.Errorf("mutated current: %v", current)
		}
	}
	if !EqualSet([]int{1, 2, 1}, []int{2, 1}) || !EqualSet(nil, []int{}) || EqualSet([]int{1, 1}, []int{1, 2}) {
		t.Fatal("set equality")
	}
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package patch

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestField(t *testing.T) {
	var keep Field[string]
	for _, tc := range []struct {
		f                Field[string]
		state            FieldState
		value, put, wire string
	}{
		{keep, StateKeep, "", "old", ""},
		{Set("new"), StateSet, "new", "new", `"new"`},
		{Clear[string](), StateClear, "", "reset", "null"},
	} {
		f := tc.f
		v, ok := f.Value()
		if f.State() != tc.state || f.IsKeep() != (tc.state == StateKeep) || f.IsClear() != (tc.state == StateClear) || f.IsSet() != (tc.state == StateSet) || ok != f.IsSet() || v != tc.value {
			t.Fatalf("%+v: Value = (%q, %t)", f, v, ok)
		}
		if got := f.Apply("old", "reset"); got != tc.put {
			t.Errorf("%+v: PUT = %q", f, got)
		}
		got, err := json.Marshal(f)
		if tc.state == StateKeep {
			if !errors.Is(err, errKeepCannotMarshal) {
				t.Fatalf("Keep encoded: %s, %v", got, err)
			}
		} else if err != nil || string(got) != tc.wire {
			t.Errorf("encoded %s, %v", got, err)
		}
	}
	body := map[string]any{}
	keep.MergeMap(body, "title", "")
	Set(false).MergeMap(body, "enabled", true)
	Set(0).MergeMap(body, "count", 42)
	Clear[[]string]().MergeMap(body, "tags", []string{})
	if !reflect.DeepEqual(body, map[string]any{"enabled": false, "count": 0, "tags": []string{}}) {
		t.Fatalf("PATCH = %#v", body)
	}
}

func TestKeepCannotMarshalByValue(t *testing.T) {
	var _ json.Marshaler = Field[int]{}
	type request struct {
		Name Field[string] `json:"name,omitempty"`
	}
	original := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(original) })
	var previous string
	for _, lang := range []string{"en", "ru"} {
		i18n.SetLang(lang)
		if errKeepCannotMarshal.Error() == previous {
			t.Fatalf("missing translation for %s", lang)
		}
		previous = errKeepCannotMarshal.Error()
		for _, v := range []any{request{}, &request{}, map[string]Field[int]{"count": {}}} {
			if data, err := json.Marshal(v); !errors.Is(err, errKeepCannotMarshal) {
				t.Fatalf("%T: encoded Keep as %s, %v", v, data, err)
			}
		}
	}
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestExternalJSONStrictAtDepth(t *testing.T) {
	for _, bad := range []string{
		`{"a":{"b":[{"k":1,"\u006b":2}]}}`, `{"a":{"b":[null]}}`, `{"a":"\n"}`,
		`{"a":{"b":"\r"}}`, `{"a":{"b\u200b":1}}`, `{"a":[{"b":"\u202e"}]}`,
		`{"a":[{"b":"\u0000"}]}`, `{"a":{"b":{"c":{"d":[{}]}}}}`,
		`{"a":{"b":[` + strings.Repeat("1,", 64) + `1]}}`, `{"a":{"b":"` + strings.Repeat("x", 4097) + `"}}`,
		`{"a":{"b":"` + strings.Repeat("x", 4096) + `", "c":"` + strings.Repeat(" ", 12288) + `"}}`,
		`{"a":{"b":[` + strings.Repeat("["+strings.Repeat("1,", 63)+"1],", 4) + `1]}}`,
		`{"a":{"b":1}}` + strings.Repeat(" ", 64<<10),
	} {
		if err := CheckExternalJSON([]byte(bad)); err == nil {
			t.Errorf("accepted %.48s", bad)
		}
	}
	keys := map[string]any{}
	for i := 0; i < 65; i++ {
		keys[string(rune(0x410+i))] = true
	}
	raw, _ := json.Marshal(map[string]any{"a": keys})
	if CheckExternalJSON(raw) == nil {
		t.Error("65 keys accepted")
	}
	err := CheckExternalJSON([]byte(`{"a":{"b":[{"password":"never-print"}]}}`))
	if err == nil || !strings.Contains(err.Error(), "password") || strings.Contains(err.Error(), "never-print") {
		t.Fatalf("unsafe diagnostic %v", err)
	}
	if err := CheckExternalJSON([]byte(`{"a":{"b":[{"c":["\n\t",1.20]}]}}`)); err != nil {
		t.Fatal(err)
	}
}

func TestExternalArgsNotRewritten(t *testing.T) {
	tl := Tool{Decl: Decl{External: true}, InputSchema: objSchema(map[string]any{"mode": map[string]any{"type": "string", "enum": []any{"open"}}})}
	for _, s := range []string{" OPEN ", "Open", "open "} {
		a := map[string]any{"mode": s}
		if CheckArgs(tl, a) == nil || a["mode"] != s {
			t.Errorf("non-exact enum accepted or changed: %q", s)
		}
	}
}

func TestArgRulesAcceptJSONNumbers(t *testing.T) {
	for _, n := range []any{2, float64(2), json.Number("2")} {
		for rule, v := range map[string]any{"minLength": "a", "minimum": json.Number("1"), "maximum": json.Number("3"), "minItems": []any{"a"}} {
			p := map[string]any{rule: n}
			if CheckArgs(Tool{InputSchema: objSchema(map[string]any{"arg": p})}, map[string]any{"arg": v}) == nil {
				t.Errorf("%s ignored %T", rule, n)
			}
		}
	}
}

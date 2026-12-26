// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package jsoncheck

import "testing"

func TestLoneSurrogate(t *testing.T) {
	for raw, want := range map[string]bool{
		`{"a":"\ud83d\uDE00"}`:  false,
		`{"a":"\uD800\uDC00"}`:  false,
		`{"a":"\uDBFF\udfff"}`:  false,
		`{"a":"\ud800\ud800"}`:  true,
		`{"a":"\ud800\\udc00"}`: true,
		`{"\uDC00":1}`:          true,
		`{"a":"😀"}`:             false,
		`{"a":"\\ud800"}`:       false,
		`{"a":"\\\ud800"}`:      true,
		`{"a":"k\ud800"}`:       true,
		`{"a":"k\udfff"}`:       true,
		`{"a":"\ud83dx"}`:       true,
		`{"a":"\ud83dA"}`:       true,
		`{"a":"A\n\"\\"}`:       false,
		`{"a":"end\ud800`:       true,
		`{"a":"��"}`:            false,
	} {
		if got := LoneSurrogate([]byte(raw)); got != want {
			t.Errorf("%s: %v, want %v", raw, got, want)
		}
	}
}

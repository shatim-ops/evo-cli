// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package kubetools

import (
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// A refused kubectl flag is named without its value, includes the 1-based
// argument position and a safe next step, and speaks the active language (#2353, #2410).
func TestCheckConnectionFlags_NameTheFlagNotItsValue(t *testing.T) {
	const (
		secret   = "s3cr3tK8s27183650904512"
		nsSecret = "nsMarker99182736"
	)
	t.Cleanup(func() { i18n.SetLang(i18n.EN) })
	for _, lang := range []string{i18n.EN, i18n.RU} {
		i18n.SetLang(lang)
		for _, f := range []string{"--token=" + secret, "--password=" + secret, "--server=https://" + secret, "--kuberc=" + secret, "-s" + secret} {
			// Flag after the command (word 3) and before the command (word 1 / word 3).
			cases := []struct {
				fields []string
				posEN  string
				posRU  string
			}{
				{[]string{"get", "pods", f}, "word 3", "аргумент 3"},
				{[]string{f, "get", "pods"}, "word 1", "аргумент 1"},
				{[]string{"-n", nsSecret, f, "get", "pods"}, "word 3", "аргумент 3"},
			}
			for _, tc := range cases {
				err := CheckConnectionFlags(tc.fields)
				if err == nil {
					t.Fatalf("%s %v: want a refusal", lang, tc.fields)
				}
				msg := err.Error()
				low := strings.ToLower(msg)
				if strings.Contains(low, "s3cr3t") || strings.Contains(low, "nsmarker") {
					t.Errorf("%s %v: the refusal repeats a flag value: %s", lang, tc.fields, msg)
				}
				wantPos := tc.posEN
				wantStep := "omit "
				if lang == i18n.RU {
					wantPos = tc.posRU
					wantStep = "уберите "
				}
				if !strings.Contains(msg, wantPos) || !strings.Contains(msg, wantStep) {
					t.Errorf("%s %v: want position %q and next step %q in %q", lang, tc.fields, wantPos, wantStep, msg)
				}
			}
		}
	}
}

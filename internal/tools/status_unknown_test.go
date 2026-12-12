// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// A VM the cloud answers with no status: evo omits any status clause rather
// than fabricating "status unknown" (matching disk_create and vpc_create).
// A status the cloud does give — including literal "unknown" — stays quoted.
func TestVMNameTaken_EmptyStatusIsEvosWord(t *testing.T) {
	t.Cleanup(func() { i18n.SetLang(i18n.EN) })
	for lang, w := range map[string]struct{ empty, forbidden, literal string }{
		i18n.EN: {`(id "vm-1")`, "unknown", `status "unknown"`},
		i18n.RU: {`(id "vm-1")`, "неизвестен", `статус "unknown"`},
	} {
		i18n.SetLang(lang)
		for name, answer := range map[string]func(string) (string, bool){
			"foreignVMResult":  func(st string) (string, bool) { return foreignVMResult("web", "vm-1", st) },
			"recordedVMResult": func(st string) (string, bool) { return recordedVMResult("web", "vm-1", st) },
			"ForeignVMError": func(st string) (string, bool) {
				return toJSON(map[string]any{"error": (&deployplan.ForeignVMError{ID: "vm-1", Name: "web", Status: st}).Error()}), true
			},
		} {
			for _, empty := range []string{"", "   "} {
				text, _ := answer(empty)
				msg, _ := parseAnswer(t, text)["error"].(string)
				if !strings.Contains(msg, w.empty) || strings.Contains(strings.ToLower(msg), w.forbidden) {
					t.Errorf("%s %s, empty status %q: %q, want %q without %q", lang, name, empty, msg, w.empty, w.forbidden)
				}
			}
			text, _ := answer("unknown")
			msg, _ := parseAnswer(t, text)["error"].(string)
			if !strings.Contains(msg, w.literal) {
				t.Errorf("%s %s, the cloud's status \"unknown\": %q, want %q", lang, name, msg, w.literal)
			}
		}
	}
}

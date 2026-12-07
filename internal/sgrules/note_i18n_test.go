// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package sgrules

import (
	"strings"
	"testing"
	"unicode"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func hasCyrillic(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Cyrillic, r) {
			return true
		}
	}
	return false
}

func TestOpenResult_NoteLanguage(t *testing.T) {
	prev := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prev) })

	res := OpenResult{
		Opened:         []string{"80"},
		AlreadyOpen:    []string{"443"},
		OnlyFromGroups: []GroupOnlyPort{{Port: "8080", Groups: []string{"db"}}},
		Failed:         []string{"9090"},
		Untracked:      []string{"8443"},
	}

	i18n.SetLang(i18n.RU)
	ru := res.Note()
	for _, want := range []string{
		"открыты порты 80",
		"уже открыты 443",
		"порт 8080 НЕ открыт для запрошенного источника",
		"evo vpc security-groups --rules",
		"не удалось открыть 9090",
		"ID правила для 8443 неизвестен",
	} {
		if !strings.Contains(ru, want) {
			t.Errorf("RU note missing %q:\n%s", want, ru)
		}
	}
	for _, bad := range []string{
		"evo vpc sgs",
		"opened ports",
		"already open",
		"is NOT open",
		"FAILED to open",
		"rule ID unknown",
	} {
		if strings.Contains(ru, bad) {
			t.Errorf("RU note contains English %q:\n%s", bad, ru)
		}
	}

	i18n.SetLang(i18n.EN)
	en := res.Note()
	for _, want := range []string{
		"opened ports 80",
		"already open 443",
		"port 8080 is NOT open to the source asked for",
		"FAILED to open 9090",
		"rule ID unknown for 8443",
	} {
		if !strings.Contains(en, want) {
			t.Errorf("EN note missing %q:\n%s", want, en)
		}
	}
	if hasCyrillic(en) {
		t.Errorf("EN note contains Cyrillic:\n%s", en)
	}
}

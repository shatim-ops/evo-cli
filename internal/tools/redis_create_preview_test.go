// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestRedisCreate_PreviewCostNote(t *testing.T) {
	defer i18n.SetLang(i18n.Lang())
	for _, lang := range []string{i18n.EN, i18n.RU} {
		i18n.SetLang(lang)
		m, text, failed := callNamed(t, apiFakeRegistry(t, &apiFake{own: dbaasCreateOK}), "redis_create",
			map[string]any{"name": "cache", "cpu": 2, "ram": 4})
		preview, _ := m["preview"].(map[string]any)
		note := stringArg(preview, "cost_note")
		if !failed || !strings.Contains(note, i18n.T("estimate is unavailable", "Оценка стоимости недоступна")) {
			t.Errorf("%s preview: %s", lang, text)
		}
	}
}

func TestRedisCreate_CloudFieldsInReceiptAndRefusals(t *testing.T) {
	for _, tt := range []struct {
		status string
		args   map[string]any
		fields []string
	}{
		{"creating", map[string]any{"name": "cache", "cpu": 2, "ram": 4, "confirmed": true}, []string{"cluster_id", "operation_id", "created", "next_args"}},
		{"error", map[string]any{"name": "one"}, []string{"existing_id"}},
		{"need_specification", map[string]any{"name": "cache", "cpu": 64, "ram": 128}, []string{"resolved_version_id", "availability_zone", "available_specifications"}},
	} {
		t.Run(tt.status, func(t *testing.T) {
			m, text, _ := callNamed(t, apiFakeRegistry(t, &apiFake{own: dbaasCreateOK}), "redis_create", tt.args)
			if m["status"] != tt.status {
				t.Fatal(text)
			}
			for _, k := range tt.fields {
				if m[k] == nil || !slices.Contains(stringList(m["_untrusted"]), k) {
					t.Errorf("cloud field %s missing or outside _untrusted: %s", k, text)
				}
			}
		})
	}
}

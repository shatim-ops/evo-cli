// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestD123_MCPDocsPlacementReResolutionAndVisibilityWindow(t *testing.T) {
	docPath := filepath.Join("..", "..", "docs", "mcp.md")
	raw, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("D123: read %s: %v", docPath, err)
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")

	// Extract the "## Подтверждения" section so the lb_create caveat is verified in place.
	_, afterConfirm, ok := strings.Cut(text, "\n## Подтверждения\n")
	if !ok {
		t.Fatalf("D123: docs/mcp.md missing section \"## Подтверждения\"")
	}
	confirmSection, _, _ := strings.Cut(afterConfirm, "\n## ")

	var lbCaveat string
	for _, para := range strings.Split(confirmSection, "\n\n") {
		if strings.Contains(para, "`lb_create`") && strings.Contains(para, "`target_group_id`") {
			lbCaveat = strings.Join(strings.Fields(para), " ")
			break
		}
	}
	if lbCaveat == "" {
		t.Fatalf("D123: docs/mcp.md section \"## Подтверждения\" must contain the lb_create placement re-resolution caveat paragraph")
	}

	for _, check := range []struct {
		name  string
		parts []string
	}{
		{"saved_plan_contrast", []string{"без сохранённого плана", "deploy_apply(plan_id)", "зафиксированы в плане"}},
		{"re_resolution_at_send", []string{"confirmed=true", "зона, подсеть и VPC", "разрешаются повторно на момент отправки"}},
		{"target_group_id_source", []string{"`target_group_id`", "берётся из аргумента"}},
		{"stale_preview_recheck", []string{"между показом превью и подтверждением", "заново проверить превью"}},
	} {
		for _, want := range check.parts {
			if !strings.Contains(lbCaveat, want) {
				t.Errorf("D123: lb_create caveat in docs/mcp.md missing %s fragment %q; paragraph=%q", check.name, want, lbCaveat)
			}
		}
	}

	// Verify the temporary conservative 60-second visibility window note pending #2714 measurement.
	var windowPara string
	for _, para := range strings.Split(text, "\n\n") {
		if strings.Contains(para, "окно видимости") && strings.Contains(para, "interrupted.wait_seconds") {
			windowPara = strings.Join(strings.Fields(para), " ")
			break
		}
	}
	if windowPara == "" {
		t.Fatalf("D123: docs/mcp.md must document the temporary conservative 60s visibility window")
	}
	for _, want := range []string{"временное консервативное окно видимости", "60 секунд", "замера", "#2714"} {
		if !strings.Contains(windowPara, want) {
			t.Errorf("D123: visibility window note in docs/mcp.md missing %q; paragraph=%q", want, windowPara)
		}
	}
}

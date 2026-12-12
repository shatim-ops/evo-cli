// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestD123_MCPDocsPlacementReResolutionAndVisibilityWindow(t *testing.T) {
	readDoc := func(name string) string {
		t.Helper()
		docPath := filepath.Join("..", "..", "docs", name)
		raw, err := os.ReadFile(docPath)
		if err != nil {
			t.Fatalf("D123: read %s: %v", docPath, err)
		}
		return strings.ReplaceAll(string(raw), "\r\n", "\n")
	}

	findParagraph := func(section string, match func(string) bool) string {
		for _, para := range strings.Split(section, "\n\n") {
			normalized := strings.Join(strings.Fields(para), " ")
			if match(normalized) {
				return normalized
			}
		}
		return ""
	}

	// 1. Verify docs/mcp.md section "## Подтверждения" and visibility window note.
	mcpText := readDoc("mcp.md")
	_, afterMCPConfirm, ok := strings.Cut(mcpText, "\n## Подтверждения\n")
	if !ok {
		t.Fatalf("D123: docs/mcp.md missing section \"## Подтверждения\"")
	}
	mcpConfirmSection, _, _ := strings.Cut(afterMCPConfirm, "\n## ")

	mcpLBCaveat := findParagraph(mcpConfirmSection, func(p string) bool {
		return strings.Contains(p, "`lb_create`") && strings.Contains(p, "`target_group_id`")
	})
	if mcpLBCaveat == "" {
		t.Fatalf("D123: docs/mcp.md section \"## Подтверждения\" must contain the lb_create placement re-resolution caveat paragraph")
	}

	if strings.Contains(mcpLBCaveat, "не разрешаются повторно") {
		t.Errorf("D123: lb_create caveat in docs/mcp.md negates re-resolution; paragraph=%q", mcpLBCaveat)
	}
	for _, check := range []struct {
		name     string
		sentence string
	}{
		{
			"saved_plan_contrast",
			"Для платных созданий без сохранённого плана — в частности, для `lb_create` (в отличие от `deploy_apply(plan_id)`, где зона и подсеть зафиксированы в плане) —",
		},
		{
			"cli_and_mcp_confirmation_equivalence",
			"при повторном вызове с `confirmed=true` (как и при `--yes` в CLI)",
		},
		{
			"re_resolution_at_send_and_target_group_id_source",
			"параметры ресурса, вычисляемые по текущему состоянию облака (зона, подсеть и VPC, в том числе взятая из текущей карточки целевой группы), разрешаются повторно на момент отправки, тогда как `target_group_id` берётся из аргумента.",
		},
		{
			"stale_preview_recheck",
			"Если окружение изменилось между показом превью и подтверждением, нужно заново проверить превью перед отправкой.",
		},
	} {
		if !strings.Contains(mcpLBCaveat, check.sentence) {
			t.Errorf("D123: lb_create caveat in docs/mcp.md missing %s clause %q; paragraph=%q", check.name, check.sentence, mcpLBCaveat)
		}
	}

	// Verify the temporary conservative 60-second visibility window note pending #2714 measurement.
	mcpWindowPara := findParagraph(mcpText, func(p string) bool {
		return strings.Contains(p, "окно видимости") && strings.Contains(p, "interrupted.wait_seconds")
	})
	if mcpWindowPara == "" {
		t.Fatalf("D123: docs/mcp.md must document the temporary conservative 60s visibility window")
	}
	for _, want := range []string{"временное консервативное окно видимости", "60 секунд", "замера", "#2714"} {
		if !strings.Contains(mcpWindowPara, want) {
			t.Errorf("D123: visibility window note in docs/mcp.md missing %q; paragraph=%q", want, mcpWindowPara)
		}
	}

	// 2. Verify docs/guide.md section "## 8. Подтверждения": both the lb_create
	// placement re-resolution caveat and the visibility window + incomplete list
	// read behavior paragraph.
	guideText := readDoc("guide.md")
	_, afterGuideConfirm, ok := strings.Cut(guideText, "\n## 8. Подтверждения\n")
	if !ok {
		t.Fatalf("D123: docs/guide.md missing section \"## 8. Подтверждения\"")
	}
	guideConfirmSection, _, _ := strings.Cut(afterGuideConfirm, "\n## ")

	guideLBCaveat := findParagraph(guideConfirmSection, func(p string) bool {
		return strings.Contains(p, "`lb_create`") && strings.Contains(p, "`target_group_id`")
	})
	if guideLBCaveat == "" {
		t.Fatalf("D123: docs/guide.md section \"## 8. Подтверждения\" must contain the lb_create placement re-resolution caveat paragraph")
	}
	if strings.Contains(guideLBCaveat, "не разрешаются повторно") {
		t.Errorf("D123: lb_create caveat in docs/guide.md negates re-resolution; paragraph=%q", guideLBCaveat)
	}
	for _, check := range []struct {
		name     string
		sentence string
	}{
		{
			"saved_plan_contrast",
			"Для платных созданий без сохранённого плана — в частности, для `evo lb create` (MCP `lb_create`, в отличие от `deploy_apply(plan_id)`, где зона и подсеть зафиксированы в плане) —",
		},
		{
			"cli_and_mcp_confirmation_equivalence",
			"при повторном вызове с `--yes` (как и с `confirmed=true` в MCP)",
		},
		{
			"re_resolution_at_send_and_target_group_id_source",
			"параметры ресурса, вычисляемые по текущему состоянию облака (зона, подсеть и VPC, в том числе взятая из текущей карточки целевой группы), разрешаются повторно на момент отправки, тогда как `target_group_id` берётся из аргумента.",
		},
		{
			"stale_preview_recheck",
			"Если окружение изменилось между показом превью и подтверждением, нужно заново проверить превью перед отправкой.",
		},
	} {
		if !strings.Contains(guideLBCaveat, check.sentence) {
			t.Errorf("D123: lb_create caveat in docs/guide.md missing %s clause %q; paragraph=%q", check.name, check.sentence, guideLBCaveat)
		}
	}

	guideWindowPara := findParagraph(guideConfirmSection, func(p string) bool {
		return strings.Contains(p, "окно видимости") && strings.Contains(p, "interrupted.wait_seconds")
	})
	if guideWindowPara == "" {
		t.Fatalf("D123: docs/guide.md section \"## 8. Подтверждения\" must document the 60s visibility window and incomplete list read behavior")
	}
	for _, check := range []struct {
		name     string
		sentence string
	}{
		{
			"empty_list_does_not_prove_absence",
			"Пустой список сразу после обрыва не доказывает отсутствия ресурса в облаке.",
		},
		{
			"window_duration",
			"После обрыва или неизвестного исхода действует консервативное окно видимости облака (60 секунд).",
		},
		{
			"window_wait_exit_code_and_fields",
			"Пока окно не истекло, интерактивный вопрос на повторную отправку ещё недоступен: команда завершается с кодом 3, не спрашивает подтверждения и указывает, сколько секунд подождать (`interrupted.wait_seconds` в `--json`) и какой командой проверить список (`interrupted.read_tool`).",
		},
		{
			"incomplete_read_after_window",
			"Если окно уже истекло, но прочитать полный список ресурсов не удалось (например, API списка недоступен или вернул неполный ответ), команда также завершается с кодом 3 без запроса подтверждения; в этом случае ответ содержит только команду проверки (`interrupted.read_tool`, без `wait_seconds`).",
		},
	} {
		if !strings.Contains(guideWindowPara, check.sentence) {
			t.Errorf("D123: visibility window paragraph in docs/guide.md missing %s clause %q; paragraph=%q", check.name, check.sentence, guideWindowPara)
		}
	}
}

func TestD123_MCPConfirmSectionDistinguishesPreviewAndVisibilityWait(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "mcp.md"))
	if err != nil {
		t.Fatalf("read docs/mcp.md: %v", err)
	}
	mcpText := strings.ReplaceAll(string(raw), "\r\n", "\n")
	_, after, ok := strings.Cut(mcpText, "\n## Подтверждения\n")
	if !ok {
		t.Fatalf("docs/mcp.md missing section \"## Подтверждения\"")
	}
	section, _, _ := strings.Cut(after, "\n## ")
	normalized := strings.Join(strings.Fields(section), " ")

	for _, want := range []string{
		"Обычное превью",
		"interrupted.wait_seconds",
		"interrupted.read_tool",
		"без превью",
		"без `retry_confirmation`",
		"без поля `interrupted`",
		`{"going_on": true}`,
		"going_on.read",
		"не запрашивать согласие человека",
	} {
		if !strings.Contains(normalized, want) {
			t.Errorf("docs/mcp.md \"## Подтверждения\" missing %q", want)
		}
	}
	if strings.Contains(normalized, "при идущей операции (`going_on`) или при недоступном") {
		t.Errorf("docs/mcp.md \"## Подтверждения\" must not conflate going_on with interrupted.read_tool")
	}
	if strings.Contains(normalized, "одну и ту же для всех инструментов инструкцию агенту: показать превью") {
		t.Errorf("docs/mcp.md \"## Подтверждения\" still claims every confirmation_required asks to show a preview")
	}

	// Verify the visibility-wait JSON example parses and has no preview or retry_confirmation.
	foundWaitExample := false
	for _, block := range strings.Split(section, "```json\n")[1:] {
		body, _, ok := strings.Cut(block, "\n```")
		if !ok {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(body), &obj); err != nil {
			continue
		}
		interrupted, _ := obj["interrupted"].(map[string]any)
		if interrupted == nil || interrupted["wait_seconds"] == nil {
			continue
		}
		foundWaitExample = true
		if obj["status"] != "confirmation_required" {
			t.Errorf("wait example status=%v, want confirmation_required", obj["status"])
		}
		if interrupted["read_tool"] != "snat_list" || interrupted["retry_confirmation"] != nil {
			t.Errorf("wait example interrupted=%v, want read_tool=snat_list without retry_confirmation", interrupted)
		}
		if obj["preview"] != nil || obj["will_create"] != nil || obj["will_deploy"] != nil {
			t.Errorf("wait example must not carry a preview: %v", obj)
		}
		approval, _ := obj["approval"].(string)
		if !strings.Contains(approval, "do not request user approval yet") {
			t.Errorf("wait example approval must tell client not to request approval yet: %q", approval)
		}
	}
	if !foundWaitExample {
		t.Fatalf("docs/mcp.md \"## Подтверждения\" missing valid JSON example with interrupted.wait_seconds")
	}
}

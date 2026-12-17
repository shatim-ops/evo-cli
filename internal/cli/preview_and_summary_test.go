// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// Continuing an existing VM via `evo vm create <name> --vm-id <UUID> --dry-run`
// (provision preview with `adopts`) must not claim it will create a new VM and
// boot disk; it must show continuation of the existing VM and upcoming actions
// in both RU and EN.
func TestCreatePreview_ProvisionAdoptsDoesNotSayWillCreateVM(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const vmID = "00000000-0000-4000-8000-00000000d101"
	pubIP := true
	resp := map[string]any{
		"status": "confirmation_required",
		"adopts": map[string]any{
			"vm_id":     vmID,
			"vm_status": "creating",
		},
		"preview": engine.CreatePreview{
			Resource:  engine.ResourceVM,
			Name:      "web-1",
			ProjectID: "00000000-0000-4000-8000-000000000001",
			PublicIP:  &pubIP,
			VM: &deployplan.VMSpec{
				Disk: deployplan.DiskSpec{SizeGB: 10},
			},
			Params: []engine.PreviewParam{{Key: "ports", Value: "80, 443"}},
		},
	}

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			p, ok := createPreview("provision", resp)
			if !ok {
				t.Fatal("createPreview returned ok=false")
			}
			joined := p.Summary + "\n" + strings.Join(p.Lines, "\n")
			if lang == i18n.RU {
				if strings.Contains(joined, "Будет создано: ВМ") || strings.Contains(joined, "создать ВМ") {
					t.Errorf("RU continuation preview falsely promises creating a VM:\n%s", joined)
				}
				if !strings.Contains(p.Summary, "продолжить настройку существующей ВМ") || !strings.Contains(p.Summary, vmID) {
					t.Errorf("RU summary = %q, want continuation of %s", p.Summary, vmID)
				}
				if !strings.Contains(joined, "новая ВМ и загрузочный диск не создаются") {
					t.Errorf("RU preview missing no-new-VM statement:\n%s", joined)
				}
				if !strings.Contains(joined, "подтвердить или привязать floating IP") || !strings.Contains(joined, "открыть запрошенные порты") {
					t.Errorf("RU preview missing upcoming continuation actions:\n%s", joined)
				}
			} else {
				if strings.Contains(joined, "Will create: VM") || strings.Contains(joined, "create VM ") {
					t.Errorf("EN continuation preview falsely promises creating a VM:\n%s", joined)
				}
				if !strings.Contains(p.Summary, "continue existing VM") || !strings.Contains(p.Summary, vmID) {
					t.Errorf("EN summary = %q, want continuation of %s", p.Summary, vmID)
				}
				if !strings.Contains(joined, "no new VM or boot disk is created") {
					t.Errorf("EN preview missing no-new-VM statement:\n%s", joined)
				}
				if !strings.Contains(joined, "confirm or attach a floating IP") || !strings.Contains(joined, "open requested ports") {
					t.Errorf("EN preview missing upcoming continuation actions:\n%s", joined)
				}
			}
		})
	}
}

// `evo vm delete <UUID> --dry-run` and its confirmation prompt must show a
// human-readable Summary (delete VM / удалить ВМ) without the internal tool
// name `destroy`.
func TestToolPreviewForView_DestroyHasHumanSummaryWithoutInternalName(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const vmID = "00000000-0000-4000-8000-00000000d102"
	resp := map[string]any{
		"status":  "confirmation_required",
		"message": "confirm delete",
		"target": map[string]any{
			"id":   vmID,
			"name": "web-prod",
		},
	}

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			p := toolPreviewForView("destroy", resp, "")
			if strings.Contains(strings.ToLower(p.Summary), "destroy") {
				t.Errorf("%s summary leaked internal tool name: %q", lang, p.Summary)
			}
			if !strings.Contains(p.Summary, vmID) || !strings.Contains(p.Summary, "web-prod") {
				t.Errorf("%s summary = %q, want VM name and ID", lang, p.Summary)
			}
			if lang == i18n.RU {
				if !strings.HasPrefix(p.Summary, "удалить ВМ ") {
					t.Errorf("RU summary = %q, want prefix %q", p.Summary, "удалить ВМ ")
				}
			} else {
				if !strings.HasPrefix(p.Summary, "delete VM ") {
					t.Errorf("EN summary = %q, want prefix %q", p.Summary, "delete VM ")
				}
			}
		})
	}
}

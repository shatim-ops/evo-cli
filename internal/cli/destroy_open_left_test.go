// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// TestDestroyHumanPreview_ShowsOpenLeftDetailsBeforePrompt verifies that when a
// targeted destroy preview carries open_to_internet_left (with a cloud SG name
// kept out of unmarked message prose), the human CLI preview renders the rule
// details (SG name escaped on one line, shared interface count, protocol, port,
// and source CIDR) before the confirmation prompt in both EN and RU, with zero
// delete operations performed.
func TestDestroyHumanPreview_ShowsOpenLeftDetailsBeforePrompt(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	const sgName = "prod-sg\ncontrol-line"
	respJSON := `{
		"status": "confirmation_required",
		"message": "Security group rules in open_to_internet_left stay open to the internet after the delete. destroy permanently deletes the VM in target and all data on its disks (irreversible). Get the user's approval before proceeding.",
		"project_id": "00000000-0000-4000-8000-000000000001",
		"target": {"id": "0000a1a1-0000-4000-8000-000000000001", "name": "web"},
		"open_to_internet_left": {
			"groups": [{
				"id": "sg-1",
				"name": "prod-sg\ncontrol-line",
				"shared": true,
				"interfaces": 2,
				"rules": [{"id": "r-ssh", "protocol": "tcp", "port_range": "22:22", "source": "0.0.0.0/0"}]
			}]
		},
		"_untrusted": ["open_to_internet_left", "project_id", "target"]
	}`
	var resp map[string]any
	if err := json.Unmarshal([]byte(respJSON), &resp); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		lang       string
		wantShared string
		wantFrom   string
	}{
		{lang: i18n.EN, wantShared: "shared: 2 interface", wantFrom: "from 0.0.0.0/0"},
		{lang: i18n.RU, wantShared: "общая: интерфейсов в ней — 2", wantFrom: "с 0.0.0.0/0"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			p := toolPreview("destroy", resp)

			var outBuf, errBuf bytes.Buffer
			ok, err := confirm.Ask(t.Context(), p, confirm.Options{
				Out:   &outBuf,
				Err:   &errBuf,
				In:    strings.NewReader("n\n"),
				IsTTY: func() bool { return true },
			})
			if ok || !errors.Is(err, confirm.ErrConfirmationRequired) {
				t.Fatalf("expected decline with ErrConfirmationRequired, got ok=%v err=%v", ok, err)
			}
			out := errBuf.String()
			promptIdx := strings.LastIndex(out, strings.TrimSpace(confirm.Prompt()))
			if promptIdx < 0 {
				t.Fatalf("missing confirmation prompt in output:\n%s", out)
			}
			beforePrompt := out[:promptIdx]
			for _, want := range []string{"tcp 22:22", tc.wantFrom, tc.wantShared, `prod-sg\ncontrol-line`} {
				if !strings.Contains(beforePrompt, want) {
					t.Errorf("human preview before prompt missing %q:\n%s", want, beforePrompt)
				}
			}
			if strings.Contains(beforePrompt, sgName) {
				t.Errorf("cloud SG name must stay escaped on one line in human preview:\n%s", beforePrompt)
			}
			for _, bad := range []string{"destroy permanently deletes", "destroy безвозвратно удаляет"} {
				if strings.Contains(out, bad) {
					t.Errorf("CLI human destroy preview leaked internal MCP tool name %q:\n%s", bad, out)
				}
			}
		})
	}
}

func TestVMDeleteHumanPreview_HidesInternalDestroyToolNameBothLocales(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	for _, tc := range []struct {
		lang       string
		rawMsg     string
		wantSubstr string
		forbidden  []string
	}{
		{
			lang:       i18n.RU,
			rawMsg:     "destroy безвозвратно удаляет ВМ из поля target и все данные на её дисках. Получите согласие пользователя перед продолжением.",
			wantSubstr: "ВМ и все данные на её дисках будут удалены безвозвратно.",
			forbidden:  []string{"destroy безвозвратно удаляет", "destroy permanently deletes"},
		},
		{
			lang:       i18n.EN,
			rawMsg:     "destroy permanently deletes the VM in target and all data on its disks (irreversible). Get the user's approval before proceeding.",
			wantSubstr: "This permanently deletes the VM and all data on its disks (irreversible).",
			forbidden:  []string{"destroy permanently deletes", "destroy безвозвратно удаляет"},
		},
		{
			lang:       i18n.RU,
			rawMsg:     "ВМ из поля target записана здесь, но в облаке её уже нет: destroy удаляет её локальную запись и освобождает перечисленное ниже. Получите согласие пользователя перед продолжением.",
			wantSubstr: "Эта ВМ записана локально, но в облаке её уже нет",
			forbidden:  []string{"destroy удаляет", "destroy cleans up"},
		},
		{
			lang:       i18n.EN,
			rawMsg:     "The VM in target is recorded here but is no longer in the cloud: destroy cleans up its local record and releases what is listed below. Get the user's approval before proceeding.",
			wantSubstr: "This VM is recorded locally but is no longer in the cloud",
			forbidden:  []string{"destroy cleans up", "destroy удаляет"},
		},
	} {
		t.Run(tc.lang+"/"+tc.wantSubstr[:12], func(t *testing.T) {
			i18n.SetLang(tc.lang)
			resp := map[string]any{
				"status":  "confirmation_required",
				"message": tc.rawMsg,
				"target":  map[string]any{"id": "0000a1a1-0000-4000-8000-000000000001", "name": "web"},
			}
			p := toolPreview("destroy", resp)
			for _, dryRun := range []bool{true, false} {
				var outBuf, errBuf bytes.Buffer
				_, _ = confirm.Ask(t.Context(), p, confirm.Options{
					DryRun: dryRun,
					Out:    &outBuf,
					Err:    &errBuf,
					In:     strings.NewReader("n\n"),
					IsTTY:  func() bool { return true },
				})
				full := outBuf.String() + "\n" + errBuf.String()
				if !strings.Contains(full, tc.wantSubstr) {
					t.Errorf("dryRun=%v missing expected localized line %q:\n%s", dryRun, tc.wantSubstr, full)
				}
				for _, bad := range tc.forbidden {
					if strings.Contains(full, bad) {
						t.Errorf("dryRun=%v leaked internal MCP phrase %q:\n%s", dryRun, bad, full)
					}
				}
			}
		})
	}
}

func TestVMCreateContinuationPreview_FullTextNoCreateFIPPromiseBothLocales(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	const (
		vmUUID  = "00000000-0000-4000-8000-00000000c501"
		fipUUID = "00000000-0000-4000-8000-00000000c502"
	)
	forbidden := []string{
		"будет создан и привязан floating IP",
		"a floating IP will be created and attached",
	}

	cases := []struct {
		name     string
		publicIP bool
		fipID    string
		wantRU   string
		wantEN   string
	}{
		{
			name:     "with_recorded_fip_id",
			publicIP: true,
			fipID:    fipUUID,
			wantRU:   fipUUID,
			wantEN:   fipUUID,
		},
		{
			name:     "without_recorded_fip_id",
			publicIP: true,
			fipID:    "",
			wantRU:   "подтвердить существующий floating IP или привязать адрес при необходимости",
			wantEN:   "confirm existing floating IP or attach one if needed",
		},
		{
			name:     "private_vm",
			publicIP: false,
			fipID:    "",
			wantRU:   "нет (ВМ без floating IP)",
			wantEN:   "none (private VM, no floating IP)",
		},
	}

	for _, tc := range cases {
		for _, lang := range []string{i18n.RU, i18n.EN} {
			t.Run(tc.name+"/"+lang, func(t *testing.T) {
				i18n.SetLang(lang)
				adopts := map[string]any{"vm_id": vmUUID, "vm_status": "creating"}
				if tc.fipID != "" {
					adopts["floating_ip_id"] = tc.fipID
				}
				resp := map[string]any{
					"status": "confirmation_required",
					"adopts": adopts,
					"preview": map[string]any{
						"resource":  "vm",
						"name":      "web-cont",
						"public_ip": tc.publicIP,
						"vm": map[string]any{
							"flavor": map[string]any{"id": "f1", "name": "low-1-1"},
							"zone":   map[string]any{"id": "z1", "name": "ru.AZ-1"},
							"image":  map[string]any{"id": "i1", "name": "ubuntu-24.04"},
							"disk":   map[string]any{"size_gb": 20},
						},
					},
				}
				p, ok := createPreview("provision", resp)
				if !ok {
					t.Fatal("createPreview returned ok=false")
				}
				var outBuf, errBuf bytes.Buffer
				_, _ = confirm.Ask(t.Context(), p, confirm.Options{
					DryRun: true,
					Out:    &outBuf,
					Err:    &errBuf,
					IsTTY:  func() bool { return false },
				})
				full := outBuf.String() + "\n" + errBuf.String()
				for _, bad := range forbidden {
					if strings.Contains(full, bad) {
						t.Errorf("full preview text leaked forbidden create-FIP promise %q:\n%s", bad, full)
					}
				}
				want := tc.wantEN
				if lang == i18n.RU {
					want = tc.wantRU
				}
				if !strings.Contains(full, want) {
					t.Errorf("full preview text missing expected %q:\n%s", want, full)
				}
			})
		}
	}
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// The note of a VM left billed names commands a person or an agent copies:
// the id goes into them only in the form of an id, and the state the cloud
// sent is quoted, never a part of the command («Риск», conclusion 291-2).
func TestVMLeftNote_CommandsTakeOnlyAnIDOfItsForm(t *testing.T) {
	const id = "00000000-0000-4000-8000-0000000000a1"
	note := vmLeftNote(id, "error; rm -rf ~\x1b[2J")
	if !strings.Contains(note, "evo vm delete "+id) || !strings.Contains(note, "evo vm get "+id) {
		t.Errorf("an id of its form goes into the commands: %s", note)
	}
	if !strings.Contains(note, `"error; rm -rf ~\x1b[2J"`) {
		t.Errorf("the state the cloud sent is quoted: %s", note)
	}
	for _, bad := range []string{"x; rm -rf ~", "a b", "$(id)", "x\ny"} {
		note := vmLeftNote(bad, "")
		if strings.Contains(note, "evo vm delete "+bad) || strings.Contains(note, "evo vm get "+bad) {
			t.Errorf("%q, not of the form of an id, goes into a command: %s", bad, note)
		}
		if !strings.Contains(note, "evo vm list") {
			t.Errorf("%q: the note names no way to find the VM: %s", bad, note)
		}
	}
}

// Billed-VM failure hints in provision and deploy_apply must speak CLI commands
// in Russian (without MCP tool names), always require asking the person before
// deletion, keep English/MCP compatibility, and never interpolate a non-UUID
// cloud ID into a command.
func TestVMLeftHints_CLICommandsAndNonUUIDGuard(t *testing.T) {
	const (
		validID = "00000000-0000-4000-8000-0000000000a1"
		planID  = "plan-0123456789ab"
	)
	badIDs := []string{
		"vm-1; marker",
		"a b",
		"aaaaaaaa-bbbb-cccc",
		"vm-1\nnext-line",
		validID + "-extra",
		validID + "\nnext-line",
	}
	cause := errors.New("disk full")

	cases := []struct {
		name           string
		render         func(vmID string) string
		ruWant         []string
		enWant         []string
		ruDeny         []string
		badRuWant      []string
		badEnWant      []string
		badPrefix      []string
		ruShellQuoteID bool
	}{
		{
			name:      "vmLeftNoteCreating",
			render:    func(id string) string { return vmLeftNote(id, "") },
			ruWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "спросите человека"},
			enWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "ask the person"},
			ruDeny:    []string{"vm_get", "destroy vm_id", "%!(EXTRA"},
			badRuWant: []string{"спросите человека"},
			badEnWant: []string{"ask the person"},
			badPrefix: []string{
				"evo vm get ", "evo vm delete ", "destroy vm_id ",
			},
		},
		{
			name:      "vmLeftNoteFailed",
			render:    func(id string) string { return vmLeftNote(id, "error_creating") },
			ruWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "спросите человека"},
			enWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "ask the person"},
			ruDeny:    []string{"vm_get", "destroy vm_id", "%!(EXTRA"},
			badRuWant: []string{"спросите человека"},
			badEnWant: []string{"ask the person"},
			badPrefix: []string{
				"evo vm get ", "evo vm delete ", "destroy vm_id ",
			},
		},
		{
			name:           "provisionTimeoutMsgMCP",
			render:         func(id string) string { return provisionTimeoutMsg(false, id, 5*time.Minute, "", "") },
			ruWant:         []string{"evo vm get", "evo vm delete '" + validID + "'", "Спросите человека"},
			enWant:         []string{"vm_get", "destroy vm_id " + validID, "ask the person"},
			ruDeny:         []string{"vm_get", "destroy vm_id", "%!(EXTRA"},
			badRuWant:      []string{"спросите человека"},
			badEnWant:      []string{"ask the person"},
			badPrefix:      []string{"evo vm get ", "evo vm delete ", "destroy vm_id "},
			ruShellQuoteID: true,
		},
		{
			name:      "provisionTimeoutMsgCLI",
			render:    func(id string) string { return provisionTimeoutMsg(true, id, 5*time.Minute, "", "") },
			ruWant:    []string{"evo vm get " + validID, "evo vm delete '" + validID + "'", "Спросите человека"},
			enWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "ask the person"},
			ruDeny:    []string{"vm_get", "vm_list", "destroy vm_id", "%!(EXTRA"},
			badRuWant: []string{"спросите человека"},
			badEnWant: []string{"evo vm list", "ask the person"},
			badPrefix: []string{
				"evo vm get ", "evo vm delete ", "destroy vm_id ", "vm_get", "vm_list",
			},
		},
		{
			name:           "provisionFailedMsgMCP",
			render:         func(id string) string { return provisionFailedMsg(false, id, "error_creating", "", "") },
			ruWant:         []string{"оплачивается", "evo vm delete '" + validID + "'", "спросите человека"},
			enWant:         []string{"billed", "destroy vm_id " + validID, "ask the person"},
			ruDeny:         []string{"vm_get", "destroy vm_id", "%!(EXTRA"},
			badRuWant:      []string{"оплачивается", "спросите человека"},
			badEnWant:      []string{"billed", "ask the person"},
			badPrefix:      []string{"evo vm get ", "evo vm delete ", "destroy vm_id "},
			ruShellQuoteID: true,
		},
		{
			name:      "provisionFailedMsgCLI",
			render:    func(id string) string { return provisionFailedMsg(true, id, "error_creating", "", "") },
			ruWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "спросите человека"},
			enWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "ask the person"},
			ruDeny:    []string{"vm_get", "vm_list", "destroy vm_id", "%!(EXTRA"},
			badRuWant: []string{"спросите человека"},
			badEnWant: []string{"evo vm list", "ask the person"},
			badPrefix: []string{
				"evo vm get ", "evo vm delete ", "destroy vm_id ", "vm_get", "vm_list",
			},
		},
		{
			name:      "provisionLostCreateMsgMCP",
			render:    func(id string) string { return provisionLostOrInterruptedMsg(false, id, "", true) },
			ruWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "спросите человека"},
			enWant:    []string{"vm_get", "destroy vm_id " + validID, "ask the person"},
			ruDeny:    []string{"vm_get", "destroy vm_id", "%!(EXTRA"},
			badRuWant: []string{"в текущем проекте", "спросите человека"},
			badEnWant: []string{"in this project", "ask the person"},
			badPrefix: []string{
				"evo vm get ", "evo vm delete ", "destroy vm_id ",
			},
		},
		{
			name:      "provisionLostCreateMsgCLI",
			render:    func(id string) string { return provisionLostOrInterruptedMsg(true, id, "", true) },
			ruWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "спросите человека"},
			enWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "ask the person"},
			ruDeny:    []string{"vm_get", "vm_list", "destroy vm_id", "%!(EXTRA"},
			badRuWant: []string{"в текущем проекте", "спросите человека"},
			badEnWant: []string{"evo vm list", "in this project", "ask the person"},
			badPrefix: []string{
				"evo vm get ", "evo vm delete ", "destroy vm_id ", "vm_get", "vm_list",
			},
		},
		{
			name:      "provisionInterruptedMsgMCP",
			render:    func(id string) string { return provisionLostOrInterruptedMsg(false, id, "", false) },
			ruWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "спросите человека"},
			enWant:    []string{"vm_get", "destroy vm_id " + validID, "ask the person"},
			ruDeny:    []string{"vm_get", "destroy vm_id", "%!(EXTRA"},
			badRuWant: []string{"в текущем проекте", "спросите человека"},
			badEnWant: []string{"in this project", "ask the person"},
			badPrefix: []string{
				"evo vm get ", "evo vm delete ", "destroy vm_id ",
			},
		},
		{
			name:      "provisionInterruptedMsgCLI",
			render:    func(id string) string { return provisionLostOrInterruptedMsg(true, id, "", false) },
			ruWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "спросите человека"},
			enWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "ask the person"},
			ruDeny:    []string{"vm_get", "vm_list", "destroy vm_id", "%!(EXTRA"},
			badRuWant: []string{"в текущем проекте", "спросите человека"},
			badEnWant: []string{"evo vm list", "in this project", "ask the person"},
			badPrefix: []string{
				"evo vm get ", "evo vm delete ", "destroy vm_id ", "vm_get", "vm_list",
			},
		},
		{
			name:      "deployApplyEarlySaveErr",
			render:    func(id string) string { return deployApplyEarlySaveErr(id, cause).Error() },
			ruWant:    []string{"evo deploy apply", "evo vm get " + validID, "evo vm delete " + validID, "спросите человека"},
			enWant:    []string{"deploy_apply", "destroy vm_id " + validID, "ask the person"},
			ruDeny:    []string{"vm_get", "destroy vm_id", "deploy_apply", "%!(EXTRA"},
			badRuWant: []string{"спросите человека"},
			badEnWant: []string{"ask the person"},
			badPrefix: []string{
				"evo vm get ", "evo vm delete ", "destroy vm_id ",
			},
		},
		{
			name:      "deployApplyStateSaveErr",
			render:    func(id string) string { return deployApplyStateSaveErr(id, cause).Error() },
			ruWant:    []string{"evo deploy apply", "evo vm get " + validID, "evo vm delete " + validID, "спросите человека"},
			enWant:    []string{"deploy_apply", "destroy vm_id " + validID, "ask the person"},
			ruDeny:    []string{"vm_get", "destroy vm_id", "deploy_apply", "%!(EXTRA"},
			badRuWant: []string{"спросите человека"},
			badEnWant: []string{"ask the person"},
			badPrefix: []string{
				"evo vm get ", "evo vm delete ", "destroy vm_id ",
			},
		},
		{
			name:      "deployApplyErrorHint",
			render:    func(id string) string { return deployApplyErrorHint(id) },
			ruWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "evo deploy plan", "спросите человека"},
			enWant:    []string{"destroy vm_id " + validID, "deploy_plan", "ask the person"},
			ruDeny:    []string{"vm_get", "destroy vm_id", "deploy_plan", "%!(EXTRA"},
			badRuWant: []string{"спросите человека"},
			badEnWant: []string{"ask the person"},
			badPrefix: []string{
				"evo vm get ", "evo vm delete ", "destroy vm_id ",
			},
		},
		{
			name:      "deployApplyTimeoutHint",
			render:    func(id string) string { return deployApplyTimeoutHint(planID, id) },
			ruWant:    []string{"evo deploy apply " + planID, "evo vm get " + validID, "evo vm delete " + validID, "спросите человека"},
			enWant:    []string{"deploy_apply", planID, "destroy vm_id " + validID, "ask the person"},
			ruDeny:    []string{"vm_get", "destroy vm_id", "deploy_apply", "%!(EXTRA"},
			badRuWant: []string{"в текущем проекте", "спросите человека"},
			badEnWant: []string{"in this project", "ask the person"},
			badPrefix: []string{
				"evo vm get ", "evo vm delete ", "destroy vm_id ", "evo deploy apply", "deploy_apply", "подхватит", "adopts",
			},
		},
		{
			name:      "deployApplyStoppedHint",
			render:    func(id string) string { return deployApplyStoppedHint(planID, id) },
			ruWant:    []string{"evo deploy apply " + planID, "evo vm get " + validID, "evo vm delete " + validID, "спросите человека"},
			enWant:    []string{"deploy_apply", planID, "destroy vm_id " + validID, "ask the person"},
			ruDeny:    []string{"vm_get", "destroy vm_id", "deploy_apply", "%!(EXTRA"},
			badRuWant: []string{"в текущем проекте", "спросите человека"},
			badEnWant: []string{"in this project", "ask the person"},
			badPrefix: []string{
				"evo vm get ", "evo vm delete ", "destroy vm_id ", "evo deploy apply", "deploy_apply", "подхватит", "adopts",
			},
		},
		{
			name:      "appliedPlanErrorHint",
			render:    func(id string) string { return appliedPlanErrorHint(id) },
			ruWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "evo deploy plan", "спросите человека"},
			enWant:    []string{"destroy vm_id " + validID, "deploy_plan", "ask the person"},
			ruDeny:    []string{"vm_get", "destroy vm_id", "deploy_plan", "%!(EXTRA"},
			badRuWant: []string{"спросите человека"},
			badEnWant: []string{"ask the person"},
			badPrefix: []string{
				"evo vm get ", "evo vm delete ", "destroy vm_id ",
			},
		},
		{
			name:      "deployApplyErrorHintCLI",
			render:    func(id string) string { return deployApplyErrorHint(id, true) },
			ruWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "evo deploy plan", "спросите человека"},
			enWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "evo deploy plan", "ask the person"},
			ruDeny:    []string{"vm_get", "vm_list", "destroy vm_id", "deploy_plan", "%!(EXTRA"},
			badRuWant: []string{"спросите человека"},
			badEnWant: []string{"evo vm list", "evo deploy plan", "ask the person"},
			badPrefix: []string{
				"evo vm get ", "evo vm delete ", "destroy vm_id ", "vm_list", "deploy_plan",
			},
		},
		{
			name:      "deployApplyTimeoutHintCLI",
			render:    func(id string) string { return deployApplyTimeoutHint(planID, id, true) },
			ruWant:    []string{"evo deploy apply " + planID, "evo vm get " + validID, "evo vm delete " + validID, "спросите человека"},
			enWant:    []string{"evo deploy apply " + planID, "evo vm get " + validID, "evo vm delete " + validID, "ask the person"},
			ruDeny:    []string{"vm_get", "vm_list", "destroy vm_id", "deploy_apply", "%!(EXTRA"},
			badRuWant: []string{"в текущем проекте", "спросите человека"},
			badEnWant: []string{"evo vm list", "in this project", "ask the person"},
			badPrefix: []string{
				"evo vm get ", "evo vm delete ", "destroy vm_id ", "evo deploy apply", "deploy_apply", "vm_list", "подхватит", "adopts",
			},
		},
		{
			name:      "appliedPlanUnfinishedHint",
			render:    func(id string) string { return appliedPlanUnfinishedHint(id) },
			ruWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "спросите человека"},
			enWant:    []string{"vm_get", "destroy vm_id " + validID, "ask the person"},
			ruDeny:    []string{"vm_get", "destroy vm_id", "%!(EXTRA"},
			badRuWant: []string{"спросите человека"},
			badEnWant: []string{"ask the person"},
			badPrefix: []string{
				"evo vm get ", "evo vm delete ", "destroy vm_id ",
			},
		},
		{
			name:      "appliedPlanUnfinishedHintCLI",
			render:    func(id string) string { return appliedPlanUnfinishedHint(id, true) },
			ruWant:    []string{"evo vm get " + validID, "evo vm delete " + validID, "спросите человека"},
			enWant:    []string{"evo status", "evo vm get " + validID, "evo vm delete " + validID, "ask the person"},
			ruDeny:    []string{"vm_get", "vm_list", "destroy vm_id", "%!(EXTRA"},
			badRuWant: []string{"спросите человека"},
			badEnWant: []string{"evo status", "evo vm list", "ask the person"},
			badPrefix: []string{
				"evo vm get ", "evo vm delete ", "destroy vm_id ", "vm_list", "vm_get",
			},
		},
	}

	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			i18n.SetLang(i18n.RU)
			ruOut := tc.render(validID)
			for _, w := range tc.ruWant {
				if !strings.Contains(ruOut, w) {
					t.Errorf("RU valid UUID missing %q: %s", w, ruOut)
				}
			}
			for _, d := range tc.ruDeny {
				if strings.Contains(ruOut, d) {
					t.Errorf("RU valid UUID must not contain %q: %s", d, ruOut)
				}
			}

			i18n.SetLang(i18n.EN)
			enOut := tc.render(validID)
			for _, w := range tc.enWant {
				if !strings.Contains(enOut, w) {
					t.Errorf("EN valid UUID missing %q: %s", w, enOut)
				}
			}
			if strings.Contains(enOut, "%!(EXTRA") {
				t.Errorf("EN valid UUID has extra format arg: %s", enOut)
			}

			for _, lang := range []string{i18n.RU, i18n.EN} {
				i18n.SetLang(lang)
				for _, bad := range badIDs {
					out := tc.render(bad)
					quoted := strconv.Quote(bad)
					if !strings.Contains(out, quoted) {
						t.Errorf("%s non-UUID %q not quoted with quoteCloud: %s", lang, bad, out)
					}
					if tc.ruShellQuoteID && lang == i18n.RU {
						if q, ok := shellQuoteCLI(bad); ok {
							if !strings.Contains(out, "evo vm delete "+q) {
								t.Errorf("RU non-UUID %q missing single-quoted delete command %q: %s", bad, "evo vm delete "+q, out)
							}
							stripped := strings.ReplaceAll(strings.ReplaceAll(out, quoted, ""), q, "")
							if strings.Contains(stripped, bad) {
								t.Errorf("RU non-UUID %q appears unquoted in output: %s", bad, out)
							}
						} else {
							if !strings.Contains(out, "evo vm list") {
								t.Errorf("RU unsafe ID %q missing evo vm list hint: %s", bad, out)
							}
							if strings.Contains(strings.ReplaceAll(out, quoted, ""), bad) {
								t.Errorf("RU unsafe ID %q appears unquoted in output: %s", bad, out)
							}
							for _, pref := range tc.badPrefix {
								if strings.Contains(out, pref) {
									t.Errorf("RU unsafe ID %q must not emit command %q: %s", bad, pref, out)
								}
							}
						}
					} else {
						if !strings.Contains(out, "evo vm list") {
							t.Errorf("%s non-UUID %q missing neutral evo vm list hint: %s", lang, bad, out)
						}
						if strings.Contains(strings.ReplaceAll(out, quoted, ""), bad) {
							t.Errorf("%s non-UUID %q appears unquoted in output: %s", lang, bad, out)
						}
						for _, pref := range tc.badPrefix {
							if strings.Contains(out, pref) {
								t.Errorf("%s non-UUID %q must not emit command %q: %s", lang, bad, pref, out)
							}
						}
					}
					lower := strings.ToLower(out)
					if lang == i18n.RU {
						for _, w := range tc.badRuWant {
							if !strings.Contains(lower, strings.ToLower(w)) {
								t.Errorf("RU non-UUID %q missing %q: %s", bad, w, out)
							}
						}
						for _, d := range tc.ruDeny {
							if strings.Contains(out, d) {
								t.Errorf("RU non-UUID %q must not contain %q: %s", bad, d, out)
							}
						}
					} else {
						for _, w := range tc.badEnWant {
							if !strings.Contains(lower, strings.ToLower(w)) {
								t.Errorf("EN non-UUID %q missing %q: %s", bad, w, out)
							}
						}
						if strings.Contains(out, "%!(EXTRA") {
							t.Errorf("EN non-UUID %q has extra format arg: %s", bad, out)
						}
					}
				}
			}
		})
	}
}

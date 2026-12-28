// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

func TestExternalReadHelp(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })
	builtin := tools.New(nil)
	for _, lang := range []string{i18n.RU, i18n.EN} {
		i18n.SetLang(lang)
		treeGroupsOf(builtin) // warm the built-in cache
		for _, suffix := range []string{" A", " B"} {
			read := tools.ExternalRead{
				External: true, Name: "sample_get", Group: "sample", Verb: "get",
				GroupHelpRU: "Карточки", GroupHelpEN: "Cards", DescriptionRU: "Получить карточку", DescriptionEN: "Get card.",
				FieldNotesRU: []string{"CLOSED не означает исправление." + suffix},
				FieldNotesEN: []string{"CLOSED does not imply a fix." + suffix},
				IDArgName:    "id", InputSchema: map[string]any{
					"type": "object", "required": []string{"id"}, "additionalProperties": false,
					"properties": map[string]any{
						"id":         map[string]any{"type": "string"},
						"project_id": map[string]any{"type": "string", "format": "uuid"},
					},
				},
				ValidateArgs: func(map[string]any) error { return nil },
				Handler: func(context.Context, map[string]any) (string, bool) {
					t.Fatal("help executed the handler")
					return "", true
				},
			}
			other := read
			other.Name, other.Verb = "sample_read", "read"
			other.FieldNotesEN, other.FieldNotesRU = []string{"Read details." + suffix}, []string{"Подробности." + suffix}
			reg, err := tools.NewWithExternal(nil, []tools.ExternalRead{read, other})
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, cmd := range newTreeCmds(nil, reg) {
				if cmd.Name() != read.Group {
					continue
				}
				for _, e := range []tools.ExternalRead{read, other} {
					leaf, _, err := cmd.Find([]string{e.Verb})
					want := i18n.T(e.FieldNotesEN[0], e.FieldNotesRU[0])
					if !strings.Contains(leaf.Long, i18n.T("Arguments go to an external module.", "Аргументы передаются внешнему модулю.")) {
						t.Error("missing external argument notice")
					}
					if err != nil || cmd.Short != i18n.T(e.GroupHelpEN, e.GroupHelpRU) || leaf.Name() != e.Verb || !strings.Contains(leaf.Long, want) {
						t.Fatalf("missing localized help %q", want)
					}
				}
				found = true
			}
			if !found {
				t.Fatal("missing external group")
			}
			for _, group := range treeGroupsOf(builtin) {
				if group.Name == read.Group {
					t.Fatal("external group leaked into built-ins")
				}
			}
		}
	}
}

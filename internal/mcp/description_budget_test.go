// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/gateway"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// toolBudget is the bytes one tool may take in tools/list: its entry as
// the server sends it (name, description, inputSchema with the
// descriptions of the arguments, annotations), JSON. tools/list goes to
// every session of every agent; the growth of the whole is the ratchet of
// the pull request (tools-list.yml), this one is the share of each tool.
const toolBudget = 1500

// toolsOverBudget are the tools whose entry is over toolBudget, each with
// its ceiling: the bytes it takes now. A ceiling only goes down — an entry
// above it fails, and so does one below it (lower the ceiling, the bytes
// are not to be spent again). It only shrinks. Closes by 1.10 — moved from 1.8 by the
// owner's decision of 13.11, #1590, question 19 (release plan
// 1.7: P13, the shortening of the long descriptions inside D68, with a
// budget of bytes per description; what P13 does not reach in 1.7 goes on
// in 1.8).
var toolsOverBudget = map[string]int{}

// P13 and D68 (release plan 1.7; agent runs of Grok on 1.6.0): D68 moves
// what the scenario skills knew into the registry, P13 shortens the long
// descriptions — without a budget each would undo the other. The budget
// holds every tool's entry of tools/list: a new tool, or a tool that grows
// past toolBudget, fails; a tool over it keeps to its ceiling. Knowledge
// that does not fit goes into the card or the built-in skill (D68's
// invariant of coverage), not into a longer entry.
func TestToolsList_EachToolWithinItsBudget(t *testing.T) {
	forEachListLocale(t, checkEachToolBudget)
	t.Run("external", func(t *testing.T) {
		// Largest fixed overhead: a 64-byte name, title present and a
		// formatted UUID with a non-redundant ID label. Fill the entire
		// variable budget on top of it, including the space before a note.
		verb := strings.Repeat("v", 64-len("widget_"))
		title, label := strings.Repeat("я", 128), strings.Repeat("и", 128)
		note := "status — " + strings.Repeat("я", 160)
		desc := strings.Repeat("x", gateway.MaxOperationTextBytes-len(title+label+" "+note))
		op := gateway.Operation{ID: gateway.Identifier{EN: label, RU: label, Format: "uuid", MinLength: 36, MaxLength: 36}}
		raw, err := json.Marshal(op.UserInputSchema())
		if err != nil {
			t.Fatal(err)
		}
		var schema map[string]any
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		read := tools.ExternalRead{
			External: true, Name: "widget_" + verb, Group: "widget", Verb: verb, Title: title,
			DescriptionEN: desc, DescriptionRU: desc, GroupHelpEN: "Items", GroupHelpRU: "Записи",
			FieldNotesEN: []string{note}, FieldNotesRU: []string{note},
			IDArgName: "id", IDDescriptionRU: label, InputSchema: schema,
			ValidateArgs: func(map[string]any) error { return nil },
			Handler: func(context.Context, map[string]any) (string, bool) {
				t.Fatal("listing invoked handler")
				return "", true
			},
		}
		reg, err := tools.NewWithExternal(nil, []tools.ExternalRead{read})
		if err != nil {
			t.Fatal(err)
		}
		registered, ok := reg.Lookup(read.Name)
		if !ok || len(registered.ShortRU+" "+registered.DescriptionRU) >= toolBudget {
			t.Fatal("missing or oversized Russian description")
		}
		s := NewWithRegistry(reg, "test")
		if err := s.SetToolsets([]string{"all", "widget"}); err != nil {
			t.Fatal(err)
		}
		checkEachToolBudget(t, s)
		for _, tool := range s.ListTools() {
			if tool.Name == read.Name && strings.Contains(tool.Description, "Arguments go to an external module. Its provider declares this operation read-only.") {
				entry, err := json.Marshal(tool)
				if err != nil || len(entry) >= toolBudget {
					t.Fatalf("external entry: %d bytes, %v", len(entry), err)
				}
				t.Logf("largest external entry: %d bytes", len(entry))
				return
			}
		}
		t.Fatal("missing external notice")
	})
}

func forEachListLocale(t *testing.T, check func(*testing.T, *Server)) {
	t.Helper()
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			defer i18n.SetLang(i18n.Lang())
			i18n.SetLang(lang)
			forEachListMode(t, func(t *testing.T, s *Server) {
				checkEmbeddedList(t, s)
				check(t, s)
			})
		})
	}
}

func forEachListMode(t *testing.T, check func(*testing.T, *Server)) {
	t.Helper()
	for _, tc := range []struct {
		name              string
		bounded, readOnly bool
	}{
		{"default", false, false}, {"allow-project", true, false}, {"read-only", false, true}, {"both", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t)
			if tc.bounded {
				s.SetProjectBound()
			}
			if tc.readOnly {
				s.SetReadOnly()
			}
			check(t, s)
		})
	}
}

func checkEachToolBudget(t *testing.T, s *Server) {
	var largest int
	var label string
	var bad []string
	seen := map[string]bool{}
	for _, tl := range s.ListTools() {
		b, err := json.Marshal(tl)
		if err != nil {
			t.Fatal(err)
		}
		n := len(b)
		t.Logf("%s: %d bytes", tl.Name, n)
		if n > largest {
			largest, label = n, tl.Name
		}
		if tl.Name == findingList && i18n.Lang() == i18n.RU && n > toolBudget-60 {
			t.Errorf("%s needs at least 60 spare bytes in Russian", tl.Name)
		}
		if tl.Name == "k8s_add_nodepool" {
			if n > 1470 {
				t.Errorf("%s exceeds 1470 bytes", tl.Name)
			}
		}
		seen[tl.Name] = true
		ceiling, over := toolsOverBudget[tl.Name]
		switch {
		case !over && n > toolBudget:
			bad = append(bad, tl.Name+": "+strconv.Itoa(n)+" bytes in tools/list, over the budget of "+strconv.Itoa(toolBudget)+" — shorten it, or move what it says into the card or the built-in skill")
		case over && n > ceiling:
			bad = append(bad, tl.Name+": "+strconv.Itoa(n)+" bytes, over its ceiling of "+strconv.Itoa(ceiling)+" (toolsOverBudget) — the ceiling only goes down")
		case over && n <= toolBudget:
			bad = append(bad, tl.Name+": "+strconv.Itoa(n)+" bytes, within the budget: take its line out of toolsOverBudget")
		case over && n < ceiling:
			bad = append(bad, tl.Name+": "+strconv.Itoa(n)+" bytes, under its ceiling of "+strconv.Itoa(ceiling)+": lower the ceiling to "+strconv.Itoa(n))
		}
	}
	for name := range toolsOverBudget {
		if !seen[name] {
			bad = append(bad, name+": in toolsOverBudget, no such tool in tools/list")
		}
	}
	t.Logf("largest entry: %s (%d bytes)", label, largest)
	sort.Strings(bad)
	if len(bad) > 0 {
		t.Fatal(strings.Join(bad, "\n"))
	}
}

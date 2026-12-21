// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/intent"
)

// Compare first answers from fresh servers against an allowed-only directory.
// Different record times ensure a foreign record would displace an allowed one.
func TestProjectNoticeOnBothTransports(t *testing.T) {
	const foreign = "bbbbbb00-0000-4000-8000-00000000000f"
	cases := []struct {
		name   string
		args   map[string]any
		reason string
	}{
		{"history", map[string]any{"since": "2026-01-01"}, ""},
		{"history", map[string]any{"since": "2026-01-01", "check": true}, ""},
		{"agent_skill", map[string]any{"group": "vm"}, ""},
		{"history", map[string]any{"project_id": foreign}, "CONFIG_INVALID"},
		{"history", map[string]any{"since": "invalid"}, "USAGE"},
	}
	for i, c := range cases {
		for _, allowed := range []int{0, 1, 2} {
			t.Run(fmt.Sprintf("%d-%s/%d", i, c.name, allowed), func(t *testing.T) {
				setupCLI(t)
				saveProfile(t, "default", allowedProject)
				root, err := stateDir()
				if err != nil {
					t.Fatal(err)
				}
				dirs := intent.Dirs(root)
				open := func(i int, project, marker, note string) {
					t.Helper()
					if _, err := intent.Open(dirs[i%len(dirs)], intent.Intent{Tool: "vm_reboot", Name: marker, ProjectID: project, Note: note, Zone: marker + "-zone", Sent: true, Ended: true, StartedAt: time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC)}); err != nil {
						t.Fatal(err)
					}
				}
				for j, p := range []string{allowedProject, otherProject}[:allowed] {
					note := ""
					if j == 1 {
						note = `/private/fixture/allowed-note C:\fixtures\allowed-note`
					}
					open(j, p, "permitted-"+p, note)
				}
				run := func() map[string]map[string]any {
					t.Helper()
					result := map[string]map[string]any{}
					for tr, call := range mcpTransports(t, []string{allowedProject, otherProject}) {
						t.Run(tr, func(t *testing.T) {
							a := call(c.name, c.args)
							obj := parseObject(a.text)
							if a.rpcErr != "" || a.isErr != (c.reason != "") || c.reason != "" && obj["reason"] != c.reason {
								t.Fatalf("%s unexpected response: %+v", tr, a)
							}
							if strings.Contains(a.text, "excluded-record") || strings.Contains(a.text, root) || strings.Contains(a.text, "allowed-note") {
								t.Fatalf("%s record data in response: %s", tr, a.text)
							}
							notes, _ := obj["pending_operations"].([]any)
							_, present := obj["pending_operations"]
							labels, _ := obj["_untrusted"].([]any)
							count := 0
							for _, l := range labels {
								if l == "pending_operations" {
									count++
								}
							}
							if present != (allowed > 0) || len(notes) != allowed || count != min(1, allowed) {
								t.Fatalf("%s: expected %d pending records and their label, got %v, %v", tr, allowed, notes, labels)
							}
							for j, p := range []string{allowedProject, otherProject}[:allowed] {
								if line, ok := notes[j].(string); !ok || !strings.Contains(line, p) {
									t.Fatalf("%s missing project %s in %v", tr, p, notes)
								}
							}
							if c.reason != "" && !slices.Contains(labels, any("error")) {
								t.Errorf("%s missing error label: %v", tr, labels)
							}
							result[tr] = obj
						})
					}
					return result
				}
				want := run()
				for j := 0; j < 8; j++ {
					p := foreign
					if j < 2 {
						p = ""
					}
					open(2+j, p, fmt.Sprintf("excluded-record-%d", j), "")
				}
				for tr, got := range run() {
					if c.name == "history" && c.reason == "" {
						if got["hidden_without_project"] != float64(2) {
							t.Errorf("%s hidden count = %v", tr, got["hidden_without_project"])
						}
						delete(got, "hidden_without_project")
					}
					if !reflect.DeepEqual(got, want[tr]) {
						t.Fatalf("%s: excluded records changed the decoded response", tr)
					}
				}
			})
		}
	}
}

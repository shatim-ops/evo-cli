// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/cli"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// Calls identify live entry points in the checked-in scenarios. Acceptance
// describes the evidence a run would need. A row is never evidence that a
// run passed: a missing surface, warning, refusal or unknown cleanup outcome
// cannot establish full coverage.
type liveCoverageRow struct {
	Name       string            `json:"name"`
	Command    string            `json:"command,omitempty"`
	Calls      map[string]string `json:"calls,omitempty"`
	Arguments  string            `json:"arguments"`
	Acceptance string            `json:"acceptance"`
	Gap        string            `json:"gap,omitempty"`
}

func TestWorkflows_LiveCoverage(t *testing.T) {
	b, err := os.ReadFile("testdata/live_coverage.json")
	if err != nil {
		t.Fatal(err)
	}
	var inventory struct {
		Tools              []liveCoverageRow `json:"tools"`
		LocalCommands      []liveCoverageRow `json:"localCommands"`
		PendingIntegration []liveCoverageRow `json:"pendingIntegration"`
	}
	if !json.Valid(b) {
		t.Fatal("invalid coverage inventory JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&inventory); err != nil {
		t.Fatal(err)
	}

	commands := map[string]string{}
	for _, tool := range tools.New(nil).Tools() {
		commands[tool.Name] = strings.Join(strings.Fields("evo "+tool.CLI.Group+" "+tool.CLI.Verb), " ")
	}
	// These scenarios share resources with the release's other changes.
	// As their tools land, also check the scenario against the real registry.
	pending := map[string]string{
		"interface_get":        "evo vpc interface-get",
		"list_interfaces":      "evo vpc interfaces",
		"vm_history":           "evo vm history",
		"k8s_upgrade":          "evo k8s upgrade",
		"k8s_nodepool_upgrade": "evo k8s nodepool-upgrade",
	}
	checkLiveCoverageRows(t, pending, inventory.PendingIntegration, false)
	for _, row := range inventory.PendingIntegration {
		if _, ok := commands[row.Name]; ok {
			inventory.Tools = append(inventory.Tools, row)
		}
	}
	checkLiveCoverageRows(t, commands, inventory.Tools, false)

	local := map[string]string{}
	for _, path := range cli.LocalCommandPaths() {
		local[path] = ""
	}
	checkLiveCoverageRows(t, local, inventory.LocalCommands, true)
}

func checkLiveCoverageRows(t *testing.T, registered map[string]string, rows []liveCoverageRow, local bool) {
	t.Helper()
	seen := map[string]bool{}
	for _, row := range rows {
		command, ok := registered[row.Name]
		if !ok || seen[row.Name] {
			t.Errorf("%s: unknown or duplicate coverage row", row.Name)
		}
		seen[row.Name] = true
		if row.Command != command {
			t.Errorf("%s: command %q, registry has %q", row.Name, row.Command, command)
		}
		if strings.TrimSpace(row.Arguments) == "" || strings.TrimSpace(row.Acceptance) == "" {
			t.Errorf("%s: supply argument source and acceptance predicate", row.Name)
		}
		if len(row.Calls) == 0 && strings.TrimSpace(row.Gap) == "" {
			t.Errorf("%s: missing reason for lack of a direct scenario", row.Name)
		}
		for surface, file := range row.Calls {
			if surface != "cli" && (local || (surface != "toolsCall" && surface != "stdio" && surface != "http")) {
				t.Errorf("%s: unexpected surface %q", row.Name, surface)
			}
			dir, base := filepath.Split(file)
			if (dir != ".github/scripts/" && dir != ".github/workflows/") || strings.HasSuffix(base, "_test.sh") {
				t.Errorf("%s: expected a live workflow or script, got %q", row.Name, file)
				continue
			}
			info, err := os.Stat(filepath.Join("..", "..", file))
			if err != nil || !info.Mode().IsRegular() {
				t.Errorf("%s: missing scenario file %q", row.Name, file)
			}
		}
	}
	for name := range registered {
		if !seen[name] {
			t.Errorf("%s: registered without a live coverage row", name)
		}
	}
}

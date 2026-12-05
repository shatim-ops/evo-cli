// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestLocalDeploymentPathsInCLI(t *testing.T) {
	setupCLI(t)
	saveProfile(t, "default", pvProject)
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	rec := state.DeploymentRecord{ID: "legacy-deployment", VMID: "vm-legacy", Status: "running", ComposePath: filepath.Join(dir, "recorded-canary.yml")}
	if err := state.Write(state.DefaultPath(dir), &state.File{Version: 1, Deployments: []state.DeploymentRecord{rec}}); err != nil {
		t.Fatal(err)
	}
	defer i18n.SetLang(i18n.Lang())
	for _, lang := range []string{"en", "ru"} {
		i18n.SetLang(lang)
		for _, tool := range []string{"status", "list"} {
			args := []string{tool, "--json"}
			if tool == "status" {
				args = append(args, "--no-refresh")
			} else {
				args = []string{"tools", "call", "list", "--json"}
			}
			code, out, stderr := runCLI(t, "", args...)
			if code != 0 || !strings.Contains(out, "recorded-canary.yml") || !strings.Contains(out, rec.ID) {
				t.Fatalf("%s %v: exit %d: %s%s", lang, args, code, out, stderr)
			}
		}
		file := filepath.Join(dir, "selected-canary.yml")
		if err := os.WriteFile(file, []byte("services:\n  app:\n    image: nginx\n"), 0600); err != nil {
			t.Fatal(err)
		}
		for _, machine := range []bool{false, true} {
			args := []string{"deploy", "--yes", "-f", file}
			if machine {
				args = append(args, "--json")
			}
			code, out, stderr := runCLI(t, "", args...)
			msg := out + stderr
			if machine {
				msg = lastJSONError(t, stderr).Message
			}
			if code == 0 || !strings.Contains(msg, rec.ComposePath) || !strings.Contains(msg, file) || !machine && hasCyrillicText(msg) != (lang == "ru") {
				t.Fatalf("%s %v: exit %d: %s", lang, args, code, msg)
			}
		}
	}
}

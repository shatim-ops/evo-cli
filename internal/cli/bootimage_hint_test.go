// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"os"
	"strings"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestBootImage_DeployHintBySurface(t *testing.T) {
	setupCLI(t)
	withCloud(t, previewCloud{})
	t.Setenv("CLOUDRU_REGION", pvZone)
	t.Setenv("CLOUDRU_IMAGE_ID", "")
	t.Setenv("CLOUDRU_IMAGE", "")
	saveProfile(t, "default", pvProject)
	if err := os.WriteFile("docker-compose.yml", []byte("services:\n  web:\n    image: nginx\n    ports: [\"80:80\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("ru-cli-names-flag", func(t *testing.T) {
		ru(t)
		for _, args := range [][]string{{"deploy", "--dry-run"}, {"deploy", "--yes"}} {
			newProcess()
			code, _, stderr := runCLI(t, "", args...)
			if code != clerrors.ExitAuth {
				t.Fatalf("%v: exit %d, want %d\n%s", args, code, clerrors.ExitAuth, stderr)
			}
			if !strings.Contains(stderr, "--image") {
				t.Errorf("%v: RU CLI hint does not contain --image:\n%s", args, stderr)
			}
			if strings.Contains(stderr, "передайте image в вызове") {
				t.Errorf("%v: RU CLI hint still mentions MCP arg phrase:\n%s", args, stderr)
			}
		}
	})

	t.Run("json-keeps-arg-name", func(t *testing.T) {
		ru(t)
		for _, args := range [][]string{
			{"deploy", "--dry-run", "--json"},
			{"deploy", "--yes", "--json"},
			{"tools", "call", "deploy", "--json"},
		} {
			newProcess()
			code, _, stderr := runCLI(t, "", args...)
			if code != clerrors.ExitAuth {
				t.Fatalf("%v: exit %d, want %d\n%s", args, code, clerrors.ExitAuth, stderr)
			}
			env, ok := errorEnvelope(stderr)
			if !ok || env.Reason != clerrors.CodeConfigInvalid {
				t.Fatalf("%v: expected CONFIG_INVALID envelope, got %+v (%s)", args, env, stderr)
			}
			if strings.Contains(env.Hint, "--image") {
				t.Errorf("%v: JSON hint leaks CLI flag --image: %q", args, env.Hint)
			}
			if !strings.Contains(env.Hint, "pass image in the call") {
				t.Errorf("%v: JSON hint = %q, want MCP/EN arg phrasing", args, env.Hint)
			}
		}
	})

	t.Run("mcp-keeps-arg-name", func(t *testing.T) {
		old := i18n.Lang()
		t.Cleanup(func() { i18n.SetLang(old) })

		for _, lang := range []string{i18n.EN, i18n.RU} {
			i18n.SetLang(lang)
			got := stdioDetails(t, newMCPServer(nil), "deploy", map[string]any{})
			if got["reason"] != clerrors.CodeConfigInvalid {
				t.Fatalf("%s MCP deploy: reason = %v, want CONFIG_INVALID (%v)", lang, got["reason"], got)
			}
			hint, _ := got["hint"].(string)
			if strings.Contains(hint, "--image") {
				t.Errorf("%s MCP deploy hint leaks CLI flag --image: %q", lang, hint)
			}
			if !strings.Contains(hint, "image") {
				t.Errorf("%s MCP deploy hint missing image arg: %q", lang, hint)
			}
		}
	})
}

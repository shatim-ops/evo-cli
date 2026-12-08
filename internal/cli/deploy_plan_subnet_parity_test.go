// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

type noSubnetPreviewCloud struct{ previewCloud }

func (noSubnetPreviewCloud) ListSubnets(context.Context, string) ([]*provision.Subnet, error) {
	return nil, nil
}

// Regression test: deploy_plan when the target zone has no subnet must report
// reason=NOT_FOUND and CLI exit code 4 identically across Russian CLI, English
// CLI (EVO_LANG=en), and MCP.
func TestDeployPlan_NoSubnetInZone_ParityRUENMCP(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	dir := t.TempDir()
	t.Chdir(dir)
	isolateHome(t)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("CLOUDRU_KEY_ID", fakeKeyID)
	t.Setenv("CLOUDRU_SECRET", fakeSecret)
	withCloud(t, noSubnetPreviewCloud{})

	baseArgs := []string{"deploy", "plan", "--mode", "manual", "--image", "Ubuntu 22.04", "--zone", pvZone, "--flavor", "lowcost10-2-4", "--ssh-key", vmCreateOwnerKey}

	for _, tc := range []struct {
		name     string
		lang     string
		wantText string
		wantCyr  bool
	}{
		{name: "CLI_RU", lang: i18n.RU, wantText: "не найдена подсеть", wantCyr: true},
		{name: "CLI_EN", lang: i18n.EN, wantText: "no subnet found", wantCyr: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("EVO_LANG", tc.lang)
			i18n.SetLang(tc.lang)

			// Human CLI output: exit code 4 in both RU and EN.
			newProcess()
			exitCode, stdout, stderr := runCLI(t, "", baseArgs...)
			if exitCode != clierrors.ExitNotFound {
				t.Errorf("%s text: exit = %d, want %d (stdout=%q stderr=%q)", tc.name, exitCode, clierrors.ExitNotFound, stdout, stderr)
			}
			if stdout != "" {
				t.Errorf("%s text: unexpected stdout %q", tc.name, stdout)
			}
			if !strings.Contains(stderr, tc.wantText) {
				t.Errorf("%s text: stderr %q does not contain %q", tc.name, stderr, tc.wantText)
			}
			if gotCyr := hasCyrillicText(stderr); gotCyr != tc.wantCyr {
				t.Errorf("%s text: hasCyrillic=%v, want %v (stderr=%q)", tc.name, gotCyr, tc.wantCyr, stderr)
			}

			// CLI --json output: exit code 4 and reason=NOT_FOUND in both RU and EN.
			newProcess()
			i18n.SetLang(tc.lang)
			jsonExit, jsonOut, jsonErr := runCLI(t, "", append(append([]string(nil), baseArgs...), "--json")...)
			if jsonExit != clierrors.ExitNotFound || jsonOut != "" {
				t.Fatalf("%s --json: exit=%d want %d, stdout=%q, stderr=%q", tc.name, jsonExit, clierrors.ExitNotFound, jsonOut, jsonErr)
			}
			var envelope struct {
				Error output.ErrorBody `json:"error"`
			}
			if err := json.Unmarshal([]byte(jsonErr), &envelope); err != nil {
				t.Fatalf("%s --json: decode stderr %q: %v", tc.name, jsonErr, err)
			}
			if envelope.Error.Code != clierrors.ExitNotFound {
				t.Errorf("%s --json: error.code = %d, want %d", tc.name, envelope.Error.Code, clierrors.ExitNotFound)
			}
			if envelope.Error.Reason != clierrors.CodeNotFound {
				t.Errorf("%s --json: error.reason = %q, want %q", tc.name, envelope.Error.Reason, clierrors.CodeNotFound)
			}
		})
	}

	t.Run("MCP", func(t *testing.T) {
		t.Setenv("EVO_LANG", i18n.EN)
		i18n.SetLang(i18n.EN)
		s := mcp.New(func(o map[string]any) (*engine.Engine, error) {
			if o == nil {
				o = map[string]any{}
			}
			return toolEngine(o)
		}, "fixture")
		declareStateDir(s)

		raw := stdioRaw(t, s, "deploy_plan", map[string]any{
			"mode":    "manual",
			"image":   "Ubuntu 22.04",
			"zone":    pvZone,
			"flavor":  "lowcost10-2-4",
			"ssh_key": vmCreateOwnerKey,
		})
		answer, _ := roDecode(t, raw)
		if !answer.isErr {
			t.Fatalf("MCP deploy_plan: expected tool error, got %s", raw)
		}
		var fields map[string]any
		if err := json.Unmarshal([]byte(answer.text), &fields); err != nil {
			t.Fatalf("MCP deploy_plan: decode tool text %q: %v", answer.text, err)
		}
		if fields["status"] != "error" {
			t.Errorf("MCP deploy_plan: status = %v, want error (%s)", fields["status"], answer.text)
		}
		if fields["reason"] != clierrors.CodeNotFound {
			t.Errorf("MCP deploy_plan: reason = %v, want %s (%s)", fields["reason"], clierrors.CodeNotFound, answer.text)
		}
	})
}

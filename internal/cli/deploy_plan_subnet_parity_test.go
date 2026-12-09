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
// reason=USAGE and CLI exit code 1 identically across Russian CLI, English
// CLI (EVO_LANG=en), --json, and MCP — preserving 1.9.2 compatibility and
// ensuring the Russian "не найден" substring never flips the classification.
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

			// Human CLI output: exit code 1 in both RU and EN.
			newProcess()
			exitCode, stdout, stderr := runCLI(t, "", baseArgs...)
			if exitCode != clierrors.ExitGeneral {
				t.Errorf("%s text: exit = %d, want %d (stdout=%q stderr=%q)", tc.name, exitCode, clierrors.ExitGeneral, stdout, stderr)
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

			// CLI --json output: exit code 1 and reason=USAGE in both RU and EN.
			newProcess()
			i18n.SetLang(tc.lang)
			jsonExit, jsonOut, jsonErr := runCLI(t, "", append(append([]string(nil), baseArgs...), "--json")...)
			if jsonExit != clierrors.ExitGeneral || jsonOut != "" {
				t.Fatalf("%s --json: exit=%d want %d, stdout=%q, stderr=%q", tc.name, jsonExit, clierrors.ExitGeneral, jsonOut, jsonErr)
			}
			var envelope struct {
				Error output.ErrorBody `json:"error"`
			}
			if err := json.Unmarshal([]byte(jsonErr), &envelope); err != nil {
				t.Fatalf("%s --json: decode stderr %q: %v", tc.name, jsonErr, err)
			}
			if envelope.Error.Code != clierrors.ExitGeneral {
				t.Errorf("%s --json: error.code = %d, want %d", tc.name, envelope.Error.Code, clierrors.ExitGeneral)
			}
			if envelope.Error.Reason != clierrors.CodeUsage {
				t.Errorf("%s --json: error.reason = %q, want %q", tc.name, envelope.Error.Reason, clierrors.CodeUsage)
			}
			if !strings.Contains(envelope.Error.Message, "no subnet found") {
				t.Errorf("%s --json: error.message = %q, want English substring %q", tc.name, envelope.Error.Message, "no subnet found")
			}
		})
	}

	for _, tc := range []struct {
		name     string
		lang     string
		wantText string
	}{
		{name: "MCP_RU", lang: i18n.RU, wantText: "не найдена подсеть"},
		{name: "MCP_EN", lang: i18n.EN, wantText: "no subnet found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("EVO_LANG", tc.lang)
			i18n.SetLang(tc.lang)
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
				t.Fatalf("%s deploy_plan: expected tool error, got %s", tc.name, raw)
			}
			var fields map[string]any
			if err := json.Unmarshal([]byte(answer.text), &fields); err != nil {
				t.Fatalf("%s deploy_plan: decode tool text %q: %v", tc.name, answer.text, err)
			}
			if fields["status"] != "error" {
				t.Errorf("%s deploy_plan: status = %v, want error (%s)", tc.name, fields["status"], answer.text)
			}
			if fields["reason"] != clierrors.CodeUsage {
				t.Errorf("%s deploy_plan: reason = %v, want %s (%s)", tc.name, fields["reason"], clierrors.CodeUsage, answer.text)
			}
			if msg, _ := fields["error"].(string); !strings.Contains(msg, tc.wantText) {
				t.Errorf("%s deploy_plan: error = %q, want substring %q (%s)", tc.name, msg, tc.wantText, answer.text)
			}
		})
	}
}

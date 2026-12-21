// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

type noSubnetPreviewCloud struct{ previewCloud }

func (noSubnetPreviewCloud) ListSubnets(context.Context, string) ([]*provision.Subnet, error) {
	return nil, nil
}

// Regression test: deploy_plan when the target zone has no subnet must report
// reason=USAGE and CLI exit code 1 identically across Russian CLI, English
// CLI (EVO_LANG=en), --json, and real `evo mcp` (including under EVO_LANG=ru),
// preserving exact 1.9.2 English machine error text and absent hint.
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
	const (
		wantEN = "no subnet found for project/zone ru.AZ-1 — create a network+subnet in the Cloud.ru console first"
		wantRU = "не найдена подсеть для проекта и зоны ru.AZ-1 — сначала создайте сеть и подсеть в консоли Cloud.ru"
	)

	var cliJSONMsg string
	for _, tc := range []struct {
		name     string
		lang     string
		wantText string
		wantCyr  bool
	}{
		{name: "CLI_RU", lang: i18n.RU, wantText: wantRU, wantCyr: true},
		{name: "CLI_EN", lang: i18n.EN, wantText: wantEN, wantCyr: false},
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

			// CLI --json output: exit code 1, reason=USAGE, exact 1.9.2 English message, no hint.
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
			if envelope.Error.Message != wantEN {
				t.Errorf("%s --json: error.message = %q, want exact %q", tc.name, envelope.Error.Message, wantEN)
			}
			if strings.Contains(envelope.Error.Hint, "Create a network+subnet") {
				t.Errorf("%s --json: unexpected custom hint %q", tc.name, envelope.Error.Hint)
			}
			cliJSONMsg = envelope.Error.Message
		})
	}

	reqBytes, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "deploy_plan",
			"arguments": map[string]any{
				"mode":    "manual",
				"image":   "Ubuntu 22.04",
				"zone":    pvZone,
				"flavor":  "lowcost10-2-4",
				"ssh_key": vmCreateOwnerKey,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Install offline HTTP transport so real `evo mcp` hits our fake compute/IAM
	// endpoints without touching the network.
	prevBase := httpretry.DefaultBase
	httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonResp := func(status int, body string) *http.Response {
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    r,
			}
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/auth/token"):
			return jsonResp(http.StatusOK, `{"access_token":"fixture-iam-token-subnet-plan","expires_in":3600}`), nil
		case r.URL.Path == "/api/v1/availability-zones":
			return jsonResp(http.StatusOK, `{"items":[{"id":"`+pvZone+`","name":"ru.AZ-1"}]}`), nil
		case r.URL.Path == "/api/v1/flavors":
			return jsonResp(http.StatusOK, `{"total":1,"items":[{"id":"`+pvFlavor+`","name":"lowcost10-2-4","cpu":2,"ram":4,"availability_zones":[{"availability_zone_id":"`+pvZone+`","availability_zone_name":"ru.AZ-1","enabled":true}]}]}`), nil
		case r.URL.Path == "/api/v1/images":
			return jsonResp(http.StatusOK, `{"total":1,"items":[{"id":"`+pvImage+`","name":"Ubuntu 22.04"}]}`), nil
		case r.URL.Path == "/api/v1/images/"+pvImage:
			return jsonResp(http.StatusOK, `{"id":"`+pvImage+`","name":"Ubuntu 22.04","min_disk":20,"image_metadata":[{"name":"public_key","field_type":"public_key","mandatory_group":"authentication"}]}`), nil
		case r.URL.Path == "/api/v1/disk-types":
			return jsonResp(http.StatusOK, `{"items":[{"id":"00000000-0000-0000-0000-0000000000e6","name":"SSD"}]}`), nil
		case r.URL.Path == "/api/v1/subnets":
			return jsonResp(http.StatusOK, `{"items":[]}`), nil
		default:
			return jsonResp(http.StatusNotFound, `{"error":"unexpected path `+r.URL.Path+`"}`), nil
		}
	})
	t.Cleanup(func() { httpretry.DefaultBase = prevBase })

	// Real `evo mcp` forces English even when EVO_LANG=ru and must match CLI --json byte-for-byte.
	for _, tc := range []struct {
		name string
		lang string
	}{
		{name: "RealMCP_EVO_LANG_ru", lang: i18n.RU},
		{name: "RealMCP_EVO_LANG_en", lang: i18n.EN},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("EVO_LANG", tc.lang)
			i18n.SetLang(tc.lang)
			newProcess()

			code, stdout, stderr := runCLI(t, stdioInit+string(reqBytes)+"\n", "mcp")
			if code != 0 {
				t.Fatalf("%s: evo mcp exit=%d stderr=%q", tc.name, code, stderr)
			}
			var raw string
			for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
				if strings.Contains(line, `"id":1`) {
					raw = line
					break
				}
			}
			if raw == "" {
				t.Fatalf("%s: no id:1 response in stdout %q (stderr=%q)", tc.name, stdout, stderr)
			}
			answer, _ := roDecode(t, []byte(raw))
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
			if msg, _ := fields["error"].(string); msg != wantEN || msg != cliJSONMsg {
				t.Errorf("%s deploy_plan: error = %q, want exact %q (cliJSON=%q)", tc.name, msg, wantEN, cliJSONMsg)
			}
			if _, hasHint := fields["hint"]; hasHint {
				t.Errorf("%s deploy_plan: unexpected hint field (%s)", tc.name, answer.text)
			}
		})
	}
}

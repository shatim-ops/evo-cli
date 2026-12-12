// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// TestReflectedAPISecrets_MaskedAcrossCLIRUENJSONAndMCP verifies end-to-end that
// Bearer tokens and CLOUDRU_SECRET reflected in Cloud.ru HTTP 403/408/422/503
// responses (both CloudError services like VPC/DNS and Compute StatusError)
// never appear in CLI RU, CLI EN, CLI --json, or MCP output, while preserving
// HTTP status, error reason/code, exit code, _untrusted, and 408 hints.
func TestReflectedAPISecrets_MaskedAcrossCLIRUENJSONAndMCP(t *testing.T) {
	const (
		bearerMarker = "SYNTH-BEARER-REFLECT-11022026"
		secretMarker = "SYNTH-SECRET-REFLECT-11022026"
	)

	type faultCase struct {
		name            string
		tool            string
		cliArgs         []string
		matchPath       string
		status          int
		body            string
		wantReason      string
		wantExit        int
		wantHint        bool
		wantDetailMeta  bool
		wantStatusInMsg string
	}

	cases := []faultCase{
		{
			name:            "vpc 403 message",
			tool:            "vpc_list",
			cliArgs:         []string{"vpc", "list"},
			matchPath:       "/v1/vpcs",
			status:          http.StatusForbidden,
			body:            fmt.Sprintf(`{"message":"access denied for Authorization: Bearer %s; CLOUDRU_SECRET=%s; bare %s %s"}`, bearerMarker, secretMarker, bearerMarker, secretMarker),
			wantReason:      clerrors.CodeAPIError,
			wantExit:        clerrors.ExitAPI,
			wantHint:        true,
			wantStatusInMsg: "403",
		},
		{
			name:            "dns 408 timeout",
			tool:            "dns_zones",
			cliArgs:         []string{"dns", "zones"},
			matchPath:       "/v1/publicZones",
			status:          http.StatusRequestTimeout,
			body:            fmt.Sprintf(`{"message":"request timeout: Bearer %s secret %s"}`, bearerMarker, secretMarker),
			wantReason:      clerrors.CodeAPIError,
			wantExit:        clerrors.ExitAPI,
			wantStatusInMsg: "408",
		},
		{
			name:            "vpc 422 detail.input",
			tool:            "vpc_list",
			cliArgs:         []string{"vpc", "list"},
			matchPath:       "/v1/vpcs",
			status:          http.StatusUnprocessableEntity,
			body:            fmt.Sprintf(`{"detail":[{"type":"value_error","loc":["query","project_id"],"msg":"bad input with Bearer %s","input":{"authorization":"Bearer %s","secret":"%s"}}]}`, bearerMarker, bearerMarker, secretMarker),
			wantReason:      clerrors.CodeAPIError,
			wantExit:        clerrors.ExitAPI,
			wantDetailMeta:  true,
			wantStatusInMsg: "422",
		},
		{
			name:            "dns 503 raw body",
			tool:            "dns_zones",
			cliArgs:         []string{"dns", "zones"},
			matchPath:       "/v1/publicZones",
			status:          http.StatusServiceUnavailable,
			body:            fmt.Sprintf("upstream 503: Authorization: Bearer %s CLOUDRU_SECRET=%s %s", bearerMarker, secretMarker, secretMarker),
			wantReason:      clerrors.CodeAPIError,
			wantExit:        clerrors.ExitAPI,
			wantStatusInMsg: "503",
		},
		{
			name:            "compute 403 message",
			tool:            "vm_list",
			cliArgs:         []string{"vm", "list"},
			matchPath:       "/api/v1/vms",
			status:          http.StatusForbidden,
			body:            fmt.Sprintf(`{"message":"forbidden: Authorization: Bearer %s; CLOUDRU_SECRET=%s"}`, bearerMarker, secretMarker),
			wantReason:      clerrors.CodeAuthFailed,
			wantExit:        clerrors.ExitAuth,
			wantHint:        true,
			wantStatusInMsg: "403",
		},
		{
			name:            "compute 408 timeout preserves hint and exit 5",
			tool:            "vm_list",
			cliArgs:         []string{"vm", "list"},
			matchPath:       "/api/v1/vms",
			status:          http.StatusRequestTimeout,
			body:            fmt.Sprintf(`{"message":"request timed out for Bearer %s and %s"}`, bearerMarker, secretMarker),
			wantReason:      clerrors.CodeAPIError,
			wantExit:        clerrors.ExitAPI,
			wantHint:        true,
			wantStatusInMsg: "408",
		},
		{
			name:            "compute 422 message",
			tool:            "vm_list",
			cliArgs:         []string{"vm", "list"},
			matchPath:       "/api/v1/vms",
			status:          http.StatusUnprocessableEntity,
			body:            fmt.Sprintf(`{"message":"validation failed: Bearer %s CLOUDRU_SECRET=%s"}`, bearerMarker, secretMarker),
			wantReason:      clerrors.CodeAPIError,
			wantExit:        clerrors.ExitAPI,
			wantHint:        true,
			wantStatusInMsg: "422",
		},
		{
			name:            "compute 422 detail.input",
			tool:            "vm_list",
			cliArgs:         []string{"vm", "list"},
			matchPath:       "/api/v1/vms",
			status:          http.StatusUnprocessableEntity,
			body:            fmt.Sprintf(`{"detail":[{"type":"value_error","loc":["query","project_id"],"msg":"invalid project_id (%s)","input":{"authorization":"Bearer %s","secret":"%s"}}]}`, secretMarker, bearerMarker, secretMarker),
			wantReason:      clerrors.CodeAPIError,
			wantExit:        clerrors.ExitAPI,
			wantHint:        true,
			wantDetailMeta:  true,
			wantStatusInMsg: "422",
		},
		{
			name:            "compute 503 service unavailable",
			tool:            "vm_list",
			cliArgs:         []string{"vm", "list"},
			matchPath:       "/api/v1/vms",
			status:          http.StatusServiceUnavailable,
			body:            fmt.Sprintf("backend unavailable: Bearer %s and %s", bearerMarker, secretMarker),
			wantReason:      clerrors.CodeAPIError,
			wantExit:        clerrors.ExitAPI,
			wantHint:        true,
			wantStatusInMsg: "503",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			t.Setenv("CLOUDRU_KEY_ID", "00000000000000000000000000000000")
			t.Setenv("CLOUDRU_SECRET", secretMarker)

			// Route IAM token exchange through the test transport so IAMProvider
			// registers both Secret and AccessToken automatically.
			origExtra := w.rt.extra
			hits := 0
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/api/v1/auth/token" {
					return httpFault(http.StatusOK, fmt.Sprintf(`{"access_token":%q,"expires_in":3600}`, bearerMarker))(r)
				}
				if r.URL.Path == tc.matchPath {
					hits++
					return httpFault(tc.status, tc.body)(r)
				}
				return origExtra(r)
			}

			iam := auth.NewIAMProvider(
				auth.Credentials{KeyID: "00000000000000000000000000000000", Secret: secretMarker},
				&http.Client{Transport: w.rt},
				nil,
			)
			compute := provision.NewCloudRuAdapter(&http.Client{Transport: w.rt}, "")
			compute.SetToken(bearerMarker)
			compute.Backoff = time.Millisecond

			prevEngine := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prevEngine(o)
				if err != nil {
					return nil, err
				}
				e.Auth = iam
				e.Cloud = compute
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			srv := parityServers(t)

			assertNoSecrets := func(where, text string) {
				t.Helper()
				for _, bad := range []string{bearerMarker, secretMarker} {
					if strings.Contains(text, bad) {
						t.Errorf("%s leaked %q in:\n%s", where, bad, text)
					}
				}
			}

			assertDetailMeta := func(where, text string) {
				t.Helper()
				if !tc.wantDetailMeta {
					return
				}
				for _, keep := range []string{"value_error", "project_id", "[REDACTED]"} {
					if !strings.Contains(text, keep) {
						t.Errorf("%s lost validation metadata %q in:\n%s", where, keep, text)
					}
				}
			}

			// 1. CLI EN (human)
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)
			codeEN, outEN, errEN := runCLI(t, "", tc.cliArgs...)
			if codeEN != tc.wantExit {
				t.Errorf("CLI EN exit = %d, want %d (stdout=%q stderr=%q)", codeEN, tc.wantExit, outEN, errEN)
			}
			assertNoSecrets("CLI EN stdout", outEN)
			assertNoSecrets("CLI EN stderr", errEN)
			assertDetailMeta("CLI EN", outEN+errEN)
			if !strings.Contains(outEN+errEN, tc.wantStatusInMsg) {
				t.Errorf("CLI EN missing HTTP status %s in:\n%s", tc.wantStatusInMsg, outEN+errEN)
			}

			// 2. CLI RU (human)
			t.Setenv("EVO_LANG", i18n.RU)
			i18n.SetLang(i18n.RU)
			codeRU, outRU, errRU := runCLI(t, "", tc.cliArgs...)
			if codeRU != tc.wantExit {
				t.Errorf("CLI RU exit = %d, want %d (stdout=%q stderr=%q)", codeRU, tc.wantExit, outRU, errRU)
			}
			assertNoSecrets("CLI RU stdout", outRU)
			assertNoSecrets("CLI RU stderr", errRU)
			assertDetailMeta("CLI RU", outRU+errRU)
			if !strings.Contains(outRU+errRU, tc.wantStatusInMsg) {
				t.Errorf("CLI RU missing HTTP status %s in:\n%s", tc.wantStatusInMsg, outRU+errRU)
			}

			// 3. CLI --json
			t.Setenv("EVO_LANG", i18n.RU)
			i18n.SetLang(i18n.RU)
			codeJSON, outJSON, errJSON := runCLI(t, "", append(append([]string{}, tc.cliArgs...), "--json")...)
			if codeJSON != tc.wantExit {
				t.Errorf("CLI --json exit = %d, want %d (stdout=%q stderr=%q)", codeJSON, tc.wantExit, outJSON, errJSON)
			}
			assertNoSecrets("CLI --json stdout", outJSON)
			assertNoSecrets("CLI --json stderr", errJSON)
			assertDetailMeta("CLI --json", outJSON+errJSON)

			var cliJSON map[string]any
			if err := json.Unmarshal([]byte(errJSON), &cliJSON); err != nil {
				t.Fatalf("CLI --json stderr is not JSON: %v (stdout=%q stderr=%q)", err, outJSON, errJSON)
			}
			errObj, _ := cliJSON["error"].(map[string]any)
			if errObj == nil {
				t.Fatalf("CLI --json missing error object: %q", errJSON)
			}
			if gotCode, _ := errObj["code"].(float64); int(gotCode) != tc.wantExit {
				t.Errorf("CLI --json error.code = %v, want %d (%q)", errObj["code"], tc.wantExit, errJSON)
			}
			if gotReason, _ := errObj["reason"].(string); gotReason != tc.wantReason {
				t.Errorf("CLI --json error.reason = %q, want %q (%q)", gotReason, tc.wantReason, errJSON)
			}
			if gotMsg, _ := errObj["message"].(string); !strings.Contains(gotMsg, tc.wantStatusInMsg) {
				t.Errorf("CLI --json error.message missing HTTP status %s: %q", tc.wantStatusInMsg, gotMsg)
			}
			if tc.wantHint {
				if h, _ := errObj["hint"].(string); strings.TrimSpace(h) == "" {
					t.Errorf("CLI --json expected non-empty hint for %s (%q)", tc.name, errJSON)
				}
			}
			if untrusted, ok := errObj["_untrusted"].([]any); !ok || len(untrusted) == 0 {
				t.Errorf("CLI --json missing _untrusted markers in %q", errJSON)
			}

			// 4. MCP stdio
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)
			mcpRaw := string(stdioRaw(t, srv.stdio, tc.tool, map[string]any{}))
			assertNoSecrets("MCP stdio", mcpRaw)
			assertDetailMeta("MCP stdio", mcpRaw)

			var mcpEnv struct {
				Result struct {
					IsError bool `json:"isError"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"result"`
			}
			if err := json.Unmarshal([]byte(mcpRaw), &mcpEnv); err != nil {
				t.Fatalf("MCP response is not JSON: %v (%q)", err, mcpRaw)
			}
			if !mcpEnv.Result.IsError || len(mcpEnv.Result.Content) == 0 {
				t.Fatalf("expected MCP error content, got %q", mcpRaw)
			}
			var mcpPayload map[string]any
			if err := json.Unmarshal([]byte(mcpEnv.Result.Content[0].Text), &mcpPayload); err != nil {
				t.Fatalf("MCP content text is not JSON: %v (%q)", err, mcpEnv.Result.Content[0].Text)
			}
			if gotReason, _ := mcpPayload["reason"].(string); gotReason != tc.wantReason {
				t.Errorf("MCP reason = %q, want %q (%q)", gotReason, tc.wantReason, mcpEnv.Result.Content[0].Text)
			}
			if gotErr, _ := mcpPayload["error"].(string); !strings.Contains(gotErr, tc.wantStatusInMsg) {
				t.Errorf("MCP error missing HTTP status %s: %q", tc.wantStatusInMsg, gotErr)
			}
			if tc.wantHint {
				if h, _ := mcpPayload["hint"].(string); strings.TrimSpace(h) == "" {
					t.Errorf("MCP expected non-empty hint for %s (%q)", tc.name, mcpEnv.Result.Content[0].Text)
				}
			}
			if untrusted, ok := mcpPayload["_untrusted"].([]any); !ok || len(untrusted) == 0 {
				t.Errorf("MCP missing _untrusted markers in %q", mcpEnv.Result.Content[0].Text)
			}

			if hits < 4 {
				t.Fatalf("fault handler hit %d times, want >= 4 (EN, RU, --json, MCP)", hits)
			}
		})
	}
}

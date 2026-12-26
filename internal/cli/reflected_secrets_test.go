// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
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

// TestReflectedAPISecrets_ComplexEncodingsAndS3AcrossFourSurfaces verifies that
// synthetic secrets containing special characters (+/="qa) reflected across raw,
// URL-encoded, JSON-escaped (\/ and double-escaped), and XML entity forms yield
// zero matches across CLI EN, CLI RU, CLI --json, and MCP stdio, and that S3
// preserves the numeric HTTP status for both XML and JSON errors.
func TestReflectedAPISecrets_ComplexEncodingsAndS3AcrossFourSurfaces(t *testing.T) {
	prevRetry, prevUnit := minio.MaxRetry, minio.DefaultRetryUnit
	minio.MaxRetry, minio.DefaultRetryUnit = 1, 0
	t.Cleanup(func() { minio.MaxRetry, minio.DefaultRetryUnit = prevRetry, prevUnit })

	const (
		iamMarker    = "CPLX-IAM-90817263"
		bearerMarker = "CPLX-BRR-54637281"
		s3Marker     = "CPLX-S3K-19283746"
		jwtMarker    = "CPLXJWTMARKER7744"

		iamSecret    = iamMarker + `+/="qa`
		opaqueBearer = bearerMarker + `+/=qa`
		s3Secret     = s3Marker + `+/=qa`
		jwtBearer    = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiI" + jwtMarker + "In0.sig-99887766"
	)

	jsonSlash := func(s string) string {
		b, _ := json.Marshal(s)
		return strings.ReplaceAll(string(b[1:len(b)-1]), "/", `\/`)
	}

	opaqueMsg := fmt.Sprintf(
		"Authorization: Bearer %s CLOUDRU_SECRET=%s values %s | %s | %s | %s | %s | %s | %s | %s | %s",
		opaqueBearer, iamSecret,
		iamSecret, strings.ToLower(url.QueryEscape(iamSecret)), jsonSlash(iamSecret),
		opaqueBearer, url.PathEscape(opaqueBearer), jsonSlash(opaqueBearer),
		s3Secret, url.QueryEscape(s3Secret), jsonSlash(s3Secret),
	)
	jwtMsg := fmt.Sprintf(
		"Authorization: Bearer %s CLOUDRU_SECRET=%s values %s | %s | %s | %s | %s | %s",
		jwtBearer, iamSecret,
		iamSecret, url.QueryEscape(iamSecret), jsonSlash(iamSecret),
		jwtBearer, strings.ReplaceAll(jwtBearer, ".", "%2E"), `\u0065`+jwtBearer[1:],
	)

	jsonOpaqueBody, _ := json.Marshal(map[string]string{"message": opaqueMsg})
	jsonJWTBody, _ := json.Marshal(map[string]string{"message": jwtMsg})
	detailBody, _ := json.Marshal(map[string]any{
		"detail": []map[string]any{{
			"type":  "value_error",
			"loc":   []string{"body", "name"},
			"msg":   "invalid name: " + opaqueMsg,
			"input": map[string]string{"secret": iamSecret, "bearer": opaqueBearer},
		}},
	})
	truncatedBody := fmt.Sprintf(
		`{"detail":[{"loc":["body","name"],"type":"value_error","msg":"Authorization: Bearer %s CLOUDRU_SECRET=%s %s %s","input":"%s`,
		opaqueBearer,
		strings.ReplaceAll(iamSecret, `"`, `\"`),
		strings.ReplaceAll(jsonSlash(iamSecret), `\`, `\\`),
		strings.ReplaceAll(jsonSlash(opaqueBearer), `\`, `\\`),
		strings.ReplaceAll(iamSecret, `"`, `\"`),
	)
	s3XMLSecretBody := fmt.Sprintf(
		`<Error><Code>ServiceUnavailable</Code><Message>%s</Message></Error>`,
		strings.ReplaceAll(html.EscapeString(opaqueMsg), "&#34;", "&quot;"),
	)
	s3XMLControlBody := `<Error><Code>ServiceUnavailable</Code><Message>quota exceeded for vm</Message></Error>`

	markers := []string{iamMarker, bearerMarker, s3Marker, jwtMarker, `[REDACTED]"qa`, `[REDACTED]\"qa`}

	type surfaceCase struct {
		name           string
		tool           string
		cliArgs        []string
		isS3           bool
		matchPath      string
		status         int
		contentType    string
		body           string
		bearerToken    string
		wantExit       int
		wantDetailMeta bool
		wantKeep       string
	}

	cases := []surfaceCase{
		{
			name:        "compute json message opaque",
			tool:        "vm_list",
			cliArgs:     []string{"vm", "list"},
			matchPath:   "/api/v1/vms",
			status:      http.StatusRequestTimeout,
			contentType: "application/json",
			body:        string(jsonOpaqueBody),
			bearerToken: opaqueBearer,
			wantExit:    clerrors.ExitAPI,
		},
		{
			name:        "vpc json message jwt",
			tool:        "vpc_list",
			cliArgs:     []string{"vpc", "list"},
			matchPath:   "/v1/vpcs",
			status:      http.StatusBadRequest,
			contentType: "application/json",
			body:        string(jsonJWTBody),
			bearerToken: jwtBearer,
			wantExit:    clerrors.ExitAPI,
		},
		{
			name:           "compute 422 detail.input complex",
			tool:           "vm_list",
			cliArgs:        []string{"vm", "list"},
			matchPath:      "/api/v1/vms",
			status:         http.StatusUnprocessableEntity,
			contentType:    "application/json",
			body:           string(detailBody),
			bearerToken:    opaqueBearer,
			wantExit:       clerrors.ExitAPI,
			wantDetailMeta: true,
		},
		{
			name:           "vpc 422 truncated json complex",
			tool:           "vpc_list",
			cliArgs:        []string{"vpc", "list"},
			matchPath:      "/v1/vpcs",
			status:         http.StatusUnprocessableEntity,
			contentType:    "application/json",
			body:           truncatedBody,
			bearerToken:    opaqueBearer,
			wantExit:       clerrors.ExitAPI,
			wantDetailMeta: true,
		},
		{
			name:        "s3 xml 400 complex secrets",
			tool:        "s3_buckets",
			cliArgs:     []string{"s3", "buckets"},
			isS3:        true,
			status:      http.StatusBadRequest,
			contentType: "application/xml",
			body:        s3XMLSecretBody,
			wantExit:    clerrors.ExitAPI,
		},
		{
			name:        "s3 xml 403 complex secrets",
			tool:        "s3_buckets",
			cliArgs:     []string{"s3", "buckets"},
			isS3:        true,
			status:      http.StatusForbidden,
			contentType: "application/xml",
			body:        s3XMLSecretBody,
			wantExit:    clerrors.ExitAPI,
		},
		{
			name:        "s3 xml 408 complex secrets",
			tool:        "s3_buckets",
			cliArgs:     []string{"s3", "buckets"},
			isS3:        true,
			status:      http.StatusRequestTimeout,
			contentType: "application/xml",
			body:        s3XMLSecretBody,
			wantExit:    clerrors.ExitAPI,
		},
		{
			name:        "s3 json 422 complex secrets",
			tool:        "s3_buckets",
			cliArgs:     []string{"s3", "buckets"},
			isS3:        true,
			status:      http.StatusUnprocessableEntity,
			contentType: "application/json",
			body:        string(jsonOpaqueBody),
			wantExit:    clerrors.ExitAPI,
		},
		{
			name:        "s3 xml 503 non-secret control",
			tool:        "s3_buckets",
			cliArgs:     []string{"s3", "buckets"},
			isS3:        true,
			status:      http.StatusServiceUnavailable,
			contentType: "application/xml",
			body:        s3XMLControlBody,
			wantExit:    clerrors.ExitAPI,
			wantKeep:    "quota exceeded for vm",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			t.Setenv("CLOUDRU_KEY_ID", "00000000000000000000000000000000")
			t.Setenv("CLOUDRU_SECRET", iamSecret)
			t.Setenv("CLOUDRU_S3_ACCESS_KEY", "tenant:s3key")
			t.Setenv("CLOUDRU_S3_SECRET_KEY", s3Secret)

			statusStr := strconv.Itoa(tc.status)
			hits := 0

			if tc.isS3 {
				origExtra := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if strings.Contains(r.URL.Host, "s3.cloud.ru") && r.URL.Path == "/" {
						hits++
						return &http.Response{
							StatusCode: tc.status,
							Status:     fmt.Sprintf("%d %s", tc.status, http.StatusText(tc.status)),
							Header:     http.Header{"Content-Type": {tc.contentType}},
							Body:       io.NopCloser(strings.NewReader(tc.body)),
							Request:    r,
						}, nil
					}
					return origExtra(r)
				}
			} else {
				origExtra := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/api/v1/auth/token" {
						return httpFault(http.StatusOK, fmt.Sprintf(`{"access_token":%q,"expires_in":3600}`, tc.bearerToken))(r)
					}
					if r.URL.Path == tc.matchPath {
						hits++
						return httpFault(tc.status, tc.body)(r)
					}
					return origExtra(r)
				}

				iam := auth.NewIAMProvider(
					auth.Credentials{KeyID: "00000000000000000000000000000000", Secret: iamSecret},
					&http.Client{Transport: w.rt},
					nil,
				)
				compute := provision.NewCloudRuAdapter(&http.Client{Transport: w.rt}, "")
				compute.SetToken(tc.bearerToken)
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
			}

			srv := parityServers(t)

			checkOutput := func(surface, text string) {
				t.Helper()
				for _, bad := range markers {
					if strings.Contains(text, bad) {
						t.Errorf("%s leaked %q in:\n%s", surface, bad, text)
					}
				}
				if !strings.Contains(text, statusStr) {
					t.Errorf("%s missing HTTP status %s in:\n%s", surface, statusStr, text)
				}
				if tc.wantDetailMeta {
					for _, keep := range []string{"value_error", "name", "[REDACTED]"} {
						if !strings.Contains(text, keep) {
							t.Errorf("%s lost detail metadata %q in:\n%s", surface, keep, text)
						}
					}
				}
				if tc.wantKeep != "" && !strings.Contains(text, tc.wantKeep) {
					t.Errorf("%s lost non-secret text %q in:\n%s", surface, tc.wantKeep, text)
				}
			}

			// 1. CLI EN
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)
			codeEN, outEN, errEN := runCLI(t, "", tc.cliArgs...)
			if codeEN != tc.wantExit {
				t.Errorf("CLI EN exit = %d, want %d (stdout=%q stderr=%q)", codeEN, tc.wantExit, outEN, errEN)
			}
			checkOutput("CLI EN", outEN+errEN)

			// 2. CLI RU
			t.Setenv("EVO_LANG", i18n.RU)
			i18n.SetLang(i18n.RU)
			codeRU, outRU, errRU := runCLI(t, "", tc.cliArgs...)
			if codeRU != tc.wantExit {
				t.Errorf("CLI RU exit = %d, want %d (stdout=%q stderr=%q)", codeRU, tc.wantExit, outRU, errRU)
			}
			checkOutput("CLI RU", outRU+errRU)

			// 3. CLI --json
			t.Setenv("EVO_LANG", i18n.RU)
			i18n.SetLang(i18n.RU)
			codeJSON, outJSON, errJSON := runCLI(t, "", append(append([]string{}, tc.cliArgs...), "--json")...)
			if codeJSON != tc.wantExit {
				t.Errorf("CLI --json exit = %d, want %d (stdout=%q stderr=%q)", codeJSON, tc.wantExit, outJSON, errJSON)
			}
			checkOutput("CLI --json", outJSON+errJSON)

			// 4. MCP stdio
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)
			mcpRaw := string(stdioRaw(t, srv.stdio, tc.tool, map[string]any{}))
			checkOutput("MCP stdio", mcpRaw)

			if hits < 4 {
				t.Fatalf("fault handler hit %d times, want >= 4", hits)
			}
		})
	}
}

// TestMutatingHTTP408_UnknownOutcomeHintAcrossFourSurfaces verifies that HTTP
// 408 on mutating POST/DELETE requests (Compute, VPC, K8s) emits the localized
// unknown-outcome hint across CLI EN, CLI RU, CLI --json, and MCP stdio instead
// of claiming the request was definitively rejected.
func TestMutatingHTTP408_UnknownOutcomeHintAcrossFourSurfaces(t *testing.T) {
	cases := []struct {
		name      string
		tool      string
		cliArgs   []string
		mcpArgs   map[string]any
		method    string
		matchPath string
	}{
		{
			name:      "compute DELETE disk",
			tool:      "disk_delete",
			cliArgs:   []string{"--yes", "disk", "delete", parityVM},
			mcpArgs:   map[string]any{"disk_id": parityVM, "confirmed": true},
			method:    http.MethodDelete,
			matchPath: "/api/v1/disks/" + parityVM,
		},
		{
			name:      "vpc DELETE route",
			tool:      "vpc_route_delete",
			cliArgs:   []string{"--yes", "vpc", "route-delete", parityVM, parityVM},
			mcpArgs:   map[string]any{"vpc_id": parityVM, "route_id": parityVM, "confirmed": true},
			method:    http.MethodDelete,
			matchPath: "/v1/vpcs/" + parityVM + "/routes/static/" + parityVM,
		},
		{
			name:      "k8s POST add-addon",
			tool:      "k8s_add_addon",
			cliArgs:   []string{"--yes", "k8s", "add-addon", addonClusterID, "cert-manager"},
			mcpArgs:   map[string]any{"cluster_id": addonClusterID, "name": "cert-manager", "confirmed": true},
			method:    http.MethodPost,
			matchPath: "/v3/clusterAddons",
		},
		{
			name:    "compute POST vm create",
			tool:    "provision",
			cliArgs: []string{"--yes", "vm", "create", "timeout-vm", "--no-public-ip", "--meta", "public_key=" + vmCreateOwnerKey},
			mcpArgs: map[string]any{
				"name":           "timeout-vm",
				"no_public_ip":   true,
				"image_metadata": map[string]any{"public_key": vmCreateOwnerKey},
				"confirmed":      true,
			},
			method:    http.MethodPost,
			matchPath: "/api/v1.1/vms",
		},
	}

	const (
		enHintSub  = "outcome is unknown"
		ruHintSub  = "исход операции неизвестен"
		timeoutMsg = `{"message":"gateway slow"}`
	)
	enForbids := []string{"Cloud.ru rejected the request", "refused", "отклонил запрос", "Отказ"}
	ruForbids := []string{"Cloud.ru отклонил запрос", "отклонил запрос", "Отказ", "refused"}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)

			origExtra := w.rt.extra
			hits := 0
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.Method == tc.method && r.URL.Path == tc.matchPath {
					hits++
					return httpFault(http.StatusRequestTimeout, timeoutMsg)(r)
				}
				return origExtra(r)
			}

			srv := parityServers(t)

			findLineWithPrefix := func(text, prefix string) string {
				for _, line := range strings.Split(text, "\n") {
					if strings.HasPrefix(line, prefix) {
						return line
					}
				}
				return ""
			}

			// 1. CLI EN
			forgetRun(w)
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)
			codeEN, outEN, errEN := runCLI(t, "", tc.cliArgs...)
			if codeEN != clerrors.ExitAPI {
				t.Errorf("CLI EN exit = %d, want %d (stdout=%q stderr=%q)", codeEN, clerrors.ExitAPI, outEN, errEN)
			}
			errLineEN := findLineWithPrefix(errEN, "Error: ")
			if errLineEN == "" || !strings.Contains(strings.ToLower(errLineEN), "timed out") || !strings.Contains(errLineEN, "408") {
				t.Errorf("CLI EN error line must mention timed out and 408: %q (full stderr=%q)", errLineEN, errEN)
			}
			if !strings.Contains(outEN+errEN, enHintSub) {
				t.Errorf("CLI EN missing 408 unknown-outcome hint %q in:\n%s", enHintSub, outEN+errEN)
			}
			for _, bad := range enForbids {
				if strings.Contains(outEN+errEN, bad) {
					t.Errorf("CLI EN must not contain %q on HTTP 408:\n%s", bad, outEN+errEN)
				}
			}

			// 2. CLI RU
			forgetRun(w)
			t.Setenv("EVO_LANG", i18n.RU)
			i18n.SetLang(i18n.RU)
			codeRU, outRU, errRU := runCLI(t, "", tc.cliArgs...)
			if codeRU != clerrors.ExitAPI {
				t.Errorf("CLI RU exit = %d, want %d (stdout=%q stderr=%q)", codeRU, clerrors.ExitAPI, outRU, errRU)
			}
			errLineRU := findLineWithPrefix(errRU, "Ошибка: ")
			if errLineRU == "" || !strings.Contains(strings.ToLower(errLineRU), "таймаут") || !strings.Contains(errLineRU, "408") {
				t.Errorf("CLI RU error line must mention таймаут and 408: %q (full stderr=%q)", errLineRU, errRU)
			}
			if !strings.Contains(outRU+errRU, ruHintSub) {
				t.Errorf("CLI RU missing 408 unknown-outcome hint %q in:\n%s", ruHintSub, outRU+errRU)
			}
			for _, bad := range ruForbids {
				if strings.Contains(outRU+errRU, bad) {
					t.Errorf("CLI RU must not contain %q on HTTP 408:\n%s", bad, outRU+errRU)
				}
			}

			// 3. CLI --json (mutating --yes emits a confirmed NDJSON line before the error line)
			forgetRun(w)
			t.Setenv("EVO_LANG", i18n.RU)
			i18n.SetLang(i18n.RU)
			codeJSON, outJSON, errJSON := runCLI(t, "", append(append([]string{}, tc.cliArgs...), "--json")...)
			if codeJSON != clerrors.ExitAPI {
				t.Errorf("CLI --json exit = %d, want %d (stdout=%q stderr=%q)", codeJSON, clerrors.ExitAPI, outJSON, errJSON)
			}
			var errLine string
			for _, line := range strings.Split(strings.TrimSpace(errJSON), "\n") {
				if strings.TrimSpace(line) != "" {
					errLine = line
				}
			}
			var cliJSON map[string]any
			if err := json.Unmarshal([]byte(errLine), &cliJSON); err != nil {
				t.Fatalf("CLI --json stderr not JSON: %v (stdout=%q stderr=%q)", err, outJSON, errJSON)
			}
			errObj, _ := cliJSON["error"].(map[string]any)
			msgJSON, _ := errObj["message"].(string)
			hintJSON, _ := errObj["hint"].(string)
			if !strings.Contains(strings.ToLower(msgJSON), "timed out") || !strings.Contains(msgJSON, "408") {
				t.Errorf("CLI --json error.message must mention timed out and 408: %q", msgJSON)
			}
			if !strings.Contains(hintJSON, enHintSub) {
				t.Errorf("CLI --json error.hint = %q, want substring %q (%q)", hintJSON, enHintSub, errJSON)
			}
			for _, bad := range enForbids {
				if strings.Contains(msgJSON+"\n"+hintJSON, bad) {
					t.Errorf("CLI --json must not contain %q on HTTP 408: msg=%q hint=%q", bad, msgJSON, hintJSON)
				}
			}

			// 4. MCP stdio
			forgetRun(w)
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)
			stdio := stdioRaw
			if tc.tool == "provision" {
				stdio = approvedStdioRaw
			}
			mcpRaw := string(stdio(t, srv.stdio, tc.tool, tc.mcpArgs))
			var mcpEnv struct {
				Result struct {
					IsError bool `json:"isError"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"result"`
			}
			if err := json.Unmarshal([]byte(mcpRaw), &mcpEnv); err != nil {
				t.Fatalf("MCP response not JSON: %v (%q)", err, mcpRaw)
			}
			if !mcpEnv.Result.IsError || len(mcpEnv.Result.Content) == 0 {
				t.Fatalf("expected MCP error content, got %q", mcpRaw)
			}
			var mcpPayload map[string]any
			if err := json.Unmarshal([]byte(mcpEnv.Result.Content[0].Text), &mcpPayload); err != nil {
				t.Fatalf("MCP content not JSON: %v (%q)", err, mcpEnv.Result.Content[0].Text)
			}
			mcpErr, _ := mcpPayload["error"].(string)
			mcpHint, _ := mcpPayload["hint"].(string)
			if !strings.Contains(strings.ToLower(mcpErr), "timed out") || !strings.Contains(mcpErr, "408") {
				t.Errorf("MCP error must mention timed out and 408: %q", mcpErr)
			}
			if !strings.Contains(mcpHint, enHintSub) {
				t.Errorf("MCP hint = %q, want substring %q (%q)", mcpHint, enHintSub, mcpEnv.Result.Content[0].Text)
			}
			for _, bad := range enForbids {
				if strings.Contains(mcpErr+"\n"+mcpHint, bad) {
					t.Errorf("MCP must not contain %q on HTTP 408: err=%q hint=%q", bad, mcpErr, mcpHint)
				}
			}

			if hits < 4 {
				t.Fatalf("408 fault handler hit %d times, want >= 4", hits)
			}
		})
	}
}

// TestDuplicateJSONKeyAndNestedDetailInput_InertMarkerAcrossSurfaces verifies
// end-to-end that an inert marker (never registered in the secret registry)
// placed inside a duplicate JSON key or nested JSON detail[].input is absent
// across CLI EN, CLI RU, CLI --json, and MCP stdio.
func TestDuplicateJSONKeyAndNestedDetailInput_InertMarkerAcrossSurfaces(t *testing.T) {
	const (
		dupMarker    = "INERT-SURFACE-DUP-774411"
		nestedMarker = "INERT-SURFACE-NESTED-885522"
		wantAmbigEN  = "[response body omitted: ambiguous JSON]"
		wantAmbigRU  = "[тело ответа опущено: неоднозначный JSON]"
	)

	nestedInner := fmt.Sprintf(`{"detail":[{"type":"value_error","loc":["body","field"],"msg":"bad nested","input":%q}]}`, nestedMarker)
	nestedOuter, _ := json.Marshal(map[string]string{"message": nestedInner})

	cases := []struct {
		name      string
		body      string
		forbidden []string
		wantEN    string
		wantRU    string
		wantCode  int
	}{
		{
			name:      "duplicate JSON key marker first",
			body:      fmt.Sprintf(`{"message":%q,"message":"ok"}`, dupMarker),
			forbidden: []string{dupMarker, "vpc API 422: ok"},
			wantEN:    wantAmbigEN,
			wantRU:    wantAmbigRU,
			wantCode:  clerrors.ExitAPI,
		},
		{
			name:      "duplicate JSON key marker second",
			body:      fmt.Sprintf(`{"message":"ok","message":%q}`, dupMarker),
			forbidden: []string{dupMarker, "vpc API 422: ok"},
			wantEN:    wantAmbigEN,
			wantRU:    wantAmbigRU,
			wantCode:  clerrors.ExitAPI,
		},
		{
			name:      "nested JSON detail.input",
			body:      string(nestedOuter),
			forbidden: []string{nestedMarker},
			wantEN:    "[REDACTED]",
			wantRU:    "[REDACTED]",
			wantCode:  clerrors.ExitAPI,
		},
		{
			name:      "unambiguous control",
			body:      `{"message":"subnet not found"}`,
			forbidden: []string{wantAmbigEN, wantAmbigRU},
			wantEN:    "subnet not found",
			wantRU:    "subnet not found",
			wantCode:  clerrors.ExitNotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			if err := os.MkdirAll(config.Dir(), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(config.Dir(), 0o700); err != nil {
				t.Fatal(err)
			}
			origExtra := w.rt.extra
			hits := 0
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1/vpcs" {
					hits++
					return httpFault(http.StatusUnprocessableEntity, tc.body)(r)
				}
				return origExtra(r)
			}

			srv := parityServers(t)

			// 1. CLI EN
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)
			codeEN, outEN, errEN := runCLI(t, "", "vpc", "list")
			if codeEN != tc.wantCode {
				t.Errorf("CLI EN exit = %d, want %d", codeEN, tc.wantCode)
			}
			for _, bad := range tc.forbidden {
				if strings.Contains(outEN+errEN, bad) {
					t.Fatalf("CLI EN leaked forbidden %q in:\n%s", bad, outEN+errEN)
				}
			}
			if !strings.Contains(outEN+errEN, tc.wantEN) {
				t.Errorf("CLI EN missing %q in:\n%s", tc.wantEN, outEN+errEN)
			}

			// 2. CLI RU
			t.Setenv("EVO_LANG", i18n.RU)
			i18n.SetLang(i18n.RU)
			codeRU, outRU, errRU := runCLI(t, "", "vpc", "list")
			if codeRU != tc.wantCode {
				t.Errorf("CLI RU exit = %d, want %d", codeRU, tc.wantCode)
			}
			for _, bad := range tc.forbidden {
				if strings.Contains(outRU+errRU, bad) {
					t.Fatalf("CLI RU leaked forbidden %q in:\n%s", bad, outRU+errRU)
				}
			}
			if !strings.Contains(outRU+errRU, tc.wantRU) {
				t.Errorf("CLI RU missing %q in:\n%s", tc.wantRU, outRU+errRU)
			}

			// 3. CLI --json
			t.Setenv("EVO_LANG", i18n.RU)
			i18n.SetLang(i18n.RU)
			codeJSON, outJSON, errJSON := runCLI(t, "", "vpc", "list", "--json")
			if codeJSON != tc.wantCode {
				t.Errorf("CLI --json exit = %d, want %d", codeJSON, tc.wantCode)
			}
			for _, bad := range tc.forbidden {
				if strings.Contains(outJSON+errJSON, bad) {
					t.Fatalf("CLI --json leaked forbidden %q in:\n%s", bad, outJSON+errJSON)
				}
			}
			if !strings.Contains(outJSON+errJSON, tc.wantEN) {
				t.Errorf("CLI --json missing %q in:\n%s", tc.wantEN, outJSON+errJSON)
			}

			// 4. MCP stdio
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)
			mcpRaw := string(stdioRaw(t, srv.stdio, "vpc_list", map[string]any{}))
			for _, bad := range tc.forbidden {
				if strings.Contains(mcpRaw, bad) {
					t.Fatalf("MCP leaked forbidden %q in:\n%s", bad, mcpRaw)
				}
			}
			if !strings.Contains(mcpRaw, tc.wantEN) {
				t.Errorf("MCP missing %q in:\n%s", tc.wantEN, mcpRaw)
			}

			if hits < 4 {
				t.Fatalf("fault handler hit %d times, want >= 4", hits)
			}
		})
	}
}

type cfgRTFunc func(*http.Request) (*http.Response, error)

func (f cfgRTFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestConfigureListProjects_AmbiguousJSONAndActiveTokenSurvival(t *testing.T) {
	oldLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(oldLang) })
	i18n.SetLang(i18n.EN)

	const (
		inertMarker = "INERT-CFG-DUP-MARKER-7744"
		wantAmbig   = "[response body omitted: ambiguous JSON]"
	)

	cases := []struct {
		name      string
		body      string
		token     string
		wantSub   string
		forbidSub []string
	}{
		{
			name:      "duplicate_key_marker_first",
			body:      fmt.Sprintf(`{"message":%q,"message":"ok"}`, inertMarker),
			token:     "cfg-test-cred-123456",
			wantSub:   wantAmbig,
			forbidSub: []string{inertMarker, "status 422: ok"},
		},
		{
			name:      "duplicate_key_marker_second",
			body:      fmt.Sprintf(`{"message":"ok","message":%q}`, inertMarker),
			token:     "cfg-test-cred-123456",
			wantSub:   wantAmbig,
			forbidSub: []string{inertMarker, "status 422: ok"},
		},
		{
			name:      "unambiguous_control",
			body:      `{"message":"subnet not found"}`,
			token:     "cfg-test-cred-123456",
			wantSub:   "subnet not found",
			forbidSub: []string{wantAmbig},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oldURL := orgProjectsURL
			oldClient := orgClient
			t.Cleanup(func() {
				orgProjectsURL = oldURL
				orgClient = oldClient
			})

			orgProjectsURL = "https://org.example.invalid/v3/projects"
			orgClient = &http.Client{
				Transport: cfgRTFunc(func(r *http.Request) (*http.Response, error) {
					return httpFault(http.StatusUnprocessableEntity, tc.body)(r)
				}),
			}

			_, _, err := listProjectsPage(t.Context(), tc.token, "")
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			got := err.Error()
			if !strings.Contains(got, "422") {
				t.Errorf("lost HTTP status 422 in %q", got)
			}
			if !strings.Contains(got, tc.wantSub) {
				t.Errorf("got %q, want substring %q", got, tc.wantSub)
			}
			for _, bad := range tc.forbidSub {
				if strings.Contains(got, bad) {
					t.Errorf("got %q, must not contain %q", got, bad)
				}
			}
		})
	}
}

// TestResponseRequestID_MaskingAcrossServicesAndSurfaces verifies that secrets
// (and their prefixes) reflected in incoming X-Request-Id response headers
// (alongside body reflections) are never leaked across Compute, VPC, DNS, IAM,
// and S3 on CLI text (EN/RU), CLI --json (EN/RU), and MCP (EN/RU), while an
// ordinary UUID in X-Request-Id is preserved.
func TestResponseRequestID_MaskingAcrossServicesAndSurfaces(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })
	prevRetry, prevUnit := minio.MaxRetry, minio.DefaultRetryUnit
	minio.MaxRetry, minio.DefaultRetryUnit = 1, 0
	t.Cleanup(func() { minio.MaxRetry, minio.DefaultRetryUnit = prevRetry, prevUnit })

	const (
		iamSecret = "qa-dummy-sec-OnlyIAM"
		s3Secret  = "qa-dummy-sec-OnlyS3"
		secPrefix = "qa-dummy-sec"
		validUUID = "4f1d2c3b-0000-4000-8000-00000000c0de"
	)

	type svcCase struct {
		name        string
		tool        string
		cliArgs     []string
		isS3        bool
		matchPath   string
		status      int
		contentType string
		secretBody  string
		controlBody string
		secretHdr   string
	}

	services := []svcCase{
		{
			name:        "compute",
			tool:        "vm_list",
			cliArgs:     []string{"vm", "list"},
			matchPath:   "/api/v1/vms",
			status:      http.StatusForbidden,
			contentType: "application/json",
			secretBody:  fmt.Sprintf(`{"message":"denied %s"}`, iamSecret),
			controlBody: `{"message":"denied control"}`,
			secretHdr:   iamSecret,
		},
		{
			name:        "vpc",
			tool:        "vpc_list",
			cliArgs:     []string{"vpc", "list"},
			matchPath:   "/v1/vpcs",
			status:      http.StatusForbidden,
			contentType: "application/json",
			secretBody:  fmt.Sprintf(`{"message":"denied %s"}`, iamSecret),
			controlBody: `{"message":"denied control"}`,
			secretHdr:   iamSecret,
		},
		{
			name:        "dns",
			tool:        "dns_zones",
			cliArgs:     []string{"dns", "zones"},
			matchPath:   "/v1/publicZones",
			status:      http.StatusForbidden,
			contentType: "application/json",
			secretBody:  fmt.Sprintf(`{"message":"denied %s"}`, iamSecret),
			controlBody: `{"message":"denied control"}`,
			secretHdr:   iamSecret,
		},
		{
			name:        "iam",
			tool:        "iam_service_accounts",
			cliArgs:     []string{"iam", "service-accounts"},
			matchPath:   "/api/v2/serviceAccounts",
			status:      http.StatusForbidden,
			contentType: "application/json",
			secretBody:  fmt.Sprintf(`{"message":"denied %s"}`, iamSecret),
			controlBody: `{"message":"denied control"}`,
			secretHdr:   iamSecret,
		},
		{
			name:        "s3_full_secret",
			tool:        "s3_buckets",
			cliArgs:     []string{"s3", "buckets"},
			isS3:        true,
			status:      http.StatusForbidden,
			contentType: "application/xml",
			secretBody:  fmt.Sprintf(`<Error><Code>AccessDenied</Code><Message>%s</Message></Error>`, s3Secret),
			controlBody: `<Error><Code>AccessDenied</Code><Message>denied control</Message></Error>`,
			secretHdr:   s3Secret,
		},
		{
			name:        "s3_prefix_header",
			tool:        "s3_buckets",
			cliArgs:     []string{"s3", "buckets"},
			isS3:        true,
			status:      http.StatusForbidden,
			contentType: "application/xml",
			secretBody:  fmt.Sprintf(`<Error><Code>AccessDenied</Code><Message>%s</Message></Error>`, s3Secret),
			controlBody: `<Error><Code>AccessDenied</Code><Message>denied control</Message></Error>`,
			secretHdr:   secPrefix + "-hdr-403",
		},
	}

	for _, tc := range services {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			t.Setenv("CLOUDRU_SECRET", iamSecret)
			t.Setenv("CLOUDRU_S3_ACCESS_KEY", "tenant:key")
			t.Setenv("CLOUDRU_S3_SECRET_KEY", s3Secret)
			t.Setenv("CLOUDRU_S3_ENDPOINT", "https://s3.cloud.ru")

			origExtra := w.rt.extra
			respReqID := tc.secretHdr
			respBody := tc.secretBody

			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				matched := (!tc.isS3 && r.URL.Path == tc.matchPath) || (tc.isS3 && strings.Contains(r.URL.Host, "s3.cloud.ru"))
				if matched {
					h := http.Header{"Content-Type": {tc.contentType}}
					h.Set(httpretry.RequestIDHeader, respReqID)
					if tc.isS3 {
						h.Set("X-Amz-Request-Id", respReqID)
						h.Set("X-Amz-Id-2", respReqID)
					}
					return &http.Response{
						StatusCode: tc.status,
						Header:     h,
						Body:       io.NopCloser(strings.NewReader(respBody)),
						Request:    r,
					}, nil
				}
				return origExtra(r)
			}

			if tc.name == "compute" {
				compute := provision.NewCloudRuAdapter(&http.Client{Transport: httpretry.UserAgent(w.rt)}, "")
				compute.SetToken("compute-reqid-test-token")
				compute.Backoff = time.Millisecond
				prevEngine := toolEngine
				toolEngine = func(o map[string]any) (*engine.Engine, error) {
					e, err := prevEngine(o)
					if err != nil {
						return nil, err
					}
					e.Cloud = compute
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prevEngine })
			}

			srv := parityServers(t)

			checkAll6 := func(mode string, forbid []string, wantSub string) {
				t.Helper()
				for _, lang := range []string{i18n.EN, i18n.RU} {
					t.Setenv("EVO_LANG", lang)
					i18n.SetLang(lang)

					// CLI text
					_, outText, errText := runCLI(t, "", tc.cliArgs...)
					combinedText := outText + "\n" + errText
					for _, bad := range forbid {
						if strings.Contains(combinedText, bad) {
							t.Fatalf("%s CLI text (%s) leaked %q in:\n%s", mode, lang, bad, combinedText)
						}
					}
					if wantSub != "" && !strings.Contains(combinedText, wantSub) {
						t.Errorf("%s CLI text (%s) missing %q in:\n%s", mode, lang, wantSub, combinedText)
					}

					// CLI --json
					_, outJSON, errJSON := runCLI(t, "", append(append([]string{}, tc.cliArgs...), "--json")...)
					combinedJSON := outJSON + "\n" + errJSON
					for _, bad := range forbid {
						if strings.Contains(combinedJSON, bad) {
							t.Fatalf("%s CLI --json (%s) leaked %q in:\n%s", mode, lang, bad, combinedJSON)
						}
					}
					if wantSub != "" && !strings.Contains(combinedJSON, wantSub) {
						t.Errorf("%s CLI --json (%s) missing %q in:\n%s", mode, lang, wantSub, combinedJSON)
					}

					// MCP stdio
					mcpRaw := string(stdioRaw(t, srv.stdio, tc.tool, map[string]any{}))
					for _, bad := range forbid {
						if strings.Contains(mcpRaw, bad) {
							t.Fatalf("%s MCP (%s) leaked %q in:\n%s", mode, lang, bad, mcpRaw)
						}
					}
					if wantSub != "" && !strings.Contains(mcpRaw, wantSub) {
						t.Errorf("%s MCP (%s) missing %q in:\n%s", mode, lang, wantSub, mcpRaw)
					}
				}
			}

			// 1. Secret in both body and X-Request-Id: 0 leaks across all 6 surfaces.
			checkAll6("secret", []string{iamSecret, s3Secret, secPrefix, tc.secretHdr}, "[REDACTED]")

			// 2. Control with ordinary UUID in X-Request-Id: UUID is preserved.
			respReqID = validUUID
			respBody = tc.controlBody
			checkAll6("control", []string{iamSecret, s3Secret}, validUUID)
		})
	}
}

type passwordImageCloud struct{ provision.CloudAPI }

func (c passwordImageCloud) GetImage(ctx context.Context, id string) (*provision.ImageDetail, error) {
	img, err := c.CloudAPI.GetImage(ctx, id)
	if err != nil {
		return nil, err
	}
	cp := *img
	cp.MetadataFields = []provision.ImageMetadataField{
		{Name: "name", FieldType: "linux_login", DefaultValue: "user1", MandatoryGroup: "name"},
		{Name: "public_key", FieldType: "public_key", MandatoryGroup: "authentication"},
		{Name: "linux_password", FieldType: "linux_password", MandatoryGroup: "authentication", Sensitive: true},
	}
	return &cp, nil
}

// TestVMCreate_HTTP408_GeneratedPasswordUnknownOutcome verifies that POST
// /api/v1.1/vms returning HTTP 408 preserves explicit timeout and 408 in
// message AND full unknown-outcome + Cloud.ru VM list guidance in hint
// independently across EN/RU CLI text, CLI --json, and MCP — both when a
// generated password file is created (access.fileID != "") and when caller
// supplies secret metadata. On Windows, where local VM password access files
// are refused by design, generated_password_access_file verifies the
// documented CONFIG_INVALID refusal before any VM create request while
// caller_secret_password_metadata exercises the full HTTP 408 path on all OSes.
func TestVMCreate_HTTP408_GeneratedPasswordUnknownOutcome(t *testing.T) {
	cases := []struct {
		name            string
		needsAccessFile bool
		cliArgs         []string
		mcpArgs         map[string]any
	}{
		{
			name:            "generated_password_access_file",
			needsAccessFile: true,
			cliArgs:         []string{"--yes", "vm", "create", "timeout-vm-gen", "--no-public-ip"},
			mcpArgs: map[string]any{
				"name":         "timeout-vm-gen",
				"no_public_ip": true,
				"confirmed":    true,
			},
		},
		{
			name:    "caller_secret_password_metadata",
			cliArgs: []string{"--yes", "vm", "create", "timeout-vm-meta", "--no-public-ip", "--meta", "linux_password=caller-secret-pw-9988"},
			mcpArgs: map[string]any{
				"name":           "timeout-vm-meta",
				"no_public_ip":   true,
				"image_metadata": map[string]any{"linux_password": "caller-secret-pw-9988"},
				"confirmed":      true,
			},
		},
	}

	forbids := []string{"Cloud.ru rejected the request", "refused", "отклонил запрос", "Отказ", "caller-secret-pw-9988"}

	findLineWithPrefix := func(text, prefix string) string {
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(line, prefix) {
				return line
			}
		}
		return ""
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			if err := os.MkdirAll(config.Dir(), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(config.Dir(), 0o700); err != nil {
				t.Fatal(err)
			}
			origExtra := w.rt.extra
			hits := 0
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms" {
					hits++
					return httpFault(http.StatusRequestTimeout, `{"message":"gateway timeout"}`)(r)
				}
				return origExtra(r)
			}

			prevEngine := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prevEngine(o)
				if err != nil {
					return nil, err
				}
				e.Cloud = passwordImageCloud{CloudAPI: e.Cloud}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			srv := parityServers(t)

			if runtime.GOOS == "windows" && tc.needsAccessFile {
				// On Windows, config.CheckVMAccess refuses local password files
				// with CONFIG_INVALID (exit 2) before issuing POST /api/v1.1/vms.
				// Verify that documented refusal consistently across all surfaces.
				// 1. CLI text EN
				forgetRun(w)
				t.Setenv("EVO_LANG", i18n.EN)
				i18n.SetLang(i18n.EN)
				codeEN, _, errEN := runCLI(t, "", tc.cliArgs...)
				if codeEN != clerrors.ExitAuth {
					t.Errorf("CLI EN exit = %d, want %d (stderr=%q)", codeEN, clerrors.ExitAuth, errEN)
				}
				errLineEN := findLineWithPrefix(errEN, "Error: ")
				if !strings.Contains(errLineEN, "cannot securely store the VM password") {
					t.Errorf("CLI EN error line = %q, want password storage refusal (stderr=%q)", errLineEN, errEN)
				}
				restEN := strings.Replace(errEN, errLineEN, "", 1)
				for _, sub := range []string{"public SSH key", "Unix"} {
					if !strings.Contains(restEN, sub) {
						t.Errorf("CLI EN hint missing %q in %q", sub, restEN)
					}
				}

				// 2. CLI text RU
				forgetRun(w)
				t.Setenv("EVO_LANG", i18n.RU)
				i18n.SetLang(i18n.RU)
				codeRU, _, errRU := runCLI(t, "", tc.cliArgs...)
				if codeRU != clerrors.ExitAuth {
					t.Errorf("CLI RU exit = %d, want %d (stderr=%q)", codeRU, clerrors.ExitAuth, errRU)
				}
				errLineRU := findLineWithPrefix(errRU, "Ошибка: ")
				if !strings.Contains(errLineRU, "не удаётся безопасно сохранить пароль ВМ") {
					t.Errorf("CLI RU error line = %q, want RU password storage refusal (stderr=%q)", errLineRU, errRU)
				}
				restRU := strings.Replace(errRU, errLineRU, "", 1)
				for _, sub := range []string{"SSH-ключ", "Unix"} {
					if !strings.Contains(restRU, sub) {
						t.Errorf("CLI RU hint missing %q in %q", sub, restRU)
					}
				}

				// 3. CLI --json (EN and RU both keep English JSON fields)
				for _, lang := range []string{i18n.EN, i18n.RU} {
					forgetRun(w)
					t.Setenv("EVO_LANG", lang)
					i18n.SetLang(lang)
					codeJSON, _, errJSON := runCLI(t, "", append(append([]string{}, tc.cliArgs...), "--json")...)
					if codeJSON != clerrors.ExitAuth {
						t.Errorf("CLI --json (%s) exit = %d, want %d (stderr=%q)", lang, codeJSON, clerrors.ExitAuth, errJSON)
					}
					var lastLine string
					for _, l := range strings.Split(strings.TrimSpace(errJSON), "\n") {
						if strings.TrimSpace(l) != "" {
							lastLine = l
						}
					}
					var cliJSON map[string]any
					if err := json.Unmarshal([]byte(lastLine), &cliJSON); err != nil {
						t.Fatalf("CLI --json (%s) invalid JSON: %v (%q)", lang, err, errJSON)
					}
					errObj, _ := cliJSON["error"].(map[string]any)
					if gotCode, _ := errObj["code"].(float64); int(gotCode) != clerrors.ExitAuth {
						t.Errorf("CLI --json (%s) error.code = %v, want %d", lang, errObj["code"], clerrors.ExitAuth)
					}
					if errObj["reason"] != clerrors.CodeConfigInvalid {
						t.Errorf("CLI --json (%s) error.reason = %v, want %s", lang, errObj["reason"], clerrors.CodeConfigInvalid)
					}
					msgJSON, _ := errObj["message"].(string)
					hintJSON, _ := errObj["hint"].(string)
					if !strings.Contains(msgJSON, "cannot securely store the VM password") {
						t.Errorf("CLI --json (%s) message = %q, want password storage refusal", lang, msgJSON)
					}
					for _, sub := range []string{"public SSH key", "Unix"} {
						if !strings.Contains(hintJSON, sub) {
							t.Errorf("CLI --json (%s) hint missing %q: %q", lang, sub, hintJSON)
						}
					}
				}

				// 4. MCP stdio (English regardless of EVO_LANG)
				for _, envLang := range []string{i18n.EN, i18n.RU} {
					forgetRun(w)
					t.Setenv("EVO_LANG", envLang)
					i18n.SetLang(i18n.EN)
					mcpRaw := string(stdioRaw(t, srv.stdio, "provision", tc.mcpArgs))
					var mcpEnv struct {
						Result struct {
							IsError bool `json:"isError"`
							Content []struct {
								Text string `json:"text"`
							} `json:"content"`
						} `json:"result"`
					}
					if err := json.Unmarshal([]byte(mcpRaw), &mcpEnv); err != nil {
						t.Fatalf("MCP (%s) invalid JSON: %v (%q)", envLang, err, mcpRaw)
					}
					if !mcpEnv.Result.IsError || len(mcpEnv.Result.Content) == 0 {
						t.Fatalf("MCP (%s) expected error content, got %q", envLang, mcpRaw)
					}
					var mcpPayload map[string]any
					if err := json.Unmarshal([]byte(mcpEnv.Result.Content[0].Text), &mcpPayload); err != nil {
						t.Fatalf("MCP (%s) content not JSON: %v", envLang, err)
					}
					if mcpPayload["reason"] != clerrors.CodeConfigInvalid {
						t.Errorf("MCP (%s) reason = %v, want %s", envLang, mcpPayload["reason"], clerrors.CodeConfigInvalid)
					}
					mcpErr, _ := mcpPayload["error"].(string)
					mcpHint, _ := mcpPayload["hint"].(string)
					if !strings.Contains(mcpErr, "cannot securely store the VM password") {
						t.Errorf("MCP (%s) error = %q, want password storage refusal", envLang, mcpErr)
					}
					for _, sub := range []string{"public SSH key", "Unix"} {
						if !strings.Contains(mcpHint, sub) {
							t.Errorf("MCP (%s) hint missing %q: %q", envLang, sub, mcpHint)
						}
					}
				}

				if hits != 0 {
					t.Fatalf("POST /api/v1.1/vms hit %d times on Windows password-file refusal, want 0", hits)
				}
				return
			}

			// 1. CLI text EN
			forgetRun(w)
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)
			codeEN, outEN, errEN := runCLI(t, "", tc.cliArgs...)
			if codeEN != clerrors.ExitAPI {
				t.Errorf("CLI EN exit = %d, want %d (stderr=%q)", codeEN, clerrors.ExitAPI, errEN)
			}
			errLineEN := findLineWithPrefix(errEN, "Error: ")
			if errLineEN == "" || !strings.Contains(strings.ToLower(errLineEN), "timed out") || !strings.Contains(errLineEN, "408") {
				t.Errorf("CLI EN error line missing timed out / 408: %q (stderr=%q)", errLineEN, errEN)
			}
			restEN := strings.Replace(errEN, errLineEN, "", 1)
			for _, sub := range []string{"outcome is unknown", "VM list", "Cloud.ru", "before retrying"} {
				if !strings.Contains(restEN, sub) {
					t.Errorf("CLI EN hint missing %q in %q", sub, restEN)
				}
			}
			for _, bad := range forbids {
				if strings.Contains(outEN+errEN, bad) {
					t.Errorf("CLI EN contains forbidden %q in %q", bad, outEN+errEN)
				}
			}

			// 2. CLI text RU
			forgetRun(w)
			t.Setenv("EVO_LANG", i18n.RU)
			i18n.SetLang(i18n.RU)
			codeRU, outRU, errRU := runCLI(t, "", tc.cliArgs...)
			if codeRU != clerrors.ExitAPI {
				t.Errorf("CLI RU exit = %d, want %d (stderr=%q)", codeRU, clerrors.ExitAPI, errRU)
			}
			errLineRU := findLineWithPrefix(errRU, "Ошибка: ")
			if errLineRU == "" || !strings.Contains(strings.ToLower(errLineRU), "таймаут") || !strings.Contains(errLineRU, "408") {
				t.Errorf("CLI RU error line missing таймаут / 408: %q (stderr=%q)", errLineRU, errRU)
			}
			restRU := strings.Replace(errRU, errLineRU, "", 1)
			for _, sub := range []string{"исход операции неизвестен", "список ВМ", "Cloud.ru"} {
				if !strings.Contains(restRU, sub) {
					t.Errorf("CLI RU hint missing %q in %q", sub, restRU)
				}
			}
			for _, bad := range forbids {
				if strings.Contains(outRU+errRU, bad) {
					t.Errorf("CLI RU contains forbidden %q in %q", bad, outRU+errRU)
				}
			}

			// 3. CLI --json (EN and RU both keep English JSON fields)
			for _, lang := range []string{i18n.EN, i18n.RU} {
				forgetRun(w)
				t.Setenv("EVO_LANG", lang)
				i18n.SetLang(lang)
				codeJSON, outJSON, errJSON := runCLI(t, "", append(append([]string{}, tc.cliArgs...), "--json")...)
				if codeJSON != clerrors.ExitAPI {
					t.Errorf("CLI --json (%s) exit = %d, want %d", lang, codeJSON, clerrors.ExitAPI)
				}
				var lastLine string
				for _, l := range strings.Split(strings.TrimSpace(errJSON), "\n") {
					if strings.TrimSpace(l) != "" {
						lastLine = l
					}
				}
				var cliJSON map[string]any
				if err := json.Unmarshal([]byte(lastLine), &cliJSON); err != nil {
					t.Fatalf("CLI --json (%s) invalid JSON: %v (%q)", lang, err, errJSON)
				}
				errObj, _ := cliJSON["error"].(map[string]any)
				msgJSON, _ := errObj["message"].(string)
				hintJSON, _ := errObj["hint"].(string)
				if !strings.Contains(strings.ToLower(msgJSON), "timed out") || !strings.Contains(msgJSON, "408") {
					t.Errorf("CLI --json (%s) message missing timed out / 408: %q", lang, msgJSON)
				}
				for _, sub := range []string{"outcome is unknown", "VM list", "Cloud.ru", "before retrying"} {
					if !strings.Contains(hintJSON, sub) {
						t.Errorf("CLI --json (%s) hint missing %q: %q", lang, sub, hintJSON)
					}
				}
				for _, bad := range forbids {
					if strings.Contains(outJSON+errJSON, bad) {
						t.Errorf("CLI --json (%s) contains forbidden %q", lang, bad)
					}
				}
			}

			// 4. MCP stdio (MCP keeps English responses regardless of EVO_LANG)
			for _, envLang := range []string{i18n.EN, i18n.RU} {
				forgetRun(w)
				t.Setenv("EVO_LANG", envLang)
				i18n.SetLang(i18n.EN)
				mcpRaw := string(approvedStdioRaw(t, srv.stdio, "provision", tc.mcpArgs))
				var mcpEnv struct {
					Result struct {
						IsError bool `json:"isError"`
						Content []struct {
							Text string `json:"text"`
						} `json:"content"`
					} `json:"result"`
				}
				if err := json.Unmarshal([]byte(mcpRaw), &mcpEnv); err != nil {
					t.Fatalf("MCP (%s) invalid JSON: %v (%q)", envLang, err, mcpRaw)
				}
				if !mcpEnv.Result.IsError || len(mcpEnv.Result.Content) == 0 {
					t.Fatalf("MCP (%s) expected error content, got %q", envLang, mcpRaw)
				}
				var mcpPayload map[string]any
				if err := json.Unmarshal([]byte(mcpEnv.Result.Content[0].Text), &mcpPayload); err != nil {
					t.Fatalf("MCP (%s) content not JSON: %v", envLang, err)
				}
				mcpErr, _ := mcpPayload["error"].(string)
				mcpHint, _ := mcpPayload["hint"].(string)
				if !strings.Contains(strings.ToLower(mcpErr), "timed out") || !strings.Contains(mcpErr, "408") {
					t.Errorf("MCP (%s) error missing timed out / 408: %q", envLang, mcpErr)
				}
				for _, sub := range []string{"outcome is unknown", "VM list", "Cloud.ru", "before retrying"} {
					if !strings.Contains(mcpHint, sub) {
						t.Errorf("MCP (%s) hint missing %q: %q", envLang, sub, mcpHint)
					}
				}
				for _, bad := range forbids {
					if strings.Contains(mcpRaw, bad) {
						t.Errorf("MCP (%s) contains forbidden %q in %q", envLang, bad, mcpRaw)
					}
				}
			}

			if hits < 6 {
				t.Fatalf("POST /api/v1.1/vms 408 handler hit %d times, want >= 6", hits)
			}
		})
	}
}

// TestS3_NonXML404LongBody_Preserves404APIErrorAcrossSurfaces verifies that an
// S3 HTTP 404 with a long text/plain body (>1024 bytes, with or without secret)
// keeps numeric status 404 (not 502) and API_ERROR classification across CLI
// text (EN/RU), CLI --json, and MCP without leaking secrets.
func TestS3_NonXML404LongBody_Preserves404APIErrorAcrossSurfaces(t *testing.T) {
	prevRetry, prevUnit := minio.MaxRetry, minio.DefaultRetryUnit
	minio.MaxRetry, minio.DefaultRetryUnit = 1, 0
	t.Cleanup(func() { minio.MaxRetry, minio.DefaultRetryUnit = prevRetry, prevUnit })

	const s3Secret = "qa-dummy-sec-OnlyS3"

	cases := []struct {
		name      string
		body      string
		respReqID string
	}{
		{
			name:      "long_plain_404_with_secret",
			body:      strings.Repeat("p", 1200) + " " + s3Secret + " " + strings.Repeat("q", 300),
			respReqID: s3Secret,
		},
		{
			name:      "long_plain_404_without_secret",
			body:      strings.Repeat("n", 1500),
			respReqID: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			t.Setenv("CLOUDRU_S3_ACCESS_KEY", "tenant:key")
			t.Setenv("CLOUDRU_S3_SECRET_KEY", s3Secret)
			t.Setenv("CLOUDRU_S3_ENDPOINT", "https://s3.cloud.ru")

			origExtra := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if strings.Contains(r.URL.Host, "s3.cloud.ru") {
					h := http.Header{"Content-Type": {"text/plain"}}
					if tc.respReqID != "" {
						h.Set(httpretry.RequestIDHeader, tc.respReqID)
					}
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Header:     h,
						Body:       io.NopCloser(strings.NewReader(tc.body)),
						Request:    r,
					}, nil
				}
				return origExtra(r)
			}

			srv := parityServers(t)

			// 1. CLI text EN & RU
			for _, lang := range []string{i18n.EN, i18n.RU} {
				t.Setenv("EVO_LANG", lang)
				i18n.SetLang(lang)
				code, out, errOut := runCLI(t, "", "s3", "buckets")
				if code != clerrors.ExitAPI {
					t.Errorf("CLI (%s) exit = %d, want %d (stderr=%q)", lang, code, clerrors.ExitAPI, errOut)
				}
				combined := out + "\n" + errOut
				if !strings.Contains(combined, "s3 API 404") {
					t.Errorf("CLI (%s) missing s3 API 404 in:\n%s", lang, combined)
				}
				if strings.Contains(combined, "s3 API 502") || strings.Contains(combined, s3Secret) {
					t.Errorf("CLI (%s) contains forbidden 502 or secret in:\n%s", lang, combined)
				}
			}

			// 2. CLI --json
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)
			codeJSON, _, errJSON := runCLI(t, "", "s3", "buckets", "--json")
			if codeJSON != clerrors.ExitAPI {
				t.Errorf("CLI --json exit = %d, want %d", codeJSON, clerrors.ExitAPI)
			}
			var cliJSON map[string]any
			if err := json.Unmarshal([]byte(strings.TrimSpace(errJSON)), &cliJSON); err != nil {
				t.Fatalf("CLI --json invalid JSON: %v (%q)", err, errJSON)
			}
			errObj, _ := cliJSON["error"].(map[string]any)
			if errObj["reason"] != clerrors.CodeAPIError {
				t.Errorf("CLI --json reason = %v, want %s", errObj["reason"], clerrors.CodeAPIError)
			}
			msgJSON, _ := errObj["message"].(string)
			if !strings.Contains(msgJSON, "s3 API 404") || strings.Contains(msgJSON, "s3 API 502") || strings.Contains(errJSON, s3Secret) {
				t.Errorf("CLI --json message invalid: %q", msgJSON)
			}

			// 3. MCP stdio
			mcpRaw := string(stdioRaw(t, srv.stdio, "s3_buckets", map[string]any{}))
			var mcpEnv struct {
				Result struct {
					IsError bool `json:"isError"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"result"`
			}
			if err := json.Unmarshal([]byte(mcpRaw), &mcpEnv); err != nil {
				t.Fatalf("MCP invalid JSON: %v (%q)", err, mcpRaw)
			}
			if !mcpEnv.Result.IsError || len(mcpEnv.Result.Content) == 0 {
				t.Fatalf("MCP expected error, got %q", mcpRaw)
			}
			var mcpPayload map[string]any
			if err := json.Unmarshal([]byte(mcpEnv.Result.Content[0].Text), &mcpPayload); err != nil {
				t.Fatalf("MCP content invalid JSON: %v", err)
			}
			if mcpPayload["reason"] != clerrors.CodeAPIError {
				t.Errorf("MCP reason = %v, want %s", mcpPayload["reason"], clerrors.CodeAPIError)
			}
			mcpErr, _ := mcpPayload["error"].(string)
			if !strings.Contains(mcpErr, "s3 API 404") || strings.Contains(mcpErr, "s3 API 502") || strings.Contains(mcpRaw, s3Secret) {
				t.Errorf("MCP error invalid: %q", mcpErr)
			}
		})
	}
}

// TestCADeploy_HTTP200OpError_MasksReflectedSecretsAndDiagnosticsAcrossSurfaces
// covers D136 ca_deploy HTTP 200 op.Error handling across CLI RU, CLI EN, CLI
// --json, and MCP stdio: untrusted op.Error.Message/Details (including Bearer
// tokens, env secrets, secret=/token=/password= pairs, and nested JSON
// credentials) are excluded from user-facing errors, missing messages never
// print "<nil>", and missing/blank/placeholder operation IDs omit empty
// operation clauses, while control HTTP 403/500 responses continue masking
// reflected secrets.
func TestCADeploy_HTTP200OpError_MasksReflectedSecretsAndDiagnosticsAcrossSurfaces(t *testing.T) {
	const (
		bearerMarker = "SYNTH-CA200-BEARER-112233"
		secretMarker = "SYNTH-CA200-SECRET-445566"
		pairSecret   = "SYNTH-PAIR-SECRET-778899"
		pairToken    = "SYNTH-PAIR-TOKEN-665544"
		pairPassword = "SYNTH-PAIR-PASS-332211"
		jsonPassword = "SYNTH-JSON-PASS-990011"
		jsonSecret   = "SYNTH-JSON-SECRET-880022"
		jsonToken    = "SYNTH-JSON-TOKEN-770033"
		detailMarker = "SYNTH-DETAIL-SECRET-660044"
		opUUID       = "00000009-aaaa-4bbb-8ccc-123456789012"
	)

	cases := []struct {
		name               string
		status             int
		body               string
		wantRedacted       bool
		wantCode13         bool
		wantNoCode         bool
		wantNoOpIDInDetail bool
		wantOpIDInDetail   string
		forbidExtra        []string
	}{
		{
			name:             "http200_op_error_omits_reflected_secrets_and_pairs_with_id",
			status:           http.StatusOK,
			body:             fmt.Sprintf(`{"id":%q,"error":{"code":13,"message":"deploy-failure Authorization: Bearer %s secret=%s token=%s password=%s %s","details":[{"secret":%q}]}}`, opUUID, bearerMarker, pairSecret, pairToken, pairPassword, secretMarker, detailMarker),
			wantCode13:       true,
			wantOpIDInDetail: opUUID,
			forbidExtra:      []string{"deploy-failure", pairSecret, pairToken, pairPassword, detailMarker, "secret=", "token=", "password="},
		},
		{
			name:               "http200_op_error_omits_nested_json_without_id",
			status:             http.StatusOK,
			body:               fmt.Sprintf(`{"error":{"code":13,"message":"upstream rejected: {\"password\":\"%s\",\"secret\":\"%s\",\"token\":\"%s\"}"}}`, jsonPassword, jsonSecret, jsonToken),
			wantCode13:         true,
			wantNoOpIDInDetail: true,
			forbidExtra:        []string{"upstream rejected", jsonPassword, jsonSecret, jsonToken, "password", "secret", "token"},
		},
		{
			name:               "http200_op_error_message_only_pairs_and_nested_json",
			status:             http.StatusOK,
			body:               fmt.Sprintf(`{"error":{"message":"secret=%s token=%s password=%s {\"password\":\"%s\",\"secret\":\"%s\",\"token\":\"%s\"}"}}`, pairSecret, pairToken, pairPassword, jsonPassword, jsonSecret, jsonToken),
			wantNoCode:         true,
			wantNoOpIDInDetail: true,
			forbidExtra:        []string{pairSecret, pairToken, pairPassword, jsonPassword, jsonSecret, jsonToken, "password", "secret", "token"},
		},
		{
			name:             "http200_op_error_missing_message_no_nil",
			status:           http.StatusOK,
			body:             fmt.Sprintf(`{"id":%q,"error":{"code":13}}`, opUUID),
			wantCode13:       true,
			wantOpIDInDetail: opUUID,
		},
		{
			name:               "http200_op_error_missing_id_no_empty_operation_clause",
			status:             http.StatusOK,
			body:               `{"error":{"code":13,"message":"not accepted"}}`,
			wantCode13:         true,
			wantNoOpIDInDetail: true,
			forbidExtra:        []string{"not accepted"},
		},
		{
			name:               "http200_op_error_blank_id_no_empty_operation_clause",
			status:             http.StatusOK,
			body:               `{"id":"   ","error":{"code":13,"message":"not accepted"}}`,
			wantCode13:         true,
			wantNoOpIDInDetail: true,
			forbidExtra:        []string{"not accepted"},
		},
		{
			name:               "http200_op_error_placeholder_id_omitted",
			status:             http.StatusOK,
			body:               `{"id":"<nil>","error":{"code":13,"message":"not accepted"}}`,
			wantCode13:         true,
			wantNoOpIDInDetail: true,
			forbidExtra:        []string{"not accepted", "<nil>"},
		},
		{
			name:         "control_http403_reflected_secrets",
			status:       http.StatusForbidden,
			body:         fmt.Sprintf(`{"message":"forbidden Authorization: Bearer %s secret %s"}`, bearerMarker, secretMarker),
			wantRedacted: true,
		},
		{
			name:         "control_http500_reflected_secrets",
			status:       http.StatusInternalServerError,
			body:         fmt.Sprintf(`{"message":"server error Authorization: Bearer %s secret %s"}`, bearerMarker, secretMarker),
			wantRedacted: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			t.Setenv("CLOUDRU_KEY_ID", "00000000000000000000000000000000")
			t.Setenv("CLOUDRU_SECRET", secretMarker)

			origExtra := w.rt.extra
			hits := 0
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/api/v1/auth/token" {
					return httpFault(http.StatusOK, fmt.Sprintf(`{"access_token":%q,"expires_in":3600}`, bearerMarker))(r)
				}
				if r.Method == http.MethodPost && r.URL.Path == "/v2/containers" {
					hits++
					return httpFault(tc.status, tc.body)(r)
				}
				if r.Method == http.MethodGet && r.URL.Path == "/v2/containers" {
					return httpFault(http.StatusOK, `{"data":[]}`)(r)
				}
				return origExtra(r)
			}

			iam := auth.NewIAMProvider(
				auth.Credentials{KeyID: "00000000000000000000000000000000", Secret: secretMarker},
				&http.Client{Transport: w.rt},
				nil,
			)
			prevEngine := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prevEngine(o)
				if err != nil {
					return nil, err
				}
				e.Auth = iam
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			srv := parityServers(t)
			checkCommon := func(where, text string) {
				t.Helper()
				forbidden := append([]string{
					bearerMarker,
					secretMarker,
					"<nil>",
					`(operation "")`,
					`(операция "")`,
					`(operation \"\")`,
					`(операция \"\")`,
					`"status":"deploying"`,
					`"status": "deploying"`,
				}, tc.forbidExtra...)
				for _, bad := range forbidden {
					if strings.Contains(text, bad) {
						t.Errorf("%s contains forbidden %q:\n%s", where, bad, text)
					}
				}
				if tc.wantRedacted && !strings.Contains(text, "[REDACTED]") {
					t.Errorf("%s missing [REDACTED]:\n%s", where, text)
				}
			}

			// 1. CLI RU and CLI EN (human)
			for _, lang := range []string{i18n.RU, i18n.EN} {
				forgetRun(w)
				t.Setenv("EVO_LANG", lang)
				i18n.SetLang(lang)
				code, out, errOut := runCLI(t, "", "ca", "deploy", "ca-operr-demo", "--image", "nginx:1.27", "--yes")
				if code != clerrors.ExitAPI {
					t.Errorf("CLI %s exit = %d, want %d (stdout=%q stderr=%q)", lang, code, clerrors.ExitAPI, out, errOut)
				}
				checkCommon("CLI "+lang, out+"\n"+errOut)
				if tc.wantCode13 && !strings.Contains(errOut, "13") {
					t.Errorf("CLI %s expected code 13 in stderr:\n%s", lang, errOut)
				}
			}

			// 2. CLI --json
			forgetRun(w)
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)
			codeJSON, outJSON, errJSON := runCLI(t, "", "ca", "deploy", "ca-operr-demo", "--image", "nginx:1.27", "--yes", "--json")
			if codeJSON != clerrors.ExitAPI {
				t.Errorf("CLI --json exit = %d, want %d (stdout=%q stderr=%q)", codeJSON, clerrors.ExitAPI, outJSON, errJSON)
			}
			checkCommon("CLI --json", outJSON+"\n"+errJSON)
			var cliEnv map[string]any
			lines := strings.Split(strings.TrimSpace(errJSON), "\n")
			lastLine := strings.TrimSpace(lines[len(lines)-1])
			if err := json.Unmarshal([]byte(lastLine), &cliEnv); err != nil {
				t.Fatalf("CLI --json invalid JSON: %v (%q)", err, errJSON)
			}
			errObj, _ := cliEnv["error"].(map[string]any)
			if errObj["reason"] != clerrors.CodeAPIError || errObj["code"] != float64(clerrors.ExitAPI) {
				t.Errorf("CLI --json error = %v, want code=%d reason=%s", errObj, clerrors.ExitAPI, clerrors.CodeAPIError)
			}
			if untrusted, _ := errObj["_untrusted"].([]any); len(untrusted) == 0 {
				t.Errorf("CLI --json missing error._untrusted: %s", errJSON)
			}
			details, _ := errObj["details"].(map[string]any)
			if tc.wantCode13 && details["platform_code"] != float64(13) {
				t.Errorf("CLI --json details.platform_code = %v, want 13 (%s)", details["platform_code"], errJSON)
			}
			if tc.wantNoCode && details["platform_code"] != nil {
				t.Errorf("CLI --json unexpected details.platform_code = %v (%s)", details["platform_code"], errJSON)
			}
			if tc.wantOpIDInDetail != "" && details["operation_id"] != tc.wantOpIDInDetail {
				t.Errorf("CLI --json details.operation_id = %v, want %q (%s)", details["operation_id"], tc.wantOpIDInDetail, errJSON)
			}
			if tc.wantNoOpIDInDetail && details["operation_id"] != nil {
				t.Errorf("CLI --json unexpected details.operation_id = %v (%s)", details["operation_id"], errJSON)
			}

			// 3. MCP stdio
			forgetRun(w)
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)
			mcpRaw := string(stdioRaw(t, srv.stdio, "ca_deploy", map[string]any{
				"name":      "ca-operr-demo",
				"image":     "nginx:1.27",
				"confirmed": true,
			}))
			checkCommon("MCP stdio", mcpRaw)
			var mcpEnv struct {
				Result struct {
					IsError bool `json:"isError"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"result"`
			}
			if err := json.Unmarshal([]byte(mcpRaw), &mcpEnv); err != nil {
				t.Fatalf("MCP stdio invalid JSON: %v (%q)", err, mcpRaw)
			}
			if !mcpEnv.Result.IsError || len(mcpEnv.Result.Content) == 0 {
				t.Fatalf("MCP stdio expected isError=true, got: %s", mcpRaw)
			}
			var mcpPayload map[string]any
			if err := json.Unmarshal([]byte(mcpEnv.Result.Content[0].Text), &mcpPayload); err != nil {
				t.Fatalf("MCP stdio content invalid JSON: %v (%q)", err, mcpEnv.Result.Content[0].Text)
			}
			if mcpPayload["reason"] != clerrors.CodeAPIError || mcpPayload["status"] != "error" {
				t.Errorf("MCP stdio payload = %v, want status=error reason=%s", mcpPayload, clerrors.CodeAPIError)
			}
			if untrusted, _ := mcpPayload["_untrusted"].([]any); len(untrusted) == 0 {
				t.Errorf("MCP stdio missing _untrusted: %s", mcpEnv.Result.Content[0].Text)
			}
			if tc.wantNoCode && mcpPayload["platform_code"] != nil {
				t.Errorf("MCP stdio unexpected platform_code = %v (%s)", mcpPayload["platform_code"], mcpEnv.Result.Content[0].Text)
			}
			if tc.wantNoOpIDInDetail && mcpPayload["operation_id"] != nil {
				t.Errorf("MCP stdio unexpected operation_id = %v (%s)", mcpPayload["operation_id"], mcpEnv.Result.Content[0].Text)
			}

			if hits < 4 {
				t.Fatalf("expected at least 4 POST /v2/containers hits across surfaces, got %d", hits)
			}
		})
	}
}

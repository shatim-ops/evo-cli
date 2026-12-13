// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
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
			mcpRaw := string(stdioRaw(t, srv.stdio, tc.tool, tc.mcpArgs))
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

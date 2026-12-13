// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package errors

import (
	"encoding/json"
	stderrors "errors"
	"fmt"
	"html"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestSanitizeCloudBody_BearerAuthJWTAndPairs(t *testing.T) {
	const (
		bearerTok = "tok-opaque-marker-987654321"
		jwtTok    = "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJzYS0xIn0.signature-part-123456"
		secVal    = "cloudru-secret-marker-445566"
		s3SecVal  = "s3-secret-marker-778899"
	)

	cases := []struct {
		name      string
		in        string
		forbidden []string
		wantSub   []string
	}{
		{
			name:      "authorization bearer header",
			in:        "rejected header Authorization: Bearer " + bearerTok + " by gateway",
			forbidden: []string{bearerTok},
			wantSub:   []string{"Authorization: Bearer [REDACTED]", "by gateway"},
		},
		{
			name:      "standalone lowercase bearer",
			in:        "invalid credentials: bearer " + bearerTok,
			forbidden: []string{bearerTok},
			wantSub:   []string{"Bearer [REDACTED]"},
		},
		{
			name:      "json authorization field",
			in:        `{"error":"denied","authorization":"Bearer ` + bearerTok + `"}`,
			forbidden: []string{bearerTok},
			wantSub:   []string{`"authorization":"Bearer [REDACTED]"`},
		},
		{
			name:      "bare jwt token",
			in:        "upstream rejected token " + jwtTok + " at edge",
			forbidden: []string{jwtTok, "eyJhbGci"},
			wantSub:   []string{"upstream rejected token [REDACTED] at edge"},
		},
		{
			name:      "env and oauth secret pairs",
			in:        "CLOUDRU_SECRET=" + secVal + ` client_secret="` + secVal + `" {"access_token":"` + bearerTok + `","refresh_token":"` + s3SecVal + `","secret_key":"` + s3SecVal + `"}`,
			forbidden: []string{secVal, bearerTok, s3SecVal},
			wantSub:   []string{"CLOUDRU_SECRET=[REDACTED]", `client_secret="[REDACTED]"`, `"access_token":"[REDACTED]"`, `"refresh_token":"[REDACTED]"`, `"secret_key":"[REDACTED]"`},
		},
		{
			name:      "sigv4 authorization header",
			in:        "Authorization: AWS4-HMAC-SHA256 Credential=tenant:key/20261213/ru-central-1/s3/aws4_request, Signature=deadbeef1234567890",
			forbidden: []string{"deadbeef1234567890", "tenant:key"},
			wantSub:   []string{"Authorization: AWS4-HMAC-SHA256 [REDACTED]"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeCloudBody(tc.in)
			for _, bad := range tc.forbidden {
				if strings.Contains(got, bad) {
					t.Errorf("leaked %q in %q", bad, got)
				}
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(got, sub) {
					t.Errorf("missing expected %q in %q", sub, got)
				}
			}
			// Idempotence check.
			if again := SanitizeCloudBody(got); again != got {
				t.Errorf("not idempotent:\nfirst:  %q\nsecond: %q", got, again)
			}
		})
	}
}

func TestSanitizeCloudBody_RegisteredAndEnvSecrets(t *testing.T) {
	const (
		bareSecret  = "bare-registered-secret-a+b/c=1&2"
		bareToken   = "bare-iam-token-marker-99887766"
		envSecret   = "env-cloudru-secret-112233"
		envS3Secret = "env-s3-secret-445566"
	)

	RegisterProcessSecret(bareSecret)
	RegisterProcessSecret(bareToken)
	// Short values (< 8) must NOT be registered so common words stay intact.
	RegisterProcessSecret("error")
	RegisterProcessSecret("denied")

	t.Setenv("CLOUDRU_SECRET", envSecret)
	t.Setenv("CLOUDRU_S3_SECRET_KEY", envS3Secret)

	raw := fmt.Sprintf(
		`upstream error denied: bare=%s url=%s tok=%s env=%s s3=%s`,
		bareSecret, url.QueryEscape(bareSecret), bareToken, envSecret, envS3Secret,
	)
	got := SanitizeCloudBody(raw)

	for _, bad := range []string{bareSecret, url.QueryEscape(bareSecret), bareToken, envSecret, envS3Secret} {
		if strings.Contains(got, bad) {
			t.Errorf("leaked %q in %q", bad, got)
		}
	}
	if !strings.Contains(got, "upstream error denied:") {
		t.Errorf("short non-secret words were unexpectedly masked: %q", got)
	}
}

func TestSanitizeCloudBody_DetailInputRedactedPreservingMetadata(t *testing.T) {
	const (
		bearerTok = "detail-bearer-marker-55443322"
		secVal    = "detail-secret-marker-66778899"
	)
	RegisterProcessSecret(bearerTok)
	RegisterProcessSecret(secVal)

	body := fmt.Sprintf(
		`{"detail":[{"type":"string_pattern_mismatch","loc":["body","credentials"],"msg":"invalid field value for Bearer %s and CLOUDRU_SECRET=%s","input":{"authorization":"Bearer %s","secret":"%s"}}]}`,
		bearerTok, secVal, bearerTok, secVal,
	)
	got := SanitizeCloudBody(body)

	for _, bad := range []string{bearerTok, secVal} {
		if strings.Contains(got, bad) {
			t.Fatalf("leaked %q in %q", bad, got)
		}
	}

	var parsed struct {
		Detail []struct {
			Type  string   `json:"type"`
			Loc   []string `json:"loc"`
			Msg   string   `json:"msg"`
			Input any      `json:"input"`
		} `json:"detail"`
	}
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("sanitized body is not valid JSON: %v (%q)", err, got)
	}
	if len(parsed.Detail) != 1 {
		t.Fatalf("expected 1 detail item, got %d (%q)", len(parsed.Detail), got)
	}
	item := parsed.Detail[0]
	if item.Type != "string_pattern_mismatch" {
		t.Errorf("type = %q, want string_pattern_mismatch", item.Type)
	}
	if strings.Join(item.Loc, ".") != "body.credentials" {
		t.Errorf("loc = %v, want [body credentials]", item.Loc)
	}
	if !strings.Contains(item.Msg, "invalid field value") || !strings.Contains(item.Msg, "[REDACTED]") {
		t.Errorf("msg = %q, want sanitized message text preserved", item.Msg)
	}
	if item.Input != "[REDACTED]" {
		t.Errorf("input = %#v, want [REDACTED]", item.Input)
	}
	if again := SanitizeCloudBody(got); again != got {
		t.Errorf("not idempotent:\nfirst:  %q\nsecond: %q", got, again)
	}
}

func TestSanitizeCloudBody_TruncatedDetailInput(t *testing.T) {
	const marker = "truncated-input-secret-123456"
	body := `{"detail":[{"type":"value_error","loc":["body","name"],"msg":"bad","input":"` + marker
	got := SanitizeCloudBody(body)
	if strings.Contains(got, marker) {
		t.Fatalf("leaked truncated input %q in %q", marker, got)
	}
	if !strings.Contains(got, `"msg":"bad"`) || !strings.Contains(got, `"input":"[REDACTED]"`) {
		t.Errorf("unexpected truncated output: %q", got)
	}
}

func TestSanitizeCloudBody_PreservesNonSecretErrorsVerbatim(t *testing.T) {
	cases := []string{
		"",
		"   \n\t ",
		"Instance type by resources not found",
		`{"code":"vm_quota_exceeded","message":"quota exceeded in project"}`,
		`{"detail":"not found","code":404}`,
		"invalid Bearer token: expired",
		"missing Authorization header",
		"Request failed (X-Request-Id 00000000-0000-4000-8000-000000000001)",
	}
	for _, in := range cases {
		if got := SanitizeCloudBody(in); got != in {
			t.Errorf("non-secret body modified:\n got: %q\nwant: %q", got, in)
		}
	}
}

func TestCloudError_SanitizesBothFactoryAndLiteral(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })
	i18n.SetLang(i18n.EN)

	const marker = "cloud-error-bearer-marker-12345"

	err := Cloud("vpc", 403, "Authorization: Bearer "+marker)
	if strings.Contains(err.Error(), marker) {
		t.Fatalf("Cloud() leaked marker: %q", err.Error())
	}
	var ce *CloudError
	if !stderrors.As(err, &ce) {
		t.Fatalf("expected *CloudError, got %T", err)
	}
	if strings.Contains(ce.Body, marker) {
		t.Fatalf("CloudError.Body leaked marker: %q", ce.Body)
	}

	literal := &CloudError{Service: "dns", Status: 422, Body: "Bearer " + marker}
	if strings.Contains(literal.Error(), marker) {
		t.Fatalf("literal CloudError.Error() leaked marker: %q", literal.Error())
	}
	if !strings.Contains(literal.Error(), "dns API 422: Bearer [REDACTED]") {
		t.Errorf("unexpected literal Error(): %q", literal.Error())
	}
}

func TestSanitizeCloudBody_ConcurrentRace(t *testing.T) {
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				sec := fmt.Sprintf("race-secret-%02d-%02d-marker", id, i)
				RegisterProcessSecret(sec)
				body := fmt.Sprintf(`{"detail":[{"type":"err","loc":["body"],"msg":"Bearer %s %s","input":"%s"}]}`, sec, sec, sec)
				got := SanitizeCloudBody(body)
				if strings.Contains(got, sec) {
					t.Errorf("concurrent run leaked %q in %q", sec, got)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestSanitizeCloudBody_ComplexSpecialCharsAllEncodings(t *testing.T) {
	const (
		iamMarker    = "SYNTH-IAM-99442211"
		bearerMarker = "SYNTH-BRR-88331100"
		s3Marker     = "SYNTH-S3K-77220099"
		jwtMarker    = "SYNTHJWTMARKER6611"

		iamSecret    = iamMarker + `+/="qa`
		opaqueBearer = bearerMarker + `+/=qa`
		s3Secret     = s3Marker + `+/=qa`
		jwtBearer    = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiI" + jwtMarker + "In0.sig-abcdef123456"
	)

	t.Setenv("CLOUDRU_SECRET", iamSecret)
	t.Setenv("CLOUDRU_S3_SECRET_KEY", s3Secret)
	RegisterProcessSecret(iamSecret)
	RegisterProcessSecret(s3Secret)
	// Intentionally do NOT register opaqueBearer or jwtBearer to cover S3
	// responses where the command never contacted IAM.

	jsonSlashEscape := func(s string) string {
		b, _ := json.Marshal(s)
		inner := string(b[1 : len(b)-1])
		return strings.ReplaceAll(inner, "/", `\/`)
	}

	iamQueryLower := strings.ToLower(url.QueryEscape(iamSecret))
	iamPath := url.PathEscape(iamSecret)
	iamJSONSlash := jsonSlashEscape(iamSecret)
	iamHTMLQuot := strings.ReplaceAll(html.EscapeString(iamSecret), "&#34;", "&quot;")
	iamHTMLNum := html.EscapeString(iamSecret)
	iamHTMLHex := strings.ReplaceAll(iamSecret, `"`, "&#x22;")

	opaqueQuery := url.QueryEscape(opaqueBearer)
	opaquePath := url.PathEscape(opaqueBearer)
	opaqueJSONSlash := jsonSlashEscape(opaqueBearer)

	s3Query := url.QueryEscape(s3Secret)
	s3JSONSlash := jsonSlashEscape(s3Secret)

	jwtURLDot := strings.ReplaceAll(jwtBearer, ".", "%2E")
	jwtURLFirst := "%65" + jwtBearer[1:]
	jwtUnicodeFirst := `\u0065` + jwtBearer[1:]

	// 1. Valid JSON message with multiple encodings + nested JSON-slash escapes
	// (when marshaled into outer JSON, iamJSONSlash becomes double-escaped +\\/=\"qa
	// and jwtUnicodeFirst becomes \\u0065...).
	jsonMsgOpaque, err := json.Marshal(map[string]string{
		"message": fmt.Sprintf(
			`Authorization: Bearer %s CLOUDRU_SECRET=%s values %s | %s | %s | %s | %s | %s | %s | %s | %s | %s`,
			opaqueBearer, iamSecret,
			iamSecret, iamQueryLower, iamPath, iamJSONSlash,
			opaqueBearer, opaqueQuery, opaquePath, opaqueJSONSlash,
			s3Secret, s3JSONSlash,
		),
	})
	if err != nil {
		t.Fatal(err)
	}

	jsonMsgJWT, err := json.Marshal(map[string]string{
		"message": fmt.Sprintf(
			`Authorization: Bearer %s CLOUDRU_SECRET=%s values %s | %s | %s | %s | %s | %s | %s`,
			jwtBearer, iamSecret,
			iamSecret, url.QueryEscape(iamSecret), iamJSONSlash,
			jwtBearer, jwtURLDot, jwtURLFirst, jwtUnicodeFirst,
		),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2. Truncated JSON carrying raw + double-escaped forms + detail[].input.
	truncatedJSON := fmt.Sprintf(
		`{"detail":[{"loc":["body","name"],"type":"value_error","msg":"Authorization: Bearer %s CLOUDRU_SECRET=%s %s %s %s","input":"%s`,
		opaqueBearer,
		strings.ReplaceAll(iamSecret, `"`, `\"`),
		strings.ReplaceAll(iamJSONSlash, `\`, `\\`),
		strings.ReplaceAll(opaqueJSONSlash, `\`, `\\`),
		`\`+jwtUnicodeFirst,
		strings.ReplaceAll(iamSecret, `"`, `\"`),
	)

	// 3. Raw S3 XML with XML/HTML entities + embedded JSON escapes + unregistered Bearer.
	rawS3XML := fmt.Sprintf(
		`<Error><Code>ServiceUnavailable</Code><Message>Authorization: Bearer %s CLOUDRU_SECRET=%s values %s | %s | %s | %s | %s | %s | %s | %s | %s</Message></Error>`,
		opaqueBearer, iamHTMLQuot,
		iamHTMLQuot, iamHTMLNum, iamHTMLHex,
		strings.ReplaceAll(iamJSONSlash, `"`, "&quot;"),
		opaqueBearer, opaqueQuery, opaqueJSONSlash,
		s3Query, s3JSONSlash,
	)

	// 4. Decoded S3 XML Message text (as minio.ErrorResponse.Message delivers it).
	decodedS3Msg := fmt.Sprintf(
		`Authorization: Bearer %s CLOUDRU_SECRET=%s values %s | %s | %s | %s | %s | %s | %s | %s | %s`,
		opaqueBearer, iamSecret,
		iamSecret, url.QueryEscape(iamSecret), iamJSONSlash,
		opaqueBearer, opaqueQuery, opaqueJSONSlash,
		s3Secret, s3Query, s3JSONSlash,
	)

	markers := []string{iamMarker, bearerMarker, s3Marker, jwtMarker}

	for _, tc := range []struct {
		name      string
		in        string
		validJSON bool
		wantSub   []string
	}{
		{name: "json message opaque", in: string(jsonMsgOpaque), validJSON: true, wantSub: []string{"Authorization: Bearer [REDACTED]", "CLOUDRU_SECRET=[REDACTED]"}},
		{name: "json message jwt", in: string(jsonMsgJWT), validJSON: true, wantSub: []string{"Authorization: Bearer [REDACTED]", "CLOUDRU_SECRET=[REDACTED]"}},
		{name: "truncated json", in: truncatedJSON, wantSub: []string{`"type":"value_error"`, `"input":"[REDACTED]"`}},
		{name: "raw s3 xml", in: rawS3XML, wantSub: []string{"<Code>ServiceUnavailable</Code>", "Authorization: Bearer [REDACTED]", "CLOUDRU_SECRET=[REDACTED]"}},
		{name: "decoded s3 message", in: decodedS3Msg, wantSub: []string{"Authorization: Bearer [REDACTED]", "CLOUDRU_SECRET=[REDACTED]"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeCloudBody(tc.in)
			for _, m := range markers {
				if strings.Contains(got, m) {
					t.Errorf("leaked marker %q in:\n%s", m, got)
				}
			}
			// Ensure no leftover tail fragments like `"qa` or `+\\/=\\\"qa` remain.
			for _, frag := range []string{`[REDACTED]"qa`, `[REDACTED]\"qa`, `+\/=`, `+\\/=`, `\u0065`} {
				if strings.Contains(got, frag) {
					t.Errorf("leftover fragment %q in:\n%s", frag, got)
				}
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(got, sub) {
					t.Errorf("missing expected %q in:\n%s", sub, got)
				}
			}
			if tc.validJSON {
				var parsed map[string]any
				if err := json.Unmarshal([]byte(got), &parsed); err != nil {
					t.Errorf("sanitized JSON is invalid: %v (%q)", err, got)
				}
			}
			if again := SanitizeCloudBody(got); again != got {
				t.Errorf("not idempotent:\nfirst:  %q\nsecond: %q", got, again)
			}
		})
	}

	// Non-secret XML and JSON controls must remain verbatim.
	for _, ctrl := range []string{
		`{"message":"quota exceeded for vm"}`,
		`<Error><Code>ServiceUnavailable</Code><Message>quota exceeded for vm</Message></Error>`,
	} {
		if got := SanitizeCloudBody(ctrl); got != ctrl {
			t.Errorf("control modified:\n got: %q\nwant: %q", got, ctrl)
		}
	}
}

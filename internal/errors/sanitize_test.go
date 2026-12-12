// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package errors

import (
	"encoding/json"
	stderrors "errors"
	"fmt"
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

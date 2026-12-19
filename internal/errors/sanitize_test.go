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
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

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

func isolateProcessSecrets(t *testing.T) {
	t.Helper()
	processSecretsMu.Lock()
	savedProc := append([]string(nil), processSecrets...)
	savedPinned := append([]string(nil), pinnedSecrets...)
	savedShort := append([]string(nil), shortProcessSecrets...)
	savedPinnedShort := append([]string(nil), pinnedShortSecrets...)
	processSecrets = nil
	processSecretsSet = map[string]struct{}{}
	pinnedSecrets = nil
	pinnedSecretsSet = map[string]struct{}{}
	shortProcessSecrets = nil
	shortProcessSecretsSet = map[string]struct{}{}
	pinnedShortSecrets = nil
	pinnedShortSecretsSet = map[string]struct{}{}
	processSecretsMu.Unlock()

	t.Cleanup(func() {
		processSecretsMu.Lock()
		processSecrets = savedProc
		processSecretsSet = make(map[string]struct{}, len(savedProc))
		for _, s := range savedProc {
			processSecretsSet[s] = struct{}{}
		}
		pinnedSecrets = savedPinned
		pinnedSecretsSet = make(map[string]struct{}, len(savedPinned))
		for _, s := range savedPinned {
			pinnedSecretsSet[s] = struct{}{}
		}
		shortProcessSecrets = savedShort
		shortProcessSecretsSet = make(map[string]struct{}, len(savedShort))
		for _, s := range savedShort {
			shortProcessSecretsSet[s] = struct{}{}
		}
		pinnedShortSecrets = savedPinnedShort
		pinnedShortSecretsSet = make(map[string]struct{}, len(savedPinnedShort))
		for _, s := range savedPinnedShort {
			pinnedShortSecretsSet[s] = struct{}{}
		}
		processSecretsMu.Unlock()
	})
}

func TestSanitizeCloudBody_RegisteredAndEnvSecrets(t *testing.T) {
	isolateProcessSecrets(t)

	const (
		bareSecret  = "bare-registered-secret-a+b/c=1&2"
		bareToken   = "bare-iam-token-marker-99887766"
		envSecret   = "env-cloudru-secret-112233"
		envS3Secret = "env-s3-secret-445566"
	)

	RegisterProcessSecret(bareSecret)
	RegisterProcessSecret(bareToken)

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
		t.Errorf("non-secret prose was unexpectedly masked: %q", got)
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

func TestSanitizeCloudBody_PrivateKeyPEM(t *testing.T) {
	isolateProcessSecrets(t)
	for _, label := range []string{
		"PRIVATE KEY", "RSA PRIVATE KEY", "EC PRIVATE KEY", "OPENSSH PRIVATE KEY",
		"DSA PRIVATE KEY", "ENCRYPTED PRIVATE KEY", "PGP PRIVATE KEY BLOCK",
	} {
		t.Run(label, func(t *testing.T) {
			in := "invalid -----BEGIN " + label + "-----\r\nsynthetic\r\nkey-data\r\n-----END " + label + "----- rejected"
			if got := SanitizeCloudBody(in); got != "invalid [REDACTED] rejected" {
				t.Errorf("unexpected sanitized body: %q", got)
			}
		})
	}

	const (
		cert = "-----BEGIN CERTIFICATE-----\npublic-data\n-----END CERTIFICATE-----"
		open = "-----BEGIN PRIVATE KEY-----\nsynthetic-data\n"
		key  = open + "-----END PRIVATE KEY-----"
	)
	for _, tc := range []struct{ name, in, want string }{
		{"truncated", "refused " + open, "refused [REDACTED]"},
		{"wrong end", open + "-----END RSA PRIVATE KEY-----\nmore-data", "[REDACTED]"},
		{"chain", key + "\n" + cert + "\n" + key, "[REDACTED]\n" + cert + "\n[REDACTED]"},
		{"assignment", "private_key=" + key + " rejected", "private_key=[REDACTED] rejected"},
		{"url", url.QueryEscape(key), "[REDACTED]"},
		{"json", `{"message":"refused -----BEGIN EC PRIVATE KEY-----\nsynthetic\n-----END EC PRIVATE KEY-----"}`, `{"message":"refused [REDACTED]"}`},
		{"certificate", cert, cert},
		{"prose", "expected an RSA PRIVATE KEY", "expected an RSA PRIVATE KEY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SanitizeCloudBody(tc.in); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSanitizeCloudBody_PrivateKeyPEMBudget(t *testing.T) {
	isolateProcessSecrets(t)
	for _, header := range []string{"-----BEGIN RSA PRIVATE KEY---- ", "-----BEGIN RSA PRIVATE KEY-----\n"} {
		body := strings.Repeat(header, maxSanitizeBodyBytes/len(header)+1)[:maxSanitizeBodyBytes]
		want := body
		if strings.HasSuffix(header, "-----\n") {
			want = redactedPlaceholder
		}
		done := make(chan string, 1)
		go func() { done <- SanitizeCloudBody(body) }()
		select {
		case got := <-done:
			if got != want {
				t.Fatalf("unexpected sanitization of repeated %q", header)
			}
		case <-time.After(5 * time.Second): // wall-clock: guard against rescanning the 64 KiB response for each header
			t.Fatalf("sanitizing 64 KiB of repeated %q took over 5 s", header)
		}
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

func TestSanitizeCloudBody_DuplicateKeysAndNestedDetailInput(t *testing.T) {
	isolateProcessSecrets(t)
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })
	i18n.SetLang(i18n.EN)

	// Inert markers are intentionally NOT registered anywhere and do not match
	// Bearer/JWT/secret-pair patterns.
	const (
		dupMsgMarker    = "INERT-DUP-MSG-918273"
		dupDetailMarker = "INERT-DUP-DETAIL-645342"
		dupInputMarker  = "INERT-DUP-INPUT-554433"
		nestedMarker    = "INERT-NESTED-INPUT-776655"
		doubleNested    = "INERT-DOUBLE-NESTED-887766"
		embedNested     = "INERT-EMBED-NESTED-998877"
		deepMarker      = "INERT-DEEP-NESTED-112233"
		nestedDupMarker = "INERT-NESTED-DUP-445566"
	)

	// Build a > maxNestedJSONDepth (5-level) nested JSON string with detail[].input.
	deep := fmt.Sprintf(`{"detail":[{"type":"value_error","loc":["body"],"msg":"bad","input":%q}]}`, deepMarker)
	for i := 0; i < maxNestedJSONDepth+2; i++ {
		b, _ := json.Marshal(deep)
		deep = fmt.Sprintf(`{"wrapped":%s}`, string(b))
	}

	nestedInner := fmt.Sprintf(`{"detail":[{"type":"value_error","loc":["body","token"],"msg":"invalid field","input":%q}]}`, nestedMarker)
	nestedOuter, _ := json.Marshal(map[string]string{"message": nestedInner})

	doubleInner := fmt.Sprintf(`{"detail":[{"type":"value_error","loc":["body","secret"],"msg":"invalid","input":%q}]}`, doubleNested)
	doubleMid, _ := json.Marshal(map[string]string{"inner": doubleInner})
	doubleOuter, _ := json.Marshal(map[string]string{"outer": string(doubleMid)})

	embedOuter, _ := json.Marshal(map[string]string{
		"message": fmt.Sprintf(`upstream 422: {"detail":[{"type":"value_error","loc":["body","x"],"msg":"bad","input":%q}]}`, embedNested),
	})

	nestedDupOuter, _ := json.Marshal(map[string]string{
		"message": fmt.Sprintf(`{"a":%q,"a":"ok"}`, nestedDupMarker),
	})

	cases := []struct {
		name      string
		body      string
		forbidden string
		wantSub   []string
	}{
		{
			name:      "duplicate message key fails closed",
			body:      fmt.Sprintf(`{"message":%q,"message":"ok"}`, dupMsgMarker),
			forbidden: dupMsgMarker,
			wantSub:   []string{bodyOmittedAmbigEN},
		},
		{
			name:      "duplicate detail key fails closed",
			body:      fmt.Sprintf(`{"detail":[{"type":"value_error","loc":["body"],"msg":"bad","input":%q}],"detail":[]}`, dupDetailMarker),
			forbidden: dupDetailMarker,
			wantSub:   []string{bodyOmittedAmbigEN},
		},
		{
			name:      "duplicate input key inside detail fails closed",
			body:      fmt.Sprintf(`{"detail":[{"type":"value_error","loc":["body"],"msg":"bad","input":%q,"input":"ok"}]}`, dupInputMarker),
			forbidden: dupInputMarker,
			wantSub:   []string{bodyOmittedAmbigEN},
		},
		{
			name:      "nested JSON string detail.input stripped",
			body:      string(nestedOuter),
			forbidden: nestedMarker,
			wantSub:   []string{"value_error", "invalid field", "[REDACTED]"},
		},
		{
			name:      "double nested JSON string detail.input stripped",
			body:      string(doubleOuter),
			forbidden: doubleNested,
			wantSub:   []string{"value_error", "[REDACTED]"},
		},
		{
			name:      "embedded JSON detail.input inside JSON string stripped",
			body:      string(embedOuter),
			forbidden: embedNested,
			wantSub:   []string{"value_error", "[REDACTED]"},
		},
		{
			name:      "over-depth nested JSON fails closed",
			body:      deep,
			forbidden: deepMarker,
			wantSub:   []string{bodyOmittedGenEN},
		},
		{
			name:      "duplicate key inside nested JSON string fails closed",
			body:      string(nestedDupOuter),
			forbidden: nestedDupMarker,
			wantSub:   []string{bodyOmittedAmbigEN},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeCloudBody(tc.body)
			if strings.Contains(got, tc.forbidden) {
				t.Fatalf("leaked inert marker %q in %q", tc.forbidden, got)
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(got, sub) {
					t.Errorf("missing expected %q in %q", sub, got)
				}
			}
			// Cloud() must also sanitize CloudError.Body and Error().
			err := Cloud("vpc", 422, tc.body)
			var ce *CloudError
			if !stderrors.As(err, &ce) {
				t.Fatalf("expected *CloudError, got %T", err)
			}
			if strings.Contains(ce.Body, tc.forbidden) || strings.Contains(err.Error(), tc.forbidden) {
				t.Fatalf("CloudError leaked inert marker %q: body=%q err=%q", tc.forbidden, ce.Body, err.Error())
			}
			// Idempotence.
			if again := SanitizeCloudBody(got); again != got {
				t.Errorf("not idempotent:\nfirst:  %q\nsecond: %q", got, again)
			}
		})
	}
}

func TestSanitizeCloudBody_ShortSecretsAndPinnedSurvival(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })
	i18n.SetLang(i18n.EN)

	// Lengths 4 and 5 fail closed to [response body redacted] across encodings.
	for _, sec := range []string{"q4!z", "q5!zw"} {
		t.Run(fmt.Sprintf("len_%d_fail_closed", len(sec)), func(t *testing.T) {
			isolateProcessSecrets(t)
			PinProcessSecret(sec)

			payloads := []string{
				"raw body with " + sec + " inside",
				"url body with " + url.QueryEscape(sec) + " inside",
				fmt.Sprintf(`{"message":"json \u%04x%s"}`, sec[0], sec[1:]),
				"<Error><Message>xml " + html.EscapeString(sec) + "</Message></Error>",
			}
			for _, p := range payloads {
				got := SanitizeCloudBody(p)
				if strings.Contains(got, sec) {
					t.Errorf("leaked %d-byte secret %q in %q", len(sec), sec, got)
				}
				if got != bodyRedactedEN {
					t.Errorf("got %q, want %q for payload %q", got, bodyRedactedEN, p)
				}
			}

			// Unrelated body without the short secret remains intact.
			ctrl := `{"message":"quota exceeded for vm"}`
			if got := SanitizeCloudBody(ctrl); got != ctrl {
				t.Errorf("unrelated body modified: got %q, want %q", got, ctrl)
			}
		})
	}

	// Lengths 6, 7, 8 use exact substitution across RegisterProcessSecret and env.
	for _, sec := range []string{"s6!x9a", "s7!x9ab", "s8!x9abc"} {
		t.Run(fmt.Sprintf("len_%d_exact_mask", len(sec)), func(t *testing.T) {
			isolateProcessSecrets(t)
			RegisterProcessSecret(sec)

			raw := fmt.Sprintf("failed for %s and %s ok", sec, url.QueryEscape(sec))
			got := SanitizeCloudBody(raw)
			if strings.Contains(got, sec) || strings.Contains(got, url.QueryEscape(sec)) {
				t.Errorf("leaked %d-byte secret %q in %q", len(sec), sec, got)
			}
			if !strings.Contains(got, "failed for [REDACTED] and [REDACTED] ok") {
				t.Errorf("unexpected masked output: %q", got)
			}
		})
	}

	// Pinned client/config secret must survive > 1024 ephemeral token rotations.
	t.Run("pinned_survives_fifo_eviction", func(t *testing.T) {
		isolateProcessSecrets(t)
		const pinned = "pinned-active-client-secret-42"
		PinProcessSecret(pinned)
		for i := 0; i < maxRegisteredSecrets+200; i++ {
			RegisterProcessSecret(fmt.Sprintf("ephemeral-rotated-token-%05d", i))
		}
		got := SanitizeCloudBody("gateway echoed " + pinned + " in error")
		if strings.Contains(got, pinned) {
			t.Fatalf("pinned secret was evicted after >1024 rotations: %q", got)
		}
		if got != "gateway echoed [REDACTED] in error" {
			t.Errorf("unexpected output: %q", got)
		}
	})
}

func TestSanitizeCloudBody_SizeAndCPUBudgets(t *testing.T) {
	isolateProcessSecrets(t)
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })
	i18n.SetLang(i18n.EN)

	// Fill the process registry to capacity to stress matching.
	for i := 0; i < maxRegisteredSecrets; i++ {
		RegisterProcessSecret(fmt.Sprintf("budget-reg-secret-%05d-xyz", i))
	}

	// 1 MiB body must fail closed immediately.
	oneMiB := strings.Repeat("A", 1<<20)
	if got := SanitizeCloudBody(oneMiB); got != bodyOmittedLargeEN {
		t.Fatalf("1 MiB body: got %q, want %q", got, bodyOmittedLargeEN)
	}

	// 64 KiB + 1 byte must also fail closed immediately.
	over64K := strings.Repeat("B", maxSanitizeBodyBytes+1)
	if got := SanitizeCloudBody(over64K); got != bodyOmittedLargeEN {
		t.Fatalf("64KiB+1 body: got %q, want %q", got, bodyOmittedLargeEN)
	}

	// Adversarial 64 KiB bodies: many '{', quotes, nested objects, many Bearer tokens.
	adversarial := []struct {
		name string
		body string
	}{
		{
			name: "64KiB open braces with detail input",
			body: `"detail""input"` + strings.Repeat("{", maxSanitizeBodyBytes-15),
		},
		{
			name: "64KiB quotes and escapes",
			body: strings.Repeat(`\"%2F&quot;`, maxSanitizeBodyBytes/10),
		},
		{
			name: "64KiB many bearer tokens",
			body: strings.Repeat("Bearer tok-secret-12345678 ", maxSanitizeBodyBytes/27),
		},
		{
			name: "64KiB valid nested objects with detail input",
			body: `prefix ` + strings.Repeat(`{"a":1}`, 200) + ` {"detail":[{"input":"MARK"}]}`,
		},
	}

	for _, tc := range adversarial {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeCloudBody(tc.body)
			if strings.Contains(got, "tok-secret-12345678") || strings.Contains(got, "MARK") {
				t.Errorf("adversarial body leaked secret/marker")
			}
		})
	}

	// R3-03: 1024 registered secrets sharing the same prefix ("budget-reg-secret-")
	// against a 64 KiB body with 256 hits of that shared prefix must mask all hits
	// without O(secrets * hits) allocation growth (~27.76 MB/op regression).
	t.Run("shared_prefix_1024_secrets_256_hits_memory_budget", func(t *testing.T) {
		const hit = "budget-reg-secret-shared"
		chunk := hit + " " + strings.Repeat("p", 256-len(hit)-1)
		body := strings.Repeat(chunk, 256)
		if len(body) != maxSanitizeBodyBytes {
			t.Fatalf("test body len = %d, want %d", len(body), maxSanitizeBodyBytes)
		}

		// Warmup + correctness check.
		got := SanitizeCloudBody(body)
		if strings.Contains(got, "budget-reg-s") {
			t.Fatalf("shared prefix leaked after sanitization")
		}
		if cnt := strings.Count(got, redactedPlaceholder); cnt != 256 {
			t.Fatalf("redacted count = %d, want 256", cnt)
		}

		// Measure allocations per op across 5 iterations.
		const iters = 5
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		for i := 0; i < iters; i++ {
			_ = SanitizeCloudBody(body)
		}
		elapsed := time.Since(start)
		runtime.ReadMemStats(&after)

		bytesPerOp := (after.TotalAlloc - before.TotalAlloc) / iters
		// Without anchor deduplication this allocated ~27.76 MB/op; with
		// deduplicated anchor groups and bounded span coverage it stays <= ~1-2 MB/op
		// (allow generous headroom of 4 MiB for -race/GC variance while catching O(N*M)).
		const maxBytesPerOp = 4 << 20
		t.Logf("shared prefix 1024x256: %d B/op, %v/op", bytesPerOp, elapsed/iters)
		if bytesPerOp > maxBytesPerOp {
			t.Errorf("excessive allocations for 1024 shared-prefix secrets x 256 hits: %d B/op > %d B/op", bytesPerOp, maxBytesPerOp)
		}
	})

	// Self-overlapping prefix anchor (e.g. "AAAAAAAAAAAAAB" inside "AAAAAAAAAAAAAAB")
	// must still mask the full secret without leaving trailing secret bytes.
	t.Run("self_overlapping_prefix_secret_masked_in_full", func(t *testing.T) {
		isolateProcessSecrets(t)
		const sec = "AAAAAAAAAAAAAB"
		RegisterProcessSecret(sec)
		got := SanitizeCloudBody("err: AAAAAAAAAAAAAAB tail")
		if strings.Contains(got, "AAAA") || strings.Contains(got, "AB") {
			t.Fatalf("self-overlapping secret leaked: %q", got)
		}
		if got != "err: [REDACTED] tail" {
			t.Errorf("got %q, want %q", got, "err: [REDACTED] tail")
		}
	})
}

func BenchmarkSanitizeCloudBody_SharedPrefix(b *testing.B) {
	processSecretsMu.Lock()
	origProc, origProcSet := processSecrets, processSecretsSet
	origPin, origPinSet := pinnedSecrets, pinnedSecretsSet
	origShort, origShortSet := shortProcessSecrets, shortProcessSecretsSet
	origPinShort, origPinShortSet := pinnedShortSecrets, pinnedShortSecretsSet
	processSecrets, processSecretsSet = nil, map[string]struct{}{}
	pinnedSecrets, pinnedSecretsSet = nil, map[string]struct{}{}
	shortProcessSecrets, shortProcessSecretsSet = nil, map[string]struct{}{}
	pinnedShortSecrets, pinnedShortSecretsSet = nil, map[string]struct{}{}
	processSecretsMu.Unlock()
	b.Cleanup(func() {
		processSecretsMu.Lock()
		processSecrets, processSecretsSet = origProc, origProcSet
		pinnedSecrets, pinnedSecretsSet = origPin, origPinSet
		shortProcessSecrets, shortProcessSecretsSet = origShort, origShortSet
		pinnedShortSecrets, pinnedShortSecretsSet = origPinShort, origPinShortSet
		processSecretsMu.Unlock()
	})

	for i := 0; i < maxRegisteredSecrets; i++ {
		RegisterProcessSecret(fmt.Sprintf("budget-reg-secret-%05d-xyz", i))
	}
	const hit = "budget-reg-secret-shared"
	chunk := hit + " " + strings.Repeat("p", 256-len(hit)-1)
	body := strings.Repeat(chunk, 256)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = SanitizeCloudBody(body)
	}
}

func TestSanitizeCloudBody_ShortSecrets1To8AndJSONNumber(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })
	i18n.SetLang(i18n.EN)

	// Lengths 1, 2, 3, 4, 5 fail closed even inside a continuous free-text token.
	for _, sec := range []string{"Q", "Q2", "Q3!", "q4!z", "q5!zw"} {
		t.Run(fmt.Sprintf("short_len_%d_continuous_fail_closed", len(sec)), func(t *testing.T) {
			isolateProcessSecrets(t)
			PinProcessSecret(sec)

			payloads := []string{
				"prefix" + sec + "suffix",
				fmt.Sprintf(`{"message":"continuous%stext"}`, sec),
				"encoded" + url.QueryEscape(sec) + "tail",
			}
			for _, p := range payloads {
				got := SanitizeCloudBody(p)
				if strings.Contains(got, sec) {
					t.Errorf("leaked %d-byte secret %q in %q", len(sec), sec, got)
				}
				if got != bodyRedactedEN {
					t.Errorf("got %q, want %q for %q", got, bodyRedactedEN, p)
				}
			}

			// Non-secret control without the active short secret stays readable.
			ctrl := `{"message":"subnet not found"}`
			if got := SanitizeCloudBody(ctrl); got != ctrl {
				t.Errorf("non-secret control modified for %q: got %q, want %q", sec, got, ctrl)
			}
		})
	}

	// Lengths 6, 7, 8 mask exact values (including inside continuous free text).
	for _, sec := range []string{"z6!k9a", "z7!k9ab", "z8!k9abc"} {
		t.Run(fmt.Sprintf("exact_len_%d_continuous", len(sec)), func(t *testing.T) {
			isolateProcessSecrets(t)
			RegisterProcessSecret(sec)

			in := "prefix" + sec + "suffix"
			got := SanitizeCloudBody(in)
			if strings.Contains(got, sec) {
				t.Errorf("leaked %d-byte secret %q in %q", len(sec), sec, got)
			}
			if got != "prefix[REDACTED]suffix" {
				t.Errorf("got %q, want %q", got, "prefix[REDACTED]suffix")
			}
		})
	}

	// Numeric JSON scalar (json.Number): both >=6 digit and short 1..5 digit secrets.
	t.Run("json_number_scalar_exact_and_short", func(t *testing.T) {
		isolateProcessSecrets(t)
		const numSecret = "987654321"
		RegisterProcessSecret(numSecret)

		body := `{"detail":[{"input":987654321,"msg":"invalid"}],"echo":987654321,"arr":[987654321,42],"secret_key":555666777,"ok":42}`
		got := SanitizeCloudBody(body)
		for _, bad := range []string{numSecret, "555666777"} {
			if strings.Contains(got, bad) {
				t.Errorf("leaked numeric JSON scalar %q in %q", bad, got)
			}
		}
		if !strings.Contains(got, `"ok":42`) {
			t.Errorf("unrelated numeric field lost in %q", got)
		}
		if !json.Valid([]byte(got)) {
			t.Errorf("sanitized JSON is not valid: %q", got)
		}
	})

	t.Run("json_number_short_scalar_fails_closed", func(t *testing.T) {
		isolateProcessSecrets(t)
		PinProcessSecret("739")
		body := `{"detail":[{"msg":"invalid","other":739}]}`
		got := SanitizeCloudBody(body)
		if strings.Contains(got, "739") || got != bodyRedactedEN {
			t.Errorf("short numeric JSON scalar = %q, want %q", got, bodyRedactedEN)
		}
		ctrl := `{"detail":[{"msg":"invalid","other":42}]}`
		if got := SanitizeCloudBody(ctrl); got != ctrl {
			t.Errorf("unrelated numeric control modified: got %q, want %q", got, ctrl)
		}
	})

	// Extra secrets survive complete saturation of BOTH ephemeral (>1024) and pinned (>256) registries.
	t.Run("extra_secret_survives_both_fifo_overflows", func(t *testing.T) {
		isolateProcessSecrets(t)
		const activeSecret = "active-client-extra-secret-4242"
		PinProcessSecret(activeSecret)
		for i := 0; i < maxRegisteredSecrets+200; i++ {
			RegisterProcessSecret(fmt.Sprintf("overflow-ephemeral-tok-%05d", i))
		}
		for i := 0; i < maxPinnedSecrets+100; i++ {
			PinProcessSecret(fmt.Sprintf("overflow-pinned-secret-%05d", i))
		}
		got := SanitizeCloudBodyWithExtra(`{"message":"echo `+activeSecret+`"}`, activeSecret)
		if strings.Contains(got, activeSecret) {
			t.Fatalf("active extra secret leaked after both FIFO overflows: %q", got)
		}
		if !strings.Contains(got, "[REDACTED]") {
			t.Errorf("expected [REDACTED] in %q", got)
		}
	})
}

func TestSanitizeCloudBody_ExtractedCandidateOverflowFailClosed(t *testing.T) {
	isolateProcessSecrets(t)
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })
	i18n.SetLang(i18n.EN)

	buildSensitiveJSON := func(n int) (string, string) {
		items := make([]map[string]string, 0, n)
		var lastVal string
		for i := 1; i <= n; i++ {
			val := fmt.Sprintf("CAND-VAL-%04d-SECRET", i)
			lastVal = val
			items = append(items, map[string]string{"access_token": val})
		}
		payload := map[string]any{
			"items":   items,
			"message": "repeated in prose: " + lastVal,
		}
		b, _ := json.Marshal(payload)
		return string(b), lastVal
	}

	// 1. Exactly 64 distinct candidates: processed in place and 64th value masked in prose.
	t.Run("boundary_64_candidates_masked_in_place", func(t *testing.T) {
		body, last := buildSensitiveJSON(maxExtractedSecrets)
		got := SanitizeCloudBody(body)
		if strings.Contains(got, last) {
			t.Fatalf("64th candidate %q leaked in %q", last, got)
		}
		if IsOmittedBody(got) {
			t.Fatalf("64 candidates should not fail closed, got %q", got)
		}
		if !strings.Contains(got, "repeated in prose: [REDACTED]") {
			t.Errorf("64th candidate not redacted in prose: %q", got)
		}
	})

	// 2. 65 distinct candidates: fail-closed so 65th value cannot leak in free text.
	t.Run("overflow_65_candidates_fails_closed", func(t *testing.T) {
		body, last := buildSensitiveJSON(maxExtractedSecrets + 1)
		got := SanitizeCloudBody(body)
		if strings.Contains(got, last) {
			t.Fatalf("65th candidate %q leaked in %q", last, got)
		}
		if got != bodyOmittedGenEN {
			t.Errorf("65 candidates = %q, want %q", got, bodyOmittedGenEN)
		}
	})

	// 3. Plain-text path with 65 distinct Bearer tokens also fails closed.
	t.Run("plain_text_65_candidates_fails_closed", func(t *testing.T) {
		var b strings.Builder
		var last string
		for i := 1; i <= maxExtractedSecrets+1; i++ {
			tok := fmt.Sprintf("PLAIN-TOK-%04d-XYZ", i)
			last = tok
			fmt.Fprintf(&b, "Bearer %s; ", tok)
		}
		b.WriteString("bare=" + last)
		got := SanitizeCloudBody(b.String())
		if strings.Contains(got, last) {
			t.Fatalf("65th plain-text candidate %q leaked in %q", last, got)
		}
		if got != bodyOmittedGenEN {
			t.Errorf("65 plain-text candidates = %q, want %q", got, bodyOmittedGenEN)
		}
	})

	// 4. Non-secret control JSON with >65 ordinary fields is preserved intact.
	t.Run("control_over_65_ordinary_fields_preserved", func(t *testing.T) {
		obj := make(map[string]string, 80)
		for i := 1; i <= 80; i++ {
			obj[fmt.Sprintf("field_%03d", i)] = fmt.Sprintf("ordinary_value_%03d", i)
		}
		b, _ := json.Marshal(obj)
		body := string(b)
		got := SanitizeCloudBody(body)
		if IsOmittedBody(got) {
			t.Fatalf("ordinary 80-field JSON was falsely omitted: %q", got)
		}
		if got != body {
			t.Errorf("ordinary 80-field JSON unexpectedly modified")
		}
	})
}

func TestEchoesActiveSecret(t *testing.T) {
	const (
		envSecret   = "qa-dummy-sec-OnlyIAM"
		extraSecret = "qa-dummy-sec-OnlyS3"
		shortSecret = "ab"
		validUUID   = "4f1d2c3b-0000-4000-8000-00000000c0de"
	)
	t.Setenv("CLOUDRU_SECRET", envSecret)

	cases := []struct {
		name  string
		val   string
		extra []string
		want  bool
	}{
		{name: "empty", val: "", want: false},
		{name: "ordinary UUID preserved", val: validUUID, extra: []string{extraSecret}, want: false},
		{name: "ordinary short ID preserved", val: "srv-404", extra: []string{extraSecret}, want: false},
		{name: "exact env secret", val: envSecret, want: true},
		{name: "case-variant env secret", val: strings.ToUpper(envSecret), want: true},
		{name: "wrapped env secret", val: "req-" + envSecret + "-1", want: true},
		{name: "prefix of env secret", val: "qa-dummy-sec", want: true},
		{name: "shared leading prefix with different suffix", val: "qa-dummy-sec-hdr-403", want: true},
		{name: "extra secret exact", val: extraSecret, extra: []string{extraSecret}, want: true},
		{name: "extra secret prefix", val: "qa-dummy-sec-Only", extra: []string{extraSecret}, want: true},
		{name: "short secret exact", val: shortSecret, extra: []string{shortSecret}, want: true},
		{name: "short secret upper", val: strings.ToUpper(shortSecret), extra: []string{shortSecret}, want: true},
		{name: "short secret wrapped", val: "req-ab-1", extra: []string{shortSecret}, want: true},
		{name: "short secret wrapped upper", val: "REQ-AB-1", extra: []string{shortSecret}, want: true},
		{name: "jwt-like token", val: "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjMifQ.sig123456", want: true},
		{name: "UUID that itself is active secret", val: validUUID, extra: []string{validUUID}, want: true},
		{name: "independent UUID preserved alongside active UUID secret", val: validUUID, extra: []string{"9a8b7c6d-1111-4222-8333-444444444444"}, want: false},
		{name: "UUID sharing 12-byte leading prefix with active UUID secret", val: "4f1d2c3b-0000-4000-8000-00000000ffff", extra: []string{validUUID}, want: true},
		{name: "UUID sharing case-variant 12-byte leading prefix with active UUID secret", val: "4F1D2C3B-0000-4000-8000-00000000FFFF", extra: []string{validUUID}, want: true},
		{name: "UUID embedding 12-byte leading prefix of long active secret", val: "11111111-2222-4333-8444-deadbeef1234", extra: []string{"deadbeef12345678"}, want: true},
		{name: "UUID embedding case-variant 12-byte leading prefix of long active secret", val: "11111111-2222-4333-8444-deadbeef1234", extra: []string{"DEADBEEF12345678"}, want: true},
		{name: "UUID embedding 8-byte leading prefix of 10-byte active secret", val: "abcdef01-2222-4333-8444-555555555555", extra: []string{"abcdef0123"}, want: true},
		{name: "UUID embedding 7-byte leading prefix of 8-byte active secret", val: "11111111-2222-4333-8444-abcdef099999", extra: []string{"abcdef01"}, want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EchoesActiveSecret(tc.val, tc.extra...); got != tc.want {
				t.Errorf("EchoesActiveSecret(%q) = %v, want %v", tc.val, got, tc.want)
			}
		})
	}

	t.Run("rotated process secret prefix inside UUID", func(t *testing.T) {
		isolateProcessSecrets(t)
		const (
			rotatedUUIDSecret = "7a6b5c4d-1234-4567-89ab-000000001111"
			rotatedHexSecret  = "cafebabe98765432"
			independentUUID   = "12345678-0000-4000-8000-00000000abcd"
		)
		RegisterProcessSecret(rotatedUUIDSecret)
		RegisterProcessSecret(rotatedHexSecret)

		if EchoesActiveSecret(independentUUID) {
			t.Errorf("independent UUID %q was falsely flagged", independentUUID)
		}
		if got := SanitizeCloudIdentifier(independentUUID); got != independentUUID {
			t.Errorf("SanitizeCloudIdentifier(%q) = %q, want preserved", independentUUID, got)
		}
		for _, leaked := range []string{
			rotatedUUIDSecret,
			"7a6b5c4d-1234-4567-89ab-ffffffffffff",
			"11111111-2222-4333-8444-cafebabe9876",
		} {
			if !EchoesActiveSecret(leaked) {
				t.Errorf("EchoesActiveSecret(%q) = false, want true", leaked)
			}
			if got := SanitizeCloudIdentifier(leaked); got != redactedPlaceholder {
				t.Errorf("SanitizeCloudIdentifier(%q) = %q, want %q", leaked, got, redactedPlaceholder)
			}
		}
	})
}

func TestSanitizeCloudBody_TruncatedActiveSecretPrefixes(t *testing.T) {
	isolateProcessSecrets(t)
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })
	i18n.SetLang(i18n.EN)

	const (
		tok24     = "qa-dummy-tok-qwerty12345"
		tokPrefix = "qa-dummy-tok-qwert" // 18-char prefix
		s3Sec     = "qa-dummy-sec-OnlyS3+=/qa"
		med10     = "medSec10ab"
		med8      = "short8xy"
		num9      = "987654321"
	)
	RegisterProcessSecret(tok24)
	PinProcessSecret(s3Sec)
	RegisterProcessSecret(med10)
	RegisterProcessSecret(med8)
	RegisterProcessSecret(num9)
	t.Setenv("CLOUDRU_API_KEY", "public-key-id-123456:apiKeySecret987654")

	t.Run("full_18char_prefix_and_minus_one_plain_and_json", func(t *testing.T) {
		bodies := []struct {
			name   string
			in     string
			forbid []string
		}{
			{
				name:   "plain full and 18-char prefix",
				in:     fmt.Sprintf("echo %s %s", tok24, tokPrefix),
				forbid: []string{tok24, tokPrefix, "qa-dummy-tok"},
			},
			{
				name:   "plain secret minus last char",
				in:     "echo " + tok24[:len(tok24)-1],
				forbid: []string{tok24[:len(tok24)-1], "qa-dummy-tok"},
			},
			{
				name:   "json full and truncated prefixes",
				in:     fmt.Sprintf(`{"message":"echo %s | %s | %s"}`, tok24, tokPrefix, s3Sec[:len(s3Sec)-1]),
				forbid: []string{tok24, tokPrefix, "qa-dummy-tok", "qa-dummy-sec"},
			},
			{
				name:   "url and xml encoded truncated prefixes",
				in:     fmt.Sprintf(`<Error><Message>%s %s</Message></Error>`, url.QueryEscape(s3Sec[:18]), html.EscapeString(s3Sec[:len(s3Sec)-1])),
				forbid: []string{"qa-dummy-sec", "OnlyS3"},
			},
			{
				name:   "medium 10-byte and 8-byte minus-one prefixes",
				in:     fmt.Sprintf("echo %s %s %s", med10[:8], med10[:9], med8[:7]),
				forbid: []string{med10[:8], med8[:7]},
			},
			{
				name:   "numeric 9-digit minus-one prefix",
				in:     `{"echo":98765432,"ok":42}`,
				forbid: []string{"98765432"},
			},
			{
				name:   "api key secret prefix masked",
				in:     "echo apiKeySecret987",
				forbid: []string{"apiKeySecret"},
			},
		}
		for _, tc := range bodies {
			t.Run(tc.name, func(t *testing.T) {
				got := SanitizeCloudBody(tc.in)
				for _, bad := range tc.forbid {
					if strings.Contains(got, bad) {
						t.Errorf("leaked %q in %q", bad, got)
					}
				}
				if !strings.Contains(got, "[REDACTED]") {
					t.Errorf("expected [REDACTED] in %q", got)
				}
			})
		}
	})

	t.Run("non_secret_controls_untouched", func(t *testing.T) {
		controls := []string{
			`{"message":"subnet not found"}`,
			`{"message":"invalid parameter","request_id":"4f1d2c3b-0000-4000-8000-00000000b400"}`,
			`quota exceeded for vm (4f1d2c3b-0000-4000-8000-00000000c0de)`,
			`{"message":"key public-key-id-123456 is disabled"}`,
			`invalid Bearer token: expired`,
		}
		for _, ctrl := range controls {
			if got := SanitizeCloudBody(ctrl); got != ctrl {
				t.Errorf("non-secret control modified:\nwant: %q\ngot:  %q", ctrl, got)
			}
		}
	})
}

func TestSanitizeCloudBody_MasksGenericSecretAssignments(t *testing.T) {
	isolateProcessSecrets(t)
	in := `upstream rejected Bearer tok-secret-9001 password=my-pass-1234 secret="top-secret-5678" token=raw-tok-4321 api_key=key-val-8765 api-key=dash-key-9999`
	got := SanitizeCloudBody(in)
	for _, leak := range []string{"tok-secret-9001", "my-pass-1234", "top-secret-5678", "raw-tok-4321", "key-val-8765", "dash-key-9999"} {
		if strings.Contains(got, leak) {
			t.Errorf("leaked %q in sanitized output: %q", leak, got)
		}
	}
	for _, want := range []string{"Bearer [REDACTED]", "password=[REDACTED]", `secret="[REDACTED]"`, "token=[REDACTED]", "api_key=[REDACTED]", "api-key=[REDACTED]"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in sanitized output: %q", want, got)
		}
	}
	jsonIn := `{"password":"json-pass-1234","secret":"json-secret-5678","message":"failed"}`
	jsonGot := SanitizeCloudBody(jsonIn)
	for _, leak := range []string{"json-pass-1234", "json-secret-5678"} {
		if strings.Contains(jsonGot, leak) {
			t.Errorf("leaked JSON secret %q in %q", leak, jsonGot)
		}
	}
}

func TestSanitizeCloudBody_GenericSecretAssignmentsAndNestedJSON(t *testing.T) {
	const (
		secVal = "synth-secret-val-918273"
		tokVal = "synth-token-val-465748"
		pwdVal = "synth-pass-val-392019"
	)

	cases := []struct {
		name string
		in   string
	}{
		{
			name: "plain_key_value_assignments",
			in:   fmt.Sprintf("upstream rejected secret=%s token=%s password=%s", secVal, tokVal, pwdVal),
		},
		{
			name: "quoted_key_value_assignments",
			in:   fmt.Sprintf(`failed: secret="%s" token='%s' password="%s"`, secVal, tokVal, pwdVal),
		},
		{
			name: "nested_json_in_message_field",
			in:   fmt.Sprintf(`{"error":{"code":13,"message":"{\"password\":\"%s\",\"secret\":\"%s\",\"token\":\"%s\"}"}}`, pwdVal, secVal, tokVal),
		},
		{
			name: "prefixed_embedded_json_in_message_field",
			in:   fmt.Sprintf(`{"error":{"code":13,"message":"upstream failed: {\"password\":\"%s\",\"secret\":\"%s\",\"token\":\"%s\"}"}}`, pwdVal, secVal, tokVal),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeCloudBody(tc.in)
			for _, bad := range []string{secVal, tokVal, pwdVal} {
				if strings.Contains(got, bad) {
					t.Errorf("leaked %q in %q", bad, got)
				}
			}
			if !strings.Contains(got, "[REDACTED]") {
				t.Errorf("expected [REDACTED] in %q", got)
			}
		})
	}
}

func TestSanitizeCloudRecord_PublicCertificate(t *testing.T) {
	isolateProcessSecrets(t)
	const cert = "-----BEGIN CERTIFICATE-----\nY2VydA==\n-----END CERTIFICATE-----"
	type version struct {
		Certificate string `json:"certificate"`
		Note        string `json:"note"`
	}
	clean, ok := SanitizeCloudRecord(version{
		Certificate: cert,
		Note:        "Bearer fixture-bearer client_secret=fixture-client https://example.invalid/?password=fixture-pass&token=fixture-token\n-----BEGIN PRIVATE KEY-----\nfixture-pem\n-----END PRIVATE KEY-----\nfixture-active",
	}, "fixture-active")
	if !ok || clean.Certificate != cert || strings.Contains(clean.Note, "fixture-") || !strings.Contains(clean.Note, "[REDACTED]") {
		t.Errorf("unexpected sanitized certificate: %#v (ok=%t)", clean, ok)
	}
	if v, ok := SanitizeCloudRecord(version{Certificate: cert, Note: strings.Repeat("x", maxSanitizeBodyBytes)}); ok || v != (version{}) {
		t.Fatal("an oversized record must fail closed")
	}
}

func TestSanitizeCloudReceipt_PreservesFailureOnOverflow(t *testing.T) {
	isolateProcessSecrets(t)
	const id = "00000000-0000-4000-8000-000000000221"
	m := map[string]any{"id": id, "done": true, "description": strings.Repeat("x", maxSanitizeBodyBytes)}
	for _, tc := range []struct {
		errors any
		failed bool
	}{
		{nil, false}, {"", false}, {"  ", false}, {map[string]any{}, false}, {[]any{}, false},
		{"failed", true}, {map[string]any{"code": 0}, true}, {[]any{nil}, true}, {42, true},
	} {
		m["errors"] = tc.errors
		clean := SanitizeCloudReceipt(m)
		if clean["id"] != id || clean["done"] != true || clean["description"] != nil || (clean["errors"] != nil) != tc.failed || tc.failed && clean["errors"] != bodyRedacted() {
			t.Errorf("errors=%#v: unexpected fallback %#v", tc.errors, clean)
		}
	}
}

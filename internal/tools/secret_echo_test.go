// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/shatim-ops/evo-cli/internal/auth"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/secretsent"
)

// A call that sent the cloud a value that may be a secret (secretsent: a
// cloud-init template, the env of an app, the metadata of a VM) is refused
// by class, as a secret write is: the service's text, which may echo the
// value in any form, is not shown; the fields of the answer that are evo's
// stay as they are. A call that sent none keeps the service's text (Астра
// #2257; «Риск», conclusion 328; the audit of 1.9 rc.1, A19-2, #2419).
func TestSecretWriteAnswer_ACallThatSentASecret(t *testing.T) {
	refusal := toJSON(map[string]any{"status": "error", "reason": "API_ERROR", apiStatusField: 400,
		"error": "create image: invalid body: password: P@ss12345", "hint": "evo's hint", "_untrusted": []string{"error"},
		"details": map[string]any{"cause": "quota", "platform_code": "P@ss12345_quota_exceeded"}})
	sent := secretsent.Watch(context.Background())
	secretsent.Mark(sent)
	got := secretWriteAnswer(sent, "image_create", map[string]any{"user_data_template": "#cloud-config\npassword: P@ss12345"}, refusal, true)
	var m map[string]any
	_ = json.Unmarshal([]byte(got), &m)
	if d, _ := m["details"].(map[string]any); strings.Contains(got, "P@ss") || m["reason"] != "API_ERROR" || m["status"] != "error" || m["hint"] != "evo's hint" || d["cause"] != "quota" {
		t.Errorf("a refusal of a call that sent a secret: %s; want the class, the cause evo names, no text of the service", got)
	}
	if plain := secretWriteAnswer(secretsent.Watch(context.Background()), "image_create", map[string]any{"name": "img"}, refusal, true); plain != refusal {
		t.Errorf("a call that sent no secret lost the service's text: %s", plain)
	}
	ok := toJSON(map[string]any{"status": "building", "image": map[string]any{"id": "i-1"}})
	if got := secretWriteAnswer(sent, "image_create", map[string]any{"user_data_template": "x"}, ok, false); got != ok {
		t.Errorf("a success changed: %s", got)
	}
}

func TestSecretWriteAnswer_HTTP408UsesNeutralTimeoutPhrasing(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })

	for _, tc := range []struct {
		lang       string
		wantErrSub string
		wantHint   string
		forbid     []string
	}{
		{
			lang:       i18n.EN,
			wantErrSub: "provision timed out, outcome is unknown (API_ERROR, HTTP 408): the service's text is not shown, the call carried a secret",
			wantHint:   "outcome is unknown",
			forbid:     []string{"refused", "rejected", "Отказ", "отклонил запрос", "P@ss12345"},
		},
		{
			lang:       i18n.RU,
			wantErrSub: "Таймаут provision, исход неизвестен (API_ERROR, HTTP 408): текст сервиса не показан — вызов нёс секрет",
			wantHint:   "исход операции неизвестен",
			forbid:     []string{"Отказ", "отклонил запрос", "refused", "rejected", "P@ss12345"},
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			raw := toJSON(map[string]any{
				"status":       "error",
				"reason":       clierrors.CodeAPIError,
				apiStatusField: http.StatusRequestTimeout,
				"error":        "provision failed: password P@ss12345",
				"hint":         clierrors.RequestTimeoutHint(),
				"access_file":  "vm-access/test-access-id",
				"_untrusted":   []string{"error"},
			})
			sent := secretsent.Watch(context.Background())
			secretsent.Mark(sent)
			got := secretWriteAnswer(sent, "provision", map[string]any{"name": "vm"}, raw, true)
			var m map[string]any
			if err := json.Unmarshal([]byte(got), &m); err != nil {
				t.Fatalf("invalid JSON: %v (%s)", err, got)
			}
			errText, _ := m["error"].(string)
			hintText, _ := m["hint"].(string)
			if errText != tc.wantErrSub {
				t.Errorf("error = %q, want %q", errText, tc.wantErrSub)
			}
			if !strings.Contains(hintText, tc.wantHint) {
				t.Errorf("hint = %q, want substring %q", hintText, tc.wantHint)
			}
			if af, _ := m["access_file"].(string); af != "vm-access/test-access-id" {
				t.Errorf("access_file = %q, want %q", af, "vm-access/test-access-id")
			}
			for _, bad := range tc.forbid {
				if strings.Contains(got, bad) {
					t.Errorf("HTTP 408 secretWriteAnswer must not contain %q in: %s", bad, got)
				}
			}
		})
	}
}

func TestUnknownVMCreateError_HTTP408MessageAndHint(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })

	for _, tc := range []struct {
		lang       string
		wantMsg    []string
		wantHint   []string
		forbidBoth []string
	}{
		{
			lang:       i18n.EN,
			wantMsg:    []string{"timed out", "408", "outcome is unknown"},
			wantHint:   []string{"408", "outcome is unknown", "VM list", "Cloud.ru", "before retrying"},
			forbidBoth: []string{"refused", "rejected", "отклонил запрос", "Отказ"},
		},
		{
			lang:       i18n.RU,
			wantMsg:    []string{"таймаут", "408", "результат создания ВМ неизвестен"},
			wantHint:   []string{"408", "исход операции неизвестен", "список ВМ", "Cloud.ru"},
			forbidBoth: []string{"refused", "rejected", "отклонил запрос", "Отказ"},
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			rawErr := &provision.StatusError{Status: http.StatusRequestTimeout, Body: "gateway timeout"}
			for name, got := range map[string]error{
				"unknownVMCreateError": unknownVMCreateError(rawErr),
				"vmCreateError_secret": vmCreateError(rawErr, true),
			} {
				reason, msg, hint := errReason(got, nil)
				if reason != clierrors.CodeAPIError {
					t.Errorf("%s: reason = %q, want %q", name, reason, clierrors.CodeAPIError)
				}
				if st := apiStatus(got); st != http.StatusRequestTimeout {
					t.Errorf("%s: apiStatus = %d, want 408", name, st)
				}
				for _, sub := range tc.wantMsg {
					if !strings.Contains(strings.ToLower(msg), strings.ToLower(sub)) {
						t.Errorf("%s: message = %q, want substring %q", name, msg, sub)
					}
				}
				for _, sub := range tc.wantHint {
					if !strings.Contains(strings.ToLower(hint), strings.ToLower(sub)) {
						t.Errorf("%s: hint = %q, want substring %q", name, hint, sub)
					}
				}
				for _, bad := range tc.forbidBoth {
					if strings.Contains(msg+"\n"+hint, bad) {
						t.Errorf("%s: must not contain %q in msg=%q hint=%q", name, bad, msg, hint)
					}
				}
			}
		})
	}
}

type staticAdminToken string

func (t staticAdminToken) Token(context.Context) (auth.Token, error) {
	return auth.Token{Value: string(t)}, nil
}

type adminRTFunc func(*http.Request) (*http.Response, error)

func (f adminRTFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func tokenGETRaw(ctx context.Context, tp auth.TokenProvider, rawurl string) ([]byte, int, error) {
	data, status, _, err := tokenGETRawWithAuth(ctx, tp, rawurl)
	return data, status, err
}

func adminStatusError(status int, data []byte) error {
	return adminStatusErrorWithAuth(status, data)
}

func TestTokenGETRaw_AdminErrorBodyBoundedAndFailClosed(t *testing.T) {
	oldLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(oldLang) })
	i18n.SetLang(i18n.EN)

	const secret = "ADMIN-BOUNDARY-HALF1-HALF2-5566"
	const firstHalf = "ADMIN-BOUNDARY-HALF1"

	// 1. > 64 KiB error body with secret straddling the 64 KiB boundary fails closed.
	t.Run("oversized_64k_boundary_fails_closed", func(t *testing.T) {
		oldBase := httpretry.DefaultBase
		httpretry.DefaultBase = adminRTFunc(func(req *http.Request) (*http.Response, error) {
			pad := maxAdminErrorBody - len(firstHalf)
			body := strings.Repeat("x", pad) + secret + "tail"
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Header:     http.Header{"Content-Type": {"text/plain"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		})
		t.Cleanup(func() { httpretry.DefaultBase = oldBase })

		data, status, err := tokenGETRaw(context.Background(), staticAdminToken(secret), "https://iam.api.cloud.ru/api/v2/serviceAccounts")
		if err != nil {
			t.Fatalf("unexpected transport err: %v", err)
		}
		if status != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", status)
		}
		apiErr := adminStatusError(status, data)
		if strings.Contains(apiErr.Error(), firstHalf) || strings.Contains(apiErr.Error(), secret) {
			t.Fatalf("adminStatusError leaked boundary secret: %q", apiErr.Error())
		}
		if !strings.Contains(apiErr.Error(), "HTTP 500") {
			t.Errorf("lost HTTP status 500 in %q", apiErr.Error())
		}
	})

	// 2. Partial read error on error body fails closed.
	t.Run("partial_read_error_fails_closed", func(t *testing.T) {
		oldBase := httpretry.DefaultBase
		httpretry.DefaultBase = adminRTFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"Content-Type": {"text/plain"}},
				Body: io.NopCloser(io.MultiReader(
					strings.NewReader("denied: "+firstHalf),
					iotest.ErrReader(io.ErrUnexpectedEOF),
				)),
				Request: req,
			}, nil
		})
		t.Cleanup(func() { httpretry.DefaultBase = oldBase })

		data, status, err := tokenGETRaw(context.Background(), staticAdminToken(secret), "https://iam.api.cloud.ru/api/v2/serviceAccounts")
		if err != nil {
			t.Fatalf("unexpected transport err: %v", err)
		}
		if status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", status)
		}
		apiErr := adminStatusError(status, data)
		if strings.Contains(apiErr.Error(), firstHalf) || strings.Contains(apiErr.Error(), secret) {
			t.Fatalf("adminStatusError leaked partial secret: %q", apiErr.Error())
		}
		if !strings.Contains(apiErr.Error(), "HTTP 403") {
			t.Errorf("lost HTTP status 403 in %q", apiErr.Error())
		}
	})
}

type synthTimeoutNetErr struct {
	msg   string
	cause error
}

func (e *synthTimeoutNetErr) Error() string   { return e.msg }
func (e *synthTimeoutNetErr) Timeout() bool   { return true }
func (e *synthTimeoutNetErr) Temporary() bool { return true }
func (e *synthTimeoutNetErr) Unwrap() error   { return e.cause }

func TestErrAnswer_TransportNetworkHintNeverLeaksSecret(t *testing.T) {
	oldLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(oldLang) })
	i18n.SetLang(i18n.EN)

	const secret = "TOOLS-NETHINT-SECRET-445566"
	clierrors.RegisterProcessSecret(secret)

	netErr := &url.Error{
		Op:  "Get",
		URL: "https://s3.cloud.ru/",
		Err: &net.OpError{
			Op:  "proxyconnect",
			Net: "tcp",
			Err: &synthTimeoutNetErr{
				msg:   "proxy connect failed with secret " + secret + ": i/o timeout",
				cause: context.DeadlineExceeded,
			},
		},
	}
	wrapped := fmt.Errorf("list buckets: %w", netErr)

	// Verify classification still works.
	if !errors.Is(wrapped, context.DeadlineExceeded) {
		t.Fatalf("errors.Is(DeadlineExceeded) = false")
	}
	var ne net.Error
	if !errors.As(wrapped, &ne) || !ne.Timeout() {
		t.Fatalf("errors.As(net.Error) failed")
	}

	raw := errAnswer(wrapped, nil)
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("errAnswer not JSON: %v (%s)", err, raw)
	}
	hint, _ := out["hint"].(string)
	if hint == "" {
		t.Fatalf("expected non-empty hint in %s", raw)
	}
	if strings.Contains(hint, secret) {
		t.Fatalf("errAnswer hint leaked secret %q: %s", secret, raw)
	}
	if !strings.Contains(hint, "NO_PROXY") {
		t.Errorf("errAnswer hint lost proxy guidance: %q", hint)
	}
}

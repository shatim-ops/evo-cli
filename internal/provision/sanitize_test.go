// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"testing/iotest"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestComputeRequest_MasksReflectedSecretsAcrossStatuses(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })
	i18n.SetLang(i18n.EN)

	const (
		bearerMarker = "compute-bearer-marker-987654321"
		secretMarker = "compute-secret-marker-123456789"
		pemMarker    = "synthetic-pem-data"
	)
	t.Setenv("CLOUDRU_SECRET", secretMarker)

	cases := []struct {
		name       string
		status     int
		body       string
		wantCode   string
		wantExit   int
		wantSub    []string
		wantHintNE bool
	}{
		{
			name:     "400 with unregistered private key",
			status:   http.StatusBadRequest,
			body:     "invalid -----BEGIN RSA PRIVATE KEY-----\n" + pemMarker + "\n-----END RSA PRIVATE KEY----- rejected",
			wantCode: clierrors.CodeAPIError,
			wantExit: clierrors.ExitAPI,
			wantSub:  []string{"400", "invalid [REDACTED] rejected"},
		},
		{
			name:       "403 with bearer and secret",
			status:     http.StatusForbidden,
			body:       fmt.Sprintf(`{"message":"denied for Authorization: Bearer %s and CLOUDRU_SECRET=%s (%s)"}`, bearerMarker, secretMarker, bearerMarker),
			wantCode:   clierrors.CodeAuthFailed,
			wantExit:   clierrors.ExitAuth,
			wantSub:    []string{"403", "Bearer [REDACTED]", "CLOUDRU_SECRET=[REDACTED]"},
			wantHintNE: true,
		},
		{
			name:       "408 request timeout with reflected secrets",
			status:     http.StatusRequestTimeout,
			body:       fmt.Sprintf(`{"message":"timeout while checking Bearer %s for %s"}`, bearerMarker, secretMarker),
			wantCode:   clierrors.CodeAPIError,
			wantExit:   clierrors.ExitAPI,
			wantSub:    []string{"408", "Bearer [REDACTED]", "[REDACTED]"},
			wantHintNE: true,
		},
		{
			name:       "422 validation detail.input",
			status:     http.StatusUnprocessableEntity,
			body:       fmt.Sprintf(`{"detail":[{"type":"value_error","loc":["body","name"],"msg":"invalid name for %s","input":{"auth":"Bearer %s","secret":"%s"}}]}`, secretMarker, bearerMarker, secretMarker),
			wantCode:   clierrors.CodeAPIError,
			wantExit:   clierrors.ExitAPI,
			wantSub:    []string{"422", `"type":"value_error"`, `"loc":["body","name"]`, `"input":"[REDACTED]"`},
			wantHintNE: true,
		},
		{
			name:       "503 service unavailable with bare token and secret",
			status:     http.StatusServiceUnavailable,
			body:       fmt.Sprintf("gateway failed: %s / %s", bearerMarker, secretMarker),
			wantCode:   clierrors.CodeAPIError,
			wantExit:   clierrors.ExitAPI,
			wantSub:    []string{"503", "[REDACTED]"},
			wantHintNE: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			defer srv.Close()
			adapter.SetToken(bearerMarker)

			_, err := adapter.GetVM(context.Background(), "00000000-0000-4000-8000-000000000001")
			if err == nil {
				t.Fatalf("expected error for HTTP %d, got nil", tc.status)
			}

			var ce *clierrors.CLIError
			if !errors.As(err, &ce) {
				t.Fatalf("expected *CLIError, got %T: %v", err, err)
			}
			if ce.Code != tc.wantCode {
				t.Errorf("Code = %q, want %q", ce.Code, tc.wantCode)
			}
			if got := clierrors.ExitCode(err); got != tc.wantExit {
				t.Errorf("ExitCode = %d, want %d", got, tc.wantExit)
			}
			if got := HTTPStatus(err); got != tc.status {
				t.Errorf("HTTPStatus = %d, want %d", got, tc.status)
			}
			if tc.wantHintNE && strings.TrimSpace(ce.Hint) == "" {
				t.Errorf("expected non-empty hint for HTTP %d", tc.status)
			}

			var se *StatusError
			if !errors.As(err, &se) {
				t.Fatalf("expected wrapped *StatusError, got %v", err)
			}

			allText := err.Error() + "\n" + ce.Hint + "\n" + se.Body + "\n" + se.Error()
			for _, bad := range []string{bearerMarker, secretMarker, pemMarker} {
				if strings.Contains(allText, bad) {
					t.Errorf("leaked secret marker %q in:\n%s", bad, allText)
				}
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(allText, sub) {
					t.Errorf("missing expected %q in:\n%s", sub, allText)
				}
			}

			if tc.status == http.StatusUnprocessableEntity {
				var parsed map[string]any
				if jerr := json.Unmarshal([]byte(se.Body), &parsed); jerr != nil {
					t.Errorf("422 StatusError.Body should remain valid JSON: %v (%q)", jerr, se.Body)
				}
			}
		})
	}
}

func TestStatusError_LiteralSanitizesOnError(t *testing.T) {
	const marker = "status-literal-bearer-marker-55555"
	se := &StatusError{Status: 422, Body: "Authorization: Bearer " + marker}
	got := se.Error()
	if strings.Contains(got, marker) {
		t.Fatalf("StatusError.Error() leaked marker: %q", got)
	}
	if got != "HTTP 422: Authorization: Bearer [REDACTED]" {
		t.Errorf("Error() = %q", got)
	}
}

func TestComputeRequest_HTTP408MutatingReturnsUnknownOutcomeHint(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })

	for _, lang := range []struct {
		code       string
		wantMsgSub []string
		wantSub    string
		forbidHint string
	}{
		{code: i18n.EN, wantMsgSub: []string{"timed out", "408"}, wantSub: "outcome is unknown", forbidHint: "Cloud.ru rejected the request"},
		{code: i18n.RU, wantMsgSub: []string{"таймаут", "408"}, wantSub: "исход операции неизвестен", forbidHint: "Cloud.ru отклонил запрос"},
	} {
		t.Run(lang.code, func(t *testing.T) {
			i18n.SetLang(lang.code)
			srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusRequestTimeout)
				_, _ = w.Write([]byte(`{"message":"upstream slow"}`))
			})
			defer srv.Close()

			_, errCreate := adapter.CreateVM(context.Background(), CreateVMRequest{Name: "vm-timeout"})
			errDelete := adapter.DeleteDisk(context.Background(), "00000000-0000-4000-8000-000000000000", "00000000-0000-4000-8000-000000000001")

			for _, item := range []struct {
				op  string
				err error
			}{
				{op: "POST CreateVM", err: errCreate},
				{op: "DELETE DeleteDisk", err: errDelete},
			} {
				if item.err == nil {
					t.Fatalf("%s: expected 408 error, got nil", item.op)
				}
				var ce *clierrors.CLIError
				if !errors.As(item.err, &ce) {
					t.Fatalf("%s: expected *CLIError, got %T", item.op, item.err)
				}
				if got := HTTPStatus(item.err); got != http.StatusRequestTimeout {
					t.Errorf("%s: HTTPStatus = %d, want 408", item.op, got)
				}
				for _, sub := range lang.wantMsgSub {
					if !strings.Contains(strings.ToLower(ce.Message), strings.ToLower(sub)) {
						t.Errorf("%s: Message = %q, want substring %q", item.op, ce.Message, sub)
					}
				}
				if !strings.Contains(ce.Hint, lang.wantSub) {
					t.Errorf("%s: Hint = %q, want substring %q", item.op, ce.Hint, lang.wantSub)
				}
				if strings.Contains(ce.Hint, lang.forbidHint) {
					t.Errorf("%s: Hint must not claim rejection: %q", item.op, ce.Hint)
				}
			}
		})
	}
}

func TestReadErrorBody_FailClosedOnOversizedBoundaryAndReadError(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })
	i18n.SetLang(i18n.EN)

	const secret = "BOUNDARY-SECRET-HALF1-HALF2-9988"
	const firstHalf = "BOUNDARY-SECRET-HALF1"
	clierrors.PinProcessSecret(secret)

	// 1. Body > 64 KiB with the secret split across the 64 KiB boundary.
	t.Run("secret straddling 64 KiB boundary fails closed", func(t *testing.T) {
		ctx := httpretry.TraceRequests(httpretry.Operation(context.Background()))
		var sentReqID string
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			sentReqID = req.Header.Get(httpretry.RequestIDHeader)
			pad := maxErrorBody - len(firstHalf)
			body := strings.Repeat("x", pad) + secret + "tail"
			return &http.Response{
				StatusCode: http.StatusUnprocessableEntity,
				Header:     http.Header{"Content-Type": {"text/plain"}, httpretry.RequestIDHeader: {sentReqID}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		})
		adapter := NewCloudRuAdapter(&http.Client{Transport: httpretry.UserAgent(rt)}, "https://compute.example.invalid")
		adapter.SetToken("test-token-boundary")

		_, err := adapter.GetVM(ctx, "00000000-0000-4000-8000-000000000001")
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if got := HTTPStatus(err); got != http.StatusUnprocessableEntity {
			t.Errorf("HTTPStatus = %d, want 422", got)
		}
		if f, ok := httpretry.FailedRequest(ctx, http.StatusUnprocessableEntity); !ok || f.Sent == "" || f.Sent != sentReqID {
			t.Errorf("X-Request-Id lost: got (%+v, %v), want %q", f, ok, sentReqID)
		}
		var se *StatusError
		if !errors.As(err, &se) {
			t.Fatalf("expected *StatusError, got %v", err)
		}
		all := err.Error() + "\n" + se.Body
		if strings.Contains(all, firstHalf) || strings.Contains(all, secret) {
			t.Fatalf("leaked split boundary secret in: %s", all)
		}
		if !strings.Contains(all, clierrors.OmittedBodyTooLarge()) {
			t.Errorf("expected omitted-too-large placeholder in: %s", all)
		}
	})

	// 2. Reader fails after emitting partial bytes containing a secret.
	t.Run("read error after partial secret bytes fails closed", func(t *testing.T) {
		ctx := httpretry.TraceRequests(httpretry.Operation(context.Background()))
		var sentReqID string
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			sentReqID = req.Header.Get(httpretry.RequestIDHeader)
			partial := io.MultiReader(
				strings.NewReader("partial failure: "+firstHalf),
				iotest.ErrReader(io.ErrUnexpectedEOF),
			)
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"Content-Type": {"text/plain"}, httpretry.RequestIDHeader: {sentReqID}},
				Body:       io.NopCloser(partial),
				Request:    req,
			}, nil
		})
		adapter := NewCloudRuAdapter(&http.Client{Transport: httpretry.UserAgent(rt)}, "https://compute.example.invalid")
		adapter.SetToken("test-token-readerr")

		_, err := adapter.GetVM(ctx, "00000000-0000-4000-8000-000000000001")
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if got := HTTPStatus(err); got != http.StatusForbidden {
			t.Errorf("HTTPStatus = %d, want 403", got)
		}
		if f, ok := httpretry.FailedRequest(ctx, http.StatusForbidden); !ok || f.Sent == "" || f.Sent != sentReqID {
			t.Errorf("X-Request-Id lost: got (%+v, %v), want %q", f, ok, sentReqID)
		}
		var se *StatusError
		if !errors.As(err, &se) {
			t.Fatalf("expected *StatusError, got %v", err)
		}
		all := err.Error() + "\n" + se.Body
		if strings.Contains(all, firstHalf) || strings.Contains(all, secret) {
			t.Fatalf("leaked partial secret on read error in: %s", all)
		}
		if !strings.Contains(all, clierrors.OmittedBodyIncomplete()) {
			t.Errorf("expected omitted-incomplete placeholder in: %s", all)
		}
	})
}

func TestComputeAdapter_SetTokenSurvivesBothFIFOOverflows(t *testing.T) {
	// Overflow in a child so later tests never inherit the full secret tables.
	const child = "EVO_TEST_SECRET_CHILD"
	if os.Getenv(child) != t.Name() {
		cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
		cmd.Env = append(os.Environ(), child+"="+t.Name())
		if testing.Verbose() {
			cmd.Args = append(cmd.Args, "-test.v")
		}
		output, err := cmd.CombinedOutput()
		out := string(output)
		if err != nil || strings.Contains(out, "no tests to run") || !strings.Contains(out, "PASS") {
			t.Fatalf("isolated %s failed (%v):\n%s", t.Name(), err, out)
		}
		if testing.Verbose() {
			t.Log(out)
		}
		return
	}

	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })
	i18n.SetLang(i18n.EN)

	const fallbackToken = "compute-settoken-fallback-998877"
	srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprintf(w, `{"message":"echo %s in compute error"}`, fallbackToken)
	})
	defer srv.Close()

	adapter.SetToken(fallbackToken)
	// Overflow BOTH ephemeral (>1024) and pinned (>256) global registries after SetToken.
	for i := 0; i < 1200; i++ {
		clierrors.RegisterProcessSecret(fmt.Sprintf("compute-ephemeral-overflow-%05d", i))
	}
	for i := 0; i < 320; i++ {
		clierrors.PinProcessSecret(fmt.Sprintf("compute-pinned-overflow-%05d", i))
	}

	_, err := adapter.GetVM(context.Background(), "00000000-0000-4000-8000-000000000001")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if strings.Contains(err.Error(), fallbackToken) {
		t.Fatalf("Compute SetToken leaked after overflowing both global registries: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Errorf("expected [REDACTED] in %q", err.Error())
	}
}

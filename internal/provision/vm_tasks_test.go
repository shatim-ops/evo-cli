// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestVMTasksRateLimitedKeepsHint(t *testing.T) {
	const secret = "private-task-identity"
	check := func(t *testing.T, err error, wantStatus int) {
		t.Helper()
		var ce *clierrors.CLIError
		if !errors.As(err, &ce) {
			t.Fatalf("expected *clierrors.CLIError, got %T: %v", err, err)
		}
		if ce.Code != clierrors.CodeAPIRateLimited || ce.Hint == "" || ce.Hint != hintRateLimited() {
			t.Fatalf("code=%q hint=%q, want %q / %q", ce.Code, ce.Hint, clierrors.CodeAPIRateLimited, hintRateLimited())
		}
		if HTTPStatus(err) != wantStatus {
			t.Fatalf("status=%d, want %d", HTTPStatus(err), wantStatus)
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(ce.Hint, secret) {
			t.Fatalf("rate-limit error leaked response body: err=%q hint=%q", err.Error(), ce.Hint)
		}
	}

	for _, tc := range []struct {
		name         string
		wrap         func(context.Context) context.Context
		wantAttempts int32
		wantStatus   int
	}{
		{"after retries", func(ctx context.Context) context.Context { return ctx }, int32(httpretry.MaxRetries + 1), http.StatusTooManyRequests},
		{"single attempt", httpretry.Once, 1, http.StatusTooManyRequests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/tasks" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprintf(w, `{"message":%q}`, secret)
			})
			defer srv.Close()

			page, err := adapter.VMTasks(tc.wrap(t.Context()), "proj-1", "00000000-0000-4000-8000-000000000001", 0, 100)
			if page != nil || err == nil {
				t.Fatalf("page=%v err=%v, want rate-limit error", page, err)
			}
			if got := attempts.Load(); got != tc.wantAttempts {
				t.Fatalf("attempts=%d, want %d", got, tc.wantAttempts)
			}
			check(t, err, tc.wantStatus)
		})
	}

	t.Run("without http status", func(t *testing.T) {
		err := vmTasksError(clierrors.New(clierrors.CodeAPIRateLimited, secret, ""))
		check(t, err, 0)
	})
}

func TestVMTasksHTTP408PreservesTimeoutHint(t *testing.T) {
	old := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(old) })

	const secret = "private-408-task-identity"
	for _, tc := range []struct {
		lang        string
		wantMsgSub  []string
		wantHintSub string
		forbid      []string
	}{
		{lang: i18n.EN, wantMsgSub: []string{"timed out", "408"}, wantHintSub: "outcome is unknown", forbid: []string{"refused", "rejected", "отклонил запрос", "Отказ"}},
		{lang: i18n.RU, wantMsgSub: []string{"таймаут", "408"}, wantHintSub: "исход операции неизвестен", forbid: []string{"отклонил запрос", "Отказ", "refused", "rejected"}},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusRequestTimeout)
				fmt.Fprintf(w, `{"message":%q}`, secret)
			})
			defer srv.Close()

			page, err := adapter.VMTasks(t.Context(), "proj-1", "00000000-0000-4000-8000-000000000001", 0, 100)
			if page != nil || err == nil {
				t.Fatalf("page=%v err=%v, want 408 error", page, err)
			}
			var ce *clierrors.CLIError
			if !errors.As(err, &ce) {
				t.Fatalf("expected *CLIError, got %T (%v)", err, err)
			}
			if HTTPStatus(err) != http.StatusRequestTimeout {
				t.Errorf("HTTPStatus = %d, want 408", HTTPStatus(err))
			}
			for _, sub := range tc.wantMsgSub {
				if !strings.Contains(strings.ToLower(ce.Message), strings.ToLower(sub)) {
					t.Errorf("Message = %q, want substring %q", ce.Message, sub)
				}
			}
			if ce.Hint != clierrors.RequestTimeoutHint() || !strings.Contains(ce.Hint, tc.wantHintSub) {
				t.Errorf("Hint = %q, want %q", ce.Hint, clierrors.RequestTimeoutHint())
			}
			full := ce.Message + "\n" + ce.Hint + "\n" + err.Error()
			if strings.Contains(full, secret) {
				t.Errorf("408 vmTasksError leaked body %q in:\n%s", secret, full)
			}
			for _, bad := range tc.forbid {
				if strings.Contains(full, bad) {
					t.Errorf("408 vmTasksError must not contain %q in:\n%s", bad, full)
				}
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestVMTasksBodyErrorsAndBoundaries(t *testing.T) {
	const (
		project = "proj-1"
		vm      = "00000000-0000-4000-8000-000000000001"
		maxBody = 4 << 20
		canary  = "vm-tasks-raw-body-canary"
	)

	newAdapter := func(rt roundTripFunc) *CloudRuAdapter {
		adapter := NewCloudRuAdapter(&http.Client{Transport: rt}, "https://compute.example.invalid")
		adapter.SetToken("test-token")
		return adapter
	}

	t.Run("cancel after HTTP 200 headers", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started := make(chan struct{})
		adapter := newAdapter(func(r *http.Request) (*http.Response, error) {
			pr, pw := io.Pipe()
			go func() {
				defer pw.Close()
				_, _ = io.WriteString(pw, `{"items":[`)
				close(started)
				<-r.Context().Done()
				_ = pw.CloseWithError(r.Context().Err())
			}()
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: pr, Request: r}, nil
		})
		go func() {
			<-started
			cancel()
		}()
		page, err := adapter.VMTasks(ctx, project, vm, 0, 100)
		if page != nil || !errors.Is(err, context.Canceled) || clierrors.Reason(err) != clierrors.ReasonInterrupted {
			t.Fatalf("page=%v err=%v reason=%q, want context.Canceled / INTERRUPTED", page, err, clierrors.Reason(err))
		}
		if strings.Contains(err.Error(), "unexpected format") {
			t.Fatalf("canceled body read misclassified as format error: %v", err)
		}
	})

	t.Run("deadline exceeded after HTTP 200 headers", func(t *testing.T) {
		adapter := newAdapter(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(iotest.ErrReader(context.DeadlineExceeded)),
				Request:    r,
			}, nil
		})
		page, err := adapter.VMTasks(t.Context(), project, vm, 0, 100)
		if page != nil || !errors.Is(err, context.DeadlineExceeded) || clierrors.Reason(err) != clierrors.CodeAPIUnreachable {
			t.Fatalf("page=%v err=%v reason=%q, want DeadlineExceeded / API_UNREACHABLE", page, err, clierrors.Reason(err))
		}
		if strings.Contains(err.Error(), "unexpected format") {
			t.Fatalf("deadline body read misclassified as format error: %v", err)
		}
	})

	t.Run("transport error after HTTP 200 headers", func(t *testing.T) {
		adapter := newAdapter(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(io.MultiReader(strings.NewReader(`{"items":[`), iotest.ErrReader(io.ErrUnexpectedEOF))),
				Request:    r,
			}, nil
		})
		page, err := adapter.VMTasks(t.Context(), project, vm, 0, 100)
		if page != nil || clierrors.Reason(err) != clierrors.CodeAPIUnreachable || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("page=%v err=%v reason=%q, want API_UNREACHABLE wrapping ErrUnexpectedEOF", page, err, clierrors.Reason(err))
		}
		if strings.Contains(err.Error(), "unexpected format") {
			t.Fatalf("transport body read misclassified as format error: %v", err)
		}
	})

	t.Run("exact 4 MiB body succeeds", func(t *testing.T) {
		prefix := `{"items":[],"total":0}`
		exact := prefix + strings.Repeat(" ", maxBody-len(prefix))
		if len(exact) != maxBody {
			t.Fatalf("len=%d, want %d", len(exact), maxBody)
		}
		adapter := newAdapter(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(exact)),
				Request:    r,
			}, nil
		})
		page, err := adapter.VMTasks(t.Context(), project, vm, 0, 100)
		if err != nil || page == nil || page.Total == nil || *page.Total != 0 || len(page.Items) != 0 {
			t.Fatalf("page=%+v err=%v, want empty valid page", page, err)
		}
	})

	t.Run("4 MiB + 1 byte fails without claiming complete", func(t *testing.T) {
		prefix := `{"items":[],"total":0}`
		oversized := prefix + strings.Repeat(" ", maxBody-len(prefix)+1)
		if len(oversized) != maxBody+1 {
			t.Fatalf("len=%d, want %d", len(oversized), maxBody+1)
		}
		adapter := newAdapter(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(oversized)),
				Request:    r,
			}, nil
		})
		page, err := adapter.VMTasks(t.Context(), project, vm, 0, 100)
		if page != nil || err == nil || clierrors.Reason(err) != clierrors.CodeAPIError {
			t.Fatalf("page=%v err=%v reason=%q, want API_ERROR", page, err, clierrors.Reason(err))
		}
		if !strings.Contains(err.Error(), "4 MiB") && !strings.Contains(err.Error(), "4 МиБ") {
			t.Fatalf("oversized error did not mention 4 MiB limit: %v", err)
		}
	})

	t.Run("invalid JSON fails as unexpected format without leaking body", func(t *testing.T) {
		adapter := newAdapter(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("<html>" + canary + "</html>")),
				Request:    r,
			}, nil
		})
		page, err := adapter.VMTasks(t.Context(), project, vm, 0, 100)
		if page != nil || err == nil || clierrors.Reason(err) != clierrors.CodeAPIError {
			t.Fatalf("page=%v err=%v reason=%q, want API_ERROR", page, err, clierrors.Reason(err))
		}
		if strings.Contains(err.Error(), canary) {
			t.Fatalf("invalid JSON error leaked body canary: %v", err)
		}
	})

	t.Run("HTTP 206 partial content rejected", func(t *testing.T) {
		adapter := newAdapter(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusPartialContent,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"items":[],"total":0}`)),
				Request:    r,
			}, nil
		})
		page, err := adapter.VMTasks(t.Context(), project, vm, 0, 100)
		if page != nil || err == nil || clierrors.Reason(err) != clierrors.CodeAPIError {
			t.Fatalf("page=%v err=%v reason=%q, want API_ERROR", page, err, clierrors.Reason(err))
		}
	})
}

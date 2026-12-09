// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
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

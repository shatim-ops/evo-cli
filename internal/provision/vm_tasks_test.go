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
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
)

func TestVMTasksRateLimitedKeepsHint(t *testing.T) {
	const secret = "private-task-identity"
	for _, tc := range []struct {
		name       string
		wrap       func(context.Context) context.Context
		wantStatus int
	}{
		{"after retries", func(ctx context.Context) context.Context { return ctx }, 0},
		{"single attempt", httpretry.Once, http.StatusTooManyRequests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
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
			var ce *clierrors.CLIError
			if !errors.As(err, &ce) {
				t.Fatalf("expected *clierrors.CLIError, got %T: %v", err, err)
			}
			if ce.Code != clierrors.CodeAPIRateLimited || ce.Hint == "" || ce.Hint != hintRateLimited() {
				t.Fatalf("code=%q hint=%q, want %q / %q", ce.Code, ce.Hint, clierrors.CodeAPIRateLimited, hintRateLimited())
			}
			if HTTPStatus(err) != tc.wantStatus {
				t.Fatalf("status=%d, want %d", HTTPStatus(err), tc.wantStatus)
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(ce.Hint, secret) {
				t.Fatalf("rate-limit error leaked response body: err=%q hint=%q", err.Error(), ce.Hint)
			}
		})
	}
}

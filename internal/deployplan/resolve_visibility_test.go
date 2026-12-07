// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package deployplan

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func TestResolve_ImageVisibilityFailureFailsClosed(t *testing.T) {
	faults := []struct {
		name       string
		err        error
		wantReason string
		wantExit   int
		wantStatus int
	}{
		{
			name:       "timeout",
			err:        clierrors.Wrap(clierrors.CodeAPIUnreachable, "cannot reach Cloud.ru API", "Check network", context.DeadlineExceeded),
			wantReason: clierrors.CodeAPIUnreachable,
			wantExit:   clierrors.ExitGeneral,
		},
		{
			name:       "http_403",
			err:        clierrors.Wrap(clierrors.CodeAuthFailed, "access denied (403)", "Grant a role", &provision.StatusError{Status: http.StatusForbidden, Body: "forbidden"}),
			wantReason: clierrors.CodeAuthFailed,
			wantExit:   clierrors.ExitAuth,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "http_429",
			err:        clierrors.Wrap(clierrors.CodeAPIRateLimited, "API rate limit exceeded", "Retry later", &provision.StatusError{Status: http.StatusTooManyRequests}),
			wantReason: clierrors.CodeAPIRateLimited,
			wantExit:   clierrors.ExitAPI,
			wantStatus: http.StatusTooManyRequests,
		},
		{
			name:       "http_503",
			err:        clierrors.Wrap(clierrors.CodeAPIError, "API returned status 503: unavailable", "Check status", &provision.StatusError{Status: http.StatusServiceUnavailable, Body: "unavailable"}),
			wantReason: clierrors.CodeAPIError,
			wantExit:   clierrors.ExitAPI,
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name:       "canceled",
			err:        clierrors.Wrap(clierrors.CodeAPIUnreachable, "request cancelled", "", context.Canceled),
			wantReason: clierrors.ReasonInterrupted,
			wantExit:   clierrors.ExitInterrupted,
		},
	}

	for _, tc := range faults {
		for _, ref := range []string{"Ubuntu-24.04", pvUbuntu} {
			t.Run(tc.name+"/"+ref, func(t *testing.T) {
				cloud := newProjectViewCloud()
				cloud.viewErr = tc.err
				plan, err := Resolve(context.Background(), cloud, "proj-1", Params{Image: ref})
				if plan != nil || err == nil {
					t.Fatalf("expected fail-closed refusal, got plan=%v err=%v", plan != nil, err)
				}
				if !errors.Is(err, tc.err) {
					t.Errorf("lost original error in chain: %v", err)
				}
				if got := clierrors.Reason(err); got != tc.wantReason {
					t.Errorf("reason=%q, want %q (%v)", got, tc.wantReason, err)
				}
				if got := clierrors.ExitCode(err); got != tc.wantExit {
					t.Errorf("exit=%d, want %d (%v)", got, tc.wantExit, err)
				}
				if tc.wantStatus != 0 && provision.HTTPStatus(err) != tc.wantStatus {
					t.Errorf("HTTPStatus=%d, want %d (%v)", provision.HTTPStatus(err), tc.wantStatus, err)
				}
				low := strings.ToLower(err.Error())
				if strings.Contains(low, "not found") || strings.Contains(low, "не найден") {
					t.Errorf("wrapper must not contain not-found wording: %q", err.Error())
				}
			})
		}
	}
}

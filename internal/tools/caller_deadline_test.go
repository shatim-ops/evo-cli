// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestRedisOperation_CallerDeadlineMessage(t *testing.T) {
	original := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(original) })
	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			t.Setenv("EVO_LANG", lang)
			i18n.SetLang(lang)
			synctest.Test(t, func(t *testing.T) {
				r := apiFakeRegistry(t, &apiFake{})
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				var requestID string
				httpretry.DefaultBase = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method != http.MethodGet || req.URL.Path != "/v1/operations/"+contractID {
						t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
					}
					requestID = req.Header.Get("X-Request-Id")
					// Deliver the read failure after the caller's deadline,
					// even though the poller stopped waiting slightly earlier.
					<-ctx.Done()
					return nil, req.Context().Err()
				})
				tool, _ := r.Lookup("redis_operation")
				text, failed := tool.Handler(ctx, map[string]any{"operation_id": contractID, "wait_seconds": 2})
				answer := parseAnswer(t, text)
				if !failed || answer["reason"] != "API_UNREACHABLE" || requestID == "" {
					t.Fatalf("failed=%v, request ID=%q, answer=%s", failed, requestID, text)
				}
				message, _ := answer["error"].(string)
				want := i18n.T("context deadline exceeded", "Истекло время ожидания ответа на вызов: context deadline exceeded")
				if message != want+" (X-Request-Id "+requestID+")" {
					t.Errorf("error = %q, want %q with the original request ID", message, want)
				}
				hint, _ := answer["hint"].(string)
				if !strings.Contains(hint, i18n.T("did not answer in time", "не ответил вовремя")) {
					t.Errorf("missing network hint in %s: %q", lang, hint)
				}
			})
		})
	}
}

func TestCallerDeadlinePreservesOperationDetails(t *testing.T) {
	original := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(original) })
	i18n.SetLang(i18n.RU)
	ctx, cancel := context.WithDeadline(t.Context(), time.Time{})
	defer cancel()
	for _, tc := range []struct {
		answer string
		failed bool
	}{
		{errAnswer(context.DeadlineExceeded, map[string]any{"operation_id": contractID}), true},
		{toJSON(map[string]any{"status": "deleting", "operation_id": contractID}), false},
	} {
		h := withCallerDeadlineMessage(func(context.Context, map[string]any) (string, bool) {
			return tc.answer, tc.failed
		})
		if got, failed := h(ctx, nil); got != tc.answer || failed != tc.failed {
			t.Errorf("changed operation result at deadline: %s, failed=%v", got, failed)
		}
	}
}

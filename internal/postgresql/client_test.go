// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package postgresql

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
)

func TestCreateUser_DropsReflectedPasswordOnError(t *testing.T) {
	const password = "Synthetic!PgCanary84"
	for _, status := range []int{400, 422, 500} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				fmt.Fprintf(w, `{"message":"not found %s"}`, password)
			}))
			defer srv.Close()

			client := New("token", "project", srv.URL)
			_, err := client.CreateUser(t.Context(), "cluster", map[string]any{"name": "app", "password": password})
			var refusal *clierrors.CloudError
			if !errors.As(err, &refusal) || refusal.Status != status || refusal.Service != "postgresql" || refusal.Body != "" || strings.Contains(err.Error(), password) {
				t.Errorf("expected a status-only HTTP %d error", status)
			}
		})
	}
}

// DB-21 is a definite refusal only for this exact HTTP 500 response.
// Keep the observed wording independent of the client's matcher.
func TestPGDeleteFailedExactRefusal(t *testing.T) {
	const msg = `service with "FAILED" status may be delete only with force flag`
	message := func(s string) string { return fmt.Sprintf(`{"code":9,"message":%q}`, s) }
	// A match before sanitization must not survive masking.
	t.Run("redacted raw body", func(t *testing.T) {
		client := &Client{token: "FAILED"}
		err := client.apiError(500, []byte(msg))
		if err == nil || errors.Is(err, ErrDeleteRequiresForce) {
			t.Fatal("expected an ordinary error after redaction")
		}
		var cloud *clierrors.CloudError
		if !errors.As(err, &cloud) || cloud.Status != 500 || cloud.Service != "postgresql" {
			t.Fatal("expected a PostgreSQL HTTP 500 error after redaction")
		}
		if strings.Contains(err.Error(), "FAILED") {
			t.Error("reflected token leaked into the error")
		}
	})
	ambiguousJSON := fmt.Sprintf(`{"message":"unknown","message":%q}`, msg)
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		refused bool
	}{
		{"message", 500, message(msg), true},
		{"raw", 500, msg, true},
		{"trim raw whitespace", 500, " \t" + msg + "\r\n", true},
		{"preserve message whitespace", 500, message(msg + " "), false},
		{"message prefix", 500, message("upstream: " + msg), false},
		{"message suffix", 500, message(msg + " (retry)"), false},
		{"raw prefix", 500, "upstream: " + msg, false},
		{"raw suffix", 500, msg + " (retry)", false},
		{"different case", 500, message(strings.ToLower(msg)), false},
		{"different field", 500, fmt.Sprintf(`{"error":%q}`, msg), false},
		{"ambiguous JSON", 500, ambiguousJSON, false},
		{"HTML", 500, "<html>" + msg + "</html>", false},
		{"empty", 500, "", false},
		{"unavailable", 503, message(msg), false},
		{"forbidden", 403, msg, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := (&Client{}).apiError(tc.status, []byte(tc.body))
			if got := errors.Is(err, ErrDeleteRequiresForce); got != tc.refused {
				t.Errorf("ErrDeleteRequiresForce = %v, want %v", got, tc.refused)
			}
			var cloud *clierrors.CloudError
			if !errors.As(err, &cloud) || cloud.Status != tc.status || cloud.Service != "postgresql" {
				t.Fatalf("want PostgreSQL HTTP %d, got %v", tc.status, err)
			}
			if tc.body == ambiguousJSON && (!clierrors.IsOmittedBody(cloud.Body) || strings.Contains(err.Error(), "force flag")) {
				t.Error("expected ambiguous JSON to be omitted from the cloud error and its text")
			}
		})
	}
}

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

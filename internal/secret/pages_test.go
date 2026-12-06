// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package secret

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
)

func TestSecretList_PageShapes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		body   string
		status int
		want   int
	}{
		{"omitted field", `{}`, 200, 0},
		{"empty array", `{"secrets":[]}`, 200, 0},
		{"valid item", `{"secrets":[{"id":"s1","name":"app/db"}]}`, 200, 1},
		{"null array", `{"secrets":null}`, 200, -1},
		{"null element", `{"secrets":[null]}`, 200, -1},
		{"null body", `null`, 200, -1},
		{"null cursor", `{"secrets":[],"nextPageToken":null}`, 200, -1},
		{"unexpected cursor", `{"secrets":[],"nextPageToken":"p2"}`, 200, -1},
		{"unexpected snake cursor", `{"secrets":[],"next_page_token":"p2"}`, 200, -1},
		{"partial HTTP 206", `{"secrets":[]}`, http.StatusPartialContent, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			got, err := New("tok", "proj", srv.URL).List(context.Background())
			if tc.want < 0 {
				if got != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
					t.Fatalf("got=%v err=%v, want nil and API_ERROR", got, err)
				}
			} else if err != nil || len(got) != tc.want {
				t.Fatalf("got=%v err=%v, want %d", got, err, tc.want)
			}
		})
	}
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package nlb

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
)

func TestNLBLists_PageShapesAndContinuation(t *testing.T) {
	for _, ep := range []struct {
		name  string
		field string
		call  func(*Client, context.Context) ([]map[string]any, error)
	}{
		{"balancers", "balancers", (*Client).ListNLB},
		{"target_groups", "target_groups", (*Client).ListTargetGroups},
	} {
		for _, tc := range []struct {
			name  string
			pages []string
			stat2 int
			want  int
		}{
			{"omitted field", []string{`{}`}, 200, 0},
			{"empty array", []string{`{"%s":[]}`}, 200, 0},
			{"null array", []string{`{"%s":null}`}, 200, -1},
			{"null element", []string{`{"%s":[null]}`}, 200, -1},
			{"null body", []string{`null`}, 200, -1},
			{"null cursor", []string{`{"%s":[],"next_page_token":null}`}, 200, -1},
			{"valid two pages", []string{
				`{"%s":[{"id":"a1","name":"one"}],"next_page_token":"p2"}`,
				`{"%s":[{"id":"a2","name":"two"}]}`,
			}, 200, 2},
			{"broken second page 206", []string{
				`{"%s":[{"id":"a1","name":"one"}],"next_page_token":"p2"}`,
				`{"%s":[]}`,
			}, http.StatusPartialContent, -1},
			{"broken second page 404", []string{
				`{"%s":[{"id":"a1","name":"one"}],"next_page_token":"p2"}`,
				`{"message":"gone"}`,
			}, http.StatusNotFound, -1},
			{"broken second page null array", []string{
				`{"%s":[{"id":"a1","name":"one"}],"next_page_token":"p2"}`,
				`{"%s":null}`,
			}, 200, -1},
		} {
			t.Run(ep.name+"/"+tc.name, func(t *testing.T) {
				reads := 0
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					reads++
					if reads == 2 {
						if r.URL.Query().Get("page_token") != "p2" {
							t.Errorf("second page token = %q, want p2", r.URL.Query().Get("page_token"))
						}
						w.WriteHeader(tc.stat2)
					}
					body := strings.ReplaceAll(tc.pages[reads-1], "%s", ep.field)
					io.WriteString(w, body)
				}))
				defer srv.Close()
				got, err := ep.call(New("tok", "proj", srv.URL), context.Background())
				if reads != len(tc.pages) {
					t.Errorf("reads = %d, want %d", reads, len(tc.pages))
				}
				if tc.want < 0 {
					if got != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
						t.Fatalf("got=%v err=%v, want nil and API_ERROR", got, err)
					}
				} else if err != nil || len(got) != tc.want {
					t.Fatalf("got=%v err=%v, want %d items", got, err, tc.want)
				} else if tc.want == 2 && got[1]["id"] != "a2" {
					t.Errorf("second item = %v, want a2", got[1])
				}
			})
		}
	}
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package dns

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
)

// resourceId (spec) and resource_id (as read so far) both give the id.
func TestOperation_ResourceID(t *testing.T) {
	for _, js := range []string{`{"id":"op","resourceId":"zone-1"}`, `{"id":"op","resource_id":"zone-1"}`} {
		var op Operation
		if err := json.Unmarshal([]byte(js), &op); err != nil || op.ResourceID != "zone-1" {
			t.Errorf("%s: %+v, %v", js, op, err)
		}
	}
}

func TestDNSLists_PageShapesAndContinuation(t *testing.T) {
	for _, ep := range []struct {
		name  string
		field string
		call  func(*Client, context.Context) ([]map[string]any, error)
	}{
		{"zones", "zones", func(c *Client, ctx context.Context) ([]map[string]any, error) { return c.ListZones(ctx, "public") }},
		{"servers", "servers", (*Client).ListServers},
		{"records", "records", func(c *Client, ctx context.Context) ([]map[string]any, error) {
			return c.ListRecords(ctx, "public", "zone-1")
		}},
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
			{"null cursor", []string{`{"%s":[],"nextPageToken":null}`}, 200, -1},
			{"null snake cursor", []string{`{"%s":[],"next_page_token":null}`}, 200, -1},
			{"valid two pages", []string{
				`{"%s":[{"id":"d1","name":"one"}],"nextPageToken":"p2"}`,
				`{"%s":[{"id":"d2","name":"two"}]}`,
			}, 200, 2},
			{"broken second page 206", []string{
				`{"%s":[{"id":"d1","name":"one"}],"nextPageToken":"p2"}`,
				`{"%s":[]}`,
			}, http.StatusPartialContent, -1},
			{"broken second page 404", []string{
				`{"%s":[{"id":"d1","name":"one"}],"nextPageToken":"p2"}`,
				`{"message":"missing"}`,
			}, http.StatusNotFound, -1},
		} {
			t.Run(ep.name+"/"+tc.name, func(t *testing.T) {
				reads := 0
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					reads++
					if reads == 2 {
						if r.URL.Query().Get("pageToken") != "p2" {
							t.Errorf("second page token = %q, want p2", r.URL.Query().Get("pageToken"))
						}
						w.WriteHeader(tc.stat2)
					}
					io.WriteString(w, strings.ReplaceAll(tc.pages[reads-1], "%s", ep.field))
				}))
				defer srv.Close()
				got, err := ep.call(New("fixture-dns-pages-token", "proj", srv.URL), context.Background())
				if reads != len(tc.pages) {
					t.Errorf("reads = %d, want %d", reads, len(tc.pages))
				}
				if tc.want < 0 {
					if got != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
						t.Fatalf("got=%v err=%v, want nil and API_ERROR", got, err)
					}
				} else if err != nil || len(got) != tc.want {
					t.Fatalf("got=%v err=%v, want %d", got, err, tc.want)
				} else if tc.want == 2 && got[1]["id"] != "d2" {
					t.Errorf("second item = %v, want d2", got[1])
				}
			})
		}
	}
}

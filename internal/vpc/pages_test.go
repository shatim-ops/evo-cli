// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package vpc

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
)

func TestVPCLists_PageShapesAndContinuation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pages []string
		stat2 int
		want  int // -1 means API_ERROR
	}{
		{"omitted field", []string{`{}`}, 200, 0},
		{"empty array", []string{`{"vpcs":[]}`}, 200, 0},
		{"null array", []string{`{"vpcs":null}`}, 200, -1},
		{"null element", []string{`{"vpcs":[null]}`}, 200, -1},
		{"null body", []string{`null`}, 200, -1},
		{"null cursor", []string{`{"vpcs":[],"nextPageToken":null}`}, 200, -1},
		{"null snake cursor", []string{`{"vpcs":[],"next_page_token":null}`}, 200, -1},
		{"valid two pages", []string{
			`{"vpcs":[{"id":"v1","name":"one"}],"nextPageToken":"p2"}`,
			`{"vpcs":[{"id":"v2","name":"two"}]}`,
		}, 200, 2},
		{"broken second page 206", []string{
			`{"vpcs":[{"id":"v1","name":"one"}],"nextPageToken":"p2"}`,
			`{"vpcs":[]}`,
		}, http.StatusPartialContent, -1},
		{"broken second page 404", []string{
			`{"vpcs":[{"id":"v1","name":"one"}],"nextPageToken":"p2"}`,
			`{"message":"not found"}`,
		}, http.StatusNotFound, -1},
		{"broken second page malformed", []string{
			`{"vpcs":[{"id":"v1","name":"one"}],"nextPageToken":"p2"}`,
			`{"vpcs":null}`,
		}, 200, -1},
	} {
		t.Run("vpcs/"+tc.name, func(t *testing.T) {
			reads := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads++
				if reads == 2 {
					if r.URL.Query().Get("pageToken") != "p2" {
						t.Errorf("second page token = %q, want p2", r.URL.Query().Get("pageToken"))
					}
					w.WriteHeader(tc.stat2)
				}
				io.WriteString(w, tc.pages[reads-1])
			}))
			defer srv.Close()
			got, err := New("fixture-vpc-list-token", "proj", srv.URL).ListVPCs(context.Background())
			if reads != len(tc.pages) {
				t.Errorf("reads = %d, want %d", reads, len(tc.pages))
			}
			if tc.want < 0 {
				if got != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
					t.Fatalf("got=%v err=%v, want nil and API_ERROR", got, err)
				}
			} else if err != nil || len(got) != tc.want {
				t.Fatalf("got=%v err=%v, want %d items", got, err, tc.want)
			} else if tc.want == 2 && got[1]["id"] != "v2" {
				t.Errorf("second item = %v, want v2", got[1])
			}
		})
	}

	t.Run("routes/missing-id-or-cidr", func(t *testing.T) {
		for _, body := range []string{
			`{"routes":[{"subnet":"10.0.0.0/24"}]}`,
			`{"routes":[{"id":"r1","subnet":"not-a-cidr"}]}`,
			`{"routes":[null]}`,
			`{"routes":null}`,
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, body)
			}))
			got, err := New("fixture-vpc-routes-token", "proj", srv.URL).ListRoutes(context.Background(), "vpc-1")
			srv.Close()
			if got != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
				t.Errorf("body %s: got=%v err=%v, want nil and API_ERROR", body, got, err)
			}
		}
	})

	t.Run("routes/terminal-duplicate-and-guards", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			pages   []string
			wantLen int // -1 means API_ERROR
		}{
			{
				name: "terminal_equivalent_duplicate_only",
				pages: []string{
					`{"routes":[{"id":"r1","subnet":"192.0.2.0/24","status":"ROUTE_STATUS_CREATED","nextHop":{"ip":{"address":"10.0.0.1"}}}],"nextPageToken":"p2"}`,
					`{"routes":[{"id":"r1","subnet":"192.0.2.0/24","status":"ROUTE_STATUS_CREATED","nextHop":{"ip":{"address":"10.0.0.1"}}}]}`,
				},
				wantLen: 2,
			},
			{
				name: "terminal_conflicting_duplicate_rejected",
				pages: []string{
					`{"routes":[{"id":"r1","subnet":"192.0.2.0/24","status":"ROUTE_STATUS_CREATED","nextHop":{"ip":{"address":"10.0.0.1"}}}],"nextPageToken":"p2"}`,
					`{"routes":[{"id":"r1","subnet":"192.0.2.0/24","status":"ROUTE_STATUS_CREATED","nextHop":{"ip":{"address":"10.0.0.2"}}}]}`,
				},
				wantLen: -1,
			},
			{
				name: "non_terminal_duplicate_rejected",
				pages: []string{
					`{"routes":[{"id":"r1","subnet":"192.0.2.0/24","status":"ROUTE_STATUS_CREATED"}],"nextPageToken":"p2"}`,
					`{"routes":[{"id":"r1","subnet":"192.0.2.0/24","status":"ROUTE_STATUS_CREATED"}],"nextPageToken":"p3"}`,
				},
				wantLen: -1,
			},
			{
				name: "repeated_token_rejected",
				pages: []string{
					`{"routes":[{"id":"r1","subnet":"192.0.2.0/24","status":"ROUTE_STATUS_CREATED"}],"nextPageToken":"p2"}`,
					`{"routes":[{"id":"r2","subnet":"198.51.100.0/24","status":"ROUTE_STATUS_CREATED"}],"nextPageToken":"p2"}`,
				},
				wantLen: -1,
			},
			{
				name: "incomplete_total_without_next_token_rejected",
				pages: []string{
					`{"routes":[{"id":"r1","subnet":"192.0.2.0/24","status":"ROUTE_STATUS_CREATED"}],"total":4}`,
				},
				wantLen: -1,
			},
			{
				name: "incomplete_total_count_without_next_token_rejected",
				pages: []string{
					`{"routes":[{"id":"r1","subnet":"192.0.2.0/24","status":"ROUTE_STATUS_DELETING"}],"total_count":4}`,
				},
				wantLen: -1,
			},
			{
				name: "incomplete_total_camel_without_next_token_rejected",
				pages: []string{
					`{"routes":[{"id":"r1","subnet":"192.0.2.0/24","status":"ROUTE_STATUS_DELETING"}],"totalCount":4}`,
				},
				wantLen: -1,
			},
			{
				name: "duplicate_rows_below_total_rejected",
				pages: []string{
					`{"routes":[{"id":"r1","subnet":"192.0.2.0/24","status":"ROUTE_STATUS_CREATED"}],"total":2,"nextPageToken":"p2"}`,
					`{"routes":[{"id":"r1","subnet":"192.0.2.0/24","status":"ROUTE_STATUS_CREATED"}],"total":2}`,
				},
				wantLen: -1,
			},
			{
				name: "conflicting_totals_across_pages_rejected",
				pages: []string{
					`{"routes":[{"id":"r1","subnet":"192.0.2.0/24","status":"ROUTE_STATUS_CREATED"}],"total":2,"nextPageToken":"p2"}`,
					`{"routes":[{"id":"r2","subnet":"198.51.100.0/24","status":"ROUTE_STATUS_CREATED"}],"total":3}`,
				},
				wantLen: -1,
			},
			{
				name: "matching_total_across_two_pages_accepted",
				pages: []string{
					`{"routes":[{"id":"r1","subnet":"192.0.2.0/24","status":"ROUTE_STATUS_CREATED"}],"total":2,"nextPageToken":"p2"}`,
					`{"routes":[{"id":"r2","subnet":"198.51.100.0/24","status":"ROUTE_STATUS_CREATED"}],"total":2}`,
				},
				wantLen: 2,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reads := 0
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					reads++
					if reads > len(tc.pages) {
						t.Fatalf("too many page reads (%d)", reads)
					}
					_, _ = io.WriteString(w, tc.pages[reads-1])
				}))
				defer srv.Close()
				got, err := New("fixture-vpc-route-pages-token", "proj", srv.URL).ListRoutes(context.Background(), "vpc-1")
				if tc.wantLen < 0 {
					if got != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
						t.Fatalf("got=%v err=%v, want nil and API_ERROR", got, err)
					}
				} else if err != nil || len(got) != tc.wantLen {
					t.Fatalf("got=%v err=%v, want %d rows", got, err, tc.wantLen)
				}
			})
		}
	})
}

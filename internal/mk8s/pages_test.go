// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mk8s

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
)

func TestMK8sLists_PageShapesAndContinuation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pages []string
		stat2 int
		want  int
	}{
		{"omitted field", []string{`{}`}, 200, 0},
		{"empty array", []string{`{"clusters":[]}`}, 200, 0},
		{"null array", []string{`{"clusters":null}`}, 200, -1},
		{"null element", []string{`{"clusters":[null]}`}, 200, -1},
		{"null body", []string{`null`}, 200, -1},
		{"null cursor", []string{`{"clusters":[],"nextPageToken":null}`}, 200, -1},
		{"valid two pages", []string{
			`{"clusters":[{"id":"c1","name":"one"}],"nextPageToken":"p2"}`,
			`{"clusters":[{"id":"c2","name":"two"}]}`,
		}, 200, 2},
		{"broken second page 206", []string{
			`{"clusters":[{"id":"c1","name":"one"}],"nextPageToken":"p2"}`,
			`{"clusters":[]}`,
		}, http.StatusPartialContent, -1},
		{"broken second page 404", []string{
			`{"clusters":[{"id":"c1","name":"one"}],"nextPageToken":"p2"}`,
			`{"message":"not found"}`,
		}, http.StatusNotFound, -1},
		{"broken second page null", []string{
			`{"clusters":[{"id":"c1","name":"one"}],"nextPageToken":"p2"}`,
			`null`,
		}, 200, -1},
	} {
		t.Run("clusters/"+tc.name, func(t *testing.T) {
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
			got, err := New("fixture-iam-token-cluster-pages", "proj", srv.URL).ListClusters(context.Background())
			if reads != len(tc.pages) {
				t.Errorf("reads = %d, want %d", reads, len(tc.pages))
			}
			if tc.want < 0 {
				if got != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
					t.Fatalf("got=%v err=%v, want nil and API_ERROR", got, err)
				}
			} else if err != nil || len(got) != tc.want {
				t.Fatalf("got=%v err=%v, want %d items", got, err, tc.want)
			} else if tc.want == 2 && got[1].ID != "c2" {
				t.Errorf("second cluster = %+v, want c2", got[1])
			}
		})
	}

	t.Run("nodePools/shapes-and-continuation", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			pages []string
			stat2 int
			want  int
		}{
			{"omitted field", []string{`{}`}, 200, 0},
			{"empty array", []string{`{"nodePools":[]}`}, 200, 0},
			{"null array", []string{`{"nodePools":null}`}, 200, -1},
			{"null element", []string{`{"nodePools":[null]}`}, 200, -1},
			{"null body", []string{`null`}, 200, -1},
			{"null cursor", []string{`{"nodePools":[],"nextPageToken":null}`}, 200, -1},
			{"valid two pages", []string{
				`{"nodePools":[{"id":"np1","name":"one"}],"nextPageToken":"p2"}`,
				`{"nodePools":[{"id":"np2","name":"two"}]}`,
			}, 200, 2},
			{"broken second page 206", []string{
				`{"nodePools":[{"id":"np1","name":"one"}],"nextPageToken":"p2"}`,
				`{"nodePools":[]}`,
			}, http.StatusPartialContent, -1},
			{"broken second page 404", []string{
				`{"nodePools":[{"id":"np1","name":"one"}],"nextPageToken":"p2"}`,
				`{"message":"not found"}`,
			}, http.StatusNotFound, -1},
		} {
			t.Run(tc.name, func(t *testing.T) {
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
				got, err := New("fixture-iam-token-nodepool-pages", "proj", srv.URL).ListNodePools(context.Background(), "c1")
				if reads != len(tc.pages) {
					t.Errorf("reads = %d, want %d", reads, len(tc.pages))
				}
				if tc.want < 0 {
					if got != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
						t.Fatalf("got=%v err=%v, want nil and API_ERROR", got, err)
					}
				} else if err != nil || len(got) != tc.want {
					t.Fatalf("got=%v err=%v, want %d", got, err, tc.want)
				} else if tc.want == 2 && got[1]["id"] != "np2" {
					t.Errorf("second node pool = %v, want np2", got[1])
				}
			})
		}
	})

	t.Run("clusterAddons/alias-and-dual-field", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
			want int
		}{
			{"clusterAddons", `{"clusterAddons":[{"addonName":"a1"}]}`, 1},
			{"items alias", `{"items":[{"addonName":"a2"}]}`, 1},
			{"both fields rejected", `{"clusterAddons":[{"addonName":"a1"}],"items":[{"addonName":"a2"}]}`, -1},
			{"null items", `{"items":null}`, -1},
			{"null body", `null`, -1},
			{"null cursor", `{"clusterAddons":[],"nextPageToken":null}`, -1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					io.WriteString(w, tc.body)
				}))
				defer srv.Close()
				got, err := New("fixture-iam-token-addon-pages", "proj", srv.URL).ListClusterAddons(context.Background(), "c1")
				if tc.want < 0 {
					if got != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
						t.Fatalf("got=%v err=%v, want nil and API_ERROR", got, err)
					}
				} else if err != nil || len(got) != tc.want {
					t.Fatalf("got=%v err=%v, want %d", got, err, tc.want)
				}
			})
		}
	})
}

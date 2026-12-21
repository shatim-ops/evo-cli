// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package artifact

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
)

// The live API answers a fresh nextPageToken on every page (live run
// 18.10): ListRegistries must end the list on a page without new
// registries, not after pager.MaxPages.

func TestListRegistries_EndlessTokenOnLastPage(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		switch r.URL.Query().Get("pageToken") {
		case "":
			fmt.Fprintf(w, `{"registries":[{"id":"r1","name":"one"}],"nextPageToken":"t%d"}`, n)
		case "t1":
			fmt.Fprintf(w, `{"registries":[{"id":"r2","name":"two"}],"nextPageToken":"t%d"}`, n)
		default:
			fmt.Fprintf(w, `{"registries":[],"nextPageToken":"t%d"}`, n)
		}
	}))
	defer srv.Close()

	got, err := New("tok", "proj", srv.URL).ListRegistries(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0]["id"] != "r1" || got[1]["id"] != "r2" {
		t.Fatalf("registries = %v, want r1 and r2", got)
	}
	if c := calls.Load(); c != 3 {
		t.Fatalf("%d requests, want 3: the empty page ends the list", c)
	}
}

// The token ignored: the first page again is not the end of the list but
// a list whose end is not known — an error after two requests (break r4;
// it was the end of the list before).
// The live API repeats the registries on the next page with a new token
// (cloud-e2e 20.10): the repeated page ends the list, each registry once.
func TestListRegistries_TokenIgnored(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		fmt.Fprintf(w, `{"registries":[{"id":"r1","name":"one"},{"id":"r2","name":"two"}],"nextPageToken":"t%d"}`, n)
	}))
	defer srv.Close()

	got, err := New("tok", "proj", srv.URL).ListRegistries(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("registries = %v, want each once", got)
	}
	if c := calls.Load(); c != 2 {
		t.Fatalf("%d requests, want 2: the repeated page ends the list", c)
	}
}

func TestListRegistries_RepeatedTokenOnDuplicateTailRefusesList(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"registries":[{"id":"one"}],"nextPageToken":"already-followed"}`)
	}))
	defer srv.Close()
	rows, err := New("tok", "proj", srv.URL).ListRegistries(context.Background())
	if err == nil || rows != nil || calls.Load() != 2 {
		t.Fatalf("rows=%v err=%v calls=%d", rows, err, calls.Load())
	}
}

func TestListRegistries_PageShapesAndBrokenSecondPage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pages []string
		stat2 int
		want  int
	}{
		{"omitted field", []string{`{}`}, 200, 0},
		{"empty array", []string{`{"registries":[]}`}, 200, 0},
		{"null array", []string{`{"registries":null}`}, 200, -1},
		{"null element", []string{`{"registries":[null]}`}, 200, -1},
		{"null body", []string{`null`}, 200, -1},
		{"null cursor", []string{`{"registries":[],"nextPageToken":null}`}, 200, -1},
		{"valid two pages", []string{
			`{"registries":[{"id":"r1","name":"one"}],"nextPageToken":"p2"}`,
			`{"registries":[{"id":"r2","name":"two"}]}`,
		}, 200, 2},
		{"broken second page 206", []string{
			`{"registries":[{"id":"r1","name":"one"}],"nextPageToken":"p2"}`,
			`{"registries":[]}`,
		}, http.StatusPartialContent, -1},
		{"broken second page 404", []string{
			`{"registries":[{"id":"r1","name":"one"}],"nextPageToken":"p2"}`,
			`{"message":"missing"}`,
		}, http.StatusNotFound, -1},
		{"broken second page null array", []string{
			`{"registries":[{"id":"r1","name":"one"}],"nextPageToken":"p2"}`,
			`{"registries":null}`,
		}, 200, -1},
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
			got, err := New("tok", "proj", srv.URL).ListRegistries(context.Background())
			if reads != len(tc.pages) {
				t.Errorf("reads = %d, want %d", reads, len(tc.pages))
			}
			if tc.want < 0 {
				if got != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
					t.Fatalf("got=%v err=%v, want nil and API_ERROR", got, err)
				}
			} else if err != nil || len(got) != tc.want {
				t.Fatalf("got=%v err=%v, want %d", got, err, tc.want)
			} else if tc.want == 2 && got[1]["id"] != "r2" {
				t.Errorf("second registry = %v, want r2", got[1])
			}
		})
	}
}

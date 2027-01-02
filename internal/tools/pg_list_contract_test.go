// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"fmt"
	"io"
	"net/http"
	"testing"
	"testing/iotest"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// pg_list and the pg_create name check depend on the same collection.
// A bad second page must also invalidate every row read on the first one.
func TestPGListAndCreateRequireCompleteClusterPages(t *testing.T) {
	const cluster = `{"id":"existing-id","name":"existing"}`
	for _, tc := range []struct {
		name     string
		pages    []string
		wantRows int // -1 is an invalid response
	}{
		{"empty", []string{`{"clusters":[]}`}, 0},
		{"nonempty", []string{`{"clusters":[` + cluster + `]}`}, 1},
		{"null root", []string{`null`}, -1},
		{"null collection", []string{`{"clusters":null}`}, -1},
		{"string as collection", []string{`{"clusters":"not a collection"}`}, -1},
		{"object as collection", []string{`{"clusters":{}}`}, -1},
		{"null row", []string{`{"clusters":[null]}`}, -1},
		{"invalid continuation", []string{`{"clusters":[` + cluster + `],"next_page_token":12}`}, -1},
		{"invalid second page", []string{`{"clusters":[` + cluster + `],"next_page_token":"next"}`, `{"clusters":false}`}, -1},
	} {
		for _, name := range []string{"pg_list", "pg_create"} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				var pageReads, laterReads, writes int
				catalogue := pgCatalogue(`{"versions":[{"id":"v17","name":"17"}]}`)
				fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
					if r.URL.Host != "postgresql.api.cloud.ru" {
						return false
					}
					switch {
					case r.Method != http.MethodGet:
						writes++
						http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
					case r.URL.Path == "/v1/clusters":
						pageReads++
						if pageReads > len(tc.pages) {
							http.Error(w, "unexpected page", http.StatusBadRequest)
							break
						}
						if pageReads == 2 && r.URL.Query().Get("page_token") != "next" {
							t.Errorf("second read used page token %q", r.URL.Query().Get("page_token"))
						}
						_, _ = io.WriteString(w, tc.pages[pageReads-1])
					default:
						laterReads++
						return catalogue(w, r)
					}
					return true
				}}
				args := map[string]any{}
				if name == "pg_create" {
					args = map[string]any{"name": "requested", "specification_id": pgFakeStd, "version": "17", "subnet_id": "sn-1"}
				}
				got, raw, isError := callNamed(t, apiFakeRegistry(t, fake), name, args)
				if writes != 0 || pageReads != len(tc.pages) {
					t.Errorf("writes = %d, pages = %d, want 0 and %d", writes, pageReads, len(tc.pages))
				}
				if tc.wantRows < 0 {
					if !isError || got["reason"] != "API_ERROR" || got["clusters"] != nil || laterReads != 0 {
						t.Errorf("incomplete read: isError=%v reason=%v clusters=%v laterReads=%d", isError, got["reason"], got["clusters"], laterReads)
					}
					return
				}
				if name == "pg_create" {
					if got["status"] != "confirmation_required" {
						t.Errorf("valid cluster list did not reach preview: %s", raw)
					}
					return
				}
				rows, ok := got["clusters"].([]any)
				if isError || !ok || len(rows) != tc.wantRows {
					t.Fatalf("valid cluster list: %s", raw)
				}
				if tc.wantRows == 1 {
					row, _ := rows[0].(map[string]any)
					if row["id"] != "existing-id" {
						t.Errorf("returned cluster = %v", row)
					}
				}
			})
		}
	}
}

// A complete JSON document is still an incomplete HTTP response if reading
// the body ends with an error. In particular it cannot establish that a
// cluster name is free. Check the collection and the consumer that may write.
func TestClusterListAndCreateRequireCompleteHTTPBody(t *testing.T) {
	for _, service := range []string{"kafka", "redis", "pg"} {
		for _, action := range []string{"list", "create"} {
			for _, tc := range []struct {
				name     string
				pages    int
				broken   int    // one-based; zero means clean EOF
				lastBody string // explicit wire representation of the last page
				invalid  bool
			}{
				{name: "empty first page cut short", pages: 1, broken: 1, invalid: true},
				{name: "empty final page cut short", pages: 2, broken: 2, invalid: true},
				{name: "complete two pages", pages: 2},
				{name: "omitted collection on final page", pages: 2, lastBody: `{}`},
				{name: "null collection on final page", pages: 2, lastBody: `{"clusters":null}`, invalid: true},
				{name: "null continuation on final page", pages: 2, lastBody: `{"clusters":[],"next_page_token":null}`, invalid: true},
			} {
				t.Run(service+"/"+action+"/"+tc.name, func(t *testing.T) {
					var pages, writes int
					catalogue := pgCatalogue(`{"versions":[{"id":"v17","name":"17"}]}`)
					fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
						if r.URL.Path != "/v1/clusters" {
							return catalogue(w, r)
						}
						if r.Method != http.MethodGet {
							writes++
							return dbaasCreateOK(w, r)
						}
						pages++
						page := (pages-1)%tc.pages + 1
						token := r.URL.Query().Get("page_token")
						switch {
						case page == 1 && tc.pages == 2 && token == "":
							io.WriteString(w, `{"clusters":[{"id":"existing-id","name":"existing"}],"next_page_token":"second"}`)
						case page == 1 && tc.pages == 1 && token == "", page == 2 && token == "second":
							body := tc.lastBody
							if body == "" {
								body = `{"clusters":[]}`
							}
							io.WriteString(w, body)
						default:
							t.Fatalf("unexpected cluster page %d, token %q", pages, token)
						}
						return true
					}}
					reg := apiFakeRegistry(t, fake)
					// Keep the ordinary service transport and its actual page parser.
					// Only the final read from the selected response is changed.
					httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
						response, err := fake.RoundTrip(r)
						if err == nil && r.Method == http.MethodGet && r.URL.Path == "/v1/clusters" && tc.broken != 0 && tc.broken == pages {
							body := response.Body
							response.Body = struct {
								io.Reader
								io.Closer
							}{io.MultiReader(body, iotest.ErrReader(io.ErrUnexpectedEOF)), body}
						}
						return response, err
					})
					args := map[string]any{}
					if action == "create" {
						args = map[string]any{"name": "requested", "cpu": 2, "ram": 4, "confirmed": true}
						if service == "pg" {
							args = map[string]any{"name": "requested", "version": "17", "specification_id": pgFakeStd, "subnet_id": "sn-1", "confirmed": true}
						}
					}
					result, raw, failed := callNamed(t, reg, service+"_"+action, args)
					wantPages := tc.pages
					if action == "create" && !tc.invalid {
						wantPages *= 2 // Preview and confirmation each check the complete list.
					}
					if pages != wantPages {
						t.Errorf("read %d cluster pages, want %d", pages, wantPages)
					}
					if tc.invalid {
						if !failed || result["reason"] != "API_ERROR" || result["clusters"] != nil || writes != 0 {
							t.Errorf("incomplete HTTP page: failed=%t, writes=%d, result=%s", failed, writes, raw)
						}
						return
					}
					if failed {
						t.Fatalf("complete page: %s", raw)
					}
					if action == "create" {
						if result["status"] != "creating" || writes != 1 {
							t.Errorf("valid create: writes=%d, result=%s", writes, raw)
						}
						return
					}
					rows, ok := result["clusters"].([]any)
					if !ok || len(rows) != 1 || writes != 0 {
						t.Fatalf("valid list: writes=%d, result=%s", writes, raw)
					}
					row, _ := rows[0].(map[string]any)
					if row["id"] != "existing-id" {
						t.Errorf("list lost the initial page: %s", raw)
					}
				})
			}
		}
	}
}

// GA191-7 / RED-test «Список кластеров»: verify every raw cluster list shape
// (omitted field, null array, empty array, null item, unnamed item, null body,
// null cursor), valid two-page continuation reading the second item, and broken
// continuation pages across Kafka, Redis, and PostgreSQL (list, create, and
// --allow-project cluster membership checks), guaranteeing zero dependent writes
// on any incomplete or contract-violating page.
func TestClusterListContract_AllServicesAllForms(t *testing.T) {
	for _, service := range []string{"kafka", "redis", "pg"} {
		for _, action := range []string{"list", "create"} {
			for _, tc := range []struct {
				name       string
				pages      []string
				stat2      int
				wantErr    string // "", "API_ERROR", "USAGE"
				wantCount  int    // expected items for list when wantErr == ""
				wantWrites int    // expected POST writes for create
			}{
				{name: "omitted field", pages: []string{`{}`}, wantCount: 0, wantWrites: 1},
				{name: "null array", pages: []string{`{"clusters":null}`}, wantErr: "API_ERROR"},
				{name: "empty array", pages: []string{`{"clusters":[]}`}, wantCount: 0, wantWrites: 1},
				{name: "null element", pages: []string{`{"clusters":[null]}`}, wantErr: "API_ERROR"},
				{
					name:       "unnamed element",
					pages:      []string{`{"clusters":[{"id":"only-id"}]}`},
					wantErr:    map[bool]string{true: "API_ERROR", false: ""}[service == "pg" || action == "create"],
					wantCount:  1,
					wantWrites: 0,
				},
				{name: "null body", pages: []string{`null`}, wantErr: "API_ERROR"},
				{name: "null cursor", pages: []string{`{"clusters":[],"next_page_token":null}`}, wantErr: "API_ERROR"},
				{
					name: "valid two pages reads second item",
					pages: []string{
						`{"clusters":[{"id":"c1","name":"first"}],"next_page_token":"p2"}`,
						`{"clusters":[{"id":"c2","name":"requested"}]}`,
					},
					wantErr:   map[string]string{"list": "", "create": "USAGE"}[action],
					wantCount: 2,
				},
				{
					name: "broken second page 206",
					pages: []string{
						`{"clusters":[{"id":"c1","name":"first"}],"next_page_token":"p2"}`,
						`{"clusters":[]}`,
					},
					stat2:   http.StatusPartialContent,
					wantErr: "API_ERROR",
				},
				{
					name: "broken second page 404",
					pages: []string{
						`{"clusters":[{"id":"c1","name":"first"}],"next_page_token":"p2"}`,
						`{"message":"not found"}`,
					},
					stat2:   http.StatusNotFound,
					wantErr: "API_ERROR",
				},
			} {
				t.Run(service+"/"+action+"/"+tc.name, func(t *testing.T) {
					var pages, writes int
					catalogue := pgCatalogue(`{"versions":[{"id":"v17","name":"17"}]}`)
					fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
						if r.URL.Path != "/v1/clusters" {
							return catalogue(w, r)
						}
						if r.Method != http.MethodGet {
							writes++
							return dbaasCreateOK(w, r)
						}
						pages++
						page := (pages-1)%len(tc.pages) + 1
						if pages > 2*len(tc.pages) {
							t.Fatalf("extra page %d", pages)
						}
						if page == 2 {
							if tok := r.URL.Query().Get("page_token"); tok != "p2" {
								t.Errorf("page 2 token = %q, want p2", tok)
							}
							if tc.stat2 != 0 {
								w.WriteHeader(tc.stat2)
							}
						}
						io.WriteString(w, tc.pages[page-1])
						return true
					}}
					args := map[string]any{}
					if action == "create" {
						args = map[string]any{"name": "requested", "cpu": 2, "ram": 4, "confirmed": true}
						if service == "pg" {
							args = map[string]any{"name": "requested", "version": "17", "specification_id": pgFakeStd, "subnet_id": "sn-1", "confirmed": true}
						}
					}
					got, raw, failed := callNamed(t, apiFakeRegistry(t, fake), service+"_"+action, args)
					wantPages := len(tc.pages)
					if action == "create" && tc.wantErr == "" {
						wantPages *= 2 // Recheck the name after consent.
					}
					if pages != wantPages {
						t.Errorf("pages=%d, want %d", pages, wantPages)
					}
					wantWrites := 0
					if action == "create" && tc.wantErr == "" {
						wantWrites = tc.wantWrites
					}
					if writes != wantWrites {
						t.Errorf("writes=%d, want %d (result=%s)", writes, wantWrites, raw)
					}
					if tc.wantErr != "" {
						if !failed || got["reason"] != tc.wantErr || got["clusters"] != nil {
							t.Fatalf("failed=%v reason=%v clusters=%v; want error %s (%s)", failed, got["reason"], got["clusters"], tc.wantErr, raw)
						}
						if tc.wantErr == "USAGE" && got["existing_id"] != "c2" {
							t.Errorf("taken name on page 2: existing_id=%v, want c2 (%s)", got["existing_id"], raw)
						}
						return
					}
					if failed {
						t.Fatalf("unexpected error: %s", raw)
					}
					if action == "list" {
						rows, ok := got["clusters"].([]any)
						if !ok || len(rows) != tc.wantCount {
							t.Fatalf("clusters=%v, want %d (%s)", got["clusters"], tc.wantCount, raw)
						}
						if tc.wantCount == 2 {
							second, _ := rows[1].(map[string]any)
							if second["id"] != "c2" {
								t.Errorf("second cluster=%v, want c2", second)
							}
						}
					}
				})
			}
		}
	}

	// Project-bound membership check (--allow-project): an incomplete cluster
	// list stops kafka_delete / redis_delete before any DELETE write.
	for _, service := range []string{"kafka", "redis"} {
		for _, tc := range []struct {
			name  string
			pages []string
			stat2 int
		}{
			{"null body", []string{`null`}, 0},
			{"null array", []string{`{"clusters":null}`}, 0},
			{"null element", []string{`{"clusters":[null]}`}, 0},
			{"null cursor", []string{`{"clusters":[],"next_page_token":null}`}, 0},
			{"broken second page 206", []string{
				fmt.Sprintf(`{"clusters":[{"id":%q,"name":"mine"}],"next_page_token":"p2"}`, resMine),
				`{"clusters":[]}`,
			}, http.StatusPartialContent},
		} {
			t.Run("bound/"+service+"_delete/"+tc.name, func(t *testing.T) {
				var pages, deletes int
				fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
					switch {
					case r.Method == http.MethodDelete:
						deletes++
						w.WriteHeader(http.StatusOK)
						io.WriteString(w, `{"id":"op-1"}`)
					case r.Method == http.MethodGet && r.URL.Path == "/v1/clusters":
						pages++
						if pages == 2 && tc.stat2 != 0 {
							w.WriteHeader(tc.stat2)
						}
						io.WriteString(w, tc.pages[pages-1])
					case r.Method == http.MethodGet && r.URL.Path == "/v1/clusters/"+resMine:
						fmt.Fprintf(w, `{"id":%q,"name":"mine","status":"READY"}`, resMine)
					default:
						return false
					}
					return true
				}}
				r := ownerRegistry(t, &ownerFake{}, true, ownProject)
				httpretry.DefaultBase = fake
				got, raw, failed := callNamed(t, r, service+"_delete", map[string]any{"cluster_id": resMine, "confirmed": true})
				if !failed || got["reason"] != "API_ERROR" || deletes != 0 || pages != len(tc.pages) {
					t.Fatalf("failed=%v reason=%v deletes=%d pages=%d (%s)", failed, got["reason"], deletes, pages, raw)
				}
			})
		}
	}
}

func TestPgBackupCreate_UnnamedBackupRefusesCreate(t *testing.T) {
	faultToolsIsolate(t)
	w := &pgBackupWorld{
		cluster:   faultPGCluster,
		operation: "op-1",
		before:    []map[string]any{{"id": "b-unnamed", "status": "READY"}},
	}
	r := raRegistry(t, w, provision.NewCloudRuAdapter(&http.Client{Transport: w}, ""), nil)
	got, raw, failed := callNamed(t, r, "pg_backup_create", map[string]any{"name": "nightly", "cluster_id": faultPGCluster, "confirmed": true})
	if !failed || got["reason"] != "API_ERROR" || w.posts != 0 {
		t.Fatalf("unnamed backup must fail closed with 0 POSTs: failed=%v reason=%v posts=%d (%s)", failed, got["reason"], w.posts, raw)
	}
}

func TestCaDeploy_LostCreateUnnamedAppStaysAmbiguous(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"unnamed_only", `{"data":[{"id":"app-1"}]}`},
		{"mixed_named_and_unnamed", `{"data":[{"id":"app-1","name":"my-app"},{"id":"app-2"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts, lists int
			fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Host != "containers.api.cloud.ru" || r.URL.Path != "/v2/containers" {
					return false
				}
				if r.Method == http.MethodPost {
					posts++
					w.WriteHeader(http.StatusInternalServerError)
					io.WriteString(w, `{"message":"gateway lost reply"}`)
					return true
				}
				lists++
				io.WriteString(w, tc.body)
				return true
			}}
			got, raw, failed := callNamed(t, apiFakeRegistry(t, fake), "ca_deploy", map[string]any{
				"name":      "my-app",
				"image":     "nginx:alpine",
				"confirmed": true,
			})
			if !failed || posts != 1 || lists != 1 || got["warning"] == nil || got["status"] == "creating" || got["id"] != nil {
				t.Fatalf("unnamed container row must keep recovery ambiguous: failed=%v posts=%d lists=%d (%s)", failed, posts, lists, raw)
			}
		})
	}
}

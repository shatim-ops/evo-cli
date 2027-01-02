// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"context"
	"io"
	"net/http"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/pager"
)

func TestInventoryReadBackupsKeepsShortArray(t *testing.T) {
	srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/backups" || r.URL.Query().Has("statuses") {
			t.Errorf("unexpected request %s", r.URL)
		}
		io.WriteString(w, `[{"id":"one"}]`)
	})
	defer srv.Close()
	ctx := Narrowed(t.Context(), "/api/v1/backups", "statuses", "running")
	rows, err := adapter.ListBackups(pager.InventoryRead(ctx), "proj")
	if err != nil || len(rows) != 1 || rows[0]["id"] != "one" {
		t.Fatalf("short backup array: rows=%v err=%v", rows, err)
	}
}

func TestComputeLists_PageShapesAndNullPaginationFields(t *testing.T) {
	endpoints := []struct {
		name string
		path string
		read func(*CloudRuAdapter) (int, error)
	}{
		{"disks", "/api/v1/disks", func(a *CloudRuAdapter) (int, error) {
			rows, err := a.ListDisks(context.Background(), "proj")
			return len(rows), err
		}},
		{"backups", "/api/v1/backups", func(a *CloudRuAdapter) (int, error) {
			rows, err := a.ListBackups(context.Background(), "proj")
			return len(rows), err
		}},
		{"vms", "/api/v1/vms", func(a *CloudRuAdapter) (int, error) {
			rows, err := a.ListVMsInProject(context.Background(), "proj")
			return len(rows), err
		}},
	}
	cases := []struct {
		name       string
		pages      []string
		lastStatus int
		wantRows   int // -1 means API_ERROR
	}{
		{"missing items field", []string{`{}`}, http.StatusOK, -1},
		{"null items field", []string{`{"items":null}`}, http.StatusOK, -1},
		{"empty items array", []string{`{"items":[],"total":0}`}, http.StatusOK, 0},
		{"null item in items", []string{`{"items":[null],"total":1}`}, http.StatusOK, -1},
		{"null body", []string{`null`}, http.StatusOK, -1},
		{"null offset", []string{`{"items":[],"offset":null}`}, http.StatusOK, -1},
		{"null total", []string{`{"items":[],"total":null}`}, http.StatusOK, -1},
		{"negative offset", []string{`{"items":[],"offset":-1}`}, http.StatusOK, -1},
		{"valid two pages", []string{
			`{"items":[{"id":"id-1","name":"first"}],"total":2,"offset":0}`,
			`{"items":[{"id":"id-2","name":"second"}],"total":2,"offset":1}`,
		}, http.StatusOK, 2},
		{"valid two pages capitalized Total", []string{
			`{"items":[{"id":"id-1","name":"first"}],"Total":2,"Offset":0}`,
			`{"items":[{"id":"id-2","name":"second"}],"Total":2,"Offset":1}`,
		}, http.StatusOK, 2},
		{"null capitalized Total", []string{`{"items":[],"Total":null}`}, http.StatusOK, -1},
		{"null capitalized Offset", []string{`{"items":[],"Offset":null}`}, http.StatusOK, -1},
		{"conflicting total and Total", []string{`{"items":[{"id":"id-1","name":"first"}],"total":2,"Total":1}`}, http.StatusOK, -1},
		{"conflicting Total and total", []string{`{"items":[{"id":"id-1","name":"first"}],"Total":1,"total":2}`}, http.StatusOK, -1},
		{"conflicting offset and Offset", []string{`{"items":[],"total":0,"offset":0,"Offset":100}`}, http.StatusOK, -1},
		{"conflicting Offset and offset", []string{`{"items":[],"total":0,"Offset":100,"offset":0}`}, http.StatusOK, -1},
		{"broken second page null offset", []string{
			`{"items":[{"id":"id-1","name":"first"}],"total":2,"offset":0}`,
			`{"items":[{"id":"id-2","name":"second"}],"total":2,"offset":null}`,
		}, http.StatusOK, -1},
		{"broken second page 206", []string{
			`{"items":[{"id":"id-1","name":"first"}],"total":2,"offset":0}`,
			`{"items":[{"id":"id-2","name":"second"}],"total":2,"offset":1}`,
		}, http.StatusPartialContent, -1},
		{"broken second page 404", []string{
			`{"items":[{"id":"id-1","name":"first"}],"total":2,"offset":0}`,
			`{"message":"not found"}`,
		}, http.StatusNotFound, -1},
	}

	for _, ep := range endpoints {
		for _, tc := range cases {
			t.Run(ep.name+"/"+tc.name, func(t *testing.T) {
				calls := 0
				srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
					calls++
					if r.URL.Path != ep.path {
						t.Errorf("path = %q, want %q", r.URL.Path, ep.path)
					}
					if calls == 2 && r.URL.Query().Get("offset") != "1" {
						t.Errorf("second page offset = %q, want 1", r.URL.Query().Get("offset"))
					}
					if calls == len(tc.pages) {
						w.WriteHeader(tc.lastStatus)
					}
					_, _ = io.WriteString(w, tc.pages[calls-1])
				})
				defer srv.Close()

				n, err := ep.read(adapter)
				if calls != len(tc.pages) {
					t.Errorf("calls = %d, want %d", calls, len(tc.pages))
				}
				if tc.wantRows < 0 {
					if n != 0 || clierrors.Reason(err) != clierrors.CodeAPIError {
						t.Fatalf("rows=%d err=%v, want 0 and API_ERROR", n, err)
					}
					return
				}
				if err != nil || n != tc.wantRows {
					t.Fatalf("rows=%d err=%v, want %d", n, err, tc.wantRows)
				}
			})
		}
	}
}

func TestSecurityGroupRules_NullPaginationFieldsRejected(t *testing.T) {
	const first = `{"items":[{"id":"r1","direction":"ingress","port_range":"80:80"}],"total":2,"offset":0}`
	cases := []struct {
		name  string
		pages []string
		want  int // -1 means API_ERROR
	}{
		{"missing items field", []string{`{}`}, -1},
		{"null items field", []string{`{"items":null}`}, -1},
		{"empty array", []string{`{"items":[],"total":0}`}, 0},
		{"null element", []string{`{"items":[null],"total":1}`}, -1},
		{"missing rule id", []string{`{"items":[{"direction":"ingress"}],"total":1}`}, -1},
		{"null body", []string{`null`}, -1},
		{"null offset", []string{`{"items":[],"total":0,"offset":null}`}, -1},
		{"null total", []string{`{"items":[],"total":null}`}, -1},
		{"valid two pages", []string{
			first,
			`{"items":[{"id":"r2","direction":"ingress","port_range":"443:443"}],"total":2,"offset":1}`,
		}, 2},
		{"valid two pages capitalized Total", []string{
			`{"items":[{"id":"r1","direction":"ingress","port_range":"80:80"}],"Total":2,"Offset":0}`,
			`{"items":[{"id":"r2","direction":"ingress","port_range":"443:443"}],"Total":2,"Offset":1}`,
		}, 2},
		{"null capitalized Total", []string{`{"items":[],"Total":null}`}, -1},
		{"conflicting total and Total", []string{`{"items":[],"total":1,"Total":0}`}, -1},
		{"conflicting Total and total", []string{`{"items":[],"Total":0,"total":1}`}, -1},
		{"conflicting offset and Offset", []string{`{"items":[],"total":0,"offset":0,"Offset":100}`}, -1},
		{"conflicting Offset and offset", []string{`{"items":[],"total":0,"Offset":100,"offset":0}`}, -1},
		{"partial overlap across pages", []string{
			`{"items":[{"id":"r1","direction":"ingress","port_range":"80:80"}],"total":3,"offset":0}`,
			`{"items":[{"id":"r1","direction":"ingress","port_range":"80:80"},{"id":"r2","direction":"ingress","port_range":"443:443"}],"total":3,"offset":1}`,
		}, -1},
		{"same UUID different case across pages", []string{
			`{"items":[{"id":"00000000-0000-4000-8000-0000000000ab","direction":"ingress","port_range":"80:80"}],"total":2,"offset":0}`,
			`{"items":[{"id":"00000000-0000-4000-8000-0000000000AB","direction":"ingress","port_range":"80:80"}],"total":2,"offset":1}`,
		}, -1},
		{"duplicate rule within page", []string{
			`{"items":[{"id":"r1","direction":"ingress","port_range":"80:80"},{"id":"r1","direction":"ingress","port_range":"80:80"}],"total":2,"offset":0}`,
		}, -1},
		{"broken second page null offset", []string{
			first,
			`{"items":[{"id":"r2","direction":"ingress","port_range":"443:443"}],"total":2,"offset":null}`,
		}, -1},
		{"broken second page null total", []string{
			first,
			`{"items":[{"id":"r2","direction":"ingress","port_range":"443:443"}],"total":null,"offset":1}`,
		}, -1},
	}

	for _, strict := range []bool{false, true} {
		mode := "ordinary"
		if strict {
			mode = "cleanup"
		}
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				calls := 0
				srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
					calls++
					_, _ = io.WriteString(w, tc.pages[calls-1])
				})
				defer srv.Close()

				var (
					rules []*SGRule
					err   error
				)
				if strict {
					rules, err = ReadSecurityGroupRulesForCleanup(context.Background(), adapter, "sg-1", "proj")
				} else {
					rules, err = adapter.ListSecurityGroupRules(context.Background(), "sg-1")
				}
				if calls != len(tc.pages) {
					t.Errorf("calls = %d, want %d", calls, len(tc.pages))
				}
				if tc.want < 0 {
					if rules != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
						t.Fatalf("rules=%v err=%v, want nil and API_ERROR", rules, err)
					}
					return
				}
				if err != nil || len(rules) != tc.want {
					t.Fatalf("rules=%v err=%v, want %d", rules, err, tc.want)
				}
				if tc.want == 2 && rules[1].ID != "r2" {
					t.Errorf("second rule ID = %q, want r2", rules[1].ID)
				}
			})
		}
	}
}

func TestSecurityGroups_MissingTotalRejected(t *testing.T) {
	const sgID = "22222222-2222-4222-8222-222222222222"
	for _, tc := range []struct {
		name     string
		body     string
		wantRows int // -1 means API_ERROR
	}{
		{"missing total with matching item", `{"items":[{"id":"` + sgID + `","name":"qa-sg"}]}`, -1},
		{"missing total empty items", `{"items":[]}`, -1},
		{"null total empty items", `{"items":[],"total":null}`, -1},
		{"conflicting total and Total", `{"items":[{"id":"` + sgID + `","name":"qa-sg"}],"total":2,"Total":1}`, -1},
		{"valid empty list", `{"items":[],"total":0}`, 0},
		{"valid one group", `{"items":[{"id":"` + sgID + `","name":"qa-sg"}],"total":1}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/security-groups" {
					t.Errorf("path = %q, want /api/v1/security-groups", r.URL.Path)
				}
				_, _ = io.WriteString(w, tc.body)
			})
			defer srv.Close()

			groups, err := adapter.ListSecurityGroups(context.Background(), "proj")
			if tc.wantRows < 0 {
				if groups != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
					t.Fatalf("groups=%v err=%v (reason=%s), want nil and API_ERROR", groups, err, clierrors.Reason(err))
				}
				return
			}
			if err != nil || len(groups) != tc.wantRows {
				t.Fatalf("groups=%v err=%v, want %d", groups, err, tc.wantRows)
			}
		})
	}
}

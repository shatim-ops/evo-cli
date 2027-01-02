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

func TestListVMsInProject_WithCompleteListMatrix(t *testing.T) {
	const (
		vm1 = `{"id":"00000019-1111-4111-8111-000000000301","name":"vm-1","state":"running"}`
		vm2 = `{"id":"00000019-1111-4111-8111-000000000302","name":"vm-2","state":"running"}`
	)

	cases := []struct {
		name           string
		pages          []string
		lastStatus     int
		wantStrictRows int // -1 means incomplete list error
		wantCompatRows int // -1 means error
	}{
		{
			name:           "bare empty JSON array without envelope rejected in strict mode",
			pages:          []string{`[]`},
			lastStatus:     http.StatusOK,
			wantStrictRows: -1,
			wantCompatRows: 0,
		},
		{
			name:           "bare non-empty JSON array without envelope rejected in strict mode",
			pages:          []string{`[` + vm1 + `]`},
			lastStatus:     http.StatusOK,
			wantStrictRows: -1,
			wantCompatRows: 1,
		},
		{
			name:           "empty envelope without total rejected in strict mode",
			pages:          []string{`{"items":[]}`},
			lastStatus:     http.StatusOK,
			wantStrictRows: -1,
			wantCompatRows: 0,
		},
		{
			name:           "short page without total rejected in strict mode",
			pages:          []string{`{"items":[` + vm1 + `]}`},
			lastStatus:     http.StatusOK,
			wantStrictRows: -1,
			wantCompatRows: 1,
		},
		{
			name:           "page 2 HTTP 400 rejected as incomplete",
			pages:          []string{`{"items":[` + vm1 + `],"total":2,"offset":0}`, `{"message":"bad request"}`},
			lastStatus:     http.StatusBadRequest,
			wantStrictRows: -1,
			wantCompatRows: -1,
		},
		{
			name:           "page 2 HTTP 500 rejected as incomplete",
			pages:          []string{`{"items":[` + vm1 + `],"total":2,"offset":0}`, `{"message":"internal error"}`},
			lastStatus:     http.StatusInternalServerError,
			wantStrictRows: -1,
			wantCompatRows: -1,
		},
		{
			name:           "row with blank id rejected in strict mode",
			pages:          []string{`{"items":[{"id":"   ","name":"vm-bad","state":"running"}],"total":1}`},
			lastStatus:     http.StatusOK,
			wantStrictRows: -1,
			wantCompatRows: 1,
		},
		{
			name:           "complete list with active VM accepted",
			pages:          []string{`{"items":[` + vm1 + `],"total":1}`},
			lastStatus:     http.StatusOK,
			wantStrictRows: 1,
			wantCompatRows: 1,
		},
		{
			name:           "complete empty list with total zero accepted",
			pages:          []string{`{"items":[],"total":0}`},
			lastStatus:     http.StatusOK,
			wantStrictRows: 0,
			wantCompatRows: 0,
		},
		{
			name:           "complete multi-page list accepted",
			pages:          []string{`{"items":[` + vm1 + `],"total":2,"offset":0}`, `{"items":[` + vm2 + `],"total":2,"offset":1}`},
			lastStatus:     http.StatusOK,
			wantStrictRows: 2,
			wantCompatRows: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runMode := func(strict bool, want int) {
				calls := 0
				srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet || r.URL.Path != "/api/v1/vms" {
						t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					}
					calls++
					idx := calls - 1
					if idx >= len(tc.pages) {
						idx = len(tc.pages) - 1
					}
					w.Header().Set("Content-Type", "application/json")
					if calls == len(tc.pages) {
						w.WriteHeader(tc.lastStatus)
					}
					_, _ = io.WriteString(w, tc.pages[idx])
				})
				defer srv.Close()

				ctx := t.Context()
				if strict {
					ctx = WithCompleteList(ctx)
				}
				got, err := adapter.ListVMsInProject(ctx, "00000000-0000-4000-8000-0000000000aa")
				if want < 0 {
					if err == nil || !IsIncompleteList(err) || clierrors.Reason(err) != clierrors.CodeAPIError {
						t.Fatalf("strict=%v: got len=%d err=%v (reason=%s incomplete=%v), want incomplete API_ERROR",
							strict, len(got), err, clierrors.Reason(err), IsIncompleteList(err))
					}
					return
				}
				if err != nil || len(got) != want {
					t.Fatalf("strict=%v: got len=%d err=%v, want %d", strict, len(got), err, want)
				}
			}
			runMode(true, tc.wantStrictRows)
			runMode(false, tc.wantCompatRows)
		})
	}
}

func TestListVMsInProject_FiltersForeignProjectID(t *testing.T) {
	const (
		allowedProject = "00000000-0000-4000-8000-0000000000aa"
		foreignProject = "00000000-0000-4000-8000-0000000000ff"
		vmAllowedID    = "00000019-1111-4111-8111-000000000401"
		vmUpperID      = "00000019-1111-4111-8111-000000000402"
		vmEmptyProjID  = "00000019-1111-4111-8111-000000000403"
		vmForeignID    = "00000019-1111-4111-8111-000000000404"
		vmForeignPadID = "00000019-1111-4111-8111-000000000405"
	)
	body := `{"items":[` +
		`{"id":"` + vmAllowedID + `","name":"vm-allowed","state":"running","project_id":"` + allowedProject + `"},` +
		`{"id":"` + vmUpperID + `","name":"vm-upper","state":"running","project_id":"  00000000-0000-4000-8000-0000000000AA  "},` +
		`{"id":"` + vmEmptyProjID + `","name":"vm-empty-proj","state":"running"},` +
		`{"id":"` + vmForeignID + `","name":"vm-foreign","state":"running","project_id":"` + foreignProject + `"},` +
		`{"id":"` + vmForeignPadID + `","name":"vm-foreign-pad","state":"running","project_id":"  ` + foreignProject + `  "}` +
		`],"total":5}`

	for _, strict := range []bool{false, true} {
		srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/api/v1/vms" || r.URL.Query().Get("project_id") != allowedProject {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		})
		ctx := t.Context()
		if strict {
			ctx = WithCompleteList(ctx)
		}
		got, err := adapter.ListVMsInProject(ctx, allowedProject)
		srv.Close()
		if err != nil {
			t.Fatalf("strict=%v: unexpected err=%v", strict, err)
		}
		if len(got) != 3 {
			t.Fatalf("strict=%v: got %d VMs (%+v), want 3 (allowed, uppercase-allowed, omitted)", strict, len(got), got)
		}
		wantIDs := map[string]bool{vmAllowedID: true, vmUpperID: true, vmEmptyProjID: true}
		for _, vm := range got {
			if !wantIDs[vm.ID] {
				t.Fatalf("strict=%v: unexpected VM returned: %+v", strict, vm)
			}
			delete(wantIDs, vm.ID)
		}
		if len(wantIDs) != 0 {
			t.Fatalf("strict=%v: missing expected VMs: %v", strict, wantIDs)
		}
	}
}

func TestInventoryReadOnlySuppressesOptionalNarrowing(t *testing.T) {
	const project = "00000000-0000-4000-8000-0000000000aa"
	narrow := func(ctx context.Context) context.Context {
		return Narrowed(ctx, "/api/v1/vms", "statuses", "running")
	}
	for _, tc := range []struct {
		name      string
		ctx       context.Context
		inventory bool
	}{
		{"user", narrow(t.Context()), false},
		{"strict decoding alone", pager.WithStrictEmpty(narrow(t.Context())), false},
		{"inherited filter", pager.InventoryRead(narrow(t.Context())), true},
		{"nested filter", narrow(pager.InventoryRead(t.Context())), true},
		{"compatibility", WithCompleteList(narrow(t.Context())), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if completeListRequested(tc.ctx) != tc.inventory || pager.IsInventoryRead(tc.ctx) != tc.inventory {
				t.Fatal("inconsistent inventory mode")
			}
			srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if q.Get("project_id") != project || q.Get("limit") != "100" || q.Has("statuses") == tc.inventory || !tc.inventory && q.Get("statuses") != "running" {
					t.Errorf("unexpected query %s", r.URL.RawQuery)
				}
				io.WriteString(w, `{"items":[],"total":0}`)
			})
			defer srv.Close()
			if _, err := adapter.ListVMsInProject(tc.ctx, project); err != nil {
				t.Fatal(err)
			}
		})
	}
}

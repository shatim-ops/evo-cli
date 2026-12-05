// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestDestroy_LostAddressDeleteResponse(t *testing.T) {
	rec := runningRecord()
	rec.VMIP, rec.FloatingIPID = "", ""
	eng, cloud, _ := destroyFixture(t, rec)
	mark := state.LostFloatingIP{ID: "fip-extra", Name: "extra", ProjectID: rec.ProjectID, VMID: rec.VMID}
	other := state.LostFloatingIP{ID: "fip-other", Name: "other", ProjectID: rec.ProjectID, VMID: "other-vm"}
	sf := readState(t, eng.StateDir)
	sf.LostFloatingIPs = []state.LostFloatingIP{mark, other}
	if err := state.Write(state.DefaultPath(eng.StateDir), sf); err != nil {
		t.Fatal(err)
	}

	var reads, deletes atomic.Int32
	adapter := faultAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/floating-ips/"+mark.ID {
			t.Errorf("unexpected address request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			reads.Add(1)
			if deletes.Load() == 0 {
				fmt.Fprintf(w, `{"id":%q,"state":"available"}`, mark.ID)
				return
			}
		case http.MethodDelete:
			if r.URL.Query().Get("project_id") != rec.ProjectID {
				t.Errorf("release used the wrong project: %s", r.URL)
			}
			if deletes.Add(1) == 1 {
				// The address is now gone. Close the connection before sending headers.
				panic(http.ErrAbortHandler)
			}
		default:
			t.Errorf("unexpected address request: %s %s", r.Method, r.URL)
		}
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `[{"message":"floating IP not found"}]`)
	})
	cloud.getFloatingIPFn = adapter.GetFloatingIP
	cloud.deleteFloatingIPFn = adapter.DeleteFloatingIP

	for attempt, want := range [][]state.LostFloatingIP{{mark, other}, {other}} {
		previousReads := reads.Load()
		var result DestroyResult
		if err := eng.Destroy(t.Context(), DestroyOptions{Force: true, Result: &result}); err != nil {
			t.Fatal(err)
		}
		sf := readState(t, eng.StateDir)
		if deletes.Load() != 1 || reads.Load() <= previousReads {
			t.Fatalf("attempt %d: DELETEs=%d, new GETs=%d; want one DELETE overall and a GET this attempt", attempt+1, deletes.Load(), reads.Load()-previousReads)
		}
		pending := attempt == 0
		if result.CleanupPending != pending || (sf.ActiveDeployment() != nil) != pending || !slices.Equal(sf.LostFloatingIPs, want) {
			t.Fatalf("attempt %d: pending=%v, active=%+v, address receipts=%+v; want pending=%v, receipts=%+v", attempt+1, result.CleanupPending, sf.ActiveDeployment(), sf.LostFloatingIPs, pending, want)
		}
	}
}

func TestDestroy_VMDeleteWaitHTTPStatuses(t *testing.T) {
	const vmID, projectID = "vm-1", "fixture-project"
	for _, tc := range []struct {
		status      int
		wantDeletes int32
	}{
		{0, 3}, // Connection closed before any HTTP response.
		{400, 2}, {401, 2}, {403, 2}, {404, 2}, {409, 3}, {422, 3}, {429, 2}, {499, 2},
		{500, 3}, {501, 3}, {502, 3}, {503, 3}, {504, 3}, {599, 3}, {600, 2},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			var deletes, reads atomic.Int32
			initialStatus := http.StatusConflict
			if tc.status == http.StatusUnprocessableEntity {
				initialStatus = tc.status
			}
			eng, _ := newTestEngine(t, &mockCloudAPI{}, newMockDeployer())
			eng.Timings.DeletableWaitTimeout = time.Minute
			eng.Cloud = faultAdapter(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/vms/"+vmID {
					t.Errorf("unexpected VM request: %s %s", r.Method, r.URL)
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case http.MethodGet:
					reads.Add(1)
					io.WriteString(w, `{"id":"vm-1","status":"creating"}`)
				case http.MethodDelete:
					if r.URL.Query().Get("project_id") != projectID {
						t.Errorf("VM deletion used the wrong project: %s", r.URL)
					}
					switch deletes.Add(1) {
					case 1:
						// Only a transitional refusal starts the wait.
						w.WriteHeader(initialStatus)
					case 2:
						if tc.status == 0 {
							panic(http.ErrAbortHandler)
						}
						w.WriteHeader(tc.status)
					default:
						w.WriteHeader(http.StatusNoContent)
						return
					}
					if tc.status == http.StatusNotFound {
						io.WriteString(w, `[{"message":"resource not found"}]`)
					}
				default:
					t.Errorf("unexpected VM request: %s %s", r.Method, r.URL)
				}
			})

			err := eng.deleteVMWhenDeletable(t.Context(), vmID, projectID)
			if got := deletes.Load(); got != tc.wantDeletes || reads.Load() != 1 || (err == nil) != (tc.wantDeletes == 3) {
				t.Errorf("DELETEs=%d, GETs=%d, err=%v; want %d DELETEs, one GET", got, reads.Load(), err, tc.wantDeletes)
			}
			// Some adapters expose a typed status; others classify 404 or 429 by reason.
			if got := isTransientServerError(&provision.StatusError{Status: tc.status}); got != (tc.status >= 500 && tc.status < 600) {
				t.Errorf("typed HTTP %d: transient server error = %v", tc.status, got)
			}
		})
	}
}

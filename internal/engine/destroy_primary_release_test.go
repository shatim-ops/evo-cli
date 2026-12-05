// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestDestroy_PrimaryFloatingIPLostDeleteResponse(t *testing.T) {
	for _, tc := range []struct {
		name     string
		readback []string
	}{
		{"confirmed immediately", []string{"gone"}},
		{"unconfirmed until a later destroy", []string{"unreadable", "deleting", "rebound", "gone"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := runningRecord()
			eng, cloud, _ := destroyFixture(t, rec)
			var deletes, reads atomic.Int32
			var readback atomic.Value
			adapter := faultAdapter(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/floating-ips/"+rec.FloatingIPID {
					t.Errorf("unexpected address request: %s %s", r.Method, r.URL)
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case http.MethodDelete:
					if r.URL.Query().Get("project_id") != rec.ProjectID {
						t.Errorf("release used the wrong project: %s", r.URL)
					}
					if deletes.Add(1) == 1 {
						// Apply the release and close the connection without a reply.
						panic(http.ErrAbortHandler)
					}
					w.WriteHeader(http.StatusNoContent)
				case http.MethodGet:
					if deletes.Load() == 0 {
						fmt.Fprintf(w, `{"id":%q,"state":"available"}`, rec.FloatingIPID)
						return
					}
					reads.Add(1)
					switch readback.Load() {
					case "gone":
						w.WriteHeader(http.StatusNotFound)
						io.WriteString(w, `[{"message":"floating IP not found"}]`)
					case "unreadable":
						w.WriteHeader(http.StatusForbidden)
					case "deleting":
						fmt.Fprintf(w, `{"id":%q,"state":"deleting"}`, rec.FloatingIPID)
					case "rebound":
						fmt.Fprintf(w, `{"id":%q,"vm":{"id":"other-vm"}}`, rec.FloatingIPID)
					}
				default:
					t.Errorf("unexpected request: %s", r.Method)
				}
			})
			cloud.deleteFloatingIPFn = adapter.DeleteFloatingIP
			cloud.getFloatingIPFn = adapter.GetFloatingIP
			for _, observation := range tc.readback {
				readback.Store(observation)
				previousReads := reads.Load()
				var result DestroyResult
				if err := eng.Destroy(t.Context(), DestroyOptions{Force: true, Result: &result}); err != nil {
					t.Fatalf("%s: destroy: %v", observation, err)
				}
				if deletes.Load() != 1 || reads.Load() <= previousReads {
					t.Fatalf("%s: DELETEs=%d, new GETs=%d; want one DELETE overall and a GET this attempt", observation, deletes.Load(), reads.Load()-previousReads)
				}
				active := readActive(t, eng.StateDir)
				pending := observation != "gone"
				if result.CleanupPending != pending || (active != nil) != pending {
					t.Fatalf("%s: cleanup_pending=%v, deployment=%+v", observation, result.CleanupPending, active)
				}
				if active != nil && (active.Status != "destroying" || active.VMID != rec.VMID || active.FloatingIPID != rec.FloatingIPID || active.ProjectID != rec.ProjectID) {
					t.Fatalf("%s: incomplete address receipt: %+v", observation, active)
				}
			}
		})
	}
}

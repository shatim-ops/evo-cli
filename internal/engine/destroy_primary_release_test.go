// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shatim-ops/evo-cli/internal/provision"
)

func TestDestroy_PrimaryFloatingIPReleasePoll(t *testing.T) {
	for _, tc := range []struct {
		name       string
		deleteCode int
		replies    []string
		wantReads  int32
		refreshes  int32
		pending    bool
	}{
		{"delayed", 204, []string{"available", "deleting", "gone"}, 3, 0, false},
		{"delete 404", 404, []string{"deleting", "gone"}, 2, 0, false},
		{"lost delete reply", 0, []string{"deleting", "gone"}, 2, 0, false},
		{"transient reads", 204, []string{"server error", "offline", "gone"}, 3, 0, false},
		{"visible", 204, []string{"available"}, 5, 0, true},
		{"unavailable", 204, []string{"server error"}, 5, 0, true},
		{"expired", 204, []string{"401", "gone"}, 2, 1, false},
		{"refused again", 204, []string{"401", "deleting", "401", "gone"}, 3, 1, true},
		{"wrong resource 404", 204, []string{"wrong resource", "gone"}, 1, 0, true},
		{"ambiguous 404", 204, []string{"ambiguous", "gone"}, 1, 0, true},
		{"foreign card", 204, []string{"other", "gone"}, 1, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := runningRecord()
			eng, cloud, out := destroyFixture(t, rec)
			var deletes, reads, tokens atomic.Int32
			eng.Auth = &countingTokenProvider{inner: eng.Auth, calls: &tokens}
			adapter := faultAdapter(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/floating-ips/"+rec.FloatingIPID {
					t.Errorf("unexpected address request: %s %s", r.Method, r.URL)
				}
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodDelete {
					deletes.Add(1)
					tokens.Store(0) // Count refreshes during confirmation only.
					if tc.deleteCode == 0 {
						panic(http.ErrAbortHandler)
					}
					w.WriteHeader(tc.deleteCode)
					if tc.deleteCode == http.StatusNotFound {
						io.WriteString(w, `[{"message":"floating IP not found"}]`)
					}
					return
				}
				if r.Method != http.MethodGet {
					t.Errorf("unexpected method %s", r.Method)
				}
				reply := "available"
				if deletes.Load() != 0 {
					reply = tc.replies[min(int(reads.Add(1)), len(tc.replies))-1]
				}
				switch reply {
				case "gone":
					w.WriteHeader(http.StatusNotFound)
					io.WriteString(w, `[{"message":"floating IP not found"}]`)
				case "ambiguous":
					w.WriteHeader(http.StatusNotFound)
					io.WriteString(w, `{"error_msg":"Not Found"}`)
				case "wrong resource":
					w.WriteHeader(http.StatusNotFound)
					io.WriteString(w, `[{"code":"vm_not_found","message":"VM not found"}]`)
				case "other":
					io.WriteString(w, `{"id":"other","state":"available"}`)
				case "401":
					w.WriteHeader(http.StatusUnauthorized)
				case "server error":
					w.WriteHeader(http.StatusInternalServerError)
				case "offline":
					panic(http.ErrAbortHandler)
				default:
					fmt.Fprintf(w, `{"id":%q,"state":%q}`, rec.FloatingIPID, reply)
				}
			})
			cloud.deleteFloatingIPFn = adapter.DeleteFloatingIP
			cloud.getFloatingIPFn = adapter.GetFloatingIP
			var result DestroyResult
			if err := eng.Destroy(t.Context(), DestroyOptions{Force: true, Result: &result}); err != nil {
				t.Fatal(err)
			}
			if deletes.Load() != 1 || reads.Load() != tc.wantReads || tokens.Load() != tc.refreshes {
				t.Fatalf("DELETE=%d post-delete GET=%d refreshes=%d, want 1/%d/%d", deletes.Load(), reads.Load(), tokens.Load(), tc.wantReads, tc.refreshes)
			}
			sf := readState(t, eng.StateDir)
			if result.CleanupPending != tc.pending || strings.Contains(out.String(), "release not confirmed") != tc.pending {
				t.Fatalf("cleanup_pending=%v, output: %s", result.CleanupPending, out)
			}
			if tc.pending {
				if len(sf.Deployments) != 1 || sf.Deployments[0].FloatingIPID != rec.FloatingIPID || sf.Deployments[0].Status != "destroying" {
					t.Fatalf("missing address receipt: %+v", sf.Deployments)
				}
			} else if len(sf.Deployments) != 0 {
				t.Fatalf("deployments after confirmed release: %+v", sf.Deployments)
			}
		})
	}
}

func TestReleaseFloatingIP_ConfirmationBackoff(t *testing.T) {
	for _, tc := range []struct {
		name  string
		wait  time.Duration
		reads int
		want  error
	}{
		{"cancel during first wait", time.Second / 2, 1, context.Canceled},
		{"still visible", 15 * time.Second, 5, errFloatingIPReleaseUnconfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rec := runningRecord()
				eng, cloud, _ := destroyFixture(t, rec)
				eng.Timings = Timings{} // Production intervals in virtual time.
				reads := 0
				cloud.getFloatingIPFn = func(_ context.Context, id string) (*provision.FloatingIP, error) {
					if len(cloud.deletedFIPs) > 0 {
						reads++
					}
					return &provision.FloatingIP{ID: id, IPAddress: rec.VMIP, State: "available"}, nil
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				start := time.Now()
				if tc.want == context.Canceled {
					time.AfterFunc(tc.wait, cancel)
				}
				err := eng.releaseFloatingIP(ctx, &rec)
				if !errors.Is(err, tc.want) || !time.Now().Equal(start.Add(tc.wait)) || reads != tc.reads || len(cloud.deletedFIPs) != 1 {
					t.Fatalf("at %v: err=%v GET=%d DELETE=%v", time.Now(), err, reads, cloud.deletedFIPs)
				}
			})
		})
	}
}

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

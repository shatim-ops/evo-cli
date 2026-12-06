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
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestDestroy_ConfirmationGETAfterAcceptedDelete(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses []int
	}{
		{"conflict then bad request", []int{409, 400}},
		{"unauthorized", []int{401}},
		{"forbidden", []int{403}},
		{"rate limited", []int{429}},
		{"transitional then gone", []int{422, 404}},
		{"unavailable then gone", []int{503, 404}},
		{"renewed token then gone", []int{401, 404}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := runningRecord()
			rec.OpenedRules = []state.SGRule{{ID: "rule-1", SecurityGroupID: "sg-1", Port: "53/udp"}}
			eng, cloud, _ := destroyFixture(t, rec)
			eng.Timings.DestroyPollTimeout = time.Minute
			var deletes, polls atomic.Int32
			var renewedToken string
			adapter := faultAdapter(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/vms/"+rec.VMID {
					t.Errorf("unexpected VM request: %s %s", r.Method, r.URL)
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case http.MethodDelete:
					deletes.Add(1)
					w.WriteHeader(http.StatusAccepted)
				case http.MethodGet:
					if deletes.Load() == 0 {
						fmt.Fprintf(w, `{"id":%q,"status":"running"}`, rec.VMID)
						return
					}
					i := int(polls.Add(1)) - 1
					if i == 1 && renewedToken != "" && r.Header.Get("Authorization") != "Bearer "+renewedToken {
						t.Error("the second GET did not use the renewed token")
					}
					status := http.StatusNotFound
					if i < len(tc.statuses) {
						status = tc.statuses[i]
					}
					w.WriteHeader(status)
					io.WriteString(w, `[{"message":"VM lookup failed"}]`)
				default:
					t.Errorf("unexpected VM request: %s %s", r.Method, r.URL)
				}
			})
			if tc.name == "renewed token then gone" {
				prefix := httpretry.NewRequestID()
				var exchanges atomic.Int32
				iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprintf(w, `{"access_token":"%s-%d","expires_in":3600}`, prefix, exchanges.Add(1))
				}))
				t.Cleanup(iam.Close)
				old := auth.IAMEndpoint
				auth.IAMEndpoint = iam.URL
				t.Cleanup(func() { auth.IAMEndpoint = old })
				eng.Auth = auth.NewIAMProvider(auth.Credentials{KeyID: "test-key", Secret: "test-secret"}, iam.Client(), nil)
				token, err := eng.Auth.Token(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				adapter.SetToken(token.Value)
				renewedToken = prefix + "-2"
			}
			cloud.getVMFn = adapter.GetVM
			cloud.deleteVMFn = func(ctx context.Context, id string) error {
				return adapter.DeleteVMInProject(ctx, id, rec.ProjectID)
			}
			var result DestroyResult
			err := eng.Destroy(t.Context(), DestroyOptions{Force: true, Result: &result})
			if deletes.Load() != 1 || int(polls.Load()) != len(tc.statuses) {
				t.Fatalf("DELETEs=%d, post-DELETE GETs=%d, want one DELETE and GETs %v", deletes.Load(), polls.Load(), tc.statuses)
			}
			saved := readState(t, eng.StateDir).FindDeployment(rec.ID)
			last := tc.statuses[len(tc.statuses)-1]
			if last == http.StatusNotFound {
				if err != nil || result.CleanupPending || saved != nil {
					t.Fatalf("confirmed 404: err=%v, pending=%v, record=%+v", err, result.CleanupPending, saved)
				}
				return
			}
			if !errors.Is(err, ErrDeletionUnconfirmed) || !result.CleanupPending || result.VMID != rec.VMID || result.FloatingIPID != rec.FloatingIPID {
				t.Fatalf("GET %d lost partial outcome: result=%+v, err=%v", last, result, err)
			}
			if last == http.StatusTooManyRequests {
				if !errors.Is(err, &clerrors.CLIError{Code: clerrors.CodeAPIRateLimited}) {
					t.Errorf("missing rate limit refusal: %v", err)
				}
			} else if provision.HTTPStatus(err) != last {
				t.Errorf("missing HTTP %d refusal: %v", last, err)
			}
			if saved == nil || saved.Status != "destroying" || saved.FloatingIPID != rec.FloatingIPID || !slices.Equal(saved.OpenedRules, rec.OpenedRules) ||
				len(cloud.deletedFIPs) != 0 || len(cloud.deletedRules) != 0 {
				t.Fatalf("GET %d: record=%+v, deleted addresses=%v rules=%v", last, saved, cloud.deletedFIPs, cloud.deletedRules)
			}
		})
	}
}

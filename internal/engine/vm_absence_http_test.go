// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	stderrors "errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestListedVMInProject_AndWaitVMGone_RealHTTPMatrix(t *testing.T) {
	const (
		projID  = "00000000-0000-4000-8000-0000000000aa"
		vmID    = "00000019-1111-4111-8111-000000000401"
		otherID = "00000019-1111-4111-8111-000000000402"
	)

	cases := []struct {
		name              string
		pages             []string
		page2Status       int
		wantListed        bool
		wantConfirmedGone bool
	}{
		{
			name:              "bare_empty_array",
			pages:             []string{`[]`},
			wantListed:        false,
			wantConfirmedGone: false,
		},
		{
			name:              "bare_non_empty_array",
			pages:             []string{`[{"id":"` + otherID + `","name":"other","state":"running"}]`},
			wantListed:        false,
			wantConfirmedGone: false,
		},
		{
			name:              "empty_items_without_total",
			pages:             []string{`{"items":[]}`},
			wantListed:        false,
			wantConfirmedGone: false,
		},
		{
			name:              "short_page_without_total",
			pages:             []string{`{"items":[{"id":"` + otherID + `","name":"other","state":"running"}]}`},
			wantListed:        false,
			wantConfirmedGone: false,
		},
		{
			name:              "page2_http_400",
			pages:             []string{`{"items":[{"id":"` + otherID + `","name":"other","state":"running"}],"total":2,"offset":0}`, `{"message":"bad page 2"}`},
			page2Status:       http.StatusBadRequest,
			wantListed:        false,
			wantConfirmedGone: false,
		},
		{
			name:              "page2_http_500",
			pages:             []string{`{"items":[{"id":"` + otherID + `","name":"other","state":"running"}],"total":2,"offset":0}`, `{"message":"server error"}`},
			page2Status:       http.StatusInternalServerError,
			wantListed:        false,
			wantConfirmedGone: false,
		},
		{
			name:              "complete_list_with_active_vm",
			pages:             []string{`{"items":[{"id":"` + vmID + `","name":"target","state":"running"}],"total":1}`},
			wantListed:        true,
			wantConfirmedGone: false,
		},
		{
			name:              "complete_empty_list_with_total_zero",
			pages:             []string{`{"items":[],"total":0}`},
			wantListed:        false,
			wantConfirmedGone: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmID:
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"message":"not found"}`)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
					offset := r.URL.Query().Get("offset")
					if offset == "" || offset == "0" {
						_, _ = io.WriteString(w, tc.pages[0])
						return
					}
					if tc.page2Status != 0 {
						w.WriteHeader(tc.page2Status)
					}
					if len(tc.pages) > 1 {
						_, _ = io.WriteString(w, tc.pages[1])
						return
					}
					_, _ = io.WriteString(w, `{"items":[],"total":0}`)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()

			adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
			var out bytes.Buffer
			eng := &Engine{
				Config:  config.Config{ProjectID: projID},
				Auth:    &mockTokenProvider{token: auth.Token{Value: "test-token"}},
				Cloud:   adapter,
				Printer: output.NewWithWriter(&out, output.ModePlain, false),
				Timings: Timings{
					DestroyPollInterval: 5 * time.Millisecond,
					DestroyPollTimeout:  35 * time.Millisecond,
				},
			}

			ctx := httpretry.Once(t.Context())
			listed, confirmedAbsent := eng.ListedVMInProject(ctx, projID, vmID)
			if (listed != nil) != tc.wantListed || confirmedAbsent != tc.wantConfirmedGone {
				t.Fatalf("ListedVMInProject = (listed=%v, confirmedAbsent=%v), want (listed=%v, confirmedAbsent=%v)",
					listed != nil, confirmedAbsent, tc.wantListed, tc.wantConfirmedGone)
			}

			gone, _, err := eng.WaitVMGoneInProject(ctx, projID, vmID)
			if err != nil || gone != tc.wantConfirmedGone {
				t.Fatalf("WaitVMGoneInProject = %v, %v, want %v, nil", gone, err, tc.wantConfirmedGone)
			}
		})
	}
}

func TestCheckedRecord_ThreeStatesAndDestroySafety_RealHTTP(t *testing.T) {
	const (
		projID  = "00000000-0000-4000-8000-0000000000bb"
		vmID    = "00000019-1111-4111-8111-000000000501"
		otherID = "00000019-1111-4111-8111-000000000502"
		fipID   = "00000021-1111-4111-8111-000000000521"
	)

	cases := []struct {
		name             string
		pages            []string
		page1Status      int
		page2Status      int
		wantListed       bool
		wantVMGone       bool
		wantContradicted bool
		wantErr          bool
		wantDestroyErr   bool
		wantFIPDeleted   bool
	}{
		{
			name:             "listed_in_project_contradicts_get_404",
			pages:            []string{`{"items":[{"id":"` + vmID + `","name":"web","state":"deleting"}],"total":1}`},
			wantListed:       true,
			wantVMGone:       false,
			wantContradicted: true,
			wantErr:          false,
			wantDestroyErr:   true,
			wantFIPDeleted:   false,
		},
		{
			name:             "confirmed_absent_with_total_zero",
			pages:            []string{`{"items":[],"total":0}`},
			wantListed:       false,
			wantVMGone:       true,
			wantContradicted: false,
			wantErr:          false,
			wantDestroyErr:   false,
			wantFIPDeleted:   true,
		},
		{
			name:             "unknown_bare_empty_array",
			pages:            []string{`[]`},
			wantListed:       false,
			wantVMGone:       false,
			wantContradicted: false,
			wantErr:          true,
			wantDestroyErr:   true,
			wantFIPDeleted:   false,
		},
		{
			name:             "unknown_bare_non_empty_array",
			pages:            []string{`[{"id":"` + otherID + `","name":"other","state":"running"}]`},
			wantListed:       false,
			wantVMGone:       false,
			wantContradicted: false,
			wantErr:          true,
			wantDestroyErr:   true,
			wantFIPDeleted:   false,
		},
		{
			name:             "unknown_missing_total_empty_items",
			pages:            []string{`{"items":[]}`},
			wantListed:       false,
			wantVMGone:       false,
			wantContradicted: false,
			wantErr:          true,
			wantDestroyErr:   true,
			wantFIPDeleted:   false,
		},
		{
			name:             "unknown_short_page_without_total",
			pages:            []string{`{"items":[{"id":"` + otherID + `","name":"other","state":"running"}]}`},
			wantListed:       false,
			wantVMGone:       false,
			wantContradicted: false,
			wantErr:          true,
			wantDestroyErr:   true,
			wantFIPDeleted:   false,
		},
		{
			name:             "unknown_page2_http_400",
			pages:            []string{`{"items":[{"id":"` + otherID + `","name":"other","state":"running"}],"total":2,"offset":0}`, `{"message":"bad page 2"}`},
			page2Status:      http.StatusBadRequest,
			wantListed:       false,
			wantVMGone:       false,
			wantContradicted: false,
			wantErr:          true,
			wantDestroyErr:   true,
			wantFIPDeleted:   false,
		},
		{
			name:             "unknown_page2_http_500",
			pages:            []string{`{"items":[{"id":"` + otherID + `","name":"other","state":"running"}],"total":2,"offset":0}`, `{"message":"server error"}`},
			page2Status:      http.StatusInternalServerError,
			wantListed:       false,
			wantVMGone:       false,
			wantContradicted: false,
			wantErr:          true,
			wantDestroyErr:   true,
			wantFIPDeleted:   false,
		},
		{
			name:             "unknown_list_http_500",
			pages:            []string{`{"message":"list unavailable"}`},
			page1Status:      http.StatusInternalServerError,
			wantListed:       false,
			wantVMGone:       false,
			wantContradicted: false,
			wantErr:          true,
			wantDestroyErr:   true,
			wantFIPDeleted:   false,
		},
		{
			name:             "unknown_corrupted_empty_id_row",
			pages:            []string{`{"items":[{"id":"","name":"corrupt","state":"running"}],"total":1}`},
			wantListed:       false,
			wantVMGone:       false,
			wantContradicted: false,
			wantErr:          true,
			wantDestroyErr:   true,
			wantFIPDeleted:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var vmDeletes, fipDeletes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmID:
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"message":"not found"}`)
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/vms/"+vmID:
					vmDeletes.Add(1)
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"message":"not found"}`)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
					offset := r.URL.Query().Get("offset")
					if offset == "" || offset == "0" {
						if tc.page1Status != 0 {
							w.WriteHeader(tc.page1Status)
						}
						_, _ = io.WriteString(w, tc.pages[0])
						return
					}
					if tc.page2Status != 0 {
						w.WriteHeader(tc.page2Status)
					}
					if len(tc.pages) > 1 {
						_, _ = io.WriteString(w, tc.pages[1])
						return
					}
					_, _ = io.WriteString(w, `{"items":[],"total":0}`)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
					_, _ = io.WriteString(w, `{"items":[{"id":"`+fipID+`","name":"evo-web","ip_address":"203.0.113.50","state":"available"}],"total":1}`)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipID:
					if fipDeletes.Load() > 0 {
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, `[{"message":"floating IP not found"}]`)
						return
					}
					_, _ = io.WriteString(w, `{"id":"`+fipID+`","name":"evo-web","ip_address":"203.0.113.50","state":"available"}`)
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipID:
					fipDeletes.Add(1)
					w.WriteHeader(http.StatusNoContent)
				case r.Method == http.MethodGet && (r.URL.Path == "/api/v1/interfaces" || r.URL.Path == "/api/v1/security-groups"):
					_, _ = io.WriteString(w, `{"items":[],"total":0}`)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()

			dir := t.TempDir()
			rec := state.DeploymentRecord{
				ID:              "dep-checked-record",
				VMID:            vmID,
				VMName:          "web",
				VMIP:            "203.0.113.50",
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
				ProjectID:       projID,
				Status:          "destroying",
				CreatedAt:       time.Now(),
				UpdatedAt:       time.Now(),
			}
			sf := &state.File{Version: 1, Deployments: []state.DeploymentRecord{rec}}
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
			var out bytes.Buffer
			eng := &Engine{
				Config:   config.Config{ProjectID: projID},
				Auth:     &mockTokenProvider{token: auth.Token{Value: "test-token"}},
				Cloud:    adapter,
				Printer:  output.NewWithWriter(&out, output.ModePlain, false),
				StateDir: dir,
				Timings: Timings{
					DestroyPollInterval: 5 * time.Millisecond,
					DestroyPollTimeout:  40 * time.Millisecond,
					FIPRetryInterval:    time.Millisecond,
				},
			}

			ctx := httpretry.Once(t.Context())
			vm, vmGone, contradicted, _, err := eng.checkedRecord(ctx, rec)
			if (vm != nil) != tc.wantListed || vmGone != tc.wantVMGone || contradicted != tc.wantContradicted || (err != nil) != tc.wantErr {
				t.Fatalf("checkedRecord = (vm=%v, vmGone=%v, contradicted=%v, err=%v), want (vm=%v, vmGone=%v, contradicted=%v, err=%v)",
					vm != nil, vmGone, contradicted, err, tc.wantListed, tc.wantVMGone, tc.wantContradicted, tc.wantErr)
			}
			if tc.wantErr {
				if !stderrors.Is(err, ErrVMListUnconfirmed) {
					t.Fatalf("checkedRecord unknown error must wrap ErrVMListUnconfirmed, got %v", err)
				}
				if clerrors.Reason(err) == clerrors.CodeVMNotFound || clerrors.Reason(err) == clerrors.CodeNotFound {
					t.Fatalf("checkedRecord unknown error must not look like NOT_FOUND, got %s (%v)", clerrors.Reason(err), err)
				}
			}

			var res DestroyResult
			destroyErr := eng.Destroy(ctx, DestroyOptions{Force: true, Result: &res})
			if (destroyErr != nil) != tc.wantDestroyErr {
				t.Fatalf("Destroy err=%v, wantErr=%v (result=%+v)", destroyErr, tc.wantDestroyErr, res)
			}
			if gotFIP := fipDeletes.Load() > 0; gotFIP != tc.wantFIPDeleted {
				t.Fatalf("FIP deleted = %v (count=%d), want %v", gotFIP, fipDeletes.Load(), tc.wantFIPDeleted)
			}
			after := readState(t, dir)
			if tc.wantDestroyErr {
				if after.ActiveDeployment() == nil {
					t.Fatalf("deployment record must be kept when VM absence is not confirmed")
				}
				if res.VMAlreadyDeleted {
					t.Fatalf("VMAlreadyDeleted must be false when VM absence is not confirmed")
				}
				if tc.wantErr && vmDeletes.Load() != 0 {
					t.Fatalf("Destroy must not send VM DELETE on unknown list state, sent %d", vmDeletes.Load())
				}
			} else {
				if after.ActiveDeployment() != nil {
					t.Fatalf("deployment record should be cleared after confirmed absence, got %+v", after.ActiveDeployment())
				}
				if !res.VMAlreadyDeleted {
					t.Fatalf("expected VMAlreadyDeleted=true after confirmed absence, got %+v", res)
				}
				if vmDeletes.Load() != 0 {
					t.Fatalf("Destroy must not resend DELETE VM when checkedRecord already confirmed absence, sent %d", vmDeletes.Load())
				}
			}
		})
	}
}

// Active deployment receiving GET 404 -> LIST running -> DELETE 404 -> LIST running
// must not bypass complete project VM list verification or release FIP A; once
// the list confirms absence with {"items":[],"total":0}, retry releases FIP A
// without sending a second DELETE VM.
func TestDestroy_ActiveVMDelete404StillListed_RequiresCompleteListConfirmation(t *testing.T) {
	const (
		projID = "00000000-0000-4000-8000-0000000000cc"
		vmID   = "00000019-1111-4111-8111-000000000511"
		fipA   = "00000021-1111-4111-8111-000000000531"
		fipB   = "00000022-1111-4111-8111-000000000532"
		ifA    = "00000031-1111-4111-8111-000000000531"
		ifB    = "00000032-1111-4111-8111-000000000532"
		ipA    = "203.0.113.51"
		ipB    = "203.0.113.52"
	)

	var vmAbsent atomic.Bool
	var vmDeletes, fipADeletes, fipBDeletes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		absent := vmAbsent.Load()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmID:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"not found"}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/vms/"+vmID:
			vmDeletes.Add(1)
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"not found"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
			if absent {
				_, _ = io.WriteString(w, `{"items":[],"total":0}`)
				return
			}
			_, _ = io.WriteString(w, `{"items":[{"id":"`+vmID+`","name":"web","state":"running","interfaces":[`+
				`{"id":"`+ifA+`","name":"eth0","primary":true,"floating_ip":{"id":"`+fipA+`","name":"evo-web","ip_address":"`+ipA+`","state":"in_use"}},`+
				`{"id":"`+ifB+`","name":"eth1","primary":false,"floating_ip":{"id":"`+fipB+`","name":"user-b","ip_address":"`+ipB+`","state":"in_use"}}`+
				`]}],"total":1}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
			if fipADeletes.Load() > 0 {
				_, _ = io.WriteString(w, `{"items":[{"id":"`+fipB+`","name":"user-b","ip_address":"`+ipB+`","state":"available"}],"total":1}`)
				return
			}
			_, _ = io.WriteString(w, `{"items":[`+
				`{"id":"`+fipA+`","name":"evo-web","ip_address":"`+ipA+`","state":"available"},`+
				`{"id":"`+fipB+`","name":"user-b","ip_address":"`+ipB+`","state":"available"}`+
				`],"total":2}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipA:
			if fipADeletes.Load() > 0 {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `[{"message":"floating IP not found"}]`)
				return
			}
			_, _ = io.WriteString(w, `{"id":"`+fipA+`","name":"evo-web","ip_address":"`+ipA+`","state":"available"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipB:
			_, _ = io.WriteString(w, `{"id":"`+fipB+`","name":"user-b","ip_address":"`+ipB+`","state":"available"}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipA:
			fipADeletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipB:
			fipBDeletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && (r.URL.Path == "/api/v1/interfaces" || r.URL.Path == "/api/v1/security-groups"):
			_, _ = io.WriteString(w, `{"items":[],"total":0}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	rec := state.DeploymentRecord{
		ID:              "dep-active-delete-404",
		VMID:            vmID,
		VMName:          "web",
		VMIP:            ipA,
		FloatingIPID:    fipA,
		FloatingIPOwned: true,
		ProjectID:       projID,
		Status:          "active",
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}
	if err := state.Write(state.DefaultPath(dir), &state.File{Version: 1, Deployments: []state.DeploymentRecord{rec}}); err != nil {
		t.Fatal(err)
	}

	adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
	var out bytes.Buffer
	eng := &Engine{
		Config:   config.Config{ProjectID: projID},
		Auth:     &mockTokenProvider{token: auth.Token{Value: "test-token"}},
		Cloud:    adapter,
		Printer:  output.NewWithWriter(&out, output.ModePlain, false),
		StateDir: dir,
		Timings: Timings{
			DestroyPollInterval: 5 * time.Millisecond,
			DestroyPollTimeout:  40 * time.Millisecond,
			FIPRetryInterval:    time.Millisecond,
		},
	}

	ctx := httpretry.Once(t.Context())
	// Step 1: active -> GET 404 -> LIST running -> DELETE 404 -> LIST running.
	var res1 DestroyResult
	err1 := eng.Destroy(ctx, DestroyOptions{Force: true, Result: &res1})
	if err1 == nil || !stderrors.Is(err1, ErrDeletionUnconfirmed) {
		t.Fatalf("step 1 want ErrDeletionUnconfirmed on contradictory DELETE 404 + LIST running, got %v (res=%+v)", err1, res1)
	}
	if errMsg := err1.Error(); !strings.Contains(errMsg, "404") || strings.Contains(errMsg, "accepted the deletion") || strings.Contains(errMsg, "after 40ms") {
		t.Fatalf("step 1 contradictory DELETE 404 must report 404 contradiction rather than accepted poll timeout, got: %s", errMsg)
	}
	if res1.VMAlreadyDeleted {
		t.Fatalf("step 1 must not mark VMAlreadyDeleted when list still contains VM: %+v", res1)
	}
	if vmDeletes.Load() != 1 || fipADeletes.Load() != 0 || fipBDeletes.Load() != 0 {
		t.Fatalf("step 1 DELETE counts: vm=%d (want 1) fipA=%d (want 0) fipB=%d (want 0)",
			vmDeletes.Load(), fipADeletes.Load(), fipBDeletes.Load())
	}
	after1 := readState(t, dir)
	if active1 := after1.ActiveDeployment(); active1 == nil || active1.Status != "destroying" {
		t.Fatalf("step 1 must keep deployment record in destroying status, got %+v", active1)
	}

	// Step 2: once list returns {"items":[],"total":0}, retry releases FIP A
	// cleanly without sending a second DELETE VM or touching FIP B.
	vmAbsent.Store(true)
	var res2 DestroyResult
	if err2 := eng.Destroy(ctx, DestroyOptions{Force: true, Result: &res2}); err2 != nil {
		t.Fatalf("step 2 want cleanup success after total=0, got %v (res=%+v)", err2, res2)
	}
	if !res2.VMAlreadyDeleted {
		t.Fatalf("step 2 want VMAlreadyDeleted=true, got %+v", res2)
	}
	if vmDeletes.Load() != 1 || fipADeletes.Load() != 1 || fipBDeletes.Load() != 0 {
		t.Fatalf("step 2 DELETE counts: vm=%d (want 1 total) fipA=%d (want 1) fipB=%d (want 0)",
			vmDeletes.Load(), fipADeletes.Load(), fipBDeletes.Load())
	}
	if after2 := readState(t, dir); after2.ActiveDeployment() != nil {
		t.Fatalf("step 2 must retire deployment record, got %+v", after2.ActiveDeployment())
	}
}

// A destroying deployment record whose created_at is zero or absent must still
// verify VM absence before issuing a second DELETE VM once the VM is gone from
// the cloud (total=0, GET 404).
func TestDestroy_DestroyingRecordWithZeroCreatedAt_SkipsSecondDeleteVM(t *testing.T) {
	const (
		projID = "00000000-0000-4000-8000-0000000000cd"
		vmID   = "00000019-1111-4111-8111-000000000519"
		fipA   = "00000021-1111-4111-8111-000000000539"
		ipA    = "203.0.113.59"
	)

	var vmDeletes, fipADeletes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmID:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"not found"}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/vms/"+vmID:
			vmDeletes.Add(1)
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"not found"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
			_, _ = io.WriteString(w, `{"items":[],"total":0}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
			if fipADeletes.Load() > 0 {
				_, _ = io.WriteString(w, `{"items":[],"total":0}`)
				return
			}
			_, _ = io.WriteString(w, `{"items":[{"id":"`+fipA+`","name":"evo-web","ip_address":"`+ipA+`","state":"available"}],"total":1}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipA:
			if fipADeletes.Load() > 0 {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `[{"message":"floating IP not found"}]`)
				return
			}
			_, _ = io.WriteString(w, `{"id":"`+fipA+`","name":"evo-web","ip_address":"`+ipA+`","state":"available"}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipA:
			fipADeletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && (r.URL.Path == "/api/v1/interfaces" || r.URL.Path == "/api/v1/security-groups"):
			_, _ = io.WriteString(w, `{"items":[],"total":0}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	rec := state.DeploymentRecord{
		ID:              "dep-zero-created-at",
		VMID:            vmID,
		VMName:          "web",
		VMIP:            ipA,
		FloatingIPID:    fipA,
		FloatingIPOwned: true,
		ProjectID:       projID,
		Status:          "destroying",
		// CreatedAt intentionally zero.
	}
	if err := state.Write(state.DefaultPath(dir), &state.File{Version: 1, Deployments: []state.DeploymentRecord{rec}}); err != nil {
		t.Fatal(err)
	}

	adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
	var out bytes.Buffer
	eng := &Engine{
		Config:   config.Config{ProjectID: projID},
		Auth:     &mockTokenProvider{token: auth.Token{Value: "test-token"}},
		Cloud:    adapter,
		Printer:  output.NewWithWriter(&out, output.ModeJSON, false),
		StateDir: dir,
		Timings: Timings{
			DestroyPollInterval: 5 * time.Millisecond,
			DestroyPollTimeout:  40 * time.Millisecond,
			FIPRetryInterval:    time.Millisecond,
		},
	}

	var res DestroyResult
	if err := eng.Destroy(httpretry.Once(t.Context()), DestroyOptions{Force: true, Result: &res}); err != nil {
		t.Fatalf("Destroy failed: %v (res=%+v)", err, res)
	}
	if vmDeletes.Load() != 0 || fipADeletes.Load() != 1 {
		t.Fatalf("DELETE counts: additional vm=%d (want 0), fipA=%d (want 1)", vmDeletes.Load(), fipADeletes.Load())
	}
	if res.Status != "destroyed" || res.CleanupPending || !res.VMAlreadyDeleted {
		t.Fatalf("unexpected DestroyResult: %+v", res)
	}
	if after := readState(t, dir); after.ActiveDeployment() != nil {
		t.Fatalf("deployment record should be retired, got %+v", after.ActiveDeployment())
	}
}

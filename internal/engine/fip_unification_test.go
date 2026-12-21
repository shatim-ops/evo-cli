// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/compose"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// Legacy deployment record with VMIP but empty FloatingIPID: when the primary
// interface reports a floating IP ID and GetFloatingIP fails, Deploy must
// persist the discovered ID as an unconfirmed candidate so that a subsequent
// Deploy after API recovery reuses it with 0 CreateFloatingIP POSTs.
func TestDeploy_LegacyRecordPreservesDiscoveredFIPIDAcrossReadFailureZeroCreate(t *testing.T) {
	const (
		vmID    = "00000000-0000-4000-8000-00000000b101"
		fipID   = "00000000-0000-4000-8000-00000000f101"
		ifaceID = "00000000-0000-4000-8000-00000000e101"
		vmIP    = "203.0.113.101"
	)

	var fipRecovered atomic.Bool
	var createFIPCalls atomic.Int32
	cloud := &mockCloudAPI{
		getVMFn: func(context.Context, string) (*provision.VM, error) {
			return &provision.VM{ID: vmID, Name: "evo-app", Status: "running", PublicIP: vmIP}, nil
		},
		getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
			return &provision.VMDetail{
				ID:    vmID,
				Name:  "evo-app",
				State: "running",
				Interfaces: []provision.VMInterface{{
					ID:        ifaceID,
					Primary:   true,
					State:     "created",
					IPAddress: "10.0.0.10",
					FloatingIP: &provision.IfaceFloatingIP{
						ID:        fipID,
						IPAddress: vmIP,
						State:     "in_use",
					},
				}},
			}, nil
		},
		getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
			if !fipRecovered.Load() {
				return nil, clerrors.New(clerrors.CodeAPIError, "floating IP read 500", "")
			}
			return &provision.FloatingIP{
				ID:        id,
				IPAddress: vmIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
				Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
			}, nil
		},
		createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
			createFIPCalls.Add(1)
			return &provision.FloatingIP{ID: "unexpected-second-fip", IPAddress: "203.0.113.250", State: "in_use"}, nil
		},
	}

	dep, connects, uploads := newCountingMockDeployer()
	eng, dir := newTestEngine(t, cloud, dep)
	opts := newDeployOpts(t, dir)
	parsed, err := compose.Parse(opts.ComposeFile)
	if err != nil {
		t.Fatal(err)
	}
	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:           vmID,
		VMID:         vmID,
		VMName:       "evo-app",
		VMIP:         vmIP,
		FloatingIPID: "",
		ProjectID:    eng.Config.ProjectID,
		SSHUser:      "ubuntu",
		Status:       "running",
		ComposeHash:  "old-hash",
		DeployedHash: "old-hash",
		ComposePath:  composePath(opts.ComposeFile),
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	// Attempt 1: GetFloatingIP fails after primary interface reports fipID.
	err = eng.Deploy(context.Background(), opts)
	var ce *clerrors.CLIError
	if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError {
		t.Fatalf("first Deploy err = %v, want API_ERROR", err)
	}
	if connects.Load() != 0 || uploads.Load() != 0 || createFIPCalls.Load() != 0 {
		t.Fatalf("first Deploy touched SSH/create: connects=%d uploads=%d createFIP=%d", connects.Load(), uploads.Load(), createFIPCalls.Load())
	}
	mid := readActive(t, dir)
	if mid == nil || mid.FloatingIPID != fipID || mid.VMIP != "" || !mid.FloatingIPUnconfirmed {
		t.Fatalf("state after first failure = %+v, want FloatingIPID=%s VMIP=\"\" FloatingIPUnconfirmed=true", mid, fipID)
	}

	// Attempt 2: API recovers -> reuses discovered FIP with 0 CreateFloatingIP POSTs.
	fipRecovered.Store(true)
	if err := eng.Deploy(context.Background(), opts); err != nil {
		t.Fatalf("retry Deploy err = %v, want nil", err)
	}
	if createFIPCalls.Load() != 0 {
		t.Fatalf("retry Deploy created %d floating IPs, want 0", createFIPCalls.Load())
	}
	after := readActive(t, dir)
	if after == nil || after.FloatingIPID != fipID || after.VMIP != vmIP || after.FloatingIPUnconfirmed || after.DeployedHash != parsed.Hash {
		t.Fatalf("final state = %+v, want FloatingIPID=%s VMIP=%s confirmed DeployedHash=%s", after, fipID, vmIP, parsed.Hash)
	}
}

// Legacy deployment record where GetVMDetail fails so the FIP cannot be
// identified: subsequent recovery must not fall through to Reserve while the
// interface remains unreadable, and once readable must adopt the existing FIP
// with 0 CreateFloatingIP POSTs.
func TestDeploy_LegacyRecordUnreadableInterfaceStopsBeforeReserve(t *testing.T) {
	const (
		vmID    = "00000000-0000-4000-8000-00000000b102"
		fipID   = "00000000-0000-4000-8000-00000000f102"
		ifaceID = "00000000-0000-4000-8000-00000000e102"
		vmIP    = "203.0.113.102"
	)

	var detailOK atomic.Bool
	var createFIPCalls atomic.Int32
	cloud := &mockCloudAPI{
		getVMFn: func(context.Context, string) (*provision.VM, error) {
			return &provision.VM{ID: vmID, Name: "evo-app", Status: "running", PublicIP: vmIP}, nil
		},
		getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
			if !detailOK.Load() {
				return nil, clerrors.New(clerrors.CodeAPIError, "vm detail 503", "")
			}
			return &provision.VMDetail{
				ID:    vmID,
				Name:  "evo-app",
				State: "running",
				Interfaces: []provision.VMInterface{{
					ID:        ifaceID,
					Primary:   true,
					State:     "created",
					IPAddress: "10.0.0.11",
					FloatingIP: &provision.IfaceFloatingIP{
						ID:        fipID,
						IPAddress: vmIP,
						State:     "in_use",
					},
				}},
			}, nil
		},
		getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
			return &provision.FloatingIP{
				ID:        id,
				IPAddress: vmIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
				Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
			}, nil
		},
		createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
			createFIPCalls.Add(1)
			return &provision.FloatingIP{ID: "unexpected-fip", IPAddress: "203.0.113.251", State: "in_use"}, nil
		},
	}

	dep, connects, _ := newCountingMockDeployer()
	eng, dir := newTestEngine(t, cloud, dep)
	opts := newDeployOpts(t, dir)
	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:           vmID,
		VMID:         vmID,
		VMName:       "evo-app",
		VMIP:         vmIP,
		FloatingIPID: "",
		ProjectID:    eng.Config.ProjectID,
		SSHUser:      "ubuntu",
		Status:       "provisioned",
		ComposePath:  composePath(opts.ComposeFile),
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	// Attempt 1 & 2 while GetVMDetail fails: must never call Reserve.
	for attempt := 1; attempt <= 2; attempt++ {
		err := eng.Deploy(context.Background(), opts)
		var ce *clerrors.CLIError
		if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError {
			t.Fatalf("attempt %d err = %v, want API_ERROR", attempt, err)
		}
		if createFIPCalls.Load() != 0 || connects.Load() != 0 {
			t.Fatalf("attempt %d created FIP or connected SSH: createFIP=%d connects=%d", attempt, createFIPCalls.Load(), connects.Load())
		}
	}

	// Attempt 3: GetVMDetail recovers -> adopts existing FIP, 0 Reserve POSTs.
	detailOK.Store(true)
	if err := eng.Deploy(context.Background(), opts); err != nil {
		t.Fatalf("attempt 3 err = %v, want nil", err)
	}
	if createFIPCalls.Load() != 0 {
		t.Fatalf("attempt 3 created %d floating IPs, want 0", createFIPCalls.Load())
	}
	after := readActive(t, dir)
	if after == nil || after.FloatingIPID != fipID || after.VMIP != vmIP || after.FloatingIPUnconfirmed {
		t.Fatalf("final state = %+v, want FloatingIPID=%s VMIP=%s confirmed", after, fipID, vmIP)
	}
}

// Unified sustained "down" confirmation across waitBootFIP,
// verifyExistingVMFloatingIP, and late-reservation assignFloatingIP:
//   - down/empty -> down/empty -> down/valid -> error (must not accept on first valid IP)
//   - active + embedded down -> error (must require sustained confirmation)
//   - IP changing between down reads -> streak resets, rejected
//   - sustained down after late reservation -> accepted only after 3 clean identical reads
func TestFIPDownConfirmation_UnifiedAcrossAllBranches(t *testing.T) {
	const (
		vmID    = "00000000-0000-4000-8000-00000000b103"
		fipID   = "00000000-0000-4000-8000-00000000f103"
		ifaceID = "00000000-0000-4000-8000-00000000e103"
		ipA     = "203.0.113.10"
		ipB     = "203.0.113.11"
		ipC     = "203.0.113.12"
	)

	makeDetail := func(ifaceIP, ifaceState string) *provision.VMDetail {
		return &provision.VMDetail{
			ID:    vmID,
			Name:  "evo-app",
			State: "running",
			Interfaces: []provision.VMInterface{{
				ID:        ifaceID,
				Primary:   true,
				State:     "created",
				IPAddress: "10.0.0.12",
				FloatingIP: &provision.IfaceFloatingIP{
					ID:        fipID,
					IPAddress: ifaceIP,
					State:     ifaceState,
				},
			}},
		}
	}
	makeFIP := func(ip, st string) *provision.FloatingIP {
		return &provision.FloatingIP{
			ID:        fipID,
			IPAddress: ip,
			State:     st,
			VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
		}
	}

	type step struct {
		fipIP      string
		fipState   string
		ifaceIP    string
		ifaceState string
	}

	rejectCases := []struct {
		name  string
		steps []step
	}{
		{
			name: "down_empty_down_empty_down_valid_then_error",
			steps: []step{
				{fipIP: "", fipState: "down", ifaceIP: "", ifaceState: "down"},
				{fipIP: "", fipState: "down", ifaceIP: "", ifaceState: "down"},
				{fipIP: ipA, fipState: "down", ifaceIP: ipA, ifaceState: "down"},
				{fipIP: ipA, fipState: "error", ifaceIP: ipA, ifaceState: "error"},
			},
		},
		{
			name: "active_with_embedded_down_then_error",
			steps: []step{
				{fipIP: ipA, fipState: "active", ifaceIP: ipA, ifaceState: "down"},
				{fipIP: ipA, fipState: "error", ifaceIP: ipA, ifaceState: "error"},
			},
		},
		{
			name: "down_ip_changes_between_reads",
			steps: []step{
				{fipIP: ipA, fipState: "down", ifaceIP: ipA, ifaceState: "down"},
				{fipIP: ipB, fipState: "down", ifaceIP: ipB, ifaceState: "down"},
				{fipIP: ipC, fipState: "down", ifaceIP: ipC, ifaceState: "down"},
				{fipIP: ipA, fipState: "down", ifaceIP: ipA, ifaceState: "down"},
				{fipIP: ipB, fipState: "down", ifaceIP: ipB, ifaceState: "down"},
				{fipIP: ipC, fipState: "down", ifaceIP: ipC, ifaceState: "down"},
				{fipIP: ipA, fipState: "error", ifaceIP: ipA, ifaceState: "error"},
			},
		},
	}

	for _, tc := range rejectCases {
		t.Run("waitBootFIP/"+tc.name, func(t *testing.T) {
			var idx atomic.Int32
			cloud := &mockCloudAPI{
				getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
					i := int(idx.Add(1)) - 1
					if i >= len(tc.steps) {
						i = len(tc.steps) - 1
					}
					s := tc.steps[i]
					return makeFIP(s.fipIP, s.fipState), nil
				},
				getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
					i := int(idx.Load()) - 1
					if i < 0 {
						i = 0
					}
					if i >= len(tc.steps) {
						i = len(tc.steps) - 1
					}
					s := tc.steps[i]
					return makeDetail(s.ifaceIP, s.ifaceState), nil
				},
			}
			eng, _ := newTestEngine(t, cloud, &mockDeployer{})
			gotIP, _, err := eng.confirmHeldFIP(context.Background(), &provision.FloatingIP{ID: fipID}, vmID, eng.Config.ProjectID)
			if err == nil || gotIP != "" {
				t.Fatalf("confirmHeldFIP(%s) = (%q, %v), want error and empty IP", tc.name, gotIP, err)
			}
		})

		t.Run("verifyExistingVMFloatingIP/"+tc.name, func(t *testing.T) {
			var idx atomic.Int32
			cloud := &mockCloudAPI{
				getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
					i := int(idx.Add(1)) - 1
					if i >= len(tc.steps) {
						i = len(tc.steps) - 1
					}
					s := tc.steps[i]
					return makeFIP(s.fipIP, s.fipState), nil
				},
				getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
					i := int(idx.Load()) - 1
					if i < 0 {
						i = 0
					}
					if i >= len(tc.steps) {
						i = len(tc.steps) - 1
					}
					s := tc.steps[i]
					return makeDetail(s.ifaceIP, s.ifaceState), nil
				},
			}
			eng, _ := newTestEngine(t, cloud, &mockDeployer{})
			rec := &state.DeploymentRecord{VMID: vmID, FloatingIPID: fipID, FloatingIPUnconfirmed: true}
			if err := eng.verifyExistingVMFloatingIP(context.Background(), rec, false); err == nil {
				t.Fatalf("verifyExistingVMFloatingIP(%s) succeeded unexpectedly", tc.name)
			}
		})
	}

	t.Run("late_reservation_sustained_down_accepted_after_three_clean_reads", func(t *testing.T) {
		var getFIPCalls atomic.Int32
		var created atomic.Bool
		cloud := &mockCloudAPI{
			getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
				if !created.Load() {
					return &provision.VMDetail{
						ID:         vmID,
						Name:       "evo-app",
						State:      "running",
						Interfaces: []provision.VMInterface{{ID: ifaceID, Primary: true, State: "created", IPAddress: "10.0.0.12"}},
					}, nil
				}
				return makeDetail(ipA, "down"), nil
			},
			createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
				created.Store(true)
				return makeFIP(ipA, "down"), nil
			},
			getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
				getFIPCalls.Add(1)
				return makeFIP(ipA, "down"), nil
			},
		}
		var acceptedDown bool
		ctx := context.WithValue(context.Background(), acceptedDownKey{}, &acceptedDown)
		ip, gotID, err := assignFloatingIP(ctx, cloud, fastTimings, nil, vmID, fipName(vmID), "p-1", "z-1")
		if err != nil || ip != ipA || gotID != fipID || !acceptedDown {
			t.Fatalf("assignFloatingIP(sustained down) = (%q, %q, %v) acceptedDown=%t, want (%q, %q, nil) acceptedDown=true",
				ip, gotID, err, acceptedDown, ipA, fipID)
		}
		if getFIPCalls.Load() < 2 {
			t.Fatalf("expected at least 2 confirming GetFloatingIP reads after Reserve, got %d", getFIPCalls.Load())
		}
	})

	t.Run("late_reservation_transient_down_then_error_rejected", func(t *testing.T) {
		var getFIPCalls atomic.Int32
		var created atomic.Bool
		cloud := &mockCloudAPI{
			getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
				if !created.Load() {
					return &provision.VMDetail{
						ID:         vmID,
						Name:       "evo-app",
						State:      "running",
						Interfaces: []provision.VMInterface{{ID: ifaceID, Primary: true, State: "created", IPAddress: "10.0.0.12"}},
					}, nil
				}
				return makeDetail(ipA, "down"), nil
			},
			createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
				created.Store(true)
				return makeFIP(ipA, "down"), nil
			},
			getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
				if getFIPCalls.Add(1) == 1 {
					return makeFIP(ipA, "error"), nil
				}
				return makeFIP(ipA, "error"), nil
			},
		}
		ip, gotID, err := assignFloatingIP(context.Background(), cloud, fastTimings, nil, vmID, fipName(vmID), "p-1", "z-1")
		var ce *clerrors.CLIError
		if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ip != "" || gotID != fipID {
			t.Fatalf("assignFloatingIP(down->error) = (%q, %q, %v), want API_ERROR empty IP fipID=%s", ip, gotID, err, fipID)
		}
	})
}

// Running deployment with matching ComposeHash -> --force fails on FIP check ->
// subsequent plain Deploy (without --force) must NOT report "unchanged".
func TestDeploy_FailedForceWithSameHashDoesNotReturnUnchanged(t *testing.T) {
	const (
		vmID    = "00000000-0000-4000-8000-00000000b104"
		fipID   = "00000000-0000-4000-8000-00000000f104"
		ifaceID = "00000000-0000-4000-8000-00000000e104"
		vmIP    = "203.0.113.104"
	)

	var fipHealthy atomic.Bool
	cloud := &mockCloudAPI{
		getVMFn: func(context.Context, string) (*provision.VM, error) {
			return &provision.VM{ID: vmID, Name: "evo-app", Status: "running", PublicIP: vmIP}, nil
		},
		getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
			st := "detaching"
			if fipHealthy.Load() {
				st = "in_use"
			}
			return &provision.VMDetail{
				ID:    vmID,
				Name:  "evo-app",
				State: "running",
				Interfaces: []provision.VMInterface{{
					ID:        ifaceID,
					Primary:   true,
					State:     "created",
					IPAddress: "10.0.0.14",
					FloatingIP: &provision.IfaceFloatingIP{
						ID:        fipID,
						IPAddress: vmIP,
						State:     st,
					},
				}},
			}, nil
		},
		getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
			st := "detaching"
			if fipHealthy.Load() {
				st = "in_use"
			}
			return &provision.FloatingIP{
				ID:        fipID,
				IPAddress: vmIP,
				State:     st,
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
				Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
			}, nil
		},
	}

	dep, connects, uploads := newCountingMockDeployer()
	eng, dir := newTestEngine(t, cloud, dep)
	opts := newDeployOpts(t, dir)
	parsed, err := compose.Parse(opts.ComposeFile)
	if err != nil {
		t.Fatal(err)
	}
	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:           vmID,
		VMID:         vmID,
		VMName:       "evo-app",
		VMIP:         vmIP,
		FloatingIPID: fipID,
		ProjectID:    eng.Config.ProjectID,
		SSHUser:      "ubuntu",
		Status:       "running",
		ComposeHash:  parsed.Hash,
		DeployedHash: parsed.Hash,
		ComposePath:  composePath(opts.ComposeFile),
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	// Step 1: --force hits FIP error before SSH.
	forceOpts := opts
	forceOpts.Force = true
	if err := eng.Deploy(context.Background(), forceOpts); err == nil {
		t.Fatal("expected --force Deploy to fail on detaching FIP")
	}
	if connects.Load() != 0 {
		t.Fatalf("expected 0 SSH connects on failed --force, got %d", connects.Load())
	}

	// Verify DeployUpdateOf (preview) does NOT report Unchanged.
	if u := eng.DeployUpdateOf(false); u == nil || u.Unchanged {
		t.Fatalf("DeployUpdateOf after failed --force = %+v, want Unchanged=false", u)
	}

	// Step 2: FIP recovers -> plain Deploy (Force=false) must redeploy, not return unchanged.
	fipHealthy.Store(true)
	var res DeployResult
	retryOpts := opts
	retryOpts.Force = false
	retryOpts.Result = &res
	if err := eng.Deploy(context.Background(), retryOpts); err != nil {
		t.Fatalf("plain retry Deploy err = %v, want nil", err)
	}
	if res.Action == "unchanged" {
		t.Fatalf("plain retry Deploy returned unchanged after failed --force")
	}
	if connects.Load() == 0 || uploads.Load() == 0 {
		t.Fatalf("plain retry Deploy did not deploy: connects=%d uploads=%d", connects.Load(), uploads.Load())
	}
}

// Invalid IP addresses returned by the cloud must be rejected via netip.ParseAddr
// in deploy with API_ERROR, empty VMIP in state, and 0 TCP/SSH attempts.
func TestDeploy_InvalidFIPAddressRejectedBeforeSSH(t *testing.T) {
	const (
		vmID    = "00000000-0000-4000-8000-00000000b105"
		fipID   = "00000000-0000-4000-8000-00000000f105"
		ifaceID = "00000000-0000-4000-8000-00000000e105"
	)

	for _, badIP := range []string{"not-an-ip", "999.999.999.999", " \t "} {
		t.Run("bad_ip_"+strings.TrimSpace(badIP), func(t *testing.T) {
			cloud := &mockCloudAPI{
				getVMFn: func(context.Context, string) (*provision.VM, error) {
					return &provision.VM{ID: vmID, Name: "evo-app", Status: "running"}, nil
				},
				getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
					return &provision.VMDetail{
						ID:    vmID,
						Name:  "evo-app",
						State: "running",
						Interfaces: []provision.VMInterface{{
							ID:        ifaceID,
							Primary:   true,
							State:     "created",
							IPAddress: "10.0.0.15",
							FloatingIP: &provision.IfaceFloatingIP{
								ID:        fipID,
								IPAddress: badIP,
								State:     "in_use",
							},
						}},
					}, nil
				},
				getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
					return &provision.FloatingIP{
						ID:        fipID,
						IPAddress: badIP,
						State:     "in_use",
						VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
						Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
					}, nil
				},
			}

			dep, connects, uploads := newCountingMockDeployer()
			eng, dir := newTestEngine(t, cloud, dep)
			opts := newDeployOpts(t, dir)
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:                    vmID,
				VMID:                  vmID,
				VMName:                "evo-app",
				VMIP:                  "",
				FloatingIPID:          fipID,
				FloatingIPUnconfirmed: true,
				ProjectID:             eng.Config.ProjectID,
				SSHUser:               "ubuntu",
				Status:                "provisioned",
				ComposePath:           composePath(opts.ComposeFile),
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			err := eng.Deploy(context.Background(), opts)
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError {
				t.Fatalf("Deploy(%q) err = %v, want API_ERROR", badIP, err)
			}
			if connects.Load() != 0 || uploads.Load() != 0 {
				t.Fatalf("Deploy(%q) attempted SSH/upload: connects=%d uploads=%d", badIP, connects.Load(), uploads.Load())
			}
			rec := readActive(t, dir)
			if rec == nil || rec.VMIP != "" || !rec.FloatingIPUnconfirmed {
				t.Fatalf("state after invalid IP = %+v, want empty VMIP and FloatingIPUnconfirmed=true", rec)
			}
		})
	}
}

// Diagnostic message when recorded FIP is available while VM interface still
// reports a floating IP must keep distinct VM ID and Interface ID in proper
// order in both RU and EN.
func TestVerifyExistingVMFloatingIP_AvailableWithInterfaceFIPArgOrder(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		vmID    = "00000000-0000-4000-8000-00000000aa01"
		ifaceID = "iface-distinct-7788"
		fipID   = "00000000-0000-4000-8000-00000000ff01"
	)
	cloud := &mockCloudAPI{
		getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
			return &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.77", State: "available"}, nil
		},
		getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
			return &provision.VMDetail{
				ID:    vmID,
				Name:  "evo-app",
				State: "running",
				Interfaces: []provision.VMInterface{{
					ID:        ifaceID,
					Primary:   true,
					State:     "created",
					IPAddress: "10.0.0.77",
					FloatingIP: &provision.IfaceFloatingIP{
						ID:        fipID,
						IPAddress: "203.0.113.77",
						State:     "in_use",
					},
				}},
			}, nil
		},
	}
	eng, _ := newTestEngine(t, cloud, &mockDeployer{})
	rec := &state.DeploymentRecord{VMID: vmID, FloatingIPID: fipID, VMIP: "", FloatingIPUnconfirmed: true}

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			err := eng.verifyExistingVMFloatingIP(context.Background(), rec, false)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			msg := err.Error()
			if lang == i18n.RU {
				want := `интерфейс "` + ifaceID + `" ВМ ` + vmID
				if !strings.Contains(msg, want) {
					t.Errorf("RU message %q missing expected order %q", msg, want)
				}
			} else {
				want := `VM ` + vmID + ` interface "` + ifaceID + `"`
				if !strings.Contains(msg, want) {
					t.Errorf("EN message %q missing expected order %q", msg, want)
				}
			}
		})
	}
}

func TestDownConfirmTracker_AllBranchesAndStateFlips(t *testing.T) {
	const (
		vmID    = "00000000-0000-4000-8000-00000000d101"
		fipID   = "00000000-0000-4000-8000-00000000d201"
		ifaceID = "00000000-0000-4000-8000-00000000d301"
		ip      = "203.0.113.201"
	)
	rawIface := json.RawMessage(`{"id":"` + ifaceID + `"}`)
	rawVM := json.RawMessage(`{"id":"` + vmID + `"}`)

	t.Run("late_reservation_active_with_embedded_down_then_error", func(t *testing.T) {
		var created atomic.Bool
		var fipPolls atomic.Int32
		cloud := &mockCloudAPI{
			createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
				created.Store(true)
				return &provision.FloatingIP{
					ID: fipID, IPAddress: ip, State: "active",
					Interface: rawIface, VM: rawVM,
				}, nil
			},
			getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
				var emb *provision.IfaceFloatingIP
				if created.Load() {
					embState := "down"
					if fipPolls.Load() >= 1 {
						embState = "error"
					}
					emb = &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: embState}
				}
				return &provision.VMDetail{
					ID: vmID, Name: "evo-app", State: "running",
					Interfaces: []provision.VMInterface{{
						ID: ifaceID, Primary: true, State: "created", IPAddress: "10.0.0.20",
						FloatingIP: emb,
					}},
				}, nil
			},
			getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
				fipPolls.Add(1)
				return &provision.FloatingIP{
					ID: fipID, IPAddress: ip, State: "error",
					Interface: rawIface, VM: rawVM,
				}, nil
			},
		}
		timings := Timings{FIPPollInterval: time.Millisecond, FIPSettleTimeout: 20 * time.Millisecond, FIPRetryInterval: time.Millisecond, FIPLookupInterval: time.Millisecond}
		gotIP, gotID, err := assignFloatingIP(context.Background(), cloud, timings, nil, vmID, "evo-fip", "proj-1", "az-1")
		if err == nil || gotIP != "" || gotID != fipID {
			t.Fatalf("assignFloatingIP = (%q, %q, %v), want error with empty IP and fipID=%s", gotIP, gotID, err, fipID)
		}
		if fipPolls.Load() < 1 {
			t.Fatalf("expected follow-up GetFloatingIP poll after embedded down, got %d", fipPolls.Load())
		}
	})

	t.Run("post_put_active_with_embedded_down_then_error", func(t *testing.T) {
		var gets atomic.Int32
		cloud := &attachHookCloud{
			mockCloudAPI: &mockCloudAPI{
				getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
					embState := "down"
					if gets.Load() >= 1 {
						embState = "error"
					}
					return &provision.VMDetail{
						ID: vmID, Name: "evo-app", State: "running",
						Interfaces: []provision.VMInterface{{
							ID: ifaceID, Primary: true, State: "created", IPAddress: "10.0.0.20",
							FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: embState},
						}},
					}, nil
				},
				getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
					gets.Add(1)
					return &provision.FloatingIP{
						ID: fipID, IPAddress: ip, State: "error",
						Interface: rawIface, VM: rawVM,
					}, nil
				},
			},
			attachFn: func(context.Context, string, string, string, string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{
					ID: fipID, IPAddress: "", State: "active",
					Interface: rawIface, VM: rawVM,
				}, nil
			},
		}
		eng, _ := newTestEngine(t, cloud.mockCloudAPI, &mockDeployer{})
		eng.Cloud = cloud
		eng.Timings = Timings{FIPPollInterval: time.Millisecond, FIPSettleTimeout: 20 * time.Millisecond}
		gotIP, gotID, err := eng.attachToPrimary(context.Background(), &provision.FloatingIP{ID: fipID, Name: "fip-1", State: "available"}, vmID, "proj-1")
		if err == nil || gotIP != "" || gotID != fipID {
			t.Fatalf("attachToPrimary = (%q, %q, %v), want error with empty IP and fipID=%s", gotIP, gotID, err, fipID)
		}
		if gets.Load() < 1 {
			t.Fatalf("expected control GetFloatingIP read after PUT embedded down, got %d", gets.Load())
		}
	})

	t.Run("down_read_error_down_resets_streak_on_auth_refresh", func(t *testing.T) {
		for _, mode := range []string{"verifyExistingVMFloatingIP", "verifyHeldFIPReadOnly"} {
			t.Run(mode, func(t *testing.T) {
				var fipCalls atomic.Int32
				cloud := &mockCloudAPI{
					getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
						return &provision.VMDetail{
							ID: vmID, Name: "evo-app", State: "running",
							Interfaces: []provision.VMInterface{{
								ID: ifaceID, Primary: true, State: "created", IPAddress: "10.0.0.20",
								FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: "down"},
							}},
						}, nil
					},
					getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
						n := fipCalls.Add(1)
						// 2 clean down reads, then a retryable 401 auth error, then 2 down reads, then error:
						// without reset on retryable error, read #4 would be counted as #3 and succeed prematurely!
						if n == 3 {
							return nil, clerrors.New(clerrors.CodeAuthExpired, "token expired", "")
						}
						if n >= 6 {
							return &provision.FloatingIP{
								ID: fipID, IPAddress: ip, State: "error",
								Interface: rawIface, VM: rawVM,
							}, nil
						}
						return &provision.FloatingIP{
							ID: fipID, IPAddress: ip, State: "down",
							Interface: rawIface, VM: rawVM,
						}, nil
					},
				}
				eng, _ := newTestEngine(t, cloud, &mockDeployer{})
				eng.Timings = Timings{FIPPollInterval: time.Millisecond, FIPSettleTimeout: 30 * time.Millisecond}
				var err error
				if mode == "verifyExistingVMFloatingIP" {
					rec := &state.DeploymentRecord{VMID: vmID, FloatingIPID: fipID, VMIP: ip, FloatingIPUnconfirmed: true}
					err = eng.verifyExistingVMFloatingIP(context.Background(), rec, false)
				} else {
					err = eng.verifyHeldFIPReadOnly(context.Background(), fipID, vmID, ip)
				}
				if err == nil {
					t.Fatalf("%s unexpectedly accepted non-consecutive down across auth-refresh read error (calls=%d)", mode, fipCalls.Load())
				}
				if fipCalls.Load() < 6 {
					t.Fatalf("%s stopped too early at %d calls (expected >=6 to prove reset after call 3)", mode, fipCalls.Load())
				}
			})
		}
	})

	t.Run("state_flip_same_id_and_ip_resets_streak", func(t *testing.T) {
		var calls atomic.Int32
		cloud := &mockCloudAPI{
			getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
				emb := "active"
				if calls.Load()%2 == 0 {
					emb = "down"
				}
				return &provision.VMDetail{
					ID: vmID, Name: "evo-app", State: "running",
					Interfaces: []provision.VMInterface{{
						ID: ifaceID, Primary: true, State: "created", IPAddress: "10.0.0.20",
						FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: emb},
					}},
				}, nil
			},
			getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
				n := calls.Add(1)
				st := "down"
				if n%2 == 0 {
					st = "active"
				}
				return &provision.FloatingIP{
					ID: fipID, IPAddress: ip, State: st,
					Interface: rawIface, VM: rawVM,
				}, nil
			},
		}
		eng, _ := newTestEngine(t, cloud, &mockDeployer{})
		eng.Timings = Timings{FIPPollInterval: time.Millisecond, FIPSettleTimeout: 6 * time.Millisecond}
		rec := &state.DeploymentRecord{VMID: vmID, FloatingIPID: fipID, VMIP: ip, FloatingIPUnconfirmed: true}
		if err := eng.verifyExistingVMFloatingIP(context.Background(), rec, false); err == nil {
			t.Fatalf("verifyExistingVMFloatingIP accepted flipping top/embedded down states (calls=%d)", calls.Load())
		}
	})
}

func TestLegacyInvalidRecordedVMIPRejectedBeforeTCPAndSSH(t *testing.T) {
	const (
		vmID    = "00000000-0000-4000-8000-00000000e501"
		ifaceID = "00000000-0000-4000-8000-00000000e502"
		badIP   = "not-an-ip-address"
	)

	cases := []struct {
		name        string
		fingerprint string
		detail      *provision.VMDetail
	}{
		{
			name:        "with_fingerprint_empty_interfaces",
			fingerprint: "SHA256:existing-host-key",
			detail:      &provision.VMDetail{ID: vmID, Name: "evo-app", State: "running"},
		},
		{
			name:        "with_fingerprint_primary_without_fip",
			fingerprint: "SHA256:existing-host-key",
			detail: &provision.VMDetail{
				ID: vmID, Name: "evo-app", State: "running",
				Interfaces: []provision.VMInterface{{ID: ifaceID, Primary: true, State: "created", IPAddress: "10.0.0.10"}},
			},
		},
		{
			name:        "without_fingerprint_matching_invalid_direct_ip",
			fingerprint: "",
			detail: &provision.VMDetail{
				ID: vmID, Name: "evo-app", State: "running",
				Interfaces: []provision.VMInterface{{ID: ifaceID, Primary: true, Type: "direct_ip", State: "created", IPAddress: badIP}},
			},
		},
		{
			name:        "without_fingerprint_matching_invalid_embedded_fip",
			fingerprint: "",
			detail: &provision.VMDetail{
				ID: vmID, Name: "evo-app", State: "running",
				Interfaces: []provision.VMInterface{{
					ID: ifaceID, Primary: true, State: "created", IPAddress: "10.0.0.10",
					FloatingIP: &provision.IfaceFloatingIP{IPAddress: badIP, State: "active"},
				}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var dials atomic.Int32
			dep, connects, _ := newCountingMockDeployer()
			cloud := &mockCloudAPI{
				getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) { return tc.detail, nil },
			}
			eng, _ := newTestEngine(t, cloud, dep)
			eng.SSHDial = func(context.Context, string) error {
				dials.Add(1)
				return nil
			}
			rec := &state.DeploymentRecord{
				ID:                    vmID,
				VMID:                  vmID,
				VMName:                "evo-app",
				VMIP:                  badIP,
				FloatingIPID:          "",
				SSHHostKeyFingerprint: tc.fingerprint,
				Status:                "running",
			}
			err := eng.verifyExistingVMFloatingIP(context.Background(), rec, false)
			if err == nil || clerrors.Reason(err) != clerrors.CodeAPIError {
				t.Fatalf("verifyExistingVMFloatingIP(%s) = %v, want API_ERROR", tc.name, err)
			}
			if _, verr := eng.verifyVMIPOnDetail(context.Background(), tc.detail, vmID, badIP); verr == nil || clerrors.Reason(verr) != clerrors.CodeAPIError {
				t.Fatalf("verifyVMIPOnDetail(%s) = %v, want API_ERROR", tc.name, verr)
			}
			probed, rerr := eng.ReachSSH(context.Background(), badIP)
			if probed || rerr != nil || dials.Load() != 0 {
				t.Fatalf("ReachSSH(%q) = (%v, %v, dials=%d), want (false, nil, 0)", badIP, probed, rerr, dials.Load())
			}
			if connects.Load() != 0 {
				t.Fatal("SSH Connect must not be called for invalid VMIP")
			}
		})
	}
}

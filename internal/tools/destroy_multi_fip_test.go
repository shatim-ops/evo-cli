// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestAnswerReleasedFloatingIP_RequiresMatchingConfirmedID(t *testing.T) {
	const (
		fipA = "cccccccc-cccc-4ccc-8ccc-ccccccccc201"
		fipB = "cccccccc-cccc-4ccc-8ccc-ccccccccc202"
	)
	cases := []struct {
		name            string
		answer          string
		retainedIDs     []string
		retainedUnknown bool
		want            bool
	}{
		{
			name:        "releasing A clears only retained A",
			answer:      `{"status":"ok","released_floating_ip":"203.0.113.10","_released_floating_ip_ids":["` + fipA + `"]}`,
			retainedIDs: []string{fipA},
			want:        true,
		},
		{
			name:        "releasing A does NOT clear retained B",
			answer:      `{"status":"ok","released_floating_ip":"203.0.113.10","_released_floating_ip_ids":["` + fipA + `"]}`,
			retainedIDs: []string{fipB},
			want:        false,
		},
		{
			name:        "releasing A does NOT clear retained A+B",
			answer:      `{"status":"ok","released_floating_ip":"203.0.113.10","_released_floating_ip_ids":["` + fipA + `"]}`,
			retainedIDs: []string{fipA, fipB},
			want:        false,
		},
		{
			name:            "releasing A does NOT clear unknown remainder",
			answer:          `{"status":"ok","released_floating_ip":"203.0.113.10","_released_floating_ip_ids":["` + fipA + `"]}`,
			retainedIDs:     []string{fipA},
			retainedUnknown: true,
			want:            false,
		},
		{
			name:        "empty retained IDs cannot be cleared by unrelated release",
			answer:      `{"status":"ok","released_floating_ip":"203.0.113.10","_released_floating_ip_ids":["` + fipA + `"]}`,
			retainedIDs: nil,
			want:        false,
		},
		{
			name:        "display-only released_floating_ip without confirmed ID list does not clear",
			answer:      `{"status":"ok","released_floating_ip":"203.0.113.10"}`,
			retainedIDs: []string{fipA},
			want:        false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := answerReleasedFloatingIP(tc.answer, tc.retainedIDs, tc.retainedUnknown); got != tc.want {
				t.Errorf("answerReleasedFloatingIP = %v, want %v", got, tc.want)
			}
		})
	}
}

// Only the readback after release is lost. Earlier checks of the primary
// address must see its full card before either DELETE is permitted.
type lostReleaseReadbackCloud struct {
	*provisionReceiptCloud
	id string
}

func (c lostReleaseReadbackCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	f, err := c.provisionReceiptCloud.GetFloatingIP(ctx, id)
	if id == c.id && floatingip.ServiceNotFound(err) {
		return nil, clierrors.New(clierrors.CodeAPIUnreachable, "connection reset after DELETE A", "")
	}
	return f, err
}

// Regression matrix for targeted destroy (MCP) covering all five multi-FIP
// reconciliation scenarios even when primary FloatingIPID A is already known.
func TestDestroyTargeted_AllRetainedFloatingIPScenarios(t *testing.T) {
	const (
		projA = "11111111-1111-4111-8111-111111111111"
		vmID  = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa701"
		ifA   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbb701"
		ifB   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbb702"
		fipA  = "cccccccc-cccc-4ccc-8ccc-ccccccccc701"
		fipB  = "cccccccc-cccc-4ccc-8ccc-ccccccccc702"
		ipA   = "203.0.113.10"
		ipB   = "203.0.113.20"
	)

	setup := func(t *testing.T, vm *provision.VM, fips []*provision.FloatingIP, fipErr error, ifaces []*provision.Interface, ifaceErr error) (*Registry, *provisionReceiptCloud, string, intent.Intent) {
		t.Helper()
		cloud := newProvisionReceiptCloud()
		cloud.vmsByProject[projA] = []*provision.VM{vm}
		cloud.fipsByProject[projA] = fips
		cloud.listFIPsErr = fipErr
		cloud.ifacesByProject[projA] = ifaces
		cloud.listIfacesErr = ifaceErr

		r, root := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
			DestroyPollInterval: 5 * time.Millisecond,
			DestroyPollTimeout:  200 * time.Millisecond,
			FIPRetryInterval:    5 * time.Millisecond,
		})
		eng, err := r.newEngine(map[string]any{"ProjectID": projA})
		if err != nil {
			t.Fatal(err)
		}
		sf := &state.File{Version: 1}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID:              vmID,
			VMID:            vmID,
			VMName:          "multi-vm",
			ProjectID:       projA,
			VMIP:            ipA,
			FloatingIPID:    fipA,
			FloatingIPOwned: true,
			Status:          "running",
			CreatedAt:       time.Now(),
			UpdatedAt:       time.Now(),
		})
		if err := state.Write(state.DefaultPath(root), sf); err != nil {
			t.Fatal(err)
		}
		opened, err := intent.Open(intent.Dir(root), intent.Intent{
			Tool:           "provision",
			Name:           "multi-vm",
			ProjectID:      projA,
			Key:            eng.Maker(),
			KeyFingerprint: makerFingerprint(eng),
			PID:            exitedPID(t),
			StartedAt:      time.Now().Add(-2 * time.Minute),
			AcceptedID:     vmID,
			Sent:           true,
			Ended:          true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return r, cloud, root, opened
	}

	cases := []struct {
		name               string
		vm                 *provision.VM
		fips               []*provision.FloatingIP
		fipErr             error
		ifaces             []*provision.Interface
		ifaceErr           error
		wantClosed         bool
		wantCleanupPending bool
		wantPreviewHas     []string
		wantResultHas      []string
	}{
		{
			name: "1_only_A_confirmed_closes_receipt",
			vm:   &provision.VM{ID: vmID, Name: "multi-vm", Status: "active", FloatingIP: ipA, InterfaceIDs: []string{ifA}, AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"}},
			fips: []*provision.FloatingIP{
				{ID: fipA, Name: "fip-multi-vm-1", IPAddress: ipA, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			},
			wantClosed:         true,
			wantCleanupPending: false,
			wantPreviewHas:     []string{fipA},
		},
		{
			name: "2_A_and_user_B_releases_only_A_keeps_receipt_open",
			vm:   &provision.VM{ID: vmID, Name: "multi-vm", Status: "active", FloatingIP: ipA, InterfaceIDs: []string{ifA}, AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"}},
			fips: []*provision.FloatingIP{
				{ID: fipA, Name: "fip-multi-vm-1", IPAddress: ipA, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
				{ID: fipB, Name: "user-b", IPAddress: ipB, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			},
			wantClosed:         false,
			wantCleanupPending: true,
			wantPreviewHas:     []string{fipA, fipB, ipB},
			wantResultHas:      []string{fipB, ipB},
		},
		{
			name: "3_A_and_B_on_different_interfaces_B_in_preview_and_result",
			vm: &provision.VM{
				ID:               vmID,
				Name:             "multi-vm",
				Status:           "active",
				InterfaceIDs:     []string{ifA, ifB},
				AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
				InterfaceFloatingIPs: []provision.IfaceFloatingIP{
					{ID: fipA, IPAddress: ipA},
					{ID: fipB, IPAddress: ipB},
				},
			},
			fips: []*provision.FloatingIP{
				{ID: fipA, Name: "fip-multi-vm-1", IPAddress: ipA, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifA + `","vm_id":"` + vmID + `"}`)},
				{ID: fipB, Name: "user-iface-b", IPAddress: ipB, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
			},
			wantClosed:         false,
			wantCleanupPending: true,
			wantPreviewHas:     []string{fipA, fipB, ipB},
			wantResultHas:      []string{fipB, ipB},
		},
		{
			name: "5_A_released_B_unverifiable_keeps_cleanup_pending_and_receipt_open",
			vm:   &provision.VM{ID: vmID, Name: "multi-vm", Status: "active", FloatingIP: ipA, InterfaceIDs: []string{ifA}, AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"}},
			fips: []*provision.FloatingIP{
				{ID: fipA, Name: "fip-multi-vm-1", IPAddress: ipA, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
				{ID: fipB, Name: "user-iface-b", IPAddress: ipB, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
			},
			ifaceErr:           errors.New("interfaces unavailable"),
			wantClosed:         false,
			wantCleanupPending: true,
			wantPreviewHas:     []string{fipA, fipB},
			wantResultHas:      []string{fipB},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, cloud, root, opened := setup(t, tc.vm, tc.fips, tc.fipErr, tc.ifaces, tc.ifaceErr)
			dir := intent.Dir(root)

			prevText, prevErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
			if !prevErr || answerStatus(prevText) != "confirmation_required" {
				t.Fatalf("preview want confirmation_required, got err=%v text=%s", prevErr, prevText)
			}
			var prev map[string]any
			if err := json.Unmarshal([]byte(prevText), &prev); err != nil {
				t.Fatal(err)
			}
			prevFIP, _ := prev["floating_ip"].(string)
			for _, want := range tc.wantPreviewHas {
				if !strings.Contains(prevFIP, want) {
					t.Errorf("preview floating_ip = %q, want %q", prevFIP, want)
				}
			}

			text, isErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			if isErr || answerStatus(text) != "ok" {
				t.Fatalf("destroy failed: err=%v text=%s", isErr, text)
			}
			for _, internal := range []string{floatingIPRetainedField, retainedFloatingIPIDsField, retainedFloatingIPUnknownField, unknownRetainedFIPClearedField, releasedFloatingIPIDsField, retainedFIPOnlyCleanupField, boundAbsentConfirmedField, boundCleanupPendingField, stateReadErrorField} {
				if strings.Contains(text, internal) {
					t.Errorf("internal field %s leaked in output: %s", internal, text)
				}
			}
			var got map[string]any
			if err := json.Unmarshal([]byte(text), &got); err != nil {
				t.Fatal(err)
			}
			gotPending, _ := got["cleanup_pending"].(bool)
			if gotPending != tc.wantCleanupPending {
				t.Errorf("cleanup_pending = %v, want %v (%s)", gotPending, tc.wantCleanupPending, text)
			}
			gotFIP, _ := got["floating_ip"].(string)
			for _, want := range tc.wantResultHas {
				if !strings.Contains(gotFIP, want) {
					t.Errorf("result floating_ip = %q, want %q (%s)", gotFIP, want, text)
				}
			}

			cloud.mu.Lock()
			deletedFIPs := slices.Clone(cloud.deletedFIPs)
			cloud.mu.Unlock()
			if !slices.Equal(deletedFIPs, []string{fipA}) {
				t.Errorf("deletedFIPs = %v, want [%s]", deletedFIPs, fipA)
			}

			left := intent.Pending(dir)
			if tc.wantClosed {
				if len(left) != 0 {
					t.Fatalf("expected receipt closed, got %+v", left)
				}
			} else {
				hasCreate := slices.ContainsFunc(left, func(in intent.Intent) bool { return in.ID == opened.ID })
				hasDestroy := slices.ContainsFunc(left, func(in intent.Intent) bool { return in.Tool == "destroy" && in.FloatingIPRetained })
				if !hasCreate || !hasDestroy || len(left) != 2 {
					t.Fatalf("expected create receipt %s and retained-FIP destroy receipt to stay open, got %+v", opened.ID, left)
				}
			}
		})
	}

	// Scenario 4 (true release-A + lost final answer): Attempt 1 deletes VM and
	// actually releases A, then loses the verifying GET response while B remains;
	// Attempt 2 sees VM and A already gone, preserves B, sends 0 DELETEs of B,
	// sets cleanup_pending=true, and keeps both receipts open.
	t.Run("4_A_actually_released_response_lost_retry_preserves_B", func(t *testing.T) {
		vm := &provision.VM{
			ID:               vmID,
			Name:             "multi-vm",
			Status:           "active",
			InterfaceIDs:     []string{ifA, ifB},
			AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
			InterfaceFloatingIPs: []provision.IfaceFloatingIP{
				{ID: fipA, IPAddress: ipA},
				{ID: fipB, IPAddress: ipB},
			},
		}
		fips := []*provision.FloatingIP{
			{ID: fipA, Name: "fip-multi-vm-1", IPAddress: ipA, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifA + `","vm_id":"` + vmID + `"}`)},
			{ID: fipB, Name: "user-iface-b", IPAddress: ipB, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
		}
		r, cloud, root, opened := setup(t, vm, fips, nil, nil, nil)
		dir := intent.Dir(root)

		// Attempt 1: VM is deleted and A is actually deleted, but verifying GET A fails (lost response).
		base := r.newEngine
		r.newEngine = func(overrides map[string]any) (*engine.Engine, error) {
			eng, err := base(overrides)
			if err == nil {
				eng.Cloud = lostReleaseReadbackCloud{cloud, fipA}
			}
			return eng, err
		}
		text1, err1 := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
		r.newEngine = base
		if err1 || answerStatus(text1) != "ok" || !answerCleanupPending(text1) {
			t.Fatalf("attempt 1 want ok + cleanup_pending=true, got err=%v text=%s", err1, text1)
		}
		var got1 map[string]any
		if err := json.Unmarshal([]byte(text1), &got1); err != nil {
			t.Fatal(err)
		}
		if got1["floating_ip_id"] != fipA || got1["released_floating_ip_id"] != nil {
			t.Fatalf("attempt 1 must leave the release of %s unconfirmed: %s", fipA, text1)
		}
		cloud.mu.Lock()
		delAfter1 := slices.Clone(cloud.deletedFIPs)
		cloud.mu.Unlock()
		if !slices.Equal(delAfter1, []string{fipA}) {
			t.Fatalf("attempt 1 deletedFIPs = %v, want [%s] (A actually released)", delAfter1, fipA)
		}
		foundBOnIntent := false
		for _, in := range intent.Pending(dir) {
			if in.Tool == "destroy" && in.FloatingIPRetained && slices.Contains(in.RetainedFloatingIPIDs, fipB) {
				foundBOnIntent = true
			}
		}
		if !foundBOnIntent {
			t.Fatalf("expected destroy intent to record retained ID %s after attempt 1, got %+v", fipB, intent.Pending(dir))
		}

		// Between attempts: VM and A are gone (GET A -> 404); B remains detached in project.
		cloud.mu.Lock()
		cloud.fipsByProject[projA] = []*provision.FloatingIP{
			{ID: fipB, Name: "user-iface-b", IPAddress: ipB, State: "available"},
		}
		cloud.mu.Unlock()

		// Retry preview & confirmed destroy: A is confirmed gone, B preserved, 0 extra FIP DELETEs.
		prev2, prev2Err := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
		if !prev2Err || answerStatus(prev2) != "confirmation_required" || !strings.Contains(prev2, fipB) {
			t.Fatalf("retry preview must preserve B (%s): err=%v text=%s", fipB, prev2Err, prev2)
		}
		text2, err2 := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
		if err2 || answerStatus(text2) != "already_deleted" {
			t.Fatalf("attempt 2 want already_deleted, got err=%v text=%s", err2, text2)
		}
		var got2 map[string]any
		if err := json.Unmarshal([]byte(text2), &got2); err != nil {
			t.Fatal(err)
		}
		if got2["cleanup_pending"] != true || !strings.Contains(stringArg(got2, "floating_ip"), fipB) {
			t.Fatalf("attempt 2 must report B with cleanup_pending=true: %s", text2)
		}
		cloud.mu.Lock()
		delAfter2 := slices.Clone(cloud.deletedFIPs)
		cloud.mu.Unlock()
		if !slices.Equal(delAfter2, []string{fipA}) {
			t.Fatalf("attempt 2 must not delete B or re-delete A: %v", delAfter2)
		}
		left := intent.Pending(dir)
		hasCreate := slices.ContainsFunc(left, func(in intent.Intent) bool { return in.ID == opened.ID })
		hasDestroyB := slices.ContainsFunc(left, func(in intent.Intent) bool {
			return in.Tool == "destroy" && in.FloatingIPRetained && slices.Contains(in.RetainedFloatingIPIDs, fipB)
		})
		if !hasCreate || !hasDestroyB || len(left) != 2 {
			t.Fatalf("expected open provision receipt %s and retained-FIP destroy receipt for %s to remain, got %+v", opened.ID, fipB, left)
		}
	})
}

// Explicit release_ip=false on a confirmed FIP is deliberate (cleanup_pending
// omitted/false), while unconfirmed/ambiguous FIP (external IP without ID,
// missing binding, list error) or default-retained user FIP sets
// cleanup_pending=true consistently with Engine.Destroy.
func TestDestroyTargeted_CleanupPendingDistinguishesDeliberateKeepFromResidual(t *testing.T) {
	const (
		projA = "11111111-1111-4111-8111-111111111111"
		vmID  = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa711"
		fipA  = "cccccccc-cccc-4ccc-8ccc-ccccccccc711"
		ifUnk = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbb711"
		ipA   = "203.0.113.55"
	)

	cases := []struct {
		name               string
		args               map[string]any
		vmFloatingIP       string
		stateRec           *state.DeploymentRecord
		fips               []*provision.FloatingIP
		fipErr             error
		wantCleanupPending bool
		wantCreateClosed   bool
	}{
		{
			name:               "deliberate release_ip=false on confirmed FIP ID does not set cleanup_pending",
			args:               map[string]any{"vm_id": vmID, "release_ip": false, "confirmed": true},
			stateRec:           &state.DeploymentRecord{ID: "dep-1", ProjectID: projA, VMID: vmID, VMName: "keep-vs-residual", VMIP: ipA, FloatingIPID: fipA, Status: "running", CreatedAt: time.Now()},
			fips:               []*provision.FloatingIP{{ID: fipA, Name: "fip-vm-1", IPAddress: ipA, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)}},
			wantCleanupPending: false,
			wantCreateClosed:   false,
		},
		{
			name:               "release_ip=false with only external state VMIP without ID sets cleanup_pending=true",
			args:               map[string]any{"vm_id": vmID, "release_ip": false, "confirmed": true},
			stateRec:           &state.DeploymentRecord{ID: "dep-legacy", ProjectID: projA, VMID: vmID, VMName: "keep-vs-residual", VMIP: ipA, Status: "running", CreatedAt: time.Now()},
			fips:               nil,
			wantCleanupPending: true,
			wantCreateClosed:   false,
		},
		{
			name:               "release_ip=false with missing FIP binding for VM external IP sets cleanup_pending=true",
			args:               map[string]any{"vm_id": vmID, "release_ip": false, "confirmed": true},
			vmFloatingIP:       ipA,
			fips:               nil,
			wantCleanupPending: true,
			wantCreateClosed:   false,
		},
		{
			name:               "release_ip=false with ListFloatingIPs failure sets cleanup_pending=true",
			args:               map[string]any{"vm_id": vmID, "release_ip": false, "confirmed": true},
			fipErr:             errors.New("floating ip list 503"),
			wantCleanupPending: true,
			wantCreateClosed:   false,
		},
		{
			name:               "release_ip=false with unconfirmed interface-only FIP sets cleanup_pending=true",
			args:               map[string]any{"vm_id": vmID, "release_ip": false, "confirmed": true},
			fips:               []*provision.FloatingIP{{ID: fipA, Name: "user-ip", IPAddress: ipA, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifUnk + `"}`)}},
			wantCleanupPending: true,
			wantCreateClosed:   false,
		},
		{
			name:               "release_ip=false on purely private VM closes receipt with cleanup_pending=false",
			args:               map[string]any{"vm_id": vmID, "release_ip": false, "confirmed": true},
			stateRec:           &state.DeploymentRecord{ID: "dep-priv", ProjectID: projA, VMID: vmID, VMName: "keep-vs-residual", VMIP: "10.0.0.15", Status: "running", CreatedAt: time.Now()},
			fips:               nil,
			wantCleanupPending: false,
			wantCreateClosed:   true,
		},
		{
			name:               "default destroy retaining user-owned FIP sets cleanup_pending=true",
			args:               map[string]any{"vm_id": vmID, "confirmed": true},
			fips:               []*provision.FloatingIP{{ID: fipA, Name: "user-ip", IPAddress: ipA, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)}},
			wantCleanupPending: true,
			wantCreateClosed:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := newProvisionReceiptCloud()
			cloud.vmsByProject[projA] = []*provision.VM{{
				ID:               vmID,
				Name:             "keep-vs-residual",
				Status:           "active",
				FloatingIP:       tc.vmFloatingIP,
				AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
			}}
			cloud.fipsByProject[projA] = tc.fips
			cloud.listFIPsErr = tc.fipErr

			r, root := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
				DestroyPollInterval: 5 * time.Millisecond,
				DestroyPollTimeout:  200 * time.Millisecond,
				FIPRetryInterval:    5 * time.Millisecond,
			})
			if tc.stateRec != nil {
				sf := &state.File{Version: 1, Deployments: []state.DeploymentRecord{*tc.stateRec}}
				if err := state.Write(state.DefaultPath(root), sf); err != nil {
					t.Fatal(err)
				}
			}
			eng, err := r.newEngine(map[string]any{"ProjectID": projA})
			if err != nil {
				t.Fatal(err)
			}
			dir := intent.Dir(root)
			opened, err := intent.Open(dir, intent.Intent{
				Tool:           "provision",
				Name:           "keep-vs-residual",
				ProjectID:      projA,
				Key:            eng.Maker(),
				KeyFingerprint: makerFingerprint(eng),
				PID:            exitedPID(t),
				StartedAt:      time.Now().Add(-2 * time.Minute),
				AcceptedID:     vmID,
				Sent:           true,
				Ended:          true,
			})
			if err != nil {
				t.Fatal(err)
			}

			text, isErr := r.handlers["destroy"](context.Background(), tc.args)
			if isErr || answerStatus(text) != "ok" {
				t.Fatalf("destroy failed: err=%v text=%s", isErr, text)
			}
			var got map[string]any
			if err := json.Unmarshal([]byte(text), &got); err != nil {
				t.Fatal(err)
			}
			gotPending, _ := got["cleanup_pending"].(bool)
			if gotPending != tc.wantCleanupPending {
				t.Errorf("cleanup_pending = %v, want %v (%s)", gotPending, tc.wantCleanupPending, text)
			}
			cloud.mu.Lock()
			deletedFIPs := slices.Clone(cloud.deletedFIPs)
			cloud.mu.Unlock()
			if len(deletedFIPs) != 0 {
				t.Errorf("expected 0 FIP DELETE calls, got %v", deletedFIPs)
			}
			left := intent.Pending(dir)
			hasCreate := slices.ContainsFunc(left, func(in intent.Intent) bool { return in.ID == opened.ID })
			if hasCreate == tc.wantCreateClosed {
				t.Errorf("create receipt open=%v, want closed=%v (pending=%+v)", hasCreate, tc.wantCreateClosed, left)
			}
		})
	}
}

// doctor must never close a destroy receipt with a retained floating IP solely
// because vm_list is empty: it checks each retained FIP ID, keeps the receipt
// open while any ID still exists or cannot be checked (or when retained FIP is
// unknown), and closes the receipt only once all retained IDs are confirmed
// absent (GET 404).
func TestDoctor_RetainedFloatingIPOnDestroyReceipt(t *testing.T) {
	const (
		projA = "11111111-1111-4111-8111-111111111111"
		vmID  = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa801"
		fipB  = "cccccccc-cccc-4ccc-8ccc-ccccccccc802"
		ipB   = "203.0.113.82"
	)

	for _, held := range []bool{false, true} {
		label := "ended_destroy_receipt"
		if held {
			label = "held_destroy_receipt"
		}
		t.Run(label, func(t *testing.T) {
			cloud := newProvisionReceiptCloud()
			// VM is already absent; user FIP B still exists.
			cloud.fipsByProject[projA] = []*provision.FloatingIP{{
				ID: fipB, Name: "user-retained-b", IPAddress: ipB, State: "available",
			}}
			r, root := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
				DestroyPollInterval: 5 * time.Millisecond,
				DestroyPollTimeout:  200 * time.Millisecond,
			})
			eng, err := r.newEngine(map[string]any{"ProjectID": projA})
			if err != nil {
				t.Fatal(err)
			}
			dir := intent.Dir(root)
			rec, err := intent.Open(dir, intent.Intent{
				Tool:                  "destroy",
				Target:                "vm_id=" + vmID,
				ProjectID:             projA,
				Key:                   eng.Maker(),
				KeyFingerprint:        makerFingerprint(eng),
				PID:                   exitedPID(t),
				StartedAt:             time.Now().Add(-5 * time.Minute),
				Sent:                  true,
				Ended:                 !held,
				Held:                  held,
				FloatingIPRetained:    true,
				RetainedFloatingIPIDs: []string{fipB},
			})
			if err != nil {
				t.Fatal(err)
			}

			// 1. VM absent, B still exists -> doctor keeps receipt open and names B.
			detail, settled, _, _ := r.checkPending(context.Background(), rec, eng, "")
			if settled || !strings.Contains(detail, fipB) {
				t.Fatalf("while B exists: settled=%v detail=%q, want settled=false naming %s", settled, detail, fipB)
			}

			// 2. VM absent, GET B errors -> fail closed, keep receipt open.
			cloud.mu.Lock()
			cloud.getFIPErr = clierrors.New(clierrors.CodeAPIUnreachable, "timeout reading FIP", "")
			cloud.mu.Unlock()
			detail, settled, _, _ = r.checkPending(context.Background(), rec, eng, "")
			if settled || !strings.Contains(detail, fipB) {
				t.Fatalf("on GET B error: settled=%v detail=%q, want settled=false naming %s", settled, detail, fipB)
			}

			// 3. Unknown retained FIP -> always stays open even when FIP list/GET is empty.
			unknownRec := rec
			unknownRec.RetainedFloatingIPUnknown = true
			cloud.mu.Lock()
			cloud.getFIPErr = nil
			cloud.fipsByProject[projA] = nil
			cloud.mu.Unlock()
			if _, settled, _, _ := r.checkPending(context.Background(), unknownRec, eng, ""); settled {
				t.Fatalf("unknown retained FIP must never settle in doctor")
			}

			// 4. B confirmed released (GET 404) -> doctor settles and closes receipt.
			if _, settled, _, _ := r.checkPending(context.Background(), rec, eng, ""); !settled {
				t.Fatalf("once B is confirmed gone (404), doctor should settle receipt")
			}
		})
	}
}

// Verify both Held and normal destroy retries preserve retained user FIP B
// across retry #1, retry #2, subsequent previews, fresh registry restarts, and
// doctor calls until B is confirmed released, with 0 DELETEs of B.
func TestDestroy_HeldAndNormalRetriesPreserveRetainedBThroughDoctor(t *testing.T) {
	const (
		projA = "11111111-1111-4111-8111-111111111111"
		vmID  = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa811"
		ifA   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbb811"
		ifB   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbb812"
		fipA  = "cccccccc-cccc-4ccc-8ccc-ccccccccc811"
		fipB  = "cccccccc-cccc-4ccc-8ccc-ccccccccc812"
		ipA   = "203.0.113.11"
		ipB   = "203.0.113.12"
	)

	t.Run("Held -> DELETE -> VM absent -> B present -> retry #1 -> retry #2 -> doctor", func(t *testing.T) {
		cloud := newProvisionReceiptCloud()
		cloud.vmsByProject[projA] = []*provision.VM{{
			ID: vmID, Name: "qa-vm", Status: "active", FloatingIP: ipA,
			InterfaceIDs:         []string{ifA, ifB},
			InterfaceFloatingIPs: []provision.IfaceFloatingIP{{ID: fipA, IPAddress: ipA}, {ID: fipB, IPAddress: ipB}},
			AvailabilityZone:     &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
		}}
		cloud.fipsByProject[projA] = []*provision.FloatingIP{
			{ID: fipA, Name: "fip-qa-vm-1", IPAddress: ipA, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifA + `"}`)},
			{ID: fipB, Name: "user-b", IPAddress: ipB, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
		}
		cloud.ifacesByProject[projA] = []*provision.Interface{
			{ID: ifA, VM: &provision.InterfaceVM{ID: vmID}},
			{ID: ifB, VM: &provision.InterfaceVM{ID: vmID}},
		}
		r, root := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
			DestroyPollInterval: 5 * time.Millisecond,
			DestroyPollTimeout:  200 * time.Millisecond,
		})
		eng, err := r.newEngine(map[string]any{"ProjectID": projA})
		if err != nil {
			t.Fatal(err)
		}
		dir := intent.Dir(root)
		held, err := intent.Open(dir, intent.Intent{
			Tool:           "destroy",
			Target:         "vm_id=" + vmID,
			ProjectID:      projA,
			Key:            eng.Maker(),
			KeyFingerprint: makerFingerprint(eng),
			PID:            exitedPID(t),
			StartedAt:      time.Now().Add(-5 * time.Minute),
			Sent:           true,
			Held:           true,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Step 1: Held destroy interrupted on DELETE.
		cloud.deleteVMErr = clierrors.New(clierrors.CodeAPIUnreachable, "cut on delete", "")
		if _, isErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true}); !isErr {
			t.Fatalf("expected interrupted DELETE error")
		}

		// Step 2: VM and A are gone, B remains present.
		cloud.mu.Lock()
		cloud.deleteVMErr = nil
		cloud.vmsByProject[projA] = nil
		cloud.fipsByProject[projA] = []*provision.FloatingIP{{ID: fipB, Name: "user-b", IPAddress: ipB, State: "available"}}
		cloud.ifacesByProject[projA] = nil
		cloud.mu.Unlock()

		// Step 3: Retry #1 (already_deleted) AND Retry #2 (preview + already_deleted) must preserve B.
		for attempt := 1; attempt <= 2; attempt++ {
			prev, prevErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
			if !prevErr || !strings.Contains(prev, fipB) {
				t.Fatalf("retry #%d preview lost B (%s): err=%v text=%s", attempt, fipB, prevErr, prev)
			}
			text, isErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			if isErr || answerStatus(text) != "already_deleted" || !answerCleanupPending(text) || !strings.Contains(text, fipB) {
				t.Fatalf("retry #%d want already_deleted + cleanup_pending + %s, got err=%v text=%s", attempt, fipB, isErr, text)
			}
			left := intent.Pending(dir)
			if len(left) != 1 || left[0].ID != held.ID || !left[0].Held || !slices.Contains(left[0].RetainedFloatingIPIDs, fipB) {
				t.Fatalf("after retry #%d: expected Held receipt %s preserving %s, got %+v", attempt, held.ID, fipB, left)
			}
		}

		// Step 4: doctor while B exists keeps receipt open.
		left := intent.Pending(dir)
		if detail, settled, _, _ := r.checkPending(context.Background(), left[0], eng, ""); settled || !strings.Contains(detail, fipB) {
			t.Fatalf("doctor while B exists: settled=%v detail=%q", settled, detail)
		}

		// Step 5: Once B is released, doctor settles it.
		cloud.mu.Lock()
		cloud.fipsByProject[projA] = nil
		deletedFIPs := slices.Clone(cloud.deletedFIPs)
		cloud.mu.Unlock()
		if slices.Contains(deletedFIPs, fipB) {
			t.Fatalf("user FIP B (%s) must never be auto-deleted: %v", fipB, deletedFIPs)
		}
		if _, settled, _, _ := r.checkPending(context.Background(), left[0], eng, ""); !settled {
			t.Fatalf("doctor must settle receipt once B is confirmed gone")
		}
	})

	t.Run("normal destroy without prior receipt preserves B for subsequent preview and doctor", func(t *testing.T) {
		cloud := newProvisionReceiptCloud()
		cloud.vmsByProject[projA] = []*provision.VM{{
			ID: vmID, Name: "qa-vm", Status: "active", FloatingIP: ipA,
			InterfaceIDs:         []string{ifA, ifB},
			InterfaceFloatingIPs: []provision.IfaceFloatingIP{{ID: fipA, IPAddress: ipA}, {ID: fipB, IPAddress: ipB}},
			AvailabilityZone:     &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
		}}
		cloud.fipsByProject[projA] = []*provision.FloatingIP{
			{ID: fipA, Name: "fip-qa-vm-1", IPAddress: ipA, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifA + `","vm_id":"` + vmID + `"}`)},
			{ID: fipB, Name: "user-b", IPAddress: ipB, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
		}
		cloud.ifacesByProject[projA] = []*provision.Interface{
			{ID: ifA, VM: &provision.InterfaceVM{ID: vmID}},
			{ID: ifB, VM: &provision.InterfaceVM{ID: vmID}},
		}
		r, root := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
			DestroyPollInterval: 5 * time.Millisecond,
			DestroyPollTimeout:  200 * time.Millisecond,
		})
		sf := &state.File{Version: 1, Deployments: []state.DeploymentRecord{{
			ID: "dep-1", ProjectID: projA, VMID: vmID, VMName: "qa-vm", VMIP: ipA, FloatingIPID: fipA, FloatingIPOwned: true, Status: "running", CreatedAt: time.Now(),
		}}}
		if err := state.Write(state.DefaultPath(root), sf); err != nil {
			t.Fatal(err)
		}

		// Normal confirmed destroy: A released, B kept, cleanup_pending=true.
		text, isErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
		if isErr || answerStatus(text) != "ok" || !answerCleanupPending(text) || !strings.Contains(text, fipB) {
			t.Fatalf("normal destroy want ok + cleanup_pending + %s, got err=%v text=%s", fipB, isErr, text)
		}

		// Next preview (simulating fresh MCP restart with same state dir) STILL warns about B.
		prev2, prevErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
		if !prevErr || answerStatus(prev2) != "confirmation_required" || !strings.Contains(prev2, fipB) {
			t.Fatalf("next preview after normal destroy lost B (%s): err=%v text=%s", fipB, prevErr, prev2)
		}
		cloud.mu.Lock()
		deletedFIPs := slices.Clone(cloud.deletedFIPs)
		cloud.mu.Unlock()
		if !slices.Equal(deletedFIPs, []string{fipA}) {
			t.Fatalf("deletedFIPs = %v, want [%s] only (never %s)", deletedFIPs, fipA, fipB)
		}
	})
}

// Strict HTTP 404 classification matrix for floatingip.Gone, receipt retention,
// and doctor settlement: only a complete, unambiguous confirmation that the
// specific floating IP is absent allows settling the receipt.
func TestDoctor_RetainedFloatingIP_Strict404Classification(t *testing.T) {
	const (
		projA    = "11111111-1111-4111-8111-111111111111"
		vmID     = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa901"
		fipB     = "cccccccc-cccc-4ccc-8ccc-ccccccccc902"
		otherFIP = "cccccccc-cccc-4ccc-8ccc-ccccccccc999"
	)

	cases := []struct {
		name         string
		body         string
		contentRange string
		truncated    bool
		wantGone     bool
	}{
		{
			name:     "confirmed absence by specific service code",
			body:     `[{"code":"floating_ip_not_found","message":"floating IP not found"}]`,
			wantGone: true,
		},
		{
			name:     "confirmed absence by detail with matching ID",
			body:     `{"detail":"Floating IP ` + fipB + ` not found"}`,
			wantGone: true,
		},
		{
			name:     "generic 404 without resource identification (message)",
			body:     `{"message":"resource not found"}`,
			wantGone: false,
		},
		{
			name:     "generic 404 without resource identification (detail)",
			body:     `{"detail":"resource not found"}`,
			wantGone: false,
		},
		{
			name:     "generic 404 without resource identification (gateway Not Found)",
			body:     `{"code":5,"message":"Not Found"}`,
			wantGone: false,
		},
		{
			name:     "conflicting message and detail",
			body:     `{"message":"floating IP not found","detail":"route not found"}`,
			wantGone: false,
		},
		{
			name:     "conflicting message and capitalized Detail",
			body:     `{"message":"floating IP not found","Detail":"other"}`,
			wantGone: false,
		},
		{
			name:     "conflicting message and detail with service code",
			body:     `{"code":"floating_ip_not_found","message":"floating IP not found","detail":"project not found"}`,
			wantGone: false,
		},
		{
			name:     "foreign capitalized Code with floating IP message",
			body:     `{"Code":"project_not_found","message":"floating IP not found"}`,
			wantGone: false,
		},
		{
			name:     "case-conflicting duplicate detail keys",
			body:     `{"detail":"Floating IP ` + fipB + ` not found","Detail":"Floating IP ` + fipB + ` not found"}`,
			wantGone: false,
		},
		{
			name:     "case-conflicting duplicate code keys",
			body:     `{"code":"floating_ip_not_found","Code":"floating_ip_not_found","message":"floating IP not found"}`,
			wantGone: false,
		},
		{
			name:     "case-conflicting duplicate message keys",
			body:     `{"message":"floating IP not found","Message":"other"}`,
			wantGone: false,
		},
		{
			name:     "message naming a different floating IP ID",
			body:     `{"detail":"Floating IP ` + otherFIP + ` not found"}`,
			wantGone: false,
		},
		{
			name:     "capitalized Detail naming a different floating IP ID",
			body:     `{"Detail":"Floating IP ` + otherFIP + ` not found"}`,
			wantGone: false,
		},
		{
			name:     "capitalized ERROR_MSG mixed with floating IP message",
			body:     `{"ERROR_MSG":"Route not found","message":"floating IP not found"}`,
			wantGone: false,
		},
		{
			name:     "code 5 resource not found with conflicting capitalized Detail",
			body:     `{"code":5,"message":"resource not found","Detail":"other"}`,
			wantGone: false,
		},
		{
			name:     "gone with foreign capitalized Code",
			body:     `{"Code":"project_not_found","message":"gone"}`,
			wantGone: false,
		},
		{
			name:     "dependent object error (interface of floating IP)",
			body:     `{"detail":"interface for floating IP ` + fipB + ` not found"}`,
			wantGone: false,
		},
		{
			name:     "dependent object error (floating IP attachment)",
			body:     `{"message":"floating IP ` + fipB + ` interface not found"}`,
			wantGone: false,
		},
		{
			name:      "incomplete HTTP 404 response (truncated body)",
			body:      `[{"code":"floating_ip_not_found","message":"floating IP not found"}]`,
			truncated: true,
			wantGone:  false,
		},
		{
			name:         "incomplete HTTP 404 response (Content-Range)",
			body:         `[{"code":"floating_ip_not_found","message":"floating IP not found"}]`,
			contentRange: "bytes 0-10/100",
			wantGone:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/token":
					_, _ = io.WriteString(w, `{"access_token":"test-token","expires_in":3600}`)
				case r.Method == http.MethodGet && (r.URL.Path == "/api/v1/vms/"+vmID || r.URL.Path == "/api/v1.1/vms/"+vmID):
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"code":5,"message":"resource not found"}`)
				case r.Method == http.MethodGet && (r.URL.Path == "/api/v1/vms" || r.URL.Path == "/api/v1.1/vms"):
					_, _ = io.WriteString(w, `{"items":[],"total":0}`)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipB:
					if tc.contentRange != "" {
						w.Header().Set("Content-Range", tc.contentRange)
					}
					if tc.truncated {
						w.Header().Set("Content-Length", strconv.Itoa(len(tc.body)+1))
					}
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, tc.body)
				default:
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"detail":"unexpected path"}`)
				}
			}))
			t.Cleanup(srv.Close)
			setDiagnosticProbe(t, reachableProbe())
			oldIAM, oldCompute := auth.IAMEndpoint, ComputeBaseURL
			t.Cleanup(func() { auth.IAMEndpoint, ComputeBaseURL = oldIAM, oldCompute })
			auth.IAMEndpoint, ComputeBaseURL = srv.URL+"/token", srv.URL
			prevBase := httpretry.DefaultBase
			httpretry.DefaultBase = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == strings.TrimPrefix(srv.URL, "http://") {
					return http.DefaultTransport.RoundTrip(req)
				}
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(rec, `{}`)
				return rec.Result(), nil
			})
			t.Cleanup(func() { httpretry.DefaultBase = prevBase })

			adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
			adapter.SetToken("test-token")

			// 1. Verify floatingip.Gone directly.
			gone, goneErr := floatingip.Gone(context.Background(), adapter, fipB)
			if gone != tc.wantGone {
				t.Fatalf("floatingip.Gone() = (%v, %v), want gone=%v", gone, goneErr, tc.wantGone)
			}
			if tc.wantGone && goneErr != nil {
				t.Fatalf("floatingip.Gone() unexpected err=%v on confirmed absence", goneErr)
			}
			if !tc.wantGone && goneErr == nil {
				t.Fatalf("floatingip.Gone() expected error on ambiguous/incomplete 404, got nil")
			}

			// 2. Verify doctor checkPending and full doctor handler + on-disk receipt.
			root := t.TempDir()
			r := New(func(map[string]any) (*engine.Engine, error) {
				return &engine.Engine{
					Config:   config.Config{ProjectID: projA, Region: "z", ImageID: "img-1", KeyID: "k", Secret: "s"},
					Auth:     staticToken{},
					Cloud:    adapter,
					Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
					StateDir: root,
					Timings: engine.Timings{
						DestroyPollInterval: 5 * time.Millisecond,
						DestroyPollTimeout:  200 * time.Millisecond,
					},
				}, nil
			})
			r.SetStateDir(root)
			eng, err := r.newEngine(map[string]any{"ProjectID": projA})
			if err != nil {
				t.Fatal(err)
			}
			dir := intent.Dir(root)
			rec, err := intent.Open(dir, intent.Intent{
				Tool:                  "destroy",
				Target:                "vm_id=" + vmID,
				ProjectID:             projA,
				Key:                   eng.Maker(),
				KeyFingerprint:        makerFingerprint(eng),
				PID:                   exitedPID(t),
				StartedAt:             time.Now().Add(-5 * time.Minute),
				Sent:                  true,
				Ended:                 true,
				FloatingIPRetained:    true,
				RetainedFloatingIPIDs: []string{fipB},
			})
			if err != nil {
				t.Fatal(err)
			}

			detail, settled, _, _ := r.checkPending(context.Background(), rec, eng, "")
			if settled != tc.wantGone {
				t.Fatalf("checkPending settled=%v (detail=%q), want %v", settled, detail, tc.wantGone)
			}

			docText, docErr := r.handlers["doctor"](context.Background(), map[string]any{})
			if docErr {
				t.Fatalf("doctor returned error: %s", docText)
			}
			left := intent.Pending(dir)
			if tc.wantGone {
				if len(left) != 0 {
					t.Fatalf("confirmed absence must close receipt in doctor, left=%+v\ndoctor: %s", left, docText)
				}
			} else {
				if len(left) != 1 || left[0].ID != rec.ID {
					t.Fatalf("ambiguous/incomplete 404 must keep receipt %s open in doctor, left=%+v\ndoctor: %s", rec.ID, left, docText)
				}
				if !strings.Contains(docText, fipB) {
					t.Fatalf("doctor output must continue warning about retained %s:\n%s", fipB, docText)
				}
			}
		})
	}
}

// Repeated destroy calls after a VM has already been deleted and its local
// deployment retired (leaving only an open retained-FIP receipt for user IP B)
// must never append outcome="unknown" entries or re-add the deleted VM to
// history.Live, must preserve the open receipt for B without growing copies,
// and must send zero extra VM or floating IP DELETE calls.
func TestDestroyTargeted_RepeatedDeleteWithRetainedFIP_NoUnknownGrowthOrLiveReentry(t *testing.T) {
	const (
		projA = "11111111-1111-4111-8111-111111111111"
		vmID  = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa951"
		ifA   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbb951"
		ifB   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbb952"
		fipA  = "cccccccc-cccc-4ccc-8ccc-ccccccccc951"
		fipB  = "cccccccc-cccc-4ccc-8ccc-ccccccccc952"
		ipA   = "203.0.113.91"
		ipB   = "203.0.113.92"
	)

	cloud := newProvisionReceiptCloud()
	cloud.vmsByProject[projA] = []*provision.VM{{
		ID:               vmID,
		Name:             "repeat-retained-vm",
		Status:           "active",
		FloatingIP:       ipA,
		InterfaceIDs:     []string{ifA, ifB},
		AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
		InterfaceFloatingIPs: []provision.IfaceFloatingIP{
			{ID: fipA, IPAddress: ipA},
			{ID: fipB, IPAddress: ipB},
		},
	}}
	cloud.fipsByProject[projA] = []*provision.FloatingIP{
		{ID: fipA, Name: "fip-repeat-retained-vm-1", IPAddress: ipA, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifA + `","vm_id":"` + vmID + `"}`)},
		{ID: fipB, Name: "user-retained-b", IPAddress: ipB, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
	}
	cloud.ifacesByProject[projA] = []*provision.Interface{
		{ID: ifA, VM: &provision.InterfaceVM{ID: vmID}},
		{ID: ifB, VM: &provision.InterfaceVM{ID: vmID}},
	}

	r, root := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
		DestroyPollInterval: 5 * time.Millisecond,
		DestroyPollTimeout:  200 * time.Millisecond,
	})
	sf := &state.File{Version: 1, Deployments: []state.DeploymentRecord{{
		ID:              "dep-repeat-retained",
		ProjectID:       projA,
		VMID:            vmID,
		VMName:          "repeat-retained-vm",
		VMIP:            ipA,
		FloatingIPID:    fipA,
		FloatingIPOwned: true,
		Status:          "running",
		CreatedAt:       time.Now(),
	}}}
	if err := state.Write(state.DefaultPath(root), sf); err != nil {
		t.Fatal(err)
	}

	dir := intent.Dir(root)

	// Call 1: deletes the VM, releases evo FIP A, keeps user FIP B, clears local deployment.
	text1, err1 := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
	if err1 || answerStatus(text1) != "ok" || !answerCleanupPending(text1) {
		t.Fatalf("call 1 want ok + cleanup_pending=true, got err=%v text=%s", err1, text1)
	}
	sfAfter1, err := state.Read(state.DefaultPath(root))
	if err != nil {
		t.Fatal(err)
	}
	if len(sfAfter1.Deployments) != 0 {
		t.Fatalf("expected local deployments retired after call 1, got %+v", sfAfter1.Deployments)
	}

	// Simulate detached user FIP B remaining in the project.
	cloud.mu.Lock()
	cloud.fipsByProject[projA] = []*provision.FloatingIP{
		{ID: fipB, Name: "user-retained-b", IPAddress: ipB, State: "available"},
	}
	cloud.mu.Unlock()

	checkInvariants := func(attempt int) {
		t.Helper()
		cloud.mu.Lock()
		vmDeletes := cloud.deleteVMCalls
		deletedFIPs := slices.Clone(cloud.deletedFIPs)
		cloud.mu.Unlock()
		if vmDeletes != 1 {
			t.Fatalf("attempt %d: DeleteVMInProject calls = %d, want 1", attempt, vmDeletes)
		}
		if !slices.Equal(deletedFIPs, []string{fipA}) {
			t.Fatalf("attempt %d: deletedFIPs = %v, want [%s] only", attempt, deletedFIPs, fipA)
		}
		left := intent.Pending(dir)
		if len(left) != 1 || left[0].Tool != "destroy" || !left[0].FloatingIPRetained || !slices.Equal(left[0].RetainedFloatingIPIDs, []string{fipB}) {
			t.Fatalf("attempt %d: want single open retained-FIP receipt for %s, got %+v", attempt, fipB, left)
		}
		lines, _ := historyOf(t, root)
		live := history.Live(lines)
		unknownCount := 0
		for _, l := range lines {
			if l.ResourceID == vmID && l.Outcome == history.Unknown {
				unknownCount++
			}
		}
		if unknownCount != 0 {
			t.Fatalf("attempt %d: got %d outcome=unknown history lines for deleted VM %s, want 0:\n%+v", attempt, unknownCount, vmID, lines)
		}
		for _, l := range live {
			if l.ResourceID == vmID {
				t.Fatalf("attempt %d: deleted VM %s re-entered history.Live: %+v", attempt, vmID, live)
			}
		}
	}

	checkInvariants(1)

	// Calls 2 and 3: repeat destroy on the already-deleted VM.
	for attempt := 2; attempt <= 3; attempt++ {
		text, isErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
		if isErr || answerStatus(text) != "already_deleted" || !answerCleanupPending(text) {
			t.Fatalf("attempt %d want already_deleted + cleanup_pending=true, got err=%v text=%s", attempt, isErr, text)
		}
		if !strings.Contains(text, fipB) {
			t.Fatalf("attempt %d must continue naming retained FIP %s: %s", attempt, fipB, text)
		}
		checkInvariants(attempt)
	}
}

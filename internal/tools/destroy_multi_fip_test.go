// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/intent"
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
			ID:           vmID,
			VMID:         vmID,
			VMName:       "multi-vm",
			ProjectID:    projA,
			VMIP:         ipA,
			FloatingIPID: fipA,
			Status:       "running",
			CreatedAt:    time.Now(),
			UpdatedAt:    time.Now(),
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
				{ID: fipA, Name: "fip-multi-vm-1", IPAddress: ipA, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifA + `"}`)},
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
			for _, internal := range []string{floatingIPRetainedField, retainedFloatingIPIDsField, retainedFloatingIPUnknownField, releasedFloatingIPIDsField, retainedFIPOnlyCleanupField} {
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
				if len(left) != 1 || left[0].ID != opened.ID {
					t.Fatalf("expected create receipt %s to stay open, got %+v", opened.ID, left)
				}
			}
		})
	}

	// Scenario 4: A released (or VM deleting) with lost answer -> retry preserves
	// knowledge of B even after B detaches and A is released.
	t.Run("4_A_and_B_lost_answer_retry_preserves_B", func(t *testing.T) {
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
			{ID: fipA, Name: "fip-multi-vm-1", IPAddress: ipA, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifA + `"}`)},
			{ID: fipB, Name: "user-iface-b", IPAddress: ipB, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
		}
		r, cloud, root, opened := setup(t, vm, fips, nil, nil, nil)
		dir := intent.Dir(root)

		// Attempt 1: VM stays deleting and DeleteVMInProject answer is lost.
		cloud.keepDeletingOnDelete = true
		cloud.deleteVMErr = clierrors.New(clierrors.CodeAPIUnreachable, "connection reset by peer", "")
		text1, err1 := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
		if !err1 || answerReason(text1) != clierrors.CodeAPIUnreachable {
			t.Fatalf("attempt 1 want API_UNREACHABLE, got err=%v text=%s", err1, text1)
		}
		foundBOnIntent := false
		for _, in := range intent.Pending(dir) {
			if in.Tool == "destroy" && in.FloatingIPRetained && slices.Contains(in.RetainedFloatingIPIDs, fipB) {
				foundBOnIntent = true
			}
		}
		if !foundBOnIntent {
			t.Fatalf("expected destroy intent to record retained ID %s, got %+v", fipB, intent.Pending(dir))
		}

		// Between attempts: B detaches (becomes available user FIP), VM finishes deleting, A is still present to be released on retry.
		cloud.mu.Lock()
		cloud.deleteVMErr = nil
		cloud.getVMErr = clierrors.New(clierrors.CodeVMNotFound, "gone", "")
		cloud.failGetAfter = 0
		cloud.fipsByProject[projA] = []*provision.FloatingIP{
			{ID: fipA, Name: "fip-multi-vm-1", IPAddress: ipA, State: "available"},
			{ID: fipB, Name: "user-iface-b", IPAddress: ipB, State: "available"},
		}
		cloud.mu.Unlock()

		// Retry preview and confirmed destroy release A, preserve B in output,
		// set cleanup_pending=true, and keep the create receipt open.
		prev2, prev2Err := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
		if !prev2Err || answerStatus(prev2) != "confirmation_required" || !strings.Contains(prev2, fipB) {
			t.Fatalf("retry preview must preserve B (%s): err=%v text=%s", fipB, prev2Err, prev2)
		}
		text2, err2 := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
		if err2 || answerStatus(text2) != "ok" {
			t.Fatalf("attempt 2 failed: err=%v text=%s", err2, text2)
		}
		var got2 map[string]any
		if err := json.Unmarshal([]byte(text2), &got2); err != nil {
			t.Fatal(err)
		}
		if got2["cleanup_pending"] != true || !strings.Contains(stringArg(got2, "floating_ip"), fipB) || got2["released_floating_ip"] != ipA {
			t.Fatalf("attempt 2 must release A and report B with cleanup_pending=true: %s", text2)
		}
		cloud.mu.Lock()
		deletedFIPs := slices.Clone(cloud.deletedFIPs)
		cloud.mu.Unlock()
		if !slices.Equal(deletedFIPs, []string{fipA}) {
			t.Errorf("deletedFIPs = %v, want [%s] only", deletedFIPs, fipA)
		}
		left := intent.Pending(dir)
		if len(left) != 1 || left[0].ID != opened.ID {
			t.Fatalf("expected only open provision receipt %s to remain, got %+v", opened.ID, left)
		}
	})
}

// Explicit release_ip=false on a confirmed FIP is deliberate (cleanup_pending
// omitted/false), while unconfirmed/ambiguous FIP or default-retained user FIP
// sets cleanup_pending=true consistently with Engine.Destroy.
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
		fips               []*provision.FloatingIP
		fipErr             error
		wantCleanupPending bool
	}{
		{
			name: "deliberate release_ip=false on confirmed FIP does not set cleanup_pending",
			args: map[string]any{"vm_id": vmID, "release_ip": false, "confirmed": true},
			fips: []*provision.FloatingIP{
				{ID: fipA, Name: "fip-vm-1", IPAddress: ipA, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			},
			wantCleanupPending: false,
		},
		{
			name:               "release_ip=false with ListFloatingIPs failure sets cleanup_pending=true",
			args:               map[string]any{"vm_id": vmID, "release_ip": false, "confirmed": true},
			fipErr:             errors.New("floating ip list 503"),
			wantCleanupPending: true,
		},
		{
			name: "release_ip=false with unconfirmed interface-only FIP sets cleanup_pending=true",
			args: map[string]any{"vm_id": vmID, "release_ip": false, "confirmed": true},
			fips: []*provision.FloatingIP{
				{ID: fipA, Name: "user-ip", IPAddress: ipA, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifUnk + `"}`)},
			},
			wantCleanupPending: true,
		},
		{
			name: "default destroy retaining user-owned FIP sets cleanup_pending=true",
			args: map[string]any{"vm_id": vmID, "confirmed": true},
			fips: []*provision.FloatingIP{
				{ID: fipA, Name: "user-ip", IPAddress: ipA, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			},
			wantCleanupPending: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := newProvisionReceiptCloud()
			cloud.vmsByProject[projA] = []*provision.VM{{
				ID:               vmID,
				Name:             "keep-vs-residual",
				Status:           "active",
				AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
			}}
			cloud.fipsByProject[projA] = tc.fips
			cloud.listFIPsErr = tc.fipErr

			r, _ := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
				DestroyPollInterval: 5 * time.Millisecond,
				DestroyPollTimeout:  200 * time.Millisecond,
				FIPRetryInterval:    5 * time.Millisecond,
			})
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
		})
	}
}

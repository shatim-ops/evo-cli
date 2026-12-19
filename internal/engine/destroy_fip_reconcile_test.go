// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestLegacyBinding_NormalizedIPsAndUnifiedRefs(t *testing.T) {
	const (
		vmID    = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa001"
		otherVM = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa002"
		iface1  = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbb001"
		fipID   = "cccccccc-cccc-4ccc-8ccc-ccccccccc001"
	)

	cases := []struct {
		name        string
		rec         state.DeploymentRecord
		vm          *provision.VM
		fips        []*provision.FloatingIP
		wantProved  string
		wantMatched bool
		wantAmbig   bool
	}{
		{
			name: "whitespace VMIP is empty and matches nothing",
			rec:  state.DeploymentRecord{VMID: vmID, VMName: "web", VMIP: "   "},
			fips: []*provision.FloatingIP{{ID: fipID, IPAddress: "203.0.113.10", VM: json.RawMessage(`{"id":"` + vmID + `"}`)}},
		},
		{
			name:        "IPv4 vs IPv4-mapped IPv6 with vm as object proves ID",
			rec:         state.DeploymentRecord{VMID: vmID, VMName: "web", VMIP: " ::ffff:203.0.113.10 "},
			fips:        []*provision.FloatingIP{{ID: fipID, IPAddress: "203.0.113.10", VM: json.RawMessage(`{"id":"` + vmID + `"}`)}},
			wantProved:  fipID,
			wantMatched: true,
		},
		{
			name:        "vm as JSON string proves ID consistently with object form",
			rec:         state.DeploymentRecord{VMID: vmID, VMName: "web", VMIP: "203.0.113.10"},
			fips:        []*provision.FloatingIP{{ID: fipID, IPAddress: "::ffff:203.0.113.10", VM: json.RawMessage(`"` + vmID + `"`)}},
			wantProved:  fipID,
			wantMatched: true,
		},
		{
			name:        "interface binding as string on VM card proves ID",
			rec:         state.DeploymentRecord{VMID: vmID, VMName: "web", VMIP: "203.0.113.10"},
			vm:          &provision.VM{ID: vmID, Name: "web", InterfaceIDs: []string{iface1}},
			fips:        []*provision.FloatingIP{{ID: fipID, IPAddress: "203.0.113.10", Interface: json.RawMessage(`"` + iface1 + `"`)}},
			wantProved:  fipID,
			wantMatched: true,
		},
		{
			name:        "contradictory binding to another VM never proves ownership",
			rec:         state.DeploymentRecord{VMID: vmID, VMName: "web", VMIP: "203.0.113.10"},
			vm:          &provision.VM{ID: vmID, Name: "web", InterfaceIDs: []string{iface1}},
			fips:        []*provision.FloatingIP{{ID: fipID, IPAddress: "203.0.113.10", VM: json.RawMessage(`"` + otherVM + `"`), Interface: json.RawMessage(`"` + iface1 + `"`)}},
			wantProved:  "",
			wantMatched: true,
		},
		{
			name:        "private state.VMIP matching FIP string is ignored and never auto-deleted",
			rec:         state.DeploymentRecord{VMID: vmID, VMName: "web", VMIP: "10.0.0.5"},
			fips:        []*provision.FloatingIP{{ID: fipID, IPAddress: "10.0.0.5", VM: json.RawMessage(`{"id":"` + vmID + `"}`)}},
			wantProved:  "",
			wantMatched: false,
		},
		{
			name:        "literal IP match on unbound FIP never grants auto-delete authority",
			rec:         state.DeploymentRecord{VMID: vmID, VMName: "web", VMIP: "203.0.113.10"},
			vm:          &provision.VM{ID: vmID, Name: "web", FloatingIP: "203.0.113.10"},
			fips:        []*provision.FloatingIP{{ID: fipID, IPAddress: "203.0.113.10"}},
			wantProved:  "",
			wantMatched: true,
		},
		{
			name: "conflicting UUIDs on same external IP fail closed [evoA, userB]",
			rec:  state.DeploymentRecord{VMID: vmID, VMName: "qa-vm", VMIP: "192.0.2.13"},
			vm:   &provision.VM{ID: vmID, Name: "qa-vm", InterfaceIDs: []string{iface1}, FloatingIP: "192.0.2.13"},
			fips: []*provision.FloatingIP{
				{ID: "33333333-3333-4333-8333-333333333333", Name: "fip-qa-vm-test", IPAddress: "192.0.2.13", State: "available"},
				{ID: "44444444-4444-4444-8444-444444444444", Name: "user-ip", IPAddress: "192.0.2.13", State: "in_use", Interface: json.RawMessage(`{"id":"` + iface1 + `"}`)},
			},
			wantProved:  "",
			wantMatched: true,
			wantAmbig:   true,
		},
		{
			name: "conflicting UUIDs on same external IP fail closed [userB, evoA]",
			rec:  state.DeploymentRecord{VMID: vmID, VMName: "qa-vm", VMIP: "192.0.2.13"},
			vm:   &provision.VM{ID: vmID, Name: "qa-vm", InterfaceIDs: []string{iface1}, FloatingIP: "192.0.2.13"},
			fips: []*provision.FloatingIP{
				{ID: "44444444-4444-4444-8444-444444444444", Name: "user-ip", IPAddress: "192.0.2.13", State: "in_use", Interface: json.RawMessage(`{"id":"` + iface1 + `"}`)},
				{ID: "33333333-3333-4333-8333-333333333333", Name: "fip-qa-vm-test", IPAddress: "192.0.2.13", State: "available"},
			},
			wantProved:  "",
			wantMatched: true,
			wantAmbig:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proved, matched, ambig := legacyBinding(tc.rec.ProjectID, &tc.rec, tc.vm, tc.fips, nil, nil)
			gotID := ""
			if proved != nil {
				gotID = proved.ID
			}
			if gotID != tc.wantProved || matched != tc.wantMatched || ambig != tc.wantAmbig {
				t.Fatalf("legacyBinding = (id=%q, matched=%v, ambig=%v), want (id=%q, matched=%v, ambig=%v)",
					gotID, matched, ambig, tc.wantProved, tc.wantMatched, tc.wantAmbig)
			}
		})
	}
}

func TestFindRetainedFloatingIP_NormalizedAndContradictoryCases(t *testing.T) {
	const (
		vmID    = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa011"
		otherVM = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa012"
		ifA     = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbb011"
		ifB     = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbb012"
		fipA    = "cccccccc-cccc-4ccc-8ccc-ccccccccc011"
		fipB    = "cccccccc-cccc-4ccc-8ccc-ccccccccc012"
	)

	cases := []struct {
		name         string
		vm           *provision.VM
		fips         []*provision.FloatingIP
		ifaces       []*provision.Interface
		opts         RetainedFloatingIPOptions
		wantRetained bool
		wantBoundIDs []string
		wantCandIDs  []string
		wantUnknown  bool
	}{
		{
			name: "private FloatingIP does not hide external PublicIP",
			vm:   &provision.VM{ID: vmID, Name: "web", FloatingIP: "10.0.0.5", PublicIP: " ::ffff:203.0.113.20 "},
			fips: []*provision.FloatingIP{
				{ID: fipB, Name: "user-ip", IPAddress: "203.0.113.20"},
			},
			wantRetained: true,
			wantBoundIDs: []string{fipB},
		},
		{
			name: "multiple interfaces exclude planned A and retain user B",
			vm: &provision.VM{
				ID:           vmID,
				Name:         "web",
				InterfaceIDs: []string{ifA, ifB},
				InterfaceFloatingIPs: []provision.IfaceFloatingIP{
					{ID: fipA, IPAddress: "203.0.113.10"},
					{ID: fipB, IPAddress: "203.0.113.20"},
				},
			},
			fips: []*provision.FloatingIP{
				{ID: fipA, Name: "fip-web-1", IPAddress: "203.0.113.10", Interface: json.RawMessage(`{"id":"` + ifA + `"}`)},
				{ID: fipB, Name: "user-extra", IPAddress: "203.0.113.20", Interface: json.RawMessage(`"` + ifB + `"`)},
			},
			opts:         RetainedFloatingIPOptions{ReleaseIDs: []string{fipA}, ReleaseIPs: []string{"203.0.113.10"}},
			wantRetained: true,
			wantBoundIDs: []string{fipB},
		},
		{
			name: "contradictory FIP bound to other VM on target interface is flagged as unconfirmed candidate",
			vm:   &provision.VM{ID: vmID, Name: "web", InterfaceIDs: []string{ifB}},
			fips: []*provision.FloatingIP{
				{ID: fipB, Name: "user-extra", IPAddress: "203.0.113.20", VM: json.RawMessage(`{"id":"` + otherVM + `"}`), Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
			},
			wantRetained: true,
			wantCandIDs:  []string{fipB},
			wantUnknown:  true,
		},
		{
			name: "unknown non-empty vm shape fails closed as candidate",
			vm:   &provision.VM{ID: vmID, Name: "web"},
			fips: []*provision.FloatingIP{
				{ID: fipB, Name: "opaque", IPAddress: "203.0.113.20", VM: json.RawMessage(`{"name":"web"}`)},
			},
			wantRetained: true,
			wantCandIDs:  []string{fipB},
			wantUnknown:  true,
		},
		{
			name: "only planned A with IPv4-mapped IPv6 on VM card leaves no remainder",
			vm:   &provision.VM{ID: vmID, Name: "web", FloatingIP: "::ffff:203.0.113.10"},
			fips: []*provision.FloatingIP{
				{ID: fipA, Name: "fip-web-1", IPAddress: "203.0.113.10", VM: json.RawMessage(`"` + vmID + `"`)},
			},
			opts:         RetainedFloatingIPOptions{ReleaseIDs: []string{fipA}, ReleaseIPs: []string{"203.0.113.10"}},
			wantRetained: false,
		},
		{
			name: "recorded primary B in ReleaseIDs does not hide conflicting UUID A on same IP",
			vm: &provision.VM{
				ID:           vmID,
				Name:         "web",
				FloatingIP:   "203.0.113.20",
				InterfaceIDs: []string{ifB},
				InterfaceFloatingIPs: []provision.IfaceFloatingIP{
					{ID: fipB, IPAddress: "203.0.113.20"},
				},
			},
			fips: []*provision.FloatingIP{
				{ID: fipB, Name: "bound-b", IPAddress: "203.0.113.20", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`), Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
				{ID: fipA, Name: "conflict-a", IPAddress: "203.0.113.20", State: "in_use", VM: json.RawMessage(`{"id":"` + otherVM + `"}`)},
			},
			opts:         RetainedFloatingIPOptions{ReleaseIDs: []string{fipB}, ReleaseIPs: []string{"203.0.113.20"}},
			wantRetained: true,
			wantCandIDs:  []string{fipA},
			wantUnknown:  true,
		},
		{
			name: "second interface reporting UUID A while FIP list binds A to other VM keeps A strictly unconfirmed",
			vm: &provision.VM{
				ID:           vmID,
				Name:         "web",
				InterfaceIDs: []string{ifB, ifA},
				InterfaceFloatingIPs: []provision.IfaceFloatingIP{
					{ID: fipB, IPAddress: "203.0.113.20"},
					{ID: fipA, IPAddress: "203.0.113.10"},
				},
			},
			fips: []*provision.FloatingIP{
				{ID: fipB, Name: "bound-b", IPAddress: "203.0.113.20", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`), Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
				{ID: fipA, Name: "conflict-a", IPAddress: "203.0.113.10", State: "in_use", VM: json.RawMessage(`{"id":"` + otherVM + `"}`)},
			},
			ifaces: []*provision.Interface{
				{ID: ifB, VM: &provision.InterfaceVM{ID: vmID}, FloatingIP: &provision.IfaceFloatingIP{ID: fipB, IPAddress: "203.0.113.20"}},
				{ID: ifA, VM: &provision.InterfaceVM{ID: vmID}, FloatingIP: &provision.IfaceFloatingIP{ID: fipA, IPAddress: "203.0.113.10"}},
			},
			wantRetained: true,
			wantBoundIDs: []string{fipB},
			wantCandIDs:  []string{fipA},
			wantUnknown:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := &mockCloudAPI{
				listInterfacesFn: func(context.Context, string) ([]*provision.Interface, error) {
					return tc.ifaces, nil
				},
			}
			got := FindRetainedFloatingIPWithOptions(context.Background(), cloud, "proj-1", tc.vm, func() ([]*provision.FloatingIP, error) {
				return tc.fips, nil
			}, tc.opts)
			if got.Retained != tc.wantRetained || got.Unknown != tc.wantUnknown {
				t.Fatalf("got Retained=%v Unknown=%v (bound=%+v cand=%+v err=%v), want Retained=%v Unknown=%v",
					got.Retained, got.Unknown, got.AllBounds(), got.AllCandidates(), got.Err, tc.wantRetained, tc.wantUnknown)
			}
			var gotBounds []string
			for _, b := range got.AllBounds() {
				gotBounds = append(gotBounds, b.ID)
			}
			var gotCands []string
			for _, c := range got.AllCandidates() {
				gotCands = append(gotCands, c.ID)
			}
			if !slices.Equal(gotBounds, tc.wantBoundIDs) {
				t.Errorf("bound IDs = %v, want %v", gotBounds, tc.wantBoundIDs)
			}
			if !slices.Equal(gotCands, tc.wantCandIDs) {
				t.Errorf("candidate IDs = %v, want %v", gotCands, tc.wantCandIDs)
			}
		})
	}
}

// Engine.Destroy regression matrix for primary FIP A alongside additional user
// FIP B, multi-interface attachments, lost-answer retry, and verification errors.
func TestEngineDestroy_AllRetainedFloatingIPScenarios(t *testing.T) {
	const (
		projID = "11111111-1111-4111-8111-111111111111"
		vmID   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa101"
		ifA    = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbb101"
		ifB    = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbb102"
		fipA   = "cccccccc-cccc-4ccc-8ccc-ccccccccc101"
		fipB   = "cccccccc-cccc-4ccc-8ccc-ccccccccc102"
		ipA    = "203.0.113.10"
		ipB    = "203.0.113.20"
	)

	newFixture := func(t *testing.T, vm *provision.VM, fips []*provision.FloatingIP, fipListErr error, ifaces []*provision.Interface, ifaceErr error) (*Engine, *mockCloudAPI, *bytes.Buffer) {
		t.Helper()
		vmDeleted := false
		fipADeleted := false
		cloud := &mockCloudAPI{
			getVMFn: func(context.Context, string) (*provision.VM, error) {
				if vmDeleted {
					return nil, clerrors.New(clerrors.CodeVMNotFound, "gone", "")
				}
				return vm, nil
			},
			deleteVMFn: func(context.Context, string) error {
				vmDeleted = true
				return nil
			},
			listFloatingIPsFn: func(context.Context, string) ([]*provision.FloatingIP, error) {
				if fipListErr != nil {
					return nil, fipListErr
				}
				return fips, nil
			},
			listInterfacesFn: func(context.Context, string) ([]*provision.Interface, error) {
				if ifaceErr != nil {
					return nil, ifaceErr
				}
				return ifaces, nil
			},
			deleteFloatingIPFn: func(_ context.Context, id, _ string) error {
				if id == fipA {
					fipADeleted = true
				}
				return nil
			},
			getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
				if id == fipA && fipADeleted {
					return nil, clerrors.New(clerrors.CodeNotFound, "gone", "")
				}
				return &provision.FloatingIP{ID: id, IPAddress: ipA}, nil
			},
		}
		eng, dir := newTestEngine(t, cloud, newMockDeployer())
		eng.Config.ProjectID = projID
		var out bytes.Buffer
		eng.Printer = output.NewWithWriter(&out, output.ModeJSON, false)
		sf := &state.File{Version: 1}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID:              vmID,
			VMID:            vmID,
			VMName:          "app-vm",
			ProjectID:       projID,
			VMIP:            ipA,
			FloatingIPID:    fipA,
			FloatingIPOwned: true,
			Status:          "running",
			CreatedAt:       time.Now(),
			UpdatedAt:       time.Now(),
		})
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		return eng, cloud, &out
	}

	cases := []struct {
		name               string
		vm                 *provision.VM
		fips               []*provision.FloatingIP
		fipListErr         error
		ifaces             []*provision.Interface
		ifaceErr           error
		prior              PriorRetainedFIP
		wantStatus         string
		wantCleanupPending bool
		wantRetained       bool
		wantPreviewHas     []string
		wantResultHas      []string
	}{
		{
			name: "1_only_A_confirmed_releases_A_cleanly",
			vm:   &provision.VM{ID: vmID, Name: "app-vm", Status: "active", FloatingIP: ipA, InterfaceIDs: []string{ifA}},
			fips: []*provision.FloatingIP{
				{ID: fipA, Name: "fip-app-vm-1", IPAddress: ipA, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			},
			wantStatus:         "destroyed",
			wantCleanupPending: false,
			wantRetained:       false,
			wantPreviewHas:     []string{fipA},
		},
		{
			name: "2_A_and_user_B_releases_only_A_and_marks_cleanup_pending",
			vm:   &provision.VM{ID: vmID, Name: "app-vm", Status: "active", FloatingIP: ipA, InterfaceIDs: []string{ifA}},
			fips: []*provision.FloatingIP{
				{ID: fipA, Name: "fip-app-vm-1", IPAddress: ipA, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
				{ID: fipB, Name: "user-reserved-b", IPAddress: ipB, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			},
			wantStatus:         "partial",
			wantCleanupPending: true,
			wantRetained:       true,
			wantPreviewHas:     []string{fipA, fipB, ipB},
			wantResultHas:      []string{fipB, ipB},
		},
		{
			name: "3_A_and_B_on_different_interfaces_B_shown_in_preview_and_result",
			vm: &provision.VM{
				ID:           vmID,
				Name:         "app-vm",
				Status:       "active",
				InterfaceIDs: []string{ifA, ifB},
				InterfaceFloatingIPs: []provision.IfaceFloatingIP{
					{ID: fipA, IPAddress: ipA},
					{ID: fipB, IPAddress: ipB},
				},
			},
			fips: []*provision.FloatingIP{
				{ID: fipA, Name: "fip-app-vm-1", IPAddress: ipA, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifA + `"}`)},
				{ID: fipB, Name: "user-iface-b", IPAddress: ipB, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
			},
			wantStatus:         "partial",
			wantCleanupPending: true,
			wantRetained:       true,
			wantPreviewHas:     []string{fipA, fipB, ipB},
			wantResultHas:      []string{fipB, ipB},
		},
		{
			name: "4_retry_after_lost_answer_preserves_B_even_when_A_released",
			vm:   &provision.VM{ID: vmID, Name: "app-vm", Status: "active", FloatingIP: ipA},
			fips: []*provision.FloatingIP{
				{ID: fipA, Name: "fip-app-vm-1", IPAddress: ipA, State: "available"},
				{ID: fipB, Name: "user-iface-b", IPAddress: ipB, State: "available"},
			},
			prior:              PriorRetainedFIP{Retained: true, IDs: []string{fipB}},
			wantStatus:         "partial",
			wantCleanupPending: true,
			wantRetained:       true,
			wantPreviewHas:     []string{fipA, fipB},
			wantResultHas:      []string{fipB},
		},
		{
			name: "5_A_released_but_B_unverifiable_keeps_cleanup_pending",
			vm:   &provision.VM{ID: vmID, Name: "app-vm", Status: "active", FloatingIP: ipA},
			fips: []*provision.FloatingIP{
				{ID: fipA, Name: "fip-app-vm-1", IPAddress: ipA, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
				{ID: fipB, Name: "user-iface-b", IPAddress: ipB, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
			},
			ifaceErr:           errors.New("interfaces endpoint timeout"),
			wantStatus:         "partial",
			wantCleanupPending: true,
			wantRetained:       true,
			wantPreviewHas:     []string{fipA, fipB},
			wantResultHas:      []string{fipB},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, cloud, out := newFixture(t, tc.vm, tc.fips, tc.fipListErr, tc.ifaces, tc.ifaceErr)
			var capturedPreview string
			var beforeDelete PriorRetainedFIP
			var res DestroyResult
			err := eng.Destroy(context.Background(), DestroyOptions{
				Force:  true,
				Result: &res,
				Gate: func(_ context.Context, p confirm.Preview) (bool, error) {
					capturedPreview = strings.Join(p.Lines, "\n")
					return true, nil
				},
				HasPriorRetainedFIP: func(string, string, string) PriorRetainedFIP {
					return tc.prior
				},
				BeforeDeleteVM: func(_ context.Context, retained PriorRetainedFIP) error {
					beforeDelete = retained
					return nil
				},
			})
			if err != nil {
				t.Fatalf("Destroy: %v", err)
			}
			for _, want := range tc.wantPreviewHas {
				if !strings.Contains(capturedPreview, want) {
					t.Errorf("preview lines missing %q:\n%s", want, capturedPreview)
				}
			}
			if !slices.Equal(cloud.deletedFIPs, []string{fipA}) {
				t.Errorf("deletedFIPs = %v, want [%s] only", cloud.deletedFIPs, fipA)
			}
			if res.Status != tc.wantStatus || res.CleanupPending != tc.wantCleanupPending || res.FloatingIPRetained != tc.wantRetained {
				t.Errorf("DestroyResult = {Status:%q CleanupPending:%v Retained:%v}, want {%q %v %v}",
					res.Status, res.CleanupPending, res.FloatingIPRetained, tc.wantStatus, tc.wantCleanupPending, tc.wantRetained)
			}
			if beforeDelete.Retained != tc.wantRetained {
				t.Errorf("BeforeDeleteVM retained = %+v, want Retained=%v", beforeDelete, tc.wantRetained)
			}
			var gotJSON map[string]any
			if err := json.Unmarshal(out.Bytes(), &gotJSON); err != nil {
				t.Fatalf("invalid JSON output: %v\n%s", err, out.String())
			}
			if gotJSON["status"] != tc.wantStatus || gotJSON["cleanup_pending"] != tc.wantCleanupPending {
				t.Errorf("JSON status=%v cleanup_pending=%v, want %q / %v\n%s",
					gotJSON["status"], gotJSON["cleanup_pending"], tc.wantStatus, tc.wantCleanupPending, out.String())
			}
			fipText, _ := gotJSON["floating_ip"].(string)
			for _, want := range tc.wantResultHas {
				if !strings.Contains(fipText, want) {
					t.Errorf("JSON floating_ip = %q, want %q", fipText, want)
				}
			}
		})
	}
}

// Legacy deployment record with external VMIP A and empty FloatingIPID plus a
// retained user-owned floating IP B: preview (--dry-run, DestroyPreview, and
// interactive Gate) must list A with Action="release" and B with Action="keep",
// matching the actual DELETE calls performed by Destroy.
func TestEngineDestroy_LegacyPrimaryIPAndRetainedB_PreviewMatchesExecution(t *testing.T) {
	const (
		projID = "00000000-0000-4000-8000-0000000000a1"
		vmID   = "00000019-1111-4111-8111-000000000091"
		ifA    = "00000031-1111-4111-8111-000000000091"
		ifB    = "00000032-1111-4111-8111-000000000091"
		fipA   = "00000021-1111-4111-8111-000000000091"
		fipB   = "00000022-1111-4111-8111-000000000091"
		ipA    = "203.0.113.91"
		ipB    = "203.0.113.92"
	)

	makeEngine := func(t *testing.T) (*Engine, *mockCloudAPI) {
		t.Helper()
		vmDeleted := false
		fipADeleted := false
		vm := &provision.VM{
			ID:           vmID,
			Name:         "legacy-vm",
			Status:       "active",
			FloatingIP:   ipA,
			InterfaceIDs: []string{ifA, ifB},
			InterfaceFloatingIPs: []provision.IfaceFloatingIP{
				{ID: fipA, IPAddress: ipA},
				{ID: fipB, IPAddress: ipB},
			},
		}
		fips := []*provision.FloatingIP{
			{ID: fipA, Name: provision.DefaultBootFIPName("legacy-vm"), IPAddress: ipA, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			{ID: fipB, Name: "user-extra-b", IPAddress: ipB, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
		}
		ifaces := []*provision.Interface{
			{ID: ifA, VM: &provision.InterfaceVM{ID: vmID}},
			{ID: ifB, VM: &provision.InterfaceVM{ID: vmID}},
		}
		cloud := &mockCloudAPI{
			getVMFn: func(context.Context, string) (*provision.VM, error) {
				if vmDeleted {
					return nil, clerrors.New(clerrors.CodeVMNotFound, "gone", "")
				}
				return vm, nil
			},
			deleteVMFn: func(context.Context, string) error {
				vmDeleted = true
				return nil
			},
			listFloatingIPsFn: func(context.Context, string) ([]*provision.FloatingIP, error) {
				return fips, nil
			},
			listInterfacesFn: func(context.Context, string) ([]*provision.Interface, error) {
				return ifaces, nil
			},
			deleteFloatingIPFn: func(_ context.Context, id, _ string) error {
				if id == fipA {
					fipADeleted = true
				}
				return nil
			},
			getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
				if id == fipA && fipADeleted {
					return nil, clerrors.New(clerrors.CodeNotFound, "gone", "")
				}
				return &provision.FloatingIP{ID: id, IPAddress: ipA}, nil
			},
		}
		eng, dir := newTestEngine(t, cloud, newMockDeployer())
		eng.Config.ProjectID = projID
		var out bytes.Buffer
		eng.Printer = output.NewWithWriter(&out, output.ModeJSON, false)
		sf := &state.File{
			Version: 1,
			Deployments: []state.DeploymentRecord{{
				ID:        "dep-legacy",
				ProjectID: projID,
				VMID:      vmID,
				VMName:    "legacy-vm",
				VMIP:      ipA,
				// FloatingIPID intentionally omitted (legacy state record).
				Status:    "running",
				CreatedAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
			}},
		}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		return eng, cloud
	}

	assertPreviewHasAAndB := func(t *testing.T, label string, p confirm.Preview) {
		t.Helper()
		details, _ := p.Details.(map[string]any)
		rawRes, _ := details["resources"].([]destroyResource)
		hasReleaseA := false
		hasKeepB := false
		for _, r := range rawRes {
			if r.Type == "floating_ip" && r.Action == "release" && r.ID == fipA {
				hasReleaseA = true
			}
			if r.Type == "floating_ip" && r.Action == "keep" && r.ID == fipB {
				hasKeepB = true
			}
		}
		if !hasReleaseA || !hasKeepB {
			t.Errorf("%s: preview resources = %+v, want release(%s) and keep(%s)", label, rawRes, fipA, fipB)
		}
		joined := strings.Join(p.Lines, "\n")
		if !strings.Contains(joined, fipA) || !strings.Contains(joined, fipB) {
			t.Errorf("%s: preview lines missing %s or %s:\n%s", label, fipA, fipB, joined)
		}
	}

	// 1. DestroyPreview (used by MCP/pre-gate inspection).
	eng1, _ := makeEngine(t)
	prev, ok, err := eng1.DestroyPreview(context.Background())
	if err != nil || !ok {
		t.Fatalf("DestroyPreview: ok=%v err=%v", ok, err)
	}
	assertPreviewHasAAndB(t, "DestroyPreview", prev)

	// 2. --dry-run path.
	eng2, cloud2 := makeEngine(t)
	var dryPrev confirm.Preview
	err = eng2.Destroy(context.Background(), DestroyOptions{
		DryRun: true,
		Gate: func(_ context.Context, p confirm.Preview) (bool, error) {
			dryPrev = p
			return false, nil
		},
	})
	if err != nil {
		t.Fatalf("Destroy --dry-run: %v", err)
	}
	assertPreviewHasAAndB(t, "DryRun", dryPrev)
	if len(cloud2.deletedFIPs) != 0 {
		t.Fatalf("DryRun sent FIP DELETEs: %v", cloud2.deletedFIPs)
	}

	// 3. Interactive Gate + actual execution.
	eng3, cloud3 := makeEngine(t)
	var gatePrev confirm.Preview
	var res DestroyResult
	err = eng3.Destroy(context.Background(), DestroyOptions{
		Result: &res,
		Gate: func(_ context.Context, p confirm.Preview) (bool, error) {
			gatePrev = p
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("Destroy execute: %v", err)
	}
	assertPreviewHasAAndB(t, "Gate", gatePrev)
	if !slices.Equal(cloud3.deletedFIPs, []string{fipA}) {
		t.Fatalf("deletedFIPs = %v, want [%s] only", cloud3.deletedFIPs, fipA)
	}
	if !slices.Equal(res.ReleasedFloatingIPIDs, []string{fipA}) || !slices.Equal(res.RetainedFloatingIPIDs, []string{fipB}) {
		t.Fatalf("DestroyResult released=%v retained=%v, want [%s] / [%s]", res.ReleasedFloatingIPIDs, res.RetainedFloatingIPIDs, fipA, fipB)
	}
}

// Retire compacts stateFile.Deployments in place. ReleasedFloatingIPIDs must
// record the active deployment's confirmed FloatingIPID (A), never a neighbor
// record's FloatingIPID (C) or an empty string after slice compaction.
func TestEngineDestroy_MultipleStateRecords_ReleasedIDUnaffectedByRetireSliceShift(t *testing.T) {
	const (
		projID = "00000000-0000-4000-8000-0000000000a1"
		vmA    = "00000019-1111-4111-8111-000000000095"
		vmC    = "00000019-1111-4111-8111-000000000096"
		fipA   = "00000021-1111-4111-8111-000000000095"
		fipC   = "00000022-1111-4111-8111-000000000096"
		ipA    = "203.0.113.95"
		ipC    = "203.0.113.96"
	)

	activeRec := state.DeploymentRecord{
		ID: "dep-active", ProjectID: projID, VMID: vmA, VMName: "app-a",
		VMIP: ipA, FloatingIPID: fipA, FloatingIPOwned: true, Status: "running",
		CreatedAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
	}
	destroyedWithC := state.DeploymentRecord{
		ID: "dep-other-c", ProjectID: projID, VMID: vmC, VMName: "app-c",
		VMIP: ipC, FloatingIPID: fipC, Status: "destroyed",
		CreatedAt: time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC),
	}
	destroyedEmpty := state.DeploymentRecord{
		ID: "dep-other-empty", ProjectID: projID, VMID: vmC, VMName: "app-empty",
		Status: "destroyed", CreatedAt: time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC),
	}

	orders := []struct {
		name    string
		records []state.DeploymentRecord
	}{
		{name: "active_before_destroyed_with_C", records: []state.DeploymentRecord{activeRec, destroyedWithC}},
		{name: "active_before_destroyed_empty", records: []state.DeploymentRecord{activeRec, destroyedEmpty}},
		{name: "destroyed_with_C_before_active", records: []state.DeploymentRecord{destroyedWithC, activeRec}},
	}

	for _, tc := range orders {
		t.Run(tc.name, func(t *testing.T) {
			vmDeleted := false
			fipADeleted := false
			cloud := &mockCloudAPI{
				getVMFn: func(context.Context, string) (*provision.VM, error) {
					if vmDeleted {
						return nil, clerrors.New(clerrors.CodeVMNotFound, "gone", "")
					}
					return &provision.VM{ID: vmA, Name: "app-a", Status: "active", FloatingIP: ipA}, nil
				},
				deleteVMFn: func(context.Context, string) error {
					vmDeleted = true
					return nil
				},
				listFloatingIPsFn: func(context.Context, string) ([]*provision.FloatingIP, error) {
					return []*provision.FloatingIP{{ID: fipA, Name: "fip-app-a-1", IPAddress: ipA, State: "in_use", VM: json.RawMessage(`{"id":"` + vmA + `"}`)}}, nil
				},
				deleteFloatingIPFn: func(_ context.Context, id, _ string) error {
					if id == fipA {
						fipADeleted = true
					}
					return nil
				},
				getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
					if id == fipA && fipADeleted {
						return nil, clerrors.New(clerrors.CodeNotFound, "gone", "")
					}
					return &provision.FloatingIP{ID: id, IPAddress: ipA}, nil
				},
			}
			eng, dir := newTestEngine(t, cloud, newMockDeployer())
			eng.Config.ProjectID = projID
			var out bytes.Buffer
			eng.Printer = output.NewWithWriter(&out, output.ModeJSON, false)
			sf := &state.File{Version: 1, Deployments: slices.Clone(tc.records)}
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			var res DestroyResult
			err := eng.Destroy(context.Background(), DestroyOptions{
				Force:  true,
				Result: &res,
				HasPriorRetainedFIP: func(string, string, string) PriorRetainedFIP {
					// Prior retained C must NOT be mistakenly excluded as released!
					return PriorRetainedFIP{Retained: true, IDs: []string{fipC}}
				},
			})
			if err != nil {
				t.Fatalf("Destroy: %v", err)
			}
			if !slices.Equal(res.ReleasedFloatingIPIDs, []string{fipA}) {
				t.Fatalf("ReleasedFloatingIPIDs = %v, want [%s] (never %s)", res.ReleasedFloatingIPIDs, fipA, fipC)
			}
			if !res.FloatingIPRetained || !slices.Equal(res.RetainedFloatingIPIDs, []string{fipC}) {
				t.Fatalf("prior retained %s must stay unresolved: Retained=%v IDs=%v", fipC, res.FloatingIPRetained, res.RetainedFloatingIPIDs)
			}
		})
	}
}

// Verify FindRetainedFloatingIPWithOptions discovers an extra FIP visible only
// through ListInterfaces even when live FIP list is empty after excluding A,
// fails closed on ListInterfaces error or incomplete FIP list, and stays clean
// for an ordinary private VM.
func TestFindRetainedFloatingIP_InterfaceOnlyAndFailClosed(t *testing.T) {
	const (
		projID = "00000000-0000-4000-8000-0000000000a1"
		vmID   = "00000019-1111-4111-8111-000000000098"
		ifA    = "00000031-1111-4111-8111-000000000098"
		ifB    = "00000032-1111-4111-8111-000000000098"
		fipA   = "00000021-1111-4111-8111-000000000098"
		fipB   = "00000022-1111-4111-8111-000000000098"
		ipA    = "203.0.113.98"
		ipB    = "203.0.113.99"
	)

	t.Run("A excluded leaves empty live list but B appears via ListInterfaces", func(t *testing.T) {
		cloud := &mockCloudAPI{
			listInterfacesFn: func(context.Context, string) ([]*provision.Interface, error) {
				return []*provision.Interface{
					{ID: ifA, VM: &provision.InterfaceVM{ID: vmID}},
					{ID: ifB, VM: &provision.InterfaceVM{ID: vmID}, FloatingIP: &provision.IfaceFloatingIP{ID: fipB, Name: "iface-only-b", IPAddress: ipB, State: "in_use"}},
				}, nil
			},
		}
		target := &provision.VM{ID: vmID, Name: "vm-iface", FloatingIP: ipA, InterfaceIDs: []string{ifA}}
		res := FindRetainedFloatingIPWithOptions(context.Background(), cloud, projID, target, func() ([]*provision.FloatingIP, error) {
			return []*provision.FloatingIP{{ID: fipA, Name: "fip-vm-iface", IPAddress: ipA, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)}}, nil
		}, RetainedFloatingIPOptions{ReleaseIDs: []string{fipA}, ReleaseIPs: []string{ipA}})
		if !res.Retained || len(res.AllBounds()) != 1 || res.AllBounds()[0].ID != fipB {
			t.Fatalf("expected interface-only B (%s) detected, got %+v", fipB, res)
		}
	})

	t.Run("ListInterfaces error fails closed even when live FIP list is empty", func(t *testing.T) {
		cloud := &mockCloudAPI{
			listInterfacesFn: func(context.Context, string) ([]*provision.Interface, error) {
				return nil, errors.New("interfaces 503")
			},
		}
		target := &provision.VM{ID: vmID, Name: "vm-iface", FloatingIP: ipA}
		res := FindRetainedFloatingIPWithOptions(context.Background(), cloud, projID, target, func() ([]*provision.FloatingIP, error) {
			return []*provision.FloatingIP{{ID: fipA, Name: "fip-vm-iface", IPAddress: ipA, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)}}, nil
		}, RetainedFloatingIPOptions{ReleaseIDs: []string{fipA}, ReleaseIPs: []string{ipA}})
		if !res.Retained || !res.Unknown || res.Err == nil {
			t.Fatalf("expected fail-closed Retained=true Unknown=true Err!=nil on ListInterfaces error, got %+v", res)
		}
	})

	t.Run("ordinary private VM with complete empty lists is clean", func(t *testing.T) {
		cloud := &mockCloudAPI{
			listInterfacesFn: func(context.Context, string) ([]*provision.Interface, error) {
				return []*provision.Interface{{ID: ifA, VM: &provision.InterfaceVM{ID: vmID}}}, nil
			},
		}
		target := &provision.VM{ID: vmID, Name: "priv-vm", InterfaceIDs: []string{ifA}}
		res := FindRetainedFloatingIPWithOptions(context.Background(), cloud, projID, target, func() ([]*provision.FloatingIP, error) {
			return nil, nil
		}, RetainedFloatingIPOptions{})
		if res.Retained || res.Unknown || res.Err != nil {
			t.Fatalf("expected clean result for private VM, got %+v", res)
		}
	})
}

// True two-attempt Scenario 4 on Engine.Destroy: attempt 1 deletes VM and
// releases A, losing the final response while B remains; attempt 2 sees VM and
// A already gone, preserves B from durable prior evidence, sends 0 DELETEs of
// B, and reports partial / cleanup_pending=true.
func TestEngineDestroy_TwoAttemptRealCutAfterAReleasedPreservesB(t *testing.T) {
	const (
		projID = "00000000-0000-4000-8000-0000000000a1"
		vmID   = "00000019-1111-4111-8111-000000000099"
		ifA    = "00000031-1111-4111-8111-000000000099"
		ifB    = "00000032-1111-4111-8111-000000000099"
		fipA   = "00000021-1111-4111-8111-000000000099"
		fipB   = "00000022-1111-4111-8111-000000000099"
		ipA    = "203.0.113.101"
		ipB    = "203.0.113.102"
	)

	vmDeleted := false
	fipADeleted := false
	cutAfterDeleteA := true
	fips := []*provision.FloatingIP{
		{ID: fipA, Name: "fip-app-cut-1", IPAddress: ipA, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
		{ID: fipB, Name: "user-b", IPAddress: ipB, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
	}
	cloud := &mockCloudAPI{
		getVMFn: func(context.Context, string) (*provision.VM, error) {
			if vmDeleted {
				return nil, clerrors.New(clerrors.CodeVMNotFound, "gone", "")
			}
			return &provision.VM{
				ID: vmID, Name: "app-cut", Status: "active", FloatingIP: ipA,
				InterfaceIDs:         []string{ifA, ifB},
				InterfaceFloatingIPs: []provision.IfaceFloatingIP{{ID: fipA, IPAddress: ipA}, {ID: fipB, IPAddress: ipB}},
			}, nil
		},
		deleteVMFn: func(context.Context, string) error {
			vmDeleted = true
			return nil
		},
		listFloatingIPsFn: func(context.Context, string) ([]*provision.FloatingIP, error) {
			return fips, nil
		},
		listInterfacesFn: func(context.Context, string) ([]*provision.Interface, error) {
			if vmDeleted {
				return nil, nil
			}
			return []*provision.Interface{
				{ID: ifA, VM: &provision.InterfaceVM{ID: vmID}},
				{ID: ifB, VM: &provision.InterfaceVM{ID: vmID}},
			}, nil
		},
		deleteFloatingIPFn: func(_ context.Context, id, _ string) error {
			if id == fipA {
				fipADeleted = true
			}
			return nil
		},
		getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
			if id == fipA && fipADeleted && cutAfterDeleteA {
				return nil, clerrors.New(clerrors.CodeAPIUnreachable, "connection reset after DELETE A", "")
			}
			if id == fipA && fipADeleted {
				return nil, clerrors.New(clerrors.CodeNotFound, "gone", "")
			}
			if id == fipA {
				return &provision.FloatingIP{ID: id, IPAddress: ipA, State: "available"}, nil
			}
			return &provision.FloatingIP{ID: id, IPAddress: ipB, State: "available"}, nil
		},
	}

	eng1, dir := newTestEngine(t, cloud, newMockDeployer())
	eng1.Config.ProjectID = projID
	var out1 bytes.Buffer
	eng1.Printer = output.NewWithWriter(&out1, output.ModeJSON, false)
	sf := &state.File{
		Version: 1,
		Deployments: []state.DeploymentRecord{{
			ID: "dep-1", ProjectID: projID, VMID: vmID, VMName: "app-cut",
			VMIP: ipA, FloatingIPID: fipA, FloatingIPOwned: true, Status: "running",
			CreatedAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
		}},
	}
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	var persistedPrior PriorRetainedFIP
	var res1 DestroyResult
	if err := eng1.Destroy(context.Background(), DestroyOptions{
		Force:  true,
		Result: &res1,
		BeforeDeleteVM: func(_ context.Context, retained PriorRetainedFIP) error {
			persistedPrior = retained
			return nil
		},
	}); err != nil {
		t.Fatalf("attempt 1: %v", err)
	}
	if !persistedPrior.Retained || !slices.Equal(persistedPrior.IDs, []string{fipB}) {
		t.Fatalf("attempt 1 must persist retained B (%s) before VM DELETE, got %+v", fipB, persistedPrior)
	}
	if !slices.Equal(cloud.deletedFIPs, []string{fipA}) {
		t.Fatalf("attempt 1 deletedFIPs = %v, want [%s]", cloud.deletedFIPs, fipA)
	}
	if res1.Status != "partial" || !res1.CleanupPending {
		t.Fatalf("attempt 1 must leave partial/cleanup_pending=true, got %+v", res1)
	}

	// Between attempts: A is now confirmed gone (404), B remains detached in project.
	cutAfterDeleteA = false
	fips = []*provision.FloatingIP{
		{ID: fipB, Name: "user-b", IPAddress: ipB, State: "available"},
	}

	var out2 bytes.Buffer
	eng2 := *eng1
	eng2.Printer = output.NewWithWriter(&out2, output.ModeJSON, false)
	var res2 DestroyResult
	if err := eng2.Destroy(context.Background(), DestroyOptions{
		Force:  true,
		Result: &res2,
		HasPriorRetainedFIP: func(string, string, string) PriorRetainedFIP {
			return persistedPrior
		},
	}); err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	if res2.Status != "partial" || !res2.CleanupPending || !res2.FloatingIPRetained || !slices.Equal(res2.RetainedFloatingIPIDs, []string{fipB}) {
		t.Fatalf("attempt 2 must preserve B (%s) with partial/cleanup_pending=true, got %+v", fipB, res2)
	}
	if !slices.Equal(cloud.deletedFIPs, []string{fipA}) {
		t.Fatalf("attempt 2 must send 0 extra FIP DELETEs (never B), got %v", cloud.deletedFIPs)
	}
}

func TestRetainedFloatingIPCheck_DeduplicatedAndPreviewPreserveBoundsCandidatesAndConflicts(t *testing.T) {
	const (
		projA = "11111111-1111-4111-8111-111111111111"
		vmID  = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa901"
		fipA  = "cccccccc-cccc-4ccc-8ccc-ccccccccc901"
		fipB  = "cccccccc-cccc-4ccc-8ccc-ccccccccc902"
		fipC  = "cccccccc-cccc-4ccc-8ccc-ccccccccc903"
		ipA   = "203.0.113.51"
		ipB   = "203.0.113.52"
	)

	// Distinct bound B and unconfirmed candidate A must both survive deduplication and preview rendering.
	check := RetainedFloatingIPCheck{
		Retained: true,
		Bounds: []*provision.FloatingIP{
			{ID: fipB, IPAddress: ipB},
			{IPAddress: ipB}, // IP-only duplicate should collapse into fipB.
		},
		Candidates: []*provision.FloatingIP{
			{ID: fipA, IPAddress: ipA},
			{IPAddress: ipB},           // IP-only duplicate of bound B should drop.
			{ID: fipC, IPAddress: ipB}, // Different non-empty UUID on same IP must stay as conflict.
		},
		Unknown: true,
	}
	bounds, cands := check.Deduplicated()
	if len(bounds) != 1 || bounds[0].ID != fipB || bounds[0].IPAddress != ipB {
		t.Fatalf("Deduplicated bounds = %+v, want single [%s %s]", bounds, fipB, ipB)
	}
	if len(cands) != 2 || cands[0].ID != fipA || cands[1].ID != fipC {
		t.Fatalf("Deduplicated candidates = %+v, want [%s, %s]", cands, fipA, fipC)
	}

	// Same IP with two different non-empty UUIDs inside bounds must also keep both entries.
	conflictBounds := DedupFloatingIPs([]*provision.FloatingIP{
		{ID: fipB, IPAddress: ipB},
		{ID: fipC, IPAddress: ipB},
	})
	if len(conflictBounds) != 2 || conflictBounds[0].ID != fipB || conflictBounds[1].ID != fipC {
		t.Fatalf("DedupFloatingIPs dropped conflicting UUID on same IP: %+v", conflictBounds)
	}

	// Same UUID appearing in both Bounds and Candidates must NOT be promoted to
	// Bounds: contradictory/unconfirmed status wins and keeps the UUID once in Candidates.
	contradicted := RetainedFloatingIPCheck{
		Retained: true,
		Bounds: []*provision.FloatingIP{
			{ID: fipB, IPAddress: ipB},
			{ID: fipA, IPAddress: ipA},
		},
		Candidates: []*provision.FloatingIP{
			{ID: fipA, IPAddress: ipA},
		},
		Unknown: true,
	}
	cb, cc := contradicted.Deduplicated()
	if len(cb) != 1 || cb[0].ID != fipB {
		t.Fatalf("Deduplicated must exclude contradicted %s from bounds, got %+v", fipA, cb)
	}
	if len(cc) != 1 || cc[0].ID != fipA {
		t.Fatalf("Deduplicated must keep contradicted %s once in candidates, got %+v", fipA, cc)
	}
	prior := contradicted.ToPrior()
	if !prior.Retained || !prior.Unknown || !slices.Equal(prior.IDs, []string{fipB}) {
		t.Fatalf("ToPrior must exclude contradicted %s from confirmed IDs and keep Unknown=true, got %+v", fipA, prior)
	}

	rec := &state.DeploymentRecord{
		ID:        "dep-preview-both",
		ProjectID: projA,
		VMID:      vmID,
		VMName:    "both-vm",
		VMIP:      ipA,
		Status:    "running",
	}
	pv := destroyPreviewWithRetained(rec, &state.File{}, nil, nil, nil, nil, projA, originRecord, time.Now(), nil, DestroyFIPPreviewDecision{}, check, PriorRetainedFIP{})
	joined := strings.Join(pv.Lines, "\n")
	for _, want := range []string{ipB, fipB, ipA, fipA, fipC} {
		if !strings.Contains(joined, want) {
			t.Errorf("preview lines missing %s:\n%s", want, joined)
		}
	}
}

func TestPriorUnknownClearedByList(t *testing.T) {
	const (
		vmID      = "00000019-1111-4111-8111-000000000901"
		otherVMID = "00000019-1111-4111-8111-000000000902"
		fipA      = "00000021-1111-4111-8111-000000000901"
		fipB      = "00000022-1111-4111-8111-000000000902"
		ifB       = "00000032-1111-4111-8111-000000000902"
	)

	cases := []struct {
		name        string
		fips        []*provision.FloatingIP
		listErr     error
		releasedIDs []string
		want        bool
	}{
		{
			name:        "list_error_never_clears",
			fips:        nil,
			listErr:     errors.New("http 400"),
			releasedIDs: []string{fipA},
			want:        false,
		},
		{
			name:        "only_released_fip_A_in_list_clears",
			fips:        []*provision.FloatingIP{{ID: strings.ToUpper(fipA), State: "available"}},
			releasedIDs: []string{fipA},
			want:        true,
		},
		{
			name:        "empty_list_clears",
			fips:        nil,
			releasedIDs: []string{fipA},
			want:        true,
		},
		{
			name: "other_vm_bound_fip_and_nat_gateway_clear",
			fips: []*provision.FloatingIP{
				{ID: fipA, State: "available"},
				{ID: fipB, State: "in_use", VM: json.RawMessage(`{"id":"` + otherVMID + `"}`)},
				{ID: "00000023-1111-4111-8111-000000000903", State: "in_use", NATGateway: json.RawMessage(`{"id":"nat-1"}`)},
			},
			releasedIDs: []string{fipA},
			want:        true,
		},
		{
			name: "unbound_fip_B_does_not_clear",
			fips: []*provision.FloatingIP{
				{ID: fipA, State: "available"},
				{ID: fipB, State: "available"},
			},
			releasedIDs: []string{fipA},
			want:        false,
		},
		{
			name: "interface_only_bound_fip_without_vm_does_not_clear",
			fips: []*provision.FloatingIP{
				{ID: fipA, State: "available"},
				{ID: fipB, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
			},
			releasedIDs: []string{fipA},
			want:        false,
		},
		{
			name: "available_state_with_other_vm_contradiction_does_not_clear",
			fips: []*provision.FloatingIP{
				{ID: fipA, State: "available"},
				{ID: fipB, State: "available", VM: json.RawMessage(`{"id":"` + otherVMID + `"}`)},
			},
			releasedIDs: []string{fipA},
			want:        false,
		},
		{
			name: "empty_or_detaching_state_with_other_vm_does_not_clear",
			fips: []*provision.FloatingIP{
				{ID: fipA, State: "available"},
				{ID: fipB, State: "detaching", VM: json.RawMessage(`{"id":"` + otherVMID + `"}`)},
			},
			releasedIDs: []string{fipA},
			want:        false,
		},
		{
			name: "missing_state_with_other_vm_does_not_clear",
			fips: []*provision.FloatingIP{
				{ID: fipA, State: "available"},
				{ID: fipB, State: "", VM: json.RawMessage(`{"id":"` + otherVMID + `"}`)},
			},
			releasedIDs: []string{fipA},
			want:        false,
		},
		{
			name: "malformed_nat_gateway_without_id_does_not_clear",
			fips: []*provision.FloatingIP{
				{ID: fipA, State: "available"},
				{ID: fipB, State: "in_use", NATGateway: json.RawMessage(`{"name":"snat-without-id"}`)},
			},
			releasedIDs: []string{fipA},
			want:        false,
		},
		{
			name: "nat_gateway_empty_id_does_not_clear",
			fips: []*provision.FloatingIP{
				{ID: fipA, State: "available"},
				{ID: fipB, State: "in_use", NATGateway: json.RawMessage(`{"id":"   "}`)},
			},
			releasedIDs: []string{fipA},
			want:        false,
		},
		{
			name: "nat_gateway_boolean_false_does_not_clear",
			fips: []*provision.FloatingIP{
				{ID: fipA, State: "available"},
				{ID: fipB, State: "available", NATGateway: json.RawMessage(`false`)},
			},
			releasedIDs: []string{fipA},
			want:        false,
		},
		{
			name: "nat_gateway_and_target_vm_conflict_does_not_clear",
			fips: []*provision.FloatingIP{
				{ID: fipA, State: "available"},
				{ID: fipB, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`), NATGateway: json.RawMessage(`{"id":"nat-1"}`)},
			},
			releasedIDs: []string{fipA},
			want:        false,
		},
		{
			name: "nat_gateway_and_interface_conflict_does_not_clear",
			fips: []*provision.FloatingIP{
				{ID: fipA, State: "available"},
				{ID: fipB, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifB + `"}`), NATGateway: json.RawMessage(`{"id":"nat-1"}`)},
			},
			releasedIDs: []string{fipA},
			want:        false,
		},
		{
			name: "other_vm_with_target_vm_interface_conflict_does_not_clear",
			fips: []*provision.FloatingIP{
				{ID: fipA, State: "available"},
				{ID: fipB, State: "in_use", VM: json.RawMessage(`{"id":"` + otherVMID + `"}`), Interface: json.RawMessage(`{"id":"` + vmID + `"}`)},
			},
			releasedIDs: []string{fipA},
			want:        false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := PriorUnknownClearedByList(vmID, tc.fips, tc.listErr, tc.releasedIDs...); got != tc.want {
				t.Fatalf("PriorUnknownClearedByList = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHasUnresolvedLegacyFloatingIP_PreservesExplicitPendingWithFloatingIPID(t *testing.T) {
	const (
		projID = "00000000-0000-4000-8000-000000000901"
		vmID   = "00000019-1111-4111-8111-000000000911"
		fipA   = "00000021-1111-4111-8111-000000000911"
	)
	eng := &Engine{Config: config.Config{ProjectID: projID}}
	rec := &state.DeploymentRecord{
		ID:                      "dep-legacy-with-fip",
		ProjectID:               projID,
		VMID:                    vmID,
		VMIP:                    "192.0.2.91",
		FloatingIPID:            fipA,
		LegacyFloatingIPPending: true,
		Status:                  "destroying",
	}
	if !eng.HasUnresolvedLegacyFloatingIP(rec) {
		t.Fatalf("HasUnresolvedLegacyFloatingIP must stay true when LegacyFloatingIPPending=true even with FloatingIPID=%s", fipA)
	}
	sf := &state.File{Deployments: []state.DeploymentRecord{*rec}}
	if !eng.StateHasUnresolvedDestroyAddressReceipts(sf, projID, strings.ToUpper(vmID)) {
		t.Fatalf("StateHasUnresolvedDestroyAddressReceipts must stay true for canonical VM ID when LegacyFloatingIPPending=true")
	}
	rec.LegacyFloatingIPPending = false
	sf.Deployments[0].LegacyFloatingIPPending = false
	if eng.HasUnresolvedLegacyFloatingIP(rec) {
		t.Fatalf("HasUnresolvedLegacyFloatingIP must be false when FloatingIPID is set and LegacyFloatingIPPending=false")
	}
	if eng.StateHasUnresolvedDestroyAddressReceipts(sf, projID, vmID) {
		t.Fatalf("StateHasUnresolvedDestroyAddressReceipts must be false once LegacyFloatingIPPending=false and no LostFloatingIP remains")
	}
}

func TestPriorRetainedFIP_UnresolvedExcludingAndClearUnknown_Matrix(t *testing.T) {
	const (
		fipALower = "00000021-abcd-4111-8111-000000000921"
		fipAUpper = "00000021-ABCD-4111-8111-000000000921"
		fipB      = "00000022-abcd-4111-8111-000000000922"
	)

	cases := []struct {
		name           string
		prior          PriorRetainedFIP
		releasedIDs    []string
		canClear       bool
		wantAfterExcl  PriorRetainedFIP
		wantAfterClear PriorRetainedFIP
		wantCleared    bool
	}{
		{
			name:           "B_plus_Unknown_release_A_safe_list_keeps_B_and_Unknown",
			prior:          PriorRetainedFIP{Retained: true, IDs: []string{fipB}, Unknown: true},
			releasedIDs:    []string{fipALower},
			canClear:       true,
			wantAfterExcl:  PriorRetainedFIP{Retained: true, IDs: []string{fipB}, Unknown: true},
			wantAfterClear: PriorRetainedFIP{Retained: true, IDs: []string{fipB}, Unknown: true},
			wantCleared:    false,
		},
		{
			name:           "A_plus_Unknown_release_A_safe_list_clears_all",
			prior:          PriorRetainedFIP{Retained: true, IDs: []string{fipAUpper}, Unknown: true},
			releasedIDs:    []string{fipALower},
			canClear:       true,
			wantAfterExcl:  PriorRetainedFIP{Retained: true, IDs: nil, Unknown: true},
			wantAfterClear: PriorRetainedFIP{},
			wantCleared:    true,
		},
		{
			name:           "A_and_B_plus_Unknown_release_A_safe_list_drops_A_keeps_B_and_Unknown",
			prior:          PriorRetainedFIP{Retained: true, IDs: []string{fipAUpper, fipB}, Unknown: true},
			releasedIDs:    []string{fipALower},
			canClear:       true,
			wantAfterExcl:  PriorRetainedFIP{Retained: true, IDs: []string{fipB}, Unknown: true},
			wantAfterClear: PriorRetainedFIP{Retained: true, IDs: []string{fipB}, Unknown: true},
			wantCleared:    false,
		},
		{
			name:           "A_plus_Unknown_release_A_unsafe_list_drops_A_keeps_Unknown",
			prior:          PriorRetainedFIP{Retained: true, IDs: []string{fipAUpper}, Unknown: true},
			releasedIDs:    []string{fipALower},
			canClear:       false,
			wantAfterExcl:  PriorRetainedFIP{Retained: true, IDs: nil, Unknown: true},
			wantAfterClear: PriorRetainedFIP{Retained: true, IDs: nil, Unknown: true},
			wantCleared:    false,
		},
		{
			name:           "B_without_Unknown_release_A_safe_list_keeps_known_B",
			prior:          PriorRetainedFIP{Retained: true, IDs: []string{fipB}, Unknown: false},
			releasedIDs:    []string{fipALower},
			canClear:       true,
			wantAfterExcl:  PriorRetainedFIP{Retained: true, IDs: []string{fipB}, Unknown: false},
			wantAfterClear: PriorRetainedFIP{Retained: true, IDs: []string{fipB}, Unknown: false},
			wantCleared:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			excl := tc.prior.UnresolvedExcluding(tc.releasedIDs...)
			if excl.Retained != tc.wantAfterExcl.Retained || excl.Unknown != tc.wantAfterExcl.Unknown || !slices.Equal(excl.IDs, tc.wantAfterExcl.IDs) {
				t.Fatalf("UnresolvedExcluding = %+v, want %+v", excl, tc.wantAfterExcl)
			}
			got, cleared := excl.ClearUnknown(tc.canClear)
			if cleared != tc.wantCleared || got.Retained != tc.wantAfterClear.Retained || got.Unknown != tc.wantAfterClear.Unknown || !slices.Equal(got.IDs, tc.wantAfterClear.IDs) {
				t.Fatalf("ClearUnknown(%v) = (%+v, %v), want (%+v, %v)", tc.canClear, got, cleared, tc.wantAfterClear, tc.wantCleared)
			}
		})
	}
}

func TestReconcileDestroyFloatingIPs_PreviewPriorMatrix(t *testing.T) {
	const (
		projID  = "00000000-0000-4000-8000-000000000931"
		vmID    = "00000019-1111-4111-8111-000000000931"
		otherVM = "00000019-1111-4111-8111-000000000932"
		fipA    = "00000021-abcd-4111-8111-000000000931"
		fipB    = "00000022-abcd-4111-8111-000000000932"
		fipFree = "00000023-abcd-4111-8111-000000000933"
	)

	safeFIPS := []*provision.FloatingIP{
		{ID: fipA, Name: "evo-preview-vm", IPAddress: "192.0.2.31", State: "available"},
		{ID: fipB, Name: "other-in-use", IPAddress: "192.0.2.32", State: "in_use", VM: json.RawMessage(`{"id":"` + otherVM + `"}`)},
	}
	unsafeFIPS := []*provision.FloatingIP{
		{ID: fipA, Name: "evo-preview-vm", IPAddress: "192.0.2.31", State: "available"},
		{ID: fipFree, Name: "free-unknown", IPAddress: "192.0.2.33", State: "available"},
	}

	cases := []struct {
		name           string
		prior          PriorRetainedFIP
		fips           []*provision.FloatingIP
		legacyPending  bool
		wantUnresolved PriorRetainedFIP
	}{
		{
			name:           "B_plus_Unknown_safe_list",
			prior:          PriorRetainedFIP{Retained: true, IDs: []string{fipB}, Unknown: true},
			fips:           safeFIPS,
			wantUnresolved: PriorRetainedFIP{Retained: true, IDs: []string{fipB}, Unknown: true},
		},
		{
			name:           "A_plus_Unknown_safe_list_clears_preview_unknown",
			prior:          PriorRetainedFIP{Retained: true, IDs: []string{strings.ToUpper(fipA)}, Unknown: true},
			fips:           safeFIPS,
			wantUnresolved: PriorRetainedFIP{},
		},
		{
			name:           "A_plus_Unknown_safe_list_with_unresolved_address_receipt_keeps_Unknown",
			prior:          PriorRetainedFIP{Retained: true, IDs: []string{fipA}, Unknown: true},
			fips:           safeFIPS,
			legacyPending:  true,
			wantUnresolved: PriorRetainedFIP{Retained: true, IDs: nil, Unknown: true},
		},
		{
			name:           "A_and_B_plus_Unknown_safe_list_drops_A_keeps_B_and_Unknown",
			prior:          PriorRetainedFIP{Retained: true, IDs: []string{fipA, fipB}, Unknown: true},
			fips:           safeFIPS,
			wantUnresolved: PriorRetainedFIP{Retained: true, IDs: []string{fipB}, Unknown: true},
		},
		{
			name:           "A_plus_Unknown_unsafe_list_drops_A_keeps_Unknown",
			prior:          PriorRetainedFIP{Retained: true, IDs: []string{fipA}, Unknown: true},
			fips:           unsafeFIPS,
			wantUnresolved: PriorRetainedFIP{Retained: true, IDs: nil, Unknown: true},
		},
		{
			name:           "B_without_Unknown_safe_list_keeps_B",
			prior:          PriorRetainedFIP{Retained: true, IDs: []string{fipB}, Unknown: false},
			fips:           safeFIPS,
			wantUnresolved: PriorRetainedFIP{Retained: true, IDs: []string{fipB}, Unknown: false},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := &mockCloudAPI{
				listFloatingIPsFn: func(context.Context, string) ([]*provision.FloatingIP, error) {
					return tc.fips, nil
				},
			}
			eng := &Engine{
				Config: config.Config{ProjectID: projID},
				Cloud:  cloud,
			}
			active := &state.DeploymentRecord{
				ID:                      "dep-preview-matrix",
				ProjectID:               projID,
				VMID:                    vmID,
				VMName:                  "preview-vm",
				VMIP:                    "192.0.2.31",
				FloatingIPID:            fipA,
				LegacyFloatingIPPending: tc.legacyPending,
				Status:                  "destroying",
			}
			sf := &state.File{Deployments: []state.DeploymentRecord{*active}}
			plan := eng.reconcileDestroyFloatingIPs(context.Background(), sf, active, nil, true, active.VMName, func(string, string, string) PriorRetainedFIP {
				return tc.prior
			}, true)
			got := plan.priorUnresolved
			if got.Retained != tc.wantUnresolved.Retained || got.Unknown != tc.wantUnresolved.Unknown || !slices.Equal(got.IDs, tc.wantUnresolved.IDs) {
				t.Fatalf("plan.priorUnresolved = %+v, want %+v", got, tc.wantUnresolved)
			}
		})
	}
}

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
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proved, matched, ambig := legacyBinding(&tc.rec, tc.vm, tc.fips, nil, nil)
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
			ID:           vmID,
			VMID:         vmID,
			VMName:       "app-vm",
			ProjectID:    projID,
			VMIP:         ipA,
			FloatingIPID: fipA,
			Status:       "running",
			CreatedAt:    time.Now(),
			UpdatedAt:    time.Now(),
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

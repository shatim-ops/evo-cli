// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package deployplan

import (
	"context"
	"strconv"
	"strings"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type fipCreateErrorCloud struct {
	existingCloud
	createErr error
}

func (c *fipCreateErrorCloud) GetVMDetail(context.Context, string) (*provision.VMDetail, error) {
	return &provision.VMDetail{
		ID:         "vm-old",
		Interfaces: []provision.VMInterface{{ID: "if-1", Primary: true, Type: "regular", State: "created"}},
	}, nil
}

func (c *fipCreateErrorCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return nil, nil
}

func (c *fipCreateErrorCloud) CreateFloatingIP(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	return nil, c.createErr
}

// When a previously chosen cloud card disappears between reads and its name
// carries control characters, 409 and lost-response diagnostics quote the name
// so raw line breaks never enter the output text.
func TestEnsureFloatingIP_EscapesControlCharsIn409AndLostNotes(t *testing.T) {
	cloudName := "web-fip\ncustom-cloud-note-123\t\"quoted\""
	escaped := strconv.Quote(cloudName)

	cases := []struct {
		name string
		err  error
	}{
		{
			name: "409_name_conflict",
			err:  clierrors.Wrap(clierrors.CodeAPIError, "conflict", "", &provision.StatusError{Status: 409, Body: "name_taken"}),
		},
		{
			name: "409_operation_conflict",
			err:  clierrors.Wrap(clierrors.CodeAPIError, "conflict", "", &provision.StatusError{Status: 409, Body: "port conflict on VM with this name"}),
		},
		{
			name: "lost_create_response",
			err:  context.DeadlineExceeded,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := &fipCreateErrorCloud{createErr: tc.err}
			plan := &Plan{
				ProjectID:      "p-1",
				VM:             VMSpec{Name: "web"},
				Network:        NetworkSpec{FloatingIP: true},
				FloatingIPName: cloudName,
			}
			res := ensureFloatingIP(context.Background(), cloud, plan, "vm-old", new(state.LostFloatingIP), nil)
			note, localized := res.note, res.localizedErr
			for _, label := range []struct {
				field string
				text  string
			}{
				{"note", note},
				{"localizedErr", localized},
			} {
				if strings.Contains(label.text, "\n") {
					t.Errorf("%s contains raw newline: %q", label.field, label.text)
				}
				if !strings.Contains(label.text, escaped) {
					t.Errorf("%s = %q, want escaped name %s", label.field, label.text, escaped)
				}
			}
		})
	}
}

func TestFIPReadyForApply_RejectsDisplayNameMatchWithDifferentVMID(t *testing.T) {
	card := &provision.FloatingIP{
		ID:        "fip-1",
		IPAddress: "203.0.113.50",
		State:     "in_use",
		VM:        []byte(`{"id":"vm-other","name":"vm-1","display_name":"vm-1"}`),
		Interface: []byte(`{"id":"iface-other","name":"iface-1"}`),
	}
	if fipReadyForApply(card, "fip-1", "vm-1", "iface-1") {
		t.Fatalf("fipReadyForApply returned true when vm.id belonged to another VM")
	}
	// Explicit vm.id mismatch must also fail even if interface matches.
	mismatch := &provision.FloatingIP{
		ID:        "fip-1",
		IPAddress: "203.0.113.50",
		State:     "in_use",
		VM:        []byte(`{"id":"vm-other"}`),
		Interface: []byte(`{"id":"iface-1"}`),
	}
	if fipReadyForApply(mismatch, "fip-1", "vm-1", "iface-1") {
		t.Fatalf("fipReadyForApply returned true when vm.id mismatched target VM")
	}
	// Real vm.id match succeeds.
	matching := &provision.FloatingIP{
		ID:        "fip-1",
		IPAddress: "203.0.113.50",
		State:     "in_use",
		VM:        []byte(`{"id":"vm-1","name":"web"}`),
	}
	if !fipReadyForApply(matching, "fip-1", "vm-1", "iface-1") {
		t.Fatalf("fipReadyForApply returned false for matching vm.id")
	}
}

type nonReadyFIPCloud struct {
	existingCloud
	card       *provision.FloatingIP
	detailFIP  *provision.IfaceFloatingIP
	createHits int
}

func (c *nonReadyFIPCloud) GetVMDetail(context.Context, string) (*provision.VMDetail, error) {
	iface := provision.VMInterface{ID: "iface-1", Primary: true, Type: "regular", State: "created"}
	if c.detailFIP != nil {
		cp := *c.detailFIP
		iface.FloatingIP = &cp
	}
	return &provision.VMDetail{
		ID:         "vm-1",
		Interfaces: []provision.VMInterface{iface},
	}, nil
}

func (c *nonReadyFIPCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if c.card != nil && c.card.ID == id {
		cp := *c.card
		return &cp, nil
	}
	return nil, clierrors.New(clierrors.CodeNotFound, "not found", "")
}

func (c *nonReadyFIPCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	if c.card == nil {
		return nil, nil
	}
	cp := *c.card
	return []*provision.FloatingIP{&cp}, nil
}

func (c *nonReadyFIPCloud) CreateFloatingIP(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.createHits++
	return &provision.FloatingIP{ID: "fip-unexpected", IPAddress: "203.0.113.200", State: "in_use"}, nil
}

func TestFIPReadyForApplyAndEnsureFloatingIP_RejectsNonReadyAndDeletingStates(t *testing.T) {
	cases := []struct {
		name   string
		state  string
		status string
	}{
		{name: "status_deleting", status: "deleting"},
		{name: "status_attaching", status: "attaching"},
		{name: "status_error_deleting", status: "error_deleting"},
		{name: "state_erasing", state: "ERASING"},
		{name: "state_padded_deleting", state: " deleting "},
		{name: "status_building", status: "building"},
		{name: "state_deleted", state: "deleted"},
		{name: "status_deleted", status: "deleted"},
		{name: "state_erased", state: "ERASED"},
		{name: "state_failed", state: "FAILED"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			card := &provision.FloatingIP{
				ID:        "fip-1",
				Name:      "web-fip",
				IPAddress: "203.0.113.50",
				State:     tc.state,
				Status:    tc.status,
				VM:        []byte(`{"id":"vm-1"}`),
				Interface: []byte(`{"id":"iface-1"}`),
			}
			if fipReadyForApply(card, "fip-1", "vm-1", "iface-1") {
				t.Fatalf("fipReadyForApply returned true for state=%q status=%q", tc.state, tc.status)
			}

			// Recorded FIP ID: must not return ready IP, must keep ID and send 0 CreateFloatingIP.
			cloud := &nonReadyFIPCloud{card: card}
			plan := &Plan{
				ProjectID:        "p-1",
				VM:               VMSpec{Name: "web"},
				Network:          NetworkSpec{FloatingIP: true},
				RecordedFIPID:    "fip-1",
				RecordedFIPVMID:  "vm-1",
				RecordedFIPOwned: true,
			}
			res := ensureFloatingIP(context.Background(), cloud, plan, "vm-1", new(state.LostFloatingIP), nil)
			if res.ip != "" {
				t.Fatalf("ensureFloatingIP returned ready ip=%q for state=%q status=%q, want empty", res.ip, tc.state, tc.status)
			}
			if res.fipID != "fip-1" && res.pendingFIPID != "fip-1" {
				t.Fatalf("ensureFloatingIP dropped FIP ID: %+v", res)
			}
			if cloud.createHits != 0 {
				t.Fatalf("CreateFloatingIP calls = %d, want 0", cloud.createHits)
			}

			// Unrecorded bound FIP discovered via ListFloatingIPs: also must not return ready IP or issue POST.
			cloud2 := &nonReadyFIPCloud{card: card}
			plan2 := &Plan{
				ProjectID: "p-1",
				VM:        VMSpec{Name: "web"},
				Network:   NetworkSpec{FloatingIP: true},
			}
			res2 := ensureFloatingIP(context.Background(), cloud2, plan2, "vm-1", new(state.LostFloatingIP), nil)
			if res2.ip != "" {
				t.Fatalf("ensureFloatingIP (list path) returned ready ip=%q for state=%q status=%q, want empty", res2.ip, tc.state, tc.status)
			}
			if res2.fipID != "fip-1" && res2.pendingFIPID != "fip-1" {
				t.Fatalf("ensureFloatingIP (list path) dropped FIP ID: %+v", res2)
			}
			if cloud2.createHits != 0 {
				t.Fatalf("CreateFloatingIP calls (list path) = %d, want 0", cloud2.createHits)
			}

			// Incomplete GetVMDetail (nested interface FIP with ID+IP and empty
			// state/status) must cross-check the full FIP card and reject
			// non-ready/deleting/deleted/ERASED/FAILED cards with 0 POSTs.
			cloud3 := &nonReadyFIPCloud{
				card: card,
				detailFIP: &provision.IfaceFloatingIP{
					ID:        "fip-1",
					IPAddress: "203.0.113.50",
				},
			}
			res3 := ensureFloatingIP(context.Background(), cloud3, plan, "vm-1", new(state.LostFloatingIP), nil)
			if res3.ip != "" {
				t.Fatalf("ensureFloatingIP (incomplete detail) returned ready ip=%q for state=%q status=%q, want empty", res3.ip, tc.state, tc.status)
			}
			if res3.fipID != "fip-1" && res3.pendingFIPID != "fip-1" {
				t.Fatalf("ensureFloatingIP (incomplete detail) dropped FIP ID: %+v", res3)
			}
			if cloud3.createHits != 0 {
				t.Fatalf("CreateFloatingIP calls (incomplete detail) = %d, want 0", cloud3.createHits)
			}
		})
	}
}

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

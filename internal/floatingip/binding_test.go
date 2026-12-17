// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package floatingip

import (
	"encoding/json"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/provision"
)

func TestResolveVMBound_SymmetricCardSelfContradictionAndSecondaryInterface(t *testing.T) {
	const (
		vmID         = "00000000-0000-4000-8000-000000000101"
		otherVMID    = "00000000-0000-4000-8000-000000000102"
		primaryIface = "00000000-0000-4000-8000-000000000201"
		secondIface  = "00000000-0000-4000-8000-000000000202"
		unknownIface = "00000000-0000-4000-8000-000000000299"
		fipID        = "00000000-0000-4000-8000-000000000301"
		secondaryFIP = "00000000-0000-4000-8000-000000000302"
	)

	detail := &provision.VMDetail{
		ID: vmID,
		Interfaces: []provision.VMInterface{
			{ID: primaryIface, Primary: true, Type: "regular", State: "created"},
			{ID: secondIface, Primary: false, Type: "regular", State: "created"},
		},
	}

	t.Run("target_iface_with_other_vm_is_inconsistent", func(t *testing.T) {
		card := &provision.FloatingIP{
			ID:        fipID,
			Name:      "web-fip",
			IPAddress: "203.0.113.10",
			State:     "in_use",
			Interface: json.RawMessage(`{"id":"` + primaryIface + `"}`),
			VM:        json.RawMessage(`{"id":"` + otherVMID + `"}`),
		}
		res := ResolveVMBound(detail, vmID, []*provision.FloatingIP{card})
		if !res.Ambiguous || !res.Inconsistent || !res.Conflict {
			t.Fatalf("ResolveVMBound = %+v, want Ambiguous=true Inconsistent=true Conflict=true", res)
		}
		if res.IsSingleTrackedConflict(fipID) {
			t.Fatalf("inconsistent self-contradiction must not pass IsSingleTrackedConflict")
		}
		if !res.CardSelfContradicts(card, vmID) {
			t.Fatalf("CardSelfContradicts = false, want true")
		}
	})

	t.Run("target_vm_with_absent_iface_is_inconsistent", func(t *testing.T) {
		card := &provision.FloatingIP{
			ID:        fipID,
			Name:      "web-fip",
			IPAddress: "203.0.113.10",
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			Interface: json.RawMessage(`{"id":"` + unknownIface + `"}`),
		}
		res := ResolveVMBound(detail, vmID, []*provision.FloatingIP{card})
		if !res.Ambiguous || !res.Inconsistent || !res.Conflict {
			t.Fatalf("ResolveVMBound = %+v, want Ambiguous=true Inconsistent=true Conflict=true", res)
		}
		if res.IsSingleTrackedConflict(fipID) {
			t.Fatalf("inconsistent vm/iface mismatch must not pass IsSingleTrackedConflict")
		}
		if !res.CardSelfContradicts(card, vmID) {
			t.Fatalf("CardSelfContradicts = false, want true")
		}
	})

	t.Run("target_vm_with_valid_secondary_iface_is_allowed", func(t *testing.T) {
		card := &provision.FloatingIP{
			ID:        secondaryFIP,
			Name:      "web-fip",
			IPAddress: "203.0.113.11",
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			Interface: json.RawMessage(`{"id":"` + secondIface + `"}`),
		}
		res := ResolveVMBound(detail, vmID, []*provision.FloatingIP{card})
		if res.Ambiguous || res.Inconsistent || res.Conflict {
			t.Fatalf("valid secondary interface flagged as conflict: %+v", res)
		}
		if res.Attached == nil || res.Attached.ID != secondaryFIP {
			t.Fatalf("Attached = %+v, want %q", res.Attached, secondaryFIP)
		}
		if res.CardSelfContradicts(card, vmID) {
			t.Fatalf("CardSelfContradicts = true for valid secondary interface, want false")
		}
	})

	t.Run("duplicate_contradictory_both_orders", func(t *testing.T) {
		freeCard := &provision.FloatingIP{
			ID:        fipID,
			Name:      "web-fip",
			IPAddress: "203.0.113.12",
			State:     "available",
		}
		attachedCard := &provision.FloatingIP{
			ID:        fipID,
			Name:      "web-fip",
			IPAddress: "203.0.113.12",
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + otherVMID + `"}`),
		}
		for _, tc := range []struct {
			name  string
			cards []*provision.FloatingIP
		}{
			{name: "free_then_attached", cards: []*provision.FloatingIP{freeCard, attachedCard}},
			{name: "attached_then_free", cards: []*provision.FloatingIP{attachedCard, freeCard}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := ResolveVMBound(detail, vmID, tc.cards)
				res.CheckTrackedIDs(fipID)
				if !res.Ambiguous || !res.Inconsistent {
					t.Fatalf("ResolveVMBound(%s) = %+v, want Ambiguous=true Inconsistent=true", tc.name, res)
				}
				if res.IsSingleTrackedConflict(fipID) {
					t.Fatalf("duplicate contradictory entries must not pass IsSingleTrackedConflict")
				}
			})
		}
	})
}

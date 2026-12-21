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

func TestResolveVMBound_OrderIndependentThreeDuplicates(t *testing.T) {
	const (
		vmID         = "00000000-0000-4000-8000-000000000401"
		otherVMID    = "00000000-0000-4000-8000-000000000402"
		primaryIface = "00000000-0000-4000-8000-000000000411"
		fipID        = "00000000-0000-4000-8000-000000000421"
	)

	detail := &provision.VMDetail{
		ID: vmID,
		Interfaces: []provision.VMInterface{
			{ID: primaryIface, Primary: true, Type: "regular", State: "created"},
		},
	}

	perms := [][3]int{
		{0, 1, 2}, {0, 2, 1},
		{1, 0, 2}, {1, 2, 0},
		{2, 0, 1}, {2, 1, 0},
	}

	t.Run("empty_ip_and_two_distinct_ips_all_orders", func(t *testing.T) {
		base := []*provision.FloatingIP{
			{ID: fipID, Name: "web-fip", IPAddress: "", State: "available"},
			{ID: fipID, Name: "web-fip", IPAddress: "203.0.113.10", State: "available"},
			{ID: fipID, Name: "web-fip", IPAddress: "203.0.113.11", State: "available"},
		}
		for _, p := range perms {
			cards := []*provision.FloatingIP{base[p[0]], base[p[1]], base[p[2]]}
			res := ResolveVMBound(detail, vmID, cards)
			res.CheckTrackedIDs(fipID)
			if !res.Ambiguous || !res.Inconsistent {
				t.Fatalf("perm %v: ResolveVMBound = %+v, want Ambiguous=true Inconsistent=true", p, res)
			}
			if res.IsSingleTrackedConflict(fipID) {
				t.Fatalf("perm %v: contradictory duplicate IPs must not pass IsSingleTrackedConflict", p)
			}
		}
	})

	t.Run("distinct_owners_and_states_all_orders", func(t *testing.T) {
		base := []*provision.FloatingIP{
			{ID: fipID, Name: "web-fip", IPAddress: "203.0.113.20", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			{ID: fipID, Name: "web-fip", IPAddress: "203.0.113.20", State: "in_use", VM: json.RawMessage(`{"id":"` + otherVMID + `"}`)},
			{ID: fipID, Name: "web-fip", IPAddress: "203.0.113.20", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
		}
		for _, p := range perms {
			cards := []*provision.FloatingIP{base[p[0]], base[p[1]], base[p[2]]}
			res := ResolveVMBound(detail, vmID, cards)
			res.CheckTrackedIDs(fipID)
			if !res.Ambiguous || !res.Inconsistent {
				t.Fatalf("perm %v: ResolveVMBound = %+v, want Ambiguous=true Inconsistent=true", p, res)
			}
		}
	})

	t.Run("empty_ip_and_single_consistent_ip_allowed", func(t *testing.T) {
		base := []*provision.FloatingIP{
			{ID: fipID, Name: "web-fip", IPAddress: "", State: "available"},
			{ID: fipID, Name: "web-fip", IPAddress: "203.0.113.30", State: "available"},
			{ID: fipID, Name: "web-fip", IPAddress: "203.0.113.30", State: "available"},
		}
		for _, p := range perms {
			cards := []*provision.FloatingIP{base[p[0]], base[p[1]], base[p[2]]}
			res := ResolveVMBound(detail, vmID, cards)
			res.CheckTrackedIDs(fipID)
			if res.Ambiguous || res.Inconsistent {
				t.Fatalf("perm %v: consistent cards falsely marked ambiguous: %+v", p, res)
			}
		}
	})
}

func TestResolveVMBound_VMDetailMismatchAndNestedOwnerRefs(t *testing.T) {
	const (
		vmID         = "00000000-0000-4000-8000-000000000501"
		vmIDUpper    = "00000000-0000-4000-8000-000000000501"
		otherVMID    = "00000000-0000-4000-8000-000000000502"
		primaryIface = "00000000-0000-4000-8000-000000000511"
		secondIface  = "00000000-0000-4000-8000-000000000512"
		foreignIface = "00000000-0000-4000-8000-000000000599"
		fipID        = "00000000-0000-4000-8000-000000000521"
	)

	t.Run("mismatched_vm_detail_id_rejected", func(t *testing.T) {
		foreignDetail := &provision.VMDetail{
			ID: otherVMID,
			Interfaces: []provision.VMInterface{
				{ID: foreignIface, Primary: true, Type: "regular", State: "created"},
			},
		}
		err := ValidateVMDetail(foreignDetail, vmID)
		if err == nil {
			t.Fatalf("ValidateVMDetail = nil, want AmbiguousBindingError")
		}
		if _, ok := AsAmbiguousBinding(err); !ok {
			t.Fatalf("ValidateVMDetail error = %v, want AmbiguousBindingError", err)
		}
		res := ResolveVMBound(foreignDetail, vmID, nil)
		if !res.Ambiguous || !res.Inconsistent || len(res.IfaceIDs) != 0 || res.AttachInterfaceID() != "" {
			t.Fatalf("ResolveVMBound(foreign detail) = %+v, want Ambiguous=true Inconsistent=true and empty interfaces", res)
		}
	})

	t.Run("canonical_uuid_case_accepted", func(t *testing.T) {
		upperDetail := &provision.VMDetail{
			ID: "00000000-0000-4000-8000-00000000050A",
			Interfaces: []provision.VMInterface{
				{ID: primaryIface, Primary: true, Type: "regular", State: "created"},
			},
		}
		if err := ValidateVMDetail(upperDetail, "00000000-0000-4000-8000-00000000050a"); err != nil {
			t.Fatalf("ValidateVMDetail canonical UUID failed: %v", err)
		}
	})

	detail := &provision.VMDetail{
		ID: vmIDUpper,
		Interfaces: []provision.VMInterface{
			{ID: primaryIface, Primary: true, Type: "regular", State: "created"},
			{ID: secondIface, Primary: false, Type: "regular", State: "created"},
		},
	}

	t.Run("nested_owner_conflicts_detected", func(t *testing.T) {
		cases := []struct {
			name string
			card *provision.FloatingIP
		}{
			{
				name: "vm_id_vs_interface_vm_id",
				card: &provision.FloatingIP{
					ID: fipID, Name: "web-fip", IPAddress: "203.0.113.51", State: "in_use",
					VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
					Interface: json.RawMessage(`{"id":"` + primaryIface + `","vm_id":"` + otherVMID + `"}`),
				},
			},
			{
				name: "vm_id_vs_interface_vm_object",
				card: &provision.FloatingIP{
					ID: fipID, Name: "web-fip", IPAddress: "203.0.113.51", State: "in_use",
					VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
					Interface: json.RawMessage(`{"id":"` + primaryIface + `","vm":{"id":"` + otherVMID + `"}}`),
				},
			},
			{
				name: "vm_id_vs_interface_nat_gateway",
				card: &provision.FloatingIP{
					ID: fipID, Name: "web-fip", IPAddress: "203.0.113.51", State: "in_use",
					VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
					Interface: json.RawMessage(`{"id":"` + primaryIface + `","nat_gateway":{"id":"00000000-0000-4000-8000-000000000590"}}`),
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res := ResolveVMBound(detail, vmID, []*provision.FloatingIP{tc.card})
				if !res.Ambiguous || !res.Inconsistent {
					t.Fatalf("ResolveVMBound(%s) = %+v, want Ambiguous=true Inconsistent=true", tc.name, res)
				}
				if !res.CardSelfContradicts(tc.card, vmID) {
					t.Fatalf("CardSelfContradicts(%s) = false, want true", tc.name)
				}
				if res.CardBoundToTarget(tc.card, vmID) {
					t.Fatalf("CardBoundToTarget(%s) = true, want false", tc.name)
				}
			})
		}
	})

	t.Run("consistent_nested_owners_and_secondary_interface_accepted", func(t *testing.T) {
		card := &provision.FloatingIP{
			ID: fipID, Name: "web-fip", IPAddress: "203.0.113.52", State: "in_use",
			VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			Interface: json.RawMessage(`{"id":"` + secondIface + `","vm_id":"` + vmID + `","vm":{"id":"` + vmID + `"}}`),
		}
		res := ResolveVMBound(detail, vmID, []*provision.FloatingIP{card})
		if res.Ambiguous || res.Inconsistent || res.Conflict {
			t.Fatalf("consistent secondary interface flagged: %+v", res)
		}
		if res.CardSelfContradicts(card, vmID) {
			t.Fatalf("CardSelfContradicts = true for consistent card")
		}
		if !res.CardBoundToTarget(card, vmID) || res.CardBoundToOther(card, vmID) {
			t.Fatalf("CardBoundToTarget=%v CardBoundToOther=%v, want true/false", res.CardBoundToTarget(card, vmID), res.CardBoundToOther(card, vmID))
		}
	})
}

func TestFreeOrOf_RejectsContradictoryAndUnknownBindings(t *testing.T) {
	const (
		vmMine  = "00000011-1111-4111-8111-000000000001"
		vmOther = "00000011-1111-4111-8111-000000000002"
		ifMine  = "00000031-1111-4111-8111-000000000001"
	)

	cases := []struct {
		name string
		fip  provision.FloatingIP
		ids  []string
		want bool
	}{
		{
			name: "free address accepted",
			fip:  provision.FloatingIP{ID: "f-1", State: "available"},
			ids:  []string{vmMine},
			want: true,
		},
		{
			name: "matching VM ID accepted",
			fip:  provision.FloatingIP{ID: "f-2", State: "in_use", VM: json.RawMessage(`{"id":"` + vmMine + `"}`)},
			ids:  []string{vmMine},
			want: true,
		},
		{
			name: "matching interface ID without vm field accepted",
			fip:  provision.FloatingIP{ID: "f-3", State: "in_use", Interface: json.RawMessage(`{"id":"` + ifMine + `"}`)},
			ids:  []string{vmMine, ifMine},
			want: true,
		},
		{
			name: "other VM name matching our ID rejected",
			fip:  provision.FloatingIP{ID: "f-4", State: "in_use", VM: json.RawMessage(`{"id":"` + vmOther + `","name":"` + vmMine + `"}`)},
			ids:  []string{vmMine},
			want: false,
		},
		{
			name: "contradictory other VM with matching interface rejected",
			fip: provision.FloatingIP{
				ID:        "f-5",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmOther + `"}`),
				Interface: json.RawMessage(`{"id":"` + ifMine + `"}`),
			},
			ids:  []string{vmMine, ifMine},
			want: false,
		},
		{
			name: "unrecognized non-empty VM shape rejected",
			fip:  provision.FloatingIP{ID: "f-6", State: "in_use", VM: json.RawMessage(`{"name":"opaque"}`), Interface: json.RawMessage(`{"id":"` + ifMine + `"}`)},
			ids:  []string{vmMine, ifMine},
			want: false,
		},
		{
			name: "UUID case difference accepted",
			fip:  provision.FloatingIP{ID: "f-7", State: "in_use", VM: json.RawMessage(`{"id":"00000011-1111-4111-8111-000000000001"}`), Interface: json.RawMessage(`{"id":"00000031-1111-4111-8111-000000000001"}`)},
			ids:  []string{"00000011-1111-4111-8111-000000000001", "00000031-1111-4111-8111-000000000001"},
			want: true,
		},
		{
			name: "UUID uppercase accepted against lowercase",
			fip:  provision.FloatingIP{ID: "f-8", State: "in_use", VM: json.RawMessage(`{"id":"00000011-AAAA-4111-8111-000000000001"}`)},
			ids:  []string{"00000011-aaaa-4111-8111-000000000001"},
			want: true,
		},
		{
			name: "opaque interface ID case difference rejected",
			fip:  provision.FloatingIP{ID: "f-9", State: "in_use", Interface: json.RawMessage(`{"id":"if-A"}`)},
			ids:  []string{"if-a"},
			want: false,
		},
		{
			name: "opaque VM ID case difference rejected",
			fip:  provision.FloatingIP{ID: "f-10", State: "in_use", VM: json.RawMessage(`{"id":"vm-A"}`)},
			ids:  []string{"vm-a"},
			want: false,
		},
		{
			name: "opaque interface exact case accepted",
			fip:  provision.FloatingIP{ID: "f-11", State: "in_use", Interface: json.RawMessage(`{"id":"if-A"}`)},
			ids:  []string{"if-A"},
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FreeOrOf(tc.ids...)(tc.fip); got != tc.want {
				t.Errorf("FreeOrOf(%v)(%+v) = %v, want %v", tc.ids, tc.fip, got, tc.want)
			}
		})
	}
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestFloatingIP_BoundToStructuredFieldsOnly(t *testing.T) {
	const (
		targetVM    = "00000000-0000-4000-8000-00000000f101"
		otherVM     = "00000000-0000-4000-8000-00000000f199"
		targetIface = "00000000-0000-4000-8000-00000000f201"
		otherIface  = "00000000-0000-4000-8000-00000000f299"
	)

	cases := []struct {
		name          string
		fip           FloatingIP
		wantVMID      string
		wantIfaceID   string
		wantTargetVM  bool
		wantTargetIfe bool
	}{
		{
			name:          "vm_object_id_match",
			fip:           FloatingIP{VM: json.RawMessage(`{"id":"` + targetVM + `","name":"web"}`)},
			wantVMID:      targetVM,
			wantTargetVM:  true,
			wantTargetIfe: false,
		},
		{
			name:          "vm_string_id_match",
			fip:           FloatingIP{VM: json.RawMessage(`"` + targetVM + `"`)},
			wantVMID:      targetVM,
			wantTargetVM:  true,
			wantTargetIfe: false,
		},
		{
			name:          "interface_object_id_match",
			fip:           FloatingIP{Interface: json.RawMessage(`{"id":"` + targetIface + `","name":"eth0"}`)},
			wantIfaceID:   targetIface,
			wantTargetVM:  false,
			wantTargetIfe: true,
		},
		{
			name:          "interface_nested_vm_id",
			fip:           FloatingIP{Interface: json.RawMessage(`{"id":"` + targetIface + `","vm_id":"` + targetVM + `"}`)},
			wantVMID:      targetVM,
			wantIfaceID:   targetIface,
			wantTargetVM:  true,
			wantTargetIfe: true,
		},
		{
			name:          "interface_nested_vm_object",
			fip:           FloatingIP{Interface: json.RawMessage(`{"id":"` + targetIface + `","vm":{"id":"` + targetVM + `"}}`)},
			wantVMID:      targetVM,
			wantIfaceID:   targetIface,
			wantTargetVM:  true,
			wantTargetIfe: true,
		},
		{
			name:          "other_vm_with_target_uuid_in_name_must_not_match",
			fip:           FloatingIP{VM: json.RawMessage(`{"id":"` + otherVM + `","name":"` + targetVM + `"}`)},
			wantVMID:      otherVM,
			wantTargetVM:  false,
			wantTargetIfe: false,
		},
		{
			name:          "other_interface_with_target_uuid_in_name_must_not_match",
			fip:           FloatingIP{Interface: json.RawMessage(`{"id":"` + otherIface + `","name":"` + targetVM + `","description":"` + targetIface + `"}`)},
			wantIfaceID:   otherIface,
			wantTargetVM:  false,
			wantTargetIfe: false,
		},
		{
			name:          "vm_without_id_only_name_must_not_match",
			fip:           FloatingIP{VM: json.RawMessage(`{"name":"` + targetVM + `"}`)},
			wantVMID:      "",
			wantTargetVM:  false,
			wantTargetIfe: false,
		},
		{
			name:          "empty_and_null_raw",
			fip:           FloatingIP{VM: json.RawMessage(`null`), Interface: json.RawMessage(`{}`)},
			wantVMID:      "",
			wantIfaceID:   "",
			wantTargetVM:  false,
			wantTargetIfe: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.fip.BoundVMID(); got != tc.wantVMID {
				t.Errorf("BoundVMID() = %q, want %q", got, tc.wantVMID)
			}
			if got := tc.fip.BoundInterfaceID(); got != tc.wantIfaceID {
				t.Errorf("BoundInterfaceID() = %q, want %q", got, tc.wantIfaceID)
			}
			if got := tc.fip.BoundTo(targetVM); got != tc.wantTargetVM {
				t.Errorf("BoundTo(%s) = %v, want %v", targetVM, got, tc.wantTargetVM)
			}
			if got := tc.fip.BoundTo(targetIface); got != tc.wantTargetIfe {
				t.Errorf("BoundTo(%s) = %v, want %v", targetIface, got, tc.wantTargetIfe)
			}
			if tc.fip.BoundTo("") {
				t.Errorf("BoundTo(\"\") = true, want false")
			}
		})
	}
}

func TestFloatingIP_ConflictingStructuredOwnerFieldsRejected(t *testing.T) {
	const (
		fipID       = "00000000-0000-4000-8000-00000000f401"
		targetVM    = "00000000-0000-4000-8000-00000000f411"
		otherVM     = "00000000-0000-4000-8000-00000000f499"
		targetIface = "00000000-0000-4000-8000-00000000f421"
		otherIface  = "00000000-0000-4000-8000-00000000f488"
	)

	cases := []struct {
		name            string
		fip             FloatingIP
		wantConflict    bool
		wantBoundVMID   string
		wantElsewhere   bool
		wantConfirmedVM bool
	}{
		{
			name: "vm_id_conflicts_with_interface_vm_id",
			fip: FloatingIP{
				ID:        fipID,
				IPAddress: "203.0.113.41",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + targetVM + `"}`),
				Interface: json.RawMessage(`{"id":"` + targetIface + `","vm_id":"` + otherVM + `"}`),
			},
			wantConflict:    true,
			wantBoundVMID:   "",
			wantElsewhere:   true,
			wantConfirmedVM: false,
		},
		{
			name: "vm_id_conflicts_with_interface_nested_vm_id",
			fip: FloatingIP{
				ID:        fipID,
				IPAddress: "203.0.113.42",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + targetVM + `"}`),
				Interface: json.RawMessage(`{"id":"` + targetIface + `","vm":{"id":"` + otherVM + `"}}`),
			},
			wantConflict:    true,
			wantBoundVMID:   "",
			wantElsewhere:   true,
			wantConfirmedVM: false,
		},
		{
			name: "interface_vm_id_conflicts_with_interface_nested_vm_id",
			fip: FloatingIP{
				ID:        fipID,
				IPAddress: "203.0.113.43",
				State:     "in_use",
				Interface: json.RawMessage(`{"id":"` + targetIface + `","vm_id":"` + targetVM + `","vm":{"id":"` + otherVM + `"}}`),
			},
			wantConflict:    true,
			wantBoundVMID:   "",
			wantElsewhere:   true,
			wantConfirmedVM: false,
		},
		{
			name: "matching_vm_id_with_other_interface_id",
			fip: FloatingIP{
				ID:        fipID,
				IPAddress: "203.0.113.44",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + targetVM + `"}`),
				Interface: json.RawMessage(`{"id":"` + otherIface + `","vm_id":"` + targetVM + `"}`),
			},
			wantConflict:    false,
			wantBoundVMID:   targetVM,
			wantElsewhere:   true,
			wantConfirmedVM: false,
		},
		{
			name: "all_structured_fields_consistent",
			fip: FloatingIP{
				ID:        fipID,
				IPAddress: "203.0.113.45",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + targetVM + `"}`),
				Interface: json.RawMessage(`{"id":"` + targetIface + `","vm_id":"` + targetVM + `","vm":{"id":"` + targetVM + `"}}`),
			},
			wantConflict:    false,
			wantBoundVMID:   targetVM,
			wantElsewhere:   false,
			wantConfirmedVM: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.fip.HasConflictingVMIDs(); got != tc.wantConflict {
				t.Errorf("HasConflictingVMIDs() = %v, want %v (ids=%v)", got, tc.wantConflict, tc.fip.BoundVMIDs())
			}
			if got := tc.fip.BoundVMID(); got != tc.wantBoundVMID {
				t.Errorf("BoundVMID() = %q, want %q", got, tc.wantBoundVMID)
			}
			if tc.wantConflict {
				if tc.fip.BoundTo(targetVM) || tc.fip.BoundTo(targetIface) {
					t.Errorf("conflicting card must never match BoundTo")
				}
			}
			if got := tc.fip.BoundElsewhere(targetVM, targetIface); got != tc.wantElsewhere {
				t.Errorf("BoundElsewhere() = %v, want %v", got, tc.wantElsewhere)
			}
			if got := tc.fip.ConfirmedOnVM(fipID, targetVM, targetIface); got != tc.wantConfirmedVM {
				t.Errorf("ConfirmedOnVM() = %v, want %v", got, tc.wantConfirmedVM)
			}
		})
	}
}

func TestAttachFloatingIP_PreservesReturnedIDWithoutFabrication(t *testing.T) {
	const (
		wantID  = "00000000-0000-4000-8000-00000000f301"
		otherID = "00000000-0000-4000-8000-00000000f399"
	)

	cases := []struct {
		name   string
		status int
		body   string
		wantID string
	}{
		{name: "empty_204", status: http.StatusNoContent, body: "", wantID: ""},
		{name: "json_omits_id", status: http.StatusOK, body: `{"state":"in_use","ip_address":"203.0.113.10"}`, wantID: ""},
		{name: "json_returns_other_id", status: http.StatusOK, body: `{"id":"` + otherID + `","state":"in_use"}`, wantID: otherID},
		{name: "json_returns_expected_id", status: http.StatusOK, body: `{"id":"` + wantID + `","state":"in_use"}`, wantID: wantID},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, adapter := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPut || r.URL.Path != "/api/v1/floating-ips/"+wantID {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			defer srv.Close()

			got, err := adapter.AttachFloatingIP(t.Context(), wantID, "proj-1", "iface-1", "fip-name")
			if err != nil {
				t.Fatalf("AttachFloatingIP: %v", err)
			}
			if got == nil || got.ID != tc.wantID {
				t.Fatalf("AttachFloatingIP ID = %+v, want %q", got, tc.wantID)
			}
		})
	}
}

func TestVMInterface_FloatingIPIDConsistency(t *testing.T) {
	const (
		flatID   = "00000000-0000-4000-8000-000000000008"
		nestedID = "00000000-0000-4000-8000-000000000011"
	)

	t.Run("conflicting_flat_and_nested_ids", func(t *testing.T) {
		raw := `{"id":"00000000-0000-4000-8000-00000000aa01","name":"vm-1","state":"running","interfaces":[{"id":"00000000-0000-4000-8000-00000000aa02","primary":true,"state":"created","floating_ip_id":"` + flatID + `","floating_ip":{"id":"` + nestedID + `","ip_address":"127.0.0.1","state":"in_use"}}]}`
		var detail VMDetail
		if err := json.Unmarshal([]byte(raw), &detail); err != nil {
			t.Fatalf("unmarshal VMDetail: %v", err)
		}
		if len(detail.Interfaces) != 1 {
			t.Fatalf("interfaces len = %d, want 1", len(detail.Interfaces))
		}
		in := detail.Interfaces[0]
		if !in.HasConflictingFloatingIPIDs() {
			t.Fatalf("expected HasConflictingFloatingIPIDs() = true for %+v", in)
		}
		if got := in.ResolvedFloatingIPID(); got != "" {
			t.Fatalf("ResolvedFloatingIPID() = %q, want empty on conflict", got)
		}
		if ip, id := detail.AttachedFloatingIP(); ip != "" || id != "" {
			t.Fatalf("AttachedFloatingIP() = (%q, %q), want empty on conflict", ip, id)
		}
		var vm VM
		if err := json.Unmarshal([]byte(raw), &vm); err != nil {
			t.Fatalf("unmarshal VM: %v", err)
		}
		if vm.FloatingIP != "" {
			t.Fatalf("VM.FloatingIP = %q, want empty on conflict", vm.FloatingIP)
		}
	})

	t.Run("consistent_flat_and_nested_ids", func(t *testing.T) {
		raw := `{"id":"00000000-0000-4000-8000-00000000aa01","name":"vm-1","state":"running","interfaces":[{"id":"00000000-0000-4000-8000-00000000aa02","primary":true,"state":"created","floating_ip_id":"` + flatID + `","floating_ip":{"id":"` + flatID + `","ip_address":"203.0.113.8","state":"in_use"}}]}`
		var detail VMDetail
		if err := json.Unmarshal([]byte(raw), &detail); err != nil {
			t.Fatalf("unmarshal VMDetail: %v", err)
		}
		in := detail.Interfaces[0]
		if in.HasConflictingFloatingIPIDs() {
			t.Fatalf("expected HasConflictingFloatingIPIDs() = false for matching IDs")
		}
		if got := in.ResolvedFloatingIPID(); got != flatID {
			t.Fatalf("ResolvedFloatingIPID() = %q, want %q", got, flatID)
		}
		if ip, id := detail.AttachedFloatingIP(); ip != "203.0.113.8" || id != flatID {
			t.Fatalf("AttachedFloatingIP() = (%q, %q), want (203.0.113.8, %q)", ip, id, flatID)
		}
	})

	t.Run("only_flat_floating_ip_id", func(t *testing.T) {
		in := VMInterface{ID: "if-1", Primary: true, FloatingIPID: " " + flatID + " "}
		if in.HasConflictingFloatingIPIDs() {
			t.Fatalf("expected HasConflictingFloatingIPIDs() = false")
		}
		if got := in.ResolvedFloatingIPID(); got != flatID {
			t.Fatalf("ResolvedFloatingIPID() = %q, want %q", got, flatID)
		}
	})
}

func TestSameFloatingIPID_CanonicalUUIDComparison(t *testing.T) {
	const (
		lowerUUID = "00000000-0000-4000-8000-00000000aabb"
		upperUUID = "00000000-0000-4000-8000-00000000AABB"
		mixedUUID = "00000000-0000-4000-8000-00000000AaBb"
		otherUUID = "00000000-0000-4000-8000-00000000ccdd"
	)

	cases := []struct {
		name         string
		a, b         string
		wantSame     bool
		wantConflict bool
		wantResolved string
	}{
		{
			name:         "same_uuid_different_case",
			a:            upperUUID,
			b:            lowerUUID,
			wantSame:     true,
			wantConflict: false,
			wantResolved: lowerUUID,
		},
		{
			name:         "different_uuids",
			a:            lowerUUID,
			b:            otherUUID,
			wantSame:     false,
			wantConflict: true,
			wantResolved: "",
		},
		{
			name:         "same_uuid_with_outer_whitespace",
			a:            "  " + mixedUUID + "\t",
			b:            "\n" + lowerUUID + "  ",
			wantSame:     true,
			wantConflict: false,
			wantResolved: lowerUUID,
		},
		{
			name:         "opaque_non_uuid_different_case_conflicts",
			a:            "fip-Alpha",
			b:            "fip-alpha",
			wantSame:     false,
			wantConflict: true,
			wantResolved: "",
		},
		{
			name:         "opaque_non_uuid_same_case_with_whitespace_matches",
			a:            " fip-Alpha ",
			b:            "fip-Alpha",
			wantSame:     true,
			wantConflict: false,
			wantResolved: "fip-Alpha",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SameFloatingIPID(tc.a, tc.b); got != tc.wantSame {
				t.Errorf("SameFloatingIPID(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.wantSame)
			}
			in := VMInterface{
				ID:           "if-1",
				Primary:      true,
				FloatingIPID: tc.a,
				FloatingIP:   &IfaceFloatingIP{ID: tc.b, IPAddress: "203.0.113.10", State: "in_use"},
			}
			if got := in.HasConflictingFloatingIPIDs(); got != tc.wantConflict {
				t.Errorf("HasConflictingFloatingIPIDs() = %v, want %v", got, tc.wantConflict)
			}
			if got := in.ResolvedFloatingIPID(); got != tc.wantResolved {
				t.Errorf("ResolvedFloatingIPID() = %q, want %q", got, tc.wantResolved)
			}
		})
	}

	t.Run("card_identity_and_confirmed_on_vm_fold_uuid_case", func(t *testing.T) {
		f := FloatingIP{
			ID:        upperUUID,
			IPAddress: "203.0.113.10",
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"00000000-0000-4000-8000-000000000001"}`),
		}
		if !f.HasResourceIdentity(lowerUUID) {
			t.Fatalf("HasResourceIdentity(%q) = false for card ID %q", lowerUUID, f.ID)
		}
		if !f.ConfirmedOnVM(lowerUUID, "00000000-0000-4000-8000-000000000001", "") {
			t.Fatalf("ConfirmedOnVM(%q) = false for card ID %q", lowerUUID, f.ID)
		}
		if f.HasResourceIdentity(otherUUID) || f.ConfirmedOnVM(otherUUID, "00000000-0000-4000-8000-000000000001", "") {
			t.Fatalf("expected different UUID %q to fail identity/confirmation checks", otherUUID)
		}
	})
}

func TestFloatingIP_OwnerRefsConsistentWithVM_AndNestedNATGateway(t *testing.T) {
	const (
		fipID     = "00000000-0000-4000-8000-00000000f010"
		targetVM  = "00000000-0000-4000-8000-00000000a010"
		foreignVM = "00000000-0000-4000-8000-00000000b010"
		targetIf  = "00000000-0000-4000-8000-00000000c010"
	)

	cases := []struct {
		name          string
		fip           FloatingIP
		wantNAT       bool
		wantConsist   bool
		wantElsewhere bool
		wantConfirmed bool
	}{
		{
			name: "nested_interface_nat_gateway_rejected",
			fip: FloatingIP{
				ID:        fipID,
				IPAddress: "203.0.113.40",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + targetVM + `"}`),
				Interface: json.RawMessage(`{"id":"` + targetIf + `","nat_gateway":{"id":"nat-1"}}`),
			},
			wantNAT:       true,
			wantConsist:   false,
			wantElsewhere: true,
			wantConfirmed: false,
		},
		{
			name: "conflicting_interface_vm_id_rejected",
			fip: FloatingIP{
				ID:        fipID,
				IPAddress: "203.0.113.40",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + targetVM + `"}`),
				Interface: json.RawMessage(`{"id":"` + targetIf + `","vm_id":"` + foreignVM + `"}`),
			},
			wantNAT:       false,
			wantConsist:   false,
			wantElsewhere: true,
			wantConfirmed: false,
		},
		{
			name: "malformed_non_empty_vm_object_rejected",
			fip: FloatingIP{
				ID:        fipID,
				IPAddress: "203.0.113.40",
				State:     "in_use",
				VM:        json.RawMessage(`{"unexpected":"x"}`),
				Interface: json.RawMessage(`{"id":"` + targetIf + `"}`),
			},
			wantNAT:       false,
			wantConsist:   false,
			wantElsewhere: true,
			wantConfirmed: false,
		},
		{
			name: "consistent_target_vm_and_interface_accepted",
			fip: FloatingIP{
				ID:        fipID,
				IPAddress: "203.0.113.40",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + targetVM + `"}`),
				Interface: json.RawMessage(`{"id":"` + targetIf + `","vm_id":"` + targetVM + `"}`),
			},
			wantNAT:       false,
			wantConsist:   true,
			wantElsewhere: false,
			wantConfirmed: true,
		},
		{
			name: "numeric_interface_id_with_matching_vm_rejected",
			fip: FloatingIP{
				ID:        fipID,
				IPAddress: "203.0.113.40",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + targetVM + `"}`),
				Interface: json.RawMessage(`{"id":12345}`),
			},
			wantNAT:       false,
			wantConsist:   false,
			wantElsewhere: true,
			wantConfirmed: false,
		},
		{
			name: "numeric_interface_id_with_matching_nested_vm_rejected",
			fip: FloatingIP{
				ID:        fipID,
				IPAddress: "203.0.113.40",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + targetVM + `"}`),
				Interface: json.RawMessage(`{"id":0,"vm_id":"` + targetVM + `"}`),
			},
			wantNAT:       false,
			wantConsist:   false,
			wantElsewhere: true,
			wantConfirmed: false,
		},
		{
			name: "absent_interface_id_with_matching_vm_accepted",
			fip: FloatingIP{
				ID:        fipID,
				IPAddress: "203.0.113.40",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + targetVM + `"}`),
				Interface: json.RawMessage(`{"vm_id":"` + targetVM + `"}`),
			},
			wantNAT:       false,
			wantConsist:   true,
			wantElsewhere: false,
			wantConfirmed: true,
		},
		{
			name: "null_interface_id_with_matching_vm_accepted",
			fip: FloatingIP{
				ID:        fipID,
				IPAddress: "203.0.113.40",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + targetVM + `"}`),
				Interface: json.RawMessage(`{"id":null,"vm_id":"` + targetVM + `"}`),
			},
			wantNAT:       false,
			wantConsist:   true,
			wantElsewhere: false,
			wantConfirmed: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.fip.OnNATGateway(); got != tc.wantNAT {
				t.Errorf("OnNATGateway() = %v, want %v", got, tc.wantNAT)
			}
			if got := tc.fip.OwnerRefsConsistentWithVM(targetVM); got != tc.wantConsist {
				t.Errorf("OwnerRefsConsistentWithVM() = %v, want %v", got, tc.wantConsist)
			}
			if got := tc.fip.BoundElsewhere(targetVM, targetIf); got != tc.wantElsewhere {
				t.Errorf("BoundElsewhere() = %v, want %v", got, tc.wantElsewhere)
			}
			if got := tc.fip.ConfirmedOnVM(fipID, targetVM, targetIf); got != tc.wantConfirmed {
				t.Errorf("ConfirmedOnVM() = %v, want %v", got, tc.wantConfirmed)
			}
			if strings.HasPrefix(tc.name, "numeric_interface_id_") {
				if got := tc.fip.BoundInterfaceID(); got != "" {
					t.Errorf("BoundInterfaceID() = %q, want empty on numeric interface.id", got)
				}
				if tc.fip.BoundTo(targetVM) {
					t.Errorf("BoundTo(targetVM) = true, want false on numeric interface.id")
				}
			}
		})
	}
}

func TestFloatingIP_BoundVMOwnerAgreement(t *testing.T) {
	for _, tc := range []struct {
		name, vm, iface, nat, id string
		state                    RefState
	}{
		{"empty", "", "", "", "", RefEmpty},
		{"vm_without_interface", `{"id":"vm"}`, "", "", "vm", RefID},
		{"vm_with_null_interface", `"vm"`, "null", "", "vm", RefID},
		{"nested_vm", "", `{"id":"nic","vm_id":"vm"}`, "", "vm", RefID},
		{"nat_only", "", "", `{"id":"gw"}`, "", RefEmpty},
		{"nested_nat_only", "", `{"id":"nic","nat_gateway":"gw"}`, "", "", RefEmpty},
		{"vm_and_nat", `"vm"`, "", `{"id":"gw"}`, "", RefUnknown},
		{"nested_vm_and_nat", "", `{"id":"nic","vm_id":"vm","nat_gateway":"gw"}`, "", "", RefUnknown},
		{"incomplete_vm", `{"name":"vm"}`, "", "", "", RefUnknown},
		{"incomplete_nested_vm", `"vm"`, `{"id":"nic","vm":{"name":"vm"}}`, "", "", RefUnknown},
		{"incomplete_nat", `"vm"`, "", `{"name":"gw"}`, "", RefUnknown},
		{"conflicting_vm", `"vm"`, `{"id":"nic","vm_id":"other"}`, "", "", RefUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := FloatingIP{VM: json.RawMessage(tc.vm), Interface: json.RawMessage(tc.iface), NATGateway: json.RawMessage(tc.nat)}
			if id, state := f.BoundVM(); id != tc.id || state != tc.state {
				t.Fatalf("BoundVM = %q, %v, want %q, %v", id, state, tc.id, tc.state)
			}
		})
	}
}

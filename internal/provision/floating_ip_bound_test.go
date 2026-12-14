// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"encoding/json"
	"net/http"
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

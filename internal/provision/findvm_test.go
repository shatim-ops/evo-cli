// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
)

type listVMsCloud struct {
	CloudAPI
	vms []*VM
	err error
}

func (c *listVMsCloud) ListVMsInProject(context.Context, string) ([]*VM, error) {
	return c.vms, c.err
}

func TestFindCreatedVM(t *testing.T) {
	since := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		vms    []*VM
		err    error
		wantID string
	}{
		{"made by this call", []*VM{{ID: "vm-new", Name: "evo-app", CreatedAt: since.Add(10 * time.Second)}}, nil, "vm-new"},
		{"clock a little behind", []*VM{{ID: "vm-new", Name: "evo-app", CreatedAt: since.Add(-time.Minute)}}, nil, "vm-new"},
		{"older VM with the same name", []*VM{{ID: "vm-old", Name: "evo-app", CreatedAt: since.Add(-time.Hour)}}, nil, ""},
		{"no creation time", []*VM{{ID: "vm-x", Name: "evo-app"}}, nil, ""},
		{"other name", []*VM{{ID: "vm-y", Name: "evo-other", CreatedAt: since}}, nil, ""},
		{"lookup fails", nil, errors.New("503"), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vm := FindCreatedVM(&listVMsCloud{vms: tc.vms, err: tc.err}, "p", "evo-app", since)
			got := ""
			if vm != nil {
				got = vm.ID
			}
			if got != tc.wantID {
				t.Errorf("FindCreatedVM = %q, want %q", got, tc.wantID)
			}
		})
	}
}

// Отказ API (4xx, лимит запросов) — create ничего не сделал; обрыв, отмена
// и 5xx — не отказ: ВМ могла быть создана (release audit, L-01).
func TestCreateRejected(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{clierrors.Wrap(clierrors.CodeAPIError, "409", "", &StatusError{Status: 409}), true},
		{clierrors.Wrap(clierrors.CodeAPIError, "422", "", &StatusError{Status: 422}), true},
		{clierrors.Wrap(clierrors.CodeAuthFailed, "403", "", &StatusError{Status: 403}), true},
		{clierrors.New(clierrors.CodeAPIRateLimited, "429", ""), true},
		{clierrors.Wrap(clierrors.CodeAPIError, "408", "", &StatusError{Status: 408}), false},
		{clierrors.Wrap(clierrors.CodeAPIError, "408 quota", "", &StatusError{Status: 408, Body: "quota"}), false},
		{clierrors.Wrap(clierrors.CodeAPIError, "422 quota", "", &StatusError{Status: 422, Body: "quota"}), true},
		{clierrors.Wrap(clierrors.CodeAPIError, "500", "", &StatusError{Status: 500}), false},
		{clierrors.Wrap(clierrors.CodeAPIUnreachable, "reset", "", errors.New("connection reset")), false},
		{errors.New("quota exceeded"), false},
		{errors.New("connection reset while checking quota"), false},
		{context.DeadlineExceeded, false},
	} {
		if got := CreateRejected(tc.err); got != tc.want {
			t.Errorf("CreateRejected(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
	if !IsNameTaken(clierrors.Wrap(clierrors.CodeAPIError, "409", "", &StatusError{Status: 409})) {
		t.Error("409 is not a taken name")
	}
}

func TestFindCreatedVMChecked_ReturnsListError(t *testing.T) {
	now := time.Now()
	listErr := errors.New("503 service unavailable")
	vm, err := FindCreatedVMChecked(context.Background(), &listVMsCloud{err: listErr}, "p", "web", now, "marker-1")
	if vm != nil || !errors.Is(err, listErr) {
		t.Fatalf("FindCreatedVMChecked = (%v, %v), want (nil, %v)", vm, err, listErr)
	}
	cloud := &listVMsCloud{vms: []*VM{{ID: "vm-408", Name: "web", CreatedAt: now, CreationDescription: "marker-1"}}}
	vm, err = FindCreatedVMChecked(context.Background(), cloud, "p", "web", now, "marker-1")
	if err != nil || vm == nil || vm.ID != "vm-408" {
		t.Fatalf("FindCreatedVMChecked match = (%v, %v), want vm-408", vm, err)
	}
}

func TestFindCreatedVM_RequiresTheCreateMarker(t *testing.T) {
	now := time.Now()
	cloud := &listVMsCloud{vms: []*VM{
		{ID: "different", Name: "web", CreatedAt: now, CreationDescription: "other-request"},
		{ID: "ours", Name: "web", CreatedAt: now, CreationDescription: "our-request"},
	}}
	if vm := FindCreatedVM(cloud, "p", "web", now, "our-request"); vm == nil || vm.ID != "ours" {
		t.Fatal("did not find the matching attempt")
	}
	if FindCreatedVM(cloud, "p", "web", now, "lost-request") != nil {
		t.Fatal("name and timestamp attributed another request's VM")
	}
	cloud.vms[0].CreationDescription = "our-request"
	if FindCreatedVM(cloud, "p", "web", now, "our-request") != nil {
		t.Fatal("ambiguous create marker")
	}
}

func TestVMCreationDescriptionIsUsedOnlyForRecovery(t *testing.T) {
	const marker = "evo-vm-test-attempt"
	body, err := json.Marshal(CreateVMRequest{Description: marker})
	if err != nil || !bytes.Contains(body, []byte(`"description":"`+marker+`"`)) {
		t.Fatal("VM creation request lost its marker")
	}
	var vm VM
	if err := json.Unmarshal(body, &vm); err != nil || vm.CreationDescription != marker {
		t.Fatal("VM response lost the creation marker")
	}
	body, err = json.Marshal(vm)
	if err != nil || bytes.Contains(body, []byte(marker)) || bytes.Contains(body, []byte("description")) {
		t.Fatal("VM output exported its cloud description")
	}
}

func TestIsNameConflictBody(t *testing.T) {
	conflict := func(status int, body string) error {
		return clierrors.Wrap(clierrors.CodeAPIError, "conflict", "", &StatusError{Status: status, Body: body})
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"explicit_name_already_exists", conflict(409, "floating_ip_with_this_name_already_exists"), true},
		{"explicit_phrase_with_this_name_already_exists", conflict(409, "floating IP with this name already exists"), true},
		{"explicit_name_taken", conflict(409, `{"code":"name_taken","message":"name already in use"}`), true},
		{"explicit_duplicate_name", conflict(409, "duplicate_name"), true},
		{"explicit_russian_name_taken", conflict(409, "Ресурс с таким именем уже существует"), true},
		{"port_conflict_mentioning_with_this_name", conflict(409, "port 80 is already in use on VM with this name"), false},
		{"port_conflict_mentioning_with_this_name_already_exists", conflict(409, "port conflict for resource with this name already exists"), false},
		{"interface_conflict_mentioning_with_this_name", conflict(409, "interface conflict on VM with this name"), false},
		{"duplicate_address_not_name", conflict(409, "duplicate address"), false},
		{"duplicate_quota_not_name", conflict(409, "duplicate quota"), false},
		{"duplicate_port_not_name", conflict(409, "duplicate port"), false},
		{"bare_already_exists_not_name", conflict(409, "already exists"), false},
		{"quota_already_exists_not_name", conflict(409, "quota already exists"), false},
		{"state_conflict_not_name", conflict(409, "resource_state_conflict"), false},
		{"structured_duplicate_address_with_duplicate_name_context", conflict(409, `{"code":"duplicate_address","message":"address already assigned","context":"duplicate name"}`), false},
		{"structured_duplicate_address_with_duplicate_name_message", conflict(409, `{"code":"duplicate_address","message":"duplicate name"}`), false},
		{"structured_nested_duplicate_address_with_context", conflict(409, `{"error":{"code":"duplicate_address","message":"conflict"},"context":"duplicate name"}`), false},
		{"structured_context_only_duplicate_name", conflict(409, `{"message":"operation failed","context":"duplicate name"}`), false},
		{"structured_duplicate_name_code", conflict(409, `{"code":"duplicate_name","message":"floating IP with this name already exists"}`), true},
		{"plain_duplicate_address_and_duplicate_name", conflict(409, "duplicate_address: duplicate name"), false},
		{"non_409_status", conflict(422, "name_taken"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsNameConflictBody(tc.err); got != tc.want {
				t.Errorf("IsNameConflictBody(%q) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestFloatingIPBoundTo_ParsesStructuredIDs(t *testing.T) {
	cases := []struct {
		name   string
		fip    FloatingIP
		target string
		want   bool
	}{
		{
			name:   "vm_object_id_match",
			fip:    FloatingIP{VM: json.RawMessage(`{"id":"vm-1","name":"other"}`)},
			target: "vm-1",
			want:   true,
		},
		{
			name:   "vm_display_name_collision_with_other_id",
			fip:    FloatingIP{VM: json.RawMessage(`{"id":"vm-other","name":"vm-1","display_name":"vm-1"}`)},
			target: "vm-1",
			want:   false,
		},
		{
			name:   "interface_name_collision_with_other_id",
			fip:    FloatingIP{Interface: json.RawMessage(`{"id":"iface-other","name":"iface-1","vm":{"id":"vm-other","name":"vm-1"}}`)},
			target: "vm-1",
			want:   false,
		},
		{
			name:   "interface_name_collision_for_iface_target",
			fip:    FloatingIP{Interface: json.RawMessage(`{"id":"iface-other","name":"iface-1"}`)},
			target: "iface-1",
			want:   false,
		},
		{
			name:   "bare_vm_string_id",
			fip:    FloatingIP{VM: json.RawMessage(`"vm-1"`)},
			target: "vm-1",
			want:   true,
		},
		{
			name:   "bare_interface_string_id",
			fip:    FloatingIP{Interface: json.RawMessage(`"iface-1"`)},
			target: "iface-1",
			want:   true,
		},
		{
			name:   "nested_interface_vm_id",
			fip:    FloatingIP{Interface: json.RawMessage(`{"id":"iface-1","vm":{"id":"vm-1"}}`)},
			target: "vm-1",
			want:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.fip.BoundTo(tc.target); got != tc.want {
				t.Errorf("BoundTo(%q) = %v, want %v (vm=%s iface=%s)", tc.target, got, tc.want, tc.fip.VM, tc.fip.Interface)
			}
		})
	}
}

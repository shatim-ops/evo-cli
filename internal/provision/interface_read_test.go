// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
)

func TestInterfaceUnmarshal_AttachedFreeAndNonObjectSubnet(t *testing.T) {
	raw := `[
		{
			"id": "00000000-0000-4000-8000-000000000011",
			"name": "app-nic",
			"description": "primary nic",
			"ip_address": "10.0.0.5",
			"state": "created",
			"type": "regular",
			"primary": true,
			"created_time": "2026-01-02T03:04:05Z",
			"modified_time": "2026-01-02T04:05:06Z",
			"vm": {"id": "00000000-0000-4000-8000-000000000021", "name": "app-vm", "state": "running"},
			"subnet": {"id": "00000000-0000-4000-8000-000000000031", "name": "app-sub", "subnet_address": "10.0.0.0/24", "state": "created", "routed_network": true},
			"floating_ip": {"id": "00000000-0000-4000-8000-000000000041", "name": "app-fip", "ip_address": "198.51.100.10", "state": "in_use"},
			"security_groups": [{"id": "00000000-0000-4000-8000-000000000051", "name": "app-sg", "state": "created"}],
			"allowed_address_pairs": [{"ip_address": "10.0.0.50", "mac_address": "02:00:00:00:00:01"}, {"ip_address": "10.0.1.0/24", "mac_address": "02:00:00:00:00:02"}]
		},
		{
			"id": "00000000-0000-4000-8000-000000000012",
			"name": "free-nic",
			"ip_address": "10.0.0.9",
			"state": "created",
			"type": "regular",
			"primary": false,
			"vm": null,
			"floating_ip": null,
			"subnet": "10.0.0.0/24",
			"security_groups": [],
			"allowed_address_pairs": []
		}
	]`
	var list []*Interface
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		t.Fatalf("unmarshal interfaces: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("got %d interfaces, want 2", len(list))
	}
	attached := list[0]
	if attached.Name != "app-nic" || attached.Description != "primary nic" || attached.IPAddress != "10.0.0.5" ||
		attached.State != "created" || attached.Type != "regular" || attached.Primary == nil || !*attached.Primary ||
		attached.CreatedTime != "2026-01-02T03:04:05Z" || attached.ModifiedTime != "2026-01-02T04:05:06Z" {
		t.Fatalf("attached scalar fields mismatch: %+v", attached)
	}
	if attached.VM == nil || attached.VM.ID != "00000000-0000-4000-8000-000000000021" || attached.VM.Name != "app-vm" || attached.VM.State != "running" {
		t.Fatalf("attached VM mismatch: %+v", attached.VM)
	}
	if attached.Subnet == nil || attached.Subnet.ID != "00000000-0000-4000-8000-000000000031" || attached.Subnet.Address != "10.0.0.0/24" || attached.Subnet.RoutedNetwork == nil || !*attached.Subnet.RoutedNetwork {
		t.Fatalf("attached subnet mismatch: %+v", attached.Subnet)
	}
	if attached.FloatingIP == nil || attached.FloatingIP.Name != "app-fip" || attached.FloatingIP.IPAddress != "198.51.100.10" || attached.FloatingIP.State != "in_use" {
		t.Fatalf("attached floating_ip mismatch: %+v", attached.FloatingIP)
	}
	if len(attached.SecurityGroups) != 1 || attached.SecurityGroups[0].Name != "app-sg" {
		t.Fatalf("attached security_groups mismatch: %+v", attached.SecurityGroups)
	}
	if len(attached.AllowedAddressPairs) != 2 || attached.AllowedAddressPairs[0].IPAddress != "10.0.0.50" || attached.AllowedAddressPairs[0].MACAddress != "02:00:00:00:00:01" ||
		attached.AllowedAddressPairs[1].IPAddress != "10.0.1.0/24" || attached.AllowedAddressPairs[1].MACAddress != "02:00:00:00:00:02" {
		t.Fatalf("attached allowed_address_pairs mismatch: %+v", attached.AllowedAddressPairs)
	}

	free := list[1]
	if free.VM != nil || free.VMUnknown || free.FloatingIP != nil || free.Subnet != nil || free.Primary == nil || *free.Primary {
		t.Fatalf("free interface fields mismatch: vm=%+v vmUnknown=%v fip=%+v subnet=%+v primary=%v", free.VM, free.VMUnknown, free.FloatingIP, free.Subnet, free.Primary)
	}
	if attached.VMUnknown {
		t.Fatalf("attached interface should have VMUnknown=false")
	}

	// Omitted vm field must set VMUnknown=true (distinct from explicit vm:null),
	// while a valid IPv6 CIDR string subnet is accepted and an invalid string
	// subnet is rejected.
	var omittedVM Interface
	if err := json.Unmarshal([]byte(`{"id":"00000000-0000-4000-8000-000000000013","name":"no-vm-nic","ip_address":"10.0.0.10","state":"created","type":"regular","subnet":"2001:db8::/64","security_groups":[]}`), &omittedVM); err != nil {
		t.Fatalf("unmarshal omitted vm + valid IPv6 CIDR subnet: %v", err)
	}
	if omittedVM.VM != nil || !omittedVM.VMUnknown || omittedVM.Subnet != nil {
		t.Fatalf("omitted vm mismatch: vm=%+v vmUnknown=%v subnet=%+v, want vm=nil vmUnknown=true subnet=nil", omittedVM.VM, omittedVM.VMUnknown, omittedVM.Subnet)
	}
}

func TestInterfaceUnmarshal_PrimaryTriStateAndOptionalPairs(t *testing.T) {
	cases := []struct {
		name        string
		raw         string
		wantPrimary *bool
	}{
		{
			name:        "primary omitted stays nil",
			raw:         `{"id":"00000000-0000-4000-8000-000000000011","name":"nic","security_groups":[]}`,
			wantPrimary: nil,
		},
		{
			name:        "primary null stays nil",
			raw:         `{"id":"00000000-0000-4000-8000-000000000011","name":"nic","primary":null,"security_groups":[],"allowed_address_pairs":null}`,
			wantPrimary: nil,
		},
		{
			name:        "primary explicit false",
			raw:         `{"id":"00000000-0000-4000-8000-000000000011","name":"nic","primary":false,"security_groups":[]}`,
			wantPrimary: func() *bool { b := false; return &b }(),
		},
		{
			name:        "primary explicit true",
			raw:         `{"id":"00000000-0000-4000-8000-000000000011","name":"nic","primary":true,"security_groups":[]}`,
			wantPrimary: func() *bool { b := true; return &b }(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var in Interface
			if err := json.Unmarshal([]byte(tc.raw), &in); err != nil {
				t.Fatalf("unexpected unmarshal error: %v", err)
			}
			if tc.wantPrimary == nil {
				if in.Primary != nil {
					t.Fatalf("Primary = %v, want nil", *in.Primary)
				}
			} else if in.Primary == nil || *in.Primary != *tc.wantPrimary {
				t.Fatalf("Primary = %v, want %v", in.Primary, *tc.wantPrimary)
			}
			if len(in.AllowedAddressPairs) != 0 {
				t.Fatalf("AllowedAddressPairs = %+v, want empty", in.AllowedAddressPairs)
			}
		})
	}
}

func TestInterfaceUnmarshal_CorruptVMDoesNotDecodeAsFree(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "numeric vm.name with valid vm.id",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":{"id":"00000000-0000-4000-8000-000000000021","name":123},"security_groups":[]}`,
		},
		{
			name: "non-object non-null vm",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":"00000000-0000-4000-8000-000000000021","security_groups":[]}`,
		},
		{
			name: "vm object with state only and no id",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":{"state":"running"},"security_groups":[]}`,
		},
		{
			name: "empty vm object without id",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":{},"security_groups":[]}`,
		},
		{
			name: "vm object with blank id",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":{"id":"   ","name":"web"},"security_groups":[]}`,
		},
		{
			name: "missing security_groups field",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":{"id":"00000000-0000-4000-8000-000000000021","name":"web"}}`,
		},
		{
			name: "null security_groups field",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":{"id":"00000000-0000-4000-8000-000000000021","name":"web"},"security_groups":null}`,
		},
		{
			name: "non-array security_groups field",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":null,"security_groups":{}}`,
		},
		{
			name: "null entry in security_groups array",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":null,"security_groups":[null]}`,
		},
		{
			name: "empty object in security_groups array",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":{"id":"00000000-0000-4000-8000-000000000021"},"security_groups":[{}]}`,
		},
		{
			name: "security_groups entry with name only and no id",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":{"id":"00000000-0000-4000-8000-000000000021"},"security_groups":[{"name":"web"}]}`,
		},
		{
			name: "security_groups entry with blank id",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":{"id":"00000000-0000-4000-8000-000000000021"},"security_groups":[{"id":"   ","name":"web"}]}`,
		},
		{
			name: "null entry in allowed_address_pairs array",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":null,"security_groups":[],"allowed_address_pairs":[null]}`,
		},
		{
			name: "empty object in allowed_address_pairs array",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":null,"security_groups":[],"allowed_address_pairs":[{}]}`,
		},
		{
			name: "non-array allowed_address_pairs",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":null,"security_groups":[],"allowed_address_pairs":{}}`,
		},
		{
			name: "malformed subnet object",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","subnet":{"id":"00000000-0000-4000-8000-000000000031","routed_network":"yes"},"security_groups":[]}`,
		},
		{
			name: "empty subnet object without id",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","subnet":{},"security_groups":[]}`,
		},
		{
			name: "subnet object with name only and no id",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","subnet":{"name":"app-sub"},"security_groups":[]}`,
		},
		{
			name: "subnet object with malformed id",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","subnet":{"id":"malformed-id","name":"app-sub"},"security_groups":[]}`,
		},
		{
			name: "malformed floating_ip object",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","floating_ip":{"id":42},"security_groups":[]}`,
		},
		{
			name: "empty floating_ip object without id",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","floating_ip":{},"security_groups":[]}`,
		},
		{
			name: "floating_ip object with ip only and no id",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","floating_ip":{"ip_address":"198.51.100.10"},"security_groups":[]}`,
		},
		{
			name: "floating_ip object with malformed id",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","floating_ip":{"id":"malformed-id","ip_address":"198.51.100.10"},"security_groups":[]}`,
		},
		{
			name: "malformed interface id",
			raw:  `{"id":"malformed-id","name":"app-nic","vm":null,"security_groups":[]}`,
		},
		{
			name: "malformed vm id",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":{"id":"malformed-id","name":"web","state":"running"},"security_groups":[]}`,
		},
		{
			name: "malformed security_groups entry id",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":{"id":"00000000-0000-4000-8000-000000000021"},"security_groups":[{"id":"malformed-id","name":"web","state":"created"}]}`,
		},
		{
			name: "security_groups entry missing name",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":{"id":"00000000-0000-4000-8000-000000000021"},"security_groups":[{"id":"00000000-0000-4000-8000-000000000051","state":"created"}]}`,
		},
		{
			name: "security_groups entry missing state",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":{"id":"00000000-0000-4000-8000-000000000021"},"security_groups":[{"id":"00000000-0000-4000-8000-000000000051","name":"web"}]}`,
		},
		{
			name: "security_groups entry with null name",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":{"id":"00000000-0000-4000-8000-000000000021"},"security_groups":[{"id":"00000000-0000-4000-8000-000000000051","name":null,"state":"created"}]}`,
		},
		{
			name: "allowed_address_pairs missing mac_address",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":null,"security_groups":[],"allowed_address_pairs":[{"ip_address":"10.0.1.30"}]}`,
		},
		{
			name: "allowed_address_pairs null mac_address",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":null,"security_groups":[],"allowed_address_pairs":[{"ip_address":"10.0.1.30","mac_address":null}]}`,
		},
		{
			name: "allowed_address_pairs invalid ip_address",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":null,"security_groups":[],"allowed_address_pairs":[{"ip_address":"not-an-ip","mac_address":"02:00:00:00:00:01"}]}`,
		},
		{
			name: "arbitrary non-CIDR string subnet",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":null,"subnet":"not-a-cidr","security_groups":[]}`,
		},
		{
			name: "empty string subnet",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":null,"subnet":"","security_groups":[]}`,
		},
		{
			name: "plain IP without prefix string subnet",
			raw:  `{"id":"00000000-0000-4000-8000-000000000011","name":"app-nic","vm":null,"subnet":"10.0.0.1","security_groups":[]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var in Interface
			if err := json.Unmarshal([]byte(tc.raw), &in); err == nil {
				t.Fatalf("expected unmarshal error for %s, got %+v (vm=%+v)", tc.name, in, in.VM)
			}
		})
	}
}

func TestListInterfaces_MissingTotalOrIDReturnsAPIError(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "missing total",
			body: `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","security_groups":[]}]}`,
		},
		{
			name: "total smaller than items",
			body: `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","security_groups":[]},{"id":"00000000-0000-4000-8000-000000000002","name":"nic-2","security_groups":[]}],"total":1}`,
		},
		{
			name: "item without id",
			body: `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","security_groups":[]},{"name":"no-id","security_groups":[]}],"total":2}`,
		},
		{
			name: "item with blank id",
			body: `{"items":[{"id":"   ","name":"blank-id","security_groups":[]}],"total":1}`,
		},
		{
			name: "corrupt vm.name with valid vm.id",
			body: `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","vm":{"id":"00000000-0000-4000-8000-000000000021","name":123},"security_groups":[]}],"total":1}`,
		},
		{
			name: "incomplete vm object without id",
			body: `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","vm":{"state":"running"},"security_groups":[]}],"total":1}`,
		},
		{
			name: "missing security_groups",
			body: `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","vm":{"id":"00000000-0000-4000-8000-000000000021"}}],"total":1}`,
		},
		{
			name: "null security_groups",
			body: `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","vm":{"id":"00000000-0000-4000-8000-000000000021"},"security_groups":null}],"total":1}`,
		},
		{
			name: "duplicate UUID same page different case",
			body: `{"items":[{"id":"00000000-0000-4000-8000-0000000000ab","name":"nic-1","security_groups":[]},{"id":"00000000-0000-4000-8000-0000000000AB","name":"nic-2","security_groups":[]}],"total":2}`,
		},
		{
			name: "legacy array exact duplicate UUID",
			body: `[{"id":"00000000-0000-4000-8000-0000000000ab","name":"free-nic","vm":null,"security_groups":[]},{"id":"00000000-0000-4000-8000-0000000000ab","name":"attached-nic","vm":{"id":"00000000-0000-4000-8000-000000000021"},"security_groups":[]}]`,
		},
		{
			name: "legacy array case-variant duplicate UUID",
			body: `[{"id":"00000000-0000-4000-8000-0000000000ab","name":"free-nic","vm":null,"security_groups":[]},{"id":"00000000-0000-4000-8000-0000000000AB","name":"attached-nic","vm":{"id":"00000000-0000-4000-8000-000000000021"},"security_groups":[]}]`,
		},
		{
			name: "security_groups empty object entry",
			body: `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","vm":{"id":"00000000-0000-4000-8000-000000000021"},"security_groups":[{}]}],"total":1}`,
		},
		{
			name: "security_groups name-only entry without id",
			body: `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","vm":{"id":"00000000-0000-4000-8000-000000000021"},"security_groups":[{"name":"web"}]}],"total":1}`,
		},
		{
			name: "allowed_address_pairs null element",
			body: `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","security_groups":[],"allowed_address_pairs":[null]}],"total":1}`,
		},
		{
			name: "whitespace-padded duplicate UUID",
			body: `{"items":[{"id":" 00000000-0000-4000-8000-0000000000ab ","name":"nic-1","security_groups":[]},{"id":"00000000-0000-4000-8000-0000000000ab","name":"nic-2","security_groups":[]}],"total":2}`,
		},
		{
			name: "malformed vm.id",
			body: `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","vm":{"id":"malformed-id","name":"web","state":"running"},"security_groups":[]}],"total":1}`,
		},
		{
			name: "malformed security_groups[0].id",
			body: `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","vm":{"id":"00000000-0000-4000-8000-000000000021"},"security_groups":[{"id":"malformed-id","name":"web","state":"created"}]}],"total":1}`,
		},
		{
			name: "security_groups entry missing name and state",
			body: `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","vm":null,"security_groups":[{"id":"00000000-0000-4000-8000-000000000051"}]}],"total":1}`,
		},
		{
			name: "allowed_address_pairs missing mac_address",
			body: `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","security_groups":[],"allowed_address_pairs":[{"ip_address":"10.0.1.30"}]}],"total":1}`,
		},
		{
			name: "empty subnet object without id",
			body: `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","subnet":{},"security_groups":[]}],"total":1}`,
		},
		{
			name: "empty floating_ip object without id",
			body: `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","floating_ip":{},"security_groups":[]}],"total":1}`,
		},
		{
			name: "allowed_address_pairs invalid ip_address",
			body: `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","security_groups":[],"allowed_address_pairs":[{"ip_address":"not-an-ip","mac_address":"02:00:00:00:00:01"}]}],"total":1}`,
		},
		{
			name: "arbitrary non-CIDR string subnet",
			body: `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","vm":null,"subnet":"garbage-subnet","security_groups":[]}],"total":1}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := NewCloudRuAdapter(&http.Client{Transport: ifaceRTFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(tc.body)),
					Request:    req,
				}, nil
			})}, "https://compute.api.cloud.ru")
			a.Backoff = time.Millisecond
			a.SetToken("test-interface-token")

			_, err := a.ListInterfaces(context.Background(), "00000000-0000-4000-8000-000000000001")
			if err == nil {
				t.Fatalf("%s: expected API_ERROR, got nil", tc.name)
			}
			var ce *clierrors.CLIError
			if !errors.As(err, &ce) || ce.Code != clierrors.CodeAPIError {
				t.Fatalf("%s: got error %v, want %s", tc.name, err, clierrors.CodeAPIError)
			}
		})
	}
}

type ifaceRTFunc func(*http.Request) (*http.Response, error)

func (f ifaceRTFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestListInterfaces_FilteredWindows(t *testing.T) {
	type reply struct {
		offset string
		body   string
	}
	rows := func(first, count int) string {
		items := make([]string, count)
		for i := range items {
			items[i] = fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d","security_groups":[]}`, first+i)
		}
		return "[" + strings.Join(items, ",") + "]"
	}
	page := func(offset, limit, total, first, count int) reply {
		return reply{fmt.Sprint(offset), fmt.Sprintf(`{"offset":%d,"limit":%d,"total":%d,"items":%s}`, offset, limit, total, rows(first, count))}
	}
	persistentDrift := func(pages ...reply) []reply {
		return slices.Repeat(pages, 3)
	}
	first := page(0, 100, 123, 1, 94)
	single := page(0, 100, 5, 1, 1)
	for _, tc := range []struct {
		name    string
		replies []reply
		want    int // -1 means no partial result and API_ERROR
	}{
		{"one window", []reply{page(0, 100, 23, 1, 17), page(23, 100, 23, 0, 0)}, 17},
		{"two windows", []reply{first, page(100, 100, 123, 95, 21), page(123, 100, 123, 0, 0)}, 115},
		{"server caps limit", []reply{page(0, 50, 55, 1, 48), page(50, 50, 55, 49, 5), page(55, 50, 55, 0, 0)}, 53},
		{"all rows visible", []reply{page(0, 100, 5, 1, 5)}, 5},
		{"empty before total", persistentDrift(page(0, 100, 5, 0, 0)), -1},
		{"empty second window", persistentDrift(first, page(100, 100, 123, 0, 0)), -1},
		{"repeated whole page", []reply{page(0, 100, 150, 1, 100), page(100, 100, 150, 1, 100)}, -1},
		{"repeated visible rows", []reply{first, page(100, 100, 123, 1, 21)}, -1},
		{"partial overlap", persistentDrift(first, page(100, 100, 123, 94, 21)), -1},
		{"total changed", persistentDrift(first, page(100, 100, 124, 95, 21)), -1},
		{"wrong offset", []reply{first, {"100", page(94, 100, 123, 95, 21).body}}, -1},
		{"missing total", []reply{first, {"100", `{"offset":100,"limit":100,"items":` + rows(95, 1) + `}`}}, -1},
		{"missing offset", []reply{first, {"100", `{"total":123,"limit":100,"items":` + rows(95, 1) + `}`}}, -1},
		{"missing limit", []reply{first, {"100", `{"total":123,"offset":100,"items":` + rows(95, 1) + `}`}}, -1},
		{"more rows than limit", []reply{page(0, 1, 2, 1, 2)}, -1},
		{"unconfirmed window", persistentDrift(reply{"0", `{"items":` + rows(1, 1) + `,"total":5}`}, reply{"1", `{"items":[],"total":5}`}), -1},
		{"rows beyond total", persistentDrift(single, page(5, 100, 5, 2, 1)), -1},
		{"total changed at boundary", persistentDrift(single, page(5, 100, 6, 0, 0)), -1},
		{"error at boundary", []reply{single, {"5", `{"items":[],"offset":5,"limit":100,"total":5,"error":"unavailable"}`}}, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			a := NewCloudRuAdapter(&http.Client{Transport: ifaceRTFunc(func(req *http.Request) (*http.Response, error) {
				q := req.URL.Query()
				offset := q.Get("offset")
				if offset == "" {
					offset = "0"
				}
				if calls >= len(tc.replies) || offset != tc.replies[calls].offset || q.Get("limit") != "100" || q.Get("project_id") != "project" {
					t.Fatalf("unexpected request %d: %s", calls+1, req.URL)
				}
				body := tc.replies[calls].body
				calls++
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}, "https://compute.api.cloud.ru")
			a.Backoff = time.Millisecond
			got, err := a.ListInterfaces(t.Context(), "project")
			if calls != len(tc.replies) {
				t.Fatalf("read %d of %d pages: %v", calls, len(tc.replies), err)
			}
			if tc.want < 0 {
				if got != nil || clierrors.Reason(err) != clierrors.CodeAPIError || !IsIncompleteList(err) {
					t.Fatalf("got %d rows, %v, want nil and incomplete list API_ERROR", len(got), err)
				}
				return
			}
			if err != nil || len(got) != tc.want {
				t.Fatalf("got %d rows, %v, want %d", len(got), err, tc.want)
			}
			for i, in := range got {
				if in.ID != fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1) {
					t.Fatalf("unexpected interface %d: %s", i, in.ID)
				}
			}
		})
	}
}

func TestListInterfaces_InvalidLimit(t *testing.T) {
	for _, limit := range []string{`null`, `-1`, `0`, `101`, `1.5`, `"100"`, `100,"Limit":100`} {
		srv, a := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"items":[],"offset":0,"total":0,"limit":%s}`, limit)
		})
		got, err := a.ListInterfaces(t.Context(), "project")
		srv.Close()
		if got != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
			t.Errorf("limit=%s: got %d rows, %v, want nil and API_ERROR", limit, len(got), err)
		}
	}
}

func TestSecurityGroups_ExplicitLimitStillRequiresAllRows(t *testing.T) {
	srv, a := setupTestServer(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") == "" {
			io.WriteString(w, `{"items":[{"id":"group"}],"limit":100,"offset":0,"total":5}`)
			return
		}
		if offset := r.URL.Query().Get("offset"); offset != "1" {
			t.Errorf("offset=%q, want 1", offset)
		}
		io.WriteString(w, `{"items":[],"limit":100,"offset":1,"total":5}`)
	})
	defer srv.Close()
	if got, err := a.ListSecurityGroups(t.Context(), "project"); got != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
		t.Errorf("got %d groups, %v, want nil and API_ERROR", len(got), err)
	}
}

func TestListInterfaces_PaginationCompleteAndTruncatedError(t *testing.T) {
	t.Run("paginates all pages", func(t *testing.T) {
		a := NewCloudRuAdapter(&http.Client{Transport: ifaceRTFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/api/v1/interfaces" {
				return nil, fmt.Errorf("unexpected path %s", req.URL.Path)
			}
			offset := req.URL.Query().Get("offset")
			var items []string
			switch offset {
			case "", "0":
				for i := range 100 {
					items = append(items, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d","name":"nic-%d","security_groups":[]}`, i+1, i+1))
				}
			case "100":
				for i := 100; i < 103; i++ {
					items = append(items, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d","name":"nic-%d","security_groups":[]}`, i+1, i+1))
				}
			default:
				return nil, fmt.Errorf("unexpected offset %q", offset)
			}
			body := fmt.Sprintf(`{"items":[%s],"total":103}`, strings.Join(items, ","))
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		})}, "https://compute.api.cloud.ru")
		a.SetToken("test-interface-token")

		got, err := a.ListInterfaces(context.Background(), "00000000-0000-4000-8000-000000000001")
		if err != nil {
			t.Fatalf("ListInterfaces failed: %v", err)
		}
		if len(got) != 103 {
			t.Fatalf("got %d interfaces, want 103", len(got))
		}
	})

	t.Run("truncated page before total returns error", func(t *testing.T) {
		a := NewCloudRuAdapter(&http.Client{Transport: ifaceRTFunc(func(req *http.Request) (*http.Response, error) {
			offset := req.URL.Query().Get("offset")
			var body string
			if offset == "" || offset == "0" {
				body = `{"items":[{"id":"00000000-0000-4000-8000-000000000001","name":"nic-1","security_groups":[]}],"total":5}`
			} else {
				body = `{"items":[],"total":5}`
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		})}, "https://compute.api.cloud.ru")
		a.Backoff = time.Millisecond
		a.SetToken("test-interface-token")

		_, err := a.ListInterfaces(context.Background(), "00000000-0000-4000-8000-000000000001")
		if err == nil {
			t.Fatal("expected pagination error on truncated response, got nil")
		}
	})

	t.Run("duplicate UUID across pages in different case returns error", func(t *testing.T) {
		var calls int
		a := NewCloudRuAdapter(&http.Client{Transport: ifaceRTFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			offset := req.URL.Query().Get("offset")
			var body string
			if offset == "" || offset == "0" {
				body = `{"items":[{"id":"00000000-0000-4000-8000-0000000000ab","name":"nic-lower","security_groups":[]}],"total":2}`
			} else {
				body = `{"items":[{"id":"00000000-0000-4000-8000-0000000000AB","name":"nic-upper","security_groups":[]}],"total":2}`
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		})}, "https://compute.api.cloud.ru")
		a.SetToken("test-interface-token")

		_, err := a.ListInterfaces(context.Background(), "00000000-0000-4000-8000-000000000001")
		if err == nil {
			t.Fatal("expected pagination error on case-variant duplicate UUID across pages, got nil")
		}
		if calls != 2 {
			t.Fatalf("expected 2 page requests, got %d", calls)
		}
	})

	t.Run("legacy standalone array with distinct UUIDs succeeds", func(t *testing.T) {
		a := NewCloudRuAdapter(&http.Client{Transport: ifaceRTFunc(func(req *http.Request) (*http.Response, error) {
			body := `[{"id":"00000000-0000-4000-8000-0000000000ab","name":"nic-1","vm":null,"security_groups":[]},{"id":"00000000-0000-4000-8000-0000000000cd","name":"nic-2","vm":{"id":"00000000-0000-4000-8000-000000000021"},"security_groups":[]}]`
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		})}, "https://compute.api.cloud.ru")
		a.SetToken("test-interface-token")

		got, err := a.ListInterfaces(context.Background(), "00000000-0000-4000-8000-000000000001")
		if err != nil {
			t.Fatalf("expected legacy array with distinct UUIDs to succeed, got %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("got %d interfaces, want 2", len(got))
		}
	})

	t.Run("trims surrounding whitespace on interface ID consistently", func(t *testing.T) {
		a := NewCloudRuAdapter(&http.Client{Transport: ifaceRTFunc(func(req *http.Request) (*http.Response, error) {
			body := `{"items":[{"id":"  00000000-0000-4000-8000-0000000000ab  ","name":"nic-1","vm":null,"security_groups":[]}],"total":1}`
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		})}, "https://compute.api.cloud.ru")
		a.SetToken("test-interface-token")

		got, err := a.ListInterfaces(context.Background(), "00000000-0000-4000-8000-000000000001")
		if err != nil {
			t.Fatalf("ListInterfaces failed: %v", err)
		}
		if len(got) != 1 || got[0].ID != "00000000-0000-4000-8000-0000000000ab" {
			t.Fatalf("got %+v, want trimmed ID", got)
		}
	})

	t.Run("context canceled between pages returns canceled error without partial list", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var calls int
		a := NewCloudRuAdapter(&http.Client{Transport: ifaceRTFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			if err := req.Context().Err(); err != nil {
				return nil, err
			}
			offset := req.URL.Query().Get("offset")
			if offset != "" && offset != "0" {
				t.Fatalf("unexpected second page request with offset %q after cancel", offset)
			}
			var items []string
			for i := range 100 {
				items = append(items, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d","name":"nic-%d","ip_address":"10.0.0.%d","state":"created","type":"regular","vm":null,"security_groups":[]}`, i+1, i+1, (i%200)+1))
			}
			cancel()
			body := fmt.Sprintf(`{"items":[%s],"total":105}`, strings.Join(items, ","))
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		})}, "https://compute.api.cloud.ru")
		a.SetToken("test-interface-token")

		got, err := a.ListInterfaces(ctx, "00000000-0000-4000-8000-000000000001")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ListInterfaces canceled between pages: err=%v, want context.Canceled", err)
		}
		if got != nil {
			t.Fatalf("ListInterfaces canceled between pages returned partial list len=%d", len(got))
		}
		if calls != 1 {
			t.Fatalf("ListInterfaces canceled between pages made %d calls, want 1", calls)
		}
	})
}

func TestListInterfaces_CloudErrors(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		netErr   error
		wantCode string
	}{
		{"401", http.StatusUnauthorized, nil, clierrors.CodeAuthExpired},
		{"403", http.StatusForbidden, nil, clierrors.CodeAuthFailed},
		{"429", http.StatusTooManyRequests, nil, clierrors.CodeAPIRateLimited},
		{"500", http.StatusInternalServerError, nil, clierrors.CodeAPIError},
		{"timeout", 0, context.DeadlineExceeded, clierrors.CodeAPIUnreachable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := NewCloudRuAdapter(&http.Client{Transport: ifaceRTFunc(func(req *http.Request) (*http.Response, error) {
				if tc.netErr != nil {
					return nil, tc.netErr
				}
				return &http.Response{
					StatusCode: tc.status,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"message":"cloud failure"}`)),
					Request:    req,
				}, nil
			})}, "https://compute.api.cloud.ru")
			a.SetToken("test-interface-token")
			a.Backoff = time.Millisecond

			_, err := a.ListInterfaces(context.Background(), "00000000-0000-4000-8000-000000000001")
			if err == nil {
				t.Fatalf("%s: expected error, got nil", tc.name)
			}
			var ce *clierrors.CLIError
			if !errors.As(err, &ce) || ce.Code != tc.wantCode {
				t.Fatalf("%s: got error %v, want code %s", tc.name, err, tc.wantCode)
			}
		})
	}
}

func TestVMDetailUnmarshal_InterfacesPresence(t *testing.T) {
	t.Run("omitted_sets_unknown", func(t *testing.T) {
		var vm VMDetail
		if err := json.Unmarshal([]byte(`{"id":"00000000-0000-4000-8000-000000000021","name":"web","state":"running"}`), &vm); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !vm.InterfacesUnknown || vm.Interfaces != nil {
			t.Fatalf("got InterfacesUnknown=%v Interfaces=%#v, want true and nil", vm.InterfacesUnknown, vm.Interfaces)
		}
	})
	t.Run("null_sets_unknown", func(t *testing.T) {
		var vm VMDetail
		if err := json.Unmarshal([]byte(`{"id":"00000000-0000-4000-8000-000000000021","name":"web","state":"running","interfaces":null}`), &vm); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !vm.InterfacesUnknown || vm.Interfaces != nil {
			t.Fatalf("got InterfacesUnknown=%v Interfaces=%#v, want true and nil", vm.InterfacesUnknown, vm.Interfaces)
		}
	})
	t.Run("explicit_empty_array_is_known_empty", func(t *testing.T) {
		var vm VMDetail
		if err := json.Unmarshal([]byte(`{"id":"00000000-0000-4000-8000-000000000021","name":"web","state":"running","interfaces":[]}`), &vm); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if vm.InterfacesUnknown || vm.Interfaces == nil || len(vm.Interfaces) != 0 {
			t.Fatalf("got InterfacesUnknown=%v Interfaces=%#v, want false and empty non-nil slice", vm.InterfacesUnknown, vm.Interfaces)
		}
	})
	t.Run("explicit_nonempty_array", func(t *testing.T) {
		var vm VMDetail
		if err := json.Unmarshal([]byte(`{"id":"00000000-0000-4000-8000-000000000021","name":"web","state":"running","interfaces":[{"id":"00000000-0000-4000-8000-000000000011","name":"nic-1","primary":true}]}`), &vm); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if vm.InterfacesUnknown || len(vm.Interfaces) != 1 || vm.Interfaces[0].ID != "00000000-0000-4000-8000-000000000011" || !vm.Interfaces[0].Primary {
			t.Fatalf("got InterfacesUnknown=%v Interfaces=%#v", vm.InterfacesUnknown, vm.Interfaces)
		}
	})
	t.Run("invalid_type_errors", func(t *testing.T) {
		var vm VMDetail
		if err := json.Unmarshal([]byte(`{"id":"00000000-0000-4000-8000-000000000021","interfaces":{}}`), &vm); err == nil {
			t.Fatalf("expected error for object interfaces, got nil")
		}
	})
}

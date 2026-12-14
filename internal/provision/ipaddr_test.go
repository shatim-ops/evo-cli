// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestClassifyIPAndCompare(t *testing.T) {
	classifyCases := []struct {
		name         string
		raw          string
		wantKind     IPKind
		wantCanon    string
		wantExt      bool
		wantExtOrUnk bool
	}{
		{"empty", "", IPEmpty, "", false, false},
		{"whitespace only", " \t\n ", IPEmpty, "", false, false},
		{"external IPv4", "203.0.113.5", IPExternal, "203.0.113.5", true, true},
		{"external IPv4 with whitespace", "  203.0.113.5 \t", IPExternal, "203.0.113.5", true, true},
		{"external IPv4-mapped IPv6", "::ffff:203.0.113.5", IPExternal, "203.0.113.5", true, true},
		{"external IPv4-mapped IPv6 padded", " ::ffff:203.0.113.5 ", IPExternal, "203.0.113.5", true, true},
		{"private RFC1918", "10.0.0.5", IPPrivate, "10.0.0.5", false, false},
		{"private IPv4-mapped IPv6", "::ffff:10.0.0.5", IPPrivate, "10.0.0.5", false, false},
		{"loopback", "127.0.0.1", IPPrivate, "127.0.0.1", false, false},
		{"invalid non-empty", "not-an-ip", IPInvalid, "not-an-ip", false, true},
		{"invalid with whitespace", " 203.0.113.5\nextra ", IPInvalid, "203.0.113.5\nextra", false, true},
	}
	for _, tc := range classifyCases {
		t.Run(tc.name, func(t *testing.T) {
			kind, canon, _ := ClassifyIP(tc.raw)
			if kind != tc.wantKind || canon != tc.wantCanon {
				t.Errorf("ClassifyIP(%q) = (%v, %q), want (%v, %q)", tc.raw, kind, canon, tc.wantKind, tc.wantCanon)
			}
			if got := IsExternalIP(tc.raw); got != tc.wantExt {
				t.Errorf("IsExternalIP(%q) = %v, want %v", tc.raw, got, tc.wantExt)
			}
			if got := IsExternalOrUnknownIP(tc.raw); got != tc.wantExtOrUnk {
				t.Errorf("IsExternalOrUnknownIP(%q) = %v, want %v", tc.raw, got, tc.wantExtOrUnk)
			}
		})
	}

	compareCases := []struct {
		name    string
		a, b    string
		sameIP  bool
		sameExt bool
	}{
		{"IPv4 equals IPv4-mapped IPv6", "203.0.113.5", " ::ffff:203.0.113.5 ", true, true},
		{"private IPv4 equals private IPv4-mapped IPv6", "10.0.0.5", "::ffff:10.0.0.5", true, false},
		{"private never matches SameExternalIP", "10.0.0.5", "10.0.0.5", true, false},
		{"empty and whitespace", "", "   ", false, false},
		{"invalid identical strings never match", "bad-ip", "bad-ip", false, false},
		{"different external IPs", "203.0.113.5", "203.0.113.6", false, false},
	}
	sameIP := func(a, b string) bool {
		ka, _, pa := ClassifyIP(a)
		kb, _, pb := ClassifyIP(b)
		return (ka == IPExternal || ka == IPPrivate) && (kb == IPExternal || kb == IPPrivate) && pa == pb
	}
	for _, tc := range compareCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sameIP(tc.a, tc.b); got != tc.sameIP {
				t.Errorf("sameIP(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.sameIP)
			}
			if got := SameExternalIP(tc.a, tc.b); got != tc.sameExt {
				t.Errorf("SameExternalIP(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.sameExt)
			}
		})
	}
}

func TestVMExternalAddresses_IndependentSourcesAndMultiInterfaces(t *testing.T) {
	cases := []struct {
		name        string
		vm          VM
		wantExt     []string
		wantUnknown []string
		wantIfFIPs  int
	}{
		{
			name:    "private FloatingIP does not hide external PublicIP",
			vm:      VM{FloatingIP: "10.0.0.5", PublicIP: " ::ffff:203.0.113.7 "},
			wantExt: []string{"203.0.113.7"},
		},
		{
			name:        "invalid FloatingIP does not hide external PublicIP",
			vm:          VM{FloatingIP: "malformed-ip", PublicIP: "203.0.113.8"},
			wantExt:     []string{"203.0.113.8"},
			wantUnknown: []string{"malformed-ip"},
		},
		{
			name:    "whitespace FloatingIP falls through to PublicIP",
			vm:      VM{FloatingIP: "   ", PublicIP: "203.0.113.9"},
			wantExt: []string{"203.0.113.9"},
		},
		{
			name: "multiple interfaces with distinct floating IPs",
			vm: VM{
				InterfaceFloatingIPs: []IfaceFloatingIP{
					{ID: "fip-a", IPAddress: " 203.0.113.10 "},
					{ID: "fip-b", IPAddress: "::ffff:203.0.113.20"},
				},
			},
			wantExt:    []string{"203.0.113.10", "203.0.113.20"},
			wantIfFIPs: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := tc.vm.ExternalAddresses()
			if !slices.Equal(info.ExternalIPs, tc.wantExt) {
				t.Errorf("ExternalIPs = %v, want %v", info.ExternalIPs, tc.wantExt)
			}
			if !slices.Equal(info.UnknownIPs, tc.wantUnknown) {
				t.Errorf("UnknownIPs = %v, want %v", info.UnknownIPs, tc.wantUnknown)
			}
			if len(info.IfaceFIPs) != tc.wantIfFIPs {
				t.Errorf("len(IfaceFIPs) = %d, want %d", len(info.IfaceFIPs), tc.wantIfFIPs)
			}
		})
	}

	t.Run("UnmarshalJSON preserves all interface floating IPs and IDs", func(t *testing.T) {
		raw := `{
			"id":"vm-1",
			"name":"multi",
			"interfaces":[
				{"id":"if-1","type":"regular","floating_ip":{"id":"fip-a","ip_address":"203.0.113.10"}},
				{"id":"if-2","type":"regular","floating_ip":{"id":"fip-b","ip_address":"203.0.113.20"}}
			]
		}`
		var vm VM
		if err := json.Unmarshal([]byte(raw), &vm); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(vm.InterfaceIDs, []string{"if-1", "if-2"}) {
			t.Errorf("InterfaceIDs = %v, want [if-1 if-2]", vm.InterfaceIDs)
		}
		if len(vm.InterfaceFloatingIPs) != 2 || vm.InterfaceFloatingIPs[0].ID != "fip-a" || vm.InterfaceFloatingIPs[1].ID != "fip-b" {
			t.Errorf("InterfaceFloatingIPs = %+v, want fip-a and fip-b", vm.InterfaceFloatingIPs)
		}
		info := vm.ExternalAddresses()
		if !slices.Equal(info.ExternalIPs, []string{"203.0.113.10", "203.0.113.20"}) {
			t.Errorf("ExternalIPs = %v, want [203.0.113.10 203.0.113.20]", info.ExternalIPs)
		}
	})
}

func TestFloatingIPBindingParsing(t *testing.T) {
	cases := []struct {
		name      string
		raw       json.RawMessage
		wantID    string
		wantState RefState
	}{
		{"empty", nil, "", RefEmpty},
		{"null", json.RawMessage(`null`), "", RefEmpty},
		{"empty object", json.RawMessage(`{}`), "", RefEmpty},
		{"object with id", json.RawMessage(`{"id":" vm-1 "}`), "vm-1", RefID},
		{"string id", json.RawMessage(`" vm-2 "`), "vm-2", RefID},
		{"object without id is unknown", json.RawMessage(`{"name":"vm-1"}`), "", RefUnknown},
		{"blank id in object is unknown", json.RawMessage(`{"id":"   "}`), "", RefUnknown},
		{"numeric shape is unknown", json.RawMessage(`123`), "", RefUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, st := ParseRawID(tc.raw)
			if id != tc.wantID || st != tc.wantState {
				t.Errorf("ParseRawID(%s) = (%q, %v), want (%q, %v)", string(tc.raw), id, st, tc.wantID, tc.wantState)
			}
		})
	}

	t.Run("BoundToAny does not match object name field", func(t *testing.T) {
		f := FloatingIP{ID: "fip-1", VM: json.RawMessage(`{"id":"other-vm","name":"vm-1"}`)}
		if f.BoundToAny("vm-1") {
			t.Errorf("BoundToAny falsely matched VM name instead of ID")
		}
		if !f.BoundToOtherVM("vm-1") {
			t.Errorf("BoundToOtherVM should be true for id=other-vm")
		}
	})
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package sgrules

import (
	"fmt"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/provision"
)

// «The internet» is a threshold, not two literals: a refusal that advises
// to narrow the source is passed with 0.0.0.0/1 and 128.0.0.0/1 otherwise
// («Риск», conclusion 146, У1).
func TestInternet_IsAThresholdNotTwoLiterals(t *testing.T) {
	for cidr, want := range map[string]bool{
		"0.0.0.0/0": true, "0.0.0.0/1": true, "128.0.0.0/1": true, "64.0.0.0/2": true, "8.0.0.0/7": true,
		"10.0.0.0/7": true, // not wholly private
		"::/0":       true, "::/1": true, "2000::/3": true, "2001::/16": true,
		"10.0.0.0/8": false, "203.0.113.0/24": false, "8.0.0.0/8": false, "203.0.113.7/32": false,
		"172.16.0.0/12": false, "192.168.0.0/16": false,
		"fc00::/7": false, "fd00::/8": false, "fe80::/10": false, "2001:db8::/32": false,
		"203.0.113.7": false, "": false, "not a cidr": false,
		// IPv4 written as IPv6 is the IPv4 prefix it is; an IPv6 prefix that
		// holds that whole range holds every IPv4 address.
		"::ffff:0.0.0.0/96": true, "::ffff:0:0/96": true, "::ffff:0:0/97": true, "::ffff:128.0.0.0/97": true,
		"::ffff:0:0/90": true, "::ffff:8.0.0.0/103": true,
		"::ffff:10.0.0.0/104": false, "::ffff:203.0.113.0/120": false, "::ffff:8.0.0.0/104": false,
	} {
		if got := Internet(cidr); got != want {
			t.Errorf("Internet(%q) = %v, want %v", cidr, got, want)
		}
	}
}

func TestUse_SharedByDefaultFlagOrByCount(t *testing.T) {
	iface := func(vm, group string) *provision.Interface {
		return &provision.Interface{ID: "if-" + vm, VM: &provision.InterfaceVM{ID: "id-" + vm, Name: vm},
			SecurityGroups: []provision.InterfaceGroup{{ID: group}}}
	}
	own := &provision.SecurityGroup{ID: "g-own", Name: "own"}
	zone := &provision.SecurityGroup{ID: "g-zone", Name: "zone", Default: true}
	// A group of its own with one interface is not shared; with two it is.
	if u := Use(own, []*provision.Interface{iface("a", "g-own"), iface("b", "g-zone")}, true); u.Shared || !u.Counted || u.Interfaces != 1 || len(u.VMs) != 1 || u.VMs[0] != "a" {
		t.Errorf("one interface in its own group: %+v", u)
	}
	if u := Use(own, []*provision.Interface{iface("a", "g-own"), iface("b", "g-own")}, true); !u.Shared || u.Interfaces != 2 {
		t.Errorf("two interfaces in a group: %+v", u)
	}
	// The zone's default group is shared whatever is in it.
	if u := Use(zone, nil, true); !u.Shared || u.Interfaces != 0 {
		t.Errorf("the zone's default group, empty: %+v", u)
	}
	// Interfaces unread: a group the API says has interfaces counts as
	// shared — a failed read does not lift the rule (У3).
	if u := Use(&provision.SecurityGroup{ID: "g", HasInterfaces: true}, nil, false); !u.Shared || u.Counted {
		t.Errorf("interfaces unread, has_interfaces: %+v", u)
	}
	if u := Use(&provision.SecurityGroup{ID: "g"}, nil, false); u.Shared {
		t.Errorf("interfaces unread, no interfaces by the API: %+v", u)
	}
	// More VMs than a preview names.
	var many []*provision.Interface
	for i := 0; i < MaxVMsNamed+3; i++ {
		many = append(many, iface(fmt.Sprintf("vm-%02d", i), "g-own"))
	}
	if u := Use(own, many, true); len(u.VMs) != MaxVMsNamed || u.MoreVMs != 3 || u.Interfaces != MaxVMsNamed+3 {
		t.Errorf("many VMs: %+v", u)
	}
}

func TestUse_SharedCaseInsensitiveGroupUUID(t *testing.T) {
	const sgLower = "00000000-0000-4000-8000-00000000aa01"
	group := &provision.SecurityGroup{ID: sgLower, Name: "app-sg"}
	ifaces := []*provision.Interface{
		{
			ID:             "00000000-0000-4000-8000-00000000bb01",
			VM:             &provision.InterfaceVM{ID: "00000000-0000-4000-8000-00000000cc01", Name: "web-1"},
			SecurityGroups: []provision.InterfaceGroup{{ID: sgLower, Name: "app-sg", State: "created"}},
		},
		{
			ID:             "00000000-0000-4000-8000-00000000bb02",
			VM:             &provision.InterfaceVM{ID: "00000000-0000-4000-8000-00000000cc02", Name: "web-2"},
			SecurityGroups: []provision.InterfaceGroup{{ID: " " + "00000000-0000-4000-8000-00000000AA01" + " ", Name: "app-sg", State: "created"}},
		},
	}
	u := Use(group, ifaces, true)
	if !u.Shared || !u.Counted || u.Interfaces != 2 || len(u.VMs) != 2 {
		t.Fatalf("Use with mixed-case group UUIDs = %+v, want shared=true counted=true interfaces=2 vms=2", u)
	}
}

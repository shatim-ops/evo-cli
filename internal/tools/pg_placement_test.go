// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"testing"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func TestPGSubnetPlacementKeepsPartialReferences(t *testing.T) {
	for _, tc := range []struct {
		name         string
		id, zoneName string
		listed       bool
		want         deployplan.RefSpec
	}{
		{"zone catalogue supplies name", "az", "", true, deployplan.RefSpec{ID: "az", Name: "zone"}},
		{"zone catalogue supplies ID", "", "zone", true, deployplan.RefSpec{ID: "az", Name: "zone"}},
		{"only zone ID", "az", "", false, deployplan.RefSpec{ID: "az"}},
		{"only zone name", "", "zone", false, deployplan.RefSpec{Name: "zone"}},
		{"no zone reference", "", "", true, deployplan.RefSpec{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := zoneCloud{subnets: []*provision.Subnet{{ID: "subnet", Name: "app",
				AvailabilityZoneID: tc.id, AvailabilityZoneName: tc.zoneName}}}
			if tc.listed {
				cloud.zones = []*provision.AvailabilityZone{{ID: "az", Name: "zone"}}
			}
			p := pgProjectNetwork(t.Context(), cloud, "project").placement("subnet")
			got := deployplan.RefSpec{}
			if p.Zone != nil {
				got = *p.Zone
			}
			incomplete := tc.want.ID == "" || tc.want.Name == ""
			if p.ID != "subnet" || p.Name != "app" || got != tc.want || (p.Note != "") != incomplete {
				t.Fatalf("placement = %+v, zone = %+v, want zone %+v, incomplete %t", p, got, tc.want, incomplete)
			}
		})
	}
}

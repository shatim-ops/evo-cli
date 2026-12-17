// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package floatingip

import (
	"encoding/json"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/provision"
)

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

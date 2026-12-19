// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/provision"
)

// Opaque non-UUID floating IP IDs that differ only by ASCII case
// must remain distinct across DedupFloatingIPs, PriorRetainedFIP, and
// FindRetainedFloatingIPWithOptions, while standard hyphenated UUIDs continue
// to match case-insensitively and preserve their original serialized casing.
func TestOpaqueFloatingIPIDs_PreserveCaseSensitivity(t *testing.T) {
	const (
		opaqueUpper = "fip-Opaque-Alpha"
		opaqueLower = "fip-opaque-alpha"
		uuidUpper   = "00000019-AAAA-4AAA-8AAA-000000000001"
		uuidLower   = "00000019-aaaa-4aaa-8aaa-000000000001"
		vmID        = "00000019-bbbb-4bbb-8bbb-000000000002"
	)

	t.Run("DedupFloatingIPs keeps distinct opaque IDs and folds UUIDs", func(t *testing.T) {
		dedup := DedupFloatingIPs([]*provision.FloatingIP{
			{ID: opaqueUpper, IPAddress: "198.51.100.10"},
			{ID: opaqueLower, IPAddress: "198.51.100.11"},
			{ID: uuidUpper, IPAddress: "198.51.100.12"},
			{ID: uuidLower, IPAddress: "198.51.100.12"},
		})
		if len(dedup) != 3 {
			t.Fatalf("DedupFloatingIPs len = %d, want 3: %+v", len(dedup), dedup)
		}
		got := []string{dedup[0].ID, dedup[1].ID, dedup[2].ID}
		if !slices.Equal(got, []string{opaqueUpper, opaqueLower, uuidUpper}) {
			t.Fatalf("DedupFloatingIPs IDs = %v, want [%s %s %s]", got, opaqueUpper, opaqueLower, uuidUpper)
		}
	})

	t.Run("PriorRetainedFIP Merge and UnresolvedExcluding preserve opaque case", func(t *testing.T) {
		merged := (PriorRetainedFIP{Retained: true, IDs: []string{opaqueUpper}}).
			Merge(PriorRetainedFIP{Retained: true, IDs: []string{opaqueLower}})
		if !slices.Equal(merged.IDs, []string{opaqueUpper, opaqueLower}) {
			t.Fatalf("Merge opaque IDs = %v, want both kept", merged.IDs)
		}
		left := merged.UnresolvedExcluding(opaqueUpper)
		if !left.Retained || !slices.Equal(left.IDs, []string{opaqueLower}) {
			t.Fatalf("UnresolvedExcluding(%s) = %+v, want [%s]", opaqueUpper, left, opaqueLower)
		}

		uuidMerged := (PriorRetainedFIP{Retained: true, IDs: []string{uuidUpper}}).
			Merge(PriorRetainedFIP{Retained: true, IDs: []string{uuidLower}})
		if !slices.Equal(uuidMerged.IDs, []string{uuidUpper}) {
			t.Fatalf("Merge UUID IDs = %v, want [%s]", uuidMerged.IDs, uuidUpper)
		}
		if after := uuidMerged.UnresolvedExcluding(uuidLower); after.Retained {
			t.Fatalf("UnresolvedExcluding(lower UUID) should clear upper UUID, got %+v", after)
		}
	})

	t.Run("FindRetainedFloatingIPWithOptions keeps both opaque IDs distinct", func(t *testing.T) {
		target := &provision.VM{ID: vmID, Name: "web"}
		fips := []*provision.FloatingIP{
			{ID: opaqueUpper, IPAddress: "198.51.100.20", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			{ID: opaqueLower, IPAddress: "198.51.100.21", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
		}
		check := FindRetainedFloatingIPWithOptions(context.Background(), nil, "proj-1", target,
			func() ([]*provision.FloatingIP, error) { return fips, nil },
			RetainedFloatingIPOptions{ReleaseIDs: []string{opaqueUpper}},
		)
		prior := check.ToPrior()
		if !prior.Retained || !slices.Equal(prior.IDs, []string{opaqueLower}) {
			t.Fatalf("FindRetainedFloatingIPWithOptions releasing %s must retain %s, got %+v", opaqueUpper, opaqueLower, prior)
		}
	})
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package projectscope

import "testing"

func TestPolicyCopiesAndCanonicalizesMembership(t *testing.T) {
	const project = "00000000-0000-4000-8000-00000000aabb"
	source := []string{" 00000000-0000-4000-8000-00000000AABB ", "CaseSensitive"}
	p := New(source)
	source[1] = "different"
	if p.First() != project || !p.Allows(project) || !p.Allows(" CaseSensitive ") {
		t.Fatal("configured projects did not survive canonicalization")
	}
	for _, id := range []string{"", "different", "casesensitive"} {
		if p.Allows(id) {
			t.Errorf("unexpected project admitted: %q", id)
		}
	}
	if !(Policy{}).Allows("") || !New([]string{""}).Bound() || New([]string{""}).Allows("") {
		t.Fatal("an empty configured member must not grant access")
	}
}

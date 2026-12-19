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

func TestCanonicalResourceIDKeyAndSameResourceID(t *testing.T) {
	const (
		uuidLower = "00000019-abcd-4111-8111-00000000081a"
		uuidUpper = "00000019-ABCD-4111-8111-00000000081A"
	)
	if got := CanonicalResourceIDKey(" " + uuidUpper + " "); got != uuidLower {
		t.Fatalf("CanonicalResourceIDKey(uuidUpper) = %q, want %q", got, uuidLower)
	}
	if got := CanonicalResourceIDKey("S3/Key-Case"); got != "S3/Key-Case" {
		t.Fatalf("CanonicalResourceIDKey(non-UUID) = %q, want case-preserved", got)
	}
	if !SameResourceID(uuidLower, uuidUpper) {
		t.Fatal("SameResourceID must match UUIDs regardless of case")
	}
	if SameResourceID("S3/Key-Case", "s3/key-case") {
		t.Fatal("SameResourceID must stay case-sensitive for non-UUID identifiers")
	}
	if SameResourceID("", "") || SameResourceID("   ", "   ") {
		t.Fatal("SameResourceID must not match empty identifiers")
	}
}

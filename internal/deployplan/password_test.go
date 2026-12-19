// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package deployplan

import (
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

func hasCharOutsideUUIDAlphabet(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex && c != '-' {
			return true
		}
	}
	return false
}

// TestGeneratePassword_NeverValidUUIDAndAlwaysHasNonHexChar verifies that
// generated passwords always satisfy complexity classes and always contain
// characters outside the UUID alphabet [0-9a-fA-F-], so no generated password
// can ever pass IsUUID or ValidCreatedVMID (nor appear inside any valid UUID).
func TestGeneratePassword_NeverValidUUIDAndAlwaysHasNonHexChar(t *testing.T) {
	plan := &Plan{}
	for _, length := range []int{8, 16, 36} {
		for i := 0; i < 1000; i++ {
			pw := GeneratePassword(length)
			if len(pw) != length {
				t.Fatalf("GeneratePassword(%d) len = %d (%q)", length, len(pw), pw)
			}
			if !strings.ContainsAny(pw, "abcdefghijkmnpqrstuvwxyz") ||
				!strings.ContainsAny(pw, "ABCDEFGHJKLMNPQRSTUVWXYZ") ||
				!strings.ContainsAny(pw, "23456789") ||
				!strings.ContainsAny(pw, "!@#%-_+=") {
				t.Fatalf("GeneratePassword(%d) missing required character class: %q", length, pw)
			}
			if !hasCharOutsideUUIDAlphabet(pw) {
				t.Fatalf("GeneratePassword(%d) uses only UUID alphabet characters: %q", length, pw)
			}
			if projectscope.IsUUID(pw) {
				t.Fatalf("GeneratePassword(%d) matched IsUUID: %q", length, pw)
			}
			if ValidCreatedVMID(pw, plan) {
				t.Fatalf("ValidCreatedVMID accepted generated password: %q", pw)
			}
		}
	}

	// Even when padded into a 36-character UUID layout, embedding a generated
	// 16-char password cannot produce a valid UUID and is rejected by ValidCreatedVMID.
	pw := GeneratePassword(16)
	padded := "0000" + pw[:4] + "-" + pw[4:8] + "-" + pw[8:12] + "-" + pw[12:16] + "-000000000000"
	if projectscope.IsUUID(padded) || ValidCreatedVMID(padded, plan) {
		t.Fatalf("UUID-shaped ID embedding generated password was accepted: %q", padded)
	}
}

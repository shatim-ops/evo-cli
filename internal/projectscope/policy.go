// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package projectscope defines the project membership shared by a server,
// its engine factory and readers of local records.
package projectscope

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

var uuid = regexp.MustCompile("^[[:xdigit:]]{8}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{12}$")

// NilUUID is the all-zero placeholder UUID rejected as a cloud resource ID.
const NilUUID = "00000000-0000-0000-0000-000000000000"

// IsUUID reports whether id uses the standard hyphenated UUID syntax.
func IsUUID(id string) bool { return uuid.MatchString(id) }

// IsNonZeroUUID reports whether id uses standard hyphenated UUID syntax and is
// not the all-zero nil UUID.
func IsNonZeroUUID(id string) bool { return IsUUID(id) && !strings.EqualFold(id, NilUUID) }

// Canonical trims an identifier and folds the case of UUIDs. Other identifiers
// (including those of embedded factories) remain case sensitive.
func Canonical(id string) string {
	id = strings.TrimSpace(id)
	if IsUUID(id) {
		return strings.ToLower(id)
	}
	return id
}

// CanonicalResourceIDKey returns the canonical map key for a resource
// identifier, folding case only for standard hyphenated UUIDs while preserving
// case sensitivity for opaque non-UUID IDs, names, and S3 keys.
func CanonicalResourceIDKey(id string) string {
	return Canonical(id)
}

// SameResourceID reports whether a and b refer to the same non-empty resource
// identifier, comparing standard UUIDs case-insensitively while preserving
// case sensitivity for non-UUID identifiers.
func SameResourceID(a, b string) bool {
	ca := CanonicalResourceIDKey(a)
	cb := CanonicalResourceIDKey(b)
	return ca != "" && ca == cb
}

// SameExactID compares non-empty identifiers literally except for the case
// of valid UUIDs. Padding in a card or stored receipt is significant.
func SameExactID(a, b string) bool {
	return a != "" && (a == b || IsNonZeroUUID(a) && IsNonZeroUUID(b) && strings.EqualFold(a, b))
}

// ValidResourceID trims leading/trailing ASCII spaces and rejects empty/blank
// values, embedded whitespace, slashes, control characters (including newlines,
// tabs, and Unicode line/paragraph separators), the all-zero nil UUID, and
// placeholder tokens ("<nil>", "null", "nil", "undefined", "!!").
func ValidResourceID(raw string) (string, bool) {
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return "", false
		}
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	for _, r := range s {
		if unicode.IsSpace(r) || r == '/' || r == '\\' {
			return "", false
		}
	}
	switch strings.ToLower(s) {
	case "<nil>", "null", "nil", "undefined", "!!", NilUUID:
		return "", false
	}
	return s, true
}

// ValidStrictResourceID enforces ValidResourceID and additionally rejects any
// leading or trailing whitespace so malformed list rows with padded IDs fail
// closed in doctor and stack teardown.
func ValidStrictResourceID(raw string) (string, bool) {
	if raw == "" || raw != strings.TrimSpace(raw) {
		return "", false
	}
	return ValidResourceID(raw)
}

// Policy holds the immutable set supplied at server creation. Its zero value
// describes an unrestricted server.
type Policy struct {
	members map[string]struct{}
	first   string
}

func New(ids []string) Policy {
	if len(ids) == 0 {
		return Policy{}
	}
	p := Policy{members: make(map[string]struct{}, len(ids))}
	for _, raw := range ids {
		if id := Canonical(raw); id != "" {
			p.members[id] = struct{}{}
			if p.first == "" {
				p.first = id
			}
		}
	}
	return p
}

func (p Policy) Bound() bool { return p.members != nil }

// First returns a permitted project for account diagnostics when the server
// has no permitted active project.
func (p Policy) First() string { return p.first }

// IDs lists permitted projects for a resource whose owner can only be
// established from project-scoped collections.
func (p Policy) IDs() []string { return slices.Sorted(maps.Keys(p.members)) }

func (p Policy) Allows(id string) bool {
	if !p.Bound() {
		return true
	}
	_, ok := p.members[Canonical(id)]
	return ok
}

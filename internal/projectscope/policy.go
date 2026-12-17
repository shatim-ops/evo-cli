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

// IsUUID reports whether id uses the standard hyphenated UUID syntax.
func IsUUID(id string) bool { return uuid.MatchString(id) }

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

// ValidResourceID trims raw and rejects empty/blank values, control characters
// (including newlines and Unicode line/paragraph separators), and placeholder
// tokens ("<nil>", "null", "nil", "undefined", "!!").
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
	switch strings.ToLower(s) {
	case "<nil>", "null", "nil", "undefined", "!!":
		return "", false
	}
	return s, true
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

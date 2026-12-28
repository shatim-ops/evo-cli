// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package jsoncheck validates Unicode before encoding/json can replace
// malformed input with U+FFFD.
package jsoncheck

import "unicode/utf8"

// ValidUnicode checks the encoding of JSON text, not its syntax.
func ValidUnicode(raw []byte) bool {
	return utf8.Valid(raw) && !LoneSurrogate(raw)
}

// LoneSurrogate reports an unpaired UTF-16 escape in JSON. A pair encodes
// one character, and an escaped backslash starts no Unicode escape.
func LoneSurrogate(raw []byte) bool {
	surrogate := func(i int) (rune, bool) {
		if i+6 > len(raw) || raw[i] != '\\' || raw[i+1] != 'u' {
			return 0, false
		}
		var r rune
		for _, c := range raw[i+2 : i+6] {
			switch {
			case c >= '0' && c <= '9':
				r = r<<4 | rune(c-'0')
			case c >= 'a' && c <= 'f':
				r = r<<4 | rune(c-'a'+10)
			case c >= 'A' && c <= 'F':
				r = r<<4 | rune(c-'A'+10)
			default:
				return 0, false
			}
		}
		return r, true
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		r, ok := surrogate(i)
		switch {
		case !ok:
			i++ // \\, \", \n…: the next byte is the escape's own
		case r >= 0xD800 && r <= 0xDBFF:
			if low, ok := surrogate(i + 6); !ok || low < 0xDC00 || low > 0xDFFF {
				return true
			}
			i += 11
		case r >= 0xDC00 && r <= 0xDFFF:
			return true
		default:
			i += 5
		}
	}
	return false
}

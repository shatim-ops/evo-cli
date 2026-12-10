// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package images

import (
	"encoding/base64"
	"encoding/binary"
	"strings"

	"golang.org/x/crypto/ssh"
)

// IsUnsupportedDSAKey reports whether line is a well-formed OpenSSH public key
// line using the removed legacy DSA algorithm ("ssh-dss"). When allowOptions is
// true, leading authorized_keys options (parsed quote-aware, matching
// ssh.ParseAuthorizedKey) are skipped before inspecting the key type and blob.
func IsUnsupportedDSAKey(line string, allowOptions bool) bool {
	s := strings.TrimSpace(line)
	if s == "" || strings.ContainsAny(s, "\r\n\x00") {
		return false
	}
	if isDSATypeAndBlob(s) {
		return true
	}
	if !allowOptions {
		return false
	}
	// Skip leading authorized_keys options (quote-aware).
	inQuote := false
	i := 0
	for i < len(s) {
		b := s[i]
		if !inQuote && (b == ' ' || b == '\t') {
			break
		}
		if b == '"' && (i == 0 || s[i-1] != '\\') {
			inQuote = !inQuote
		}
		i++
	}
	if inQuote || i >= len(s) {
		return false
	}
	return isDSATypeAndBlob(strings.TrimLeft(s[i:], " \t"))
}

func isDSATypeAndBlob(s string) bool {
	keyType, rest, ok := cutASCIIWhitespace(s)
	if !ok || keyType != ssh.InsecureKeyAlgoDSA {
		return false
	}
	blobField, _, _ := cutASCIIWhitespace(rest)
	if blobField == "" {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(blobField)
	if err != nil {
		return false
	}
	// RFC 4253 §6.6: string "ssh-dss" followed by 4 positive mpints (p, q, g, y).
	algo, tail, ok := readSSHString(raw)
	if !ok || string(algo) != ssh.InsecureKeyAlgoDSA {
		return false
	}
	for range 4 {
		val, next, ok := readSSHString(tail)
		if !ok || len(val) == 0 || val[0]&0x80 != 0 {
			return false
		}
		tail = next
	}
	return len(tail) == 0
}

func cutASCIIWhitespace(s string) (head, tail string, ok bool) {
	i := strings.IndexAny(s, " \t")
	if i < 0 {
		return s, "", false
	}
	return s[:i], strings.TrimLeft(s[i:], " \t"), true
}

func readSSHString(in []byte) (val, rest []byte, ok bool) {
	if len(in) < 4 {
		return nil, nil, false
	}
	n := binary.BigEndian.Uint32(in[:4])
	in = in[4:]
	if uint64(n) > uint64(len(in)) {
		return nil, nil, false
	}
	return in[:n], in[n:], true
}

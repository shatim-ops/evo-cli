// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package images

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"math/big"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// real1024DSAPubBlobB64 is a genuine FIPS 186-2 / RFC 4253 1024/160-bit ssh-dss
// public key blob generated with crypto/dsa (P=1024 bits with MSB=1 requiring a
// leading 0x00 mpint byte, Q=160 bits, 0 < G < P, 0 < Y < P), accepted by
// golang.org/x/crypto/ssh v0.58.0.
const real1024DSAPubBlobB64 = "AAAAB3NzaC1kc3MAAACBAOprjCryDU1XbBmuqBbAURK8RG23hefVgxbGNMnMDZPrRDPW5eqWbfd7Z7xAkn5NIZkj8JnXI0/4wKcCdxx5QoxdeF3kpB4++UU8dAQ5PGMgMMCNYSxONMZpq5jUe8It6QN8D+nZivkMjFklV/qWhnlQ9+miNXljlGoRvtZ2uWwFAAAAFQDS/P2V6R+h/TajKFpCi96nB7+huwAAAIAIl1BaF70n8/u1h0k08emoEphbRxMSBPixohFuhp/CmTtBKXmN7VY9XsLeoG6YBX+5etfF5pA0hGikDQuTrEJULVpopWSoITK+rZDpnjouyjfPAXzrKJLm/SrNC2w8YW6qCV8U7cm79gzSw6CBHkoM/ganoq5kvujeIWJKCf8nBQAAAIEAtvehVirsTqBrToDv+8e+lnJ0FF22b8HOJKcZgRRv/FOoIWB4l1o1KXi9SlBo/9Ov0drc4s2SlgKoNuWxX0WkQRjfYBsUG+NnWkBJ4d1AjCRPQWLUhmKH1w8+KXTIGvsTrVCB+sh7jyXFkGHOc28bF4xELtKEkYwgh8+lePcXzrw="

// validDSAPublicKey returns a genuine 1024/160-bit RFC 4253 ssh-dss public key
// line accepted by golang.org/x/crypto/ssh <= v0.58.0.
func validDSAPublicKey(comment string) string {
	line := SSHKeyAlgoDSA + " " + real1024DSAPubBlobB64
	if comment != "" {
		line += " " + comment
	}
	return line
}

func encodeSSHString(b []byte) []byte {
	out := make([]byte, 4+len(b))
	binary.BigEndian.PutUint32(out[:4], uint32(len(b)))
	copy(out[4:], b)
	return out
}

func makeRawDSABlob(p, q, g, y []byte) string {
	var blob []byte
	blob = append(blob, encodeSSHString([]byte(SSHKeyAlgoDSA))...)
	blob = append(blob, encodeSSHString(p)...)
	blob = append(blob, encodeSSHString(q)...)
	blob = append(blob, encodeSSHString(g)...)
	blob = append(blob, encodeSSHString(y)...)
	return SSHKeyAlgoDSA + " " + base64.StdEncoding.EncodeToString(blob)
}

func validDSAComponents(t *testing.T) (p, q, g, y []byte) {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(real1024DSAPubBlobB64)
	if err != nil {
		t.Fatal(err)
	}
	algo, tail, ok := readSSHString(raw)
	if !ok || string(algo) != SSHKeyAlgoDSA {
		t.Fatalf("unexpected algo %q", algo)
	}
	p, tail, ok = readSSHString(tail)
	if !ok {
		t.Fatal("missing P")
	}
	q, tail, ok = readSSHString(tail)
	if !ok {
		t.Fatal("missing Q")
	}
	g, tail, ok = readSSHString(tail)
	if !ok {
		t.Fatal("missing G")
	}
	y, tail, ok = readSSHString(tail)
	if !ok || len(tail) != 0 {
		t.Fatal("missing Y or trailing bytes")
	}
	return p, q, g, y
}

func validEd25519PublicKey(t *testing.T, comment string) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp)))
	if comment != "" {
		line += " " + comment
	}
	return line
}

func TestIsUnsupportedDSAKey(t *testing.T) {
	dsaNoComment := validDSAPublicKey("")
	dsaWithComment := validDSAPublicKey("legacy@host")
	dsaWithOpts := `no-pty,command="echo hi" ` + dsaWithComment
	edKey := validEd25519PublicKey(t, "user@host")

	pBytes, qBytes, gBytes, yBytes := validDSAComponents(t)
	// Sanity-check that our real fixture exercises required leading 0x00 on MSB=1.
	if len(pBytes) != 129 || pBytes[0] != 0x00 || pBytes[1]&0x80 == 0 {
		t.Fatalf("expected 1024-bit P with required leading 0x00, got len=%d first=%x", len(pBytes), pBytes[:2])
	}

	tinyDSA := SSHKeyAlgoDSA + " " + base64.StdEncoding.EncodeToString(ssh.Marshal(struct {
		Type       string
		P, Q, G, Y *big.Int
	}{
		Type: SSHKeyAlgoDSA,
		P:    big.NewInt(0x7fffffff),
		Q:    big.NewInt(0x7fff),
		G:    big.NewInt(2),
		Y:    big.NewInt(0x1234567),
	}))
	wrongQ := makeRawDSABlob(pBytes, []byte{0x01, 0x02, 0x03}, gBytes, yBytes)
	zeroNonEmpty := makeRawDSABlob(pBytes, qBytes, []byte{0x00}, yBytes)
	unnecessaryLeadingZero := makeRawDSABlob(pBytes, qBytes, []byte{0x00, 0x02}, yBytes)
	negativeMPInt := makeRawDSABlob(pBytes, qBytes, []byte{0x80, 0x01}, yBytes)
	gEqualP := makeRawDSABlob(pBytes, qBytes, pBytes, yBytes)
	yEqualP := makeRawDSABlob(pBytes, qBytes, gBytes, pBytes)
	rawValid, _ := base64.StdEncoding.DecodeString(real1024DSAPubBlobB64)
	trailingBytes := SSHKeyAlgoDSA + " " + base64.StdEncoding.EncodeToString(append(append([]byte(nil), rawValid...), 0x00))

	cases := []struct {
		name         string
		line         string
		allowOptions bool
		want         bool
	}{
		{"valid 1024/160 DSA without comment", dsaNoComment, false, true},
		{"valid 1024/160 DSA with comment", dsaWithComment, false, true},
		{"valid 1024/160 DSA with options allowed", dsaWithOpts, true, true},
		{"valid 1024/160 DSA with options disallowed", dsaWithOpts, false, false},
		{"tiny 31-bit P rejected by v0.58.0", tinyDSA, true, false},
		{"wrong Q bit length", wrongQ, true, false},
		{"zero_nonempty mpint", zeroNonEmpty, true, false},
		{"unnecessary_leading_zero mpint", unnecessaryLeadingZero, true, false},
		{"negative mpint", negativeMPInt, true, false},
		{"G >= P out of range", gEqualP, true, false},
		{"Y >= P out of range", yEqualP, true, false},
		{"trailing bytes in blob", trailingBytes, true, false},
		{"broken DSA base64", "ssh-dss not-valid-base64!!!", true, false},
		{"truncated DSA blob", "ssh-dss AAAAB3NzaC1kc3M=", true, false},
		{"empty", "", true, false},
		{"multiline", dsaNoComment + "\n" + edKey, true, false},
		{"valid Ed25519", edKey, true, false},
		{"garbage", "not-a-key", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsUnsupportedDSAKey(tc.line, tc.allowOptions); got != tc.want {
				t.Errorf("IsUnsupportedDSAKey(%q, %v) = %v, want %v", tc.line, tc.allowOptions, got, tc.want)
			}
		})
	}
}

func TestFillMetadata_ValidateOwnerKey_DSAAndCorruptedAndEd25519(t *testing.T) {
	dsaKey := validDSAPublicKey("legacy@host")
	edKey := validEd25519PublicKey(t, "user@host")

	for _, lang := range []struct {
		code            string
		wantDSAMsg      string
		wantDSAHint     string
		wantCorruptMsg  string
		notDSASubstring string
	}{
		{
			code:            i18n.EN,
			wantDSAMsg:      "unsupported SSH key algorithm ssh-dss (DSA)",
			wantDSAHint:     "ssh-keygen -t ed25519",
			wantCorruptMsg:  `image metadata field "public_key" requires a public SSH key`,
			notDSASubstring: "unsupported SSH key algorithm",
		},
		{
			code:            i18n.RU,
			wantDSAMsg:      "неподдерживаемый алгоритм SSH-ключа ssh-dss (DSA)",
			wantDSAHint:     "ssh-keygen -t ed25519",
			wantCorruptMsg:  `полю метаданных образа "public_key" нужен публичный SSH-ключ`,
			notDSASubstring: "неподдерживаемый алгоритм",
		},
	} {
		t.Run(lang.code, func(t *testing.T) {
			prev := i18n.Lang()
			i18n.SetLang(lang.code)
			t.Cleanup(func() { i18n.SetLang(prev) })

			// 1. Valid DSA key -> CONFIG_INVALID (exit 2) with explicit unsupported DSA message.
			in := inputs()
			in.ValidateOwnerKey = true
			in.Values = map[string]string{"public_key": dsaKey}
			_, _, err := FillMetadata(ubuntu(), in)
			if err == nil {
				t.Fatal("valid DSA key unexpectedly accepted")
			}
			if got := clierrors.Reason(err); got != clierrors.CodeConfigInvalid {
				t.Fatalf("DSA reason = %q, want %q (err: %v)", got, clierrors.CodeConfigInvalid, err)
			}
			if got := clierrors.ExitCode(err); got != clierrors.ExitAuth {
				t.Fatalf("DSA exit code = %d, want %d", got, clierrors.ExitAuth)
			}
			ce, ok := err.(*clierrors.CLIError)
			if !ok {
				t.Fatalf("expected *CLIError, got %T", err)
			}
			if !strings.Contains(ce.Message, lang.wantDSAMsg) {
				t.Errorf("DSA message = %q, want %q", ce.Message, lang.wantDSAMsg)
			}
			if !strings.Contains(ce.Hint, lang.wantDSAHint) {
				t.Errorf("DSA hint = %q, want %q", ce.Hint, lang.wantDSAHint)
			}

			// 2. Corrupted strings (garbage and broken ssh-dss) -> invalid key message, not unsupported DSA.
			for _, bad := range []string{"not-a-valid-key", "ssh-dss AAAA broken@key"} {
				inBad := inputs()
				inBad.ValidateOwnerKey = true
				inBad.Values = map[string]string{"public_key": bad}
				_, _, err := FillMetadata(ubuntu(), inBad)
				if err == nil {
					t.Fatalf("bad key %q unexpectedly accepted", bad)
				}
				if got := clierrors.Reason(err); got != clierrors.CodeConfigInvalid {
					t.Fatalf("bad key %q reason = %q, want %q", bad, got, clierrors.CodeConfigInvalid)
				}
				ce := err.(*clierrors.CLIError)
				if !strings.Contains(ce.Message, lang.wantCorruptMsg) {
					t.Errorf("bad key %q message = %q, want %q", bad, ce.Message, lang.wantCorruptMsg)
				}
				if strings.Contains(ce.Message, lang.notDSASubstring) {
					t.Errorf("bad key %q falsely reported as unsupported DSA: %q", bad, ce.Message)
				}
			}

			// 3. Valid Ed25519 key -> accepted.
			inOK := inputs()
			inOK.ValidateOwnerKey = true
			inOK.Values = map[string]string{"public_key": edKey}
			meta, res, err := FillMetadata(ubuntu(), inOK)
			if err != nil {
				t.Fatalf("valid Ed25519 key rejected: %v", err)
			}
			if meta["public_key"] != edKey || !res.CallerKey {
				t.Errorf("meta[public_key]=%q CallerKey=%v", meta["public_key"], res.CallerKey)
			}
		})
	}
}

func TestFillMetadata_ComposeOptionsAndLooksLikeSSHPublicKey(t *testing.T) {
	dsaKey := validDSAPublicKey("legacy@host")
	dsaWithNoPty := "no-pty " + dsaKey
	dsaMultilineComment := "# comment\n" + dsaKey
	dsaMultilineMixed := validEd25519PublicKey(t, "first@host") + "\n" + dsaKey
	dsaMultilineNoPtyCRLF := "# comment\r\n" + dsaWithNoPty + "\r\n"
	dsaCommentedOut := "# comment\n# " + dsaKey
	edKey := validEd25519PublicKey(t, "user@host")
	edWithNoPty := "no-pty " + edKey
	edMultiline := "# team keys\n" + edKey + "\n" + edWithNoPty

	// Compose mode (ValidateOwnerKey=false): single-line and multiline Ed25519
	// (including comments and no-pty) stay verbatim byte-for-byte; any active
	// DSA line (plain, with options, or multiline) is refused with CONFIG_INVALID.
	for _, allowed := range []string{edWithNoPty, edMultiline, dsaCommentedOut} {
		inEd := inputs()
		inEd.Values = map[string]string{"public_key": allowed}
		meta, res, err := FillMetadata(ubuntu(), inEd)
		if err != nil {
			t.Fatalf("Compose supported value (%q) rejected: %v", allowed, err)
		}
		if meta["public_key"] != allowed || !res.CallerKey {
			t.Errorf("meta[public_key] = %q, want verbatim %q; CallerKey=%v", meta["public_key"], allowed, res.CallerKey)
		}
	}

	for _, key := range []string{dsaKey, dsaWithNoPty, dsaMultilineComment, dsaMultilineMixed, dsaMultilineNoPtyCRLF} {
		inDSA := inputs()
		inDSA.Values = map[string]string{"public_key": key}
		_, _, err := FillMetadata(ubuntu(), inDSA)
		if got := clierrors.Reason(err); got != clierrors.CodeConfigInvalid {
			t.Fatalf("Compose DSA (%q) reason = %q, want %q (err: %v)", key, got, clierrors.CodeConfigInvalid, err)
		}
		if err := RejectUnsupportedDSAValues(map[string]string{"public_key": key}); clierrors.Reason(err) != clierrors.CodeConfigInvalid {
			t.Fatalf("RejectUnsupportedDSAValues(%q) reason = %q, want %q", key, clierrors.Reason(err), clierrors.CodeConfigInvalid)
		}
	}
	if err := RejectUnsupportedDSAValues(map[string]string{"public_key": edMultiline}); err != nil {
		t.Fatalf("RejectUnsupportedDSAValues(edMultiline) = %v, want nil", err)
	}
	if IsUnsupportedDSAKey("# "+dsaKey, true) {
		t.Errorf("IsUnsupportedDSAKey treated comment line as DSA key")
	}

	for _, tc := range []struct {
		s    string
		want bool
	}{
		{dsaKey, true},
		{dsaWithNoPty, true},
		{dsaMultilineComment, true},
		{dsaMultilineMixed, true},
		{dsaCommentedOut, false},
		{"ssh-dss AAAA broken@canary", true},
		{`no-pty,command="echo hi" ssh-dss AAAA broken@canary`, true},
		{edKey, true},
		{edWithNoPty, true},
		{"ssh-ed25519 invalid-blob canary@host", true},
		{"ssh-rsa AAAA broken", true},
		{"ecdsa-sha2-nistp256 AAAA broken", true},
		{"ssh-ed25519-cert-v01@openssh.com AAAA", true},
		{"Migration guide for ssh-rsa", false},
		{"user1", false},
		{"web-server-01", false},
		{"ops@example.test", false},
		{"", false},
	} {
		if got := LooksLikeSSHPublicKey(tc.s); got != tc.want {
			t.Errorf("LooksLikeSSHPublicKey(%q) = %v, want %v", tc.s, got, tc.want)
		}
	}
}

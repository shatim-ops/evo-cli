// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package images

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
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

func validRSAPublicKey(t *testing.T, comment string) string {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp)))
	if comment != "" {
		line += " " + comment
	}
	return line
}

func validECDSAPublicKey(t *testing.T, comment string) string {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(&priv.PublicKey)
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

func TestFillMetadata_ValidateOwnerKey_AuthorizedKeysOptionsAllowedForModernKeys(t *testing.T) {
	edKey := validEd25519PublicKey(t, "user@host")
	rsaKey := validRSAPublicKey(t, "rsa@host")
	ecdsaKey := validECDSAPublicKey(t, "ecdsa@host")
	dsaKey := validDSAPublicKey("legacy@host")

	allowedCases := []struct {
		name string
		key  string
	}{
		{"ed25519_no_pty", "no-pty " + edKey},
		{"ed25519_no_port_forwarding_no_pty", "no-port-forwarding,no-pty " + edKey},
		{"rsa_restrict_no_pty", "restrict,no-pty " + rsaKey},
		{"ecdsa_no_pty", "no-pty " + ecdsaKey},
		{"ed25519_command_option", `command="/usr/bin/true",no-pty ` + edKey},
	}
	for _, tc := range allowedCases {
		t.Run("accept_"+tc.name, func(t *testing.T) {
			in := inputs()
			in.ValidateOwnerKey = true
			in.Values = map[string]string{"public_key": "  " + tc.key + "\n"}
			meta, res, err := FillMetadata(ubuntu(), in)
			if err != nil {
				t.Fatalf("modern key with options (%q) rejected: %v", tc.key, err)
			}
			if meta["public_key"] != tc.key || !res.CallerKey {
				t.Errorf("meta[public_key]=%q (want %q) CallerKey=%v", meta["public_key"], tc.key, res.CallerKey)
			}
		})
	}

	rejectedDSACases := []struct {
		name string
		key  string
	}{
		{"bare_dsa", dsaKey},
		{"no_pty_dsa", "no-pty " + dsaKey},
		{"command_no_pty_dsa", `command="echo hi",no-pty ` + dsaKey},
		{"mixed_ed25519_and_dsa", edKey + "\n" + dsaKey},
	}
	for _, tc := range rejectedDSACases {
		t.Run("reject_dsa_"+tc.name, func(t *testing.T) {
			in := inputs()
			in.ValidateOwnerKey = true
			in.Values = map[string]string{"public_key": tc.key}
			_, _, err := FillMetadata(ubuntu(), in)
			if err == nil {
				t.Fatalf("DSA variant %q unexpectedly accepted", tc.key)
			}
			if got := clierrors.Reason(err); got != clierrors.CodeConfigInvalid {
				t.Fatalf("reason = %q, want %q (err: %v)", got, clierrors.CodeConfigInvalid, err)
			}
			ce := err.(*clierrors.CLIError)
			if !strings.Contains(ce.Message, "ssh-dss") || !strings.Contains(ce.Message, "DSA") {
				t.Errorf("message = %q, want ssh-dss (DSA)", ce.Message)
			}
		})
	}

	t.Run("reject_multiline_modern_keys_and_garbage_without_forbidding_options_in_hint", func(t *testing.T) {
		for _, lang := range []string{i18n.EN, i18n.RU} {
			prev := i18n.Lang()
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(prev) })

			for _, bad := range []string{edKey + "\n" + rsaKey, "garbage-line", "no-pty " + edKey + "\x00"} {
				in := inputs()
				in.ValidateOwnerKey = true
				in.Values = map[string]string{"public_key": bad}
				_, _, err := FillMetadata(ubuntu(), in)
				if got := clierrors.Reason(err); got != clierrors.CodeConfigInvalid {
					t.Fatalf("lang=%s bad=%q: reason=%q, want CONFIG_INVALID", lang, bad, got)
				}
				ce := err.(*clierrors.CLIError)
				if strings.Contains(ce.Hint, "without authorized_keys options") || strings.Contains(ce.Hint, "без опций authorized_keys") {
					t.Errorf("lang=%s hint still forbids authorized_keys options: %q", lang, ce.Hint)
				}
			}
		}
	})

	t.Run("openssh_options_grammar_and_multiline_compose_validation", func(t *testing.T) {
		validOptionLines := []string{
			"restrict " + edKey,
			"no-pty " + edKey,
			"no-port-forwarding,no-agent-forwarding,no-X11-forwarding,no-user-rc " + edKey,
			"cert-authority,no-touch-required,verify-required " + edKey,
			`command="echo \"hi\"",environment="FOO=1",from="10.0.0.0/8" ` + edKey,
			`permitopen="127.0.0.1:8080",permitlisten="8080",principals="ops",tunnel="0",expiry-time="20990101" ` + rsaKey,
			"restrict,pty " + ecdsaKey,
		}
		for _, line := range validOptionLines {
			got, ok := ParseOwnerPublicKeyLine(line)
			if !ok || got != line {
				t.Errorf("ParseOwnerPublicKeyLine(%q) = (%q, %v), want verbatim + true", line, got, ok)
			}
		}

		invalidOptionLines := []struct {
			name string
			line string
		}{
			{"unknown_flag", "unknown-opt " + edKey},
			{"unknown_value_opt", `unknown="x" ` + edKey},
			{"flag_with_value", `no-pty="x" ` + edKey},
			{"restrict_with_value", `restrict="1" ` + edKey},
			{"command_without_value", "command " + edKey},
			{"from_without_value", "from " + edKey},
			{"unquoted_command_value", "command=echo " + edKey},
			{"unclosed_quote", `command="echo ` + edKey},
			{"trailing_chars_after_quote", `command="a"b"c" ` + edKey},
			{"trailing_comma", "no-pty, " + edKey},
			{"leading_comma", ",no-pty " + edKey},
			{"empty_comma_segment", "no-pty,,restrict " + edKey},
			{"only_comma_prefix", ", " + edKey},
			{"internal_cr_in_comment", edKey + "\rinjected"},
		}
		for _, tc := range invalidOptionLines {
			if got, ok := ParseOwnerPublicKeyLine(tc.line); ok {
				t.Errorf("ParseOwnerPublicKeyLine(%s: %q) unexpectedly accepted as %q", tc.name, tc.line, got)
			}
		}

		// Compose multiline authorized_keys validator: valid CRLF + comments + options pass;
		// DSA, garbage, unknown/malformed options, internal CR, and comment-only blocks fail.
		validBlock := "# team keys\r\n" + edKey + "\r\nrestrict,no-pty " + rsaKey + "\r\n"
		if err := ValidateAuthorizedKeysMetadataField("public_key", validBlock); err != nil {
			t.Errorf("ValidateAuthorizedKeysMetadataField(validBlock) failed: %v", err)
		}
		for _, bad := range []struct {
			name    string
			val     string
			wantDSA bool
		}{
			{"dsa_line", "# comment\n" + edKey + "\nno-pty " + dsaKey, true},
			{"garbage_line", edKey + "\nnot-a-key", false},
			{"unknown_option", "unknown-opt " + edKey, false},
			{"flag_with_value", `no-pty="x" ` + edKey, false},
			{"internal_cr", edKey + "\rinjected\n" + rsaKey, false},
			{"comment_only", "# only comment\n", false},
		} {
			err := ValidateAuthorizedKeysMetadataField("public_key", bad.val)
			if got := clierrors.Reason(err); got != clierrors.CodeConfigInvalid {
				t.Errorf("ValidateAuthorizedKeysMetadataField(%s) reason=%q, want CONFIG_INVALID (err=%v)", bad.name, got, err)
				continue
			}
			if bad.wantDSA && !strings.Contains(err.Error(), "ssh-dss") {
				t.Errorf("ValidateAuthorizedKeysMetadataField(%s) error=%q, want ssh-dss", bad.name, err.Error())
			}
		}

		if got := FirstUnsupportedDSAKeyLine("# comment\r\nno-pty " + edKey + "\r\n"); got != 0 {
			t.Errorf("FirstUnsupportedDSAKeyLine(modern) = %d, want 0", got)
		}
		if got := FirstUnsupportedDSAKeyLine("# comment\r\nno-pty " + edKey + "\r\nno-pty " + dsaKey + "\r\n"); got != 3 {
			t.Errorf("FirstUnsupportedDSAKeyLine(mixed) = %d, want 3", got)
		}
	})

	t.Run("ValidateEarlyKeyMetadataFields_and_Compose", func(t *testing.T) {
		// Modern keys (with and without standard sshd(8) options) pass.
		for _, val := range []string{
			edKey,
			"no-pty " + edKey,
			`from="10.0.0.0/8",no-pty ` + rsaKey,
			"restrict,no-port-forwarding " + edKey,
			"  " + edKey + "\n",
		} {
			for _, field := range []string{"public_key", "ssh_key", "ssh_public_key"} {
				if err := ValidateEarlyKeyMetadataFields(map[string]string{field: val}); err != nil {
					t.Errorf("ValidateEarlyKeyMetadataFields({%q: %q}) = %v, want nil", field, val, err)
				}
				if err := ValidateEarlyAuthorizedKeysMetadataFields(map[string]string{field: val}); err != nil {
					t.Errorf("ValidateEarlyAuthorizedKeysMetadataFields({%q: %q}) = %v, want nil", field, val, err)
				}
			}
		}

		// Non-key metadata fields are left untouched for schema-aware FillMetadata.
		if err := ValidateEarlyKeyMetadataFields(map[string]string{"hostname": "web", "description": dsaKey, "empty_other": ""}); err != nil {
			t.Errorf("ValidateEarlyKeyMetadataFields(non-key fields) = %v, want nil", err)
		}
		if err := ValidateEarlyAuthorizedKeysMetadataFields(map[string]string{"hostname": "web", "description": dsaKey, "empty_other": ""}); err != nil {
			t.Errorf("ValidateEarlyAuthorizedKeysMetadataFields(non-key fields) = %v, want nil", err)
		}

		// Empty/whitespace public_key returns USAGE (preserving FillMetadata contract).
		for _, empty := range []string{"", "   ", "\t\n"} {
			err := ValidateEarlyKeyMetadataFields(map[string]string{"public_key": empty})
			if got := clierrors.Reason(err); got != clierrors.CodeUsage {
				t.Errorf("ValidateEarlyKeyMetadataFields(empty %q) reason = %q, want USAGE (err=%v)", empty, got, err)
			}
			err2 := ValidateEarlyAuthorizedKeysMetadataFields(map[string]string{"public_key": empty})
			if got := clierrors.Reason(err2); got != clierrors.CodeUsage {
				t.Errorf("ValidateEarlyAuthorizedKeysMetadataFields(empty %q) reason = %q, want USAGE (err=%v)", empty, got, err2)
			}
		}

		// ssh-dss (bare, optioned, mixed) returns CONFIG_INVALID naming ssh-dss.
		for _, badDSA := range []string{
			dsaKey,
			"no-pty " + dsaKey,
			`command="echo hi",no-pty ` + dsaKey,
			edKey + "\n" + dsaKey,
		} {
			err := ValidateEarlyKeyMetadataFields(map[string]string{"public_key": badDSA})
			if got := clierrors.Reason(err); got != clierrors.CodeConfigInvalid || !strings.Contains(err.Error(), "ssh-dss") {
				t.Errorf("ValidateEarlyKeyMetadataFields(dsa %q) = %v (reason=%q), want CONFIG_INVALID with ssh-dss", badDSA, err, got)
			}
			err2 := ValidateEarlyAuthorizedKeysMetadataFields(map[string]string{"public_key": badDSA})
			if got := clierrors.Reason(err2); got != clierrors.CodeConfigInvalid || !strings.Contains(err2.Error(), "ssh-dss") {
				t.Errorf("ValidateEarlyAuthorizedKeysMetadataFields(dsa %q) = %v (reason=%q), want CONFIG_INVALID with ssh-dss", badDSA, err2, got)
			}
		}

		// Garbage, private key, and unknown options return CONFIG_INVALID without echoing secret text.
		privSecret := "-----BEGIN OPENSSH PRIVATE KEY-----\nSECRET-KEY-BODY-MARKER\n-----END OPENSSH PRIVATE KEY-----"
		for _, bad := range []string{"not-a-key", privSecret, "unknown-opt " + edKey} {
			err := ValidateEarlyKeyMetadataFields(map[string]string{"public_key": bad})
			if got := clierrors.Reason(err); got != clierrors.CodeConfigInvalid {
				t.Errorf("ValidateEarlyKeyMetadataFields(%q) reason = %q, want CONFIG_INVALID", bad, got)
			}
			if strings.Contains(err.Error(), "SECRET-KEY-BODY-MARKER") {
				t.Errorf("ValidateEarlyKeyMetadataFields leaked private key body: %v", err)
			}
			err2 := ValidateEarlyAuthorizedKeysMetadataFields(map[string]string{"public_key": bad})
			if got := clierrors.Reason(err2); got != clierrors.CodeConfigInvalid {
				t.Errorf("ValidateEarlyAuthorizedKeysMetadataFields(%q) reason = %q, want CONFIG_INVALID", bad, got)
			}
		}

		// Multiline modern keys: rejected by single-key validator, accepted by Compose validator.
		multiline := "# team\n" + edKey + "\nno-pty " + rsaKey
		if err := ValidateEarlyKeyMetadataFields(map[string]string{"public_key": multiline}); clierrors.Reason(err) != clierrors.CodeConfigInvalid {
			t.Errorf("ValidateEarlyKeyMetadataFields(multiline) = %v, want CONFIG_INVALID", err)
		}
		if err := ValidateEarlyAuthorizedKeysMetadataFields(map[string]string{"public_key": multiline}); err != nil {
			t.Errorf("ValidateEarlyAuthorizedKeysMetadataFields(multiline) = %v, want nil", err)
		}
	})
}

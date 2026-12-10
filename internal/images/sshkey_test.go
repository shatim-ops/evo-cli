// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package images

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"math/big"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// validDSAPublicKey builds a syntactically valid RFC 4253 ssh-dss public key
// line (algorithm "ssh-dss" + four positive mpints p, q, g, y).
func validDSAPublicKey(comment string) string {
	blob := ssh.Marshal(struct {
		Type       string
		P, Q, G, Y *big.Int
	}{
		Type: ssh.InsecureKeyAlgoDSA,
		P:    big.NewInt(0x7fffffff),
		Q:    big.NewInt(0x7fff),
		G:    big.NewInt(2),
		Y:    big.NewInt(0x1234567),
	})
	line := ssh.InsecureKeyAlgoDSA + " " + base64.StdEncoding.EncodeToString(blob)
	if comment != "" {
		line += " " + comment
	}
	return line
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

	cases := []struct {
		name         string
		line         string
		allowOptions bool
		want         bool
	}{
		{"valid DSA without comment", dsaNoComment, false, true},
		{"valid DSA with comment", dsaWithComment, false, true},
		{"valid DSA with options allowed", dsaWithOpts, true, true},
		{"valid DSA with options disallowed", dsaWithOpts, false, false},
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

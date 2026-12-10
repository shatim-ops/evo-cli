// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package deployplan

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

func testValidDSAKey(comment string) string {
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

func testValidEd25519Key(t *testing.T, comment string) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp))) + " " + comment
}

func TestParseOwnerPublicKey_DSAAndCorruptedAndEd25519(t *testing.T) {
	dsaKey := testValidDSAKey("legacy@host")
	edKey := testValidEd25519Key(t, "user@host")

	for _, lang := range []struct {
		code           string
		wantDSAMsg     string
		wantDSAHint    string
		wantCorruptMsg string
		notDSAMsg      string
	}{
		{
			code:           i18n.EN,
			wantDSAMsg:     "unsupported SSH key algorithm ssh-dss (DSA)",
			wantDSAHint:    "ssh-keygen -t ed25519",
			wantCorruptMsg: "ssh_key requires a valid public SSH key",
			notDSAMsg:      "unsupported SSH key algorithm",
		},
		{
			code:           i18n.RU,
			wantDSAMsg:     "неподдерживаемый алгоритм SSH-ключа ssh-dss (DSA)",
			wantDSAHint:    "ssh-keygen -t ed25519",
			wantCorruptMsg: "аргументу ssh_key нужен корректный публичный SSH-ключ",
			notDSAMsg:      "неподдерживаемый алгоритм",
		},
	} {
		t.Run(lang.code, func(t *testing.T) {
			prev := i18n.Lang()
			i18n.SetLang(lang.code)
			t.Cleanup(func() { i18n.SetLang(prev) })

			// 1. Valid DSA key -> CONFIG_INVALID (exit 2) with unsupported DSA message.
			_, err := ParseOwnerPublicKey(dsaKey)
			if err == nil {
				t.Fatal("valid DSA key unexpectedly accepted")
			}
			if got := clierrors.Reason(err); got != clierrors.CodeConfigInvalid {
				t.Fatalf("DSA reason = %q, want %q", got, clierrors.CodeConfigInvalid)
			}
			if got := clierrors.ExitCode(err); got != clierrors.ExitAuth {
				t.Fatalf("DSA exit code = %d, want %d", got, clierrors.ExitAuth)
			}
			ce := err.(*clierrors.CLIError)
			if !strings.Contains(ce.Message, lang.wantDSAMsg) {
				t.Errorf("DSA message = %q, want %q", ce.Message, lang.wantDSAMsg)
			}
			if !strings.Contains(ce.Hint, lang.wantDSAHint) {
				t.Errorf("DSA hint = %q, want %q", ce.Hint, lang.wantDSAHint)
			}

			// 2. Corrupted strings -> invalid key message, not unsupported DSA.
			for _, bad := range []string{"garbage-not-a-key", "ssh-dss AAAA broken@key"} {
				_, err := ParseOwnerPublicKey(bad)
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
				if strings.Contains(ce.Message, lang.notDSAMsg) {
					t.Errorf("bad key %q falsely reported as unsupported DSA: %q", bad, ce.Message)
				}
			}

			// 3. Valid Ed25519 key -> accepted.
			got, err := ParseOwnerPublicKey("  " + edKey + "\n")
			if err != nil {
				t.Fatalf("valid Ed25519 key rejected: %v", err)
			}
			if got != edKey {
				t.Errorf("got %q, want %q", got, edKey)
			}
		})
	}
}

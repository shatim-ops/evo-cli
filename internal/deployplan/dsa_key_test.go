// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package deployplan

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"math/big"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// real1024DSAPubBlobB64 is a genuine 1024/160-bit RFC 4253 ssh-dss public key
// blob accepted by golang.org/x/crypto/ssh <= v0.58.0.
const real1024DSAPubBlobB64 = "AAAAB3NzaC1kc3MAAACBAOprjCryDU1XbBmuqBbAURK8RG23hefVgxbGNMnMDZPrRDPW5eqWbfd7Z7xAkn5NIZkj8JnXI0/4wKcCdxx5QoxdeF3kpB4++UU8dAQ5PGMgMMCNYSxONMZpq5jUe8It6QN8D+nZivkMjFklV/qWhnlQ9+miNXljlGoRvtZ2uWwFAAAAFQDS/P2V6R+h/TajKFpCi96nB7+huwAAAIAIl1BaF70n8/u1h0k08emoEphbRxMSBPixohFuhp/CmTtBKXmN7VY9XsLeoG6YBX+5etfF5pA0hGikDQuTrEJULVpopWSoITK+rZDpnjouyjfPAXzrKJLm/SrNC2w8YW6qCV8U7cm79gzSw6CBHkoM/ganoq5kvujeIWJKCf8nBQAAAIEAtvehVirsTqBrToDv+8e+lnJ0FF22b8HOJKcZgRRv/FOoIWB4l1o1KXi9SlBo/9Ov0drc4s2SlgKoNuWxX0WkQRjfYBsUG+NnWkBJ4d1AjCRPQWLUhmKH1w8+KXTIGvsTrVCB+sh7jyXFkGHOc28bF4xELtKEkYwgh8+lePcXzrw="

func testValidDSAKey(comment string) string {
	line := images.SSHKeyAlgoDSA + " " + real1024DSAPubBlobB64
	if comment != "" {
		line += " " + comment
	}
	return line
}

func testTinyInvalidDSAKey() string {
	blob := ssh.Marshal(struct {
		Type       string
		P, Q, G, Y *big.Int
	}{
		Type: images.SSHKeyAlgoDSA,
		P:    big.NewInt(0x7fffffff),
		Q:    big.NewInt(0x7fff),
		G:    big.NewInt(2),
		Y:    big.NewInt(0x1234567),
	})
	return images.SSHKeyAlgoDSA + " " + base64.StdEncoding.EncodeToString(blob)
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

func testValidRSAKey(t *testing.T, comment string) string {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(&priv.PublicKey)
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

			// 2. Corrupted strings (including undersized 31-bit DSA rejected by v0.58.0) -> invalid key message, not unsupported DSA.
			for _, bad := range []string{"garbage-not-a-key", "ssh-dss AAAA broken@key", testTinyInvalidDSAKey()} {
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

func TestValidateUnverifiedMetaKeys(t *testing.T) {
	const canary = "CANARY-UNVERIFIED-META@example.test"
	dsaKey := testValidDSAKey(canary)
	corruptDSA := images.SSHKeyAlgoDSA + " AAAABROKEN " + canary
	edKey := testValidEd25519Key(t, "user@host")

	for _, tc := range []struct {
		name    string
		meta    map[string]string
		wantErr bool
	}{
		{"dsa_in_custom_field", map[string]string{"custom_ssh_key": dsaKey}, true},
		{"corrupt_dsa_in_custom_field", map[string]string{"custom_ssh_key": corruptDSA}, true},
		{"corrupt_in_public_key", map[string]string{"public_key": "not-a-key " + canary}, true},
		{"valid_ed25519_in_custom_field", map[string]string{"custom_ssh_key": edKey, "hostname": "web"}, false},
		{"non_key_fields_only", map[string]string{"hostname": "web", "motd": "hello"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateUnverifiedMetaKeys(tc.meta)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected CONFIG_INVALID for %v", tc.meta)
				}
				if got := clierrors.Reason(err); got != clierrors.CodeConfigInvalid {
					t.Fatalf("reason = %q, want %q (err: %v)", got, clierrors.CodeConfigInvalid, err)
				}
				if strings.Contains(err.Error(), canary) || strings.Contains(err.Error(), "AAAABROKEN") {
					t.Errorf("error leaked raw key text: %v", err)
				}
			} else if err != nil {
				t.Fatalf("unexpected error for %v: %v", tc.meta, err)
			}
		})
	}
}

type keyFieldTypeCloud struct {
	provision.CloudAPI
	fieldType string
}

func (c *keyFieldTypeCloud) GetImage(context.Context, string) (*provision.ImageDetail, error) {
	return &provision.ImageDetail{
		ID:   "img-1",
		Name: "ubuntu-22.04",
		OS:   "linux",
		MetadataFields: []provision.ImageMetadataField{
			{Name: "name", FieldType: images.TypeLinuxLogin, DefaultValue: "user1", MandatoryGroup: "name"},
			{Name: "hostname", FieldType: images.TypeHostname, MandatoryGroup: "hostname"},
			{Name: "linux_password", FieldType: images.TypeLinuxPassword, MandatoryGroup: "authentication", Sensitive: true},
			{Name: "public_key", FieldType: c.fieldType, MandatoryGroup: "authentication"},
		},
	}, nil
}

func TestResolveAccess_KeyFieldTypesPopulatesSSHKeyFieldsConsistently(t *testing.T) {
	edKey := testValidEd25519Key(t, "owner@example.test")
	dsaKey := testValidDSAKey("legacy@example.test")

	for _, ft := range []string{images.TypePublicKey, images.TypeText, "string", "email"} {
		t.Run("ed25519_"+ft, func(t *testing.T) {
			cloud := &keyFieldTypeCloud{fieldType: ft}
			res, readErr, refuse := resolveAccess(context.Background(), cloud, "img-1", "web", Params{
				Meta: map[string]string{"public_key": edKey},
			})
			if readErr != nil || refuse != nil {
				t.Fatalf("field_type=%q: readErr=%v refuse=%v", ft, readErr, refuse)
			}
			if !res.schemaVerified || !res.keyFieldsComplete || !res.callerMetaKey {
				t.Fatalf("field_type=%q: schemaVerified=%v keyFieldsComplete=%v callerMetaKey=%v, want true/true/true", ft, res.schemaVerified, res.keyFieldsComplete, res.callerMetaKey)
			}
			if !reflect.DeepEqual(res.keyFields, []string{"public_key"}) {
				t.Fatalf("field_type=%q: keyFields=%v, want [public_key]", ft, res.keyFields)
			}
			if res.keyFingerprint != KeyFingerprint(edKey) {
				t.Fatalf("field_type=%q: keyFingerprint=%q, want %q", ft, res.keyFingerprint, KeyFingerprint(edKey))
			}
		})

		t.Run("dsa_"+ft, func(t *testing.T) {
			cloud := &keyFieldTypeCloud{fieldType: ft}
			_, _, refuse := resolveAccess(context.Background(), cloud, "img-1", "web", Params{
				Meta: map[string]string{"public_key": dsaKey},
			})
			if got := clierrors.Reason(refuse); got != clierrors.CodeConfigInvalid {
				t.Fatalf("field_type=%q: reason=%q, want %q (err=%v)", ft, got, clierrors.CodeConfigInvalid, refuse)
			}
		})
	}
}

type customKeyAndNonKeyPublicKeyCloud struct {
	provision.CloudAPI
	publicKeyFieldType string
}

func (c *customKeyAndNonKeyPublicKeyCloud) GetImage(context.Context, string) (*provision.ImageDetail, error) {
	return &provision.ImageDetail{
		ID:   "img-custom-key",
		Name: "ubuntu-22.04",
		OS:   "linux",
		MetadataFields: []provision.ImageMetadataField{
			{Name: "name", FieldType: images.TypeLinuxLogin, DefaultValue: "user1", MandatoryGroup: "name"},
			{Name: "hostname", FieldType: images.TypeHostname, MandatoryGroup: "hostname"},
			{Name: "linux_password", FieldType: images.TypeLinuxPassword, MandatoryGroup: "authentication", Sensitive: true},
			{Name: "custom_key", FieldType: images.TypePublicKey, MandatoryGroup: "authentication"},
			{Name: "public_key", FieldType: c.publicKeyFieldType},
		},
	}, nil
}

type unavailableImageCloud struct {
	provision.CloudAPI
}

func (c *unavailableImageCloud) GetImage(context.Context, string) (*provision.ImageDetail, error) {
	return nil, errors.New("image details unavailable")
}

// D134: when an image declares custom_key (type public_key) alongside a
// non-key public_key field (type info or flag), resolveAccess marks the
// classification complete (keyFieldsComplete=true) and records only custom_key
// in keyFields while preserving the non-key public_key value verbatim.
func TestResolveAccess_D134_CustomKeyWithNonKeyPublicKeyField(t *testing.T) {
	edKey := testValidEd25519Key(t, "owner@example.test")
	dsaKey := testValidDSAKey("legacy@example.test")

	for _, ft := range []string{images.TypeInfo, images.TypeFlag} {
		t.Run("ed25519_public_key_as_"+ft, func(t *testing.T) {
			cloud := &customKeyAndNonKeyPublicKeyCloud{publicKeyFieldType: ft}
			res, readErr, refuse := resolveAccess(context.Background(), cloud, "img-custom-key", "web", Params{
				Meta: map[string]string{
					"custom_key": edKey,
					"public_key": "true",
				},
			})
			if readErr != nil || refuse != nil {
				t.Fatalf("D134 public_key field_type=%q: readErr=%v refuse=%v", ft, readErr, refuse)
			}
			if !res.schemaVerified || !res.keyFieldsComplete || !res.callerMetaKey {
				t.Fatalf("D134 public_key field_type=%q: schemaVerified=%v keyFieldsComplete=%v callerMetaKey=%v, want true/true/true",
					ft, res.schemaVerified, res.keyFieldsComplete, res.callerMetaKey)
			}
			if !reflect.DeepEqual(res.keyFields, []string{"custom_key"}) {
				t.Fatalf("D134 public_key field_type=%q: keyFields=%v, want [custom_key]", ft, res.keyFields)
			}
			if res.static["custom_key"] != edKey {
				t.Errorf("D134 public_key field_type=%q: static[custom_key]=%q, want %q", ft, res.static["custom_key"], edKey)
			}
			if res.static["public_key"] != "true" {
				t.Errorf("D134 public_key field_type=%q: static[public_key]=%q, want %q", ft, res.static["public_key"], "true")
			}
			if res.keyFingerprint != KeyFingerprint(edKey) {
				t.Errorf("D134 public_key field_type=%q: keyFingerprint=%q, want %q", ft, res.keyFingerprint, KeyFingerprint(edKey))
			}
		})

		t.Run("dsa_in_custom_key_with_public_key_as_"+ft, func(t *testing.T) {
			cloud := &customKeyAndNonKeyPublicKeyCloud{publicKeyFieldType: ft}
			_, _, refuse := resolveAccess(context.Background(), cloud, "img-custom-key", "web", Params{
				Meta: map[string]string{
					"custom_key": dsaKey,
					"public_key": "true",
				},
			})
			if got := clierrors.Reason(refuse); got != clierrors.CodeConfigInvalid {
				t.Fatalf("D134 public_key field_type=%q: reason=%q, want %q (err=%v)", ft, got, clierrors.CodeConfigInvalid, refuse)
			}
		})
	}

	t.Run("unverified_schema_leaves_keyFieldsComplete_false", func(t *testing.T) {
		cloud := &unavailableImageCloud{}
		res, readErr, refuse := resolveAccess(context.Background(), cloud, "img-missing", "web", Params{
			Meta: map[string]string{"hostname": "web"},
		})
		if readErr == nil || refuse != nil {
			t.Fatalf("D134 unverified schema: readErr=%v refuse=%v, want non-nil readErr and nil refuse", readErr, refuse)
		}
		if res.schemaVerified || res.keyFieldsComplete {
			t.Fatalf("D134 unverified schema: schemaVerified=%v keyFieldsComplete=%v, want false/false", res.schemaVerified, res.keyFieldsComplete)
		}
	})
}

func TestParseOwnerPublicKey_AuthorizedKeysOptionsAndDSAOptions(t *testing.T) {
	edKey := testValidEd25519Key(t, "user@host")
	rsaKey := testValidRSAKey(t, "rsa@host")
	dsaKey := testValidDSAKey("legacy@host")

	for _, tc := range []struct {
		name   string
		key    string
		baseFP string
	}{
		{"ed25519_no_pty", "no-pty " + edKey, KeyFingerprint(edKey)},
		{"ed25519_no_port_forwarding_no_pty", "no-port-forwarding,no-pty " + edKey, KeyFingerprint(edKey)},
		{"rsa_restrict_no_pty", "restrict,no-pty " + rsaKey, KeyFingerprint(rsaKey)},
	} {
		t.Run("accept_"+tc.name, func(t *testing.T) {
			got, err := ParseOwnerPublicKey("  " + tc.key + "\n")
			if err != nil {
				t.Fatalf("ParseOwnerPublicKey(%q) failed: %v", tc.key, err)
			}
			if got != tc.key {
				t.Errorf("got %q, want verbatim %q", got, tc.key)
			}
			if fp := KeyFingerprint(got); fp != tc.baseFP || fp == "" {
				t.Errorf("KeyFingerprint(%q) = %q, want %q", got, fp, tc.baseFP)
			}
			if err := validateUnverifiedMetaKeys(map[string]string{"public_key": tc.key}); err != nil {
				t.Errorf("validateUnverifiedMetaKeys(%q) failed: %v", tc.key, err)
			}
		})
	}

	for _, lang := range []struct {
		code       string
		wantDSAMsg string
	}{
		{i18n.EN, "unsupported SSH key algorithm ssh-dss (DSA)"},
		{i18n.RU, "неподдерживаемый алгоритм SSH-ключа ssh-dss (DSA)"},
	} {
		t.Run("reject_dsa_"+lang.code, func(t *testing.T) {
			prev := i18n.Lang()
			i18n.SetLang(lang.code)
			t.Cleanup(func() { i18n.SetLang(prev) })

			for _, dsaCase := range []string{
				dsaKey,
				"no-pty " + dsaKey,
				`command="echo hi",no-pty ` + dsaKey,
				edKey + "\n" + dsaKey,
			} {
				_, err := ParseOwnerPublicKey(dsaCase)
				if got := clierrors.Reason(err); got != clierrors.CodeConfigInvalid {
					t.Fatalf("ParseOwnerPublicKey(%q) reason=%q, want CONFIG_INVALID (err=%v)", dsaCase, got, err)
				}
				ce := err.(*clierrors.CLIError)
				if !strings.Contains(ce.Message, lang.wantDSAMsg) {
					t.Errorf("ParseOwnerPublicKey(%q) message=%q, want %q", dsaCase, ce.Message, lang.wantDSAMsg)
				}
				if err := validateUnverifiedMetaKeys(map[string]string{"public_key": dsaCase}); clierrors.Reason(err) != clierrors.CodeConfigInvalid {
					t.Errorf("validateUnverifiedMetaKeys(%q) reason=%q, want CONFIG_INVALID", dsaCase, clierrors.Reason(err))
				}
			}

			// Invalid non-DSA hint must mention FIDO/SK and not forbid authorized_keys options.
			for _, bad := range []string{
				"garbage-key",
				"unknown-opt " + edKey,
				`no-pty="x" ` + edKey,
				"command " + edKey,
			} {
				_, err := ParseOwnerPublicKey(bad)
				if got := clierrors.Reason(err); got != clierrors.CodeConfigInvalid {
					t.Fatalf("lang=%s ParseOwnerPublicKey(%q) reason=%q, want CONFIG_INVALID", lang.code, bad, got)
				}
				ce := err.(*clierrors.CLIError)
				if !strings.Contains(ce.Hint, "FIDO/SK") {
					t.Errorf("lang=%s ParseOwnerPublicKey(%q) hint missing FIDO/SK: %q", lang.code, bad, ce.Hint)
				}
				if strings.Contains(ce.Hint, "without authorized_keys options") || strings.Contains(ce.Hint, "без опций authorized_keys") {
					t.Errorf("lang=%s ParseOwnerPublicKey hint still forbids options: %q", lang.code, ce.Hint)
				}
			}

			// DSA hint must also mention FIDO/SK.
			_, dsaErr := ParseOwnerPublicKey(dsaKey)
			if ce := dsaErr.(*clierrors.CLIError); !strings.Contains(ce.Hint, "FIDO/SK") {
				t.Errorf("lang=%s DSA hint missing FIDO/SK: %q", lang.code, ce.Hint)
			}
		})
	}
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/stack"
	"github.com/shatim-ops/evo-cli/internal/state"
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

// deploy_plan with --ssh-key / ssh_key:
// valid DSA -> CONFIG_INVALID (exit 2) with unsupported DSA diagnosis;
// corrupted string -> CONFIG_INVALID with invalid key diagnosis;
// valid Ed25519 -> plan saved (exit 0).
func TestDeployPlan_SSHKey_DSAAndCorruptedAndEd25519(t *testing.T) {
	dsaKey := testValidDSAKey("legacy@host")
	edKey := testPubKey(t, "user@host")

	t.Run("valid DSA refused as CONFIG_INVALID", func(t *testing.T) {
		r, _ := planRegistry(t, config.Config{Region: planZoneAZ2, Flavor: "auto"})
		text, isErr := r.handlers["deploy_plan"](context.Background(), map[string]any{
			"name":    "web",
			"ssh_key": dsaKey,
		})
		if !isErr {
			t.Fatalf("expected error for DSA ssh_key, got: %s", text)
		}
		var resp map[string]any
		if err := json.Unmarshal([]byte(text), &resp); err != nil {
			t.Fatalf("unmarshal %q: %v", text, err)
		}
		if got, _ := resp["reason"].(string); got != clierrors.CodeConfigInvalid {
			t.Fatalf("reason = %q, want %q (body: %s)", got, clierrors.CodeConfigInvalid, text)
		}
		if errText, _ := resp["error"].(string); !strings.Contains(errText, "ssh-dss") || !strings.Contains(errText, "DSA") {
			t.Errorf("error = %q, want unsupported ssh-dss (DSA)", errText)
		}
		if hint, _ := resp["hint"].(string); !strings.Contains(hint, "ssh-keygen -t ed25519") {
			t.Errorf("hint = %q, want Ed25519 migration hint", hint)
		}
	})

	t.Run("corrupted key refused as malformed", func(t *testing.T) {
		r, _ := planRegistry(t, config.Config{Region: planZoneAZ2, Flavor: "auto"})
		text, isErr := r.handlers["deploy_plan"](context.Background(), map[string]any{
			"name":    "web",
			"ssh_key": "ssh-dss AAAA broken@key",
		})
		if !isErr {
			t.Fatalf("expected error for broken ssh_key, got: %s", text)
		}
		var resp map[string]any
		if err := json.Unmarshal([]byte(text), &resp); err != nil {
			t.Fatalf("unmarshal %q: %v", text, err)
		}
		if got, _ := resp["reason"].(string); got != clierrors.CodeConfigInvalid {
			t.Fatalf("reason = %q, want %q", got, clierrors.CodeConfigInvalid)
		}
		if errText, _ := resp["error"].(string); !strings.Contains(errText, "requires a valid public SSH key") {
			t.Errorf("error = %q, want invalid-key diagnostic", errText)
		}
	})

	t.Run("valid Ed25519 succeeds and saves plan", func(t *testing.T) {
		r, _ := planRegistry(t, config.Config{Region: planZoneAZ2, Flavor: "auto"})
		text, isErr := r.handlers["deploy_plan"](context.Background(), map[string]any{
			"name":    "web",
			"ssh_key": edKey,
		})
		if isErr {
			t.Fatalf("valid Ed25519 deploy_plan failed: %s", text)
		}
		var resp map[string]any
		if err := json.Unmarshal([]byte(text), &resp); err != nil {
			t.Fatalf("unmarshal %q: %v", text, err)
		}
		if id, _ := resp["plan_id"].(string); id == "" {
			t.Errorf("missing plan_id in successful plan: %s", text)
		}
	})
}

// vm create --meta public_key / provision image_metadata.public_key
// without confirmation: valid DSA -> CONFIG_INVALID (before confirmation);
// corrupted string -> CONFIG_INVALID (malformed); valid Ed25519 -> confirmation_required.
func TestProvision_MetaPublicKey_DSAAndCorruptedAndEd25519(t *testing.T) {
	dsaKey := testValidDSAKey("legacy@host")
	edKey := testPubKey(t, "user@host")

	t.Run("valid DSA refused before confirmation as CONFIG_INVALID", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cloud := &ubuntuCloud{cancelCloud{cancel: cancel}}
		r, _ := cancelRegistry(t, cloud)

		text, isErr := withTestApproval(r.handlers["provision"])(ctx, map[string]any{
			"name":           "web",
			"image_metadata": map[string]any{"public_key": dsaKey},
		})
		if !isErr {
			t.Fatalf("expected error for DSA public_key, got: %s", text)
		}
		var resp map[string]any
		if err := json.Unmarshal([]byte(text), &resp); err != nil {
			t.Fatalf("unmarshal %q: %v", text, err)
		}
		if got, _ := resp["reason"].(string); got != clierrors.CodeConfigInvalid {
			t.Fatalf("reason = %q, want %q (body: %s)", got, clierrors.CodeConfigInvalid, text)
		}
		if errText, _ := resp["error"].(string); !strings.Contains(errText, "ssh-dss") || !strings.Contains(errText, "DSA") {
			t.Errorf("error = %q, want unsupported ssh-dss (DSA)", errText)
		}
		if hint, _ := resp["hint"].(string); !strings.Contains(hint, "ssh-keygen -t ed25519") {
			t.Errorf("hint = %q, want Ed25519 migration hint", hint)
		}
	})

	t.Run("corrupted key refused as malformed", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cloud := &ubuntuCloud{cancelCloud{cancel: cancel}}
		r, _ := cancelRegistry(t, cloud)

		text, isErr := withTestApproval(r.handlers["provision"])(ctx, map[string]any{
			"name":           "web",
			"image_metadata": map[string]any{"public_key": "not-a-public-key"},
		})
		if !isErr {
			t.Fatalf("expected error for corrupted public_key, got: %s", text)
		}
		var resp map[string]any
		if err := json.Unmarshal([]byte(text), &resp); err != nil {
			t.Fatalf("unmarshal %q: %v", text, err)
		}
		if got, _ := resp["reason"].(string); got != clierrors.CodeConfigInvalid {
			t.Fatalf("reason = %q, want %q", got, clierrors.CodeConfigInvalid)
		}
		if errText, _ := resp["error"].(string); !strings.Contains(errText, `requires a public SSH key`) {
			t.Errorf("error = %q, want malformed-key diagnostic", errText)
		}
	})

	t.Run("valid Ed25519 reaches confirmation_required", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cloud := &ubuntuCloud{cancelCloud{cancel: cancel}}
		r, _ := cancelRegistry(t, cloud)

		text, isErr := withTestApproval(r.handlers["provision"])(ctx, map[string]any{
			"name":           "web",
			"image_metadata": map[string]any{"public_key": edKey},
		})
		if !isErr {
			t.Fatalf("expected confirmation_required (isErr=true) for Ed25519 without confirmed, got: %s", text)
		}
		var resp map[string]any
		if err := json.Unmarshal([]byte(text), &resp); err != nil {
			t.Fatalf("unmarshal %q: %v", text, err)
		}
		if status, _ := resp["status"].(string); status != "confirmation_required" {
			t.Fatalf("status = %q, want confirmation_required (body: %s)", status, text)
		}
	})
}

// .evo/user_authorized_keys with valid DSA, broken key line, and valid Ed25519
// in both EN and RU.
func TestUserAuthorizedKeys_DSAAndCorruptedAndEd25519(t *testing.T) {
	dsaKey := testValidDSAKey("legacy@host")
	dsaOptKey := `no-pty ` + testValidDSAKey("opt@host")
	edKey := testPubKey(t, "user@host")
	edPub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(edKey))
	if err != nil {
		t.Fatal(err)
	}
	edFP := ssh.FingerprintSHA256(edPub)

	for _, lang := range []struct {
		code       string
		wantPrefix string
		wantDSA    string
		wantSuffix string
		wantBroken string
		wantBad    string
		forbidSub  string
	}{
		{
			code:       i18n.EN,
			wantPrefix: "line ",
			wantDSA:    "unsupported ssh-dss (DSA) public key",
			wantSuffix: "; not sent to the VM",
			wantBroken: "not a valid ssh-dss public key",
			wantBad:    "not an authorized_keys entry",
			forbidSub:  "not a valid ssh-dss",
		},
		{
			code:       i18n.RU,
			wantPrefix: "строка ",
			wantDSA:    "неподдерживаемый публичный ключ ssh-dss (DSA)",
			wantSuffix: "; на ВМ не отправляется",
			wantBroken: "некорректный публичный ключ ssh-dss",
			wantBad:    "не запись authorized_keys",
			forbidSub:  "not sent to the VM",
		},
	} {
		t.Run("unit_"+lang.code, func(t *testing.T) {
			prev := i18n.Lang()
			i18n.SetLang(lang.code)
			t.Cleanup(func() { i18n.SetLang(prev) })

			dir := t.TempDir()
			keyDir := filepath.Join(dir, ".evo")
			if err := os.MkdirAll(keyDir, 0o700); err != nil {
				t.Fatal(err)
			}
			content := strings.Join([]string{
				dsaKey,
				dsaOptKey,
				"ssh-dss AAAA broken@key",
				"not-an-entry",
				edKey,
			}, "\n") + "\n"
			if err := os.WriteFile(filepath.Join(keyDir, userKeysFile), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}

			keys, rejected, _ := loadUserKeyLines(dir)
			if len(keys) != 1 || keys[0] != edKey {
				t.Fatalf("keys = %v, want only Ed25519 key", keys)
			}
			shown := describeUserKeys(keys, rejected)
			if len(shown) != 5 {
				t.Fatalf("shown len = %d, want 5: %v", len(shown), shown)
			}
			if shown[0]["type"] != "ssh-ed25519" || shown[0]["fingerprint"] != edFP {
				t.Errorf("shown[0] = %v, want Ed25519 with fingerprint %s", shown[0], edFP)
			}
			for _, idx := range []int{1, 2} {
				msg, _ := shown[idx]["error"].(string)
				if !strings.HasPrefix(msg, lang.wantPrefix) || !strings.Contains(msg, lang.wantDSA) || !strings.HasSuffix(msg, lang.wantSuffix) {
					t.Errorf("shown[%d] = %q, want prefix %q, %q, suffix %q", idx, msg, lang.wantPrefix, lang.wantDSA, lang.wantSuffix)
				}
				if strings.Contains(msg, lang.forbidSub) {
					t.Errorf("shown[%d] contains forbidden %q: %q", idx, lang.forbidSub, msg)
				}
			}
			if msg, _ := shown[3]["error"].(string); !strings.Contains(msg, lang.wantBroken) || !strings.HasSuffix(msg, lang.wantSuffix) {
				t.Errorf("shown[3] (broken ssh-dss) = %q, want %q + %q", msg, lang.wantBroken, lang.wantSuffix)
			}
			if msg, _ := shown[4]["error"].(string); !strings.Contains(msg, lang.wantBad) || !strings.HasSuffix(msg, lang.wantSuffix) {
				t.Errorf("shown[4] (garbage) = %q, want %q + %q", msg, lang.wantBad, lang.wantSuffix)
			}
		})
	}

	t.Run("deploy_plan with DSA-only user_authorized_keys excludes it", func(t *testing.T) {
		r, dir := planRegistry(t, config.Config{Region: planZoneAZ2, Flavor: "auto"})
		keyDir := config.DataDir(dir)
		if err := os.MkdirAll(keyDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(keyDir, userKeysFile), []byte(dsaKey+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		text, isErr := r.handlers["deploy_plan"](context.Background(), map[string]any{"name": "web"})
		if isErr {
			t.Fatalf("deploy_plan with DSA user_authorized_keys failed: %s", text)
		}
		var view struct {
			Keys []map[string]string `json:"user_ssh_keys"`
		}
		if err := json.Unmarshal([]byte(text), &view); err != nil {
			t.Fatal(err)
		}
		if len(view.Keys) != 1 {
			t.Fatalf("user_ssh_keys = %v, want 1 entry", view.Keys)
		}
		msg := view.Keys[0]["error"]
		if !strings.Contains(msg, "unsupported ssh-dss (DSA)") || !strings.Contains(msg, "not sent to the VM") {
			t.Errorf("user_ssh_keys[0].error = %q", msg)
		}
	})
}

type fakeUserKeysSSH struct {
	connectFn func(attempt int) error
	attempts  *atomic.Int32
}

func (f *fakeUserKeysSSH) Connect(_ context.Context, _ string, _ int, _ string, _ []byte, _ string) error {
	n := int(f.attempts.Add(1))
	return f.connectFn(n)
}
func (f *fakeUserKeysSSH) Exec(_ context.Context, _ string) (string, error) { return "", nil }
func (f *fakeUserKeysSSH) Close() error                                     { return nil }
func (f *fakeUserKeysSSH) HostKeyLine() string                              { return "127.0.0.1 ssh-ed25519 AAAA" }

// LOW 2: appendUserKeys stops immediately on permanent SSH host-key errors
// (SSH_HOST_KEY_UNSUPPORTED, SSH_HOST_KEY_CHANGED) while still retrying
// transient SSH_AUTH_FAILED on a freshly booted VM.
func TestAppendUserKeys_PermanentHostKeyStopsImmediatelyButAuthFailedRetries(t *testing.T) {
	origNew := newUserKeysSSH
	origWait := userKeysRetryWait
	userKeysRetryWait = time.Millisecond
	t.Cleanup(func() {
		newUserKeysSSH = origNew
		userKeysRetryWait = origWait
	})

	for _, code := range []string{clierrors.CodeSSHHostKeyUnsupported, clierrors.CodeSSHHostKeyChanged} {
		t.Run("permanent_"+code+"_no_retry", func(t *testing.T) {
			var attempts atomic.Int32
			newUserKeysSSH = func() userKeysSSHClient {
				return &fakeUserKeysSSH{
					attempts: &attempts,
					connectFn: func(int) error {
						return clierrors.New(code, "permanent host key failure", "hint")
					},
				}
			}
			_, err := appendUserKeys(context.Background(), "127.0.0.1", "user1", nil, []string{"ssh-ed25519 AAAA test@host"})
			if got := clierrors.Reason(err); got != code {
				t.Fatalf("reason = %q, want %q", got, code)
			}
			if got := attempts.Load(); got != 1 {
				t.Errorf("Connect attempts = %d, want 1 (must stop on permanent host key error)", got)
			}
		})
	}

	t.Run("transient_SSH_AUTH_FAILED_retries_and_succeeds", func(t *testing.T) {
		var attempts atomic.Int32
		newUserKeysSSH = func() userKeysSSHClient {
			return &fakeUserKeysSSH{
				attempts: &attempts,
				connectFn: func(n int) error {
					if n == 1 {
						return clierrors.New(clierrors.CodeSSHAuthFailed, "key not yet installed by cloud-init", "hint")
					}
					return nil
				},
			}
		}
		hk, err := appendUserKeys(context.Background(), "127.0.0.1", "user1", nil, []string{"ssh-ed25519 AAAA test@host"})
		if err != nil {
			t.Fatalf("appendUserKeys failed after transient SSH_AUTH_FAILED: %v", err)
		}
		if hk == "" {
			t.Error("expected host key line after successful retry")
		}
		if got := attempts.Load(); got != 2 {
			t.Errorf("Connect attempts = %d, want 2", got)
		}
	})
}

// MEDIUM 2 (unit): deployPlanDelivery rejects a saved plan with an explicit DSA
// key uniformly across personal CLI, stdio MCP, and HTTP MCP even when the
// image also generates a password, while accepting an Ed25519 legacy plan.
func TestDeployPlanDelivery_LegacyDSAPlanRefusedAllModes(t *testing.T) {
	const sentinelComment = "SENTINEL-LEGACY-DSA-COMMENT@example.test"
	dsaKey := testValidDSAKey(sentinelComment)
	edKey := testPubKey(t, "owner@example.test")

	eng := &engine.Engine{
		Config:    config.Config{},
		SSHPubKey: testPubKey(t, "agent@evo"),
	}

	dsaPlan := &deployplan.Plan{
		PlanID:             "plan-legacy-dsa",
		MetaSchemaVerified: true,
		CallerSSHKey:       true,
		SSHKeyFields:       []string{"public_key"},
		PublicKey:          dsaKey,
		MetaStatic:         map[string]string{"public_key": dsaKey, "name": "user1", "hostname": "web"},
		MetaFields:         []string{"linux_password"},
	}
	edPlan := &deployplan.Plan{
		PlanID:             "plan-legacy-ed",
		MetaSchemaVerified: true,
		CallerSSHKey:       true,
		SSHKeyFields:       []string{"public_key"},
		SSHKeyFingerprint:  deployplan.KeyFingerprint(edKey),
		PublicKey:          edKey,
		MetaStatic:         map[string]string{"public_key": edKey, "name": "user1", "hostname": "web"},
		MetaFields:         []string{"linux_password"},
	}

	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"cli_personal", WithVMAccessMode(context.Background(), VMAccessPersonal)},
		{"mcp_stdio", WithVMAccessMode(context.Background(), VMAccessLocal)},
		{"mcp_http", WithVMAccessMode(context.Background(), VMAccessHTTP)},
	} {
		t.Run(tc.name+"_dsa_refused", func(t *testing.T) {
			_, _, _, err := deployPlanDelivery(tc.ctx, eng, dsaPlan)
			if err == nil {
				t.Fatalf("%s: expected CONFIG_INVALID for legacy DSA plan", tc.name)
			}
			if got := clierrors.Reason(err); got != clierrors.CodeConfigInvalid {
				t.Fatalf("%s: reason = %q, want %q (err: %v)", tc.name, got, clierrors.CodeConfigInvalid, err)
			}
			ce := err.(*clierrors.CLIError)
			if !strings.Contains(ce.Message, "ssh-dss") || !strings.Contains(ce.Hint, "deploy_plan") {
				t.Errorf("%s: message=%q hint=%q", tc.name, ce.Message, ce.Hint)
			}
			if strings.Contains(ce.Message+ce.Hint, sentinelComment) || strings.Contains(ce.Message+ce.Hint, real1024DSAPubBlobB64[:24]) {
				t.Errorf("%s: raw DSA key or comment leaked into error: %s / %s", tc.name, ce.Message, ce.Hint)
			}
		})

		t.Run(tc.name+"_ed25519_allowed", func(t *testing.T) {
			_, filled, _, err := deployPlanDelivery(tc.ctx, eng, edPlan)
			if err != nil {
				t.Fatalf("%s: legacy Ed25519 plan unexpectedly refused: %v", tc.name, err)
			}
			if !filled.CallerKey {
				t.Errorf("%s: expected CallerKey=true for valid Ed25519 plan", tc.name)
			}
		})
	}
}

// D134: keyName must never quote raw unparseable key blobs or canary comments,
// and must emit a safe localized label for unparseable and unsupported DSA keys.
func TestKeyName_UnparseableNeverLeaksRawText(t *testing.T) {
	const canary = "CANARY-KEYNAME-SECRET@example.test"
	validDSA := testValidDSAKey(canary)

	for _, lang := range []struct {
		code        string
		wantUnrecog string
		wantDSA     string
	}{
		{code: i18n.EN, wantUnrecog: "unrecognized SSH public key", wantDSA: "unsupported ssh-dss (DSA) key"},
		{code: i18n.RU, wantUnrecog: "нераспознанный публичный SSH-ключ", wantDSA: "неподдерживаемый ключ ssh-dss (DSA)"},
	} {
		t.Run(lang.code, func(t *testing.T) {
			prev := i18n.Lang()
			i18n.SetLang(lang.code)
			t.Cleanup(func() { i18n.SetLang(prev) })

			for _, bad := range []string{
				images.SSHKeyAlgoDSA + " AAAABROKEN " + canary,
				"ssh-ed25519 AAAABROKEN " + canary,
				"garbage-line " + canary,
			} {
				got := keyName(bad)
				if got != lang.wantUnrecog {
					t.Errorf("keyName(%q) = %q, want %q", bad, got, lang.wantUnrecog)
				}
				if strings.Contains(got, canary) || strings.Contains(got, "AAAABROKEN") {
					t.Errorf("keyName(%q) leaked raw text: %q", bad, got)
				}
			}

			gotDSA := keyName(validDSA)
			if gotDSA != lang.wantDSA {
				t.Errorf("keyName(validDSA) = %q, want %q", gotDSA, lang.wantDSA)
			}
			if strings.Contains(gotDSA, canary) || strings.Contains(gotDSA, real1024DSAPubBlobB64[:24]) {
				t.Errorf("keyName(validDSA) leaked raw key or comment: %q", gotDSA)
			}
		})
	}
}

type unavailableDetailsFaultCloud struct {
	*faultCloud
}

func (c *unavailableDetailsFaultCloud) GetImage(context.Context, string) (*provision.ImageDetail, error) {
	return nil, errors.New("image details temporarily unavailable")
}

type ubuntuMetaFaultCloud struct {
	*faultCloud
}

func (c *ubuntuMetaFaultCloud) GetImage(context.Context, string) (*provision.ImageDetail, error) {
	return &provision.ImageDetail{
		ID:          faultImage,
		Name:        "ubuntu-22.04",
		DisplayName: "Ubuntu 22.04",
		OS:          "linux",
		MetadataFields: []provision.ImageMetadataField{
			{Name: "name", FieldType: images.TypeLinuxLogin, DefaultValue: "user1", MandatoryGroup: "name"},
			{Name: "public_key", FieldType: images.TypePublicKey, MandatoryGroup: "authentication"},
			{Name: "linux_password", FieldType: images.TypeLinuxPassword, MandatoryGroup: "authentication", Sensitive: true},
			{Name: "hostname", FieldType: images.TypeHostname, MandatoryGroup: "hostname"},
		},
	}, nil
}

type passwordDescriptionFaultCloud struct {
	*faultCloud
	lastCreateReq provision.CreateVMRequest
}

func (c *passwordDescriptionFaultCloud) GetImage(context.Context, string) (*provision.ImageDetail, error) {
	return &provision.ImageDetail{
		ID:          faultImage,
		Name:        "ubuntu-22.04",
		DisplayName: "Ubuntu 22.04",
		OS:          "linux",
		MetadataFields: []provision.ImageMetadataField{
			{Name: "name", FieldType: images.TypeLinuxLogin, DefaultValue: "user1", MandatoryGroup: "name"},
			{Name: "linux_password", FieldType: images.TypeLinuxPassword, MandatoryGroup: "authentication", Sensitive: true},
			{Name: "hostname", FieldType: images.TypeHostname, MandatoryGroup: "hostname"},
			{Name: "description", FieldType: images.TypeText},
		},
	}, nil
}

func (c *passwordDescriptionFaultCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.lastCreateReq = req
	return c.faultCloud.CreateVM(ctx, req)
}

func countCallPrefix(calls []string, prefix string) int {
	n := 0
	for _, call := range calls {
		if strings.HasPrefix(call, prefix) {
			n++
		}
	}
	return n
}

func newNamedImageRegistry(t *testing.T, cloud provision.CloudAPI, imageID, imageName string) (*Registry, string) {
	t.Helper()
	faultToolsIsolate(t)
	dir := t.TempDir()
	deployKey := testPubKey(t, "agent@evo")
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config: config.Config{
				ProjectID: faultProject,
				Region:    faultZone,
				ImageID:   imageID,
				Image:     imageName,
				Flavor:    "low-1-1",
				DiskSize:  10,
				KeyID:     "k",
				Secret:    "s",
			},
			Auth:      staticToken{},
			Cloud:     cloud,
			Printer:   output.NewWithWriter(&buf, output.ModeText, false),
			StateDir:  dir,
			SSHKeyPEM: []byte("fake-key"),
			SSHPubKey: deployKey,
			Timings:   faultToolsTimings(),
		}, nil
	})
	r.SetStateDir(dir)
	return r, dir
}

// D134: provision must refuse explicit DSA keys BEFORE both consent branches:
//  1. when the image is resolved by name but GetImage temporarily fails (BootImage == nil);
//  2. when an unanswered lost floating IP receipt exists (must NOT return
//     confirmation_required / read_tool=list_floating_ips and must NOT flip
//     Answered from false to true).
func TestProvision_DSA_BeforeConsent_UnavailableCatalogAndLostFIP(t *testing.T) {
	dsaKey := testValidDSAKey("legacy@host")
	dsaMultiline := "# legacy comment\n" + dsaKey
	dsaNoPty := "no-pty " + dsaKey
	edKey := testPubKey(t, "owner@host")

	t.Run("boot_image_nil_dsa_refused_before_consent", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			key  string
		}{
			{"plain_dsa", dsaKey},
			{"multiline_dsa", dsaMultiline},
			{"no_pty_dsa", dsaNoPty},
		} {
			t.Run(tc.name, func(t *testing.T) {
				base := &faultCloud{}
				cloud := &unavailableDetailsFaultCloud{faultCloud: base}
				r, _ := newNamedImageRegistry(t, cloud, "", "ubuntu-22.04")

				text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
					"name":           "web",
					"image_metadata": map[string]any{"public_key": tc.key},
				})
				if !isErr {
					t.Fatalf("expected error for DSA with BootImage==nil, got: %s", text)
				}
				resp := faultJSON(t, text)
				if got, _ := resp["reason"].(string); got != clierrors.CodeConfigInvalid {
					t.Fatalf("reason = %q, want %q (body: %s)", got, clierrors.CodeConfigInvalid, text)
				}
				if status, _ := resp["status"].(string); status == "confirmation_required" {
					t.Fatalf("got confirmation_required for DSA with BootImage==nil: %s", text)
				}
				if errText, _ := resp["error"].(string); !strings.Contains(errText, "ssh-dss") || !strings.Contains(errText, "DSA") {
					t.Errorf("error = %q, want ssh-dss (DSA)", errText)
				}
				calls := base.callLog()
				if vms, fips := countCallPrefix(calls, "CreateVM"), countCallPrefix(calls, "CreateFloatingIP"); vms != 0 || fips != 0 {
					t.Errorf("cloud writes on refused DSA: VM=%d FIP=%d (%v)", vms, fips, calls)
				}
			})
		}

		t.Run("positive_control_ed25519_reaches_confirmation", func(t *testing.T) {
			base := &faultCloud{}
			cloud := &unavailableDetailsFaultCloud{faultCloud: base}
			r, _ := newNamedImageRegistry(t, cloud, "", "ubuntu-22.04")

			text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
				"name":           "web",
				"image_metadata": map[string]any{"public_key": edKey},
			})
			if !isErr {
				t.Fatalf("expected confirmation_required (isErr=true), got: %s", text)
			}
			resp := faultJSON(t, text)
			if status, _ := resp["status"].(string); status != "confirmation_required" {
				t.Fatalf("status = %q, want confirmation_required (body: %s)", status, text)
			}
			calls := base.callLog()
			if vms, fips := countCallPrefix(calls, "CreateVM"), countCallPrefix(calls, "CreateFloatingIP"); vms != 0 || fips != 0 {
				t.Errorf("cloud writes on preview: VM=%d FIP=%d (%v)", vms, fips, calls)
			}
		})
	})

	for _, mode := range []struct {
		name      string
		bootImage bool
	}{
		{"lost_fip_receipt_with_boot_image", true},
		{"lost_fip_receipt_with_boot_image_nil", false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				key  string
			}{
				{"plain_dsa", dsaKey},
				{"multiline_dsa", dsaMultiline},
			} {
				t.Run(tc.name, func(t *testing.T) {
					base := &faultCloud{}
					var r *Registry
					var dir string
					if mode.bootImage {
						r, dir = newNamedImageRegistry(t, &ubuntuMetaFaultCloud{faultCloud: base}, faultImage, "")
					} else {
						r, dir = newNamedImageRegistry(t, &unavailableDetailsFaultCloud{faultCloud: base}, "", "ubuntu-22.04")
					}
					mark := state.LostFloatingIP{
						RequestedAt: time.Now().UTC(),
						ProjectID:   faultProject,
						VMName:      "web",
						Name:        "web-fip",
						Answered:    false,
					}
					if err := state.Write(state.DefaultPath(dir), &state.File{
						Version:         1,
						LostFloatingIPs: []state.LostFloatingIP{mark},
					}); err != nil {
						t.Fatal(err)
					}

					fipBefore := countCallPrefix(base.callLog(), "CreateFloatingIP")
					text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
						"name":           "web",
						"image_metadata": map[string]any{"public_key": tc.key},
					})
					if !isErr {
						t.Fatalf("expected error for DSA with lost FIP receipt, got: %s", text)
					}
					resp := faultJSON(t, text)
					if got, _ := resp["reason"].(string); got != clierrors.CodeConfigInvalid {
						t.Fatalf("reason = %q, want %q (body: %s)", got, clierrors.CodeConfigInvalid, text)
					}
					if status, _ := resp["status"].(string); status == "confirmation_required" {
						t.Fatalf("returned confirmation_required instead of CONFIG_INVALID: %s", text)
					}
					if _, hasInterrupted := resp["interrupted"]; hasInterrupted {
						t.Fatalf("returned lost-FIP interrupted prompt on DSA refusal: %s", text)
					}
					sf, err := state.Read(state.DefaultPath(dir))
					if err != nil {
						t.Fatalf("state.Read: %v", err)
					}
					if len(sf.LostFloatingIPs) != 1 || sf.LostFloatingIPs[0].Answered {
						t.Fatalf("lost FIP receipt mutated on DSA refusal: %+v (want Answered=false)", sf.LostFloatingIPs)
					}
					calls := base.callLog()
					if vms := countCallPrefix(calls, "CreateVM"); vms != 0 {
						t.Errorf("VM creates = %d, want 0 (%v)", vms, calls)
					}
					if fipDelta := countCallPrefix(calls, "CreateFloatingIP") - fipBefore; fipDelta != 0 {
						t.Errorf("FIP creates delta = %d, want 0 (%v)", fipDelta, calls)
					}
				})
			}

			t.Run("positive_control_ed25519_still_asks_lost_fip", func(t *testing.T) {
				base := &faultCloud{}
				var r *Registry
				var dir string
				if mode.bootImage {
					r, dir = newNamedImageRegistry(t, &ubuntuMetaFaultCloud{faultCloud: base}, faultImage, "")
				} else {
					r, dir = newNamedImageRegistry(t, &unavailableDetailsFaultCloud{faultCloud: base}, "", "ubuntu-22.04")
				}
				mark := state.LostFloatingIP{
					RequestedAt: time.Now().UTC(),
					ProjectID:   faultProject,
					VMName:      "web",
					Name:        "web-fip",
					Answered:    false,
				}
				if err := state.Write(state.DefaultPath(dir), &state.File{
					Version:         1,
					LostFloatingIPs: []state.LostFloatingIP{mark},
				}); err != nil {
					t.Fatal(err)
				}

				text, _ := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
					"name":           "web",
					"image_metadata": map[string]any{"public_key": edKey},
				})
				resp := faultJSON(t, text)
				interrupted, _ := resp["interrupted"].(map[string]any)
				if resp["status"] != "confirmation_required" || interrupted["read_tool"] != "list_floating_ips" {
					t.Fatalf("expected lost-FIP confirmation_required for Ed25519, got: %s", text)
				}
			})
		})
	}
}

// D134: verified vs unverified image metadata schemas in deploy_plan / deploy_apply:
//
//	(a) When the image schema is verified (MetaSchemaVerified == true) with 0
//	    public_key fields and a text field like "description", password-access
//	    plans carrying "ssh-rsa migration guide" and "Migration guide for ssh-rsa"
//	    must pass both deploy_plan and deploy_apply without false-positive
//	    key-prefix heuristic rejection.
//	(b) When the schema is unverified (MetaSchemaVerified == false), an explicit
//	    DSA key (or corrupt ssh-dss line) in a non-standard field must still be
//	    refused with CONFIG_INVALID before consent and with 0 cloud writes.
func TestDeployPlanAndApply_VerifiedSchemaTextFieldWithSSHPrefix(t *testing.T) {
	for _, desc := range []string{
		"ssh-rsa migration guide",
		"Migration guide for ssh-rsa",
	} {
		for _, mode := range []struct {
			name     string
			ctx      context.Context
			withPass bool
		}{
			{"personal_generated_password", WithVMAccessMode(context.Background(), VMAccessPersonal), false},
			{"local_caller_password", context.Background(), true},
		} {
			t.Run(mode.name+"/"+desc, func(t *testing.T) {
				base := &faultCloud{imagePassword: true, noDial: true}
				cloud := &passwordDescriptionFaultCloud{faultCloud: base}
				r, dir := newNamedImageRegistry(t, cloud, faultImage, "")

				metaArg := map[string]any{"description": desc}
				if mode.withPass {
					metaArg["linux_password"] = "Pass-1234567890!"
				}
				planText, isErr := r.handlers["deploy_plan"](mode.ctx, map[string]any{
					"name":           "web",
					"image_metadata": metaArg,
				})
				if isErr {
					t.Fatalf("deploy_plan refused verified text description %q: %s", desc, planText)
				}
				planResp := faultJSON(t, planText)
				planID, _ := planResp["plan_id"].(string)
				if planID == "" {
					t.Fatalf("missing plan_id: %s", planText)
				}
				saved, err := deployplan.Load(dir, planID)
				if err != nil {
					t.Fatalf("deployplan.Load: %v", err)
				}
				if !saved.MetaSchemaVerified {
					t.Fatalf("expected MetaSchemaVerified=true, got false")
				}
				if len(saved.SSHKeyFields) != 0 {
					t.Fatalf("expected 0 SSHKeyFields for password-only image, got %v", saved.SSHKeyFields)
				}
				if saved.MetaStatic["description"] != desc {
					t.Fatalf("saved MetaStatic[description] = %q, want %q", saved.MetaStatic["description"], desc)
				}

				// Unconfirmed deploy_apply reaches confirmation_required (not CONFIG_INVALID).
				previewText, isErr := r.handlers["deploy_apply"](mode.ctx, map[string]any{"plan_id": planID})
				if !isErr {
					t.Fatalf("expected confirmation_required, got: %s", previewText)
				}
				previewResp := faultJSON(t, previewText)
				if status, _ := previewResp["status"].(string); status != "confirmation_required" {
					t.Fatalf("unconfirmed deploy_apply status = %q (reason=%v), want confirmation_required (%s)", status, previewResp["reason"], previewText)
				}

				// Confirmed deploy_apply succeeds and sends description verbatim.
				applyText, isErr := r.handlers["deploy_apply"](mode.ctx, map[string]any{"plan_id": planID, "confirmed": true})
				if isErr {
					t.Fatalf("confirmed deploy_apply failed for description %q: %s", desc, applyText)
				}
				if got := cloud.lastCreateReq.ImageMetadata["description"]; got != desc {
					t.Errorf("CreateVM ImageMetadata[description] = %q, want %q", got, desc)
				}
			})
		}
	}

	t.Run("unverified_schema_nonstandard_dsa_still_refused", func(t *testing.T) {
		dsaKey := testValidDSAKey("legacy@host")
		corruptDSA := images.SSHKeyAlgoDSA + " AAAABROKEN canary@host"
		for _, tc := range []struct {
			name   string
			planID string
			val    string
		}{
			{"valid_dsa", "plan-000000000901", dsaKey},
			{"corrupt_dsa", "plan-000000000902", corruptDSA},
		} {
			t.Run(tc.name, func(t *testing.T) {
				base := &faultCloud{}
				r, dir := newNamedImageRegistry(t, base, faultImage, "")
				plan := faultPlan()
				plan.PlanID = tc.planID
				plan.MetaSchemaVerified = false
				plan.SSHKeyFields = nil
				plan.MetaStatic = map[string]string{
					"name":             "user1",
					"hostname":         "web",
					"custom_admin_key": tc.val,
				}
				if err := deployplan.Save(dir, plan); err != nil {
					t.Fatal(err)
				}

				text, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID})
				if !isErr {
					t.Fatalf("expected CONFIG_INVALID for unverified plan with %s, got: %s", tc.name, text)
				}
				resp := faultJSON(t, text)
				if got, _ := resp["reason"].(string); got != clierrors.CodeConfigInvalid {
					t.Fatalf("reason = %q, want %q (body: %s)", got, clierrors.CodeConfigInvalid, text)
				}
				calls := base.callLog()
				if vms, fips := countCallPrefix(calls, "CreateVM"), countCallPrefix(calls, "CreateFloatingIP"); vms != 0 || fips != 0 {
					t.Errorf("cloud writes on refused unverified plan: VM=%d FIP=%d (%v)", vms, fips, calls)
				}
			})
		}
	})
}

// D134: validateSavedPlanKeys must distinguish verified text metadata fields
// from key fields and unverified legacy plans using the same public DSA key
// example:
//
//  1. In a declared text field ("description") of a verified image schema
//     (MetaSchemaVerified == true, len(SSHKeyFields) == 0), deploy_plan saves
//     the plan, unconfirmed deploy_apply reaches confirmation_required, and
//     confirmed deploy_apply passes description to CreateVM byte-for-byte.
//  2. In a key field (public_key / SSHKeyFields, or plan.PublicKey) and in a
//     non-standard field of an unverified legacy plan (MetaSchemaVerified == false),
//     the same DSA key example fails with CONFIG_INVALID before consent and
//     with zero CreateVM / CreateFloatingIP calls.
func TestDeployPlanAndApply_VerifiedSchemaTextFieldWithDSAExample(t *testing.T) {
	dsaExample := testValidDSAKey("migration-example@example.test")
	if !images.ContainsUnsupportedDSAKey(dsaExample, true) {
		t.Fatalf("test fixture is not recognized as an unsupported DSA key")
	}

	t.Run("verified_text_description_preserves_dsa_example", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			desc string
		}{
			{"single_line", dsaExample},
			{"multiline_guide", "Legacy key migration example:\n" + dsaExample},
		} {
			for _, mode := range []struct {
				name     string
				ctx      context.Context
				withPass bool
			}{
				{"personal_generated_password", WithVMAccessMode(context.Background(), VMAccessPersonal), false},
				{"local_caller_password", context.Background(), true},
			} {
				t.Run(mode.name+"/"+tc.name, func(t *testing.T) {
					base := &faultCloud{imagePassword: true, noDial: true}
					cloud := &passwordDescriptionFaultCloud{faultCloud: base}
					r, dir := newNamedImageRegistry(t, cloud, faultImage, "")

					metaArg := map[string]any{"description": tc.desc}
					if mode.withPass {
						metaArg["linux_password"] = "Pass-1234567890!"
					}
					planText, isErr := r.handlers["deploy_plan"](mode.ctx, map[string]any{
						"name":           "web",
						"image_metadata": metaArg,
					})
					if isErr {
						t.Fatalf("deploy_plan refused verified text description: %s", planText)
					}
					planResp := faultJSON(t, planText)
					planID, _ := planResp["plan_id"].(string)
					if planID == "" {
						t.Fatalf("missing plan_id: %s", planText)
					}
					saved, err := deployplan.Load(dir, planID)
					if err != nil {
						t.Fatalf("deployplan.Load: %v", err)
					}
					if !saved.MetaSchemaVerified {
						t.Fatalf("expected MetaSchemaVerified=true, got false")
					}
					if len(saved.SSHKeyFields) != 0 {
						t.Fatalf("expected 0 SSHKeyFields for password-only image, got %v", saved.SSHKeyFields)
					}
					if saved.MetaStatic["description"] != tc.desc {
						t.Fatalf("saved MetaStatic[description] = %q, want %q", saved.MetaStatic["description"], tc.desc)
					}

					previewText, isErr := r.handlers["deploy_apply"](mode.ctx, map[string]any{"plan_id": planID})
					if !isErr {
						t.Fatalf("expected confirmation_required, got: %s", previewText)
					}
					previewResp := faultJSON(t, previewText)
					if status, _ := previewResp["status"].(string); status != "confirmation_required" {
						t.Fatalf("unconfirmed deploy_apply status = %q (reason=%v), want confirmation_required (%s)", status, previewResp["reason"], previewText)
					}
					previewCalls := base.callLog()
					if vms, fips := countCallPrefix(previewCalls, "CreateVM"), countCallPrefix(previewCalls, "CreateFloatingIP"); vms != 0 || fips != 0 {
						t.Fatalf("cloud writes before confirmation: VM=%d FIP=%d (%v)", vms, fips, previewCalls)
					}

					applyText, isErr := r.handlers["deploy_apply"](mode.ctx, map[string]any{"plan_id": planID, "confirmed": true})
					if isErr {
						t.Fatalf("confirmed deploy_apply failed for verified text description: %s", applyText)
					}
					if got := cloud.lastCreateReq.ImageMetadata["description"]; got != tc.desc {
						t.Errorf("CreateVM ImageMetadata[description] = %q, want %q", got, tc.desc)
					}
				})
			}
		}
	})

	t.Run("dsa_example_refused_in_key_and_unverified_fields", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			planID string
			mutate func(*deployplan.Plan)
		}{
			{
				name:   "verified_ssh_key_field",
				planID: "plan-000000000911",
				mutate: func(p *deployplan.Plan) {
					p.MetaSchemaVerified = true
					p.PublicKey = ""
					p.SSHKeyFields = []string{"public_key"}
					p.MetaStatic = map[string]string{
						"name":       "user1",
						"hostname":   "web",
						"public_key": dsaExample,
					}
				},
			},
			{
				name:   "verified_plan_public_key",
				planID: "plan-000000000912",
				mutate: func(p *deployplan.Plan) {
					p.MetaSchemaVerified = true
					p.PublicKey = dsaExample
					p.SSHKeyFields = nil
					p.MetaStatic = map[string]string{
						"name":     "user1",
						"hostname": "web",
					}
				},
			},
			{
				name:   "unverified_nonstandard_field",
				planID: "plan-000000000913",
				mutate: func(p *deployplan.Plan) {
					p.MetaSchemaVerified = false
					p.PublicKey = ""
					p.SSHKeyFields = nil
					p.MetaStatic = map[string]string{
						"name":             "user1",
						"hostname":         "web",
						"custom_admin_key": dsaExample,
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				base := &faultCloud{}
				r, dir := newNamedImageRegistry(t, base, faultImage, "")
				plan := faultPlan()
				plan.PlanID = tc.planID
				tc.mutate(plan)
				if err := deployplan.Save(dir, plan); err != nil {
					t.Fatal(err)
				}

				text, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID})
				if !isErr {
					t.Fatalf("expected CONFIG_INVALID for %s, got: %s", tc.name, text)
				}
				resp := faultJSON(t, text)
				if got, _ := resp["reason"].(string); got != clierrors.CodeConfigInvalid {
					t.Fatalf("reason = %q, want %q (body: %s)", got, clierrors.CodeConfigInvalid, text)
				}
				if status, _ := resp["status"].(string); status == "confirmation_required" {
					t.Fatalf("returned confirmation_required instead of CONFIG_INVALID: %s", text)
				}
				calls := base.callLog()
				if vms, fips := countCallPrefix(calls, "CreateVM"), countCallPrefix(calls, "CreateFloatingIP"); vms != 0 || fips != 0 {
					t.Errorf("cloud writes on refused plan: VM=%d FIP=%d (%v)", vms, fips, calls)
				}
			})
		}
	})
}

type publicKeyFieldTypeFaultCloud struct {
	*faultCloud
	fieldType string
}

func (c *publicKeyFieldTypeFaultCloud) GetImage(context.Context, string) (*provision.ImageDetail, error) {
	return &provision.ImageDetail{
		ID:          faultImage,
		Name:        "ubuntu-22.04",
		DisplayName: "Ubuntu 22.04",
		OS:          "linux",
		MetadataFields: []provision.ImageMetadataField{
			{Name: "name", FieldType: images.TypeLinuxLogin, DefaultValue: "user1", MandatoryGroup: "name"},
			{Name: "hostname", FieldType: images.TypeHostname, MandatoryGroup: "hostname"},
			{Name: "linux_password", FieldType: images.TypeLinuxPassword, MandatoryGroup: "authentication", Sensitive: true},
			{Name: "public_key", FieldType: c.fieldType, MandatoryGroup: "authentication"},
		},
	}, nil
}

// D134: cross-version saved plan compatibility and unified key-field classifier.
//
// An older planner version classified public_key under field_type "string" and
// "email" as CallerMetaKey=true (via images.classify) while leaving
// SSHKeyFields empty. All four legacy saved plan files (field_type = public_key,
// text, string, email) carrying a DSA key in MetaStatic["public_key"] must fail
// with CONFIG_INVALID before consent and with zero VM/FIP creations, and the
// current planner must populate SSHKeyFields consistently across all four types.
func TestDeployApply_LegacyPlannerVersionTransition_PublicKeyFieldTypes(t *testing.T) {
	dsaExample := testValidDSAKey("legacy-transition@example.test")
	edKey := testPubKey(t, "owner-transition@example.test")

	cases := []struct {
		fieldType          string
		planID             string
		legacySSHKeyFields []string
	}{
		{fieldType: images.TypePublicKey, planID: "plan-000000000921", legacySSHKeyFields: []string{"public_key"}},
		{fieldType: images.TypeText, planID: "plan-000000000922", legacySSHKeyFields: []string{"public_key"}},
		{fieldType: "string", planID: "plan-000000000923", legacySSHKeyFields: nil},
		{fieldType: "email", planID: "plan-000000000924", legacySSHKeyFields: nil},
	}

	for _, tc := range cases {
		t.Run("legacy_saved_plan_field_type_"+tc.fieldType, func(t *testing.T) {
			for _, confirmed := range []bool{false, true} {
				sub := "unconfirmed"
				if confirmed {
					sub = "confirmed"
				}
				t.Run(sub, func(t *testing.T) {
					base := &faultCloud{}
					cloud := &publicKeyFieldTypeFaultCloud{faultCloud: base, fieldType: tc.fieldType}
					r, dir := newNamedImageRegistry(t, cloud, faultImage, "")

					plan := faultPlan()
					plan.PlanID = tc.planID
					plan.MetaSchemaVerified = true
					plan.CallerMetaKey = true
					plan.CallerSSHKey = false
					plan.PublicKey = ""
					plan.SSHKeyFields = tc.legacySSHKeyFields
					if len(tc.legacySSHKeyFields) > 0 {
						plan.SSHKeyFingerprint = "SHA256:legacyDSAFingerprintPlaceholder"
					} else {
						plan.SSHKeyFingerprint = ""
					}
					plan.MetaFields = []string{"linux_password"}
					plan.MetaStatic = map[string]string{
						"name":       "user1",
						"hostname":   "web",
						"public_key": dsaExample,
					}
					if err := deployplan.Save(dir, plan); err != nil {
						t.Fatal(err)
					}

					args := map[string]any{"plan_id": plan.PlanID}
					if confirmed {
						args["confirmed"] = true
					}
					text, isErr := r.handlers["deploy_apply"](context.Background(), args)
					if !isErr {
						t.Fatalf("field_type=%q confirmed=%v: expected CONFIG_INVALID, got: %s", tc.fieldType, confirmed, text)
					}
					resp := faultJSON(t, text)
					if got, _ := resp["reason"].(string); got != clierrors.CodeConfigInvalid {
						t.Fatalf("field_type=%q confirmed=%v: reason = %q, want %q (body: %s)", tc.fieldType, confirmed, got, clierrors.CodeConfigInvalid, text)
					}
					if status, _ := resp["status"].(string); status == "confirmation_required" {
						t.Fatalf("field_type=%q confirmed=%v: got confirmation_required instead of CONFIG_INVALID (%s)", tc.fieldType, confirmed, text)
					}
					if errText, _ := resp["error"].(string); !strings.Contains(errText, "ssh-dss") {
						t.Errorf("field_type=%q confirmed=%v: error = %q, want ssh-dss diagnostic", tc.fieldType, confirmed, errText)
					}
					calls := base.callLog()
					if vms, fips := countCallPrefix(calls, "CreateVM"), countCallPrefix(calls, "CreateFloatingIP"); vms != 0 || fips != 0 {
						t.Errorf("field_type=%q confirmed=%v: cloud writes on refused plan: VM=%d FIP=%d (%v)", tc.fieldType, confirmed, vms, fips, calls)
					}
				})
			}
		})

		t.Run("current_planner_field_type_"+tc.fieldType, func(t *testing.T) {
			base := &faultCloud{}
			cloud := &publicKeyFieldTypeFaultCloud{faultCloud: base, fieldType: tc.fieldType}
			r, dir := newNamedImageRegistry(t, cloud, faultImage, "")

			// DSA key refused at deploy_plan with zero cloud writes.
			dsaText, dsaErr := r.handlers["deploy_plan"](context.Background(), map[string]any{
				"name":           "web",
				"image_metadata": map[string]any{"public_key": dsaExample},
			})
			if !dsaErr {
				t.Fatalf("field_type=%q: expected CONFIG_INVALID for DSA public_key, got: %s", tc.fieldType, dsaText)
			}
			dsaResp := faultJSON(t, dsaText)
			if got, _ := dsaResp["reason"].(string); got != clierrors.CodeConfigInvalid {
				t.Fatalf("field_type=%q: reason = %q, want %q (%s)", tc.fieldType, got, clierrors.CodeConfigInvalid, dsaText)
			}

			// Valid Ed25519 key populates SSHKeyFields=["public_key"] consistently across all 4 field types.
			edText, edErr := r.handlers["deploy_plan"](context.Background(), map[string]any{
				"name":           "web",
				"image_metadata": map[string]any{"public_key": edKey},
			})
			if edErr {
				t.Fatalf("field_type=%q: valid Ed25519 deploy_plan failed: %s", tc.fieldType, edText)
			}
			edResp := faultJSON(t, edText)
			planID, _ := edResp["plan_id"].(string)
			saved, err := deployplan.Load(dir, planID)
			if err != nil {
				t.Fatalf("deployplan.Load: %v", err)
			}
			if !saved.MetaSchemaVerified || !saved.SSHKeyFieldsComplete || !saved.CallerMetaKey {
				t.Fatalf("field_type=%q: MetaSchemaVerified=%v SSHKeyFieldsComplete=%v CallerMetaKey=%v, want true/true/true", tc.fieldType, saved.MetaSchemaVerified, saved.SSHKeyFieldsComplete, saved.CallerMetaKey)
			}
			if len(saved.SSHKeyFields) != 1 || saved.SSHKeyFields[0] != "public_key" {
				t.Fatalf("field_type=%q: SSHKeyFields=%v, want [public_key]", tc.fieldType, saved.SSHKeyFields)
			}
			if saved.SSHKeyFingerprint != deployplan.KeyFingerprint(edKey) {
				t.Fatalf("field_type=%q: SSHKeyFingerprint=%q, want %q", tc.fieldType, saved.SSHKeyFingerprint, deployplan.KeyFingerprint(edKey))
			}
		})
	}
}

type customKeyNonKeyPublicKeyFaultCloud struct {
	*faultCloud
	publicKeyFieldType string
	lastCreateReq      provision.CreateVMRequest
}

func (c *customKeyNonKeyPublicKeyFaultCloud) GetImage(context.Context, string) (*provision.ImageDetail, error) {
	return &provision.ImageDetail{
		ID:          faultImage,
		Name:        "ubuntu-22.04",
		DisplayName: "Ubuntu 22.04",
		OS:          "linux",
		MetadataFields: []provision.ImageMetadataField{
			{Name: "name", FieldType: images.TypeLinuxLogin, DefaultValue: "user1", MandatoryGroup: "name"},
			{Name: "hostname", FieldType: images.TypeHostname, MandatoryGroup: "hostname"},
			{Name: "linux_password", FieldType: images.TypeLinuxPassword, MandatoryGroup: "authentication", Sensitive: true},
			{Name: "custom_key", FieldType: images.TypePublicKey, MandatoryGroup: "authentication"},
			{Name: "public_key", FieldType: c.publicKeyFieldType},
		},
	}, nil
}

func (c *customKeyNonKeyPublicKeyFaultCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.lastCreateReq = req
	return c.faultCloud.CreateVM(ctx, req)
}

// D134: end-to-end deploy_plan -> deploy_apply when an image declares
// custom_key (type public_key) alongside a non-key public_key field (type info
// or flag), plus saved plan validation when SSHKeyFieldsComplete is true vs
// false.
func TestDeployPlanAndApply_D134_CustomKeyWithNonKeyPublicKeyField(t *testing.T) {
	edKey := testPubKey(t, "owner-custom-key@example.test")
	dsaExample := testValidDSAKey("legacy-partial@example.test")

	for _, ft := range []string{images.TypeInfo, images.TypeFlag} {
		t.Run("public_key_field_type_"+ft, func(t *testing.T) {
			base := &faultCloud{noDial: true}
			cloud := &customKeyNonKeyPublicKeyFaultCloud{faultCloud: base, publicKeyFieldType: ft}
			r, dir := newNamedImageRegistry(t, cloud, faultImage, "")

			planText, isErr := r.handlers["deploy_plan"](context.Background(), map[string]any{
				"name": "web",
				"image_metadata": map[string]any{
					"custom_key": edKey,
					"public_key": "true",
				},
			})
			if isErr {
				t.Fatalf("D134 field_type=%q: deploy_plan failed: %s", ft, planText)
			}
			planResp := faultJSON(t, planText)
			planID, _ := planResp["plan_id"].(string)
			if planID == "" {
				t.Fatalf("D134 field_type=%q: missing plan_id: %s", ft, planText)
			}
			saved, err := deployplan.Load(dir, planID)
			if err != nil {
				t.Fatalf("D134 field_type=%q: deployplan.Load: %v", ft, err)
			}
			if !saved.MetaSchemaVerified || !saved.SSHKeyFieldsComplete || !saved.CallerMetaKey {
				t.Fatalf("D134 field_type=%q: MetaSchemaVerified=%v SSHKeyFieldsComplete=%v CallerMetaKey=%v, want true/true/true",
					ft, saved.MetaSchemaVerified, saved.SSHKeyFieldsComplete, saved.CallerMetaKey)
			}
			if len(saved.SSHKeyFields) != 1 || saved.SSHKeyFields[0] != "custom_key" {
				t.Fatalf("D134 field_type=%q: SSHKeyFields=%v, want [custom_key]", ft, saved.SSHKeyFields)
			}
			if saved.MetaStatic["public_key"] != "true" {
				t.Fatalf("D134 field_type=%q: saved MetaStatic[public_key]=%q, want %q", ft, saved.MetaStatic["public_key"], "true")
			}
			if saved.MetaStatic["custom_key"] != edKey {
				t.Fatalf("D134 field_type=%q: saved MetaStatic[custom_key]=%q, want %q", ft, saved.MetaStatic["custom_key"], edKey)
			}

			// Unconfirmed deploy_apply reaches confirmation_required with zero cloud writes.
			previewText, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": planID})
			if !isErr {
				t.Fatalf("D134 field_type=%q: expected confirmation_required, got: %s", ft, previewText)
			}
			previewResp := faultJSON(t, previewText)
			if status, _ := previewResp["status"].(string); status != "confirmation_required" {
				t.Fatalf("D134 field_type=%q: unconfirmed deploy_apply status=%q (reason=%v), want confirmation_required (%s)",
					ft, status, previewResp["reason"], previewText)
			}
			previewCalls := base.callLog()
			if vms, fips := countCallPrefix(previewCalls, "CreateVM"), countCallPrefix(previewCalls, "CreateFloatingIP"); vms != 0 || fips != 0 {
				t.Fatalf("D134 field_type=%q: cloud writes before confirmation: VM=%d FIP=%d (%v)", ft, vms, fips, previewCalls)
			}

			// Confirmed deploy_apply succeeds and forwards both public_key="true" and custom_key=edKey verbatim.
			applyText, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": planID, "confirmed": true})
			if isErr {
				t.Fatalf("D134 field_type=%q: confirmed deploy_apply failed: %s", ft, applyText)
			}
			if got := cloud.lastCreateReq.ImageMetadata["public_key"]; got != "true" {
				t.Errorf("D134 field_type=%q: CreateVM ImageMetadata[public_key]=%q, want %q", ft, got, "true")
			}
			if got := cloud.lastCreateReq.ImageMetadata["custom_key"]; got != edKey {
				t.Errorf("D134 field_type=%q: CreateVM ImageMetadata[custom_key]=%q, want %q", ft, got, edKey)
			}
		})
	}

	// Saved plan with MetaSchemaVerified=true and SSHKeyFieldsComplete=true trusts SSHKeyFields
	// and does not falsely reject a non-key public_key entry in deploy_apply.
	t.Run("saved_plan_complete_ssh_key_fields_trusts_schema", func(t *testing.T) {
		base := &faultCloud{noDial: true}
		cloud := &customKeyNonKeyPublicKeyFaultCloud{faultCloud: base, publicKeyFieldType: images.TypeFlag}
		r, dir := newNamedImageRegistry(t, cloud, faultImage, "")

		plan := faultPlan()
		plan.PlanID = "plan-000000000930"
		plan.MetaSchemaVerified = true
		plan.SSHKeyFieldsComplete = true
		plan.CallerMetaKey = true
		plan.CallerSSHKey = false
		plan.PublicKey = ""
		plan.SSHKeyFields = []string{"custom_key"}
		plan.SSHKeyFingerprint = deployplan.KeyFingerprint(edKey)
		plan.MetaFields = []string{"linux_password"}
		plan.MetaStatic = map[string]string{
			"name":       "user1",
			"hostname":   "web",
			"custom_key": edKey,
			"public_key": "true",
		}
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}

		previewText, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID})
		if !isErr || faultJSON(t, previewText)["status"] != "confirmation_required" {
			t.Fatalf("saved complete plan preview = %s, want confirmation_required", previewText)
		}
		applyText, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID, "confirmed": true})
		if isErr {
			t.Fatalf("saved complete plan apply failed: %s", applyText)
		}
		if got := cloud.lastCreateReq.ImageMetadata["public_key"]; got != "true" {
			t.Errorf("CreateVM ImageMetadata[public_key]=%q, want true", got)
		}
		if got := cloud.lastCreateReq.ImageMetadata["custom_key"]; got != edKey {
			t.Errorf("CreateVM ImageMetadata[custom_key]=%q, want %q", got, edKey)
		}
	})

	t.Run("legacy_partial_ssh_key_fields_with_dsa_in_public_key_refused", func(t *testing.T) {
		for _, confirmed := range []bool{false, true} {
			sub := "unconfirmed"
			if confirmed {
				sub = "confirmed"
			}
			t.Run(sub, func(t *testing.T) {
				base := &faultCloud{}
				r, dir := newNamedImageRegistry(t, base, faultImage, "")

				plan := faultPlan()
				plan.PlanID = "plan-000000000931"
				plan.MetaSchemaVerified = true
				plan.SSHKeyFieldsComplete = false
				plan.CallerMetaKey = true
				plan.CallerSSHKey = false
				plan.PublicKey = ""
				plan.SSHKeyFields = []string{"other_key"}
				plan.SSHKeyFingerprint = deployplan.KeyFingerprint(edKey)
				plan.MetaFields = []string{"linux_password"}
				plan.MetaStatic = map[string]string{
					"name":       "user1",
					"hostname":   "web",
					"other_key":  edKey,
					"public_key": dsaExample,
				}
				if err := deployplan.Save(dir, plan); err != nil {
					t.Fatal(err)
				}

				args := map[string]any{"plan_id": plan.PlanID}
				if confirmed {
					args["confirmed"] = true
				}
				text, isErr := r.handlers["deploy_apply"](context.Background(), args)
				if !isErr {
					t.Fatalf("D134 legacy partial SSHKeyFields confirmed=%v: expected CONFIG_INVALID, got: %s", confirmed, text)
				}
				resp := faultJSON(t, text)
				if got, _ := resp["reason"].(string); got != clierrors.CodeConfigInvalid {
					t.Fatalf("D134 legacy partial SSHKeyFields confirmed=%v: reason=%q, want %q (body: %s)", confirmed, got, clierrors.CodeConfigInvalid, text)
				}
				if status, _ := resp["status"].(string); status == "confirmation_required" {
					t.Fatalf("D134 legacy partial SSHKeyFields confirmed=%v: got confirmation_required instead of CONFIG_INVALID (%s)", confirmed, text)
				}
				if errText, _ := resp["error"].(string); !strings.Contains(errText, "ssh-dss") {
					t.Errorf("D134 legacy partial SSHKeyFields confirmed=%v: error=%q, want ssh-dss diagnostic", confirmed, errText)
				}
				calls := base.callLog()
				if vms, fips := countCallPrefix(calls, "CreateVM"), countCallPrefix(calls, "CreateFloatingIP"); vms != 0 || fips != 0 {
					t.Errorf("D134 legacy partial SSHKeyFields confirmed=%v: cloud writes on refused plan: VM=%d FIP=%d (%v)", confirmed, vms, fips, calls)
				}
			})
		}
	})
}

func testRSAPubKey(t *testing.T, comment string) string {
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

type countingAuthToken struct {
	calls atomic.Int32
}

func (c *countingAuthToken) Token(context.Context) (auth.Token, error) {
	c.calls.Add(1)
	return auth.Token{Value: "tok", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

// D134: standard authorized_keys options (no-pty, no-port-forwarding, restrict)
// are accepted and preserved verbatim for modern keys across deploy_plan,
// deploy_apply, provision, and .evo/user_authorized_keys; ssh-dss (bare, with
// options, or mixed) is rejected locally with CONFIG_INVALID and 0 auth/cloud
// calls, including .evo/user_authorized_keys on provision preview.
func TestAuthorizedKeysOptions_ModernAcceptedAndDSARejectedZeroCalls(t *testing.T) {
	edKey := testPubKey(t, "ed@host")
	rsaKey := testRSAPubKey(t, "rsa@host")
	dsaKey := testValidDSAKey("legacy@host")

	modernKeys := []struct {
		name string
		key  string
	}{
		{"no_pty_ed25519", "no-pty " + edKey},
		{"no_port_forwarding_no_pty_ed25519", "no-port-forwarding,no-pty " + edKey},
		{"restrict_no_pty_rsa", "restrict,no-pty " + rsaKey},
	}

	dsaKeys := []struct {
		name string
		key  string
	}{
		{"bare_dsa", dsaKey},
		{"no_pty_dsa", "no-pty " + dsaKey},
		{"command_no_pty_dsa", `command="echo hi",no-pty ` + dsaKey},
		{"mixed_ed25519_and_dsa", edKey + "\n" + dsaKey},
	}

	for _, tc := range modernKeys {
		t.Run("deploy_plan_and_apply_accept_"+tc.name, func(t *testing.T) {
			base := &faultCloud{noDial: true}
			cloud := &ubuntuMetaFaultCloud{faultCloud: base}
			r, dir := newNamedImageRegistry(t, cloud, faultImage, "")

			// 1. deploy_plan via ssh_key
			planText, isErr := r.handlers["deploy_plan"](context.Background(), map[string]any{
				"name":    "web",
				"ssh_key": tc.key,
			})
			if isErr {
				t.Fatalf("deploy_plan(ssh_key=%q) failed: %s", tc.key, planText)
			}
			planID, _ := faultJSON(t, planText)["plan_id"].(string)
			saved, err := deployplan.Load(dir, planID)
			if err != nil {
				t.Fatal(err)
			}
			if saved.PublicKey != tc.key || saved.MetaStatic["public_key"] != tc.key {
				t.Errorf("saved plan truncated/altered key: PublicKey=%q MetaStatic=%q want %q", saved.PublicKey, saved.MetaStatic["public_key"], tc.key)
			}
			if saved.SSHKeyFingerprint != deployplan.KeyFingerprint(tc.key) || saved.SSHKeyFingerprint == "" {
				t.Errorf("saved plan fingerprint=%q, want %q", saved.SSHKeyFingerprint, deployplan.KeyFingerprint(tc.key))
			}

			// deploy_apply unconfirmed reaches confirmation_required
			previewText, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": planID})
			if !isErr || faultJSON(t, previewText)["status"] != "confirmation_required" {
				t.Fatalf("deploy_apply preview failed for %q: %s", tc.key, previewText)
			}

			// 2. deploy_plan via image_metadata.public_key
			metaPlanText, isErr := r.handlers["deploy_plan"](context.Background(), map[string]any{
				"name":           "web2",
				"image_metadata": map[string]any{"public_key": tc.key},
			})
			if isErr {
				t.Fatalf("deploy_plan(image_metadata.public_key=%q) failed: %s", tc.key, metaPlanText)
			}
			metaPlanID, _ := faultJSON(t, metaPlanText)["plan_id"].(string)
			metaSaved, err := deployplan.Load(dir, metaPlanID)
			if err != nil {
				t.Fatal(err)
			}
			if metaSaved.MetaStatic["public_key"] != tc.key {
				t.Errorf("saved meta plan public_key=%q, want %q", metaSaved.MetaStatic["public_key"], tc.key)
			}

			// 3. provision via image_metadata.public_key reaches confirmation_required
			provText, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
				"name":           "web3",
				"image_metadata": map[string]any{"public_key": tc.key},
			})
			if !isErr || faultJSON(t, provText)["status"] != "confirmation_required" {
				t.Fatalf("provision(%q) = %s (isErr=%v), want confirmation_required", tc.key, provText, isErr)
			}
		})
	}

	t.Run("user_authorized_keys_modern_options_accepted_in_deploy_plan_and_provision", func(t *testing.T) {
		base := &faultCloud{}
		cloud := &ubuntuMetaFaultCloud{faultCloud: base}
		r, dir := newNamedImageRegistry(t, cloud, faultImage, "")
		keyDir := config.DataDir(dir)
		if err := os.MkdirAll(keyDir, 0o700); err != nil {
			t.Fatal(err)
		}
		lines := []string{
			"no-pty " + edKey,
			"no-port-forwarding,no-pty " + edKey,
			"restrict,no-pty " + rsaKey,
		}
		if err := os.WriteFile(filepath.Join(keyDir, userKeysFile), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		keys, rejected, _ := loadUserKeyLines(dir)
		if len(rejected) != 0 || len(keys) != len(lines) {
			t.Fatalf("loadUserKeyLines: keys=%v rejected=%v, want %d accepted and 0 rejected", keys, rejected, len(lines))
		}
		for i, want := range lines {
			if keys[i] != want {
				t.Errorf("keys[%d] = %q, want %q", i, keys[i], want)
			}
		}

		planText, isErr := r.handlers["deploy_plan"](context.Background(), map[string]any{"name": "web"})
		if isErr {
			t.Fatalf("deploy_plan with modern optioned user_authorized_keys failed: %s", planText)
		}
		provText, isErr := r.handlers["provision"](context.Background(), map[string]any{"name": "web"})
		if !isErr || faultJSON(t, provText)["status"] != "confirmation_required" {
			t.Fatalf("provision with modern optioned user_authorized_keys = %s, want confirmation_required", provText)
		}
	})

	newZeroCallRegistry := func(t *testing.T) (*Registry, *countingAuthToken, *faultCloud, string) {
		t.Helper()
		faultToolsIsolate(t)
		dir := t.TempDir()
		base := &faultCloud{}
		cloud := &ubuntuMetaFaultCloud{faultCloud: base}
		tok := &countingAuthToken{}
		deployKey := testPubKey(t, "agent@evo")
		r := New(func(map[string]any) (*engine.Engine, error) {
			var buf bytes.Buffer
			return &engine.Engine{
				Config: config.Config{
					ProjectID: faultProject,
					Region:    faultZone,
					ImageID:   faultImage,
					Flavor:    "low-1-1",
					DiskSize:  10,
					KeyID:     "k",
					Secret:    "s",
				},
				Auth:      tok,
				Cloud:     cloud,
				Printer:   output.NewWithWriter(&buf, output.ModeText, false),
				StateDir:  dir,
				SSHKeyPEM: []byte("fake-key"),
				SSHPubKey: deployKey,
				Timings:   faultToolsTimings(),
			}, nil
		})
		r.SetStateDir(dir)
		return r, tok, base, dir
	}

	for _, tc := range dsaKeys {
		t.Run("zero_calls_deploy_plan_ssh_key_"+tc.name, func(t *testing.T) {
			r, tok, base, _ := newZeroCallRegistry(t)
			text, isErr := r.handlers["deploy_plan"](context.Background(), map[string]any{
				"name":    "web",
				"ssh_key": tc.key,
			})
			if !isErr {
				t.Fatalf("expected CONFIG_INVALID, got: %s", text)
			}
			resp := faultJSON(t, text)
			if resp["reason"] != clierrors.CodeConfigInvalid {
				t.Fatalf("reason = %v, want CONFIG_INVALID (%s)", resp["reason"], text)
			}
			if errText, _ := resp["error"].(string); !strings.Contains(errText, "ssh-dss") {
				t.Errorf("error = %q, want ssh-dss diagnostic", errText)
			}
			if tok.calls.Load() != 0 || len(base.callLog()) != 0 {
				t.Errorf("expected 0 auth and 0 cloud calls, got auth=%d cloud=%v", tok.calls.Load(), base.callLog())
			}
		})

		t.Run("deploy_plan_meta_public_key_schema_refused_"+tc.name, func(t *testing.T) {
			r, _, base, _ := newZeroCallRegistry(t)
			text, isErr := r.handlers["deploy_plan"](context.Background(), map[string]any{
				"name":           "web",
				"image_metadata": map[string]any{"public_key": tc.key},
			})
			if !isErr {
				t.Fatalf("expected CONFIG_INVALID, got: %s", text)
			}
			resp := faultJSON(t, text)
			if resp["reason"] != clierrors.CodeConfigInvalid {
				t.Fatalf("reason = %v, want CONFIG_INVALID (%s)", resp["reason"], text)
			}
			if errText, _ := resp["error"].(string); !strings.Contains(errText, "ssh-dss") {
				t.Errorf("error = %q, want ssh-dss diagnostic", errText)
			}
			calls := base.callLog()
			if vms, fips := countCallPrefix(calls, "CreateVM"), countCallPrefix(calls, "CreateFloatingIP"); vms != 0 || fips != 0 {
				t.Errorf("expected 0 cloud writes, got VM=%d FIP=%d (%v)", vms, fips, calls)
			}
		})

		t.Run("provision_meta_public_key_schema_refused_"+tc.name, func(t *testing.T) {
			r, _, base, _ := newZeroCallRegistry(t)
			text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
				"name":           "web",
				"image_metadata": map[string]any{"public_key": tc.key},
			})
			if !isErr {
				t.Fatalf("expected CONFIG_INVALID, got: %s", text)
			}
			resp := faultJSON(t, text)
			if resp["reason"] != clierrors.CodeConfigInvalid {
				t.Fatalf("reason = %v, want CONFIG_INVALID (%s)", resp["reason"], text)
			}
			if errText, _ := resp["error"].(string); !strings.Contains(errText, "ssh-dss") {
				t.Errorf("error = %q, want ssh-dss diagnostic", errText)
			}
			calls := base.callLog()
			if vms, fips := countCallPrefix(calls, "CreateVM"), countCallPrefix(calls, "CreateFloatingIP"); vms != 0 || fips != 0 {
				t.Errorf("expected 0 cloud writes, got VM=%d FIP=%d (%v)", vms, fips, calls)
			}
		})

		t.Run("deploy_plan_base_plan_id_inherited_meta_dsa_schema_refused_"+tc.name, func(t *testing.T) {
			r, _, base, dir := newZeroCallRegistry(t)
			bp := faultPlan()
			bp.PlanID = "plan-000000000952"
			bp.SourceParams.Meta = map[string]string{"public_key": tc.key}
			if err := deployplan.Save(dir, bp); err != nil {
				t.Fatal(err)
			}

			text, isErr := r.handlers["deploy_plan"](context.Background(), map[string]any{
				"base_plan_id": bp.PlanID,
				"disk_gb":      20,
			})
			if !isErr || faultJSON(t, text)["reason"] != clierrors.CodeConfigInvalid {
				t.Fatalf("expected CONFIG_INVALID for inherited meta DSA key, got isErr=%v body=%s", isErr, text)
			}
			calls := base.callLog()
			if vms, fips := countCallPrefix(calls, "CreateVM"), countCallPrefix(calls, "CreateFloatingIP"); vms != 0 || fips != 0 {
				t.Errorf("expected 0 cloud writes for base_plan_id meta DSA, got VM=%d FIP=%d (%v)", vms, fips, calls)
			}
		})

		t.Run("zero_calls_deploy_plan_base_plan_id_inherited_dsa_"+tc.name, func(t *testing.T) {
			r, tok, base, dir := newZeroCallRegistry(t)
			bp := faultPlan()
			bp.PlanID = "plan-000000000951"
			bp.CallerSSHKey = true
			bp.PublicKey = tc.key
			bp.SourceParams.CallerSSHKey = true
			bp.SourceParams.SSHKey = tc.key
			if err := deployplan.Save(dir, bp); err != nil {
				t.Fatal(err)
			}

			text, isErr := r.handlers["deploy_plan"](context.Background(), map[string]any{
				"base_plan_id": bp.PlanID,
				"disk_gb":      20,
			})
			if !isErr || faultJSON(t, text)["reason"] != clierrors.CodeConfigInvalid {
				t.Fatalf("expected CONFIG_INVALID for inherited DSA key, got isErr=%v body=%s", isErr, text)
			}
			if tok.calls.Load() != 0 || len(base.callLog()) != 0 {
				t.Errorf("expected 0 auth and 0 cloud calls for base_plan_id DSA, got auth=%d cloud=%v", tok.calls.Load(), base.callLog())
			}
		})

		t.Run("zero_calls_provision_user_authorized_keys_with_and_without_vm_id_"+tc.name, func(t *testing.T) {
			for _, withVMID := range []bool{false, true} {
				r, tok, base, dir := newZeroCallRegistry(t)
				keyDir := config.DataDir(dir)
				if err := os.MkdirAll(keyDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(keyDir, userKeysFile), []byte(tc.key+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}

				args := map[string]any{"name": "web"}
				if withVMID {
					args["vm_id"] = "00000000-0000-4000-8000-000000000099"
				}
				text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), args)
				if !isErr {
					t.Fatalf("withVMID=%v: expected CONFIG_INVALID for DSA user_authorized_keys, got: %s", withVMID, text)
				}
				resp := faultJSON(t, text)
				if resp["reason"] != clierrors.CodeConfigInvalid {
					t.Fatalf("withVMID=%v: reason = %v, want CONFIG_INVALID (%s)", withVMID, resp["reason"], text)
				}
				if errText, _ := resp["error"].(string); !strings.Contains(errText, "ssh-dss") || !strings.Contains(errText, "user_authorized_keys") {
					t.Errorf("withVMID=%v: error = %q, want ssh-dss and user_authorized_keys", withVMID, errText)
				}
				if tok.calls.Load() != 0 || len(base.callLog()) != 0 {
					t.Errorf("withVMID=%v: expected 0 auth and 0 cloud calls (incl. GetVM), got auth=%d cloud=%v", withVMID, tok.calls.Load(), base.callLog())
				}
			}
		})
	}

	// Invalid/malformed and empty image_metadata.public_key are validated after
	// reading the image schema (FillMetadata) with 0 cloud writes and no secret echo.
	t.Run("schema_refused_meta_public_key_invalid_and_empty", func(t *testing.T) {
		privKey := "-----BEGIN OPENSSH PRIVATE KEY-----\nPRIVATE-KEY-DO-NOT-ECHO\n-----END OPENSSH PRIVATE KEY-----"
		cases := []struct {
			name       string
			val        string
			wantReason string
			wantSubstr string
		}{
			{"garbage", "not-a-valid-key", clierrors.CodeConfigInvalid, "public SSH key"},
			{"private_key", privKey, clierrors.CodeConfigInvalid, "public SSH key"},
			{"multiline_modern", edKey + "\n" + rsaKey, clierrors.CodeConfigInvalid, "public SSH key"},
			{"empty", "", clierrors.CodeUsage, "empty value"},
			{"spaces_only", "   ", clierrors.CodeUsage, "empty value"},
		}
		for _, tool := range []string{"provision", "deploy_plan"} {
			for _, tc := range cases {
				t.Run(tool+"_"+tc.name, func(t *testing.T) {
					r, _, base, _ := newZeroCallRegistry(t)
					text, isErr := r.handlers[tool](context.Background(), map[string]any{
						"name":           "web",
						"image_metadata": map[string]any{"public_key": tc.val},
					})
					if !isErr {
						t.Fatalf("%s(%s): expected error, got: %s", tool, tc.name, text)
					}
					resp := faultJSON(t, text)
					if resp["reason"] != tc.wantReason {
						t.Fatalf("%s(%s): reason = %v, want %s (%s)", tool, tc.name, resp["reason"], tc.wantReason, text)
					}
					if errText, _ := resp["error"].(string); !strings.Contains(errText, tc.wantSubstr) {
						t.Errorf("%s(%s): error = %q, want substring %q", tool, tc.name, errText, tc.wantSubstr)
					}
					if strings.Contains(text, "PRIVATE-KEY-DO-NOT-ECHO") {
						t.Errorf("%s(%s): leaked private key body: %s", tool, tc.name, text)
					}
					calls := base.callLog()
					if vms, fips := countCallPrefix(calls, "CreateVM"), countCallPrefix(calls, "CreateFloatingIP"); vms != 0 || fips != 0 {
						t.Errorf("%s(%s): expected 0 cloud writes, got VM=%d FIP=%d (%v)", tool, tc.name, vms, fips, calls)
					}
				})
			}
		}
	})

	// D134: schema-aware classification — when an image declares custom_key
	// (FieldType=public_key) alongside a non-key public_key field (FieldType=info),
	// a fresh deploy_plan and provision carrying a DSA migration example inside
	// public_key must NOT be pre-rejected before reading the schema.
	t.Run("fresh_plan_and_provision_custom_key_with_info_public_key_carrying_dsa_example", func(t *testing.T) {
		base := &faultCloud{noDial: true}
		cloud := &customKeyNonKeyPublicKeyFaultCloud{faultCloud: base, publicKeyFieldType: images.TypeInfo}
		r, dir := newNamedImageRegistry(t, cloud, faultImage, "")

		planText, isErr := r.handlers["deploy_plan"](context.Background(), map[string]any{
			"name": "web",
			"image_metadata": map[string]any{
				"custom_key": "no-pty " + edKey,
				"public_key": dsaKey,
			},
		})
		if isErr {
			t.Fatalf("fresh deploy_plan rejected info-typed public_key: %s", planText)
		}
		planID, _ := faultJSON(t, planText)["plan_id"].(string)
		saved, err := deployplan.Load(dir, planID)
		if err != nil {
			t.Fatal(err)
		}
		if saved.MetaStatic["public_key"] != dsaKey || saved.MetaStatic["custom_key"] != "no-pty "+edKey {
			t.Errorf("saved MetaStatic = %v", saved.MetaStatic)
		}

		provText, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
			"name": "web2",
			"image_metadata": map[string]any{
				"custom_key": "no-pty " + edKey,
				"public_key": dsaKey,
			},
		})
		if !isErr || faultJSON(t, provText)["status"] != "confirmation_required" {
			t.Fatalf("provision with info-typed public_key = %s, want confirmation_required", provText)
		}

		// Negative control on the same image: DSA in the declared public_key-typed custom_key IS rejected.
		badText, isErr := r.handlers["deploy_plan"](context.Background(), map[string]any{
			"name": "web3",
			"image_metadata": map[string]any{
				"custom_key": dsaKey,
				"public_key": "info-text",
			},
		})
		if !isErr || faultJSON(t, badText)["reason"] != clierrors.CodeConfigInvalid {
			t.Fatalf("expected CONFIG_INVALID for DSA in custom_key, got isErr=%v body=%s", isErr, badText)
		}
	})

	// Internal CR in a user_authorized_keys entry must be rejected while normal
	// CRLF line endings continue to be accepted cleanly.
	t.Run("user_authorized_keys_crlf_accepted_but_internal_cr_rejected", func(t *testing.T) {
		dir := t.TempDir()
		keyDir := config.DataDir(dir)
		if err := os.MkdirAll(keyDir, 0o700); err != nil {
			t.Fatal(err)
		}
		goodCRLF := "no-pty " + edKey
		badCR := edKey + "\rinjected"
		content := goodCRLF + "\r\n" + badCR + "\r\n"
		if err := os.WriteFile(filepath.Join(keyDir, userKeysFile), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		keys, rejected, _ := loadUserKeyLines(dir)
		if len(keys) != 1 || keys[0] != goodCRLF {
			t.Fatalf("keys = %q, want [%q]", keys, goodCRLF)
		}
		if len(rejected) != 1 || rejected[0].first != 2 {
			t.Fatalf("rejected = %+v, want line 2 rejected for internal CR", rejected)
		}
	})
}

// F-01 regression (D15/D134): stack_plan and stack_apply with a VM step must
// reject unsupported ssh-dss (DSA) keys in .evo/user_authorized_keys (and
// explicit image_metadata on a saved VM step) with CONFIG_INVALID BEFORE any
// IAM/cloud HTTP calls, BEFORE saving a job plan, and BEFORE asking for
// consent. Valid no-pty ssh-ed25519 keys succeed with full VM cost calculation.
func TestStackPlanAndApply_DSAKeysRefusedBeforeHTTPAndConsent(t *testing.T) {
	const sentinelComment = "SENTINEL-STACK-DSA@example.test"
	dsaKey := testValidDSAKey(sentinelComment)
	edKey := testPubKey(t, "ed@example.test")

	newStackWorld := func(t *testing.T) (*Registry, *countingAuthToken, *faultCloud, string, string) {
		t.Helper()
		home := stackHome(t)
		dir := t.TempDir()
		base := &faultCloud{}
		cloud := &ubuntuMetaFaultCloud{faultCloud: base}
		tok := &countingAuthToken{}
		deployKey := testPubKey(t, "agent@evo")
		r := New(func(map[string]any) (*engine.Engine, error) {
			var buf bytes.Buffer
			return &engine.Engine{
				Config: config.Config{
					ProjectID: faultProject,
					Region:    faultZone,
					ImageID:   faultImage,
					Flavor:    "low-1-1",
					DiskSize:  10,
					KeyID:     "k",
					Secret:    "s",
				},
				Auth:      tok,
				Cloud:     cloud,
				Printer:   output.NewWithWriter(&buf, output.ModeText, false),
				StateDir:  dir,
				SSHPubKey: deployKey,
			}, nil
		})
		r.SetStateDir(dir)
		return r, tok, base, dir, home
	}

	writeUserKeys := func(t *testing.T, dir, content string) {
		t.Helper()
		keyDir := config.DataDir(dir)
		if err := os.MkdirAll(keyDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(keyDir, userKeysFile), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	jobsCount := func(t *testing.T, home string) int {
		t.Helper()
		entries, err := os.ReadDir(filepath.Join(config.DataDir(home), "stack-jobs"))
		if os.IsNotExist(err) {
			return 0
		}
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
				n++
			}
		}
		return n
	}

	vmManifest := map[string]any{
		"name": "app",
		"vm": map[string]any{
			"name":   "web",
			"flavor": "low-1-1",
			"image":  "ubuntu-22.04",
			"zone":   faultZone,
		},
	}

	dsaFiles := []struct {
		name     string
		content  string
		wantLine string
	}{
		{"comment_and_no_pty_dsa", "# test\nno-pty " + dsaKey + "\n", "2"},
		{"mixed_ed25519_and_dsa", edKey + "\n" + dsaKey + "\n", "2"},
		{"bare_dsa_line_1", dsaKey + "\n", "1"},
	}

	for _, tc := range dsaFiles {
		t.Run("stack_plan_dsa_zero_calls_"+tc.name, func(t *testing.T) {
			for _, lang := range []struct {
				code      string
				wantWhere string
			}{
				{i18n.EN, "line " + tc.wantLine},
				{i18n.RU, "строка " + tc.wantLine},
			} {
				prev := i18n.Lang()
				i18n.SetLang(lang.code)
				t.Cleanup(func() { i18n.SetLang(prev) })

				r, tok, base, dir, home := newStackWorld(t)
				writeUserKeys(t, dir, tc.content)

				text, isErr := r.handlers["stack_plan"](context.Background(), map[string]any{"manifest": vmManifest})
				if !isErr {
					t.Fatalf("[%s] stack_plan unexpectedly succeeded: %s", lang.code, text)
				}
				resp := faultJSON(t, text)
				if resp["reason"] != clierrors.CodeConfigInvalid {
					t.Fatalf("[%s] stack_plan reason=%v, want %s (%s)", lang.code, resp["reason"], clierrors.CodeConfigInvalid, text)
				}
				errMsg, _ := resp["error"].(string)
				if !strings.Contains(errMsg, "ssh-dss (DSA)") || !strings.Contains(errMsg, userKeysFile) || !strings.Contains(errMsg, lang.wantWhere) {
					t.Errorf("[%s] stack_plan error=%q missing ssh-dss (DSA) / %s / %q", lang.code, errMsg, userKeysFile, lang.wantWhere)
				}
				if strings.Contains(text, sentinelComment) || strings.Contains(text, real1024DSAPubBlobB64[:24]) {
					t.Errorf("[%s] stack_plan leaked raw DSA key or comment: %s", lang.code, text)
				}
				if tok.calls.Load() != 0 {
					t.Errorf("[%s] stack_plan made %d IAM token call(s), want 0", lang.code, tok.calls.Load())
				}
				if calls := base.callLog(); len(calls) != 0 {
					t.Errorf("[%s] stack_plan made cloud calls %v, want 0", lang.code, calls)
				}
				if n := jobsCount(t, home); n != 0 {
					t.Errorf("[%s] stack_plan persisted %d job(s), want 0", lang.code, n)
				}
			}
		})
	}

	t.Run("stack_plan_without_vm_not_blocked_by_dsa_user_keys", func(t *testing.T) {
		r, _, _, dir, _ := newStackWorld(t)
		writeUserKeys(t, dir, "no-pty "+dsaKey+"\n")

		text, isErr := r.handlers["stack_plan"](context.Background(), map[string]any{
			"manifest": map[string]any{
				"name": "novm",
				"vpc":  map[string]any{"name": "net"},
			},
		})
		if isErr {
			t.Fatalf("stack_plan without VM failed: %s", text)
		}
		if got := faultJSON(t, text)["status"]; got != "planned" {
			t.Fatalf("status=%v, want planned (%s)", got, text)
		}
	})

	t.Run("stack_apply_refused_before_consent_when_user_keys_change_to_dsa", func(t *testing.T) {
		prev := i18n.Lang()
		i18n.SetLang(i18n.EN)
		t.Cleanup(func() { i18n.SetLang(prev) })

		r, tok, base, dir, _ := newStackWorld(t)
		var vpcCalls atomic.Int32
		r.handlers["vpc_create"] = func(context.Context, map[string]any) (string, bool) {
			vpcCalls.Add(1)
			return toJSON(map[string]any{"vpc_id": "vpc-1", "operation_id": "op-1"}), false
		}
		// Simulate a previously saved job (with VPC + VM) before DSA entered user_authorized_keys.
		job := stack.Plan(stack.Manifest{
			Name: "preplanned",
			VPC:  &stack.VPCSpec{Name: "net"},
			VM:   &stack.VMSpec{Name: "web", Flavor: "low-1-1", Image: faultImage, Zone: faultZone},
		})
		job.ProjectID = faultProject
		if err := job.Save(); err != nil {
			t.Fatal(err)
		}

		writeUserKeys(t, dir, "# test\nno-pty "+dsaKey+"\n")

		for _, confirmed := range []bool{false, true} {
			text, isErr := r.handlers["stack_apply"](context.Background(), map[string]any{
				"job_id":    job.ID,
				"confirmed": confirmed,
			})
			if !isErr {
				t.Fatalf("stack_apply(confirmed=%v) unexpectedly succeeded: %s", confirmed, text)
			}
			resp := faultJSON(t, text)
			if resp["reason"] != clierrors.CodeConfigInvalid {
				t.Fatalf("stack_apply(confirmed=%v) reason=%v status=%v, want %s (%s)", confirmed, resp["reason"], resp["status"], clierrors.CodeConfigInvalid, text)
			}
			if resp["status"] == "confirmation_required" {
				t.Fatalf("stack_apply(confirmed=%v) asked for confirmation despite DSA key: %s", confirmed, text)
			}
			if errMsg, _ := resp["error"].(string); !strings.Contains(errMsg, "ssh-dss (DSA)") || !strings.Contains(errMsg, "line 2") {
				t.Errorf("stack_apply(confirmed=%v) error=%q missing ssh-dss (DSA) / line 2", confirmed, errMsg)
			}
			if strings.Contains(text, sentinelComment) {
				t.Errorf("stack_apply(confirmed=%v) leaked raw comment: %s", confirmed, text)
			}
		}
		if tok.calls.Load() != 0 || len(base.callLog()) != 0 || vpcCalls.Load() != 0 {
			t.Errorf("stack_apply made calls: iam=%d cloud=%v vpc=%d, want all 0", tok.calls.Load(), base.callLog(), vpcCalls.Load())
		}
		reloaded, err := stack.LoadJob(job.ID)
		if err != nil || reloaded.Status != "planned" {
			t.Errorf("job after refused apply: %+v (%v), want status=planned", reloaded, err)
		}
	})

	t.Run("stack_apply_refused_before_consent_for_explicit_dsa_in_saved_vm_step", func(t *testing.T) {
		prev := i18n.Lang()
		i18n.SetLang(i18n.EN)
		t.Cleanup(func() { i18n.SetLang(prev) })

		r, tok, base, _, _ := newStackWorld(t)
		job := stack.Plan(stack.Manifest{
			Name: "explicit-dsa",
			VM:   &stack.VMSpec{Name: "web", Flavor: "low-1-1", Image: faultImage, Zone: faultZone},
		})
		job.ProjectID = faultProject
		job.Steps[0].Args["image_metadata"] = map[string]any{"public_key": "no-pty " + dsaKey}
		if err := job.Save(); err != nil {
			t.Fatal(err)
		}

		for _, confirmed := range []bool{false, true} {
			text, isErr := r.handlers["stack_apply"](context.Background(), map[string]any{
				"job_id":    job.ID,
				"confirmed": confirmed,
			})
			if !isErr {
				t.Fatalf("stack_apply(confirmed=%v) unexpectedly succeeded: %s", confirmed, text)
			}
			resp := faultJSON(t, text)
			if resp["reason"] != clierrors.CodeConfigInvalid {
				t.Fatalf("stack_apply(confirmed=%v) reason=%v, want %s (%s)", confirmed, resp["reason"], clierrors.CodeConfigInvalid, text)
			}
			if errMsg, _ := resp["error"].(string); !strings.Contains(errMsg, "ssh-dss (DSA)") || !strings.Contains(errMsg, "public_key") {
				t.Errorf("stack_apply(confirmed=%v) error=%q missing ssh-dss (DSA) / public_key", confirmed, errMsg)
			}
		}
		if tok.calls.Load() != 0 || len(base.callLog()) != 0 {
			t.Errorf("stack_apply made calls: iam=%d cloud=%v, want 0", tok.calls.Load(), base.callLog())
		}
	})

	t.Run("stack_plan_and_apply_control_no_pty_ed25519_succeeds_and_prices_vm", func(t *testing.T) {
		prev := i18n.Lang()
		i18n.SetLang(i18n.EN)
		t.Cleanup(func() { i18n.SetLang(prev) })

		r, _, _, dir, _ := newStackWorld(t)
		writeUserKeys(t, dir, "# valid modern key\nno-pty "+edKey+"\n")

		planText, isErr := r.handlers["stack_plan"](context.Background(), map[string]any{"manifest": vmManifest})
		if isErr {
			t.Fatalf("stack_plan with no-pty ed25519 failed: %s", planText)
		}
		planResp := faultJSON(t, planText)
		if planResp["status"] != "planned" {
			t.Fatalf("status=%v, want planned (%s)", planResp["status"], planText)
		}
		cost, _ := planResp["cost"].(map[string]any)
		total, _ := cost["total_monthly_rub"].(float64)
		if total <= 0 {
			t.Fatalf("total_monthly_rub=%v, want > 0 (%s)", total, planText)
		}
		if strings.Contains(planText, "the flavor size is unknown") {
			t.Errorf("unexpected unknown-flavor note with valid no-pty ed25519: %s", planText)
		}
		jobID, _ := planResp["job_id"].(string)
		applyText, isErr := r.handlers["stack_apply"](context.Background(), map[string]any{"job_id": jobID})
		if !isErr {
			t.Fatalf("unconfirmed stack_apply should ask for confirmation: %s", applyText)
		}
		applyResp := faultJSON(t, applyText)
		if applyResp["status"] != "confirmation_required" {
			t.Fatalf("unconfirmed stack_apply status=%v, want confirmation_required (%s)", applyResp["status"], applyText)
		}
	})
}

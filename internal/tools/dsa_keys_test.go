// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/shatim-ops/evo-cli/internal/config"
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

		text, isErr := r.handlers["provision"](ctx, map[string]any{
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

		text, isErr := r.handlers["provision"](ctx, map[string]any{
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

		text, isErr := r.handlers["provision"](ctx, map[string]any{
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
		code      string
		wantDSA   string
		notBroken string
	}{
		{
			code:      i18n.EN,
			wantDSA:   "unsupported ssh-dss (DSA) public key",
			notBroken: "not a valid ssh-dss",
		},
		{
			code:      i18n.RU,
			wantDSA:   "неподдерживаемый публичный ключ ssh-dss (DSA)",
			notBroken: "not a valid ssh-dss",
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
				if !strings.Contains(msg, lang.wantDSA) || !strings.Contains(msg, "not sent to the VM") {
					t.Errorf("shown[%d] = %q, want %q and 'not sent to the VM'", idx, msg, lang.wantDSA)
				}
				if strings.Contains(msg, lang.notBroken) {
					t.Errorf("shown[%d] falsely calls valid DSA broken: %q", idx, msg)
				}
			}
			if msg, _ := shown[3]["error"].(string); !strings.Contains(msg, "not a valid ssh-dss public key") {
				t.Errorf("shown[3] (broken ssh-dss) = %q, want 'not a valid ssh-dss public key'", msg)
			}
			if msg, _ := shown[4]["error"].(string); !strings.Contains(msg, "not an authorized_keys entry") {
				t.Errorf("shown[4] (garbage) = %q, want 'not an authorized_keys entry'", msg)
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

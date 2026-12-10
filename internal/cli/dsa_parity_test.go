// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/pricing"
)

// real1024DSAPubBlobB64 is a genuine FIPS 186-2 / RFC 4253 1024/160-bit ssh-dss
// public key blob accepted by golang.org/x/crypto/ssh <= v0.58.0.
const real1024DSAPubBlobB64 = "AAAAB3NzaC1kc3MAAACBAOprjCryDU1XbBmuqBbAURK8RG23hefVgxbGNMnMDZPrRDPW5eqWbfd7Z7xAkn5NIZkj8JnXI0/4wKcCdxx5QoxdeF3kpB4++UU8dAQ5PGMgMMCNYSxONMZpq5jUe8It6QN8D+nZivkMjFklV/qWhnlQ9+miNXljlGoRvtZ2uWwFAAAAFQDS/P2V6R+h/TajKFpCi96nB7+huwAAAIAIl1BaF70n8/u1h0k08emoEphbRxMSBPixohFuhp/CmTtBKXmN7VY9XsLeoG6YBX+5etfF5pA0hGikDQuTrEJULVpopWSoITK+rZDpnjouyjfPAXzrKJLm/SrNC2w8YW6qCV8U7cm79gzSw6CBHkoM/ganoq5kvujeIWJKCf8nBQAAAIEAtvehVirsTqBrToDv+8e+lnJ0FF22b8HOJKcZgRRv/FOoIWB4l1o1KXi9SlBo/9Ov0drc4s2SlgKoNuWxX0WkQRjfYBsUG+NnWkBJ4d1AjCRPQWLUhmKH1w8+KXTIGvsTrVCB+sh7jyXFkGHOc28bF4xELtKEkYwgh8+lePcXzrw="

func callHTTPMCPTool(t *testing.T, s *mcp.Server, name string, args map[string]any) (map[string]any, string, bool) {
	t.Helper()
	h := mcp.NewHTTPHandler(s, mcp.HTTPOptions{})
	ts := httptest.NewServer(h)
	defer ts.Close()
	defer h.Close()

	body := roRequest("tools/call", map[string]any{"name": name, "arguments": args})
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP %d: %s (%v)", resp.StatusCode, raw, err)
	}
	ans, _ := roDecode(t, raw)
	var m map[string]any
	if err := json.Unmarshal([]byte(ans.text), &m); err != nil {
		t.Fatalf("unmarshal HTTP tool text %q: %v", ans.text, err)
	}
	return m, ans.text, ans.isErr
}

func callStdioMCPTool(t *testing.T, s *mcp.Server, name string, args map[string]any) (map[string]any, string, bool) {
	t.Helper()
	raw := stdioRaw(t, s, name, args)
	ans, _ := roDecode(t, raw)
	var m map[string]any
	if err := json.Unmarshal([]byte(ans.text), &m); err != nil {
		t.Fatalf("unmarshal stdio tool text %q: %v", ans.text, err)
	}
	return m, ans.text, ans.isErr
}

// MEDIUM 3: rendered CLI output of `evo deploy plan` when .evo/user_authorized_keys
// contains mixed Ed25519 + DSA or DSA-only entries.
// In Russian human CLI table mode:
//   - mixed Ed25519 + DSA shows BOTH the accepted key and the full Russian DSA error (not blank);
//   - DSA-only shows the full Russian error without 40-rune truncation;
//   - neither Russian table contains English tails ("not sent to the VM", "line 1").
//
// In English JSON CLI and MCP: stable schema and English error text are preserved.
func TestDeployPlan_UserAuthorizedKeys_CLIHumanTableAndJSONParity(t *testing.T) {
	dsaLine := ssh.InsecureKeyAlgoDSA + " " + real1024DSAPubBlobB64 + " legacy@example.test"
	edPub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(fb180UserKey))
	if err != nil {
		t.Fatal(err)
	}
	edFP := ssh.FingerprintSHA256(edPub)

	cases := []struct {
		name         string
		content      string
		wantLineRU   string
		wantLineEN   string
		expectEd2551 bool
	}{
		{
			name:         "mixed_ed25519_and_dsa",
			content:      fb180UserKey + "\n" + dsaLine + "\n",
			wantLineRU:   "строка 2: неподдерживаемый публичный ключ ssh-dss (DSA); замените на Ed25519, RSA или ECDSA (ssh-keygen -t ed25519); на ВМ не отправляется",
			wantLineEN:   "line 2: unsupported ssh-dss (DSA) public key; replace with Ed25519, RSA, or ECDSA (ssh-keygen -t ed25519); not sent to the VM",
			expectEd2551: true,
		},
		{
			name:         "dsa_only",
			content:      dsaLine + "\n",
			wantLineRU:   "строка 1: неподдерживаемый публичный ключ ssh-dss (DSA); замените на Ed25519, RSA или ECDSA (ssh-keygen -t ed25519); на ВМ не отправляется",
			wantLineEN:   "line 1: unsupported ssh-dss (DSA) public key; replace with Ed25519, RSA, or ECDSA (ssh-keygen -t ed25519); not sent to the VM",
			expectEd2551: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			keysPath := filepath.Join(config.DataDir(w.dir), "user_authorized_keys")
			if err := os.MkdirAll(filepath.Dir(keysPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(keysPath, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}

			// 1. Rendered Russian human CLI table (non-JSON).
			prevLang := i18n.Lang()
			t.Setenv("EVO_LANG", "ru")
			i18n.SetLang(i18n.RU)
			t.Cleanup(func() { i18n.SetLang(prevLang) })

			code, out, errOut := runCLI(t, "", "deploy", "plan")
			if code != 0 {
				t.Fatalf("RU CLI deploy plan exit=%d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
			}
			if !strings.Contains(out, tc.wantLineRU) {
				t.Errorf("RU CLI output missing full Russian DSA exclusion message.\nwant substring: %q\ngot stdout:\n%s", tc.wantLineRU, out)
			}
			if strings.Contains(out, "not sent to the VM") || strings.Contains(out, "line 1:") || strings.Contains(out, "line 2:") {
				t.Errorf("RU CLI output leaked English tail:\n%s", out)
			}
			if strings.Contains(out, "неподдерживаемый публичный ключ…") {
				t.Errorf("RU CLI output truncated DSA error before algorithm name:\n%s", out)
			}
			if tc.expectEd2551 && (!strings.Contains(out, edFP) || !strings.Contains(out, "ssh-ed25519")) {
				t.Errorf("RU CLI output missing accepted Ed25519 key (%s):\n%s", edFP, out)
			}

			// 2. English JSON CLI (`--json`) and MCP (`deploy_plan`) preserve stable fields & EN text.
			t.Setenv("EVO_LANG", "en")
			i18n.SetLang(i18n.EN)

			code, jsonOut, jsonErr := runCLI(t, "", "--json", "deploy", "plan")
			if code != 0 {
				t.Fatalf("EN --json deploy plan exit=%d, want 0\nstdout:\n%s\nstderr:\n%s", code, jsonOut, jsonErr)
			}
			var cliResp struct {
				UserSSHKeys []map[string]any `json:"user_ssh_keys"`
			}
			if err := json.Unmarshal([]byte(jsonOut), &cliResp); err != nil {
				t.Fatalf("unmarshal CLI JSON: %v\n%s", err, jsonOut)
			}

			planTool, _ := newRegistry().Lookup("deploy_plan")
			mcpText, mcpErr := planTool.Handler(context.Background(), map[string]any{})
			if mcpErr {
				t.Fatalf("MCP deploy_plan error: %s", mcpText)
			}
			var mcpResp struct {
				UserSSHKeys []map[string]any `json:"user_ssh_keys"`
			}
			if err := json.Unmarshal([]byte(mcpText), &mcpResp); err != nil {
				t.Fatalf("unmarshal MCP JSON: %v\n%s", err, mcpText)
			}

			for label, rows := range map[string][]map[string]any{"CLI --json": cliResp.UserSSHKeys, "MCP": mcpResp.UserSSHKeys} {
				wantLen := 1
				errIdx := 0
				if tc.expectEd2551 {
					wantLen = 2
					errIdx = 1
				}
				if len(rows) != wantLen {
					t.Fatalf("%s user_ssh_keys len=%d, want %d: %v", label, len(rows), wantLen, rows)
				}
				if tc.expectEd2551 {
					if rows[0]["type"] != "ssh-ed25519" || rows[0]["fingerprint"] != edFP {
						t.Errorf("%s accepted key row = %v, want ssh-ed25519 %s", label, rows[0], edFP)
					}
				}
				if got, _ := rows[errIdx]["error"].(string); got != tc.wantLineEN {
					t.Errorf("%s rejected key error = %q, want %q", label, got, tc.wantLineEN)
				}
			}
		})
	}
}

// MEDIUM 2: an active (<30 min) local plan saved by a prior version carrying an
// explicit DSA (ssh-dss) key must be rejected BEFORE consent with CONFIG_INVALID
// uniformly across CLI, stdio MCP, and HTTP MCP (even when linux_password is
// present), with 0 paid VM/FIP creations and without echoing the raw .pub or
// comment. A matching legacy Ed25519 plan continues to reach confirmation.
func TestDeployApply_LegacySavedDSAPlanRefusedAllSurfaces(t *testing.T) {
	const sentinelComment = "SENTINEL-LEGACY-DSA-COMMENT@example.test"
	dsaKey := ssh.InsecureKeyAlgoDSA + " " + real1024DSAPubBlobB64 + " " + sentinelComment
	edKey := fb180UserKey

	now := time.Now().UTC()
	makeSavedPlan := func(planID, pubKey string, schemaVerified bool) *deployplan.Plan {
		p := &deployplan.Plan{
			PlanID:    planID,
			CreatedAt: now.Add(-2 * time.Minute),
			ExpiresAt: now.Add(25 * time.Minute),
			Product:   "bare",
			Mode:      "manual",
			ProjectID: pvProject,
			VM: deployplan.VMSpec{
				Name:   "web",
				Flavor: deployplan.FlavorSpec{ID: pvFlavor, Name: "lowcost10-2-4", VCPUs: 2, RAMGB: 4, Share: "1:10"},
				Image:  deployplan.RefSpec{ID: pvImage, Name: "Ubuntu-24.04"},
				Zone:   deployplan.RefSpec{ID: pvZone, Name: "ru.AZ-1"},
				Disk:   deployplan.DiskSpec{SizeGB: 20, Type: "SSD"},
			},
			Network:            deployplan.NetworkSpec{FloatingIP: true},
			SSH:                deployplan.SSHSpec{Login: "user1", KeyName: "user-key"},
			Cost:               pricing.Estimate{Currency: "RUB", ComputeMonthlyRub: 1000, DiskMonthlyRub: 200, TotalMonthlyRub: 1200, Source: pricing.SourceVCPURAM},
			PublicKey:          pubKey,
			MetaSchemaVerified: schemaVerified,
			MetaFields:         []string{"linux_password"},
			MetaStatic:         map[string]string{"name": "user1", "hostname": "web", "public_key": pubKey},
		}
		if schemaVerified {
			p.CallerSSHKey = true
			p.SSHKeyFields = []string{"public_key"}
			if fp := deployplan.KeyFingerprint(pubKey); fp != "" {
				p.SSHKeyFingerprint = fp
			} else {
				// Simulate a pre-v0.59.0 SHA256 fingerprint saved alongside the DSA key.
				p.SSHKeyFingerprint = "SHA256:legacyDSAFingerprintPlaceholder"
			}
		} else {
			p.MetaFields = []string{"name", "hostname", "public_key", "linux_password"}
		}
		return p
	}

	for _, variant := range []struct {
		name           string
		planID         string
		schemaVerified bool
	}{
		{"verified_schema_dsa_plan", "plan-000000000001", true},
		{"legacy_unverified_schema_dsa_plan", "plan-000000000002", false},
	} {
		t.Run(variant.name, func(t *testing.T) {
			w, fake := withJSONWorld(t)
			t.Setenv("EVO_LANG", "en")
			i18n.SetLang(i18n.EN)

			planID := variant.planID
			if err := deployplan.Save(w.dir, makeSavedPlan(planID, dsaKey, variant.schemaVerified)); err != nil {
				t.Fatal(err)
			}

			checkNoLeakAndNoWrites := func(surface, raw string) {
				t.Helper()
				if strings.Contains(raw, sentinelComment) || strings.Contains(raw, real1024DSAPubBlobB64[:24]) {
					t.Errorf("%s leaked raw DSA key or comment:\n%s", surface, raw)
				}
				if writes := fake.takeWrites(); len(writes) != 0 {
					t.Errorf("%s made unexpected cloud writes on refused DSA plan: %v", surface, writes)
				}
			}

			// 1. CLI (without --yes AND with --yes, JSON and text).
			for _, cliArgs := range [][]string{
				{"--json", "deploy", "apply", planID},
				{"--json", "deploy", "apply", planID, "--yes"},
				{"deploy", "apply", planID},
			} {
				fake.reset()
				code, stdout, stderr := runCLI(t, "", cliArgs...)
				if code != clerrors.ExitAuth {
					t.Errorf("CLI %v exit=%d, want %d (CONFIG_INVALID)\nstdout=%s\nstderr=%s", cliArgs, code, clerrors.ExitAuth, stdout, stderr)
				}
				combined := stdout + "\n" + stderr
				if !strings.Contains(combined, "ssh-dss") || !strings.Contains(combined, "deploy plan") {
					t.Errorf("CLI %v missing ssh-dss / replan guidance:\n%s", cliArgs, combined)
				}
				checkNoLeakAndNoWrites("CLI "+strings.Join(cliArgs, " "), combined)
			}

			newMCPServer := func() *mcp.Server {
				s := mcp.New(func(o map[string]any) (*engine.Engine, error) {
					return toolEngine(o)
				}, "fixture")
				declareStateDir(s)
				return s
			}

			// 2. stdio MCP (without and with confirmed=true).
			for _, confirmed := range []bool{false, true} {
				fake.reset()
				args := map[string]any{"plan_id": planID}
				if confirmed {
					args["confirmed"] = true
				}
				m, raw, isErr := callStdioMCPTool(t, newMCPServer(), "deploy_apply", args)
				if !isErr || m["reason"] != clerrors.CodeConfigInvalid {
					t.Errorf("stdio MCP confirmed=%v: isErr=%v reason=%v, want CONFIG_INVALID (%s)", confirmed, isErr, m["reason"], raw)
				}
				if !strings.Contains(raw, "ssh-dss") || !strings.Contains(raw, "deploy_plan") {
					t.Errorf("stdio MCP confirmed=%v missing ssh-dss / replan guidance: %s", confirmed, raw)
				}
				checkNoLeakAndNoWrites("stdio MCP", raw)
			}

			// 3. HTTP MCP (without and with confirmed=true).
			for _, confirmed := range []bool{false, true} {
				fake.reset()
				args := map[string]any{"plan_id": planID}
				if confirmed {
					args["confirmed"] = true
				}
				m, raw, isErr := callHTTPMCPTool(t, newMCPServer(), "deploy_apply", args)
				if !isErr || m["reason"] != clerrors.CodeConfigInvalid {
					t.Errorf("HTTP MCP confirmed=%v: isErr=%v reason=%v, want CONFIG_INVALID (%s)", confirmed, isErr, m["reason"], raw)
				}
				if !strings.Contains(raw, "ssh-dss") || !strings.Contains(raw, "deploy_plan") {
					t.Errorf("HTTP MCP confirmed=%v missing ssh-dss / replan guidance: %s", confirmed, raw)
				}
				checkNoLeakAndNoWrites("HTTP MCP", raw)
			}
		})
	}

	// Positive control: saved Ed25519 plan reaches confirmation_required on CLI, stdio MCP, and HTTP MCP.
	t.Run("positive_control_legacy_ed25519_plan_reaches_confirmation_all_surfaces", func(t *testing.T) {
		w, fake := withJSONWorld(t)
		t.Setenv("EVO_LANG", "en")
		i18n.SetLang(i18n.EN)

		const planID = "plan-000000000003"
		if err := deployplan.Save(w.dir, makeSavedPlan(planID, edKey, true)); err != nil {
			t.Fatal(err)
		}

		// CLI without --yes -> exit 3 (CONFIRMATION_REQUIRED) with preview.
		code, stdout, stderr := runCLI(t, "", "--json", "deploy", "apply", planID)
		if code != clerrors.ExitConfirmationRequired {
			t.Errorf("CLI Ed25519 plan exit=%d, want %d (confirmation_required)\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, stdout, stderr)
		}

		newMCPServer := func() *mcp.Server {
			s := mcp.New(func(o map[string]any) (*engine.Engine, error) {
				return toolEngine(o)
			}, "fixture")
			declareStateDir(s)
			return s
		}

		// stdio MCP without confirmed -> confirmation_required.
		mStdio, rawStdio, isErrStdio := callStdioMCPTool(t, newMCPServer(), "deploy_apply", map[string]any{"plan_id": planID})
		if !isErrStdio || mStdio["status"] != "confirmation_required" {
			t.Errorf("stdio MCP Ed25519 plan: isErr=%v status=%v, want confirmation_required (%s)", isErrStdio, mStdio["status"], rawStdio)
		}

		// HTTP MCP without confirmed -> confirmation_required.
		mHTTP, rawHTTP, isErrHTTP := callHTTPMCPTool(t, newMCPServer(), "deploy_apply", map[string]any{"plan_id": planID})
		if !isErrHTTP || mHTTP["status"] != "confirmation_required" {
			t.Errorf("HTTP MCP Ed25519 plan: isErr=%v status=%v, want confirmation_required (%s)", isErrHTTP, mHTTP["status"], rawHTTP)
		}

		if writes := fake.takeWrites(); len(writes) != 0 {
			t.Errorf("preview-only positive control made cloud writes: %v", writes)
		}
	})
}

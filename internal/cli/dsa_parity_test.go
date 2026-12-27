// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/pricing"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/stack"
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
	dsaLine := images.SSHKeyAlgoDSA + " " + real1024DSAPubBlobB64 + " legacy@example.test"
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
	dsaKey := images.SSHKeyAlgoDSA + " " + real1024DSAPubBlobB64 + " " + sentinelComment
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

// D134: Unconfirmed MCP `deploy` over BOTH stdio and HTTP transports with a
// Compose `.evo.yaml` carrying a DSA key (plain or with no-pty) must fail
// immediately with CONFIG_INVALID (NOT confirmation_required) and 0 VM/FIP
// writes, while Ed25519 (plain and with no-pty) continues to reach
// confirmation_required.
func TestMCPDeploy_ComposeDSAInEvoYAML_RefusedBeforeConfirmationBothTransports(t *testing.T) {
	dsaKey := images.SSHKeyAlgoDSA + " " + real1024DSAPubBlobB64 + " legacy@host"
	dsaNoPty := "no-pty " + dsaKey
	edKey := fb180UserKey
	edNoPty := "no-pty " + edKey

	const composeYAML = "services:\n  web:\n    image: nginx:alpine\n    ports:\n      - \"80:80\"\n"

	writeProject := func(t *testing.T, dir, pubKey string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte(composeYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		evoYAML := "project_id: " + pvProject + "\n" +
			"region: " + pvZone + "\n" +
			"image_id: " + pvImage + "\n" +
			"image_metadata:\n" +
			"  public_key: " + strconv.Quote(pubKey) + "\n"
		if err := os.WriteFile(filepath.Join(dir, ".evo.yaml"), []byte(evoYAML), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	newMCPServer := func() *mcp.Server {
		s := mcp.New(func(o map[string]any) (*engine.Engine, error) {
			return toolEngine(o)
		}, "fixture")
		declareStateDir(s)
		return s
	}

	for _, tc := range []struct {
		name    string
		pubKey  string
		wantDSA bool
	}{
		{"dsa_plain", dsaKey, true},
		{"dsa_no_pty", dsaNoPty, true},
		{"dsa_multiline_comment", "# legacy key\n" + dsaKey, true},
		{"dsa_multiline_mixed", edKey + "\n" + dsaKey, true},
		{"dsa_multiline_no_pty", "# restricted legacy key\n" + dsaNoPty, true},
		{"ed25519_plain", edKey, false},
		{"ed25519_no_pty", edNoPty, false},
		{"ed25519_multiline_no_pty", "# team keys\n" + edKey + "\n" + edNoPty, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, fake := withJSONWorld(t)
			t.Setenv("EVO_LANG", "en")
			i18n.SetLang(i18n.EN)
			writeProject(t, w.dir, tc.pubKey)

			for _, tr := range []struct {
				name string
				call func(*testing.T, *mcp.Server, string, map[string]any) (map[string]any, string, bool)
			}{
				{"stdio", callStdioMCPTool},
				{"http", callHTTPMCPTool},
			} {
				t.Run(tr.name, func(t *testing.T) {
					fake.reset()
					m, raw, isErr := tr.call(t, newMCPServer(), "deploy", map[string]any{})
					if tc.wantDSA {
						if !isErr || m["reason"] != clerrors.CodeConfigInvalid {
							t.Fatalf("%s deploy: isErr=%v reason=%v status=%v, want CONFIG_INVALID (%s)", tr.name, isErr, m["reason"], m["status"], raw)
						}
						if m["status"] == "confirmation_required" {
							t.Fatalf("%s deploy returned confirmation_required for DSA key: %s", tr.name, raw)
						}
						if !strings.Contains(raw, "ssh-dss") || !strings.Contains(raw, "ssh-keygen -t ed25519") {
							t.Errorf("%s deploy missing ssh-dss / Ed25519 hint: %s", tr.name, raw)
						}
					} else {
						if !isErr || m["status"] != "confirmation_required" {
							t.Fatalf("%s deploy: isErr=%v status=%v reason=%v, want confirmation_required (%s)", tr.name, isErr, m["status"], m["reason"], raw)
						}
					}
					if writes := fake.takeWrites(); len(writes) != 0 {
						t.Errorf("%s deploy made cloud writes on preview/refusal: %v", tr.name, writes)
					}
				})
			}
		})
	}
}

// D134: Legacy saved plans on CLI, stdio MCP, and HTTP MCP:
//
//	(a) unverified schema + DSA in a non-standard image_metadata field (with and without password access);
//	(b) non-canonical/corrupted ssh-dss key + canary comment (with and without password access);
//	(c) positive control: valid Ed25519 plan (with and without schema verification) still reaches confirmation.
func TestDeployApply_LegacySavedPlanEdgeCases_AllSurfaces(t *testing.T) {
	const sentinelComment = "SENTINEL-LEGACY-PLAN-CANARY@example.test"
	const corruptBlob = "AAAABROKENNONCANONICALBLOB"
	dsaKey := images.SSHKeyAlgoDSA + " " + real1024DSAPubBlobB64 + " " + sentinelComment
	corruptDSA := images.SSHKeyAlgoDSA + " " + corruptBlob + " " + sentinelComment
	edKey := fb180UserKey

	now := time.Now().UTC()
	basePlan := func(planID string, withPassword bool) *deployplan.Plan {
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
			Network:    deployplan.NetworkSpec{FloatingIP: true},
			SSH:        deployplan.SSHSpec{Login: "user1", KeyName: "user-key"},
			Cost:       pricing.Estimate{Currency: "RUB", ComputeMonthlyRub: 1000, DiskMonthlyRub: 200, TotalMonthlyRub: 1200, Source: pricing.SourceVCPURAM},
			MetaStatic: map[string]string{"name": "user1", "hostname": "web"},
		}
		if withPassword {
			p.MetaFields = []string{"linux_password"}
		}
		return p
	}

	newMCPServer := func() *mcp.Server {
		s := mcp.New(func(o map[string]any) (*engine.Engine, error) {
			return toolEngine(o)
		}, "fixture")
		declareStateDir(s)
		return s
	}

	refusalCases := []struct {
		name  string
		build func() *deployplan.Plan
	}{
		{
			name: "empty_schema_nonstandard_dsa_field_with_password",
			build: func() *deployplan.Plan {
				p := basePlan("plan-000000000101", true)
				p.MetaSchemaVerified = false
				p.MetaStatic["custom_admin_ssh_key"] = dsaKey
				return p
			},
		},
		{
			name: "empty_schema_nonstandard_dsa_field_without_password",
			build: func() *deployplan.Plan {
				p := basePlan("plan-000000000102", false)
				p.MetaSchemaVerified = false
				p.MetaStatic["custom_admin_ssh_key"] = dsaKey
				return p
			},
		},
		{
			name: "corrupt_dsa_public_key_with_password",
			build: func() *deployplan.Plan {
				p := basePlan("plan-000000000103", true)
				p.MetaSchemaVerified = true
				p.CallerSSHKey = true
				p.SSHKeyFields = []string{"public_key"}
				p.SSHKeyFingerprint = "SHA256:legacyPlaceholder"
				p.PublicKey = corruptDSA
				p.MetaStatic["public_key"] = corruptDSA
				return p
			},
		},
		{
			name: "corrupt_dsa_public_key_without_password",
			build: func() *deployplan.Plan {
				p := basePlan("plan-000000000104", false)
				p.MetaSchemaVerified = true
				p.CallerSSHKey = true
				p.SSHKeyFields = []string{"public_key"}
				p.SSHKeyFingerprint = "SHA256:legacyPlaceholder"
				p.PublicKey = corruptDSA
				p.MetaStatic["public_key"] = corruptDSA
				return p
			},
		},
		{
			name: "empty_schema_corrupt_dsa_nonstandard_field_with_password",
			build: func() *deployplan.Plan {
				p := basePlan("plan-000000000105", true)
				p.MetaSchemaVerified = false
				p.MetaStatic["custom_admin_ssh_key"] = corruptDSA
				return p
			},
		},
	}

	for _, tc := range refusalCases {
		t.Run(tc.name, func(t *testing.T) {
			w, fake := withJSONWorld(t)
			t.Setenv("EVO_LANG", "en")
			i18n.SetLang(i18n.EN)

			plan := tc.build()
			if err := deployplan.Save(w.dir, plan); err != nil {
				t.Fatal(err)
			}

			checkNoLeakAndNoWrites := func(surface, raw string) {
				t.Helper()
				for _, secret := range []string{sentinelComment, corruptBlob, real1024DSAPubBlobB64[:24]} {
					if strings.Contains(raw, secret) {
						t.Errorf("%s leaked key material (%q):\n%s", surface, secret, raw)
					}
				}
				if writes := fake.takeWrites(); len(writes) != 0 {
					t.Errorf("%s made unexpected cloud writes: %v", surface, writes)
				}
			}

			// 1. CLI (with and without --yes).
			for _, cliArgs := range [][]string{
				{"--json", "deploy", "apply", plan.PlanID},
				{"--json", "deploy", "apply", plan.PlanID, "--yes"},
			} {
				fake.reset()
				code, stdout, stderr := runCLI(t, "", cliArgs...)
				if code != clerrors.ExitAuth {
					t.Errorf("CLI %v exit=%d, want %d (CONFIG_INVALID)\nstdout=%s\nstderr=%s", cliArgs, code, clerrors.ExitAuth, stdout, stderr)
				}
				combined := stdout + "\n" + stderr
				if !strings.Contains(combined, clerrors.CodeConfigInvalid) || !strings.Contains(combined, "deploy plan") {
					t.Errorf("CLI %v missing CONFIG_INVALID / replan hint:\n%s", cliArgs, combined)
				}
				checkNoLeakAndNoWrites("CLI "+strings.Join(cliArgs, " "), combined)
			}

			// 2. stdio MCP & HTTP MCP (with and without confirmed=true).
			for _, tr := range []struct {
				name string
				call func(*testing.T, *mcp.Server, string, map[string]any) (map[string]any, string, bool)
			}{
				{"stdio", callStdioMCPTool},
				{"http", callHTTPMCPTool},
			} {
				for _, confirmed := range []bool{false, true} {
					fake.reset()
					args := map[string]any{"plan_id": plan.PlanID}
					if confirmed {
						args["confirmed"] = true
					}
					m, raw, isErr := tr.call(t, newMCPServer(), "deploy_apply", args)
					if !isErr || m["reason"] != clerrors.CodeConfigInvalid {
						t.Errorf("%s MCP confirmed=%v: isErr=%v reason=%v status=%v, want CONFIG_INVALID (%s)", tr.name, confirmed, isErr, m["reason"], m["status"], raw)
					}
					if !strings.Contains(raw, "deploy_plan") {
						t.Errorf("%s MCP confirmed=%v missing deploy_plan guidance: %s", tr.name, confirmed, raw)
					}
					checkNoLeakAndNoWrites(tr.name+" MCP", raw)
				}
			}
		})
	}

	// (c) Positive control: valid Ed25519 plans (with verified schema AND without
	// verified schema) continue to reach confirmation_required with 0 writes.
	t.Run("positive_control_valid_ed25519_verified_and_unverified", func(t *testing.T) {
		w, fake := withJSONWorld(t)
		t.Setenv("EVO_LANG", "en")
		i18n.SetLang(i18n.EN)

		// Verified schema Ed25519 plan -> confirmation_required on CLI, stdio, and HTTP.
		verified := basePlan("plan-000000000106", true)
		verified.MetaSchemaVerified = true
		verified.CallerSSHKey = true
		verified.SSHKeyFields = []string{"public_key"}
		verified.SSHKeyFingerprint = deployplan.KeyFingerprint(edKey)
		verified.PublicKey = edKey
		verified.MetaStatic["public_key"] = edKey
		if err := deployplan.Save(w.dir, verified); err != nil {
			t.Fatal(err)
		}

		code, stdout, stderr := runCLI(t, "", "--json", "deploy", "apply", verified.PlanID)
		if code != clerrors.ExitConfirmationRequired {
			t.Errorf("CLI verified Ed25519 exit=%d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, stdout, stderr)
		}
		for _, tr := range []struct {
			name string
			call func(*testing.T, *mcp.Server, string, map[string]any) (map[string]any, string, bool)
		}{
			{"stdio", callStdioMCPTool},
			{"http", callHTTPMCPTool},
		} {
			m, raw, isErr := tr.call(t, newMCPServer(), "deploy_apply", map[string]any{"plan_id": verified.PlanID})
			if !isErr || m["status"] != "confirmation_required" {
				t.Errorf("%s verified Ed25519: isErr=%v status=%v, want confirmation_required (%s)", tr.name, isErr, m["status"], raw)
			}
		}

		// Unverified schema Ed25519 plan -> confirmation_required on CLI and stdio
		// (HTTP preserves its existing schema-verification requirement).
		unverified := basePlan("plan-000000000107", true)
		unverified.MetaSchemaVerified = false
		unverified.PublicKey = edKey
		unverified.MetaStatic["public_key"] = edKey
		if err := deployplan.Save(w.dir, unverified); err != nil {
			t.Fatal(err)
		}

		code, stdout, stderr = runCLI(t, "", "--json", "deploy", "apply", unverified.PlanID)
		if code != clerrors.ExitConfirmationRequired {
			t.Errorf("CLI unverified Ed25519 exit=%d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, stdout, stderr)
		}
		mStdio, rawStdio, isErrStdio := callStdioMCPTool(t, newMCPServer(), "deploy_apply", map[string]any{"plan_id": unverified.PlanID})
		if !isErrStdio || mStdio["status"] != "confirmation_required" {
			t.Errorf("stdio unverified Ed25519: isErr=%v status=%v, want confirmation_required (%s)", isErrStdio, mStdio["status"], rawStdio)
		}
		if writes := fake.takeWrites(); len(writes) != 0 {
			t.Errorf("positive control made cloud writes: %v", writes)
		}
	})
}

type zeroHTTPRecorder struct {
	mu    sync.Mutex
	calls []string
}

func (z *zeroHTTPRecorder) RoundTrip(r *http.Request) (*http.Response, error) {
	z.mu.Lock()
	z.calls = append(z.calls, r.Method+" "+r.URL.String())
	z.mu.Unlock()
	return nil, fmt.Errorf("unexpected HTTP call %s %s", r.Method, r.URL.String())
}

func (z *zeroHTTPRecorder) snapshot() []string {
	z.mu.Lock()
	defer z.mu.Unlock()
	out := make([]string, len(z.calls))
	copy(out, z.calls)
	return out
}

func testCLIRSAKey(t *testing.T, comment string) string {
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

// D134: CLI end-to-end checks for authorized_keys options on modern keys,
// 0 HTTP calls (including 0 POST /token) on ssh-dss inputs across deploy plan,
// vm create --dry-run, and deploy --dry-run, and early .evo/user_authorized_keys
// preview checks.
func TestCLI_AuthorizedKeysOptionsAndZeroHTTPCallsOnDSA(t *testing.T) {
	dsaKey := images.SSHKeyAlgoDSA + " " + real1024DSAPubBlobB64 + " legacy@example.test"
	edKey := fb180UserKey
	rsaKey := testCLIRSAKey(t, "rsa@example.test")

	const composeYAML = "services:\n  web:\n    image: nginx:alpine\n    ports:\n      - \"80:80\"\n"

	// 1. Positive CLI tests: modern keys with standard authorized_keys options succeed
	//    and are preserved verbatim across deploy plan, vm create --dry-run, and deploy --dry-run.
	modernKeys := []struct {
		name string
		key  string
	}{
		{"no_pty_ed25519", "no-pty " + edKey},
		{"no_port_forwarding_no_pty_ed25519", "no-port-forwarding,no-pty " + edKey},
		{"from_no_pty_ed25519", `from="10.0.0.0/8",no-pty ` + edKey},
		{"restrict_no_pty_rsa", "restrict,no-pty " + rsaKey},
	}

	for _, tc := range modernKeys {
		t.Run("accept_cli_"+tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			t.Setenv("EVO_LANG", "en")
			i18n.SetLang(i18n.EN)

			// deploy plan --ssh-key
			code, out, errOut := runCLI(t, "", "--json", "deploy", "plan", "--ssh-key", tc.key)
			if code != 0 {
				t.Fatalf("deploy plan --ssh-key=%q exit=%d\nstdout=%s\nstderr=%s", tc.key, code, out, errOut)
			}
			var planResp map[string]any
			if err := json.Unmarshal([]byte(out), &planResp); err != nil {
				t.Fatalf("unmarshal deploy plan JSON: %v\n%s", err, out)
			}
			planID, _ := planResp["plan_id"].(string)
			saved, err := deployplan.Load(w.dir, planID)
			if err != nil {
				t.Fatal(err)
			}
			if saved.PublicKey != tc.key || saved.MetaStatic["public_key"] != tc.key {
				t.Errorf("saved plan altered key: PublicKey=%q MetaStatic=%q want %q", saved.PublicKey, saved.MetaStatic["public_key"], tc.key)
			}

			// vm create --dry-run --meta public_key=...
			code, out, errOut = runCLI(t, "", "--json", "vm", "create", "web-opt", "--dry-run", "--meta", "public_key="+tc.key)
			if code != 0 {
				t.Fatalf("vm create --dry-run --meta public_key=%q exit=%d\nstdout=%s\nstderr=%s", tc.key, code, out, errOut)
			}

			// .evo/user_authorized_keys with modern optioned key passes vm create --dry-run and deploy --dry-run
			keysPath := filepath.Join(config.DataDir(w.dir), "user_authorized_keys")
			if err := os.MkdirAll(filepath.Dir(keysPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(keysPath, []byte(tc.key+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			code, out, errOut = runCLI(t, "", "--json", "vm", "create", "web-uk", "--dry-run")
			if code != 0 {
				t.Fatalf("vm create --dry-run with modern user_authorized_keys exit=%d\nstdout=%s\nstderr=%s", code, out, errOut)
			}
			if err := os.WriteFile(filepath.Join(w.dir, "docker-compose.yml"), []byte(composeYAML), 0o600); err != nil {
				t.Fatal(err)
			}
			code, out, errOut = runCLI(t, "", "--json", "deploy", "--dry-run")
			if code != 0 {
				t.Fatalf("deploy --dry-run with modern user_authorized_keys exit=%d\nstdout=%s\nstderr=%s", code, out, errOut)
			}
		})
	}

	// 2. Negative CLI tests with REAL engine/IAM wiring + zeroHTTPRecorder:
	//    must fail with exit 2 (CONFIG_INVALID) and 0 HTTP calls (not even POST /token).
	dsaKeys := []struct {
		name string
		key  string
	}{
		{"bare_dsa", dsaKey},
		{"no_pty_dsa", "no-pty " + dsaKey},
		{"command_no_pty_dsa", `command="echo hi",no-pty ` + dsaKey},
		{"mixed_ed25519_and_dsa", edKey + "\n" + dsaKey},
	}

	setupZeroHTTPDir := func(t *testing.T) (string, *zeroHTTPRecorder) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("HOME", dir)
		t.Setenv("USERPROFILE", dir)
		t.Setenv("CLOUDRU_CONFIG_DIR", dir)
		t.Setenv("CLOUDRU_KEY_ID", "00000000000000000000000000000000")
		t.Setenv("CLOUDRU_SECRET", "00000000000000000000000000000000")
		t.Setenv("CLOUDRU_PROJECT_ID", pvProject)
		t.Setenv("CLOUDRU_REGION", pvZone)
		t.Setenv("CLOUDRU_IMAGE_ID", pvImage)
		t.Setenv("EVO_LANG", "en")
		i18n.SetLang(i18n.EN)
		t.Chdir(dir)

		rec := &zeroHTTPRecorder{}
		prevBase := httpretry.DefaultBase
		httpretry.DefaultBase = rec
		t.Cleanup(func() { httpretry.DefaultBase = prevBase })
		return dir, rec
	}

	for _, tc := range dsaKeys {
		t.Run("zero_http_deploy_plan_ssh_key_"+tc.name, func(t *testing.T) {
			_, rec := setupZeroHTTPDir(t)
			code, out, errOut := runCLI(t, "", "--json", "deploy", "plan", "--ssh-key", tc.key)
			if code != clerrors.ExitAuth {
				t.Fatalf("exit=%d, want %d (CONFIG_INVALID)\nstdout=%s\nstderr=%s", code, clerrors.ExitAuth, out, errOut)
			}
			if !strings.Contains(out+errOut, clerrors.CodeConfigInvalid) || !strings.Contains(out+errOut, "ssh-dss") {
				t.Errorf("missing CONFIG_INVALID/ssh-dss diagnostic:\nstdout=%s\nstderr=%s", out, errOut)
			}
			if calls := rec.snapshot(); len(calls) != 0 {
				t.Errorf("expected 0 HTTP calls, got %v", calls)
			}
		})

		t.Run("schema_refused_vm_create_meta_public_key_"+tc.name, func(t *testing.T) {
			_, fake := withJSONWorld(t)
			t.Setenv("EVO_LANG", "en")
			i18n.SetLang(i18n.EN)
			for _, extra := range [][]string{{}, {"--dry-run"}} {
				args := append([]string{"--json", "vm", "create", "web-dsa"}, extra...)
				args = append(args, "--meta", "public_key="+tc.key)
				code, out, errOut := runCLI(t, "", args...)
				if code != clerrors.ExitAuth {
					t.Fatalf("vm create %v exit=%d, want %d (CONFIG_INVALID)\nstdout=%s\nstderr=%s", extra, code, clerrors.ExitAuth, out, errOut)
				}
				if !strings.Contains(out+errOut, clerrors.CodeConfigInvalid) || !strings.Contains(out+errOut, "ssh-dss") {
					t.Errorf("vm create %v missing CONFIG_INVALID/ssh-dss diagnostic:\nstdout=%s\nstderr=%s", extra, out, errOut)
				}
			}
			if writes := fake.takeWrites(); len(writes) != 0 {
				t.Errorf("expected 0 cloud writes for vm create --meta public_key, got %v", writes)
			}
		})

		t.Run("schema_refused_deploy_plan_meta_public_key_"+tc.name, func(t *testing.T) {
			_, fake := withJSONWorld(t)
			t.Setenv("EVO_LANG", "en")
			i18n.SetLang(i18n.EN)
			code, out, errOut := runCLI(t, "", "--json", "deploy", "plan", "--meta", "public_key="+tc.key)
			if code != clerrors.ExitAuth {
				t.Fatalf("deploy plan --meta exit=%d, want %d (CONFIG_INVALID)\nstdout=%s\nstderr=%s", code, clerrors.ExitAuth, out, errOut)
			}
			if !strings.Contains(out+errOut, clerrors.CodeConfigInvalid) || !strings.Contains(out+errOut, "ssh-dss") {
				t.Errorf("deploy plan --meta missing CONFIG_INVALID/ssh-dss diagnostic:\nstdout=%s\nstderr=%s", out, errOut)
			}
			if writes := fake.takeWrites(); len(writes) != 0 {
				t.Errorf("expected 0 cloud writes for deploy plan --meta public_key, got %v", writes)
			}
		})

		t.Run("schema_refused_mcp_provision_and_deploy_plan_meta_public_key_"+tc.name, func(t *testing.T) {
			_, fake := withJSONWorld(t)
			t.Setenv("EVO_LANG", "en")
			i18n.SetLang(i18n.EN)
			newMCPServer := func() *mcp.Server {
				s := mcp.New(func(o map[string]any) (*engine.Engine, error) {
					return toolEngine(o)
				}, "fixture")
				declareStateDir(s)
				return s
			}
			for _, tr := range []struct {
				name string
				call func(*testing.T, *mcp.Server, string, map[string]any) (map[string]any, string, bool)
			}{
				{"stdio", callStdioMCPTool},
				{"http", callHTTPMCPTool},
			} {
				for _, tool := range []string{"provision", "deploy_plan"} {
					m, raw, isErr := tr.call(t, newMCPServer(), tool, map[string]any{
						"name":           "web-dsa",
						"image_metadata": map[string]any{"public_key": tc.key},
					})
					if !isErr || m["reason"] != clerrors.CodeConfigInvalid {
						t.Fatalf("%s MCP %s: isErr=%v reason=%v, want CONFIG_INVALID (%s)", tr.name, tool, isErr, m["reason"], raw)
					}
					if !strings.Contains(raw, "ssh-dss") {
						t.Errorf("%s MCP %s missing ssh-dss diagnostic: %s", tr.name, tool, raw)
					}
				}
			}
			if writes := fake.takeWrites(); len(writes) != 0 {
				t.Errorf("expected 0 cloud writes across MCP provision & deploy_plan, got %v", writes)
			}
		})

		t.Run("schema_refused_deploy_evo_yaml_meta_public_key_"+tc.name, func(t *testing.T) {
			w, fake := withJSONWorld(t)
			t.Setenv("EVO_LANG", "en")
			i18n.SetLang(i18n.EN)
			if err := os.WriteFile(filepath.Join(w.dir, "docker-compose.yml"), []byte(composeYAML), 0o600); err != nil {
				t.Fatal(err)
			}
			evoYAML := "image_id: " + pvImage + "\nimage_metadata:\n  public_key: " + strconv.Quote(tc.key) + "\n"
			if err := os.WriteFile(filepath.Join(w.dir, ".evo.yaml"), []byte(evoYAML), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, extra := range [][]string{{"--dry-run"}, {"--yes"}} {
				args := append([]string{"--json", "deploy"}, extra...)
				code, out, errOut := runCLI(t, "", args...)
				if code != clerrors.ExitAuth {
					t.Fatalf("deploy %v exit=%d, want %d (CONFIG_INVALID)\nstdout=%s\nstderr=%s", extra, code, clerrors.ExitAuth, out, errOut)
				}
				if !strings.Contains(out+errOut, clerrors.CodeConfigInvalid) || !strings.Contains(out+errOut, "ssh-dss") {
					t.Errorf("deploy %v missing CONFIG_INVALID/ssh-dss diagnostic:\nstdout=%s\nstderr=%s", extra, out, errOut)
				}
			}
			if writes := fake.takeWrites(); len(writes) != 0 {
				t.Errorf("expected 0 cloud writes for deploy with .evo.yaml DSA public_key, got %v", writes)
			}
		})

		t.Run("zero_http_user_authorized_keys_previews_"+tc.name, func(t *testing.T) {
			dir, rec := setupZeroHTTPDir(t)
			keysPath := filepath.Join(config.DataDir(dir), "user_authorized_keys")
			if err := os.MkdirAll(filepath.Dir(keysPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(keysPath, []byte(tc.key+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte(composeYAML), 0o600); err != nil {
				t.Fatal(err)
			}

			// vm create --dry-run
			code, out, errOut := runCLI(t, "", "--json", "vm", "create", "web", "--dry-run")
			if code != clerrors.ExitAuth {
				t.Fatalf("vm create --dry-run exit=%d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitAuth, out, errOut)
			}
			if !strings.Contains(out+errOut, "ssh-dss") || !strings.Contains(out+errOut, "user_authorized_keys") {
				t.Errorf("vm create --dry-run missing ssh-dss/user_authorized_keys:\nstdout=%s\nstderr=%s", out, errOut)
			}

			// deploy --dry-run
			code, out, errOut = runCLI(t, "", "--json", "deploy", "--dry-run")
			if code != clerrors.ExitAuth {
				t.Fatalf("deploy --dry-run exit=%d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitAuth, out, errOut)
			}
			if !strings.Contains(out+errOut, "ssh-dss") || !strings.Contains(out+errOut, "user_authorized_keys") {
				t.Errorf("deploy --dry-run missing ssh-dss/user_authorized_keys:\nstdout=%s\nstderr=%s", out, errOut)
			}

			// deploy (without --yes or --dry-run) must also fail before IAM with 0 HTTP.
			code, out, errOut = runCLI(t, "", "--json", "deploy")
			if code != clerrors.ExitAuth {
				t.Fatalf("deploy exit=%d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitAuth, out, errOut)
			}
			if !strings.Contains(out+errOut, clerrors.CodeConfigInvalid) || !strings.Contains(out+errOut, "ssh-dss") || !strings.Contains(out+errOut, "user_authorized_keys") {
				t.Errorf("deploy missing CONFIG_INVALID/ssh-dss/user_authorized_keys:\nstdout=%s\nstderr=%s", out, errOut)
			}

			if calls := rec.snapshot(); len(calls) != 0 {
				t.Errorf("expected 0 HTTP calls across vm create --dry-run, deploy --dry-run, and deploy, got %v", calls)
			}
		})
	}

	// 2b. Zero-HTTP validation of .evo/user_authorized_keys across all new-VM preview paths:
	//     - multiline Ed25519 + DSA on line 2 (including non-1024 / synthetic ssh-dss)
	//     - garbage text and synthetic private key block (0 HTTP, 0 secret body echo)
	//     - positive control with Ed25519 + optioned Ed25519 reaches confirmation_required (exit 3)
	//     - deploy plan D134 contract preserved: excluded lines shown in plan without failing.
	t.Run("zero_http_user_authorized_keys_multiline_dsa_garbage_and_private_key", func(t *testing.T) {
		const (
			garbageMarker = "USERKEYS-GARBAGE-NO-ECHO"
			privMarker    = "USERKEYS-PRIVATE-BODY-NO-ECHO"
		)
		privBlock := "-----BEGIN OPENSSH PRIVATE KEY-----\n" + privMarker + "\n-----END OPENSSH PRIVATE KEY-----\n"
		syntheticDSA := "ssh-dss AAAAB3NzaC1kc3MAAACB synthetic@host"

		cases := []struct {
			name     string
			content  string
			wantLine string
			wantDSA  bool
		}{
			{"dsa_line_1", dsaKey + "\n", "line 1", true},
			{"ed_plus_no_pty_dsa_line_2", edKey + "\nno-pty " + dsaKey + "\n", "line 2", true},
			{"ed_plus_synthetic_dsa_line_2", edKey + "\nno-pty " + syntheticDSA + "\n", "line 2", false},
			{"garbage_line_1", "not-a-key " + garbageMarker + "\n", "line 1", false},
			{"private_key_line_1", privBlock, "line 1", false},
			{"ed_plus_private_key_line_2", edKey + "\n" + privBlock, "line 2", false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dir, rec := setupZeroHTTPDir(t)
				keysPath := filepath.Join(config.DataDir(dir), "user_authorized_keys")
				if err := os.MkdirAll(filepath.Dir(keysPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(keysPath, []byte(tc.content), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte(composeYAML), 0o600); err != nil {
					t.Fatal(err)
				}

				for _, cmdArgs := range [][]string{
					{"--json", "vm", "create", "web", "--dry-run"},
					{"--json", "deploy", "--dry-run"},
					{"--json", "deploy"},
				} {
					code, out, errOut := runCLI(t, "", cmdArgs...)
					combined := out + errOut
					if code != clerrors.ExitAuth {
						t.Fatalf("%v exit=%d, want %d (CONFIG_INVALID)\nstdout=%s\nstderr=%s", cmdArgs, code, clerrors.ExitAuth, out, errOut)
					}
					if !strings.Contains(combined, clerrors.CodeConfigInvalid) ||
						!strings.Contains(combined, "user_authorized_keys") ||
						!strings.Contains(combined, tc.wantLine) {
						t.Errorf("%v missing CONFIG_INVALID/user_authorized_keys/%s:\nstdout=%s\nstderr=%s", cmdArgs, tc.wantLine, out, errOut)
					}
					if tc.wantDSA && !strings.Contains(combined, "ssh-dss") {
						t.Errorf("%v missing ssh-dss diagnostic:\nstdout=%s\nstderr=%s", cmdArgs, out, errOut)
					}
					if strings.Contains(combined, privMarker) || strings.Contains(combined, garbageMarker) {
						t.Errorf("%v leaked user_authorized_keys line content:\nstdout=%s\nstderr=%s", cmdArgs, out, errOut)
					}
				}
				if calls := rec.snapshot(); len(calls) != 0 {
					t.Errorf("expected 0 HTTP calls for %s, got %v", tc.name, calls)
				}
			})
		}

		// Positive control: replacing line 2 with optioned Ed25519 lets `evo deploy --json`
		// reach the confirmation_required preview (exit 3) with 0 cloud writes.
		t.Run("positive_control_deploy_multiline_optioned_ed25519", func(t *testing.T) {
			w, fake := withJSONWorld(t)
			t.Setenv("EVO_LANG", "en")
			i18n.SetLang(i18n.EN)
			keysPath := filepath.Join(config.DataDir(w.dir), "user_authorized_keys")
			if err := os.MkdirAll(filepath.Dir(keysPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(keysPath, []byte(edKey+"\nno-pty "+edKey+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(w.dir, "docker-compose.yml"), []byte(composeYAML), 0o600); err != nil {
				t.Fatal(err)
			}
			code, out, errOut := runCLI(t, "", "--json", "deploy")
			if code != clerrors.ExitConfirmationRequired {
				t.Fatalf("deploy exit=%d, want %d (confirmation_required)\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, out, errOut)
			}
			if !strings.Contains(out+errOut, "confirmation_required") {
				t.Errorf("deploy missing confirmation_required:\nstdout=%s\nstderr=%s", out, errOut)
			}
			if writes := fake.takeWrites(); len(writes) != 0 {
				t.Errorf("expected 0 cloud writes, got %v", writes)
			}
		})

		// D134 contract preserved: `evo deploy plan` shows excluded garbage/private lines
		// in the plan instead of failing and never echoes the private key body.
		t.Run("deploy_plan_keeps_d134_excluded_lines_contract", func(t *testing.T) {
			w, _ := withJSONWorld(t)
			t.Setenv("EVO_LANG", "en")
			i18n.SetLang(i18n.EN)
			keysPath := filepath.Join(config.DataDir(w.dir), "user_authorized_keys")
			if err := os.MkdirAll(filepath.Dir(keysPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(keysPath, []byte(edKey+"\nnot-a-key "+garbageMarker+"\n"+privBlock), 0o600); err != nil {
				t.Fatal(err)
			}
			code, out, errOut := runCLI(t, "", "--json", "deploy", "plan")
			if code != 0 {
				t.Fatalf("deploy plan exit=%d, want 0\nstdout=%s\nstderr=%s", code, out, errOut)
			}
			if !strings.Contains(out, `"plan_id"`) || !strings.Contains(out, "not sent to the VM") {
				t.Errorf("deploy plan missing plan_id or excluded-line diagnostics:\nstdout=%s\nstderr=%s", out, errOut)
			}
			if strings.Contains(out+errOut, privMarker) || strings.Contains(out+errOut, garbageMarker) {
				t.Errorf("deploy plan leaked rejected line content:\nstdout=%s\nstderr=%s", out, errOut)
			}
		})
	})

	// 3. Schema-aware CLI + MCP tests for empty public_key (USAGE, exit 1),
	//    invalid/garbage/private public_key (CONFIG_INVALID, exit 2),
	//    and file (@path) / stdin (-) inputs carrying ssh-dss — 0 cloud writes.
	t.Run("schema_refused_meta_public_key_empty_invalid_file_and_stdin", func(t *testing.T) {
		w, fake := withJSONWorld(t)
		t.Setenv("EVO_LANG", "en")
		i18n.SetLang(i18n.EN)

		// Empty string --meta public_key= -> exit 1 (USAGE), 0 cloud writes.
		for _, cmdArgs := range [][]string{
			{"--json", "vm", "create", "web-empty", "--meta", "public_key="},
			{"--json", "deploy", "plan", "--meta", "public_key="},
		} {
			code, out, errOut := runCLI(t, "", cmdArgs...)
			if code != clerrors.ExitGeneral {
				t.Fatalf("%v exit=%d, want %d (USAGE)\nstdout=%s\nstderr=%s", cmdArgs, code, clerrors.ExitGeneral, out, errOut)
			}
			if !strings.Contains(out+errOut, clerrors.CodeUsage) || !strings.Contains(out+errOut, "empty value") {
				t.Errorf("%v missing USAGE/empty value:\nstdout=%s\nstderr=%s", cmdArgs, out, errOut)
			}
		}

		// MCP empty public_key -> USAGE, 0 cloud writes.
		newMCPServer := func() *mcp.Server {
			s := mcp.New(func(o map[string]any) (*engine.Engine, error) {
				return toolEngine(o)
			}, "fixture")
			declareStateDir(s)
			return s
		}
		for _, tool := range []string{"provision", "deploy_plan"} {
			m, raw, isErr := callStdioMCPTool(t, newMCPServer(), tool, map[string]any{
				"name":           "web-empty",
				"image_metadata": map[string]any{"public_key": ""},
			})
			if !isErr || m["reason"] != clerrors.CodeUsage {
				t.Fatalf("MCP %s empty public_key: isErr=%v reason=%v, want USAGE (%s)", tool, isErr, m["reason"], raw)
			}
		}

		// Garbage and private key -> exit 2 (CONFIG_INVALID), 0 cloud writes, zero secret echo.
		privKey := "-----BEGIN OPENSSH PRIVATE KEY-----\nCLI-SECRET-BODY-NO-ECHO\n-----END OPENSSH PRIVATE KEY-----"
		for _, badVal := range []string{"not-a-key", privKey} {
			for _, cmdArgs := range [][]string{
				{"--json", "vm", "create", "web-bad", "--meta", "public_key=" + badVal},
				{"--json", "deploy", "plan", "--meta", "public_key=" + badVal},
			} {
				code, out, errOut := runCLI(t, "", cmdArgs...)
				if code != clerrors.ExitAuth {
					t.Fatalf("%v exit=%d, want %d (CONFIG_INVALID)\nstdout=%s\nstderr=%s", cmdArgs, code, clerrors.ExitAuth, out, errOut)
				}
				if !strings.Contains(out+errOut, clerrors.CodeConfigInvalid) || !strings.Contains(out+errOut, "public SSH key") {
					t.Errorf("%v missing CONFIG_INVALID/public SSH key:\nstdout=%s\nstderr=%s", cmdArgs, out, errOut)
				}
				if strings.Contains(out+errOut, "CLI-SECRET-BODY-NO-ECHO") {
					t.Errorf("%v leaked private key body", cmdArgs)
				}
			}
		}

		// @file and stdin (-) carrying ssh-dss -> exit 2 (CONFIG_INVALID), 0 cloud writes.
		dsaPath := filepath.Join(w.dir, "id_dsa.pub")
		if err := os.WriteFile(dsaPath, []byte("no-pty "+dsaKey+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		code, out, errOut := runCLI(t, "", "--json", "vm", "create", "web-file", "--meta", "public_key=@"+dsaPath)
		if code != clerrors.ExitAuth || !strings.Contains(out+errOut, "ssh-dss") {
			t.Fatalf("vm create @file exit=%d want %d with ssh-dss\nstdout=%s\nstderr=%s", code, clerrors.ExitAuth, out, errOut)
		}
		code, out, errOut = runCLI(t, dsaKey+"\n", "--json", "vm", "create", "web-stdin", "--meta", "public_key=-")
		if code != clerrors.ExitAuth || !strings.Contains(out+errOut, "ssh-dss") {
			t.Fatalf("vm create stdin exit=%d want %d with ssh-dss\nstdout=%s\nstderr=%s", code, clerrors.ExitAuth, out, errOut)
		}

		if writes := fake.takeWrites(); len(writes) != 0 {
			t.Errorf("expected 0 cloud writes across all empty/invalid/file/stdin checks, got %v", writes)
		}
	})
}

// Regression tests for .evo/user_authorized_keys in `deploy plan` (CLI text RU/EN,
// CLI --json, stdio MCP, HTTP MCP) and parity with `deploy` validation:
//   - tokens with a marker glued onto a key-type prefix (ssh-dssTEST_TOKEN_LEAK,
//     ssh-ed25519TEST_TOKEN_LEAK) are excluded with their 1-based line number and
//     never leak the marker into CLI or MCP output;
//   - a modern Ed25519 key with an unknown option (bogus-opt ssh-ed25519 ...) is
//     excluded from user_ssh_keys (with its 1-based line number) instead of being
//     shown as accepted;
//   - positive control: no-pty ssh-ed25519 ... is accepted in user_ssh_keys and
//     passes validation through confirmation_required.
func TestDeployPlan_UserKeys_NoTokenLeakAndUnknownOptionParity(t *testing.T) {
	edKey := fb180UserKey
	edPub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(edKey))
	if err != nil {
		t.Fatal(err)
	}
	edFP := ssh.FingerprintSHA256(edPub)
	validNoPty := "no-pty " + edKey
	bogusOptEd := "bogus-opt " + edKey

	const (
		leakMarker  = "TEST_TOKEN_LEAK"
		composeYAML = "services:\n  web:\n    image: nginx:alpine\n    ports:\n      - \"80:80\"\n"
	)

	newMCPServer := func() *mcp.Server {
		s := mcp.New(func(o map[string]any) (*engine.Engine, error) {
			return toolEngine(o)
		}, "fixture")
		declareStateDir(s)
		return s
	}

	writeUserKeys := func(t *testing.T, dir, content string) {
		t.Helper()
		keysPath := filepath.Join(config.DataDir(dir), "user_authorized_keys")
		if err := os.MkdirAll(filepath.Dir(keysPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keysPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("glued_key_type_prefix_markers_never_leak_cli_or_mcp", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		content := strings.Join([]string{
			"ssh-dss" + leakMarker,
			"ssh-ed25519" + leakMarker + " AAAA comment",
			validNoPty,
		}, "\n") + "\n"
		writeUserKeys(t, w.dir, content)

		// 1. CLI human output in RU and EN.
		for _, lang := range []struct {
			code       string
			wantLine1  string
			wantLine2  string
			forbidTail string
		}{
			{
				code:       i18n.RU,
				wantLine1:  "строка 1: не запись authorized_keys; на ВМ не отправляется",
				wantLine2:  "строка 2: не запись authorized_keys; на ВМ не отправляется",
				forbidTail: "not sent to the VM",
			},
			{
				code:       i18n.EN,
				wantLine1:  "line 1: not an authorized_keys entry; not sent to the VM",
				wantLine2:  "line 2: not an authorized_keys entry; not sent to the VM",
				forbidTail: "на ВМ не отправляется",
			},
		} {
			prev := i18n.Lang()
			t.Setenv("EVO_LANG", lang.code)
			i18n.SetLang(lang.code)
			code, out, errOut := runCLI(t, "", "deploy", "plan")
			i18n.SetLang(prev)
			if code != 0 {
				t.Fatalf("[%s] CLI deploy plan exit=%d, want 0\nstdout=%s\nstderr=%s", lang.code, code, out, errOut)
			}
			combined := out + "\n" + errOut
			if strings.Contains(combined, leakMarker) {
				t.Errorf("[%s] CLI deploy plan leaked %q:\n%s", lang.code, leakMarker, combined)
			}
			if !strings.Contains(out, lang.wantLine1) || !strings.Contains(out, lang.wantLine2) {
				t.Errorf("[%s] CLI deploy plan missing expected line exclusions:\nwant %q and %q\ngot:\n%s", lang.code, lang.wantLine1, lang.wantLine2, out)
			}
			if strings.Contains(out, lang.forbidTail) {
				t.Errorf("[%s] CLI deploy plan leaked opposite-language tail:\n%s", lang.code, out)
			}
			if !strings.Contains(out, edFP) {
				t.Errorf("[%s] CLI deploy plan missing accepted no-pty Ed25519 fingerprint %s:\n%s", lang.code, edFP, out)
			}
		}

		// 2. CLI --json, stdio MCP, and HTTP MCP (EN).
		prev := i18n.Lang()
		t.Setenv("EVO_LANG", "en")
		i18n.SetLang(i18n.EN)
		t.Cleanup(func() { i18n.SetLang(prev) })

		code, jsonOut, jsonErr := runCLI(t, "", "--json", "deploy", "plan")
		if code != 0 {
			t.Fatalf("CLI --json deploy plan exit=%d, want 0\nstdout=%s\nstderr=%s", code, jsonOut, jsonErr)
		}
		if strings.Contains(jsonOut+jsonErr, leakMarker) {
			t.Fatalf("CLI --json deploy plan leaked %q:\n%s", leakMarker, jsonOut+jsonErr)
		}
		var cliResp map[string]any
		if err := json.Unmarshal([]byte(jsonOut), &cliResp); err != nil {
			t.Fatalf("unmarshal CLI JSON: %v\n%s", err, jsonOut)
		}

		stdioResp, stdioRaw, stdioErr := callStdioMCPTool(t, newMCPServer(), "deploy_plan", map[string]any{})
		if stdioErr {
			t.Fatalf("stdio MCP deploy_plan error: %s", stdioRaw)
		}
		httpResp, httpRaw, httpErr := callHTTPMCPTool(t, newMCPServer(), "deploy_plan", map[string]any{})
		if httpErr {
			t.Fatalf("HTTP MCP deploy_plan error: %s", httpRaw)
		}
		for surface, raw := range map[string]string{"stdio MCP": stdioRaw, "HTTP MCP": httpRaw} {
			if strings.Contains(raw, leakMarker) {
				t.Errorf("%s deploy_plan leaked %q:\n%s", surface, leakMarker, raw)
			}
		}

		for label, resp := range map[string]map[string]any{
			"CLI --json": cliResp,
			"stdio MCP":  stdioResp,
			"HTTP MCP":   httpResp,
		} {
			if pid, _ := resp["plan_id"].(string); pid == "" {
				t.Errorf("%s missing plan_id: %v", label, resp)
			}
			rows, _ := resp["user_ssh_keys"].([]any)
			if len(rows) != 3 {
				t.Fatalf("%s user_ssh_keys len=%d, want 3: %v", label, len(rows), rows)
			}
			acc, _ := rows[0].(map[string]any)
			if acc["type"] != "ssh-ed25519" || acc["fingerprint"] != edFP {
				t.Errorf("%s accepted key = %v, want ssh-ed25519 %s", label, acc, edFP)
			}
			for i, wantErr := range []string{
				"line 1: not an authorized_keys entry; not sent to the VM",
				"line 2: not an authorized_keys entry; not sent to the VM",
			} {
				rej, _ := rows[1+i].(map[string]any)
				if got, _ := rej["error"].(string); got != wantErr {
					t.Errorf("%s rejected[%d] = %q, want %q", label, i, got, wantErr)
				}
			}
		}
	})

	t.Run("unknown_option_ed25519_excluded_in_deploy_plan_cli_and_mcp", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		writeUserKeys(t, w.dir, bogusOptEd+"\n")

		prev := i18n.Lang()
		t.Setenv("EVO_LANG", "en")
		i18n.SetLang(i18n.EN)
		t.Cleanup(func() { i18n.SetLang(prev) })

		code, jsonOut, jsonErr := runCLI(t, "", "--json", "deploy", "plan")
		if code != 0 {
			t.Fatalf("CLI --json deploy plan exit=%d, want 0\nstdout=%s\nstderr=%s", code, jsonOut, jsonErr)
		}
		if strings.Contains(jsonOut+jsonErr, "bogus-opt") {
			t.Errorf("CLI --json deploy plan echoed unknown option name:\n%s", jsonOut+jsonErr)
		}
		var cliResp map[string]any
		if err := json.Unmarshal([]byte(jsonOut), &cliResp); err != nil {
			t.Fatalf("unmarshal CLI JSON: %v\n%s", err, jsonOut)
		}

		stdioResp, stdioRaw, stdioErr := callStdioMCPTool(t, newMCPServer(), "deploy_plan", map[string]any{})
		if stdioErr {
			t.Fatalf("stdio MCP deploy_plan error: %s", stdioRaw)
		}
		httpResp, httpRaw, httpErr := callHTTPMCPTool(t, newMCPServer(), "deploy_plan", map[string]any{})
		if httpErr {
			t.Fatalf("HTTP MCP deploy_plan error: %s", httpRaw)
		}
		for surface, raw := range map[string]string{"stdio MCP": stdioRaw, "HTTP MCP": httpRaw} {
			if strings.Contains(raw, "bogus-opt") {
				t.Errorf("%s deploy_plan echoed unknown option name:\n%s", surface, raw)
			}
		}

		for label, resp := range map[string]map[string]any{
			"CLI --json": cliResp,
			"stdio MCP":  stdioResp,
			"HTTP MCP":   httpResp,
		} {
			if pid, _ := resp["plan_id"].(string); pid == "" {
				t.Errorf("%s missing plan_id: %v", label, resp)
			}
			rows, _ := resp["user_ssh_keys"].([]any)
			if len(rows) != 1 {
				t.Fatalf("%s user_ssh_keys len=%d, want 1 (excluded only, 0 accepted): %v", label, len(rows), rows)
			}
			row, _ := rows[0].(map[string]any)
			if row["fingerprint"] != nil || row["type"] != nil {
				t.Errorf("%s unexpectedly accepted bogus-opt key: %v", label, row)
			}
			want := "line 1: not an authorized_keys entry; not sent to the VM"
			if got, _ := row["error"].(string); got != want {
				t.Errorf("%s rejected error = %q, want %q", label, got, want)
			}
		}

		// RU human CLI output also excludes line 1 without echoing bogus-opt.
		t.Setenv("EVO_LANG", "ru")
		i18n.SetLang(i18n.RU)
		code, ruOut, ruErr := runCLI(t, "", "deploy", "plan")
		if code != 0 {
			t.Fatalf("RU CLI deploy plan exit=%d, want 0\nstdout=%s\nstderr=%s", code, ruOut, ruErr)
		}
		if strings.Contains(ruOut+ruErr, "bogus-opt") || strings.Contains(ruOut, edFP) {
			t.Errorf("RU CLI deploy plan accepted or echoed bogus-opt key:\n%s", ruOut)
		}
		wantRU := "строка 1: не запись authorized_keys; на ВМ не отправляется"
		if !strings.Contains(ruOut, wantRU) {
			t.Errorf("RU CLI deploy plan missing %q:\n%s", wantRU, ruOut)
		}
	})

	t.Run("positive_control_no_pty_ed25519_accepted_in_plan_and_reaches_confirmation", func(t *testing.T) {
		w, fake := withJSONWorld(t)
		prev := i18n.Lang()
		t.Setenv("EVO_LANG", "en")
		i18n.SetLang(i18n.EN)
		t.Cleanup(func() { i18n.SetLang(prev) })

		writeUserKeys(t, w.dir, validNoPty+"\n")
		if err := os.WriteFile(filepath.Join(w.dir, "docker-compose.yml"), []byte(composeYAML), 0o600); err != nil {
			t.Fatal(err)
		}

		// 1. deploy plan accepts no-pty Ed25519 into user_ssh_keys (CLI & MCP).
		code, out, errOut := runCLI(t, "", "--json", "deploy", "plan")
		if code != 0 {
			t.Fatalf("CLI --json deploy plan exit=%d, want 0\nstdout=%s\nstderr=%s", code, out, errOut)
		}
		var planResp map[string]any
		if err := json.Unmarshal([]byte(out), &planResp); err != nil {
			t.Fatalf("unmarshal CLI deploy plan JSON: %v\n%s", err, out)
		}
		planID, _ := planResp["plan_id"].(string)
		if planID == "" {
			t.Fatalf("missing plan_id: %s", out)
		}
		rows, _ := planResp["user_ssh_keys"].([]any)
		if len(rows) != 1 {
			t.Fatalf("user_ssh_keys len=%d, want 1: %v", len(rows), rows)
		}
		row, _ := rows[0].(map[string]any)
		if row["type"] != "ssh-ed25519" || row["fingerprint"] != edFP || row["error"] != nil {
			t.Fatalf("unexpected accepted key row: %v", row)
		}
		opts, _ := row["options"].([]any)
		if len(opts) != 1 || opts[0] != "no-pty" {
			t.Errorf("options = %v, want [no-pty]", row["options"])
		}

		// 2. deploy apply <plan_id> (CLI + MCP) and `evo deploy` reach confirmation_required with 0 writes.
		code, applyOut, applyErr := runCLI(t, "", "--json", "deploy", "apply", planID)
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("CLI deploy apply exit=%d, want %d (confirmation_required)\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, applyOut, applyErr)
		}
		mMCP, rawMCP, isErrMCP := callStdioMCPTool(t, newMCPServer(), "deploy_apply", map[string]any{"plan_id": planID})
		if !isErrMCP || mMCP["status"] != "confirmation_required" {
			t.Fatalf("MCP deploy_apply status=%v isErr=%v, want confirmation_required (%s)", mMCP["status"], isErrMCP, rawMCP)
		}
		code, deployOut, deployErr := runCLI(t, "", "--json", "deploy")
		if code != clerrors.ExitConfirmationRequired || !strings.Contains(deployOut+deployErr, "confirmation_required") {
			t.Fatalf("CLI deploy exit=%d, want %d (confirmation_required)\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, deployOut, deployErr)
		}
		if writes := fake.takeWrites(); len(writes) != 0 {
			t.Errorf("positive control made cloud writes: %v", writes)
		}
	})
}

// F-01 parity regression across CLI (RU, EN, --json), stdio MCP, and HTTP MCP:
//   - stack plan with a VM and DSA in .evo/user_authorized_keys fails locally
//     with exit 2 / CONFIG_INVALID, 0 HTTP calls (0 IAM), 0 saved jobs, and
//     clear RU/EN ssh-dss (DSA) + line-number diagnostics (never falling back
//     to status="planned" with "the flavor size is unknown").
//   - stack apply on a pre-existing saved job when .evo/user_authorized_keys
//     contains DSA fails BEFORE consent with exit 2 / CONFIG_INVALID (never
//     exit 3 CONFIRMATION_REQUIRED or exit 5 API_ERROR) and 0 HTTP calls.
//   - Control case with valid `no-pty ssh-ed25519` succeeds on stack plan with
//     VM pricing (total_monthly_rub > 0) and reaches confirmation_required on
//     unconfirmed stack apply across all surfaces.
func TestStackPlanAndApply_DSA_CLIAndMCPParity(t *testing.T) {
	const sentinelComment = "SENTINEL-STACK-PARITY-DSA@example.test"
	dsaKey := images.SSHKeyAlgoDSA + " " + real1024DSAPubBlobB64 + " " + sentinelComment
	edKey := fb180UserKey

	newWorldMCPServer := func() *mcp.Server {
		s := mcp.New(func(o map[string]any) (*engine.Engine, error) {
			if o == nil {
				o = map[string]any{}
			}
			return toolEngine(o)
		}, "fixture")
		declareStateDir(s)
		return s
	}

	setupZeroHTTPDir := func(t *testing.T) (string, *zeroHTTPRecorder) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("HOME", dir)
		t.Setenv("USERPROFILE", dir)
		t.Setenv("CLOUDRU_CONFIG_DIR", dir)
		t.Setenv("CLOUDRU_KEY_ID", "00000000000000000000000000000000")
		t.Setenv("CLOUDRU_SECRET", "00000000000000000000000000000000")
		t.Setenv("CLOUDRU_PROJECT_ID", pvProject)
		t.Setenv("CLOUDRU_REGION", pvZone)
		t.Setenv("CLOUDRU_IMAGE_ID", pvImage)
		t.Chdir(dir)

		rec := &zeroHTTPRecorder{}
		prevBase := httpretry.DefaultBase
		httpretry.DefaultBase = rec
		t.Cleanup(func() { httpretry.DefaultBase = prevBase })
		return dir, rec
	}

	writeUserKeys := func(t *testing.T, dir, content string) {
		t.Helper()
		p := filepath.Join(config.DataDir(dir), "user_authorized_keys")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	savedJobsCount := func(t *testing.T, home string) int {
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

	t.Run("zero_http_stack_plan_dsa_all_surfaces", func(t *testing.T) {
		dir, rec := setupZeroHTTPDir(t)
		prevLang := i18n.Lang()
		t.Cleanup(func() { i18n.SetLang(prevLang) })

		writeUserKeys(t, dir, "# test\nno-pty "+dsaKey+"\n")

		manifestObj := map[string]any{
			"name": "qa-stack",
			"vm": map[string]any{
				"name":   "web",
				"flavor": "lowcost10-2-4",
				"image":  "Ubuntu 22.04",
				"zone":   pvZone,
			},
		}
		manifestRaw, err := json.Marshal(manifestObj)
		if err != nil {
			t.Fatal(err)
		}
		manifestPath := filepath.Join(dir, "stack.json")
		if err := os.WriteFile(manifestPath, manifestRaw, 0o600); err != nil {
			t.Fatal(err)
		}

		// 1. CLI RU (human) and CLI RU --json.
		t.Setenv("EVO_LANG", "ru")
		i18n.SetLang(i18n.RU)
		code, stdout, stderr := runCLI(t, "", "stack", "plan", "--manifest", manifestPath)
		combined := stdout + "\n" + stderr
		if code != clerrors.ExitAuth {
			t.Fatalf("RU CLI stack plan exit=%d, want %d (CONFIG_INVALID)\n%s", code, clerrors.ExitAuth, combined)
		}
		if !strings.Contains(combined, "ssh-dss (DSA)") || !strings.Contains(combined, "строка 2") {
			t.Errorf("RU CLI stack plan missing ssh-dss (DSA) / строка 2:\n%s", combined)
		}
		if strings.Contains(combined, "размер flavor неизвестен") || strings.Contains(combined, sentinelComment) {
			t.Errorf("RU CLI stack plan bad text or sentinel leak:\n%s", combined)
		}

		code, stdout, stderr = runCLI(t, "", "--json", "stack", "plan", "--manifest", manifestPath)
		if code != clerrors.ExitAuth {
			t.Fatalf("RU --json CLI stack plan exit=%d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitAuth, stdout, stderr)
		}
		var ruJSON struct {
			Error struct {
				Code    int    `json:"code"`
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(stderr), &ruJSON); err != nil {
			t.Fatalf("unmarshal RU --json stack plan stderr: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
		}
		if ruJSON.Error.Code != clerrors.ExitAuth || ruJSON.Error.Reason != clerrors.CodeConfigInvalid || !strings.Contains(ruJSON.Error.Message, "line 2") || !strings.Contains(ruJSON.Error.Message, "ssh-dss (DSA)") {
			t.Errorf("RU --json stack plan unexpected error payload: %+v", ruJSON.Error)
		}

		// 2. CLI EN (human) and CLI EN --json.
		t.Setenv("EVO_LANG", "en")
		i18n.SetLang(i18n.EN)
		code, stdout, stderr = runCLI(t, "", "stack", "plan", "--manifest", manifestPath)
		combined = stdout + "\n" + stderr
		if code != clerrors.ExitAuth {
			t.Fatalf("EN CLI stack plan exit=%d, want %d (CONFIG_INVALID)\n%s", code, clerrors.ExitAuth, combined)
		}
		if !strings.Contains(combined, "ssh-dss (DSA)") || !strings.Contains(combined, "line 2") {
			t.Errorf("EN CLI stack plan missing ssh-dss (DSA) / line 2:\n%s", combined)
		}
		if strings.Contains(combined, "the flavor size is unknown") || strings.Contains(combined, sentinelComment) {
			t.Errorf("EN CLI stack plan bad text or sentinel leak:\n%s", combined)
		}

		code, stdout, stderr = runCLI(t, "", "--json", "stack", "plan", "--manifest", manifestPath)
		if code != clerrors.ExitAuth {
			t.Fatalf("EN --json CLI stack plan exit=%d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitAuth, stdout, stderr)
		}
		var enJSON struct {
			Error struct {
				Code    int    `json:"code"`
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(stderr), &enJSON); err != nil {
			t.Fatalf("unmarshal EN --json stack plan stderr: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
		}
		if enJSON.Error.Code != clerrors.ExitAuth || enJSON.Error.Reason != clerrors.CodeConfigInvalid || !strings.Contains(enJSON.Error.Message, "line 2") || !strings.Contains(enJSON.Error.Message, "ssh-dss (DSA)") {
			t.Errorf("EN --json stack plan unexpected error payload: %+v", enJSON.Error)
		}

		// 3. stdio MCP and HTTP MCP (production newMCPServer factory).
		for _, surface := range []struct {
			name string
			call func(*testing.T, *mcp.Server, string, map[string]any) (map[string]any, string, bool)
		}{
			{"stdio MCP", callStdioMCPTool},
			{"HTTP MCP", callHTTPMCPTool},
		} {
			m, raw, isErr := surface.call(t, newMCPServer(nil), "stack_plan", map[string]any{"manifest": manifestObj})
			if !isErr || m["reason"] != clerrors.CodeConfigInvalid {
				t.Fatalf("%s stack_plan isErr=%v reason=%v, want CONFIG_INVALID (%s)", surface.name, isErr, m["reason"], raw)
			}
			if msg, _ := m["error"].(string); !strings.Contains(msg, "ssh-dss (DSA)") || !strings.Contains(msg, "line 2") {
				t.Errorf("%s stack_plan error=%q missing ssh-dss (DSA) / line 2", surface.name, msg)
			}
			if strings.Contains(raw, sentinelComment) || strings.Contains(raw, "the flavor size is unknown") {
				t.Errorf("%s stack_plan bad text or sentinel leak: %s", surface.name, raw)
			}
		}

		if calls := rec.snapshot(); len(calls) != 0 {
			t.Errorf("stack_plan with DSA made HTTP calls %v, want 0", calls)
		}
		if n := savedJobsCount(t, dir); n != 0 {
			t.Errorf("stack_plan with DSA persisted %d job(s), want 0", n)
		}
	})

	t.Run("zero_http_stack_apply_dsa_after_plan_all_surfaces", func(t *testing.T) {
		dir, rec := setupZeroHTTPDir(t)
		prevLang := i18n.Lang()
		t.Cleanup(func() { i18n.SetLang(prevLang) })

		// Pre-existing saved job (e.g. planned before .evo/user_authorized_keys changed).
		job := stack.Plan(stack.Manifest{
			Name: "preexisting",
			VM: &stack.VMSpec{
				Name:   "web",
				Flavor: "lowcost10-2-4",
				Image:  pvImage,
				Zone:   pvZone,
			},
		})
		job.ProjectID = pvProject
		if err := job.Save(); err != nil {
			t.Fatal(err)
		}

		// Mixed Ed25519 (line 1) + DSA (line 2).
		writeUserKeys(t, dir, edKey+"\nno-pty "+dsaKey+"\n")

		// CLI RU human (no --yes and with --yes).
		t.Setenv("EVO_LANG", "ru")
		i18n.SetLang(i18n.RU)
		for _, cliArgs := range [][]string{
			{"stack", "apply", job.ID},
			{"stack", "apply", job.ID, "--yes"},
		} {
			code, stdout, stderr := runCLI(t, "", cliArgs...)
			combined := stdout + "\n" + stderr
			if code != clerrors.ExitAuth {
				t.Fatalf("RU CLI %v exit=%d, want %d (CONFIG_INVALID, not 3/CONFIRMATION_REQUIRED or 5/API_ERROR)\n%s", cliArgs, code, clerrors.ExitAuth, combined)
			}
			if !strings.Contains(combined, "ssh-dss (DSA)") || !strings.Contains(combined, "строка 2") {
				t.Errorf("RU CLI %v missing ssh-dss (DSA) / строка 2:\n%s", cliArgs, combined)
			}
			if strings.Contains(combined, clerrors.CodeConfirmationRequired) || strings.Contains(combined, sentinelComment) {
				t.Errorf("RU CLI %v unexpected confirmation or sentinel leak:\n%s", cliArgs, combined)
			}
		}

		// CLI EN human & --json (no --yes and with --yes).
		t.Setenv("EVO_LANG", "en")
		i18n.SetLang(i18n.EN)
		for _, cliArgs := range [][]string{
			{"stack", "apply", job.ID},
			{"--json", "stack", "apply", job.ID},
			{"--json", "stack", "apply", job.ID, "--yes"},
		} {
			code, stdout, stderr := runCLI(t, "", cliArgs...)
			combined := stdout + "\n" + stderr
			if code != clerrors.ExitAuth {
				t.Fatalf("EN CLI %v exit=%d, want %d (CONFIG_INVALID)\n%s", cliArgs, code, clerrors.ExitAuth, combined)
			}
			if !strings.Contains(combined, "ssh-dss (DSA)") || !strings.Contains(combined, "line 2") {
				t.Errorf("EN CLI %v missing ssh-dss (DSA) / line 2:\n%s", cliArgs, combined)
			}
			if strings.Contains(combined, clerrors.CodeConfirmationRequired) || strings.Contains(combined, sentinelComment) {
				t.Errorf("EN CLI %v unexpected confirmation or sentinel leak:\n%s", cliArgs, combined)
			}
		}

		// stdio MCP and HTTP MCP (confirmed=false and confirmed=true).
		for _, surface := range []struct {
			name string
			call func(*testing.T, *mcp.Server, string, map[string]any) (map[string]any, string, bool)
		}{
			{"stdio MCP", callStdioMCPTool},
			{"HTTP MCP", callHTTPMCPTool},
		} {
			for _, confirmed := range []bool{false, true} {
				args := map[string]any{"job_id": job.ID}
				if confirmed {
					args["confirmed"] = true
				}
				m, raw, isErr := surface.call(t, newMCPServer(nil), "stack_apply", args)
				if !isErr || m["reason"] != clerrors.CodeConfigInvalid {
					t.Fatalf("%s stack_apply(confirmed=%v) isErr=%v reason=%v status=%v, want CONFIG_INVALID (%s)",
						surface.name, confirmed, isErr, m["reason"], m["status"], raw)
				}
				if m["status"] == "confirmation_required" {
					t.Fatalf("%s stack_apply(confirmed=%v) asked for confirmation despite DSA key: %s", surface.name, confirmed, raw)
				}
				if msg, _ := m["error"].(string); !strings.Contains(msg, "ssh-dss (DSA)") || !strings.Contains(msg, "line 2") {
					t.Errorf("%s stack_apply(confirmed=%v) error=%q missing ssh-dss (DSA) / line 2", surface.name, confirmed, msg)
				}
				if strings.Contains(raw, sentinelComment) {
					t.Errorf("%s stack_apply(confirmed=%v) leaked sentinel comment: %s", surface.name, confirmed, raw)
				}
			}
		}

		if calls := rec.snapshot(); len(calls) != 0 {
			t.Errorf("stack_apply with DSA made HTTP calls %v, want 0", calls)
		}
		reloaded, err := stack.LoadJob(job.ID)
		if err != nil || reloaded.Status != "planned" {
			t.Errorf("job mutated after refused apply: %+v (%v), want status=planned", reloaded, err)
		}
	})

	t.Run("positive_control_no_pty_ed25519_stack_plan_and_apply_priced_all_surfaces", func(t *testing.T) {
		w, fake := withJSONWorld(t)
		prevLang := i18n.Lang()
		t.Setenv("EVO_LANG", "en")
		i18n.SetLang(i18n.EN)
		t.Cleanup(func() { i18n.SetLang(prevLang) })

		writeUserKeys(t, w.dir, "# valid modern key\nno-pty "+edKey+"\n")

		manifestObj := map[string]any{
			"name": "ed-stack",
			"vm": map[string]any{
				"name":  "stack-vm-ed",
				"image": "Ubuntu 22.04",
				"zone":  pvZone,
			},
		}
		manifestRaw, err := json.Marshal(manifestObj)
		if err != nil {
			t.Fatal(err)
		}
		manifestPath := filepath.Join(w.dir, "stack.json")
		if err := os.WriteFile(manifestPath, manifestRaw, 0o600); err != nil {
			t.Fatal(err)
		}

		checkPricedPlan := func(label string, m map[string]any, raw string) string {
			t.Helper()
			if m["status"] != "planned" {
				t.Fatalf("%s status=%v, want planned (%s)", label, m["status"], raw)
			}
			jobID, _ := m["job_id"].(string)
			if jobID == "" {
				t.Fatalf("%s missing job_id: %s", label, raw)
			}
			cost, _ := m["cost"].(map[string]any)
			total, _ := cost["total_monthly_rub"].(float64)
			if total <= 0 {
				t.Fatalf("%s total_monthly_rub=%v, want > 0 (%s)", label, total, raw)
			}
			if strings.Contains(raw, "the flavor size is unknown") || strings.Contains(raw, "размер flavor неизвестен") {
				t.Errorf("%s unexpected unknown-flavor note with valid no-pty ed25519: %s", label, raw)
			}
			byComp, _ := cost["by_component"].([]any)
			foundVM := false
			for _, item := range byComp {
				row, _ := item.(map[string]any)
				if row["component"] == "vm" && row["resource"] == "vm" && row["class"] == "priced" {
					foundVM = true
				}
			}
			if !foundVM {
				t.Errorf("%s missing priced vm component in cost.by_component: %s", label, raw)
			}
			return jobID
		}

		// 1. CLI --json stack plan + unconfirmed stack apply.
		code, out, errOut := runCLI(t, "", "--json", "stack", "plan", "--manifest", manifestPath)
		if code != 0 {
			t.Fatalf("CLI --json stack plan exit=%d, want 0\nstdout=%s\nstderr=%s", code, out, errOut)
		}
		var cliPlan map[string]any
		if err := json.Unmarshal([]byte(out), &cliPlan); err != nil {
			t.Fatalf("unmarshal CLI stack plan: %v\n%s", err, out)
		}
		cliJobID := checkPricedPlan("CLI --json", cliPlan, out)

		code, applyOut, applyErr := runCLI(t, "", "--json", "stack", "apply", cliJobID)
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("CLI --json stack apply exit=%d, want %d (confirmation_required)\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, applyOut, applyErr)
		}

		// 2. stdio MCP stack_plan (full VM pricing) + unconfirmed stack_apply.
		m, raw, isErr := callStdioMCPTool(t, newWorldMCPServer(), "stack_plan", map[string]any{"manifest": manifestObj})
		if isErr {
			t.Fatalf("stdio MCP stack_plan failed: %s", raw)
		}
		stdioJobID := checkPricedPlan("stdio MCP", m, raw)
		am, araw, aisErr := callStdioMCPTool(t, newWorldMCPServer(), "stack_apply", map[string]any{"job_id": stdioJobID})
		if !aisErr || am["status"] != "confirmation_required" {
			t.Fatalf("stdio MCP stack_apply isErr=%v status=%v, want confirmation_required (%s)", aisErr, am["status"], araw)
		}

		// 3. HTTP MCP stack_plan succeeds (no false DSA refusal) and unconfirmed
		//    stack_apply reaches confirmation_required (VM pricing over HTTP MCP
		//    without an explicit owner public_key is governed by H17).
		hm, hraw, hisErr := callHTTPMCPTool(t, newWorldMCPServer(), "stack_plan", map[string]any{"manifest": manifestObj})
		if hisErr || hm["status"] != "planned" {
			t.Fatalf("HTTP MCP stack_plan isErr=%v status=%v, want planned (%s)", hisErr, hm["status"], hraw)
		}
		httpJobID, _ := hm["job_id"].(string)
		if httpJobID == "" {
			t.Fatalf("HTTP MCP stack_plan missing job_id: %s", hraw)
		}
		ham, haraw, haisErr := callHTTPMCPTool(t, newWorldMCPServer(), "stack_apply", map[string]any{"job_id": httpJobID})
		if !haisErr || ham["status"] != "confirmation_required" {
			t.Fatalf("HTTP MCP stack_apply isErr=%v status=%v, want confirmation_required (%s)", haisErr, ham["status"], haraw)
		}

		if writes := fake.takeWrites(); len(writes) != 0 {
			t.Errorf("positive control made cloud writes: %v", writes)
		}
	})
}

type localKeyCloud struct{ provision.CloudAPI }

func (c localKeyCloud) GetImage(ctx context.Context, id string) (*provision.ImageDetail, error) {
	image, err := c.CloudAPI.GetImage(ctx, id)
	if err == nil {
		image.Public = true
	}
	return image, err
}

func TestProvision_LocalDSAKeyRefusedBeforeWrites(t *testing.T) {
	for _, surface := range []string{"cli", "stdio", "allow_project"} {
		t.Run(surface, func(t *testing.T) {
			w, fake := withJSONWorld(t)
			if _, _, err := loadOrGenerateSSHKey(w.dir); err != nil {
				t.Fatal(err)
			}
			pub := images.SSHKeyAlgoDSA + " " + real1024DSAPubBlobB64 + " local-fixture-comment\n"
			if err := os.WriteFile(filepath.Join(config.DataDir(w.dir), "id_ed25519.pub"), []byte(pub), 0o600); err != nil {
				t.Fatal(err)
			}
			var response string
			if surface == "cli" {
				code, out, errOut := runCLI(t, "", "vm", "create", "local-key", "--yes", "--json")
				response = out + errOut
				if code != clerrors.ExitAuth {
					t.Errorf("exit %d, want %d", code, clerrors.ExitAuth)
				}
			} else {
				s := mcp.New(func(opts map[string]any) (*engine.Engine, error) {
					e, err := toolEngine(opts)
					if err == nil {
						e.Cloud = localKeyCloud{e.Cloud}
					}
					return e, err
				}, "test")
				declareStateDir(s)
				if surface == "allow_project" {
					s.SetProjectPolicy(projectscope.New([]string{pvProject}))
				}
				args := map[string]any{"name": "local-key"}
				args["preview_id"] = stdioDetails(t, s, "provision", args)["preview_id"]
				args["confirmed"] = true
				answer, raw, failed := callStdioMCPTool(t, s, "provision", args)
				response = raw
				if !failed || answer["reason"] != clerrors.CodeConfigInvalid {
					t.Errorf("MCP error %t, reason %v", failed, answer["reason"])
				}
			}
			if !strings.Contains(response, clerrors.CodeConfigInvalid) || !strings.Contains(response, "ssh-dss") || strings.Contains(response, "local-fixture-comment") {
				t.Error("expected a safe SSH key diagnostic")
			}
			if writes := fake.takeWrites(); len(writes) != 0 {
				t.Errorf("cloud writes %d, want zero", len(writes))
			}
		})
	}
}

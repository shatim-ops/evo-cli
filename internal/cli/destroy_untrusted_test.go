// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/sgrules"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type cliDestroyUntrustedCloud struct {
	provision.CloudAPI
	vm          *provision.VM
	fips        []*provision.FloatingIP
	fipsErr     error
	sgID        string
	sgName      string
	rules       []*provision.SGRule
	delVMErr    error
	vmDel       int
	fipDel      int
	ruleDel     int
	releasedFIP string
}

func (*cliDestroyUntrustedCloud) SetToken(string) {}

func (c *cliDestroyUntrustedCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	if c.vm == nil {
		return nil, nil
	}
	return []*provision.VM{c.vm}, nil
}

func (*cliDestroyUntrustedCloud) ListInterfaces(context.Context, string) ([]*provision.Interface, error) {
	return nil, nil
}

func (c *cliDestroyUntrustedCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return c.fips, c.fipsErr
}

func (c *cliDestroyUntrustedCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	if c.sgID == "" {
		return nil, nil
	}
	return []*provision.SecurityGroup{{ID: c.sgID, Name: c.sgName}}, nil
}

func (c *cliDestroyUntrustedCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	return c.rules, nil
}

func (c *cliDestroyUntrustedCloud) DeleteVMInProject(context.Context, string, string) error {
	c.vmDel++
	return c.delVMErr
}

func (c *cliDestroyUntrustedCloud) GetVM(context.Context, string) (*provision.VM, error) {
	return nil, clerrors.New(clerrors.CodeVMNotFound, "gone", "")
}

func (c *cliDestroyUntrustedCloud) DeleteFloatingIP(_ context.Context, id, _ string) error {
	c.fipDel++
	c.releasedFIP = id
	return nil
}

func (c *cliDestroyUntrustedCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if id == c.releasedFIP {
		return nil, clerrors.New(clerrors.CodeNotFound, "gone", "")
	}
	return &provision.FloatingIP{ID: id}, nil
}

func (c *cliDestroyUntrustedCloud) DeleteSecurityGroupRule(context.Context, string, string) error {
	c.ruleDel++
	return nil
}

func untrustedList(v any) []string {
	raw, _ := v.([]any)
	out := make([]string, 0, len(raw))
	for _, e := range raw {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func decodeObject(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("invalid JSON %q: %v", raw, err)
	}
	return m
}

func parseDryRunPreviewDetails(t *testing.T, raw string) map[string]any {
	t.Helper()
	env := decodeObject(t, raw)
	if env["status"] != "dry_run" {
		t.Fatalf("expected dry_run envelope, got %s", raw)
	}
	preview, ok := env["preview"].(map[string]any)
	if !ok {
		t.Fatalf("dry_run envelope missing preview: %s", raw)
	}
	details, ok := preview["details"].(map[string]any)
	if !ok {
		t.Fatalf("dry_run envelope missing preview.details: %s", raw)
	}
	return details
}

// TestDestroyUntrusted_CLIMCPAndHumanParity verifies all three targeted destroy
// untrusted-marking scenarios across MCP stdio, CLI --json, human preview before
// confirmation, and human post-consent CLI output in both EN and RU.
func TestDestroyUntrusted_CLIMCPAndHumanParity(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	const (
		vmID  = "0000a1a1-0000-4000-8000-000000000042"
		fipID = "fip-1"
	)

	installCloud := func(t *testing.T, cloud *cliDestroyUntrustedCloud) parityWorld {
		t.Helper()
		w := withParityWorld(t)
		base := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := base(o)
			if err != nil {
				return nil, err
			}
			e.Cloud = cloud
			e.Timings = engine.Timings{
				FIPRetryInterval:    time.Millisecond,
				DestroyPollInterval: time.Millisecond,
				DestroyPollTimeout:  time.Second,
			}
			return e, nil
		}
		t.Cleanup(func() { toolEngine = base })
		return w
	}

	for _, tc := range []struct {
		lang            string
		wantKept        string
		wantUnavailable string
		wantAlready     string
		wantReleased    string
	}{
		{
			lang:            i18n.EN,
			wantKept:        "will be kept:",
			wantUnavailable: "could not check who made it",
			wantAlready:     "already deleted",
			wantReleased:    "released floating IP",
		},
		{
			lang:            i18n.RU,
			wantKept:        "будет сохранён:",
			wantUnavailable: "не удалось проверить, кто его создал",
			wantAlready:     "уже удалена",
			wantReleased:    "освобождён floating IP",
		},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			t.Setenv("EVO_LANG", tc.lang)
			i18n.SetLang(tc.lang)

			// 1. Preview with successful floating IP read: floating_ip and
			// port_rules are marked in _untrusted in both MCP and CLI JSON,
			// visible before the confirmation prompt in human CLI, with 0 writes.
			t.Run("preview_read_ok", func(t *testing.T) {
				cloud := &cliDestroyUntrustedCloud{
					vm:     &provision.VM{ID: vmID, Name: "web", FloatingIP: "203.0.113.8"},
					fips:   []*provision.FloatingIP{{ID: "fip-user", Name: "user-reserved", IPAddress: "203.0.113.8"}},
					sgID:   "sg-1",
					sgName: "app-sg",
					rules: []*provision.SGRule{
						{
							ID:          "rule-web",
							Direction:   "ingress",
							IPProtocol:  "tcp",
							PortRange:   "80:80",
							Description: sgrules.RuleLabel("80", vmID),
							State:       "created",
						},
					},
				}
				installCloud(t, cloud)

				// MCP preview (respects tc.lang)
				i18n.SetLang(tc.lang)
				srv := mcp.New(toolEngine, "fixture")
				declareStateDir(srv)
				ans, _ := roDecode(t, stdioRaw(t, srv, "destroy", map[string]any{"vm_id": vmID}))
				mcpPreview := decodeObject(t, ans.text)

				// CLI --dry-run --json preview (--json always emits English machine prose)
				code, out, errOut := runCLI(t, "", "vm", "delete", vmID, "--dry-run", "--json")
				if code != 0 {
					t.Fatalf("cli dry-run json exit=%d out=%s err=%s", code, out, errOut)
				}
				cliPreview := parseDryRunPreviewDetails(t, out)

				if cloud.vmDel != 0 || cloud.fipDel != 0 || cloud.ruleDel != 0 {
					t.Fatalf("preview performed writes: vm=%d fip=%d rule=%d", cloud.vmDel, cloud.fipDel, cloud.ruleDel)
				}

				for _, check := range []struct {
					surface  string
					resp     map[string]any
					wantKept string
				}{
					{"mcp", mcpPreview, tc.wantKept},
					{"cli_json", cliPreview, "will be kept:"},
				} {
					resp := check.resp
					if resp["status"] != "confirmation_required" {
						t.Errorf("%s: status = %v, want confirmation_required", check.surface, resp["status"])
					}
					u := untrustedList(resp["_untrusted"])
					for _, want := range []string{"target", "floating_ip", "port_rules"} {
						if !slices.Contains(u, want) {
							t.Errorf("%s: _untrusted %v lacks %q", check.surface, u, want)
						}
					}
					for _, evoField := range []string{"status", "message"} {
						if slices.Contains(u, evoField) {
							t.Errorf("%s: _untrusted %v must not mark evo field %q", check.surface, u, evoField)
						}
					}
					fipText, _ := resp["floating_ip"].(string)
					if !strings.Contains(fipText, check.wantKept) || !strings.Contains(fipText, "203.0.113.8") {
						t.Errorf("%s: floating_ip = %q, want %q", check.surface, fipText, check.wantKept)
					}
					rulesRaw, _ := json.Marshal(resp["port_rules"])
					if !strings.Contains(string(rulesRaw), "rule-web") || !strings.Contains(string(rulesRaw), "sg-1") {
						t.Errorf("%s: port_rules = %s", check.surface, rulesRaw)
					}
					if msg, _ := resp["message"].(string); strings.Contains(msg, "203.0.113.8") || strings.Contains(msg, "rule-web") || strings.Contains(msg, "sg-1") {
						t.Errorf("%s: unmarked message leaked cloud values: %q", check.surface, msg)
					}
				}

				// Human CLI preview before confirmation prompt (in tc.lang)
				i18n.SetLang(tc.lang)
				var outBuf, errBuf bytes.Buffer
				ok, err := confirm.Ask(t.Context(), toolPreview("destroy", mcpPreview), confirm.Options{
					Out:   &outBuf,
					Err:   &errBuf,
					In:    strings.NewReader("n\n"),
					IsTTY: func() bool { return true },
				})
				if ok || !errors.Is(err, confirm.ErrConfirmationRequired) {
					t.Fatalf("expected declined prompt, got ok=%v err=%v", ok, err)
				}
				promptOut := errBuf.String()
				promptIdx := strings.LastIndex(promptOut, strings.TrimSpace(confirm.Prompt()))
				if promptIdx < 0 {
					t.Fatalf("missing confirmation prompt in %q", promptOut)
				}
				beforePrompt := promptOut[:promptIdx]
				for _, want := range []string{"203.0.113.8", "rule-web", "sg-1"} {
					if !strings.Contains(beforePrompt, want) {
						t.Errorf("human preview before prompt missing %q:\n%s", want, beforePrompt)
					}
				}
			})

			// 2. Preview when floating IP list is unavailable: API error text is
			// in marked floating_ip in MCP and CLI JSON, visible before the
			// confirmation prompt in human CLI, with 0 writes.
			t.Run("preview_fip_list_unavailable", func(t *testing.T) {
				cloud := &cliDestroyUntrustedCloud{
					vm:      &provision.VM{ID: vmID, Name: "web", FloatingIP: "203.0.113.8"},
					fipsErr: clerrors.New(clerrors.CodeAPIError, "address list unavailable", ""),
				}
				installCloud(t, cloud)

				i18n.SetLang(tc.lang)
				srv := mcp.New(toolEngine, "fixture")
				declareStateDir(srv)
				ans, _ := roDecode(t, stdioRaw(t, srv, "destroy", map[string]any{"vm_id": vmID}))
				mcpPreview := decodeObject(t, ans.text)

				code, out, errOut := runCLI(t, "", "vm", "delete", vmID, "--dry-run", "--json")
				if code != 0 {
					t.Fatalf("cli dry-run json exit=%d out=%s err=%s", code, out, errOut)
				}
				cliPreview := parseDryRunPreviewDetails(t, out)

				if cloud.vmDel != 0 || cloud.fipDel != 0 || cloud.ruleDel != 0 {
					t.Fatalf("preview performed writes: vm=%d fip=%d rule=%d", cloud.vmDel, cloud.fipDel, cloud.ruleDel)
				}

				for _, check := range []struct {
					surface         string
					resp            map[string]any
					wantUnavailable string
				}{
					{"mcp", mcpPreview, tc.wantUnavailable},
					{"cli_json", cliPreview, "could not check who made it"},
				} {
					resp := check.resp
					if resp["status"] != "confirmation_required" {
						t.Errorf("%s: status = %v, want confirmation_required", check.surface, resp["status"])
					}
					u := untrustedList(resp["_untrusted"])
					for _, want := range []string{"target", "floating_ip"} {
						if !slices.Contains(u, want) {
							t.Errorf("%s: _untrusted %v lacks %q", check.surface, u, want)
						}
					}
					for _, evoField := range []string{"status", "message"} {
						if slices.Contains(u, evoField) {
							t.Errorf("%s: _untrusted %v must not mark evo field %q", check.surface, u, evoField)
						}
					}
					fipText, _ := resp["floating_ip"].(string)
					if !strings.Contains(fipText, check.wantUnavailable) || !strings.Contains(fipText, "address list unavailable") || !strings.Contains(fipText, "203.0.113.8") {
						t.Errorf("%s: floating_ip = %q, want %q", check.surface, fipText, check.wantUnavailable)
					}
					if msg, _ := resp["message"].(string); strings.Contains(msg, "address list unavailable") || strings.Contains(msg, "203.0.113.8") {
						t.Errorf("%s: unmarked message leaked API error: %q", check.surface, msg)
					}
				}

				i18n.SetLang(tc.lang)
				var outBuf, errBuf bytes.Buffer
				ok, err := confirm.Ask(t.Context(), toolPreview("destroy", mcpPreview), confirm.Options{
					Out:   &outBuf,
					Err:   &errBuf,
					In:    strings.NewReader("n\n"),
					IsTTY: func() bool { return true },
				})
				if ok || !errors.Is(err, confirm.ErrConfirmationRequired) {
					t.Fatalf("expected declined prompt, got ok=%v err=%v", ok, err)
				}
				promptOut := errBuf.String()
				promptIdx := strings.LastIndex(promptOut, strings.TrimSpace(confirm.Prompt()))
				if promptIdx < 0 {
					t.Fatalf("missing confirmation prompt in %q", promptOut)
				}
				beforePrompt := promptOut[:promptIdx]
				for _, want := range []string{"203.0.113.8", "address list unavailable"} {
					if !strings.Contains(beforePrompt, want) {
						t.Errorf("human preview before prompt missing %q:\n%s", want, beforePrompt)
					}
				}
			})

			// 3. After 404 on DELETE (status=already_deleted): verified over MCP,
			// CLI --json, and human CLI output; cleanup releases the floating IP
			// and retires local state while keeping cloud IP in marked
			// released_floating_ip and out of unmarked message.
			t.Run("already_deleted_after_404", func(t *testing.T) {
				setupRecord := func(t *testing.T, dir string) {
					t.Helper()
					sf := &state.File{Version: 1}
					sf.UpsertDeployment(state.DeploymentRecord{
						ID:           vmID,
						VMID:         vmID,
						VMName:       "web",
						VMIP:         "203.0.113.5",
						FloatingIPID: fipID,
						ProjectID:    pvProject,
						Status:       "running",
					})
					if err := state.Write(state.DefaultPath(dir), sf); err != nil {
						t.Fatal(err)
					}
				}

				assertJSONResult := func(t *testing.T, surface string, m map[string]any, cloud *cliDestroyUntrustedCloud, dir, wantAlready, wantReleased string) {
					t.Helper()
					if m["status"] != "already_deleted" || m["deleted_vm"] != vmID || m["released_floating_ip"] != "203.0.113.5" {
						t.Fatalf("%s: unexpected result %v", surface, m)
					}
					u := untrustedList(m["_untrusted"])
					for _, want := range []string{"deleted_vm", "name", "released_floating_ip"} {
						if !slices.Contains(u, want) {
							t.Errorf("%s: _untrusted %v lacks %q", surface, u, want)
						}
					}
					for _, evoField := range []string{"status", "message"} {
						if slices.Contains(u, evoField) {
							t.Errorf("%s: _untrusted %v must not mark evo field %q", surface, u, evoField)
						}
					}
					msg, _ := m["message"].(string)
					if !strings.Contains(msg, wantAlready) || !strings.Contains(msg, wantReleased) {
						t.Errorf("%s: message %q lacks %q / %q", surface, msg, wantAlready, wantReleased)
					}
					if strings.Contains(msg, "203.0.113.5") {
						t.Errorf("%s: unmarked message %q leaked cloud IP", surface, msg)
					}
					if cloud.releasedFIP != fipID || cloud.fipDel != 1 {
						t.Errorf("%s: FIP cleanup released=%q count=%d", surface, cloud.releasedFIP, cloud.fipDel)
					}
					sf, err := state.Read(state.DefaultPath(dir))
					if err != nil {
						t.Fatal(err)
					}
					if a := sf.ActiveDeployment(); a != nil {
						t.Errorf("%s: deployment record not retired: %+v", surface, a)
					}
				}

				// MCP
				i18n.SetLang(tc.lang)
				cloudMCP := &cliDestroyUntrustedCloud{
					vm:       &provision.VM{ID: vmID, Name: "web"},
					delVMErr: clerrors.New(clerrors.CodeVMNotFound, "resource not found", ""),
				}
				wMCP := installCloud(t, cloudMCP)
				setupRecord(t, wMCP.dir)
				srv := mcp.New(toolEngine, "fixture")
				declareStateDir(srv)
				ans, _ := roDecode(t, stdioRaw(t, srv, "destroy", map[string]any{"vm_id": vmID, "confirmed": true}))
				if ans.isErr {
					t.Fatalf("mcp already_deleted error: %s", ans.text)
				}
				assertJSONResult(t, "mcp", decodeObject(t, ans.text), cloudMCP, wMCP.dir, tc.wantAlready, tc.wantReleased)

				// CLI --json (--json always emits English machine prose)
				cloudJSON := &cliDestroyUntrustedCloud{
					vm:       &provision.VM{ID: vmID, Name: "web"},
					delVMErr: clerrors.New(clerrors.CodeVMNotFound, "resource not found", ""),
				}
				wJSON := installCloud(t, cloudJSON)
				setupRecord(t, wJSON.dir)
				code, out, errOut := runCLI(t, "", "vm", "delete", vmID, "--yes", "--json")
				if code != 0 {
					t.Fatalf("cli json exit=%d out=%s err=%s", code, out, errOut)
				}
				assertJSONResult(t, "cli_json", decodeObject(t, out), cloudJSON, wJSON.dir, "already deleted", "released floating IP")

				// CLI human (respects EVO_LANG)
				cloudHuman := &cliDestroyUntrustedCloud{
					vm:       &provision.VM{ID: vmID, Name: "web"},
					delVMErr: clerrors.New(clerrors.CodeVMNotFound, "resource not found", ""),
				}
				wHuman := installCloud(t, cloudHuman)
				setupRecord(t, wHuman.dir)
				code, out, errOut = runCLI(t, "", "vm", "delete", vmID, "--yes")
				if code != 0 {
					t.Fatalf("cli human exit=%d out=%s err=%s", code, out, errOut)
				}
				for _, want := range []string{tc.wantAlready, tc.wantReleased, "203.0.113.5"} {
					if !strings.Contains(out, want) {
						t.Errorf("cli human output missing %q:\n%s", want, out)
					}
				}
				if cloudHuman.releasedFIP != fipID || cloudHuman.fipDel != 1 {
					t.Errorf("cli human FIP cleanup released=%q count=%d", cloudHuman.releasedFIP, cloudHuman.fipDel)
				}
			})
		})
	}
}

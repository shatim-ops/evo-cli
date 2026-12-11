// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type twoVMsGetErrCloud struct {
	targetCloud
	listedVM   *provision.VM
	getErr     error
	deleteCall int
}

func (c *twoVMsGetErrCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	if c.listedVM == nil {
		return nil, nil
	}
	return []*provision.VM{c.listedVM}, nil
}

func (c *twoVMsGetErrCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	if c.listedVM != nil && id == c.listedVM.ID {
		return c.listedVM, nil
	}
	return nil, c.getErr
}

func (c *twoVMsGetErrCloud) DeleteVMInProject(context.Context, string, string) error {
	c.deleteCall++
	return nil
}

// Targeted destroy when the recorded target VM is missing from ListVMsInProject
// and GetVM fails with a non-404 error must preserve the target VM ID and the
// caller's release_ip choice in the retry hint (never suggesting bare `evo destroy`,
// which targets the directory's current deployment with different FIP semantics).
func TestDestroyTargeted_GetVMErrorPreservesTargetAndReleaseIP(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		dirVMID    = "0000a1a1-0000-4000-8000-000000000001"
		targetVMID = "0000a1a1-0000-4000-8000-000000000002"
	)

	for _, lang := range []string{i18n.RU, i18n.EN} {
		for _, releaseIP := range []bool{false, true} {
			var mcpHint, cliJSONHint string
			for _, surface := range []string{"CLI", "CLI_JSON", "MCP"} {
				name := fmt.Sprintf("%s_%s_releaseIP_%t", lang, surface, releaseIP)
				t.Run(name, func(t *testing.T) {
					if surface == "CLI_JSON" {
						i18n.SetLang(i18n.EN)
					} else {
						i18n.SetLang(lang)
					}
					dir := t.TempDir()
					sf := &state.File{Version: 1}
					// Two different VMs recorded in the same project:
					// dirVMID is the directory's active deployment; targetVMID is the targeted VM.
					sf.UpsertDeployment(state.DeploymentRecord{
						ID:           "dep-dir",
						ProjectID:    "proj-1",
						VMID:         dirVMID,
						VMName:       "dir-vm",
						VMIP:         "203.0.113.10",
						FloatingIPID: "fip-dir",
						Status:       "running",
					})
					sf.UpsertDeployment(state.DeploymentRecord{
						ID:           "dep-target",
						ProjectID:    "proj-1",
						VMID:         targetVMID,
						VMName:       "target-vm",
						VMIP:         "203.0.113.20",
						FloatingIPID: "fip-target",
						Status:       "running",
					})
					if err := state.Write(state.DefaultPath(dir), sf); err != nil {
						t.Fatal(err)
					}

					cloud := &twoVMsGetErrCloud{
						listedVM: &provision.VM{ID: dirVMID, Name: "dir-vm", Status: "running"},
						getErr:   clerrors.New(clerrors.CodeAPIError, "compute API 500: temporary outage", ""),
					}
					r := New(func(map[string]any) (*engine.Engine, error) {
						var buf bytes.Buffer
						return &engine.Engine{
							Config:   config.Config{ProjectID: "proj-1", KeyID: "k", Secret: "s"},
							Auth:     staticToken{},
							Cloud:    cloud,
							Printer:  output.NewWithWriter(&buf, output.ModeText, false),
							StateDir: dir,
							Timings:  engine.Timings{FIPRetryInterval: time.Millisecond, DestroyPollInterval: time.Millisecond, DestroyPollTimeout: time.Second},
						}, nil
					})
					r.SetStateDir(dir)

					ctx := context.Background()
					switch surface {
					case "CLI":
						ctx = WithCaller(ctx, &Caller{})
					case "CLI_JSON":
						ctx = WithCaller(ctx, &Caller{JSON: true})
					}
					text, isErr := r.handlers["destroy"](ctx, map[string]any{
						"vm_id":      targetVMID,
						"release_ip": releaseIP,
						"confirmed":  true,
					})
					if !isErr {
						t.Fatalf("expected error, got %s", text)
					}
					m := decode(t, text)
					if m["reason"] != clerrors.CodeAPIError {
						t.Errorf("reason = %v, want %s (%s)", m["reason"], clerrors.CodeAPIError, text)
					}
					errMsg, _ := m["error"].(string)
					hint, _ := m["hint"].(string)
					combined := errMsg + "\n" + hint

					if strings.Contains(combined, "evo destroy") {
						t.Errorf("must not suggest untargeted evo destroy: %s", text)
					}
					if strings.Contains(combined, dirVMID) {
						t.Errorf("must not reference directory VM %s: %s", dirVMID, text)
					}
					if !strings.Contains(hint, targetVMID) {
						t.Errorf("hint must keep target VM ID %s: %q", targetVMID, hint)
					}
					switch surface {
					case "CLI":
						wantFlag := fmt.Sprintf("evo vm delete %s --release-ip=%t", shellQuoteMCP(targetVMID), releaseIP)
						if !strings.Contains(hint, wantFlag) {
							t.Errorf("CLI hint = %q, want %q", hint, wantFlag)
						}
					case "CLI_JSON":
						cliJSONHint = hint
						wantTarget := fmt.Sprintf("vm_id=%q, release_ip=%t", targetVMID, releaseIP)
						if !strings.Contains(hint, wantTarget) || !strings.Contains(hint, "Get the person's approval before confirming it.") {
							t.Errorf("CLI --json hint = %q, want %q and approval caveat", hint, wantTarget)
						}
						if strings.Contains(hint, "evo ") {
							t.Errorf("CLI --json hint must not emit human CLI command: %q", hint)
						}
					case "MCP":
						if lang == i18n.EN {
							mcpHint = hint
						}
						wantTarget := fmt.Sprintf("vm_id=%q, release_ip=%t", targetVMID, releaseIP)
						if !strings.Contains(hint, wantTarget) {
							t.Errorf("MCP hint = %q, want %q", hint, wantTarget)
						}
						if strings.Contains(hint, "evo ") {
							t.Errorf("MCP hint must not emit CLI command: %q", hint)
						}
					}
					if cloud.deleteCall != 0 {
						t.Errorf("delete called %d times on GetVM error, want 0", cloud.deleteCall)
					}
					after, err := state.Read(state.DefaultPath(dir))
					if err != nil {
						t.Fatal(err)
					}
					if len(after.Deployments) != 2 {
						t.Errorf("expected both local deployment records kept, got %d", len(after.Deployments))
					}
				})
			}
			if lang == i18n.EN && cliJSONHint != mcpHint {
				t.Errorf("release_ip=%t: CLI --json hint %q != MCP hint %q", releaseIP, cliJSONHint, mcpHint)
			}
		}
	}
}

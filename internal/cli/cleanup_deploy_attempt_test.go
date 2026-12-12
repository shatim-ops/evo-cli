// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type deployAttemptCleanupCloud struct {
	provision.CloudAPI
	fip *provision.FloatingIP
}

func (c deployAttemptCleanupCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return nil, nil
}
func (c deployAttemptCleanupCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	if c.fip == nil {
		return nil, nil
	}
	return []*provision.FloatingIP{c.fip}, nil
}
func (c deployAttemptCleanupCloud) GetFloatingIP(context.Context, string) (*provision.FloatingIP, error) {
	return c.fip, nil
}

// cleanup resolve on a deploy_attempt receipt with a held free floating IP
// emits the held-FIP warning in both text and JSON modes, documents the
// behavior in --help, and persists the closure, held AddressID and evidence.
func TestCleanupResolve_DeployAttempt_TextAndJSONHeldFIPParity(t *testing.T) {
	const fipID = "00000000-0000-4000-8000-00000000c111"

	// 1. Help text documents deploy_attempt held floating IP behavior.
	code, helpOut, helpErr := runCLI(t, "", "cleanup", "resolve", "--help")
	if code != 0 {
		t.Fatalf("cleanup resolve --help exit %d: %s", code, helpErr)
	}
	for _, want := range []string{"deploy_attempt", "attaching", "NAT", "evo vpc fip-release"} {
		if !strings.Contains(helpOut, want) {
			t.Errorf("cleanup resolve --help missing %q:\n%s", want, helpOut)
		}
	}

	for _, mode := range []string{"text", "json"} {
		t.Run(mode, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			prev := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prev(o)
				if err == nil {
					e.Cloud = deployAttemptCleanupCloud{
						CloudAPI: e.Cloud,
						fip:      &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.91", State: "available"},
					}
				}
				return e, err
			}
			t.Cleanup(func() { toolEngine = prev })

			eng, err := toolEngine(map[string]any{})
			if err != nil {
				t.Fatal(err)
			}
			sf := &state.File{Version: state.CurrentVersion}
			sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
				ProjectID:    eng.Config.ProjectID,
				VMName:       "evo-web",
				Description:  "evo-vm-cli-held",
				FloatingIPID: fipID,
				FloatingIP:   "203.0.113.91",
				StartedAt:    time.Now().Add(-time.Minute),
			}, eng.Maker())
			if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
				t.Fatal(err)
			}

			receipts, err := eng.PendingFloatingIPReceipts("evo-vm-cli-held")
			if err != nil || len(receipts) != 1 {
				t.Fatalf("PendingFloatingIPReceipts = (%+v, %v)", receipts, err)
			}
			args := []string{
				"cleanup", "resolve", receipts[0].ReceiptID,
				"--deployment-id", "evo-vm-cli-held",
				"--outcome", "not_created",
				"--evidence", "OPS-7712",
				"--yes",
			}
			if mode == "json" {
				args = append([]string{"--json"}, args...)
			}
			code, stdout, stderr := runCLI(t, "", args...)
			if code != 0 {
				t.Fatalf("%s cleanup resolve exit %d: out=%s err=%s", mode, code, stdout, stderr)
			}
			if mode == "text" {
				combined := stdout + "\n" + stderr
				for _, want := range []string{fipID, "evo vpc fip-release", "not released automatically"} {
					if !strings.Contains(combined, want) {
						t.Errorf("text output missing %q:\nstdout=%s\nstderr=%s", want, stdout, stderr)
					}
				}
			} else {
				var m map[string]any
				if err := json.Unmarshal([]byte(stdout), &m); err != nil {
					t.Fatalf("invalid JSON %q: %v", stdout, err)
				}
				if m["status"] != "reconciled" || m["kind"] != "deploy_attempt" || m["held_floating_ip_id"] != fipID || m["floating_ip_released"] != false {
					t.Fatalf("JSON fields mismatch: %s", stdout)
				}
				warn, _ := m["warning"].(string)
				if !strings.Contains(warn, fipID) || !strings.Contains(warn, "evo vpc fip-release") {
					t.Errorf("JSON warning = %q, want held FIP warning naming %s", warn, fipID)
				}
				rawUntrusted, _ := m["_untrusted"].([]any)
				var untrusted []string
				for _, u := range rawUntrusted {
					if s, ok := u.(string); ok {
						untrusted = append(untrusted, s)
					}
				}
				for _, want := range []string{"deployment_id", "held_floating_ip_id", "warning"} {
					if !slices.Contains(untrusted, want) {
						t.Errorf("_untrusted = %v, missing %q", untrusted, want)
					}
				}
			}

			// Persisted resolution audit trail in state.json.
			sfAfter, err := state.Read(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			if len(sfAfter.AllPendingEngineDeployAttempts()) != 0 {
				t.Fatalf("receipt still open after resolve")
			}
			if len(sfAfter.DeployAttemptResolutions) != 1 ||
				sfAfter.DeployAttemptResolutions[0].Evidence != "OPS-7712" ||
				sfAfter.DeployAttemptResolutions[0].Outcome != "not_created" ||
				sfAfter.DeployAttemptResolutions[0].AddressID != fipID {
				t.Fatalf("DeployAttemptResolutions = %+v, want OPS-7712 not_created AddressID=%s", sfAfter.DeployAttemptResolutions, fipID)
			}
		})
	}

	t.Run("incomplete_fip_card_keeps_receipt_pending", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		prev := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := prev(o)
			if err == nil {
				e.Cloud = deployAttemptCleanupCloud{
					CloudAPI: e.Cloud,
					fip:      &provision.FloatingIP{ID: fipID},
				}
			}
			return e, err
		}
		t.Cleanup(func() { toolEngine = prev })

		eng, err := toolEngine(map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		sf := &state.File{Version: state.CurrentVersion}
		sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
			ProjectID:    eng.Config.ProjectID,
			VMName:       "evo-web",
			Description:  "evo-vm-cli-incomplete",
			FloatingIPID: fipID,
			FloatingIP:   "203.0.113.91",
			StartedAt:    time.Now().Add(-time.Minute),
		}, eng.Maker())
		if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
			t.Fatal(err)
		}
		receipts, err := eng.PendingFloatingIPReceipts("evo-vm-cli-incomplete")
		if err != nil || len(receipts) != 1 {
			t.Fatalf("PendingFloatingIPReceipts = (%+v, %v)", receipts, err)
		}
		code, stdout, stderr := runCLI(t, "", "--json", "cleanup", "resolve", receipts[0].ReceiptID,
			"--deployment-id", "evo-vm-cli-incomplete",
			"--outcome", "not_created",
			"--evidence", "OPS-7713",
			"--yes",
		)
		if code == 0 {
			t.Fatalf("expected non-zero exit for incomplete FIP card: out=%s err=%s", stdout, stderr)
		}
		sfAfter, err := state.Read(state.DefaultPath(w.dir))
		if err != nil {
			t.Fatal(err)
		}
		if len(sfAfter.AllPendingEngineDeployAttempts()) != 1 {
			t.Fatalf("incomplete FIP card closed receipt: %+v", sfAfter.AllPendingEngineDeployAttempts())
		}
		if len(sfAfter.DeployAttemptResolutions) != 0 {
			t.Fatalf("incomplete FIP card wrote resolution: %+v", sfAfter.DeployAttemptResolutions)
		}
	})
}

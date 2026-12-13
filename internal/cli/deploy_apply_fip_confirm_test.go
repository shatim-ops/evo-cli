// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

type occupiedFIPApplyTestCloud struct {
	provision.CloudAPI
	mu            *sync.Mutex
	occupiedNames *[]string
	occupiedName  string
	vmPosts       *atomic.Int32
	fipPosts      *atomic.Int32
	createdFIPs   *[]string
	completeCloud bool
}

func (c occupiedFIPApplyTestCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	var names []string
	if c.mu != nil && c.occupiedNames != nil {
		c.mu.Lock()
		names = append(names, (*c.occupiedNames)...)
		c.mu.Unlock()
	} else if c.occupiedName != "" {
		names = []string{c.occupiedName}
	}
	out := make([]*provision.FloatingIP, 0, len(names))
	for i, name := range names {
		out = append(out, &provision.FloatingIP{
			ID:        "00000000-0000-4000-8000-00000000007" + string(rune('7'+i)),
			Name:      name,
			IPAddress: "192.0.2.77",
			State:     "available",
		})
	}
	return out, nil
}

func (c occupiedFIPApplyTestCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return nil, nil
}

func (c occupiedFIPApplyTestCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	n := c.vmPosts.Add(1)
	if c.completeCloud {
		return &provision.VM{
			ID:     "00000000-0000-4000-8000-00000000010" + string(rune('0'+n)),
			Name:   req.Name,
			Status: "running",
		}, nil
	}
	return c.CloudAPI.CreateVM(ctx, req)
}

func (c occupiedFIPApplyTestCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	if c.completeCloud {
		return &provision.VM{ID: id, Status: "running"}, nil
	}
	return c.CloudAPI.GetVM(ctx, id)
}

func (c occupiedFIPApplyTestCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	if c.completeCloud {
		return &provision.VMDetail{
			ID:    id,
			State: "running",
			Interfaces: []provision.VMInterface{{
				ID:      "00000000-0000-4000-8000-000000000201",
				Primary: true,
				State:   "created",
			}},
		}, nil
	}
	return c.CloudAPI.GetVMDetail(ctx, id)
}

func (c occupiedFIPApplyTestCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	n := c.fipPosts.Add(1)
	if c.mu != nil && c.createdFIPs != nil {
		c.mu.Lock()
		*c.createdFIPs = append(*c.createdFIPs, req.Name)
		c.mu.Unlock()
	}
	if c.completeCloud {
		return &provision.FloatingIP{
			ID:          "00000000-0000-4000-8000-00000000030" + string(rune('0'+n)),
			Name:        req.Name,
			Description: req.Description,
			IPAddress:   "203.0.113.88",
			State:       "in_use",
			Interface:   json.RawMessage(`{"id":"00000000-0000-4000-8000-000000000201"}`),
		}, nil
	}
	return c.CloudAPI.CreateFloatingIP(ctx, req)
}

func (c occupiedFIPApplyTestCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	if c.completeCloud {
		return &provision.FloatingIP{
			ID:        id,
			IPAddress: "203.0.113.88",
			State:     "in_use",
			Interface: json.RawMessage(`{"id":"00000000-0000-4000-8000-000000000201"}`),
		}, nil
	}
	return c.CloudAPI.GetFloatingIP(ctx, id)
}

// When deploy apply --yes detects that the planned floating IP name is already
// occupied (e.g. qa-vm-fip -> qa-vm-fip-r1), the CLI must stop with exit 3 /
// CONFIRMATION_REQUIRED (never NOT_FOUND / exit 4), send 0 VM/FIP POSTs, and
// clearly explain the floating IP name change in both RU and EN output.
func TestDeployApplyCLI_OccupiedFIP_Exit3ConfirmationRequired(t *testing.T) {
	world := withParityWorld(t)

	var vmPosts, fipPosts atomic.Int32
	prevEngine := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := prevEngine(o)
		if err != nil {
			return nil, err
		}
		e.Cloud = occupiedFIPApplyTestCloud{
			CloudAPI:     e.Cloud,
			occupiedName: "qa-vm-fip",
			vmPosts:      &vmPosts,
			fipPosts:     &fipPosts,
		}
		return e, nil
	}
	t.Cleanup(func() { toolEngine = prevEngine })

	ownerKey, err := deployplan.ParseOwnerPublicKey("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example")
	if err != nil {
		t.Fatal(err)
	}
	plan := &deployplan.Plan{
		PlanID:    "plan-334455667788",
		CreatedAt: time.Now().Add(-time.Minute),
		ExpiresAt: time.Now().Add(time.Hour),
		ProjectID: pvProject,
		VM: deployplan.VMSpec{
			Name:   "qa-vm",
			Flavor: deployplan.FlavorSpec{ID: pvFlavor, Name: "lowcost10-1-1", VCPUs: 1, RAMGB: 1},
			Image:  deployplan.RefSpec{ID: pvImage, Name: "Ubuntu-24.04"},
			Zone:   deployplan.RefSpec{ID: pvZone, Name: "ru.AZ-1"},
			Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
		},
		Network: deployplan.NetworkSpec{
			SubnetID:        "00000000-0000-4000-8000-000000000051",
			SecurityGroupID: "00000000-0000-4000-8000-000000000052",
			FloatingIP:      true,
		},
		SSH:                deployplan.SSHSpec{Login: "user1"},
		PublicKey:          ownerKey,
		CallerSSHKey:       true,
		MetaSchemaVerified: true,
		SSHKeyFields:       []string{"public_key"},
		SSHKeyFingerprint:  deployplan.KeyFingerprint(ownerKey),
		MetaStatic:         map[string]string{"public_key": ownerKey},
	}
	if err := deployplan.Save(world.dir, plan); err != nil {
		t.Fatal(err)
	}

	t.Run("json", func(t *testing.T) {
		t.Setenv("EVO_LANG", "en")
		i18n.SetLang(i18n.EN)
		newProcess()
		code, out, errOut := runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--yes")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("exit = %d, want %d (CONFIRMATION_REQUIRED)\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, out, errOut)
		}
		lines := strings.Split(strings.TrimSpace(errOut), "\n")
		lastLine := lines[len(lines)-1]
		var env struct {
			Error struct {
				Code    int            `json:"code"`
				Reason  string         `json:"reason"`
				Message string         `json:"message"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(lastLine), &env); err != nil {
			t.Fatalf("unmarshal stderr JSON: %v\n%s", err, errOut)
		}
		if env.Error.Code != clerrors.ExitConfirmationRequired || env.Error.Reason != clerrors.CodeConfirmationRequired {
			t.Fatalf("JSON envelope code=%d reason=%q, want code=%d reason=%q\n%s", env.Error.Code, env.Error.Reason, clerrors.ExitConfirmationRequired, clerrors.CodeConfirmationRequired, errOut)
		}
		if env.Error.Details["status"] != "confirmation_required" {
			t.Fatalf("details.status = %v, want confirmation_required\n%s", env.Error.Details["status"], errOut)
		}
		if !strings.Contains(env.Error.Message, "qa-vm-fip") || !strings.Contains(env.Error.Message, "qa-vm-fip-r1") {
			t.Fatalf("JSON error message = %q, want both old and new FIP names", env.Error.Message)
		}
	})

	for _, tc := range []struct {
		lang       string
		wantPhrase string
	}{
		{i18n.EN, "floating IP selection changed"},
		{i18n.RU, "Выбор floating IP изменился"},
	} {
		t.Run("text_"+tc.lang, func(t *testing.T) {
			t.Setenv("EVO_LANG", tc.lang)
			i18n.SetLang(tc.lang)
			t.Cleanup(func() { i18n.SetLang(i18n.EN) })
			newProcess()
			code, out, errOut := runCLI(t, "", "deploy", "apply", plan.PlanID, "--yes")
			if code != clerrors.ExitConfirmationRequired {
				t.Fatalf("exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, out, errOut)
			}
			if !strings.Contains(errOut, tc.wantPhrase) || !strings.Contains(errOut, "qa-vm-fip") || !strings.Contains(errOut, "qa-vm-fip-r1") {
				t.Fatalf("stderr (%s) missing reason or FIP names:\n%s", tc.lang, errOut)
			}
		})
	}

	if vmPosts.Load() != 0 || fipPosts.Load() != 0 {
		t.Fatalf("unexpected writes before re-confirmation: vmPosts=%d fipPosts=%d", vmPosts.Load(), fipPosts.Load())
	}
}

// Regression for cross-process CLI and MCP re-confirmation when the planned
// floating IP name is occupied:
//   - Initial refusal keeps exit 3 with 0 writes and issues preview_token.
//   - Blind --yes or invalid/cross-plan preview_token stays exit 3 with 0 writes.
//   - Further cloud drift (-r1 -> -r2) requires fresh confirmation with 0 writes.
//   - Explicit confirmation (--confirm-preview --yes, interactive y -> y across two
//     CLI processes, and MCP confirmation) completes the plan with 1 VM and 1 FIP.
func TestDeployApplyCLIAndMCP_OccupiedFIP_ConfirmNewNameAndRedrift(t *testing.T) {
	world := withParityWorld(t)

	ownerKey, err := deployplan.ParseOwnerPublicKey("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example")
	if err != nil {
		t.Fatal(err)
	}
	savePlan := func(planID, vmName string) *deployplan.Plan {
		p := &deployplan.Plan{
			PlanID:    planID,
			CreatedAt: time.Now().Add(-time.Minute),
			ExpiresAt: time.Now().Add(time.Hour),
			ProjectID: pvProject,
			VM: deployplan.VMSpec{
				Name:   vmName,
				Flavor: deployplan.FlavorSpec{ID: pvFlavor, Name: "lowcost10-1-1", VCPUs: 1, RAMGB: 1},
				Image:  deployplan.RefSpec{ID: pvImage, Name: "Ubuntu-24.04"},
				Zone:   deployplan.RefSpec{ID: pvZone, Name: "ru.AZ-1"},
				Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
			},
			Network: deployplan.NetworkSpec{
				SubnetID:        "00000000-0000-4000-8000-000000000051",
				SecurityGroupID: "00000000-0000-4000-8000-000000000052",
				FloatingIP:      true,
			},
			SSH:                deployplan.SSHSpec{Login: "user1"},
			PublicKey:          ownerKey,
			CallerSSHKey:       true,
			MetaSchemaVerified: true,
			SSHKeyFields:       []string{"public_key"},
			SSHKeyFingerprint:  deployplan.KeyFingerprint(ownerKey),
			MetaStatic:         map[string]string{"public_key": ownerKey},
		}
		if err := deployplan.Save(world.dir, p); err != nil {
			t.Fatal(err)
		}
		return p
	}

	var mu sync.Mutex
	occupied := []string{"qa-vm-fip"}
	var createdFIPs []string
	var vmPosts, fipPosts atomic.Int32

	prevEngine := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := prevEngine(o)
		if err != nil {
			return nil, err
		}
		e.Cloud = occupiedFIPApplyTestCloud{
			CloudAPI:      e.Cloud,
			mu:            &mu,
			occupiedNames: &occupied,
			vmPosts:       &vmPosts,
			fipPosts:      &fipPosts,
			createdFIPs:   &createdFIPs,
			completeCloud: true,
		}
		return e, nil
	}
	t.Cleanup(func() { toolEngine = prevEngine })

	extractToken := func(t *testing.T, errOut string) string {
		t.Helper()
		lines := strings.Split(strings.TrimSpace(errOut), "\n")
		var env struct {
			Error struct {
				Code    int            `json:"code"`
				Reason  string         `json:"reason"`
				Message string         `json:"message"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &env); err != nil {
			t.Fatalf("unmarshal stderr JSON: %v\n%s", err, errOut)
		}
		tok, _ := env.Error.Details["preview_token"].(string)
		if tok == "" {
			t.Fatalf("missing preview_token in details:\n%s", errOut)
		}
		return tok
	}

	t.Run("cli_yes_preview_token_and_redrift", func(t *testing.T) {
		t.Setenv("EVO_LANG", "en")
		i18n.SetLang(i18n.EN)
		vmPosts.Store(0)
		fipPosts.Store(0)
		mu.Lock()
		occupied = []string{"qa-vm-fip"}
		createdFIPs = nil
		mu.Unlock()

		plan := savePlan("plan-101010101010", "qa-vm")
		otherPlan := savePlan("plan-202020202020", "qa-vm")

		// Step 1: initial --yes returns exit 3 and issues tok1 for qa-vm-fip-r1.
		newProcess()
		code, _, errOut := runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--yes")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("step 1 exit = %d, want %d\nstderr=%s", code, clerrors.ExitConfirmationRequired, errOut)
		}
		tok1 := extractToken(t, errOut)

		// Step 2: token from plan must NOT confirm a different plan.
		newProcess()
		code, _, errOut = runCLI(t, "", "--json", "deploy", "apply", otherPlan.PlanID, "--confirm-preview", tok1, "--yes")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("cross-plan token exit = %d, want %d\nstderr=%s", code, clerrors.ExitConfirmationRequired, errOut)
		}
		if vmPosts.Load() != 0 || fipPosts.Load() != 0 {
			t.Fatalf("cross-plan token sent writes: vm=%d fip=%d", vmPosts.Load(), fipPosts.Load())
		}

		// Step 3: cloud drifts again (qa-vm-fip-r1 is now also occupied -> qa-vm-fip-r2).
		// Using tok1 must refuse with exit 3, 0 writes, and issue tok2.
		mu.Lock()
		occupied = []string{"qa-vm-fip", "qa-vm-fip-r1"}
		mu.Unlock()
		newProcess()
		code, _, errOut = runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--confirm-preview", tok1, "--yes")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("re-drift exit = %d, want %d\nstderr=%s", code, clerrors.ExitConfirmationRequired, errOut)
		}
		if !strings.Contains(errOut, "qa-vm-fip-r1") || !strings.Contains(errOut, "qa-vm-fip-r2") {
			t.Fatalf("re-drift stderr missing r1->r2 names:\n%s", errOut)
		}
		if vmPosts.Load() != 0 || fipPosts.Load() != 0 {
			t.Fatalf("re-drift sent writes: vm=%d fip=%d", vmPosts.Load(), fipPosts.Load())
		}
		tok2 := extractToken(t, errOut)
		if tok2 == tok1 {
			t.Fatalf("expected distinct preview_token on re-drift, both %q", tok1)
		}

		// Step 4: confirming tok2 completes the plan with 1 VM and 1 FIP (qa-vm-fip-r2).
		newProcess()
		code, out, errOut := runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--confirm-preview", tok2, "--yes")
		if code != 0 {
			t.Fatalf("confirm tok2 exit = %d, want 0\nstdout=%s\nstderr=%s", code, out, errOut)
		}
		if vmPosts.Load() != 1 || fipPosts.Load() != 1 {
			t.Fatalf("writes = (vm=%d, fip=%d), want (1, 1)", vmPosts.Load(), fipPosts.Load())
		}
		mu.Lock()
		gotFIPs := append([]string(nil), createdFIPs...)
		mu.Unlock()
		if len(gotFIPs) != 1 || gotFIPs[0] != "qa-vm-fip-r2" {
			t.Fatalf("createdFIPs = %v, want [qa-vm-fip-r2]", gotFIPs)
		}
	})

	t.Run("cli_interactive_two_processes_y_then_y", func(t *testing.T) {
		t.Setenv("EVO_LANG", "en")
		i18n.SetLang(i18n.EN)
		prevTTY := confirm.StdinIsTTY
		prevStdin := confirm.Stdin
		confirm.StdinIsTTY = func() bool { return true }
		t.Cleanup(func() {
			confirm.StdinIsTTY = prevTTY
			confirm.Stdin = prevStdin
		})

		vmPosts.Store(0)
		fipPosts.Store(0)
		mu.Lock()
		occupied = []string{"qa-inter-fip"}
		createdFIPs = nil
		mu.Unlock()

		plan := savePlan("plan-303030303030", "qa-inter")

		// Process 1: interactive y approves offline qa-inter-fip -> cloud sees conflict -> exit 3, 0 writes.
		newProcess()
		confirm.Stdin = strings.NewReader("y\n")
		code1, _, errOut1 := runCLI(t, "", "deploy", "apply", plan.PlanID)
		if code1 != clerrors.ExitConfirmationRequired {
			t.Fatalf("interactive run 1 exit = %d, want %d\nstderr=%s", code1, clerrors.ExitConfirmationRequired, errOut1)
		}
		if !strings.Contains(errOut1, "qa-inter-fip") || !strings.Contains(errOut1, "qa-inter-fip-r1") {
			t.Fatalf("interactive run 1 stderr missing old/new FIP:\n%s", errOut1)
		}
		if vmPosts.Load() != 0 || fipPosts.Load() != 0 {
			t.Fatalf("interactive run 1 sent writes: vm=%d fip=%d", vmPosts.Load(), fipPosts.Load())
		}

		// Process 2: interactive y sees qa-inter-fip-r1 in prompt and confirms -> exit 0, 1 VM and 1 FIP.
		newProcess()
		confirm.Stdin = strings.NewReader("y\n")
		code2, out2, errOut2 := runCLI(t, "", "deploy", "apply", plan.PlanID)
		if code2 != 0 {
			t.Fatalf("interactive run 2 exit = %d, want 0\nstdout=%s\nstderr=%s", code2, out2, errOut2)
		}
		if !strings.Contains(errOut2, "qa-inter-fip-r1") {
			t.Fatalf("interactive run 2 prompt did not display updated FIP qa-inter-fip-r1:\n%s", errOut2)
		}
		if vmPosts.Load() != 1 || fipPosts.Load() != 1 {
			t.Fatalf("interactive run 2 writes = (vm=%d, fip=%d), want (1, 1)", vmPosts.Load(), fipPosts.Load())
		}
		mu.Lock()
		gotFIPs := append([]string(nil), createdFIPs...)
		mu.Unlock()
		if len(gotFIPs) != 1 || gotFIPs[0] != "qa-inter-fip-r1" {
			t.Fatalf("createdFIPs = %v, want [qa-inter-fip-r1]", gotFIPs)
		}
	})

	t.Run("mcp_confirm_updated_name_completes_plan", func(t *testing.T) {
		vmPosts.Store(0)
		fipPosts.Store(0)
		mu.Lock()
		occupied = []string{"qa-mcp-fip"}
		createdFIPs = nil
		mu.Unlock()

		plan := savePlan("plan-404040404040", "qa-mcp")
		servers := parityServers(t)

		ans1 := stdioDetails(t, servers.stdio, "deploy_apply", map[string]any{
			"plan_id":   plan.PlanID,
			"confirmed": true,
		})
		if ans1["status"] != "confirmation_required" {
			t.Fatalf("MCP call 1 = %+v, want confirmation_required", ans1)
		}
		tok, _ := ans1["preview_token"].(string)
		if tok == "" {
			t.Fatalf("MCP call 1 missing preview_token: %+v", ans1)
		}
		if vmPosts.Load() != 0 || fipPosts.Load() != 0 {
			t.Fatalf("MCP call 1 sent writes: vm=%d fip=%d", vmPosts.Load(), fipPosts.Load())
		}

		ans2 := stdioDetails(t, servers.stdio, "deploy_apply", map[string]any{
			"plan_id":       plan.PlanID,
			"confirmed":     true,
			"preview_token": tok,
		})
		if ans2["status"] == "confirmation_required" || ans2["status"] == "error" {
			t.Fatalf("MCP call 2 failed: %+v", ans2)
		}
		if vmPosts.Load() != 1 || fipPosts.Load() != 1 {
			t.Fatalf("MCP call 2 writes = (vm=%d, fip=%d), want (1, 1)", vmPosts.Load(), fipPosts.Load())
		}
		mu.Lock()
		gotFIPs := append([]string(nil), createdFIPs...)
		mu.Unlock()
		if len(gotFIPs) != 1 || gotFIPs[0] != "qa-mcp-fip-r1" {
			t.Fatalf("MCP createdFIPs = %v, want [qa-mcp-fip-r1]", gotFIPs)
		}
	})
}

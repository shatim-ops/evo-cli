// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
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
	onListFIPs    func()
	vmPosts       *atomic.Int32
	fipPosts      *atomic.Int32
	createdFIPs   *[]string
	completeCloud bool
}

func (c occupiedFIPApplyTestCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	if c.onListFIPs != nil {
		c.onListFIPs()
	}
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

// Preview tokens must be bound to canonical project, plan_id, material
// plan parameters (e.g. disk size), and exact FIP choice. Two prepared plans
// with identical FIP selection and different disk sizes or projects must get
// distinct tokens, cross-plan/cross-project reuse must fail with exit 3 /
// confirmation_required and 0 writes, and each plan's own token must succeed
// in both CLI and MCP.
func TestDeployApplyCLIAndMCP_PreviewTokenScopedByPlanAndProject(t *testing.T) {
	world := withParityWorld(t)

	ownerKey, err := deployplan.ParseOwnerPublicKey("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example")
	if err != nil {
		t.Fatal(err)
	}
	savePlan := func(planID, projectID, vmName string, diskGB int) *deployplan.Plan {
		p := &deployplan.Plan{
			PlanID:    planID,
			CreatedAt: time.Now().Add(-time.Minute),
			ExpiresAt: time.Now().Add(time.Hour),
			ProjectID: projectID,
			VM: deployplan.VMSpec{
				Name:   vmName,
				Flavor: deployplan.FlavorSpec{ID: pvFlavor, Name: "lowcost10-1-1", VCPUs: 1, RAMGB: 1},
				Image:  deployplan.RefSpec{ID: pvImage, Name: "Ubuntu-24.04"},
				Zone:   deployplan.RefSpec{ID: pvZone, Name: "ru.AZ-1"},
				Disk:   deployplan.DiskSpec{SizeGB: diskGB, Type: "SSD"},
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

	const otherProject = "00000000-0000-4000-8000-000000009999"

	t.Run("cli_two_prepared_plans_different_disk_and_projects", func(t *testing.T) {
		t.Setenv("EVO_LANG", "en")
		i18n.SetLang(i18n.EN)
		vmPosts.Store(0)
		fipPosts.Store(0)
		mu.Lock()
		occupied = []string{"qa-vm-fip"}
		createdFIPs = nil
		mu.Unlock()

		planA := savePlan("plan-a1a1a1a1a1a1", pvProject, "qa-vm", 10)
		planB := savePlan("plan-b2b2b2b2b2b2", pvProject, "qa-vm", 50)
		planC := savePlan("plan-c3c3c3c3c3c3", otherProject, "qa-vm", 10)

		// Obtain and persist updated previews for all three plans.
		newProcess()
		code, _, errOut := runCLI(t, "", "--json", "deploy", "apply", planA.PlanID, "--yes")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("plan A preview exit = %d, want %d\n%s", code, clerrors.ExitConfirmationRequired, errOut)
		}
		tokA := extractToken(t, errOut)

		newProcess()
		code, _, errOut = runCLI(t, "", "--json", "deploy", "apply", planB.PlanID, "--yes")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("plan B preview exit = %d, want %d\n%s", code, clerrors.ExitConfirmationRequired, errOut)
		}
		tokB := extractToken(t, errOut)

		newProcess()
		code, _, errOut = runCLI(t, "", "--json", "deploy", "apply", planC.PlanID, "--yes")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("plan C preview exit = %d, want %d\n%s", code, clerrors.ExitConfirmationRequired, errOut)
		}
		tokC := extractToken(t, errOut)

		if tokA == tokB || tokA == tokC || tokB == tokC {
			t.Fatalf("expected distinct preview_tokens across plans/projects, got A=%q B=%q C=%q", tokA, tokB, tokC)
		}
		for _, chk := range []struct {
			plan *deployplan.Plan
			tok  string
		}{
			{planA, tokA},
			{planB, tokB},
			{planC, tokC},
		} {
			saved, ok := deployplan.LoadFIPPreview(world.dir, chk.plan.PlanID, chk.plan.ProjectID)
			if !ok || saved.Token != chk.tok || saved.PlanDigest != chk.plan.MaterialDigest() {
				t.Fatalf("saved FIP preview for %s = (%+v, ok=%v), want token=%q digest=%q", chk.plan.PlanID, saved, ok, chk.tok, chk.plan.MaterialDigest())
			}
		}

		// Plan A's token MUST fail on prepared Plan B (same project, disk 10 vs 50) with exit 3 and 0 POSTs.
		newProcess()
		code, _, errOut = runCLI(t, "", "--json", "deploy", "apply", planB.PlanID, "--confirm-preview", tokA, "--yes")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("A token on B exit = %d, want %d\n%s", code, clerrors.ExitConfirmationRequired, errOut)
		}
		if vmPosts.Load() != 0 || fipPosts.Load() != 0 {
			t.Fatalf("A token on B sent writes: vm=%d fip=%d", vmPosts.Load(), fipPosts.Load())
		}

		// Plan A's token MUST fail on prepared Plan C (different project) with exit 3 and 0 POSTs.
		newProcess()
		code, _, errOut = runCLI(t, "", "--json", "deploy", "apply", planC.PlanID, "--confirm-preview", tokA, "--yes")
		if code != clerrors.ExitConfirmationRequired {
			t.Fatalf("A token on C exit = %d, want %d\n%s", code, clerrors.ExitConfirmationRequired, errOut)
		}
		if vmPosts.Load() != 0 || fipPosts.Load() != 0 {
			t.Fatalf("A token on C sent writes: vm=%d fip=%d", vmPosts.Load(), fipPosts.Load())
		}

		// Plan B's own token succeeds (1 VM, 1 FIP).
		newProcess()
		code, out, errOut := runCLI(t, "", "--json", "deploy", "apply", planB.PlanID, "--confirm-preview", tokB, "--yes")
		if code != 0 {
			t.Fatalf("B own token exit = %d, want 0\nstdout=%s\nstderr=%s", code, out, errOut)
		}
		if vmPosts.Load() != 1 || fipPosts.Load() != 1 {
			t.Fatalf("after B apply writes = (vm=%d, fip=%d), want (1, 1)", vmPosts.Load(), fipPosts.Load())
		}

		// Plan C's own token succeeds in its project (total 2 VMs, 2 FIPs).
		newProcess()
		code, out, errOut = runCLI(t, "", "--json", "deploy", "apply", planC.PlanID, "--confirm-preview", tokC, "--yes")
		if code != 0 {
			t.Fatalf("C own token exit = %d, want 0\nstdout=%s\nstderr=%s", code, out, errOut)
		}
		if vmPosts.Load() != 2 || fipPosts.Load() != 2 {
			t.Fatalf("after C apply writes = (vm=%d, fip=%d), want (2, 2)", vmPosts.Load(), fipPosts.Load())
		}
	})

	t.Run("mcp_two_prepared_plans_different_disk_and_projects", func(t *testing.T) {
		vmPosts.Store(0)
		fipPosts.Store(0)
		mu.Lock()
		occupied = []string{"qa-mcp-fip"}
		createdFIPs = nil
		mu.Unlock()

		planA := savePlan("plan-d4d4d4d4d4d4", pvProject, "qa-mcp", 10)
		planB := savePlan("plan-e5e5e5e5e5e5", pvProject, "qa-mcp", 50)
		planC := savePlan("plan-f6f6f6f6f6f6", otherProject, "qa-mcp", 10)
		servers := parityServers(t)

		getMCPToken := func(planID string) string {
			t.Helper()
			ans := stdioDetails(t, servers.stdio, "deploy_apply", map[string]any{
				"plan_id":   planID,
				"confirmed": true,
			})
			if ans["status"] != "confirmation_required" {
				t.Fatalf("MCP preview for %s = %+v, want confirmation_required", planID, ans)
			}
			tok, _ := ans["preview_token"].(string)
			if tok == "" {
				t.Fatalf("MCP preview for %s missing preview_token: %+v", planID, ans)
			}
			return tok
		}

		tokA := getMCPToken(planA.PlanID)
		tokB := getMCPToken(planB.PlanID)
		tokC := getMCPToken(planC.PlanID)

		if tokA == tokB || tokA == tokC || tokB == tokC {
			t.Fatalf("expected distinct MCP preview_tokens across plans/projects, got A=%q B=%q C=%q", tokA, tokB, tokC)
		}
		if vmPosts.Load() != 0 || fipPosts.Load() != 0 {
			t.Fatalf("MCP previews sent writes: vm=%d fip=%d", vmPosts.Load(), fipPosts.Load())
		}

		// Cross-plan token (A on B) must refuse with 0 POSTs.
		crossB := stdioDetails(t, servers.stdio, "deploy_apply", map[string]any{
			"plan_id":       planB.PlanID,
			"confirmed":     true,
			"preview_token": tokA,
		})
		if crossB["status"] != "confirmation_required" {
			t.Fatalf("MCP cross-plan A->B = %+v, want confirmation_required", crossB)
		}
		if vmPosts.Load() != 0 || fipPosts.Load() != 0 {
			t.Fatalf("MCP cross-plan A->B sent writes: vm=%d fip=%d", vmPosts.Load(), fipPosts.Load())
		}

		// Cross-project token (A on C) must refuse with 0 POSTs.
		crossC := stdioDetails(t, servers.stdio, "deploy_apply", map[string]any{
			"plan_id":       planC.PlanID,
			"confirmed":     true,
			"preview_token": tokA,
		})
		if crossC["status"] != "confirmation_required" {
			t.Fatalf("MCP cross-project A->C = %+v, want confirmation_required", crossC)
		}
		if vmPosts.Load() != 0 || fipPosts.Load() != 0 {
			t.Fatalf("MCP cross-project A->C sent writes: vm=%d fip=%d", vmPosts.Load(), fipPosts.Load())
		}

		// Own token B succeeds (1 VM, 1 FIP).
		okB := stdioDetails(t, servers.stdio, "deploy_apply", map[string]any{
			"plan_id":       planB.PlanID,
			"confirmed":     true,
			"preview_token": tokB,
		})
		if okB["status"] == "confirmation_required" || okB["status"] == "error" {
			t.Fatalf("MCP own token B failed: %+v", okB)
		}
		if vmPosts.Load() != 1 || fipPosts.Load() != 1 {
			t.Fatalf("MCP after B writes = (vm=%d, fip=%d), want (1, 1)", vmPosts.Load(), fipPosts.Load())
		}

		// Own token C succeeds in the second project (total 2 VMs, 2 FIPs).
		okC := stdioDetails(t, servers.stdio, "deploy_apply", map[string]any{
			"plan_id":       planC.PlanID,
			"confirmed":     true,
			"preview_token": tokC,
		})
		if okC["status"] == "confirmation_required" || okC["status"] == "error" {
			t.Fatalf("MCP own token C failed: %+v", okC)
		}
		if vmPosts.Load() != 2 || fipPosts.Load() != 2 {
			t.Fatalf("MCP after C writes = (vm=%d, fip=%d), want (2, 2)", vmPosts.Load(), fipPosts.Load())
		}
	})
}

// When persisting the updated FIP preview into the plan file fails,
// deploy_apply must return a localized error without an unusable preview_token
// or --confirm-preview command, send 0 paid POSTs, preserve the plan, and allow
// a fresh preview + confirmation once write access is restored.
func TestDeployApplyCLI_SaveFIPPreviewError_NoUnusableConfirmCommand(t *testing.T) {
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run("lang_"+lang, func(t *testing.T) {
			world := withParityWorld(t)
			t.Setenv("EVO_LANG", lang)
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(i18n.EN) })

			ownerKey, err := deployplan.ParseOwnerPublicKey("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example")
			if err != nil {
				t.Fatal(err)
			}
			plan := &deployplan.Plan{
				PlanID:    "plan-778899aabbcc",
				CreatedAt: time.Now().Add(-time.Minute),
				ExpiresAt: time.Now().Add(time.Hour),
				ProjectID: pvProject,
				VM: deployplan.VMSpec{
					Name:   "qa-save-err",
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

			plansDir := filepath.Join(config.DataDir(world.dir), "plans")
			planPath := filepath.Join(plansDir, plan.PlanID+".json")
			var faultMu sync.Mutex
			var blockWrites bool
			var savedPlanBytes []byte
			var faultSetupErr error
			usedDirBlocker := false

			restoreWritable := func(t *testing.T) {
				t.Helper()
				faultMu.Lock()
				defer faultMu.Unlock()
				if usedDirBlocker {
					if err := os.RemoveAll(planPath); err != nil {
						t.Fatalf("restore remove dir blocker: %v", err)
					}
					if err := os.WriteFile(planPath, savedPlanBytes, 0o600); err != nil {
						t.Fatalf("restore plan file: %v", err)
					}
					usedDirBlocker = false
					return
				}
				if err := os.Chmod(plansDir, 0o700); err != nil {
					t.Fatalf("restore plans dir mode: %v", err)
				}
			}
			t.Cleanup(func() {
				_ = os.Chmod(plansDir, 0o700)
			})

			var mu sync.Mutex
			occupied := []string{"qa-save-err-fip"}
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
					onListFIPs: func() {
						faultMu.Lock()
						defer faultMu.Unlock()
						if !blockWrites {
							return
						}
						if runtime.GOOS != "windows" && os.Geteuid() != 0 {
							if err := os.Chmod(plansDir, 0o500); err != nil {
								faultSetupErr = err
							}
							return
						}
						if usedDirBlocker {
							return
						}
						// Cross-platform fallback when chmod cannot block writes (Windows or root):
						// replace the plan file with a non-empty directory after snapshotting it.
						raw, err := os.ReadFile(planPath)
						if err != nil {
							faultSetupErr = err
							return
						}
						savedPlanBytes = raw
						if err := os.Remove(planPath); err != nil {
							faultSetupErr = err
							return
						}
						if err := os.MkdirAll(filepath.Join(planPath, "block"), 0o700); err != nil {
							faultSetupErr = err
							return
						}
						usedDirBlocker = true
					},
					vmPosts:       &vmPosts,
					fipPosts:      &fipPosts,
					createdFIPs:   &createdFIPs,
					completeCloud: true,
				}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			// Step 1a: text mode — plans dir becomes unwritable during FIP occupancy check.
			blockWrites = true
			newProcess()
			code, out, errOut := runCLI(t, "", "deploy", "apply", plan.PlanID, "--yes")
			blockWrites = false
			if faultSetupErr != nil {
				t.Fatalf("failed to inject write fault: %v", faultSetupErr)
			}
			if code == 0 {
				t.Fatalf("expected non-zero exit when SaveFIPPreview fails, got 0\nstdout=%s\nstderr=%s", out, errOut)
			}
			if vmPosts.Load() != 0 || fipPosts.Load() != 0 {
				t.Fatalf("writes during SaveFIPPreview failure = (vm=%d, fip=%d), want (0, 0)", vmPosts.Load(), fipPosts.Load())
			}
			combined := out + "\n" + errOut
			if strings.Contains(combined, "--confirm-preview") || strings.Contains(combined, "preview_token") || strings.Contains(combined, "pt-") {
				t.Fatalf("text output leaked unusable --confirm-preview or token on save error:\n%s", combined)
			}
			if lang == i18n.RU {
				if !strings.Contains(errOut, "не удалось сохранить") {
					t.Fatalf("RU error message missing localized save failure text:\n%s", errOut)
				}
			} else {
				if !strings.Contains(errOut, "could not be saved") {
					t.Fatalf("EN error message missing localized save failure text:\n%s", errOut)
				}
			}
			restoreWritable(t)

			// Step 1b: JSON mode — error envelope must have no preview_token and no --confirm-preview.
			blockWrites = true
			newProcess()
			code, out, errOut = runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--yes")
			blockWrites = false
			if faultSetupErr != nil {
				t.Fatalf("failed to inject write fault (json): %v", faultSetupErr)
			}
			if code == 0 {
				t.Fatalf("expected non-zero JSON exit when SaveFIPPreview fails, got 0\nstdout=%s\nstderr=%s", out, errOut)
			}
			if vmPosts.Load() != 0 || fipPosts.Load() != 0 {
				t.Fatalf("writes during JSON SaveFIPPreview failure = (vm=%d, fip=%d), want (0, 0)", vmPosts.Load(), fipPosts.Load())
			}
			errLines := strings.Split(strings.TrimSpace(errOut), "\n")
			lastErrLine := errLines[len(errLines)-1]
			var errEnv struct {
				Error struct {
					Code    int            `json:"code"`
					Reason  string         `json:"reason"`
					Message string         `json:"message"`
					Hint    string         `json:"hint"`
					Details map[string]any `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(lastErrLine), &errEnv); err != nil {
				t.Fatalf("unmarshal save-error JSON envelope: %v\n%s", err, errOut)
			}
			if errEnv.Error.Reason != clerrors.CodeConfigInvalid {
				t.Fatalf("error reason = %q, want %q\n%s", errEnv.Error.Reason, clerrors.CodeConfigInvalid, lastErrLine)
			}
			if _, hasTok := errEnv.Error.Details["preview_token"]; hasTok {
				t.Fatalf("save-error JSON details leaked preview_token: %s", lastErrLine)
			}
			if strings.Contains(lastErrLine, "--confirm-preview") || strings.Contains(lastErrLine, "preview_token") {
				t.Fatalf("save-error JSON leaked unusable --confirm-preview or preview_token: %s", lastErrLine)
			}

			// Step 2: restore write permissions -> plan must still exist and have no stale preview.
			restoreWritable(t)
			if _, ok := deployplan.LoadFIPPreview(world.dir, plan.PlanID, plan.ProjectID); ok {
				t.Fatal("unexpected FIPPreview present after failed save")
			}

			// Step 3: fresh preview succeeds (exit 3, 0 writes) and persists a usable token.
			newProcess()
			code, _, errOut = runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--yes")
			if code != clerrors.ExitConfirmationRequired {
				t.Fatalf("fresh preview after restore exit = %d, want %d\n%s", code, clerrors.ExitConfirmationRequired, errOut)
			}
			if vmPosts.Load() != 0 || fipPosts.Load() != 0 {
				t.Fatalf("fresh preview sent writes: vm=%d fip=%d", vmPosts.Load(), fipPosts.Load())
			}
			lines := strings.Split(strings.TrimSpace(errOut), "\n")
			var env struct {
				Error struct {
					Details map[string]any `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(lines[len(lines)-1]), &env); err != nil {
				t.Fatalf("unmarshal fresh preview stderr JSON: %v\n%s", err, errOut)
			}
			tok, _ := env.Error.Details["preview_token"].(string)
			if tok == "" {
				t.Fatalf("fresh preview missing preview_token:\n%s", errOut)
			}

			// Step 4: explicit confirmation completes the plan with 1 VM and 1 FIP.
			newProcess()
			code, out, errOut = runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--confirm-preview", tok, "--yes")
			if code != 0 {
				t.Fatalf("confirm after restore exit = %d, want 0\nstdout=%s\nstderr=%s", code, out, errOut)
			}
			if vmPosts.Load() != 1 || fipPosts.Load() != 1 {
				t.Fatalf("writes after confirm = (vm=%d, fip=%d), want (1, 1)", vmPosts.Load(), fipPosts.Load())
			}
			mu.Lock()
			gotFIPs := append([]string(nil), createdFIPs...)
			mu.Unlock()
			if len(gotFIPs) != 1 || gotFIPs[0] != "qa-save-err-fip-r1" {
				t.Fatalf("createdFIPs = %v, want [qa-save-err-fip-r1]", gotFIPs)
			}
		})
	}
}

// TestDeployApplyCLIAndMCP_PreviewTTLExpired_ReconfirmBeforeWrite verifies the
// exact behavior of 'evo deploy apply' when the 15-minute preview TTL expires
// while the plan itself is still valid and the base floating IP is occupied:
//   - Re-running with the expired --confirm-preview token returns exit 3
//     (CONFIRMATION_REQUIRED) with the unchecked base name
//     (floating_ip_name_checked=false), no persisted preview, no --confirm-preview
//     hint, and 0 VM/FIP writes.
//   - A fresh check cycle saves the verified replacement FIP preview with a new
//     token and --confirm-preview hint (still 0 writes).
//   - Confirming the freshly persisted token creates 1 VM and 1 FIP with the
//     verified replacement name.
func TestDeployApplyCLIAndMCP_PreviewTTLExpired_ReconfirmBeforeWrite(t *testing.T) {
	world := withParityWorld(t)

	ownerKey, err := deployplan.ParseOwnerPublicKey("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example")
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	origNow := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = origNow })

	plan := &deployplan.Plan{
		PlanID:    "plan-aa11bb22cc33",
		CreatedAt: now.Add(-time.Minute),
		ExpiresAt: now.Add(time.Hour),
		ProjectID: pvProject,
		VM: deployplan.VMSpec{
			Name:   "ttl-vm",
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

	var mu sync.Mutex
	occupied := []string{"ttl-vm-fip"}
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

	type errEnvelope struct {
		Error struct {
			Code    int            `json:"code"`
			Reason  string         `json:"reason"`
			Message string         `json:"message"`
			Hint    string         `json:"hint"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	parseErrEnv := func(t *testing.T, errOut string) errEnvelope {
		t.Helper()
		lines := strings.Split(strings.TrimSpace(errOut), "\n")
		var env errEnvelope
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &env); err != nil {
			t.Fatalf("unmarshal stderr JSON: %v\n%s", err, errOut)
		}
		return env
	}
	previewParam := func(t *testing.T, details map[string]any, key string) (any, bool) {
		t.Helper()
		pm, _ := details["preview"].(map[string]any)
		params, _ := pm["params"].([]any)
		for _, item := range params {
			entry, _ := item.(map[string]any)
			if entry["key"] == key {
				return entry["value"], true
			}
		}
		return nil, false
	}

	// Step 1 (T=0): initial --yes detects occupied base FIP, persists verified
	// preview for ttl-vm-fip-r1, issues token + --confirm-preview hint, 0 writes.
	t.Setenv("EVO_LANG", "en")
	i18n.SetLang(i18n.EN)
	newProcess()
	code, out, errOut := runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--yes")
	if code != clerrors.ExitConfirmationRequired {
		t.Fatalf("step 1 exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, out, errOut)
	}
	if vmPosts.Load() != 0 || fipPosts.Load() != 0 {
		t.Fatalf("step 1 sent writes: vm=%d fip=%d", vmPosts.Load(), fipPosts.Load())
	}
	env1 := parseErrEnv(t, errOut)
	tok1, _ := env1.Error.Details["preview_token"].(string)
	if tok1 == "" {
		t.Fatalf("step 1 missing preview_token:\n%s", errOut)
	}
	if got, _ := previewParam(t, env1.Error.Details, "floating_ip_name"); got != "ttl-vm-fip-r1" {
		t.Fatalf("step 1 floating_ip_name = %#v, want ttl-vm-fip-r1", got)
	}
	if _, hasUnchecked := previewParam(t, env1.Error.Details, "floating_ip_name_checked"); hasUnchecked {
		t.Fatalf("step 1 unexpectedly marked verified FIP as unchecked:\n%s", errOut)
	}
	if !strings.Contains(env1.Error.Hint, "--confirm-preview "+tok1) {
		t.Fatalf("step 1 hint = %q, want --confirm-preview %s", env1.Error.Hint, tok1)
	}
	if _, ok := deployplan.LoadFIPPreview(world.dir, plan.PlanID, plan.ProjectID); !ok {
		t.Fatal("step 1 did not persist FIPPreview")
	}

	// Step 2 (T+16m): preview TTL (15m) expired while plan (60m) is still valid.
	now = now.Add(16 * time.Minute)
	if _, ok := deployplan.LoadFIPPreview(world.dir, plan.PlanID, plan.ProjectID); ok {
		t.Fatal("FIPPreview should be expired at T+16m")
	}
	newProcess()
	code, out, errOut = runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--confirm-preview", tok1, "--yes")
	if code != clerrors.ExitConfirmationRequired {
		t.Fatalf("step 2 (expired TTL) exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, out, errOut)
	}
	if vmPosts.Load() != 0 || fipPosts.Load() != 0 {
		t.Fatalf("step 2 (expired TTL) sent writes: vm=%d fip=%d", vmPosts.Load(), fipPosts.Load())
	}
	env2 := parseErrEnv(t, errOut)
	if env2.Error.Reason != clerrors.CodeConfirmationRequired {
		t.Fatalf("step 2 reason = %q, want %q", env2.Error.Reason, clerrors.CodeConfirmationRequired)
	}
	if !strings.Contains(env2.Error.Message, "expired") {
		t.Fatalf("step 2 error.message = %q, want expired preview warning", env2.Error.Message)
	}
	if _, hasWarn := env2.Error.Details["warning"]; hasWarn {
		t.Fatalf("step 2 error.details unexpectedly contains warning: %#v", env2.Error.Details["warning"])
	}
	if got, _ := previewParam(t, env2.Error.Details, "floating_ip_name"); got != "ttl-vm-fip" {
		t.Fatalf("step 2 floating_ip_name = %#v, want unchecked base name ttl-vm-fip", got)
	}
	if checked, ok := previewParam(t, env2.Error.Details, "floating_ip_name_checked"); !ok || checked != false {
		t.Fatalf("step 2 floating_ip_name_checked = (%#v, %v), want (false, true)", checked, ok)
	}
	if strings.Contains(env2.Error.Hint, "--confirm-preview") {
		t.Fatalf("step 2 hint unexpectedly suggested --confirm-preview for unchecked preview: %q", env2.Error.Hint)
	}
	if _, ok := deployplan.LoadFIPPreview(world.dir, plan.PlanID, plan.ProjectID); ok {
		t.Fatal("step 2 must not persist an unchecked FIPPreview after TTL expiry")
	}

	// Step 3 (T+16m): fresh check cycle re-verifies cloud FIP occupancy, saves
	// updated preview for ttl-vm-fip-r1, returns exit 3 with --confirm-preview hint, 0 writes.
	newProcess()
	code, out, errOut = runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--yes")
	if code != clerrors.ExitConfirmationRequired {
		t.Fatalf("step 3 exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, out, errOut)
	}
	if vmPosts.Load() != 0 || fipPosts.Load() != 0 {
		t.Fatalf("step 3 sent writes: vm=%d fip=%d", vmPosts.Load(), fipPosts.Load())
	}
	env3 := parseErrEnv(t, errOut)
	tok2, _ := env3.Error.Details["preview_token"].(string)
	if tok2 == "" {
		t.Fatalf("step 3 missing preview_token:\n%s", errOut)
	}
	if tok2 == tok1 {
		t.Fatalf("step 3 re-issued the expired token %q instead of a unique new token", tok1)
	}
	if got, _ := previewParam(t, env3.Error.Details, "floating_ip_name"); got != "ttl-vm-fip-r1" {
		t.Fatalf("step 3 floating_ip_name = %#v, want ttl-vm-fip-r1", got)
	}
	if _, hasUnchecked := previewParam(t, env3.Error.Details, "floating_ip_name_checked"); hasUnchecked {
		t.Fatalf("step 3 unexpectedly kept floating_ip_name_checked=false:\n%s", errOut)
	}
	if !strings.Contains(env3.Error.Hint, "--confirm-preview "+tok2) {
		t.Fatalf("step 3 hint = %q, want --confirm-preview %s", env3.Error.Hint, tok2)
	}
	if _, ok := deployplan.LoadFIPPreview(world.dir, plan.PlanID, plan.ProjectID); !ok {
		t.Fatal("step 3 did not persist refreshed FIPPreview")
	}

	// Step 3b (T+16m, after tok2 is persisted): replaying the old expired tok1 must
	// still be strictly rejected with exit 3 and 0 VM/FIP writes.
	newProcess()
	code, out, errOut = runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--confirm-preview", tok1, "--yes")
	if code != clerrors.ExitConfirmationRequired {
		t.Fatalf("step 3b (old tok1 after tok2 refresh) exit = %d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitConfirmationRequired, out, errOut)
	}
	if vmPosts.Load() != 0 || fipPosts.Load() != 0 {
		t.Fatalf("step 3b (old tok1) sent writes: vm=%d fip=%d", vmPosts.Load(), fipPosts.Load())
	}

	// Step 4 (T+16m): confirming the refreshed token creates 1 VM and 1 FIP with ttl-vm-fip-r1.
	newProcess()
	code, out, errOut = runCLI(t, "", "--json", "deploy", "apply", plan.PlanID, "--confirm-preview", tok2, "--yes")
	if code != 0 {
		t.Fatalf("step 4 exit = %d, want 0\nstdout=%s\nstderr=%s", code, out, errOut)
	}
	if vmPosts.Load() != 1 || fipPosts.Load() != 1 {
		t.Fatalf("step 4 writes = (vm=%d, fip=%d), want (1, 1)", vmPosts.Load(), fipPosts.Load())
	}
	mu.Lock()
	gotFIPs := append([]string(nil), createdFIPs...)
	mu.Unlock()
	if len(gotFIPs) != 1 || gotFIPs[0] != "ttl-vm-fip-r1" {
		t.Fatalf("createdFIPs = %v, want [ttl-vm-fip-r1]", gotFIPs)
	}
}

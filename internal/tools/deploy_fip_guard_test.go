// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deploy"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type applyDestroyGuardCloud struct {
	*faultCloud
	mu         sync.Mutex
	detailID   string
	ifaceFIP   *provision.IfaceFloatingIP
	fipCard    *provision.FloatingIP
	fipGetErr  error
	deleteFIPs int
	createFIPs int
	createVMs  int
}

func (c *applyDestroyGuardCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.mu.Lock()
	c.createVMs++
	c.mu.Unlock()
	return c.faultCloud.CreateVM(ctx, req)
}

func (c *applyDestroyGuardCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.mu.Lock()
	c.createFIPs++
	c.mu.Unlock()
	return c.faultCloud.CreateFloatingIP(ctx, req)
}

func (c *applyDestroyGuardCloud) DeleteFloatingIP(ctx context.Context, id, projectID string) error {
	c.mu.Lock()
	c.deleteFIPs++
	c.mu.Unlock()
	return c.faultCloud.DeleteFloatingIP(ctx, id, projectID)
}

func (c *applyDestroyGuardCloud) GetFloatingIP(_ context.Context, _ string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fipGetErr != nil {
		return nil, c.fipGetErr
	}
	if c.fipCard == nil {
		return nil, clierrors.New(clierrors.CodeNotFound, "not found", "")
	}
	cp := *c.fipCard
	return &cp, nil
}

func (c *applyDestroyGuardCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	d, err := c.faultCloud.GetVMDetail(ctx, id)
	if err != nil || d == nil {
		return d, err
	}
	c.mu.Lock()
	detailID := c.detailID
	ifaceFIP := c.ifaceFIP
	c.mu.Unlock()
	if detailID != "" {
		d.ID = detailID
	}
	if ifaceFIP != nil && len(d.Interfaces) > 0 {
		cp := *ifaceFIP
		d.Interfaces[0].FloatingIPID = cp.ID
		d.Interfaces[0].FloatingIP = &cp
	}
	return d, nil
}

// End-to-end deploy_apply -> partial -> state.json -> retry -> first destroy:
// an unconfirmed floating IP recorded by deploy_apply must persist
// FloatingIPUnconfirmed=true and VMIP="" across retries so the very first
// destroy performs 0 DELETE FIP calls and keeps the record/receipt when the
// FIP belongs to a foreign VM, carries conflicting owner refs, is on a NAT
// gateway (top-level or interface.nat_gateway), or fails GET.
func TestDeployApply_UnconfirmedFIPMarksStateAndBlocksFirstDestroy(t *testing.T) {
	prevDial := deployplan.DialSSH
	prevWait := deployplan.SSHPortWait
	t.Cleanup(func() {
		deployplan.DialSSH = prevDial
		deployplan.SSHPortWait = prevWait
	})
	deployplan.SSHPortWait = 20 * time.Millisecond

	const (
		fipID     = "00000000-0000-4000-8000-00000000f701"
		foreignVM = "00000000-0000-4000-8000-00000000b701"
		fipIP     = "203.0.113.171"
	)

	cases := []struct {
		name           string
		detailID       string
		ifaceFIP       *provision.IfaceFloatingIP
		fipCard        func(vmID string) *provision.FloatingIP
		destroyFIPCard func(vmID string) *provision.FloatingIP
		fipGetErr      error
	}{
		{
			name: "foreign_owner",
			fipCard: func(string) *provision.FloatingIP {
				return &provision.FloatingIP{
					ID:        fipID,
					IPAddress: fipIP,
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + foreignVM + `"}`),
				}
			},
		},
		{
			name: "conflicting_owner_refs",
			fipCard: func(vmID string) *provision.FloatingIP {
				return &provision.FloatingIP{
					ID:        fipID,
					IPAddress: fipIP,
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
					Interface: json.RawMessage(`{"id":"` + faultID(0x40) + `","vm_id":"` + foreignVM + `"}`),
				}
			},
		},
		{
			name: "nat_gateway",
			fipCard: func(vmID string) *provision.FloatingIP {
				return &provision.FloatingIP{
					ID:         fipID,
					IPAddress:  fipIP,
					State:      "in_use",
					VM:         json.RawMessage(`{"id":"` + vmID + `"}`),
					NATGateway: json.RawMessage(`{"id":"nat-1"}`),
				}
			},
		},
		{
			name: "interface_nat_gateway",
			fipCard: func(vmID string) *provision.FloatingIP {
				return &provision.FloatingIP{
					ID:        fipID,
					IPAddress: fipIP,
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
					Interface: json.RawMessage(`{"id":"` + faultID(0x40) + `","nat_gateway":{"id":"nat-nested"}}`),
				}
			},
		},
		{
			name:      "get_fip_error",
			fipGetErr: clierrors.New(clierrors.CodeAPIError, "502 bad gateway", ""),
		},
		{
			name:     "detail_id_mismatch_and_foreign_on_destroy",
			detailID: foreignVM,
			ifaceFIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: fipIP, State: "in_use"},
			fipCard: func(string) *provision.FloatingIP {
				return &provision.FloatingIP{
					ID:        fipID,
					IPAddress: fipIP,
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + foreignVM + `"}`),
				}
			},
		},
		{
			name:     "embedded_detaching_and_nat_on_destroy",
			ifaceFIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: fipIP, State: "detaching"},
			fipCard: func(vmID string) *provision.FloatingIP {
				return &provision.FloatingIP{
					ID:         fipID,
					IPAddress:  fipIP,
					State:      "in_use",
					VM:         json.RawMessage(`{"id":"` + vmID + `"}`),
					NATGateway: json.RawMessage(`{"id":"nat-2"}`),
				}
			},
		},
		{
			name:     "mismatched_interface_id_with_matching_vm",
			ifaceFIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: fipIP, State: "in_use"},
			fipCard: func(vmID string) *provision.FloatingIP {
				return &provision.FloatingIP{
					ID:        fipID,
					IPAddress: fipIP,
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
					Interface: json.RawMessage(`{"id":"00000000-0000-4000-8000-00000000c999"}`),
				}
			},
		},
		{
			name:     "detaching_with_matching_vm_and_interface",
			ifaceFIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: fipIP, State: "detaching"},
			fipCard: func(vmID string) *provision.FloatingIP {
				return &provision.FloatingIP{
					ID:        fipID,
					IPAddress: fipIP,
					State:     "detaching",
					VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
					Interface: json.RawMessage(`{"id":"` + faultID(0x40) + `"}`),
				}
			},
		},
		{
			name:     "conflicting_then_available_before_destroy",
			ifaceFIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: fipIP, State: "in_use"},
			fipCard: func(vmID string) *provision.FloatingIP {
				return &provision.FloatingIP{
					ID:        fipID,
					IPAddress: fipIP,
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
					Interface: json.RawMessage(`{"id":"00000000-0000-4000-8000-00000000c999"}`),
				}
			},
			destroyFIPCard: func(string) *provision.FloatingIP {
				return &provision.FloatingIP{
					ID:        fipID,
					IPAddress: fipIP,
					State:     "available",
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var dials atomic.Int32
			deployplan.DialSSH = func(context.Context, string, time.Duration) error {
				dials.Add(1)
				return nil
			}
			base := &faultCloud{}
			vmID := faultID(0x21)
			var card *provision.FloatingIP
			if tc.fipCard != nil {
				card = tc.fipCard(vmID)
			}
			cloud := &applyDestroyGuardCloud{
				faultCloud: base,
				detailID:   tc.detailID,
				ifaceFIP:   tc.ifaceFIP,
				fipCard:    card,
				fipGetErr:  tc.fipGetErr,
			}
			r, dir := faultToolsRegistryOver(t, cloud)

			plan := withOwnerSSHKey(faultPlan())
			plan.Network.FloatingIP = true
			plan.Network.AttachFIPID = fipID
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}
			base.mu.Lock()
			base.vms = append(base.vms, faultVM{ID: vmID, Name: plan.VM.Name, Status: "running", CreatedAt: time.Now()})
			base.mu.Unlock()

			// Initial deploy_apply -> partial.
			text1, isErr1 := r.handlers["deploy_apply"](context.Background(), map[string]any{
				"plan_id":   plan.PlanID,
				"vm_id":     vmID,
				"confirmed": true,
			})
			if !isErr1 {
				t.Fatalf("deploy_apply succeeded unexpectedly: %s", text1)
			}
			var m1 map[string]any
			if err := json.Unmarshal([]byte(text1), &m1); err != nil {
				t.Fatal(err)
			}
			if m1["reason"] != clierrors.CodeAPIError || m1["status"] != "partial" {
				t.Fatalf("deploy_apply answer = %s, want reason=API_ERROR status=partial", text1)
			}
			if dials.Load() != 0 {
				t.Fatalf("DialSSH called %d times, want 0", dials.Load())
			}

			sf1, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			rec1 := sf1.FindDeployment(vmID)
			if rec1 == nil || !rec1.FloatingIPUnconfirmed || rec1.VMIP != "" || rec1.FloatingIPID != fipID {
				t.Fatalf("state after first deploy_apply = %+v, want FloatingIPUnconfirmed=true, VMIP=\"\", FloatingIPID=%s", rec1, fipID)
			}

			// Retry deploy_apply -> still partial and MUST preserve FloatingIPUnconfirmed=true.
			text2, isErr2 := r.handlers["deploy_apply"](context.Background(), map[string]any{
				"plan_id":   plan.PlanID,
				"vm_id":     vmID,
				"confirmed": true,
			})
			if !isErr2 {
				t.Fatalf("retry deploy_apply succeeded unexpectedly: %s", text2)
			}
			sf2, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			rec2 := sf2.FindDeployment(vmID)
			if rec2 == nil || !rec2.FloatingIPUnconfirmed || rec2.VMIP != "" || rec2.FloatingIPID != fipID {
				t.Fatalf("state after retry deploy_apply = %+v, want FloatingIPUnconfirmed=true, VMIP=\"\", FloatingIPID=%s", rec2, fipID)
			}

			if tc.destroyFIPCard != nil {
				cloud.mu.Lock()
				cloud.fipCard = tc.destroyFIPCard(vmID)
				cloud.mu.Unlock()
			}

			// First destroy -> 0 DELETE FIP calls and preserved record/receipt.
			dText, _ := r.handlers["destroy"](context.Background(), map[string]any{
				"vm_id":     vmID,
				"confirmed": true,
			})
			cloud.mu.Lock()
			gotDeletes := cloud.deleteFIPs
			cloud.mu.Unlock()
			if gotDeletes != 0 {
				t.Fatalf("first destroy sent %d DELETE FIP calls, want 0 (answer=%s)", gotDeletes, dText)
			}
			sf3, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			rec3 := sf3.FindDeployment(vmID)
			if rec3 == nil || rec3.FloatingIPID != fipID || !rec3.FloatingIPUnconfirmed {
				t.Fatalf("state after first destroy = %+v, want preserved record with FloatingIPID=%s and FloatingIPUnconfirmed=true (answer=%s)", rec3, fipID, dText)
			}
		})
	}
}

type pendingPreviewCloud struct {
	*cancelCloud
	vmID       string
	vmName     string
	ip         string
	createVMs  atomic.Int32
	createFIPs atomic.Int32
	deleteVMs  atomic.Int32
	deleteFIPs atomic.Int32
}

func (c *pendingPreviewCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return []*provision.VM{{
		ID:                  c.vmID,
		Name:                c.vmName,
		CreationDescription: "attempt-mcp-fip-guard",
		Status:              "running",
		PublicIP:            c.ip,
		CreatedAt:           time.Now(),
	}}, nil
}

func (c *pendingPreviewCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	return &provision.VM{ID: id, Name: c.vmName, Status: "running", PublicIP: c.ip}, nil
}

func (c *pendingPreviewCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	return &provision.FloatingIP{ID: id, IPAddress: c.ip, State: "in_use", VM: json.RawMessage(`{"id":"` + c.vmID + `"}`)}, nil
}

func (c *pendingPreviewCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	return &provision.VMDetail{ID: id, Interfaces: []provision.VMInterface{{ID: "iface-1", Primary: true, State: "created"}}}, nil
}

func (c *pendingPreviewCloud) CreateVM(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
	c.createVMs.Add(1)
	return nil, errors.New("unexpected CreateVM")
}

func (c *pendingPreviewCloud) CreateFloatingIP(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.createFIPs.Add(1)
	return nil, errors.New("unexpected CreateFloatingIP")
}

func (c *pendingPreviewCloud) DeleteVMInProject(context.Context, string, string) error {
	c.deleteVMs.Add(1)
	return errors.New("unexpected DeleteVM")
}

func (c *pendingPreviewCloud) DeleteFloatingIP(context.Context, string, string) error {
	c.deleteFIPs.Add(1)
	return errors.New("unexpected DeleteFloatingIP")
}

// MCP deploy preview for a reconciled PendingEngineDeployAttempt with a
// populated IP must skip TCP 22 (ReachSSH), return a preview without error,
// perform 0 creates/deletes, and leave state.json and its receipt unchanged.
func TestMCPDeploy_ReconciledPendingAttemptPreviewZeroTCP22AndReadOnly(t *testing.T) {
	const (
		vmID  = "00000000-0000-4000-8000-00000000a703"
		fipID = "00000000-0000-4000-8000-00000000f703"
		ip    = "203.0.113.234"
	)
	dir := t.TempDir()
	compose := writeTestCompose(t)
	tmpEng := &engine.Engine{
		Config:   config.Config{ProjectID: faultProject, Region: faultZone, ImageID: faultImage, KeyID: "k", Secret: "s", ComposeFile: compose},
		StateDir: dir,
	}
	preview, perr := tmpEng.DeployPreview(context.Background(), "")
	if perr != nil {
		t.Fatal(perr)
	}
	vmName := preview.Name
	sf := &state.File{Version: state.CurrentVersion}
	sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
		Description:  "attempt-mcp-fip-guard",
		ProjectID:    faultProject,
		VMName:       vmName,
		FloatingIPID: fipID,
		FloatingIP:   ip,
		Region:       faultZone,
		SSHUser:      "ubuntu",
		ComposePath:  compose,
		ComposeHash:  "old-hash",
		StartedAt:    time.Now().Add(-time.Minute),
	}, tmpEng.Maker())
	statePath := state.DefaultPath(dir)
	if err := state.Write(statePath, sf); err != nil {
		t.Fatal(err)
	}
	beforeBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}

	cloud := &pendingPreviewCloud{
		cancelCloud: &cancelCloud{cancel: func() {}},
		vmID:        vmID,
		vmName:      vmName,
		ip:          ip,
	}
	var tcpProbes atomic.Int32
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config:   config.Config{ProjectID: faultProject, Region: faultZone, ImageID: faultImage, KeyID: "k", Secret: "s", ComposeFile: compose},
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			StateDir: dir,
			SSHDial: func(context.Context, string) error {
				tcpProbes.Add(1)
				return nil
			},
		}, nil
	})
	r.SetStateDir(dir)

	text, _ := r.handlers["deploy"](context.Background(), map[string]any{})
	var ans map[string]any
	if err := json.Unmarshal([]byte(text), &ans); err != nil {
		t.Fatalf("deploy preview invalid JSON: %s (%v)", text, err)
	}
	if ans["status"] != "confirmation_required" || ans["update"] != true || ans["vm_id"] != vmID {
		t.Fatalf("deploy preview = %s, want confirmation_required update for %s", text, vmID)
	}
	if _, hasReach := ans["ssh_reachable"]; hasReach {
		t.Fatalf("creating preview must not report ssh_reachable: %s", text)
	}
	if tcpProbes.Load() != 0 {
		t.Fatalf("MCP preview dialed TCP 22 %d times, want 0", tcpProbes.Load())
	}
	if cloud.createVMs.Load() != 0 || cloud.createFIPs.Load() != 0 || cloud.deleteVMs.Load() != 0 || cloud.deleteFIPs.Load() != 0 {
		t.Fatalf("MCP preview mutated cloud: createVM=%d createFIP=%d deleteVM=%d deleteFIP=%d",
			cloud.createVMs.Load(), cloud.createFIPs.Load(), cloud.deleteVMs.Load(), cloud.deleteFIPs.Load())
	}
	afterBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterBytes) != string(beforeBytes) {
		t.Fatalf("state.json mutated during MCP preview:\nbefore=%s\nafter=%s", beforeBytes, afterBytes)
	}
}

type mcpBudgetFIPCloud struct {
	*faultCloud
	beforeFIP         func(context.Context) error
	vmReads, fipReads atomic.Int32
	fipState          string
	embeddedState     string
	useCustomEmbed    bool
	hideVMUntilCreate bool
	fipID             string
	vmID              string
	ifaceID           string
	ip                string
	createFIPs        atomic.Int32
	createVMs         atomic.Int32
	deleteFIPs        atomic.Int32
	destroyGets       atomic.Int32
	inDestroy         atomic.Bool
	vmDeleted         atomic.Bool
}

func (c *mcpBudgetFIPCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.createVMs.Add(1)
	vm, err := c.faultCloud.CreateVM(ctx, req)
	if err == nil && vm != nil && c.hideVMUntilCreate {
		c.vmID = vm.ID
	}
	return vm, err
}

func (c *mcpBudgetFIPCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.createFIPs.Add(1)
	fip, err := c.faultCloud.CreateFloatingIP(ctx, req)
	if err == nil && fip != nil && c.hideVMUntilCreate {
		c.fipID = fip.ID
		fip.IPAddress = c.ip
	}
	return fip, err
}

func (c *mcpBudgetFIPCloud) DeleteFloatingIP(ctx context.Context, id, projectID string) error {
	c.deleteFIPs.Add(1)
	return c.faultCloud.DeleteFloatingIP(ctx, id, projectID)
}

func (c *mcpBudgetFIPCloud) DeleteVMInProject(context.Context, string, string) error {
	c.vmDeleted.Store(true)
	return nil
}

func (c *mcpBudgetFIPCloud) DeleteVM(context.Context, string) error {
	c.vmDeleted.Store(true)
	return nil
}

func (c *mcpBudgetFIPCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	if c.vmDeleted.Load() || (c.hideVMUntilCreate && c.createVMs.Load() == 0) {
		return nil, nil
	}
	return []*provision.VM{{ID: c.vmID, Name: "evo-app", Status: "active", CreatedAt: time.Now()}}, nil
}

func (c *mcpBudgetFIPCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	if c.vmDeleted.Load() {
		return nil, clierrors.New(clierrors.CodeVMNotFound, "gone", "")
	}
	return &provision.VM{ID: id, Name: "evo-app", Status: "active", CreatedAt: time.Now()}, nil
}

func (c *mcpBudgetFIPCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	if c.vmDeleted.Load() {
		return nil, clierrors.New(clierrors.CodeVMNotFound, "gone", "")
	}
	c.vmReads.Add(1)
	embedState := c.fipState
	if c.useCustomEmbed {
		embedState = c.embeddedState
	}
	return &provision.VMDetail{
		ID:    id,
		Name:  "evo-app",
		State: "running",
		Interfaces: []provision.VMInterface{{
			ID:           c.ifaceID,
			Primary:      true,
			State:        "created",
			FloatingIPID: c.fipID,
			FloatingIP:   &provision.IfaceFloatingIP{ID: c.fipID, IPAddress: c.ip, State: embedState},
		}},
	}, nil
}

func (c *mcpBudgetFIPCloud) GetFloatingIP(ctx context.Context, _ string) (*provision.FloatingIP, error) {
	if c.beforeFIP != nil {
		if err := c.beforeFIP(ctx); err != nil {
			return nil, err
		}
	}
	c.fipReads.Add(1)
	if c.inDestroy.Load() {
		c.destroyGets.Add(1)
	}
	return &provision.FloatingIP{
		ID:        c.fipID,
		IPAddress: c.ip,
		State:     c.fipState,
		VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
		Interface: json.RawMessage(`{"id":"` + c.ifaceID + `"}`),
	}, nil
}

type countingMCPDeployer struct {
	faultDeployer
	beforeSSH  func()
	connects   atomic.Int32
	uploads    atomic.Int32
	connectErr error
}

func (d *countingMCPDeployer) Connect(ctx context.Context, host string, port int, user string, keyPEM []byte, hostKeyFP string) error {
	if d.beforeSSH != nil {
		d.beforeSSH()
	}
	d.connects.Add(1)
	if d.connectErr != nil {
		return d.connectErr
	}
	return d.faultDeployer.Connect(ctx, host, port, user, keyPEM, hostKeyFP)
}

func (d *countingMCPDeployer) Upload(ctx context.Context, files []deploy.FileEntry) error {
	d.uploads.Add(1)
	return d.faultDeployer.Upload(ctx, files)
}

// MCP deploy under scaled 45s call budget (50ms poll, 600ms settle, 450ms call
// budget) must return definitive API_ERROR/partial on steady detaching (never
// looping in status=deploying) and succeed to SSH on steady confirmed down.
func TestMCPDeploy_SteadyDetachingAndSteadyDownWithinCallBudget(t *testing.T) {
	const (
		vmID    = "00000000-0000-4000-8000-00000000a706"
		fipID   = "00000000-0000-4000-8000-00000000f706"
		ifaceID = "00000000-0000-4000-8000-00000000c706"
		ip      = "203.0.113.176"
	)
	const (
		scaledPoll   = 50 * time.Millisecond  // 5s / 100
		scaledSettle = 600 * time.Millisecond // 60s / 100
		scaledBudget = 450 * time.Millisecond // 45s / 100
	)

	// Keep the full sequence and scaled timeouts. Only the polling and
	// stage timers advance time here, not a loaded runner or a slow disk.
	run := func(name string, check func(*testing.T)) {
		t.Run(name, func(t *testing.T) { synctest.Test(t, check) })
	}
	checkReads := func(t *testing.T, c *mcpBudgetFIPCloud) {
		t.Helper()
		if c.fipReads.Load() < 3 || c.vmReads.Load() < 3 {
			t.Errorf("need three clean VM and IP observations, got %d and %d", c.vmReads.Load(), c.fipReads.Load())
		}
	}
	runCaseWithOpts := func(t *testing.T, fipState string, useCustomEmbed bool, embeddedState string, vmIP string, unconfirmed bool) (*Registry, map[string]any, bool, *mcpBudgetFIPCloud, *countingMCPDeployer, string) {
		t.Helper()
		faultToolsIsolate(t)
		dir := t.TempDir()
		compose := writeTestCompose(t)
		cloud := &mcpBudgetFIPCloud{
			faultCloud:     &faultCloud{},
			fipState:       fipState,
			embeddedState:  embeddedState,
			useCustomEmbed: useCustomEmbed,
			fipID:          fipID,
			vmID:           vmID,
			ifaceID:        ifaceID,
			ip:             ip,
		}
		dep := &countingMCPDeployer{beforeSSH: func() { checkReads(t, cloud) }}
		timings := faultToolsTimings()
		timings.FIPPollInterval = scaledPoll
		timings.FIPSettleTimeout = scaledSettle

		r := New(func(map[string]any) (*engine.Engine, error) {
			var buf bytes.Buffer
			return &engine.Engine{
				Config: config.Config{
					ProjectID:   faultProject,
					Region:      faultZone,
					ImageID:     faultImage,
					Flavor:      "low-1-1",
					KeyID:       "k",
					Secret:      "s",
					ComposeFile: compose,
				},
				Auth:      staticToken{},
				Cloud:     cloud,
				Deployer:  dep,
				Probe:     noopToolsProbe,
				Printer:   output.NewWithWriter(&buf, output.ModeText, false),
				StateDir:  dir,
				SSHKeyPEM: []byte("fake-key"),
				SSHPubKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
				Timings:   timings,
			}, nil
		})
		r.SetStateDir(dir)
		r.SetCallBudget(scaledBudget)

		sf := &state.File{Version: state.CurrentVersion}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID:                    vmID,
			VMID:                  vmID,
			VMName:                "evo-app",
			VMIP:                  vmIP,
			FloatingIPID:          fipID,
			FloatingIPUnconfirmed: unconfirmed,
			ProjectID:             faultProject,
			Region:                faultZone,
			SSHUser:               "ubuntu",
			Status:                "provisioned",
			ComposePath:           compose,
			ComposeHash:           "old-hash",
		})
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		text, isErr := r.handlers["deploy"](context.Background(), map[string]any{"confirmed": true})
		var ans map[string]any
		if err := json.Unmarshal([]byte(text), &ans); err != nil {
			t.Fatalf("deploy invalid JSON: %s (%v)", text, err)
		}
		return r, ans, isErr, cloud, dep, dir
	}
	runCase := func(t *testing.T, fipState string, vmIP string) (map[string]any, bool, *mcpBudgetFIPCloud, *countingMCPDeployer, string) {
		_, ans, isErr, cloud, dep, dir := runCaseWithOpts(t, fipState, false, "", vmIP, true)
		return ans, isErr, cloud, dep, dir
	}

	run("steady_detaching_returns_definitive_api_error_partial", func(t *testing.T) {
		ans, isErr, cloud, dep, dir := runCase(t, "detaching", "")
		if !isErr || ans["reason"] != clierrors.CodeAPIError || ans["status"] != "partial" {
			t.Fatalf("steady detaching MCP answer = %v (isErr=%v), want isErr=true reason=API_ERROR status=partial (not deploying loop)", ans, isErr)
		}
		if dep.connects.Load() != 0 || dep.uploads.Load() != 0 || cloud.createVMs.Load() != 0 || cloud.createFIPs.Load() != 0 {
			t.Fatalf("side effects connects=%d uploads=%d createVM=%d createFIP=%d, want all 0",
				dep.connects.Load(), dep.uploads.Load(), cloud.createVMs.Load(), cloud.createFIPs.Load())
		}
		sf, err := state.Read(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		rec := sf.FindDeployment(vmID)
		if rec == nil || !rec.FloatingIPUnconfirmed || rec.VMIP != "" || rec.FloatingIPID != fipID {
			t.Fatalf("state = %+v, want FloatingIPUnconfirmed=true, VMIP=\"\", FloatingIPID=%s", rec, fipID)
		}
	})

	run("steady_confirmed_down_reaches_ssh_and_succeeds", func(t *testing.T) {
		ans, isErr, cloud, dep, dir := runCase(t, "down", ip)
		if isErr || ans["status"] != "ok" {
			t.Fatalf("steady confirmed down MCP answer failed: %v", ans)
		}
		if dep.connects.Load() == 0 || dep.uploads.Load() == 0 {
			t.Fatalf("steady confirmed down did not reach SSH: connects=%d uploads=%d", dep.connects.Load(), dep.uploads.Load())
		}
		if cloud.createVMs.Load() != 0 || cloud.createFIPs.Load() != 0 {
			t.Fatalf("unexpected creates: createVM=%d createFIP=%d", cloud.createVMs.Load(), cloud.createFIPs.Load())
		}
		sf, err := state.Read(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		rec := sf.FindDeployment(vmID)
		if rec == nil || rec.FloatingIPUnconfirmed || rec.VMIP != ip || rec.FloatingIPID != fipID {
			t.Fatalf("state after accepted down deploy = %+v, want FloatingIPUnconfirmed=false VMIP=%s FloatingIPID=%s", rec, ip, fipID)
		}
	})

	for _, startVMIP := range []string{"", ip} {
		label := "empty_vm_ip"
		if startVMIP != "" {
			label = "populated_vm_ip"
		}
		run("steady_confirmed_down_empty_embedded_state/"+label, func(t *testing.T) {
			_, ans, isErr, cloud, dep, dir := runCaseWithOpts(t, "down", true, "", startVMIP, true)
			if isErr || ans["status"] != "ok" {
				t.Fatalf("steady confirmed down with empty embedded state failed: %v", ans)
			}
			if ans["status"] == "deploying" {
				t.Fatalf("steady confirmed down with empty embedded state looped in deploying: %v", ans)
			}
			if dep.connects.Load() == 0 || dep.uploads.Load() == 0 {
				t.Fatalf("steady confirmed down with empty embedded state did not reach SSH: connects=%d uploads=%d", dep.connects.Load(), dep.uploads.Load())
			}
			if cloud.createVMs.Load() != 0 || cloud.createFIPs.Load() != 0 {
				t.Fatalf("unexpected creates: createVM=%d createFIP=%d", cloud.createVMs.Load(), cloud.createFIPs.Load())
			}
			sf, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			rec := sf.FindDeployment(vmID)
			if rec == nil || rec.FloatingIPUnconfirmed || rec.VMIP != ip || rec.FloatingIPID != fipID {
				t.Fatalf("state after accepted down deploy = %+v, want FloatingIPUnconfirmed=false VMIP=%s FloatingIPID=%s", rec, ip, fipID)
			}
		})

		run("steady_confirmed_down_clears_unconfirmed_at_ssh_step/"+label, func(t *testing.T) {
			faultToolsIsolate(t)
			dir := t.TempDir()
			compose := writeTestCompose(t)
			cloud := &mcpBudgetFIPCloud{
				faultCloud:     &faultCloud{},
				fipState:       "down",
				embeddedState:  "",
				useCustomEmbed: true,
				fipID:          fipID,
				vmID:           vmID,
				ifaceID:        ifaceID,
				ip:             ip,
			}
			dep := &countingMCPDeployer{
				beforeSSH:  func() { checkReads(t, cloud) },
				connectErr: clierrors.New(clierrors.CodeSSHAuthFailed, "auth refused", ""),
			}
			timings := faultToolsTimings()
			timings.FIPPollInterval = scaledPoll
			timings.FIPSettleTimeout = scaledSettle

			r := New(func(map[string]any) (*engine.Engine, error) {
				var buf bytes.Buffer
				return &engine.Engine{
					Config: config.Config{
						ProjectID:   faultProject,
						Region:      faultZone,
						ImageID:     faultImage,
						Flavor:      "low-1-1",
						KeyID:       "k",
						Secret:      "s",
						ComposeFile: compose,
					},
					Auth:      staticToken{},
					Cloud:     cloud,
					Deployer:  dep,
					Probe:     noopToolsProbe,
					Printer:   output.NewWithWriter(&buf, output.ModeText, false),
					StateDir:  dir,
					SSHKeyPEM: []byte("fake-key"),
					SSHPubKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
					Timings:   timings,
				}, nil
			})
			r.SetStateDir(dir)
			r.SetCallBudget(scaledBudget)

			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:                    vmID,
				VMID:                  vmID,
				VMName:                "evo-app",
				VMIP:                  startVMIP,
				FloatingIPID:          fipID,
				FloatingIPUnconfirmed: true,
				ProjectID:             faultProject,
				Region:                faultZone,
				SSHUser:               "ubuntu",
				Status:                "provisioned",
				ComposePath:           compose,
				ComposeHash:           "old-hash",
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			text, isErr := r.handlers["deploy"](context.Background(), map[string]any{"confirmed": true})
			if !isErr {
				t.Fatalf("deploy unexpectedly succeeded despite SSH auth failure: %s", text)
			}
			if dep.connects.Load() == 0 {
				t.Fatalf("deploy with accepted down did not reach SSH step")
			}
			sfAfter, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			rec := sfAfter.FindDeployment(vmID)
			if rec == nil || rec.FloatingIPUnconfirmed || rec.VMIP != ip || rec.FloatingIPID != fipID {
				t.Fatalf("state after accepted down reached SSH step = %+v, want FloatingIPUnconfirmed=false VMIP=%s FloatingIPID=%s", rec, ip, fipID)
			}
		})
	}

	for _, mode := range []string{"fresh", "adopt_same_vm"} {
		run("provision_steady_confirmed_down_within_call_budget/"+mode, func(t *testing.T) {
			faultToolsIsolate(t)
			dir := t.TempDir()
			cloud := &mcpBudgetFIPCloud{
				faultCloud:     &faultCloud{},
				fipState:       "down",
				embeddedState:  "",
				useCustomEmbed: true,
				fipID:          fipID,
				vmID:           vmID,
				ifaceID:        ifaceID,
				ip:             ip,
			}
			cloud.faultCloud.vms = []faultVM{}
			timings := faultToolsTimings()
			timings.FIPPollInterval = scaledPoll
			timings.FIPSettleTimeout = scaledSettle

			r := New(func(map[string]any) (*engine.Engine, error) {
				var buf bytes.Buffer
				return &engine.Engine{
					Config: config.Config{
						ProjectID: faultProject,
						Region:    faultZone,
						ImageID:   faultImage,
						Flavor:    "low-1-1",
						KeyID:     "k",
						Secret:    "s",
					},
					Auth:      staticToken{},
					Cloud:     cloud,
					Printer:   output.NewWithWriter(&buf, output.ModeText, false),
					StateDir:  dir,
					SSHKeyPEM: []byte("fake-key"),
					SSHPubKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
					Timings:   timings,
				}, nil
			})
			r.SetStateDir(dir)
			r.SetCallBudget(scaledBudget)

			args := map[string]any{"name": "evo-app", "confirmed": true}
			if mode == "adopt_same_vm" {
				sf := &state.File{Version: state.CurrentVersion}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:                    vmID,
					VMID:                  vmID,
					VMName:                "evo-app",
					VMIP:                  "",
					FloatingIPID:          fipID,
					FloatingIPUnconfirmed: true,
					Source:                state.SourceProvision,
					ProjectID:             faultProject,
					Region:                faultZone,
					SSHUser:               "user1",
					Status:                "creating",
				})
				if err := state.Write(state.DefaultPath(dir), sf); err != nil {
					t.Fatal(err)
				}
				args["vm_id"] = vmID
			} else {
				cloud.hideVMUntilCreate = true
			}

			text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), args)
			if isErr {
				t.Fatalf("provision with steady confirmed down failed: %s", text)
			}
			var ans map[string]any
			if err := json.Unmarshal([]byte(text), &ans); err != nil {
				t.Fatalf("provision invalid JSON: %s (%v)", text, err)
			}
			if ans["status"] != "ok" {
				t.Fatalf("provision with steady confirmed down = %v, want status=ok (no infinite creating loop)", ans)
			}
			checkReads(t, cloud)
			wantVMID := cloud.vmID
			if ans["vm_id"] != wantVMID || ans["vm_ip"] != ip {
				t.Fatalf("provision answer = %v, want vm_id=%s vm_ip=%s", ans, wantVMID, ip)
			}
			if mode == "adopt_same_vm" {
				if cloud.createVMs.Load() != 0 || cloud.createFIPs.Load() != 0 {
					t.Fatalf("adopted provision created extra resources: vms=%d fips=%d", cloud.createVMs.Load(), cloud.createFIPs.Load())
				}
			} else {
				if cloud.createVMs.Load() != 1 || cloud.createFIPs.Load() != 1 {
					t.Fatalf("fresh provision creates = (vms:%d fips:%d), want (1, 1)", cloud.createVMs.Load(), cloud.createFIPs.Load())
				}
			}
			sfAfter, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			rec := sfAfter.FindDeployment(wantVMID)
			if rec == nil || rec.FloatingIPUnconfirmed || rec.VMIP != ip || rec.FloatingIPID != cloud.fipID || rec.Status != "running" {
				t.Fatalf("state after provision with accepted down = %+v, want running FloatingIPUnconfirmed=false VMIP=%s FloatingIPID=%s", rec, ip, cloud.fipID)
			}
		})
	}

	run("existing_provisioned_trusted_detaching_marks_unconfirmed_and_blocks_destroy", func(t *testing.T) {
		r, ans, isErr, cloud, dep, dir := runCaseWithOpts(t, "detaching", false, "", ip, false)
		if !isErr || ans["reason"] != clierrors.CodeAPIError || ans["status"] != "partial" {
			t.Fatalf("detaching MCP answer = %v (isErr=%v), want isErr=true reason=API_ERROR status=partial", ans, isErr)
		}
		if dep.connects.Load() != 0 || dep.uploads.Load() != 0 || cloud.createVMs.Load() != 0 || cloud.createFIPs.Load() != 0 {
			t.Fatalf("side effects connects=%d uploads=%d createVM=%d createFIP=%d, want all 0",
				dep.connects.Load(), dep.uploads.Load(), cloud.createVMs.Load(), cloud.createFIPs.Load())
		}
		sf, err := state.Read(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		rec := sf.FindDeployment(vmID)
		if rec == nil || rec.VMIP != "" || rec.FloatingIPID != fipID || !rec.FloatingIPUnconfirmed {
			t.Fatalf("state after MCP detaching = %+v, want VMIP=\"\", FloatingIPID=%s, FloatingIPUnconfirmed=true", rec, fipID)
		}
		cloud.inDestroy.Store(true)
		dText, _ := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
		var dAns map[string]any
		if err := json.Unmarshal([]byte(dText), &dAns); err != nil {
			t.Fatalf("destroy invalid JSON: %s (%v)", dText, err)
		}
		if cloud.destroyGets.Load() < 1 {
			t.Fatalf("destroy expected control GET >= 1, got %d (answer=%s)", cloud.destroyGets.Load(), dText)
		}
		if cloud.deleteFIPs.Load() != 0 {
			t.Fatalf("destroy sent %d DELETE FIP calls, want 0 (answer=%s)", cloud.deleteFIPs.Load(), dText)
		}
		if dAns["cleanup_pending"] != true {
			t.Fatalf("destroy answer = %s, want cleanup_pending=true", dText)
		}
	})
	// An actual blocked request must still be cut by the real call budget.
	// Start the clock after setup and keep an independent outer deadline.
	t.Run("blocked_card_read", func(t *testing.T) {
		r := New(nil)
		r.SetCallBudget(scaledBudget)
		var started atomic.Bool
		c := &mcpBudgetFIPCloud{faultCloud: &faultCloud{}, vmID: vmID, fipID: fipID, ifaceID: ifaceID, ip: ip, fipState: "down"}
		dep := &countingMCPDeployer{}
		e := engine.Engine{Cloud: c, Deployer: dep, Auth: staticToken{}, Timings: faultToolsTimings(), Printer: output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false)}
		rec := &state.DeploymentRecord{VMID: vmID, FloatingIPID: fipID, FloatingIPUnconfirmed: true}
		watch, stop := context.WithTimeout(t.Context(), scaledBudget+readsPastBudget)
		defer stop()
		call := r.withCallStart(watch)
		until := call.Value(callUntilKey{}).(time.Time)
		c.beforeFIP = func(ctx context.Context) error {
			started.Store(true)
			if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(until) {
				t.Errorf("card read deadline %v, want %v", deadline, until)
			}
			<-ctx.Done()
			return ctx.Err()
		}
		ctx, cancel := callEndCtx(call)
		defer cancel()
		err := e.VerifyDeployFloatingIP(ctx, rec)
		if !started.Load() || !errors.Is(err, context.DeadlineExceeded) || watch.Err() != nil || dep.connects.Load() != 0 || dep.uploads.Load() != 0 {
			t.Fatalf("read started %v, result %v, caller %v, SSH %d/%d", started.Load(), err, watch.Err(), dep.connects.Load(), dep.uploads.Load())
		}
	})
}

// Matrix test covering external_ip=true/false x running/stopped x confirmed/foreign
// owner in deploy_apply (including retry and first destroy). Unconfirmed or foreign
// floating IPs must never be saved as trusted regardless of external_ip, and first
// destroy must send 0 DELETE FIP for every private/unconfirmed/foreign case.
func TestDeployApply_ExternalIPAndPowerStateOwnershipMatrix(t *testing.T) {
	prevDial := deployplan.DialSSH
	prevWait := deployplan.SSHPortWait
	t.Cleanup(func() {
		deployplan.DialSSH = prevDial
		deployplan.SSHPortWait = prevWait
	})
	deployplan.SSHPortWait = 20 * time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return nil }

	const (
		fipID     = "00000000-0000-4000-8000-00000000f720"
		foreignVM = "00000000-0000-4000-8000-00000000b720"
		fipIP     = "203.0.113.182"
	)

	for _, externalIP := range []bool{true, false} {
		for _, vmState := range []string{"running", "stopped"} {
			for _, foreignOwner := range []bool{false, true} {
				name := "external_ip="
				if externalIP {
					name += "true"
				} else {
					name += "false"
				}
				name += "/" + vmState + "/"
				if foreignOwner {
					name += "foreign"
				} else {
					name += "confirmed"
				}
				t.Run(name, func(t *testing.T) {
					base := &faultCloud{}
					vmID := faultID(0x28)
					ownerVM := vmID
					if foreignOwner {
						ownerVM = foreignVM
					}
					cloud := &applyDestroyGuardCloud{
						faultCloud: base,
						ifaceFIP:   &provision.IfaceFloatingIP{ID: fipID, IPAddress: fipIP, State: "in_use"},
						fipCard: &provision.FloatingIP{
							ID:        fipID,
							IPAddress: fipIP,
							State:     "in_use",
							VM:        json.RawMessage(`{"id":"` + ownerVM + `"}`),
							Interface: json.RawMessage(`{"id":"` + faultID(0x40) + `"}`),
						},
					}
					r, dir := faultToolsRegistryOver(t, cloud)

					plan := withOwnerSSHKey(faultPlan())
					plan.Network.FloatingIP = externalIP
					if externalIP {
						plan.Network.AttachFIPID = fipID
					}
					if err := deployplan.Save(dir, plan); err != nil {
						t.Fatal(err)
					}
					base.mu.Lock()
					base.vms = append(base.vms, faultVM{ID: vmID, Name: plan.VM.Name, Status: vmState, CreatedAt: time.Now()})
					base.mu.Unlock()

					// First deploy_apply.
					text1, isErr1 := r.handlers["deploy_apply"](context.Background(), map[string]any{
						"plan_id":   plan.PlanID,
						"vm_id":     vmID,
						"confirmed": true,
					})
					sf1, err := state.Read(state.DefaultPath(dir))
					if err != nil {
						t.Fatal(err)
					}
					rec1 := sf1.FindDeployment(vmID)
					if rec1 == nil {
						t.Fatalf("missing state record after deploy_apply (%s)", text1)
					}

					// Only external_ip=true + running + confirmed owner confirms the FIP.
					wantConfirmedFIP := externalIP && vmState == "running" && !foreignOwner
					if wantConfirmedFIP {
						if isErr1 || rec1.VMIP != fipIP || rec1.FloatingIPID != fipID || rec1.FloatingIPUnconfirmed {
							t.Fatalf("confirmed case: isErr=%v rec=%+v text=%s", isErr1, rec1, text1)
						}
						return
					}

					if !externalIP {
						if rec1.VMIP != "" || rec1.FloatingIPID != "" || rec1.FloatingIPUnconfirmed {
							t.Fatalf("external_ip=false must not adopt FIP as trusted: rec=%+v text=%s", rec1, text1)
						}
					} else {
						// external_ip=true and either stopped or foreign -> unconfirmed, empty VMIP.
						if rec1.VMIP != "" || rec1.FloatingIPID != fipID || !rec1.FloatingIPUnconfirmed {
							t.Fatalf("unconfirmed external_ip=true case: rec=%+v text=%s", rec1, text1)
						}
					}

					// Retry deploy_apply when plan stays on disk (stopped or partial).
					if vmState == "stopped" || (externalIP && foreignOwner) {
						_, _ = r.handlers["deploy_apply"](context.Background(), map[string]any{
							"plan_id":   plan.PlanID,
							"vm_id":     vmID,
							"confirmed": true,
						})
						sf2, err := state.Read(state.DefaultPath(dir))
						if err != nil {
							t.Fatal(err)
						}
						rec2 := sf2.FindDeployment(vmID)
						if rec2 == nil {
							t.Fatalf("missing state record after retry deploy_apply")
						}
						if !externalIP {
							if rec2.VMIP != "" || rec2.FloatingIPID != "" {
								t.Fatalf("retry external_ip=false adopted FIP: %+v", rec2)
							}
						} else if rec2.VMIP != "" || rec2.FloatingIPID != fipID || !rec2.FloatingIPUnconfirmed {
							t.Fatalf("retry external_ip=true lost unconfirmed guard: %+v", rec2)
						}
					}

					// First destroy: must send 0 DELETE FIP for private or foreign/unconfirmed cases.
					if !externalIP || foreignOwner {
						dText, _ := r.handlers["destroy"](context.Background(), map[string]any{
							"vm_id":     vmID,
							"confirmed": true,
						})
						cloud.mu.Lock()
						gotDeletes := cloud.deleteFIPs
						cloud.mu.Unlock()
						if gotDeletes != 0 {
							t.Fatalf("first destroy sent %d DELETE FIP calls, want 0 (answer=%s)", gotDeletes, dText)
						}
					}
				})
			}
		}
	}
}

func TestProvisionNoPublicIP_APIErrorAndHonestFIPNote(t *testing.T) {
	const (
		vmID  = "00000000-0000-4000-8000-00000000aa01"
		fipID = "00000000-0000-4000-8000-00000000bb01"
	)
	errs := []struct {
		name string
		err  error
	}{
		{"vm_provision_failed_normalized", clierrors.New(clierrors.CodeVMProvisionFailed, "unconfirmed", "")},
		{"not_found_put404_normalized", clierrors.New(clierrors.CodeNotFound, "PUT 404", "")},
		{"plain_error_normalized", errors.New("attach failed")},
	}
	for _, lang := range []string{i18n.EN, i18n.RU} {
		for _, cli := range []bool{false, true} {
			for _, tc := range errs {
				t.Run(lang+"/"+map[bool]string{true: "cli", false: "mcp"}[cli]+"/"+tc.name, func(t *testing.T) {
					prevLang := i18n.Lang()
					t.Cleanup(func() { i18n.SetLang(prevLang) })
					t.Setenv("EVO_LANG", lang)
					i18n.SetLang(lang)

					raw := provisionNoPublicIP(cli, map[string]any{"vm_id": vmID}, vmID, fipID, tc.err)
					m := faultJSON(t, raw)
					if m["reason"] != clierrors.CodeAPIError {
						t.Fatalf("reason = %v, want %s (%s)", m["reason"], clierrors.CodeAPIError, raw)
					}
					if m["status"] != "partial" || m["vm_ip"] != "" || m["floating_ip_id"] != fipID {
						t.Fatalf("fields = %v, want status=partial vm_ip=\"\" floating_ip_id=%s", m, fipID)
					}
					msg, _ := m["message"].(string)
					errText, _ := m["error"].(string)
					for _, forbidden := range []string{
						"deleting the VM releases it",
						"destroy of the VM releases it",
						"При удалении ВМ evo освобождает этот адрес",
						"has no public IP",
						"Подключить публичный IP не удалось",
					} {
						if strings.Contains(msg, forbidden) {
							t.Fatalf("provisionNoPublicIP used misleading wording (%q): %s", forbidden, msg)
						}
					}
					if lang == "ru" {
						if !strings.Contains(msg, "привязку публичного IP к ней не удалось подтвердить") ||
							!strings.Contains(msg, "перепроверит принадлежность адреса") ||
							!strings.Contains(msg, "ручной проверки") ||
							!strings.Contains(errText, "привязка не подтверждена") {
							t.Fatalf("RU answer missing honest unconfirmed FIP wording: msg=%q err=%q", msg, errText)
						}
					} else {
						if !strings.Contains(msg, "public IP attachment could not be confirmed") ||
							!strings.Contains(msg, "re-verify ownership in the cloud") ||
							!strings.Contains(msg, "manual review") ||
							!strings.Contains(errText, "attachment is unconfirmed") {
							t.Fatalf("EN answer missing honest unconfirmed FIP wording: msg=%q err=%q", msg, errText)
						}
					}
					if cli {
						if strings.Contains(raw, "vm_list") {
							t.Fatalf("CLI provisionNoPublicIP leaked MCP tool name vm_list: %s", raw)
						}
					}
				})
			}

			// Empty or whitespace-only floating_ip_id must be omitted from
			// the partial response, and surrounding whitespace must be trimmed.
			t.Run(lang+"/"+map[bool]string{true: "cli", false: "mcp"}[cli]+"/empty_and_whitespace_fip_id_omitted", func(t *testing.T) {
				prevLang := i18n.Lang()
				t.Cleanup(func() { i18n.SetLang(prevLang) })
				t.Setenv("EVO_LANG", lang)
				i18n.SetLang(lang)

				for _, emptyID := range []string{"", "   \t  "} {
					raw := provisionNoPublicIP(cli, map[string]any{"vm_id": vmID, "floating_ip_id": ""}, vmID, emptyID, errors.New("attach failed"))
					m := faultJSON(t, raw)
					if m["reason"] != clierrors.CodeAPIError || m["status"] != "partial" {
						t.Fatalf("empty fipID=%q: want API_ERROR/partial, got %s", emptyID, raw)
					}
					if _, exists := m["floating_ip_id"]; exists {
						t.Fatalf("empty fipID=%q: floating_ip_id must be omitted, got %s", emptyID, raw)
					}
				}
				rawTrim := provisionNoPublicIP(cli, map[string]any{"vm_id": vmID}, vmID, "  "+fipID+"\t", errors.New("attach failed"))
				mTrim := faultJSON(t, rawTrim)
				if mTrim["floating_ip_id"] != fipID {
					t.Fatalf("trimmed floating_ip_id = %v, want %q (%s)", mTrim["floating_ip_id"], fipID, rawTrim)
				}
			})
		}
	}
}

func TestDestroyTargetPreview_UnconfirmedFIPConditionalReverifyAndConsistentRule(t *testing.T) {
	const (
		vmID  = "00000000-0000-4000-8000-00000000aa02"
		fipID = "00000000-0000-4000-8000-00000000bb02"
	)
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			prevLang := i18n.Lang()
			t.Cleanup(func() { i18n.SetLang(prevLang) })
			t.Setenv("EVO_LANG", lang)
			i18n.SetLang(lang)

			rec := &state.DeploymentRecord{
				VMID:                  vmID,
				FloatingIPID:          fipID,
				VMIP:                  "",
				FloatingIPUnconfirmed: true,
			}
			vm := &provision.VM{ID: vmID, Name: "web", Status: "active"}
			prev := destroyTargetPreview(vm, false, faultProject, true, true, rec, engine.DestroyFIPPreviewDecision{}, nil)
			fipText, _ := prev["floating_ip"].(string)
			ruleText, _ := prev["floating_ip_rule"].(string)
			expected := *rec
			expected.FloatingIPUnconfirmed, expected.ExpectedVMIP = false, "203.0.113.88"
			conditional := destroyTargetPreview(vm, false, faultProject, true, true, &expected, engine.DestroyFIPPreviewDecision{}, nil)
			if conditional["floating_ip"] != fipText || conditional["floating_ip_rule"] != ruleText {
				t.Fatalf("saved expected IP needs the same conditional release preview: %v", conditional)
			}
			for _, forbidden := range []string{
				"will be released:",
				"будет освобождён:",
				"automatic release is blocked",
				"автоматическое освобождение заблокировано",
				"evo releases a floating IP it made for this VM",
				"evo освобождает floating IP, который сам создал для этой ВМ",
			} {
				if strings.Contains(fipText, forbidden) || strings.Contains(ruleText, forbidden) {
					t.Fatalf("unconfirmed FIP preview used contradictory/unconditional wording (%q): floating_ip=%q floating_ip_rule=%q", forbidden, fipText, ruleText)
				}
			}
			if !strings.Contains(fipText, fipID) {
				t.Fatalf("preview missing FIP ID %s: %q", fipID, fipText)
			}
			if lang == "ru" {
				if !strings.Contains(fipText, "привязка не подтверждена") ||
					!strings.Contains(fipText, "перепроверит принадлежность") ||
					!strings.Contains(fipText, "ручной проверки") {
					t.Fatalf("RU floating_ip missing honest conditional wording: %q", fipText)
				}
				if !strings.Contains(ruleText, "привязка floating IP не подтверждена") ||
					!strings.Contains(ruleText, "перепроверит принадлежность") {
					t.Fatalf("RU floating_ip_rule not aligned with unconfirmed FIP: %q", ruleText)
				}
			} else {
				if !strings.Contains(fipText, "binding unconfirmed") ||
					!strings.Contains(fipText, "re-verify ownership") ||
					!strings.Contains(fipText, "manual review") {
					t.Fatalf("EN floating_ip missing honest conditional wording: %q", fipText)
				}
				if !strings.Contains(ruleText, "binding is unconfirmed") ||
					!strings.Contains(ruleText, "re-verify ownership") {
					t.Fatalf("EN floating_ip_rule not aligned with unconfirmed FIP: %q", ruleText)
				}
			}

			// Explicit release_ip=false for an unconfirmed FIP must take
			// equal priority in both floating_ip and floating_ip_rule (RU & EN),
			// and confirmed destroy must send 0 DELETE FIP on both MCP and CLI.
			prevKeep := destroyTargetPreview(&provision.VM{ID: vmID, Name: "web", Status: "active"}, false, faultProject, false, true, rec, engine.DestroyFIPPreviewDecision{}, nil)
			keepFIPText, _ := prevKeep["floating_ip"].(string)
			keepRuleText, _ := prevKeep["floating_ip_rule"].(string)
			for _, forbidden := range []string{
				"will be released:",
				"будет освобождён:",
				"evo releases a floating IP it made for this VM",
				"evo освобождает floating IP, который сам создал для этой ВМ",
				"re-verify ownership",
				"перепроверит принадлежность",
			} {
				if strings.Contains(keepFIPText, forbidden) || strings.Contains(keepRuleText, forbidden) {
					t.Fatalf("release_ip=false preview used contradictory wording (%q): floating_ip=%q floating_ip_rule=%q", forbidden, keepFIPText, keepRuleText)
				}
			}
			if !strings.Contains(keepFIPText, fipID) || !strings.Contains(keepFIPText, "release_ip=false") {
				t.Fatalf("release_ip=false floating_ip missing FIP ID or release_ip=false: %q", keepFIPText)
			}
			if !strings.Contains(keepRuleText, "release_ip=false") {
				t.Fatalf("release_ip=false floating_ip_rule missing release_ip=false: %q", keepRuleText)
			}
			if lang == "ru" {
				if !strings.Contains(keepFIPText, "будет сохранён") || !strings.Contains(keepRuleText, "сохраняет floating IP") {
					t.Fatalf("RU release_ip=false preview not aligned: floating_ip=%q floating_ip_rule=%q", keepFIPText, keepRuleText)
				}
			} else {
				if !strings.Contains(keepFIPText, "will be kept (release_ip=false)") || !strings.Contains(keepRuleText, "keeps the VM's floating IP") {
					t.Fatalf("EN release_ip=false preview not aligned: floating_ip=%q floating_ip_rule=%q", keepFIPText, keepRuleText)
				}
			}

			for _, cli := range []bool{false, true} {
				surf := "mcp"
				if cli {
					surf = "cli"
				}
				t.Run("release_ip_false_confirmed/"+surf, func(t *testing.T) {
					base := &faultCloud{}
					base.mu.Lock()
					base.vms = append(base.vms, faultVM{ID: vmID, Name: "web", Status: "active", CreatedAt: time.Now()})
					base.mu.Unlock()
					cloud := &applyDestroyGuardCloud{
						faultCloud: base,
						ifaceFIP:   &provision.IfaceFloatingIP{ID: fipID, IPAddress: "203.0.113.88", State: "in_use"},
						fipCard: &provision.FloatingIP{
							ID:        fipID,
							IPAddress: "203.0.113.88",
							State:     "in_use",
							VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
							Interface: json.RawMessage(`{"id":"` + faultID(0x50) + `"}`),
						},
					}
					r, dir := faultToolsRegistryOver(t, cloud)
					sf := &state.File{Version: state.CurrentVersion}
					sf.UpsertDeployment(state.DeploymentRecord{
						ID:                    vmID,
						VMID:                  vmID,
						VMName:                "web",
						ProjectID:             faultProject,
						FloatingIPID:          fipID,
						FloatingIPUnconfirmed: true,
						Status:                "partial",
						CreatedAt:             time.Now().Add(-time.Minute),
						UpdatedAt:             time.Now(),
					})
					if err := state.Write(state.DefaultPath(dir), sf); err != nil {
						t.Fatal(err)
					}

					ctx := context.Background()
					if cli {
						ctx = WithCaller(ctx, &Caller{})
					}
					// Preview with release_ip=false must be consistent on both surfaces.
					pText, _ := r.handlers["destroy"](ctx, map[string]any{
						"vm_id":      vmID,
						"release_ip": false,
						"confirmed":  false,
					})
					pm := faultJSON(t, pText)
					if pm["status"] != "confirmation_required" {
						t.Fatalf("%s/%s preview unexpected: %s", lang, surf, pText)
					}
					pf, _ := pm["floating_ip"].(string)
					pr, _ := pm["floating_ip_rule"].(string)
					if !strings.Contains(pf, "release_ip=false") || !strings.Contains(pr, "release_ip=false") {
						t.Fatalf("%s/%s preview not aligned for release_ip=false: floating_ip=%q floating_ip_rule=%q", lang, surf, pf, pr)
					}

					// Confirmed destroy with release_ip=false must send 0 DELETE FIP.
					dText, dIsErr := r.handlers["destroy"](ctx, map[string]any{
						"vm_id":      vmID,
						"release_ip": false,
						"confirmed":  true,
					})
					if dIsErr {
						t.Fatalf("%s/%s confirmed destroy error: %s", lang, surf, dText)
					}
					cloud.mu.Lock()
					gotDeletes := cloud.deleteFIPs
					cloud.mu.Unlock()
					if gotDeletes != 0 {
						t.Fatalf("%s/%s confirmed destroy(release_ip=false) sent %d DELETE FIP calls, want 0 (answer=%s)", lang, surf, gotDeletes, dText)
					}
				})
			}
		})
	}
}

func TestCLISurface_RetainedFIPAndDoctorUseEvoVMListNotVMList(t *testing.T) {
	const fipID = "00000000-0000-4000-8000-00000000bb03"
	fip := &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.93"}

	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			prevLang := i18n.Lang()
			t.Cleanup(func() { i18n.SetLang(prevLang) })
			t.Setenv("EVO_LANG", lang)
			i18n.SetLang(lang)

			cliRetained := fipRetainedAnswer(errors.New("500"), fip, "", true)
			if strings.Contains(cliRetained, "vm_list") || strings.Contains(cliRetained, "list_floating_ips") || strings.Contains(cliRetained, "release_floating_ip") {
				t.Fatalf("CLI fipRetainedAnswer leaked MCP tool name: %s", cliRetained)
			}
			if !strings.Contains(cliRetained, "evo vm list") || !strings.Contains(cliRetained, "evo vpc fips") {
				t.Fatalf("CLI fipRetainedAnswer missing CLI commands: %s", cliRetained)
			}

			mcpRetained := fipRetainedAnswer(errors.New("500"), fip, "", false)
			if !strings.Contains(mcpRetained, "vm_list") || !strings.Contains(mcpRetained, "list_floating_ips") {
				t.Fatalf("MCP fipRetainedAnswer missing MCP tool names: %s", mcpRetained)
			}

			cliLeft := fipLeftAnswer(errors.New("400"), fip, errors.New("delete failed"), "", true)
			if strings.Contains(cliLeft, "release_floating_ip") || !strings.Contains(cliLeft, "evo vpc fip-release") {
				t.Fatalf("CLI fipLeftAnswer = %s, want evo vpc fip-release and no release_floating_ip", cliLeft)
			}
		})
	}
}

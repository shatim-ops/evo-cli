// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type fipConsistencyCloud struct {
	*faultCloud
	mode          string // "late_ambig", "iface_vm_conflict", "vm_iface_missing_conflict", "vm_iface_missing_get_only", "dup_contradictory", "dup_contradictory_attached_first", "clean_free"
	vmID          string
	ifaceID       string
	recordedFIPID string
	fipName       string
	fipIP         string
	listCalls     atomic.Int32
	vmCreates     atomic.Int32
	fipCreates    atomic.Int32
	fipAttaches   atomic.Int32
	sgAdds        atomic.Int32
	attached      atomic.Bool
}

func (c *fipConsistencyCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.vmCreates.Add(1)
	return c.faultCloud.CreateVM(ctx, req)
}

func (c *fipConsistencyCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	if id != c.vmID {
		return c.faultCloud.GetVMDetail(ctx, id)
	}
	iface := provision.VMInterface{ID: c.ifaceID, Primary: true, Type: "regular", State: "created"}
	if c.attached.Load() {
		iface.FloatingIP = &provision.IfaceFloatingIP{
			ID:        c.recordedFIPID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "in_use",
		}
	}
	return &provision.VMDetail{ID: id, State: "active", Interfaces: []provision.VMInterface{iface}}, nil
}

func (c *fipConsistencyCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if id != c.recordedFIPID {
		return nil, clierrors.New(clierrors.CodeNotFound, "not found", "")
	}
	switch c.mode {
	case "iface_vm_conflict":
		return &provision.FloatingIP{
			ID:        c.recordedFIPID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "in_use",
			Interface: json.RawMessage(`{"id":"` + c.ifaceID + `"}`),
			VM:        json.RawMessage(`{"id":"00000000-0000-4000-8000-000000000999"}`),
		}, nil
	case "vm_iface_missing_conflict", "vm_iface_missing_get_only":
		return &provision.FloatingIP{
			ID:        c.recordedFIPID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
			Interface: json.RawMessage(`{"id":"00000000-0000-4000-8000-000000000998"}`),
		}, nil
	case "clean_free":
		if c.attached.Load() {
			return &provision.FloatingIP{
				ID:        c.recordedFIPID,
				Name:      c.fipName,
				IPAddress: c.fipIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
			}, nil
		}
		return &provision.FloatingIP{
			ID:        c.recordedFIPID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "available",
		}, nil
	default:
		return &provision.FloatingIP{
			ID:        c.recordedFIPID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "available",
		}, nil
	}
}

func (c *fipConsistencyCloud) ListFloatingIPs(_ context.Context, _ string) ([]*provision.FloatingIP, error) {
	n := c.listCalls.Add(1)
	switch c.mode {
	case "late_ambig":
		// Preflight sees a clean free recorded FIP; late ensureFloatingIP read
		// (after RequireAdoptVMID with opts.Adopted==nil and empty LostFIPs)
		// sees two distinct FIPs bound to the target VM's interface.
		if n <= 2 {
			return []*provision.FloatingIP{{
				ID:        c.recordedFIPID,
				Name:      c.fipName,
				IPAddress: c.fipIP,
				State:     "available",
			}}, nil
		}
		return []*provision.FloatingIP{
			{
				ID:        c.recordedFIPID,
				Name:      c.fipName,
				IPAddress: c.fipIP,
				State:     "available",
			},
			{
				ID:        "00000000-0000-4000-8000-000000000801",
				Name:      "iface-fip-a",
				IPAddress: "203.0.113.201",
				State:     "in_use",
				Interface: json.RawMessage(`{"id":"` + c.ifaceID + `"}`),
			},
			{
				ID:        "00000000-0000-4000-8000-000000000802",
				Name:      "iface-fip-b",
				IPAddress: "203.0.113.202",
				State:     "in_use",
				Interface: json.RawMessage(`{"id":"` + c.ifaceID + `"}`),
			},
		}, nil
	case "iface_vm_conflict":
		return []*provision.FloatingIP{{
			ID:        c.recordedFIPID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "in_use",
			Interface: json.RawMessage(`{"id":"` + c.ifaceID + `"}`),
			VM:        json.RawMessage(`{"id":"00000000-0000-4000-8000-000000000999"}`),
		}}, nil
	case "vm_iface_missing_conflict":
		return []*provision.FloatingIP{{
			ID:        c.recordedFIPID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
			Interface: json.RawMessage(`{"id":"00000000-0000-4000-8000-000000000998"}`),
		}}, nil
	case "vm_iface_missing_get_only":
		return nil, nil
	case "dup_contradictory":
		return []*provision.FloatingIP{
			{
				ID:        c.recordedFIPID,
				Name:      c.fipName,
				IPAddress: c.fipIP,
				State:     "available",
			},
			{
				ID:        c.recordedFIPID,
				Name:      c.fipName,
				IPAddress: c.fipIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"00000000-0000-4000-8000-000000000999"}`),
			},
		}, nil
	case "dup_contradictory_attached_first":
		return []*provision.FloatingIP{
			{
				ID:        c.recordedFIPID,
				Name:      c.fipName,
				IPAddress: c.fipIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"00000000-0000-4000-8000-000000000999"}`),
			},
			{
				ID:        c.recordedFIPID,
				Name:      c.fipName,
				IPAddress: c.fipIP,
				State:     "available",
			},
		}, nil
	case "clean_free":
		f, _ := c.GetFloatingIP(context.Background(), c.recordedFIPID)
		return []*provision.FloatingIP{f}, nil
	default:
		return nil, nil
	}
}

func (c *fipConsistencyCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipCreates.Add(1)
	return c.faultCloud.CreateFloatingIP(ctx, req)
}

func (c *fipConsistencyCloud) AttachFloatingIP(_ context.Context, fipID, _, _, _ string) (*provision.FloatingIP, error) {
	c.fipAttaches.Add(1)
	c.attached.Store(true)
	return &provision.FloatingIP{
		ID:        fipID,
		Name:      c.fipName,
		IPAddress: c.fipIP,
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
	}, nil
}

func (c *fipConsistencyCloud) AddSecurityGroupRule(ctx context.Context, projectID, sgID string, rule provision.SGRule) (*provision.SGRule, error) {
	c.sgAdds.Add(1)
	return c.faultCloud.AddSecurityGroupRule(ctx, projectID, sgID, rule)
}

// Unified FIP consistency checks for a recorded address must stop with
// API_ERROR and 0 POST FIP / 0 Attach / 0 SG across all three inconsistency
// variants (late interface ambiguity under RequireAdoptVMID, vm.id vs
// interface.id conflict, and contradictory duplicate FIP IDs), while a clean
// free recorded FIP attaches and opens ports without regression.
func TestDeployApplyMCP_RecordedFIPConsistencyBeforeAttachAndSG(t *testing.T) {
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return errors.New("test no dial") }
	t.Cleanup(func() {
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		vmID    = "00000000-0000-4000-8000-000000000711"
		ifaceID = "00000000-0000-4000-8000-000000000712"
		fipID   = "00000000-0000-4000-8000-000000000713"
		fipIP   = "203.0.113.171"
	)

	cases := []struct {
		mode        string
		wantErr     bool
		wantAtt     int32
		wantMinSGs  int32
		needPreview bool
	}{
		{mode: "late_ambig", wantErr: true, wantAtt: 0, wantMinSGs: 0, needPreview: true},
		{mode: "iface_vm_conflict", wantErr: true, wantAtt: 0, wantMinSGs: 0},
		{mode: "vm_iface_missing_conflict", wantErr: true, wantAtt: 0, wantMinSGs: 0},
		{mode: "vm_iface_missing_get_only", wantErr: true, wantAtt: 0, wantMinSGs: 0},
		{mode: "dup_contradictory", wantErr: true, wantAtt: 0, wantMinSGs: 0},
		{mode: "dup_contradictory_attached_first", wantErr: true, wantAtt: 0, wantMinSGs: 0},
		{mode: "clean_free", wantErr: false, wantAtt: 1, wantMinSGs: 1, needPreview: true},
	}

	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			base := &faultCloud{
				vms: []faultVM{{ID: vmID, Name: "web", Status: "active", CreatedAt: time.Now().Add(-time.Minute)}},
			}
			cloud := &fipConsistencyCloud{
				faultCloud:    base,
				mode:          tc.mode,
				vmID:          vmID,
				ifaceID:       ifaceID,
				recordedFIPID: fipID,
				fipName:       "web-fip",
				fipIP:         fipIP,
			}
			r, dir := faultToolsRegistryOver(t, cloud)
			plan := withOwnerSSHKey(faultPlan())
			plan.Ports = []int{80, 443, 8080}
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          plan.VM.Name,
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
				PlanID:          plan.PlanID,
				Source:          state.SourceDeployApply,
				ProjectID:       faultProject,
				Region:          faultZone,
				Status:          "creating",
				CreatedAt:       time.Now().Add(-time.Minute),
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			args := map[string]any{"plan_id": plan.PlanID, "vm_id": vmID}
			if tc.needPreview {
				prevText, _ := r.handlers["deploy_apply"](context.Background(), args)
				var prev map[string]any
				if err := json.Unmarshal([]byte(prevText), &prev); err != nil {
					t.Fatalf("decode preview: %v (%s)", err, prevText)
				}
				if tok, _ := prev["preview_token"].(string); tok != "" {
					args["preview_token"] = tok
				}
			}
			args["confirmed"] = true
			text, isErr := r.handlers["deploy_apply"](context.Background(), args)
			if isErr != tc.wantErr {
				t.Fatalf("deploy_apply isErr=%v, want %v; text=%s", isErr, tc.wantErr, text)
			}
			if tc.wantErr {
				var obj map[string]any
				if err := json.Unmarshal([]byte(text), &obj); err != nil {
					t.Fatalf("decode error: %v (%s)", err, text)
				}
				if obj["reason"] != clierrors.CodeAPIError {
					t.Fatalf("reason = %v, want %s (%s)", obj["reason"], clierrors.CodeAPIError, text)
				}
			}
			if cloud.vmCreates.Load() != 0 {
				t.Fatalf("CreateVM = %d, want 0", cloud.vmCreates.Load())
			}
			if cloud.fipCreates.Load() != 0 {
				t.Fatalf("CreateFloatingIP = %d, want 0", cloud.fipCreates.Load())
			}
			if cloud.fipAttaches.Load() != tc.wantAtt {
				t.Fatalf("AttachFloatingIP = %d, want %d", cloud.fipAttaches.Load(), tc.wantAtt)
			}
			if tc.wantErr && cloud.sgAdds.Load() != 0 {
				t.Fatalf("AddSecurityGroupRule = %d, want 0 on error", cloud.sgAdds.Load())
			}
			if !tc.wantErr && cloud.sgAdds.Load() < tc.wantMinSGs {
				t.Fatalf("AddSecurityGroupRule = %d, want >= %d on clean free FIP", cloud.sgAdds.Load(), tc.wantMinSGs)
			}
		})
	}
}

type foreignToFreeFIPCloud struct {
	*faultCloud
	vmID        string
	otherVMID   string
	fipID       string
	fipName     string
	fipIP       string
	freed       atomic.Bool
	attached    atomic.Bool
	vmCreates   atomic.Int32
	fipCreates  atomic.Int32
	fipAttaches atomic.Int32
	sgAdds      atomic.Int32
}

func (c *foreignToFreeFIPCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.vmCreates.Add(1)
	return c.faultCloud.CreateVM(ctx, req)
}

func (c *foreignToFreeFIPCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipCreates.Add(1)
	return c.faultCloud.CreateFloatingIP(ctx, req)
}

func (c *foreignToFreeFIPCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if id != c.fipID {
		return nil, clierrors.New(clierrors.CodeNotFound, "not found", "")
	}
	if c.attached.Load() {
		return &provision.FloatingIP{
			ID:        c.fipID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
		}, nil
	}
	if c.freed.Load() {
		return &provision.FloatingIP{
			ID:        c.fipID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "available",
		}, nil
	}
	return &provision.FloatingIP{
		ID:        c.fipID,
		Name:      c.fipName,
		IPAddress: c.fipIP,
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"` + c.otherVMID + `"}`),
	}, nil
}

func (c *foreignToFreeFIPCloud) ListFloatingIPs(ctx context.Context, _ string) ([]*provision.FloatingIP, error) {
	f, _ := c.GetFloatingIP(ctx, c.fipID)
	return []*provision.FloatingIP{f}, nil
}

func (c *foreignToFreeFIPCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	d, err := c.faultCloud.GetVMDetail(ctx, id)
	if err != nil || d == nil {
		return d, err
	}
	if c.attached.Load() && len(d.Interfaces) > 0 {
		d.Interfaces[0].FloatingIP = &provision.IfaceFloatingIP{
			ID:        c.fipID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "in_use",
		}
	}
	return d, nil
}

func (c *foreignToFreeFIPCloud) AttachFloatingIP(_ context.Context, fipID, _, _, _ string) (*provision.FloatingIP, error) {
	c.fipAttaches.Add(1)
	c.attached.Store(true)
	return &provision.FloatingIP{
		ID:        fipID,
		Name:      c.fipName,
		IPAddress: c.fipIP,
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
	}, nil
}

func (c *foreignToFreeFIPCloud) AddSecurityGroupRule(ctx context.Context, projectID, sgID string, rule provision.SGRule) (*provision.SGRule, error) {
	c.sgAdds.Add(1)
	return c.faultCloud.AddSecurityGroupRule(ctx, projectID, sgID, rule)
}

// Transitioning a recorded FIP (same UUID/name) from foreign to free between
// preview and confirmation must reject the old preview_token with
// confirmation_required, 0 writes, and a new token; confirming with the new
// token performs 1 AttachFloatingIP.
func TestDeployApplyMCP_ForeignToFreeFIP_RequiresFreshConsent(t *testing.T) {
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return errors.New("test no dial") }
	t.Cleanup(func() {
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		vmID      = "00000000-0000-4000-8000-000000000721"
		otherVMID = "00000000-0000-4000-8000-000000000729"
		fipID     = "00000000-0000-4000-8000-000000000722"
		fipIP     = "203.0.113.172"
	)

	base := &faultCloud{
		vms: []faultVM{{ID: vmID, Name: "web", Status: "active", CreatedAt: time.Now().Add(-time.Minute)}},
	}
	cloud := &foreignToFreeFIPCloud{
		faultCloud: base,
		vmID:       vmID,
		otherVMID:  otherVMID,
		fipID:      fipID,
		fipName:    "web-fip",
		fipIP:      fipIP,
	}
	r, dir := faultToolsRegistryOver(t, cloud)
	plan := withOwnerSSHKey(faultPlan())
	plan.Ports = []int{80, 443}
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}
	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:              vmID,
		VMID:            vmID,
		VMName:          plan.VM.Name,
		FloatingIPID:    fipID,
		FloatingIPOwned: true,
		PlanID:          plan.PlanID,
		Source:          state.SourceDeployApply,
		ProjectID:       faultProject,
		Region:          faultZone,
		Status:          "creating",
		CreatedAt:       time.Now().Add(-time.Minute),
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	// 1. Preview while recorded FIP is foreign -> action="foreign", token1.
	prevText, _ := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID})
	var prev1 map[string]any
	if err := json.Unmarshal([]byte(prevText), &prev1); err != nil {
		t.Fatalf("decode preview1: %v (%s)", err, prevText)
	}
	tok1, _ := prev1["preview_token"].(string)
	pm1, _ := prev1["preview"].(map[string]any)
	if prev1["status"] != "confirmation_required" || pm1["floating_ip_action"] != "foreign" || tok1 == "" {
		t.Fatalf("preview1 = %s, want confirmation_required with floating_ip_action=foreign and preview_token", prevText)
	}

	// 2. FIP becomes available (free) with the exact same UUID and name.
	cloud.freed.Store(true)

	// 3. Confirming with old foreign token must return confirmation_required, new token, 0/0/0/0 writes.
	driftText, driftErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":       plan.PlanID,
		"confirmed":     true,
		"preview_token": tok1,
	})
	if !driftErr {
		t.Fatalf("stale foreign token unexpectedly succeeded: %s", driftText)
	}
	var drift map[string]any
	if err := json.Unmarshal([]byte(driftText), &drift); err != nil {
		t.Fatalf("decode drift: %v (%s)", err, driftText)
	}
	tok2, _ := drift["preview_token"].(string)
	pm2, _ := drift["preview"].(map[string]any)
	if drift["status"] != "confirmation_required" || pm2["floating_ip_action"] != "reuse" || tok2 == "" || tok2 == tok1 {
		t.Fatalf("drift = %s, want confirmation_required with floating_ip_action=reuse and distinct preview_token", driftText)
	}
	if cloud.vmCreates.Load() != 0 || cloud.fipCreates.Load() != 0 || cloud.fipAttaches.Load() != 0 || cloud.sgAdds.Load() != 0 {
		t.Fatalf("writes on stale foreign token = (vm=%d fip=%d attach=%d sg=%d), want (0,0,0,0)",
			cloud.vmCreates.Load(), cloud.fipCreates.Load(), cloud.fipAttaches.Load(), cloud.sgAdds.Load())
	}

	// 4. Confirming with the new token performs 1 AttachFloatingIP and succeeds.
	doneText, doneErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":       plan.PlanID,
		"confirmed":     true,
		"preview_token": tok2,
	})
	if doneErr {
		t.Fatalf("confirm with fresh token failed: %s", doneText)
	}
	if cloud.fipAttaches.Load() != 1 || cloud.fipCreates.Load() != 0 {
		t.Fatalf("writes after fresh token = (attach=%d create=%d), want (1, 0)", cloud.fipAttaches.Load(), cloud.fipCreates.Load())
	}
}

type preExistingNamedFIPCloud struct {
	*faultCloud
	mu         sync.Mutex
	fipID      string
	fipName    string
	fipIP      string
	attachedVM string
	vmCreating bool
	fipCreates atomic.Int32
	fipDeletes atomic.Int32
}

func (c *preExistingNamedFIPCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	vm, err := c.faultCloud.CreateVM(ctx, req)
	if err != nil || vm == nil {
		return vm, err
	}
	c.mu.Lock()
	creating := c.vmCreating
	c.mu.Unlock()
	if creating {
		vm.Status = "creating"
		c.faultCloud.mu.Lock()
		for i := range c.faultCloud.vms {
			if c.faultCloud.vms[i].ID == vm.ID {
				c.faultCloud.vms[i].Status = "creating"
			}
		}
		c.faultCloud.mu.Unlock()
	}
	return vm, nil
}

func (c *preExistingNamedFIPCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipCreates.Add(1)
	return c.faultCloud.CreateFloatingIP(ctx, req)
}

func (c *preExistingNamedFIPCloud) DeleteFloatingIP(ctx context.Context, id, projectID string) error {
	c.fipDeletes.Add(1)
	return c.faultCloud.DeleteFloatingIP(ctx, id, projectID)
}

func (c *preExistingNamedFIPCloud) ListFloatingIPs(_ context.Context, _ string) ([]*provision.FloatingIP, error) {
	c.mu.Lock()
	attVM := c.attachedVM
	c.mu.Unlock()
	f := &provision.FloatingIP{
		ID:        c.fipID,
		Name:      c.fipName,
		IPAddress: c.fipIP,
		State:     "available",
	}
	if attVM != "" {
		f.State = "in_use"
		f.VM = json.RawMessage(`{"id":"` + attVM + `"}`)
	}
	return []*provision.FloatingIP{f}, nil
}

func (c *preExistingNamedFIPCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	if id != c.fipID {
		return nil, clierrors.New(clierrors.CodeNotFound, "not found", "")
	}
	list, _ := c.ListFloatingIPs(ctx, "")
	return list[0], nil
}

func (c *preExistingNamedFIPCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	d, err := c.faultCloud.GetVMDetail(ctx, id)
	if err != nil || d == nil {
		return d, err
	}
	c.mu.Lock()
	attVM := c.attachedVM
	c.mu.Unlock()
	if attVM == id && len(d.Interfaces) > 0 {
		d.Interfaces[0].FloatingIP = &provision.IfaceFloatingIP{
			ID:        c.fipID,
			Name:      c.fipName,
			IPAddress: c.fipIP,
			State:     "in_use",
		}
	}
	return d, nil
}

func (c *preExistingNamedFIPCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	vm, err := c.faultCloud.GetVM(ctx, id)
	if err != nil || vm == nil {
		return vm, err
	}
	c.mu.Lock()
	attVM := c.attachedVM
	c.mu.Unlock()
	if attVM == id {
		vm.FloatingIP = c.fipIP
		vm.PublicIP = c.fipIP
	}
	return vm, nil
}

func (c *preExistingNamedFIPCloud) ListVMsInProject(ctx context.Context, projectID string) ([]*provision.VM, error) {
	vms, err := c.faultCloud.ListVMsInProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	attVM := c.attachedVM
	c.mu.Unlock()
	for _, vm := range vms {
		if vm != nil && vm.ID == attVM {
			vm.FloatingIP = c.fipIP
			vm.PublicIP = c.fipIP
		}
	}
	return vms, nil
}

// A pre-existing external floating IP whose name matches "<vm>-fip" must never
// be marked floating_ip_owned=true when externally attached to a VM created by
// deploy_apply (wait=false, 0 POST FIP), even across repeated deploy_apply and
// a new plan_id; default destroy must send 0 DeleteFloatingIP calls.
func TestDeployApplyMCP_PreExistingNamedExternalFIP_NeverOwnedOrDeleted(t *testing.T) {
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return errors.New("test no dial") }
	t.Cleanup(func() {
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		extFIPID = "00000000-0000-4000-8000-000000000731"
		extFIPIP = "203.0.113.173"
	)

	base := &faultCloud{}
	cloud := &preExistingNamedFIPCloud{
		faultCloud: base,
		fipID:      extFIPID,
		fipName:    "qatest-fip",
		fipIP:      extFIPIP,
	}
	r, dir := faultToolsRegistryOver(t, cloud)

	makePlan := func(planID string) *deployplan.Plan {
		p := withOwnerSSHKey(faultPlan())
		p.PlanID = planID
		p.VM.Name = "qatest"
		if err := deployplan.Save(dir, p); err != nil {
			t.Fatal(err)
		}
		return p
	}

	plan1 := makePlan("plan-111122223333")

	// 1. Preview/drift sees occupied qatest-fip -> proposes qatest-fip-r1; confirm with wait=false -> 0 POST FIP.
	drift1, _ := r.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":   plan1.PlanID,
		"wait":      false,
		"confirmed": true,
	})
	var d1 map[string]any
	_ = json.Unmarshal([]byte(drift1), &d1)
	tok1, _ := d1["preview_token"].(string)
	if d1["status"] != "confirmation_required" || tok1 == "" {
		t.Fatalf("expected initial confirmation_required for qatest-fip-r1, got: %s", drift1)
	}

	// Mark VM creating on first poll so wait=false stops before FIP creation.
	cloud.mu.Lock()
	cloud.vmCreating = true
	cloud.mu.Unlock()

	createText, createErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":       plan1.PlanID,
		"wait":          false,
		"confirmed":     true,
		"preview_token": tok1,
	})
	if createErr {
		t.Fatalf("wait=false deploy_apply failed: %s", createText)
	}
	var created map[string]any
	_ = json.Unmarshal([]byte(createText), &created)
	vmID, _ := created["vm_id"].(string)
	if created["status"] != "creating" || vmID == "" {
		t.Fatalf("wait=false answer = %s, want status=creating with vm_id", createText)
	}
	if cloud.fipCreates.Load() != 0 {
		t.Fatalf("CreateFloatingIP during wait=false = %d, want 0", cloud.fipCreates.Load())
	}

	// 2. VM becomes active and external qatest-fip is attached outside evo.
	base.mu.Lock()
	for i := range base.vms {
		if base.vms[i].ID == vmID {
			base.vms[i].Status = "active"
		}
	}
	base.mu.Unlock()
	cloud.mu.Lock()
	cloud.attachedVM = vmID
	cloud.mu.Unlock()

	// 3. Repeat deploy_apply with plan1 -> must keep floating_ip_owned=false, floating_ip_external=true.
	prev2, _ := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan1.PlanID, "vm_id": vmID})
	var p2 map[string]any
	_ = json.Unmarshal([]byte(prev2), &p2)
	tok2, _ := p2["preview_token"].(string)
	res2, err2 := r.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":       plan1.PlanID,
		"vm_id":         vmID,
		"confirmed":     true,
		"preview_token": tok2,
	})
	if err2 {
		t.Fatalf("repeat deploy_apply failed: %s", res2)
	}
	sf1, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	rec1 := sf1.FindDeployment(vmID)
	if rec1 == nil || rec1.FloatingIPOwned || !rec1.FloatingIPExternal || rec1.FloatingIPID != "" {
		t.Fatalf("state after repeat deploy_apply = %+v, want FloatingIPOwned=false FloatingIPExternal=true FloatingIPID=\"\"", rec1)
	}
	rawState1, err := os.ReadFile(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawState1), `"floating_ip_owned": false`) {
		t.Fatalf("state.json must explicitly serialize floating_ip_owned=false for external FIP:\n%s", string(rawState1))
	}

	// 4. Repeat deploy_apply with a brand-new plan_id -> must STILL keep floating_ip_owned=false!
	plan2 := makePlan("plan-444455556666")
	prev3, _ := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan2.PlanID})
	var p3 map[string]any
	_ = json.Unmarshal([]byte(prev3), &p3)
	tok3, _ := p3["preview_token"].(string)
	res3, err3 := r.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":       plan2.PlanID,
		"confirmed":     true,
		"preview_token": tok3,
	})
	if err3 {
		t.Fatalf("deploy_apply with new plan_id failed: %s", res3)
	}
	sf2, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	rec2 := sf2.FindDeployment(vmID)
	if rec2 == nil || rec2.FloatingIPOwned || !rec2.FloatingIPExternal || rec2.FloatingIPID != "" {
		t.Fatalf("state after new plan_id deploy_apply = %+v, want FloatingIPOwned=false FloatingIPExternal=true FloatingIPID=\"\"", rec2)
	}

	// 5. Default destroy -> must perform 0 DeleteFloatingIP calls!
	delText, delErr := r.handlers["destroy"](context.Background(), map[string]any{
		"vm_id":     vmID,
		"confirmed": true,
	})
	if delErr {
		t.Fatalf("destroy failed: %s", delText)
	}
	if cloud.fipDeletes.Load() != 0 {
		t.Fatalf("DeleteFloatingIP calls = %d, want 0 for pre-existing external qatest-fip", cloud.fipDeletes.Load())
	}
}

type recordedFIPTimeoutCloud struct {
	*faultCloud
	fipID     string
	ifaceID   string
	listFIPs  []*provision.FloatingIP
	fipErr    error
	detailErr error
}

func (c *recordedFIPTimeoutCloud) ListFloatingIPs(ctx context.Context, projectID string) ([]*provision.FloatingIP, error) {
	if c.listFIPs != nil {
		return c.listFIPs, nil
	}
	return c.faultCloud.ListFloatingIPs(ctx, projectID)
}

func (c *recordedFIPTimeoutCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if c.fipErr != nil {
		return nil, c.fipErr
	}
	return &provision.FloatingIP{
		ID:        c.fipID,
		Name:      "web-fip",
		IPAddress: "203.0.113.175",
		State:     "in_use",
		Interface: json.RawMessage(`{"id":"` + c.ifaceID + `"}`),
	}, nil
}

func (c *recordedFIPTimeoutCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	if c.detailErr != nil {
		return nil, c.detailErr
	}
	return c.faultCloud.GetVMDetail(ctx, id)
}

// When GetFloatingIP or GetVMDetail times out during provision preview for a
// recorded creating VM (with FloatingIPID or with a LostFloatingIPs receipt),
// the preview must mark floating_ip_name_checked=false and must not claim
// floating_ip_action="reuse".
func TestProvisionPreview_RecordedFIPOrInterfaceTimeout_NotReuse(t *testing.T) {
	const (
		vmID    = "00000000-0000-4000-8000-000000000741"
		fipID   = "00000000-0000-4000-8000-000000000742"
		ifaceID = "00000000-0000-4000-8000-000000000743"
	)

	for _, tc := range []struct {
		name           string
		fipErr         error
		detailErr      error
		useLostReceipt bool
	}{
		{name: "get_fip_timeout", fipErr: context.DeadlineExceeded},
		{name: "get_vm_detail_timeout", detailErr: context.DeadlineExceeded},
		{name: "lost_fip_receipt_get_vm_detail_timeout", detailErr: context.DeadlineExceeded, useLostReceipt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := &faultCloud{
				vms: []faultVM{{ID: vmID, Name: "web", Status: "creating", CreatedAt: time.Now()}},
			}
			cloud := &recordedFIPTimeoutCloud{
				faultCloud: base,
				fipID:      fipID,
				ifaceID:    ifaceID,
				fipErr:     tc.fipErr,
				detailErr:  tc.detailErr,
			}
			if tc.useLostReceipt {
				cloud.listFIPs = []*provision.FloatingIP{{
					ID:          fipID,
					Name:        "web-fip",
					Description: "evo-fip-lost-1",
					IPAddress:   "203.0.113.176",
					State:       "available",
				}}
			}
			r, dir := faultToolsRegistryOver(t, cloud)
			sf := &state.File{Version: state.CurrentVersion}
			rec := state.DeploymentRecord{
				ID:        vmID,
				VMID:      vmID,
				VMName:    "web",
				Source:    state.SourceProvision,
				ProjectID: faultProject,
				Region:    faultZone,
				Status:    "creating",
				CreatedAt: time.Now(),
			}
			if tc.useLostReceipt {
				sf.LostFloatingIPs = []state.LostFloatingIP{{
					ID:          fipID,
					Name:        "web-fip",
					Attempt:     "evo-fip-lost-1",
					ProjectID:   faultProject,
					VMName:      "web",
					VMID:        vmID,
					RequestedAt: time.Now().Add(-time.Minute),
				}}
			} else {
				rec.FloatingIPID = fipID
				rec.FloatingIPOwned = true
			}
			sf.UpsertDeployment(rec)
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			prevText, _ := r.handlers["provision"](context.Background(), map[string]any{"name": "web"})
			var prev map[string]any
			if err := json.Unmarshal([]byte(prevText), &prev); err != nil {
				t.Fatalf("decode preview: %v (%s)", err, prevText)
			}
			pm, _ := prev["preview"].(map[string]any)
			if act, _ := pm["floating_ip_action"].(string); act == "reuse" {
				t.Fatalf("preview falsely promised floating_ip_action=reuse on timeout: %s", prevText)
			}
			if checked, ok := previewFloatingIPNameChecked(t, prevText); !ok || checked {
				t.Fatalf("floating_ip_name_checked = (%v, %v), want (false, true): %s", checked, ok, prevText)
			}
		})
	}
}

// When deploy_apply preview has a recorded floating_ip_id, an empty FIP list,
// and GET /api/v1/floating-ips/<id> fails (HTTP 403, API error, or timeout),
// MCP deploy_apply preview must not promise floating_ip_action="reuse" and
// must mark floating_ip_name_checked=false with a warning.
func TestDeployApplyMCP_PreviewRecordedFIPReadError_NotReuse(t *testing.T) {
	const (
		vmID    = "00000000-0000-4000-8000-000000000751"
		fipID   = "00000000-0000-4000-8000-000000000752"
		ifaceID = "00000000-0000-4000-8000-000000000753"
	)

	cases := []struct {
		name   string
		fipErr error
	}{
		{name: "http_403", fipErr: &provision.StatusError{Status: http.StatusForbidden}},
		{name: "api_error", fipErr: clierrors.New(clierrors.CodeAPIError, "backend failure", "")},
		{name: "timeout", fipErr: context.DeadlineExceeded},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := &faultCloud{
				vms: []faultVM{{ID: vmID, Name: "web", Status: "active", CreatedAt: time.Now().Add(-time.Minute)}},
			}
			cloud := &recordedFIPTimeoutCloud{
				faultCloud: base,
				fipID:      fipID,
				ifaceID:    ifaceID,
				listFIPs:   []*provision.FloatingIP{},
				fipErr:     tc.fipErr,
			}
			r, dir := faultToolsRegistryOver(t, cloud)
			plan := withOwnerSSHKey(faultPlan())
			plan.Ports = []int{80, 8080}
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          plan.VM.Name,
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
				PlanID:          plan.PlanID,
				Source:          state.SourceDeployApply,
				ProjectID:       faultProject,
				Region:          faultZone,
				Status:          "creating",
				CreatedAt:       time.Now().Add(-time.Minute),
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			prevText, _ := r.handlers["deploy_apply"](context.Background(), map[string]any{
				"plan_id": plan.PlanID,
				"vm_id":   vmID,
			})
			var prev map[string]any
			if err := json.Unmarshal([]byte(prevText), &prev); err != nil {
				t.Fatalf("decode preview: %v (%s)", err, prevText)
			}
			pm, _ := prev["preview"].(map[string]any)
			if act, _ := pm["floating_ip_action"].(string); act == "reuse" {
				t.Fatalf("deploy_apply preview (%s) falsely promised floating_ip_action=reuse: %s", tc.name, prevText)
			}
			if checked, ok := previewFloatingIPNameChecked(t, prevText); !ok || checked {
				t.Fatalf("deploy_apply preview (%s) floating_ip_name_checked = (%v, %v), want (false, true): %s", tc.name, checked, ok, prevText)
			}
			warnings, _ := pm["warnings"].([]any)
			if len(warnings) == 0 {
				t.Fatalf("deploy_apply preview (%s) expected warning for unreadable recorded FIP: %s", tc.name, prevText)
			}
		})
	}
}

type lateAppearingPrivateVMCloud struct {
	*faultCloud
	listCalls atomic.Int32
	appearAt  int32
	vmID      string
}

func (c *lateAppearingPrivateVMCloud) ListVMsInProject(ctx context.Context, projectID string) ([]*provision.VM, error) {
	if c.listCalls.Add(1) >= c.appearAt {
		return []*provision.VM{{
			ID:        c.vmID,
			Name:      "priv-vm",
			Status:    "active",
			CreatedAt: time.Now(),
		}}, nil
	}
	return nil, nil
}

// Late create->adopt transition on a private deploy_apply plan (public_ip=false)
// must never mention "floating IP" or "внешний IP" in warning or hint (RU and EN).
func TestDeployApplyMCP_PrivateLateAdoptWarning_NoFloatingIPMention(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	const vmID = "00000000-0000-4000-8000-000000000751"

	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			cloud := &lateAppearingPrivateVMCloud{
				faultCloud: &faultCloud{},
				appearAt:   2,
				vmID:       vmID,
			}
			r, dir := faultToolsRegistryOver(t, cloud)
			plan := withOwnerSSHKey(faultPlan())
			plan.VM.Name = "priv-vm"
			plan.Network.FloatingIP = false
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}

			// List 1 (applyWithPlanLock preflight) sees no VM; List 2 (ApplyWithOptions findVMByName) finds vmID!
			prevText, _ := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID})
			var prev map[string]any
			_ = json.Unmarshal([]byte(prevText), &prev)
			tok, _ := prev["preview_token"].(string)

			driftText, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
				"plan_id":       plan.PlanID,
				"confirmed":     true,
				"preview_token": tok,
			})
			if !isErr {
				t.Fatalf("expected confirmation_required on late private VM adopt, got: %s", driftText)
			}
			var obj map[string]any
			if err := json.Unmarshal([]byte(driftText), &obj); err != nil {
				t.Fatalf("decode drift: %v (%s)", err, driftText)
			}
			if obj["status"] != "confirmation_required" {
				t.Fatalf("status = %v, want confirmation_required (%s)", obj["status"], driftText)
			}
			for _, field := range []string{"warning", "hint", "message"} {
				val, _ := obj[field].(string)
				low := strings.ToLower(val)
				if strings.Contains(low, "floating ip") || strings.Contains(low, "внешний ip") {
					t.Fatalf("%s (%s) mentioned floating/external IP on private plan: %q", field, lang, val)
				}
			}
		})
	}
}

type creatingPrivateProvisionCloud struct {
	*faultCloud
}

func (c *creatingPrivateProvisionCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	vm, err := c.faultCloud.CreateVM(ctx, req)
	if err != nil || vm == nil {
		return vm, err
	}
	vm.Status = "creating"
	c.faultCloud.mu.Lock()
	for i := range c.faultCloud.vms {
		if c.faultCloud.vms[i].ID == vm.ID {
			c.faultCloud.vms[i].Status = "creating"
		}
	}
	c.faultCloud.mu.Unlock()
	return vm, nil
}

// Private provision (no_public_ip=true, wait=false) must not promise "public IP"
// or "публичный IP" in the next text (RU and EN) and must keep no_public_ip=true
// in next_args.
func TestProvisionMCP_PrivateWaitFalse_NextOmitsPublicIP(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			cloud := &creatingPrivateProvisionCloud{faultCloud: &faultCloud{}}
			r, _ := faultToolsRegistryOver(t, cloud)

			text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
				"name":           "priv-wait",
				"no_public_ip":   true,
				"wait":           false,
				"confirmed":      true,
				"image_metadata": map[string]any{"ssh_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example"},
			})
			if isErr {
				t.Fatalf("private provision wait=false failed: %s", text)
			}
			var obj map[string]any
			if err := json.Unmarshal([]byte(text), &obj); err != nil {
				t.Fatalf("decode: %v (%s)", err, text)
			}
			if obj["status"] != "creating" {
				t.Fatalf("status = %v, want creating (%s)", obj["status"], text)
			}
			next, _ := obj["next"].(string)
			low := strings.ToLower(next)
			if strings.Contains(low, "public ip") || strings.Contains(low, "публичный ip") {
				t.Fatalf("next (%s) promised public IP on private provision: %q", lang, next)
			}
			nextArgs, _ := obj["next_args"].(map[string]any)
			if nextArgs == nil || nextArgs["no_public_ip"] != true {
				t.Fatalf("next_args = %#v, want no_public_ip=true", nextArgs)
			}
		})
	}
}

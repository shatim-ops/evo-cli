// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type concurrentPlanCloud struct {
	provision.CloudAPI

	mu           sync.Mutex
	vmA          string
	vmB          string
	fipA         string
	fipIP        string
	vmADesc      string
	vmCreated    bool
	vmCreates    int
	fipCreates   int
	fipAttachErr error

	pauseVMID    string
	pausedCh     chan struct{}
	releaseCh    chan struct{}
	pausedOnce   bool
	pauseVMADet  bool
	vmaPausedCh  chan struct{}
	vmaReleaseCh chan struct{}
	vmaPaused    bool
}

func (c *concurrentPlanCloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.vmCreates++
	c.vmCreated = true
	c.vmADesc = req.Description
	return &provision.VM{
		ID:                  c.vmA,
		Name:                req.Name,
		Status:              "creating",
		CreationDescription: req.Description,
		CreatedAt:           time.Now().UTC(),
	}, nil
}

func (c *concurrentPlanCloud) ListVMsInProject(_ context.Context, _ string) ([]*provision.VM, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []*provision.VM{
		{ID: c.vmB, Name: "other-vm", Status: "running", CreationDescription: "unrelated"},
	}
	if c.vmCreated {
		out = append(out, &provision.VM{
			ID:                  c.vmA,
			Name:                "web",
			Status:              "running",
			CreationDescription: c.vmADesc,
			CreatedAt:           time.Now().UTC(),
		})
	}
	return out, nil
}

func (c *concurrentPlanCloud) GetVM(_ context.Context, vmID string) (*provision.VM, error) {
	c.mu.Lock()
	if vmID == c.pauseVMID && c.pausedCh != nil && !c.pausedOnce {
		c.pausedOnce = true
		pCh, rCh := c.pausedCh, c.releaseCh
		c.mu.Unlock()
		close(pCh)
		<-rCh
		c.mu.Lock()
	}
	defer c.mu.Unlock()
	if vmID == c.vmB {
		return &provision.VM{
			ID:     c.vmB,
			Name:   "web",
			Status: "running",
		}, nil
	}
	if vmID == c.vmA && c.vmCreated {
		return &provision.VM{
			ID:                  c.vmA,
			Name:                "web",
			Status:              "running",
			CreationDescription: c.vmADesc,
			CreatedAt:           time.Now().UTC(),
		}, nil
	}
	return nil, clierrors.New(clierrors.CodeVMNotFound, "vm not found", "")
}

func (c *concurrentPlanCloud) GetVMDetail(_ context.Context, vmID string) (*provision.VMDetail, error) {
	c.mu.Lock()
	if vmID == c.vmA && c.pauseVMADet && c.vmaPausedCh != nil && !c.vmaPaused {
		c.vmaPaused = true
		pCh, rCh := c.vmaPausedCh, c.vmaReleaseCh
		c.mu.Unlock()
		close(pCh)
		<-rCh
		c.mu.Lock()
	}
	defer c.mu.Unlock()
	if vmID == c.vmB {
		return &provision.VMDetail{
			ID:    c.vmB,
			Name:  "web",
			State: "running",
		}, nil
	}
	if vmID == c.vmA && c.vmCreated {
		iface := provision.VMInterface{
			ID:        "iface-a",
			IPAddress: "10.0.0.10",
			Primary:   true,
			State:     "active",
		}
		if c.fipAttachErr == nil && c.fipCreates > 0 {
			iface.FloatingIPID = c.fipA
			iface.FloatingIP = &provision.IfaceFloatingIP{
				ID:        c.fipA,
				IPAddress: c.fipIP,
			}
		}
		return &provision.VMDetail{
			ID:         c.vmA,
			Name:       "web",
			State:      "running",
			Interfaces: []provision.VMInterface{iface},
		}, nil
	}
	return nil, clierrors.New(clierrors.CodeVMNotFound, "vm not found", "")
}

func (c *concurrentPlanCloud) ListFloatingIPs(_ context.Context, _ string) ([]*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fipCreates == 0 {
		return nil, nil
	}
	st := "available"
	var vmRaw json.RawMessage
	var ifaceRaw json.RawMessage
	if c.fipAttachErr == nil {
		st = "in_use"
		vmRaw = json.RawMessage(`{"id":"` + c.vmA + `"}`)
		ifaceRaw = json.RawMessage(`{"id":"iface-a","vm_id":"` + c.vmA + `"}`)
	}
	return []*provision.FloatingIP{{
		ID:        c.fipA,
		Name:      "web-fip",
		IPAddress: c.fipIP,
		State:     st,
		VM:        vmRaw,
		Interface: ifaceRaw,
	}}, nil
}

func (c *concurrentPlanCloud) CreateFloatingIP(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fipCreates++
	return &provision.FloatingIP{
		ID:        c.fipA,
		Name:      req.Name,
		IPAddress: c.fipIP,
		State:     "available",
	}, nil
}

func (c *concurrentPlanCloud) GetFloatingIP(_ context.Context, fipID string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if fipID != c.fipA || c.fipCreates == 0 {
		return nil, clierrors.New(clierrors.CodeNotFound, "fip not found", "")
	}
	if c.fipAttachErr == nil {
		return &provision.FloatingIP{
			ID:        c.fipA,
			Name:      "web-fip",
			IPAddress: c.fipIP,
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + c.vmA + `"}`),
			Interface: json.RawMessage(`{"id":"iface-a","vm_id":"` + c.vmA + `"}`),
		}, nil
	}
	return &provision.FloatingIP{
		ID:        c.fipA,
		Name:      "web-fip",
		IPAddress: c.fipIP,
		State:     "available",
	}, nil
}

func (c *concurrentPlanCloud) AttachFloatingIP(_ context.Context, _, fipID, ifaceID, _ string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fipAttachErr != nil {
		return nil, c.fipAttachErr
	}
	return &provision.FloatingIP{
		ID:        fipID,
		Name:      "web-fip",
		IPAddress: c.fipIP,
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"` + c.vmA + `"}`),
		Interface: json.RawMessage(`{"id":"` + ifaceID + `","vm_id":"` + c.vmA + `"}`),
	}, nil
}

func newRegistryForDir(dir string, cloud provision.CloudAPI) *Registry {
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config: config.Config{
				ProjectID: faultProject,
				Region:    faultZone,
				ImageID:   faultImage,
				Flavor:    "low-1-1",
				DiskSize:  10,
				KeyID:     "k",
				Secret:    "fixture-fault-secret",
			},
			Auth:      staticToken{},
			Cloud:     cloud,
			Printer:   output.NewWithWriter(&buf, output.ModeText, false),
			StateDir:  dir,
			SSHKeyPEM: []byte("fake-key"),
			SSHPubKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
			Timings:   faultToolsTimings(),
		}, nil
	})
	r.SetStateDir(dir)
	return r
}

func TestDeployApply_ConcurrentPreviewAndApplyPreservesConfirmedBinding(t *testing.T) {
	const (
		planID = "plan-0123456789ab"
		vmA    = "00000000-0000-4000-8000-00000000aa01"
		vmB    = "00000000-0000-4000-8000-00000000bb02"
		fipA   = "00000000-0000-4000-8000-00000000fa01"
		fipIP  = "203.0.113.41"
	)

	prevSSH := deployplan.SSHPortWait
	deployplan.SSHPortWait = 0
	t.Cleanup(func() { deployplan.SSHPortWait = prevSSH })
	prevDial := deployplan.DialSSH
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return nil }
	t.Cleanup(func() { deployplan.DialSSH = prevDial })

	t.Run("stale_preview_after_apply_refused_with_usage_and_keeps_binding", func(t *testing.T) {
		faultToolsIsolate(t)
		dir := t.TempDir()
		plan := withOwnerSSHKey(faultPlan())
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}

		base := &faultCloud{}
		cloud := &concurrentPlanCloud{
			CloudAPI:     base,
			vmA:          vmA,
			vmB:          vmB,
			fipA:         fipA,
			fipIP:        fipIP,
			fipAttachErr: clierrors.New(clierrors.CodeAPIError, "fip attach 500", ""),
			pauseVMID:    vmB,
			pausedCh:     make(chan struct{}),
			releaseCh:    make(chan struct{}),
		}
		regApply := newRegistryForDir(dir, cloud)
		regPreview := newRegistryForDir(dir, cloud)

		// 1. Start preview(vmB) on regPreview; it loads the unconfirmed plan and
		// pauses inside GetVMDetail(vmB) before OnPreviewShown.
		type callRes struct {
			text  string
			isErr bool
		}
		prevDone := make(chan callRes, 1)
		go func() {
			text, isErr := regPreview.handlers["deploy_apply"](context.Background(), map[string]any{
				"plan_id":   planID,
				"vm_id":     vmB,
				"confirmed": false,
			})
			prevDone <- callRes{text: text, isErr: isErr}
		}()
		select {
		case <-cloud.pausedCh:
		case res := <-prevDone:
			t.Fatalf("preview returned before pause: err=%v %s", res.isErr, res.text)
		}

		// 2. While preview(vmB) holds a stale plan copy, regApply creates VM A
		// and fails on FIP attach (partial), persisting CreatedVM=A + FloatingIPID=fipA.
		applyText, applyErr := regApply.handlers["deploy_apply"](context.Background(), map[string]any{
			"plan_id":   planID,
			"confirmed": true,
		})
		applyObj := faultJSON(t, applyText)
		if !applyErr || applyObj["reason"] != clierrors.CodeAPIError || applyObj["vm_id"] != vmA || applyObj["floating_ip_id"] != fipA {
			t.Fatalf("apply(A) want partial API_ERROR for vmA/fipA, got err=%v %s", applyErr, applyText)
		}
		// Run a continuation preview for A on regApply so AllowCreateFIP=false is persisted too.
		prevAText, prevAErr := regApply.handlers["deploy_apply"](context.Background(), map[string]any{
			"plan_id":   planID,
			"confirmed": false,
		})
		if !prevAErr || faultJSON(t, prevAText)["vm_id"] != vmA {
			t.Fatalf("preview(A) want confirmation_required for vmA, got err=%v %s", prevAErr, prevAText)
		}

		// 3. Release stale preview(vmB); under LockApply it must reload the plan,
		// see confirmed VM A, refuse with USAGE, and leave the plan file intact.
		close(cloud.releaseCh)
		prevRes := <-prevDone
		prevObj := faultJSON(t, prevRes.text)
		if !prevRes.isErr || prevObj["reason"] != clierrors.CodeUsage || prevObj["vm_id"] != vmA {
			t.Fatalf("stale preview(vmB) must fail with USAGE and vm_id=%s, got err=%v %s", vmA, prevRes.isErr, prevRes.text)
		}

		// Verify persisted plan still holds A, CreatedByPlan, FloatingIPID, Description, AllowCreateFIP=false.
		diskPlan, err := deployplan.Load(dir, planID)
		if err != nil {
			t.Fatalf("load plan after race: %v", err)
		}
		gotVM, gotDesc, ok := diskPlan.ConfirmedCreatedVM()
		if !ok || gotVM != vmA || gotDesc == "" {
			t.Fatalf("ConfirmedCreatedVM = (%q, %q, %v), want (%q, non-empty, true)", gotVM, gotDesc, ok, vmA)
		}
		if diskPlan.Continuation == nil ||
			diskPlan.Continuation.VMID != vmA ||
			!diskPlan.Continuation.CreatedByPlan ||
			diskPlan.Continuation.FloatingIPID != fipA ||
			diskPlan.Continuation.Description != gotDesc ||
			diskPlan.Continuation.AllowCreateFIP == nil || *diskPlan.Continuation.AllowCreateFIP {
			t.Fatalf("plan.Continuation corrupted: %+v", diskPlan.Continuation)
		}

		// 4. Clear state.json, allow FIP attach to succeed, and re-run deploy_apply:
		// must adopt VM A and complete with 0 new POST /vms and 0 new POST /floating-ips.
		if err := os.Remove(state.DefaultPath(dir)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		cloud.mu.Lock()
		cloud.fipAttachErr = nil
		cloud.mu.Unlock()

		finalText, finalErr := regApply.handlers["deploy_apply"](context.Background(), map[string]any{
			"plan_id":   planID,
			"confirmed": true,
		})
		finalObj := faultJSON(t, finalText)
		if finalErr || finalObj["status"] != "running" || finalObj["vm_id"] != vmA || finalObj["floating_ip_id"] != fipA {
			t.Fatalf("retry apply after state removal failed: err=%v %s", finalErr, finalText)
		}
		cloud.mu.Lock()
		vmCreates, fipCreates := cloud.vmCreates, cloud.fipCreates
		cloud.mu.Unlock()
		if vmCreates != 1 || fipCreates != 1 {
			t.Fatalf("expected 1 POST /vms and 1 POST /floating-ips total, got vms=%d fips=%d", vmCreates, fipCreates)
		}
	})

	t.Run("preview_while_apply_holds_lock_does_not_overwrite_binding", func(t *testing.T) {
		faultToolsIsolate(t)
		dir := t.TempDir()
		plan := withOwnerSSHKey(faultPlan())
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}

		base := &faultCloud{}
		cloud := &concurrentPlanCloud{
			CloudAPI:     base,
			vmA:          vmA,
			vmB:          vmB,
			fipA:         fipA,
			fipIP:        fipIP,
			fipAttachErr: clierrors.New(clierrors.CodeAPIError, "fip attach 500", ""),
			pauseVMID:    vmB,
			pausedCh:     make(chan struct{}),
			releaseCh:    make(chan struct{}),
			pauseVMADet:  true,
			vmaPausedCh:  make(chan struct{}),
			vmaReleaseCh: make(chan struct{}),
		}
		regApply := newRegistryForDir(dir, cloud)
		regPreview := newRegistryForDir(dir, cloud)

		type callRes struct {
			text  string
			isErr bool
		}
		prevDone := make(chan callRes, 1)
		go func() {
			text, isErr := regPreview.handlers["deploy_apply"](context.Background(), map[string]any{
				"plan_id":   planID,
				"vm_id":     vmB,
				"confirmed": false,
			})
			prevDone <- callRes{text: text, isErr: isErr}
		}()
		select {
		case <-cloud.pausedCh:
		case res := <-prevDone:
			t.Fatalf("preview returned before pause: err=%v %s", res.isErr, res.text)
		}

		applyDone := make(chan callRes, 1)
		go func() {
			text, isErr := regApply.handlers["deploy_apply"](context.Background(), map[string]any{
				"plan_id":   planID,
				"confirmed": true,
			})
			applyDone <- callRes{text: text, isErr: isErr}
		}()
		select {
		case <-cloud.vmaPausedCh:
		case res := <-applyDone:
			close(cloud.releaseCh)
			<-prevDone
			t.Fatalf("apply returned before pause: err=%v %s", res.isErr, res.text)
		}

		// Release preview(vmB) while apply(A) holds LockApply: preview must be refused
		// without overwriting the plan file on disk.
		close(cloud.releaseCh)
		prevRes := <-prevDone
		if !prevRes.isErr {
			t.Fatalf("preview(vmB) while apply holds LockApply must fail, got: %s", prevRes.text)
		}

		close(cloud.vmaReleaseCh)
		applyRes := <-applyDone
		applyObj := faultJSON(t, applyRes.text)
		if !applyRes.isErr || applyObj["reason"] != clierrors.CodeAPIError || applyObj["vm_id"] != vmA || applyObj["floating_ip_id"] != fipA {
			t.Fatalf("apply(A) want partial API_ERROR for vmA/fipA, got err=%v %s", applyRes.isErr, applyRes.text)
		}

		diskPlan, err := deployplan.Load(dir, planID)
		if err != nil {
			t.Fatalf("load plan: %v", err)
		}
		gotVM, gotDesc, ok := diskPlan.ConfirmedCreatedVM()
		if !ok || gotVM != vmA || gotDesc == "" || diskPlan.Continuation == nil || diskPlan.Continuation.VMID != vmA || !diskPlan.Continuation.CreatedByPlan || diskPlan.Continuation.FloatingIPID != fipA {
			t.Fatalf("plan binding not preserved: created=%+v cont=%+v", diskPlan.CreatedVM, diskPlan.Continuation)
		}

		if err := os.Remove(state.DefaultPath(dir)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		cloud.mu.Lock()
		cloud.fipAttachErr = nil
		cloud.mu.Unlock()

		finalText, finalErr := regApply.handlers["deploy_apply"](context.Background(), map[string]any{
			"plan_id":   planID,
			"confirmed": true,
		})
		finalObj := faultJSON(t, finalText)
		if finalErr || finalObj["status"] != "running" || finalObj["vm_id"] != vmA || finalObj["floating_ip_id"] != fipA {
			t.Fatalf("retry apply failed: err=%v %s", finalErr, finalText)
		}
		cloud.mu.Lock()
		vmCreates, fipCreates := cloud.vmCreates, cloud.fipCreates
		cloud.mu.Unlock()
		if vmCreates != 1 || fipCreates != 1 {
			t.Fatalf("expected 1 POST /vms and 1 POST /floating-ips total, got vms=%d fips=%d", vmCreates, fipCreates)
		}
	})
}

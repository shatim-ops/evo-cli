// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
	return newRegistryForDirWithTimings(dir, cloud, faultToolsTimings())
}

func newRegistryForDirWithTimings(dir string, cloud provision.CloudAPI, timings engine.Timings) *Registry {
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
			Timings:   timings,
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

	// GetVM reports running on the first poll. Allow scheduler delays under
	// -race so apply reaches FIP attach. Channels control the preview ordering.
	applyTimings := faultToolsTimings()
	applyTimings.VMPollTimeout = 5 * time.Second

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
		regApply := newRegistryForDirWithTimings(dir, cloud, applyTimings)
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
		regApply := newRegistryForDirWithTimings(dir, cloud, applyTimings)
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
		// with a lock error (never confirmation_required) without overwriting the plan
		// file on disk before apply releases the lock.
		close(cloud.releaseCh)
		prevRes := <-prevDone
		prevObj := faultJSON(t, prevRes.text)
		prevErrMsg, _ := prevObj["error"].(string)
		if !prevRes.isErr || prevObj["status"] == "confirmation_required" || prevObj["status"] != "error" {
			t.Fatalf("preview(vmB) while apply holds LockApply must fail with status=error (not confirmation_required), got err=%v %s", prevRes.isErr, prevRes.text)
		}
		if prevObj["reason"] != clierrors.CodeVMProvisionFailed || !strings.Contains(prevErrMsg, "another deploy_apply for VM") {
			t.Fatalf("preview(vmB) expected lock refusal (reason=VM_PROVISION_FAILED + running deploy_apply message), got: %s", prevRes.text)
		}
		// Verify disk plan content BEFORE releasing apply's lock.
		diskWhileLocked, err := deployplan.Load(dir, planID)
		if err != nil {
			t.Fatalf("load plan before releasing apply lock: %v", err)
		}
		lockedVM, lockedDesc, lockedOK := diskWhileLocked.ConfirmedCreatedVM()
		if !lockedOK || lockedVM != vmA || lockedDesc == "" ||
			diskWhileLocked.Continuation == nil ||
			diskWhileLocked.Continuation.VMID != vmA ||
			!diskWhileLocked.Continuation.CreatedByPlan {
			t.Fatalf("plan on disk modified while apply held lock: created=%+v cont=%+v", diskWhileLocked.CreatedVM, diskWhileLocked.Continuation)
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

type saveFailurePlanCloud struct {
	provision.CloudAPI
	vmID        string
	vmName      string
	vmDesc      string
	onGetDetail func()
	vmCreates   int
	fipCreates  int
}

func (c *saveFailurePlanCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	if id == c.vmID {
		return &provision.VM{
			ID:                  c.vmID,
			Name:                c.vmName,
			Status:              "running",
			CreationDescription: c.vmDesc,
			CreatedAt:           time.Now(),
		}, nil
	}
	return nil, clierrors.New(clierrors.CodeNotFound, "vm not found", "")
}

func (c *saveFailurePlanCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	if c.onGetDetail != nil {
		c.onGetDetail()
	}
	return &provision.VMDetail{
		ID:    id,
		Name:  c.vmName,
		State: "running",
		Interfaces: []provision.VMInterface{{
			ID:      "00000000-0000-4000-8000-00000000cc21",
			Primary: true,
			State:   "created",
		}},
	}, nil
}

func (c *saveFailurePlanCloud) ListVMsInProject(_ context.Context, _ string) ([]*provision.VM, error) {
	return []*provision.VM{{
		ID:                  c.vmID,
		Name:                c.vmName,
		Status:              "running",
		CreationDescription: c.vmDesc,
		CreatedAt:           time.Now(),
	}}, nil
}

func (c *saveFailurePlanCloud) ListFloatingIPs(_ context.Context, _ string) ([]*provision.FloatingIP, error) {
	return nil, nil
}

func (c *saveFailurePlanCloud) CreateVM(_ context.Context, _ provision.CreateVMRequest) (*provision.VM, error) {
	c.vmCreates++
	return nil, clierrors.New(clierrors.CodeAPIError, "unexpected CreateVM", "")
}

func (c *saveFailurePlanCloud) CreateFloatingIP(_ context.Context, _ provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipCreates++
	return nil, clierrors.New(clierrors.CodeAPIError, "unexpected CreateFloatingIP", "")
}

// Cross-platform regression test verifying that persistPlanContinuationLocked
// checks deployplan.Save errors, leaves the in-memory Plan untouched on write
// failure, and causes deploy_apply to report an explicit error instead of
// claiming the continuation update succeeded.
func TestPersistPlanContinuationLocked_SaveFailure(t *testing.T) {
	const (
		vmA  = "00000000-0000-4000-8000-00000000d501"
		vmB  = "00000000-0000-4000-8000-00000000d502"
		fipA = "00000000-0000-4000-8000-00000000d50a"
	)

	t.Run("direct_save_failure_preserves_in_memory_plan", func(t *testing.T) {
		for _, obstacle := range []string{"dir_at_plan_file", "file_at_plans_dir"} {
			t.Run(obstacle, func(t *testing.T) {
				faultToolsIsolate(t)
				dir := t.TempDir()
				plan := withOwnerSSHKey(faultPlan())
				plan.Continuation = &deployplan.ContinuationBinding{
					VMID:           vmA,
					FloatingIPID:   fipA,
					AllowCreateFIP: allowCreateFIPPtr(false),
					Description:    "initial-desc",
				}
				plansDir := filepath.Join(config.DataDir(dir), "plans")
				switch obstacle {
				case "dir_at_plan_file":
					if err := os.MkdirAll(filepath.Join(plansDir, plan.PlanID+".json"), 0o700); err != nil {
						t.Fatal(err)
					}
					// Put a child entry inside the obstacle directory so rename
					// fails uniformly on Linux, macOS, and Windows.
					if err := os.WriteFile(filepath.Join(plansDir, plan.PlanID+".json", "keep"), []byte("x"), 0o600); err != nil {
						t.Fatal(err)
					}
				case "file_at_plans_dir":
					if err := os.MkdirAll(config.DataDir(dir), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(plansDir, []byte("not-a-dir"), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				r := &Registry{}
				updated, err := r.persistPlanContinuationLocked(dir, plan, &deployplan.ContinuationBinding{
					VMID:           vmB,
					AllowCreateFIP: allowCreateFIPPtr(true),
					CreatedByPlan:  true,
					Description:    "new-desc",
				}, false)
				if updated || err == nil {
					t.Fatalf("persistPlanContinuationLocked = (%v, %v), want (false, non-nil error)", updated, err)
				}
				if plan.CreatedVM != nil {
					t.Fatalf("plan.CreatedVM mutated on save failure: %+v", plan.CreatedVM)
				}
				if plan.Continuation == nil ||
					plan.Continuation.VMID != vmA ||
					plan.Continuation.FloatingIPID != fipA ||
					plan.Continuation.CreatedByPlan ||
					plan.Continuation.Description != "initial-desc" ||
					plan.Continuation.AllowCreateFIP == nil || *plan.Continuation.AllowCreateFIP {
					t.Fatalf("plan.Continuation mutated on save failure: %+v", plan.Continuation)
				}
			})
		}
	})

	t.Run("deploy_apply_fip_reconfirm_save_failure_returns_error", func(t *testing.T) {
		for _, projectBound := range []bool{false, true} {
			name := "unrestricted"
			if projectBound {
				name = "project_bound"
			}
			t.Run(name, func(t *testing.T) {
				faultToolsIsolate(t)
				dir := t.TempDir()
				plan := withOwnerSSHKey(faultPlan())
				plan.Network.FloatingIP = true
				plan.CreatedVM = &deployplan.CreatedVMBinding{VMID: vmA, Description: "evo-vm-save-fail"}
				plan.Continuation = &deployplan.ContinuationBinding{
					VMID:           vmA,
					AllowCreateFIP: allowCreateFIPPtr(false),
					CreatedByPlan:  true,
					Description:    "evo-vm-save-fail",
				}
				if err := deployplan.Save(dir, plan); err != nil {
					t.Fatal(err)
				}
				planPath := filepath.Join(config.DataDir(dir), "plans", plan.PlanID+".json")
				origBytes, err := os.ReadFile(planPath)
				if err != nil {
					t.Fatal(err)
				}

				var detailReads int
				cloud := &saveFailurePlanCloud{
					CloudAPI: &faultCloud{},
					vmID:     vmA,
					vmName:   plan.VM.Name,
					vmDesc:   "evo-vm-save-fail",
					onGetDetail: func() {
						detailReads++
						// The first read now belongs to the read-only preview.
						if detailReads == 2 {
							// Replace plan file with a non-empty directory after
							// LockApply and reloadPlanLocked have succeeded so
							// deployplan.Save fails cross-platform on rename.
							_ = os.Remove(planPath)
							_ = os.Mkdir(planPath, 0o700)
							_ = os.WriteFile(filepath.Join(planPath, "keep"), []byte("x"), 0o600)
						}
					},
				}

				reg := newRegistryForDir(dir, cloud)
				ctx := context.Background()
				if projectBound {
					reg.SetProjectBound()
					reg.SetStateDir(dir)
					saved, lerr := reg.loadCallPlan("deploy_apply", plan.PlanID, plan.ProjectID)
					if lerr != nil {
						t.Fatalf("loadCallPlan: %v", lerr)
					}
					ctx = withCallProject(context.WithValue(ctx, admittedPlanKey{}, saved), plan.ProjectID)
				}

				text, isErr := reg.handlers["deploy_apply"](ctx, map[string]any{
					"plan_id":   plan.PlanID,
					"confirmed": true,
				})
				obj := faultJSON(t, text)
				if !isErr || obj["status"] != "error" || obj["status"] == "confirmation_required" {
					t.Fatalf("deploy_apply on plan save failure must return status=error, got isErr=%v %s", isErr, text)
				}
				wantReason := clierrors.CodeStateCorrupted
				if projectBound {
					wantReason = clierrors.CodeConfigInvalid
				}
				if obj["reason"] != wantReason {
					t.Fatalf("reason = %v, want %s: %s", obj["reason"], wantReason, text)
				}
				if projectBound && strings.Contains(text, dir) {
					t.Fatalf("project-bound save failure disclosed local path %q: %s", dir, text)
				}
				if cloud.vmCreates != 0 || cloud.fipCreates != 0 {
					t.Fatalf("unexpected creates vm=%d fip=%d, want 0/0", cloud.vmCreates, cloud.fipCreates)
				}
				// In-memory previewTarget must not have been upgraded to AllowCreateFIP=true.
				eng, eerr := reg.localEngine(ctx, nil)
				if eerr != nil {
					t.Fatal(eerr)
				}
				_, previewKey := deployApplyPreviewKey(ctx, eng, plan)
				if bound, ok := reg.lookupPreviewTarget(previewKey); ok && bound.AllowCreateFIP != nil && *bound.AllowCreateFIP {
					t.Fatalf("in-memory previewTarget upgraded despite Save failure: %+v", bound)
				}
				// Original saved plan content snapshot must be restorable and unaffected.
				if err := os.RemoveAll(planPath); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(planPath, origBytes, 0o600); err != nil {
					t.Fatal(err)
				}
				restored, rerr := deployplan.Load(dir, plan.PlanID)
				if rerr != nil || restored.Continuation == nil || restored.Continuation.AllowCreateFIP == nil || *restored.Continuation.AllowCreateFIP {
					t.Fatalf("original plan snapshot invalid: %+v err=%v", restored, rerr)
				}
			})
		}
	})
}

func TestDeployApply_NormalModeRejectsPlanIDMismatchAndParameterMutation(t *testing.T) {
	t.Run("plan_id_mismatch_refused_in_normal_mode", func(t *testing.T) {
		faultToolsIsolate(t)
		dir := t.TempDir()
		const (
			planA = "plan-1111111111aa"
			planB = "plan-2222222222bb"
		)
		pa := withOwnerSSHKey(faultPlan())
		pa.PlanID = planA
		pa.VM.Name = "vm-plan-a"
		pb := *pa
		pb.PlanID = planB
		pb.VM.Name = "vm-plan-b"
		pb.VM.Flavor = deployplan.FlavorSpec{ID: "flav-b", Name: "high-8-16"}
		pb.Network.FloatingIP = false

		if err := deployplan.Save(dir, pa); err != nil {
			t.Fatalf("save planA: %v", err)
		}
		if err := deployplan.Save(dir, &pb); err != nil {
			t.Fatalf("save planB: %v", err)
		}
		// Overwrite planA's file with planB's payload (different internal plan_id).
		bBytes, err := os.ReadFile(filepath.Join(config.DataDir(dir), "plans", planB+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(config.DataDir(dir), "plans", planA+".json"), bBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := deployplan.Load(dir, planA); err == nil {
			t.Fatal("deployplan.Load succeeded despite mismatched internal plan_id")
		} else if got := clierrors.Reason(err); got != clierrors.CodeStateCorrupted {
			t.Fatalf("Load reason = %q, want %q (err=%v)", got, clierrors.CodeStateCorrupted, err)
		}

		cloud := &concurrentPlanCloud{CloudAPI: &faultCloud{}}
		reg := newRegistryForDir(dir, cloud)
		text, isErr := reg.handlers["deploy_apply"](context.Background(), map[string]any{
			"plan_id":   planA,
			"confirmed": true,
		})
		obj := faultJSON(t, text)
		if !isErr || obj["reason"] != clierrors.CodeStateCorrupted {
			t.Fatalf("deploy_apply mismatched plan_id = (isErr=%v, %s), want STATE_CORRUPTED", isErr, text)
		}
		if cloud.vmCreates != 0 || cloud.fipCreates != 0 {
			t.Fatalf("unexpected cloud creates vm=%d fip=%d, want 0/0", cloud.vmCreates, cloud.fipCreates)
		}
	})

	t.Run("parameter_mutation_between_read_and_lock_refused_in_normal_mode", func(t *testing.T) {
		faultToolsIsolate(t)
		dir := t.TempDir()
		const planID = "plan-3333333333cc"
		orig := withOwnerSSHKey(faultPlan())
		orig.PlanID = planID
		orig.VM.Name = "vm-approved"
		if err := deployplan.Save(dir, orig); err != nil {
			t.Fatalf("save orig: %v", err)
		}

		cloud := &concurrentPlanCloud{CloudAPI: &faultCloud{}}
		reg := newRegistryForDir(dir, cloud)
		args := map[string]any{"plan_id": planID, "confirmed": true}
		planned, err := reg.planDeployApply(context.Background(), args)
		if err != nil {
			t.Fatalf("planDeployApply: %v", err)
		}
		if planned == nil || planned.Execute == nil {
			t.Fatalf("planDeployApply returned no Execute func: %+v", planned)
		}

		// Mutate immutable plan parameters on disk before LockApply runs.
		mutated := *orig
		mutated.VM.Flavor = deployplan.FlavorSpec{ID: "flav-huge", Name: "gpu-64-256"}
		mutated.VM.Disk.SizeGB = 500
		if err := deployplan.Save(dir, &mutated); err != nil {
			t.Fatalf("save mutated: %v", err)
		}

		text, isErr := planned.Execute(context.Background())
		obj := faultJSON(t, text)
		if !isErr || obj["reason"] != clierrors.CodeConfigInvalid {
			t.Fatalf("deploy_apply mutated plan = (isErr=%v, %s), want CONFIG_INVALID", isErr, text)
		}
		if cloud.vmCreates != 0 || cloud.fipCreates != 0 {
			t.Fatalf("unexpected cloud creates vm=%d fip=%d, want 0/0", cloud.vmCreates, cloud.fipCreates)
		}
	})
}

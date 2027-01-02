// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// Resuming a running or stopped VM via deploy_apply when the VM already has a
// user-owned floating IP must persist FloatingIPExternal=true (and leave
// FloatingIPID empty) so default destroy performs 0 DeleteFloatingIP calls,
// while explicit release_ip=true performs exactly 1 DeleteFloatingIP call.
func TestDeployApply_ExternalUserFIP_RunningAndStopped(t *testing.T) {
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return errors.New("test no dial") }
	t.Cleanup(func() {
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	countDeletes := func(cloud *faultCloud) int {
		n := 0
		for _, call := range cloud.callLog() {
			if call == "DeleteFloatingIP" {
				n++
			}
		}
		return n
	}

	setup := func(t *testing.T, vmStatus string) (*faultCloud, *Registry, string, string, *deployplan.Plan) {
		t.Helper()
		cloud := &faultCloud{}
		r, dir := faultToolsRegistry(t, cloud)
		vmID := faultID(0x55)
		fipID := faultID(0x65)
		cloud.mu.Lock()
		cloud.vms = append(cloud.vms, faultVM{
			ID:        vmID,
			Name:      "web",
			Status:    vmStatus,
			CreatedAt: time.Now(),
			FIPID:     fipID,
		})
		cloud.fips = append(cloud.fips, faultFIP{
			ID:    fipID,
			Name:  "my-static-corp-ip",
			IP:    "203.0.113.91",
			State: "in_use",
			VMID:  vmID,
		})
		cloud.mu.Unlock()

		sf := &state.File{
			Version: state.CurrentVersion,
			Deployments: []state.DeploymentRecord{{
				ID:        vmID,
				VMID:      vmID,
				VMName:    "web",
				Source:    state.SourceDeployApply,
				ProjectID: faultProject,
				Region:    faultZone,
				Status:    "creating",
				CreatedAt: time.Now(),
			}},
		}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		plan := withOwnerSSHKey(faultPlan())
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}
		return cloud, r, dir, vmID, plan
	}

	for _, vmStatus := range []string{"active", "stopped"} {
		t.Run(vmStatus+"_default_destroy_zero_deletes", func(t *testing.T) {
			cloud, r, dir, vmID, plan := setup(t, vmStatus)
			text, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
				"plan_id":   plan.PlanID,
				"confirmed": true,
			})
			if vmStatus == "active" && isErr {
				t.Fatalf("deploy_apply on running VM failed: %s", text)
			}
			if vmStatus == "stopped" && !isErr {
				t.Fatalf("deploy_apply on stopped VM should report stopped error: %s", text)
			}

			sf, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			rec := sf.FindDeployment(vmID)
			if rec == nil || rec.VMIP != "203.0.113.91" || rec.FloatingIPID != "" || !rec.FloatingIPExternal {
				t.Fatalf("saved record = %+v, want VMIP=203.0.113.91 FloatingIPID=\"\" FloatingIPExternal=true", rec)
			}

			prevText, _ := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
			if !strings.Contains(prevText, "will be kept") {
				t.Fatalf("default destroy preview should keep external FIP: %s", prevText)
			}
			delText, delErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			if delErr {
				t.Fatalf("default destroy failed: %s", delText)
			}
			if got := countDeletes(cloud); got != 0 {
				t.Fatalf("DeleteFloatingIP calls = %d, want 0 (calls=%v)", got, cloud.callLog())
			}
		})

		t.Run(vmStatus+"_explicit_release_ip_true_deletes_once", func(t *testing.T) {
			cloud, r, dir, vmID, plan := setup(t, vmStatus)
			_, _ = r.handlers["deploy_apply"](context.Background(), map[string]any{
				"plan_id":   plan.PlanID,
				"confirmed": true,
			})

			sf, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			rec := sf.FindDeployment(vmID)
			if rec == nil || !rec.FloatingIPExternal || rec.FloatingIPID != "" {
				t.Fatalf("saved record = %+v, want FloatingIPExternal=true FloatingIPID=\"\"", rec)
			}

			prevText, _ := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "release_ip": true})
			if !strings.Contains(prevText, "will be released") {
				t.Fatalf("explicit release_ip=true preview should release FIP: %s", prevText)
			}
			delText, delErr := r.handlers["destroy"](context.Background(), map[string]any{
				"vm_id":      vmID,
				"release_ip": true,
				"confirmed":  true,
			})
			if delErr {
				t.Fatalf("explicit release_ip=true destroy failed: %s", delText)
			}
			if got := countDeletes(cloud); got != 1 {
				t.Fatalf("DeleteFloatingIP calls = %d, want 1 on explicit release_ip=true (calls=%v)", got, cloud.callLog())
			}
		})
	}
}

type listFailingVMWithFIPCloud struct {
	*vmListWithFIPCloud
	failList atomic.Bool
}

func (c *listFailingVMWithFIPCloud) ListFloatingIPs(ctx context.Context, projectID string) ([]*provision.FloatingIP, error) {
	if c.failList.Load() {
		return nil, clierrors.New(clierrors.CodeAPIUnreachable, "floating IP list unavailable", "")
	}
	return c.vmListWithFIPCloud.ListFloatingIPs(ctx, projectID)
}

// Even when a floating IP bears a canonical evo name (such as web-fip or
// fip-web), a contradicting known receipt ID or an ambiguous empty-ID receipt
// marker must block automatic release in targeted destroy (0 DELETEs and the
// receipt remains saved on disk), including when DeploymentRecord already has
// FloatingIPID set or when ListFloatingIPs fails.
func TestDestroy_CanonicalFIPName_BlockedByConflictingOrAmbiguousReceipt(t *testing.T) {
	canonicalNames := []string{
		provision.FitName("web", "-fip"),
		provision.DefaultBootFIPName("web"),
	}

	type recordMode int
	const (
		modeUnrecorded recordMode = iota
		modeRecordedNoFIPID
		modeRecordedWithFIPID
		modeRecordedWithFIPIDListFails
	)

	runCase := func(t *testing.T, mode recordMode, receipt state.LostFloatingIP, fips []faultFIP) {
		t.Helper()
		base := &faultCloud{}
		cloud := &listFailingVMWithFIPCloud{vmListWithFIPCloud: &vmListWithFIPCloud{faultCloud: base}}
		if mode == modeRecordedWithFIPIDListFails {
			cloud.failList.Store(true)
		}
		r, dir := faultToolsRegistryOver(t, cloud)
		vmID := faultID(0x73)
		base.mu.Lock()
		base.vms = append(base.vms, faultVM{
			ID:        vmID,
			Name:      "web",
			Status:    "active",
			CreatedAt: time.Now(),
			FIPID:     fips[0].ID,
		})
		base.fips = append(base.fips, fips...)
		base.mu.Unlock()

		sf := &state.File{Version: state.CurrentVersion}
		if mode != modeUnrecorded {
			rec := state.DeploymentRecord{
				ID:        vmID,
				VMID:      vmID,
				VMName:    "web",
				VMIP:      fips[0].IP,
				ProjectID: faultProject,
				Region:    faultZone,
				Status:    "running",
				CreatedAt: time.Now(),
			}
			if mode == modeRecordedWithFIPID || mode == modeRecordedWithFIPIDListFails {
				rec.FloatingIPID = fips[0].ID
			}
			sf.UpsertDeployment(rec)
		}
		floatingip.Note(sf, receipt)
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		_, _ = r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID})
		_, _ = r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
		for _, call := range base.callLog() {
			if call == "DeleteFloatingIP" {
				t.Fatalf("unexpected DeleteFloatingIP call for canonical FIP with conflicting/ambiguous receipt: %v", base.callLog())
			}
		}
		after, err := state.Read(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		if len(after.LostFloatingIPs) != 1 {
			t.Fatalf("receipts after destroy = %+v, want 1 kept receipt", after.LostFloatingIPs)
		}
	}

	vmID := faultID(0x73)
	modes := []struct {
		name string
		mode recordMode
	}{
		{"unrecorded", modeUnrecorded},
		{"recorded", modeRecordedNoFIPID},
		{"recorded_with_fip_id", modeRecordedWithFIPID},
		{"recorded_with_fip_id_list_error", modeRecordedWithFIPIDListFails},
	}
	for _, canon := range canonicalNames {
		for _, m := range modes {
			t.Run(canon+"/"+m.name+"/conflicting_known_id", func(t *testing.T) {
				runCase(t, m.mode,
					state.LostFloatingIP{
						ID:          "fip-known-other",
						Name:        canon,
						Attempt:     "evo-fip-conflict",
						ProjectID:   faultProject,
						VMName:      "web",
						VMID:        vmID,
						RequestedAt: time.Unix(1792000000, 0),
					},
					[]faultFIP{{
						ID:          "fip-on-vm",
						Name:        canon,
						Description: "evo-fip-conflict",
						IP:          "203.0.113.50",
						State:       "in_use",
						VMID:        vmID,
					}},
				)
			})

			t.Run(canon+"/"+m.name+"/ambiguous_marker", func(t *testing.T) {
				runCase(t, m.mode,
					state.LostFloatingIP{
						Name:        canon,
						Attempt:     "evo-fip-ambig",
						ProjectID:   faultProject,
						VMName:      "web",
						VMID:        vmID,
						RequestedAt: time.Unix(1792000000, 0),
					},
					[]faultFIP{
						{
							ID:          "fip-ambig-a",
							Name:        canon,
							Description: "evo-fip-ambig",
							IP:          "203.0.113.51",
							State:       "in_use",
							VMID:        vmID,
						},
						{
							ID:          "fip-ambig-b",
							Name:        canon,
							Description: "evo-fip-ambig",
							IP:          "203.0.113.52",
							State:       "available",
						},
					},
				)
			})
		}
	}
}

type failingFIPListCloud struct {
	*faultCloud
	failList atomic.Bool
}

func (c *failingFIPListCloud) ListFloatingIPs(ctx context.Context, projectID string) ([]*provision.FloatingIP, error) {
	if c.failList.Load() {
		return nil, clierrors.New(clierrors.CodeAPIUnreachable, "floating IP list unavailable", "")
	}
	return c.faultCloud.ListFloatingIPs(ctx, projectID)
}

// When the mandatory pre-create floating IP list check fails in deploy_apply,
// execution must stop with an error, preserve the plan, and make 0 CreateVM
// and 0 CreateFloatingIP calls even when CreateVM would succeed.
func TestDeployApply_ListFloatingIPsError_StopsBeforeCreateVM(t *testing.T) {
	base := &faultCloud{}
	baseName := provision.FitName("web", "-fip")
	wantNext := provision.NextFIPName(baseName, 1)
	base.fips = append(base.fips, faultFIP{
		ID:    "fip-occupied",
		Name:  baseName,
		IP:    "203.0.113.41",
		State: "in_use",
		VMID:  "vm-other",
	})
	cloud := &failingFIPListCloud{faultCloud: base}
	cloud.failList.Store(true)

	r, dir := faultToolsRegistryOver(t, cloud)
	plan := withOwnerSSHKey(faultPlan())
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}

	// Fresh offline preview succeeds without calling the cloud.
	prevText, _ := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID})
	status, _, prevFIP := previewFloatingIPName(t, prevText)
	if status != "confirmation_required" || prevFIP != baseName {
		t.Fatalf("offline preview = (%q, %q), want (confirmation_required, %q): %s", status, prevFIP, baseName, prevText)
	}

	// Confirmed apply with failing ListFloatingIPs must stop before CreateVM.
	errText, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":   plan.PlanID,
		"confirmed": true,
	})
	if !isErr {
		t.Fatalf("expected error when ListFloatingIPs fails, got: %s", errText)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(errText), &obj); err != nil {
		t.Fatalf("invalid error JSON %q: %v", errText, err)
	}
	if obj["reason"] != clierrors.CodeAPIUnreachable || obj["plan_id"] != plan.PlanID {
		t.Fatalf("error response = %s, want reason=%s plan_id=%s", errText, clierrors.CodeAPIUnreachable, plan.PlanID)
	}
	for _, call := range base.callLog() {
		if call == "CreateVM" || call == "CreateFloatingIP" {
			t.Fatalf("unexpected paid write %q when ListFloatingIPs failed: %v", call, base.callLog())
		}
	}
	if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
		t.Fatalf("plan was not preserved after ListFloatingIPs failure: %v", err)
	}

	// Once ListFloatingIPs recovers, the preserved preview signature detects
	// that baseName is occupied and prompts for wantNext before any CreateVM.
	cloud.failList.Store(false)
	driftText, driftErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":   plan.PlanID,
		"confirmed": true,
	})
	if !driftErr {
		t.Fatalf("expected drift confirmation_required after recovery, got: %s", driftText)
	}
	st2, _, nextFIP := previewFloatingIPName(t, driftText)
	if st2 != "confirmation_required" || nextFIP != wantNext {
		t.Fatalf("post-recovery preview = (%q, %q), want (confirmation_required, %q): %s", st2, nextFIP, wantNext, driftText)
	}
	for _, call := range base.callLog() {
		if call == "CreateVM" || call == "CreateFloatingIP" {
			t.Fatalf("unexpected paid write %q on drift preview: %v", call, base.callLog())
		}
	}
}

type fipReadinessPhase int

const (
	fipPhaseEmptyIP fipReadinessPhase = iota
	fipPhaseUnboundCreatingWithIP
	fipPhaseForeignFIPAttached
	fipPhaseTargetBound
)

type fipReadinessCloud struct {
	*faultCloud
	mu           sync.Mutex
	phase        fipReadinessPhase
	vmCreateCnt  int
	fipCreateCnt int
	targetFIPID  string
	targetVMID   string
}

func (c *fipReadinessCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	vm, err := c.faultCloud.CreateVM(ctx, req)
	if err == nil && vm != nil {
		c.mu.Lock()
		c.vmCreateCnt++
		c.targetVMID = vm.ID
		c.mu.Unlock()
	}
	return vm, err
}

func (c *fipReadinessCloud) CreateFloatingIP(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fipCreateCnt++
	c.targetFIPID = "fip-target-1"
	switch c.phase {
	case fipPhaseEmptyIP:
		return &provision.FloatingIP{ID: c.targetFIPID, Name: req.Name, Description: req.Description, IPAddress: "", State: "creating"}, nil
	case fipPhaseUnboundCreatingWithIP:
		return &provision.FloatingIP{ID: c.targetFIPID, Name: req.Name, Description: req.Description, IPAddress: "203.0.113.88", State: "creating"}, nil
	default:
		return &provision.FloatingIP{ID: c.targetFIPID, Name: req.Name, Description: req.Description, IPAddress: "203.0.113.88", State: "creating"}, nil
	}
}

func (c *fipReadinessCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id == "fip-foreign-99" {
		return &provision.FloatingIP{
			ID:        "fip-foreign-99",
			Name:      "someone-elses-ip",
			IPAddress: "203.0.113.99",
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + c.targetVMID + `"}`),
		}, nil
	}
	if id != c.targetFIPID || id == "" {
		return nil, clierrors.New(clierrors.CodeNotFound, "not found", "")
	}
	switch c.phase {
	case fipPhaseEmptyIP:
		return &provision.FloatingIP{ID: id, Name: "web-fip", IPAddress: "", State: "creating"}, nil
	case fipPhaseUnboundCreatingWithIP, fipPhaseForeignFIPAttached:
		return &provision.FloatingIP{ID: id, Name: "web-fip", IPAddress: "203.0.113.88", State: "creating"}, nil
	default:
		return &provision.FloatingIP{
			ID:        id,
			Name:      "web-fip",
			IPAddress: "203.0.113.88",
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + c.targetVMID + `"}`),
		}, nil
	}
}

func (c *fipReadinessCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	d, err := c.faultCloud.GetVMDetail(ctx, id)
	if err != nil || d == nil || len(d.Interfaces) == 0 {
		return d, err
	}
	c.mu.Lock()
	phase := c.phase
	targetID := c.targetFIPID
	c.mu.Unlock()
	switch phase {
	case fipPhaseForeignFIPAttached:
		d.Interfaces[0].FloatingIP = &provision.IfaceFloatingIP{ID: "fip-foreign-99", IPAddress: "203.0.113.99", State: "in_use"}
	case fipPhaseTargetBound:
		d.Interfaces[0].FloatingIP = &provision.IfaceFloatingIP{ID: targetID, IPAddress: "203.0.113.88", State: "in_use"}
	default:
		d.Interfaces[0].FloatingIP = nil
	}
	return d, nil
}

// deploy_apply must keep the plan and not report status=running while the
// floating IP has (1) an empty IP, (2) a non-empty IP without confirmed
// binding (state=creating), or (3) a different FIP ID attached on VM detail;
// once the target FIP is bound, retry completes with 1 CreateFloatingIP POST.
func TestDeployApply_FIPReadiness_RequiresIPAndMatchingBinding(t *testing.T) {
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return errors.New("test no dial") }
	t.Cleanup(func() {
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	t.Run("empty_then_unbound_creating_then_foreign_id_then_bound", func(t *testing.T) {
		cloud := &fipReadinessCloud{faultCloud: &faultCloud{}, phase: fipPhaseEmptyIP}
		r, dir := faultToolsRegistryOver(t, cloud)
		plan := withOwnerSSHKey(faultPlan())
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}
		args := map[string]any{"plan_id": plan.PlanID, "confirmed": true}

		checkPending := func(step string) {
			t.Helper()
			text, isErr := r.handlers["deploy_apply"](context.Background(), args)
			if !isErr {
				t.Fatalf("%s: expected pending error, got: %s", step, text)
			}
			var obj map[string]any
			_ = json.Unmarshal([]byte(text), &obj)
			if obj["status"] == "running" {
				t.Fatalf("%s: unexpectedly reported status=running: %s", step, text)
			}
			if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
				t.Fatalf("%s: plan deleted prematurely: %v", step, err)
			}
			sf, err := state.Read(state.DefaultPath(dir))
			if err != nil || sf.ActiveDeployment() == nil || sf.ActiveDeployment().FloatingIPID != "fip-target-1" {
				t.Fatalf("%s: state = %+v (err=%v), want FloatingIPID=fip-target-1", step, sf, err)
			}
			if cloud.fipCreateCnt != 1 || cloud.vmCreateCnt != 1 {
				t.Fatalf("%s: CreateVM=%d CreateFloatingIP=%d, want 1 and 1", step, cloud.vmCreateCnt, cloud.fipCreateCnt)
			}
		}

		// 1. Empty IP on POST response.
		checkPending("empty_ip")

		// 2. Non-empty IP, but state=creating and unbound.
		cloud.mu.Lock()
		cloud.phase = fipPhaseUnboundCreatingWithIP
		cloud.mu.Unlock()
		checkPending("non_empty_ip_unbound_creating")

		// 3. Another FIP ID appears on VMDetail while target FIP is still creating.
		cloud.mu.Lock()
		cloud.phase = fipPhaseForeignFIPAttached
		cloud.mu.Unlock()
		checkPending("different_fip_attached")

		// 4. Target FIP is now bound with confirmed IP -> completes with 1 POST.
		cloud.mu.Lock()
		cloud.phase = fipPhaseTargetBound
		cloud.mu.Unlock()
		doneText, doneErr := r.handlers["deploy_apply"](context.Background(), args)
		if doneErr {
			t.Fatalf("final retry failed: %s", doneText)
		}
		var done map[string]any
		_ = json.Unmarshal([]byte(doneText), &done)
		if done["status"] != "running" || done["floating_ip_id"] != "fip-target-1" || done["public_ip"] != "203.0.113.88" {
			t.Fatalf("final answer = %s, want running with fip-target-1 and 203.0.113.88", doneText)
		}
		if _, err := deployplan.Load(dir, plan.PlanID); err == nil {
			t.Fatal("plan should be deleted after confirmed binding")
		}
		if cloud.fipCreateCnt != 1 || cloud.vmCreateCnt != 1 {
			t.Fatalf("total writes: CreateVM=%d CreateFloatingIP=%d, want 1 and 1", cloud.vmCreateCnt, cloud.fipCreateCnt)
		}
	})

	t.Run("initial_post_with_non_empty_ip_creating_unbound_keeps_plan", func(t *testing.T) {
		cloud := &fipReadinessCloud{faultCloud: &faultCloud{}, phase: fipPhaseUnboundCreatingWithIP}
		r, dir := faultToolsRegistryOver(t, cloud)
		plan := withOwnerSSHKey(faultPlan())
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}
		args := map[string]any{"plan_id": plan.PlanID, "confirmed": true}
		text1, err1 := r.handlers["deploy_apply"](context.Background(), args)
		if !err1 {
			t.Fatalf("initial unbound creating FIP should keep plan: %s", text1)
		}
		if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
			t.Fatalf("plan deleted on unbound creating FIP: %v", err)
		}
		cloud.mu.Lock()
		cloud.phase = fipPhaseTargetBound
		cloud.mu.Unlock()
		text2, err2 := r.handlers["deploy_apply"](context.Background(), args)
		if err2 {
			t.Fatalf("retry after binding failed: %s", text2)
		}
		if cloud.fipCreateCnt != 1 {
			t.Fatalf("CreateFloatingIP = %d, want 1", cloud.fipCreateCnt)
		}
	})
}

type attachTrackingCloud struct {
	*faultCloud
	mu           sync.Mutex
	attachCalls  []string
	fipCreateCnt int
}

func (c *attachTrackingCloud) AttachFloatingIP(ctx context.Context, fipID, projectID, ifaceID, name string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	c.attachCalls = append(c.attachCalls, fipID)
	c.mu.Unlock()
	return c.faultCloud.AttachFloatingIP(ctx, fipID, projectID, ifaceID, name)
}

func (c *attachTrackingCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.mu.Lock()
	c.fipCreateCnt++
	c.mu.Unlock()
	return c.faultCloud.CreateFloatingIP(ctx, req)
}

func recordedPlanFIP(sf *state.File, plan *deployplan.Plan, vmID string) (fipID, boundVMID string, owned bool, pendingID, pendingVMID string) {
	fipID, boundVMID, owned, _, pendingID, pendingVMID, _ = recordedPlanFIPState(sf, plan, vmID)
	return fipID, boundVMID, owned, pendingID, pendingVMID
}

// Two different plans for the same VM name must not inherit an active
// deployment's FloatingIPID across plan_id boundaries or call AttachFloatingIP
// for the old plan's address.
func TestDeployApply_DifferentPlanID_DoesNotInheritOldFIPID(t *testing.T) {
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return errors.New("test no dial") }
	t.Cleanup(func() {
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	oldVMID := faultID(0x81)
	oldFIPID := "fip-from-plan-1"
	plan1 := withOwnerSSHKey(faultPlan())
	plan1.PlanID = "plan-111111111111"
	plan2 := withOwnerSSHKey(faultPlan())
	plan2.PlanID = "plan-222222222222"

	sf := &state.File{
		Version: state.CurrentVersion,
		Deployments: []state.DeploymentRecord{{
			ID:           oldVMID,
			VMID:         oldVMID,
			VMName:       plan1.VM.Name,
			PlanID:       plan1.PlanID,
			ProjectID:    faultProject,
			Region:       faultZone,
			FloatingIPID: oldFIPID,
			Status:       "running",
			Source:       state.SourceDeployApply,
			CreatedAt:    time.Now(),
		}},
	}

	if got, _, _, _, _ := recordedPlanFIP(sf, plan2, ""); got != "" {
		t.Fatalf("recordedPlanFIP(plan2) = %q, want empty string", got)
	}
	if got, _, _, _, _ := recordedPlanFIP(sf, plan1, faultID(0x82)); got != "" {
		t.Fatalf("recordedPlanFIP(plan1, otherVM) = %q, want empty string", got)
	}
	if got, _, _, _, _ := recordedPlanFIP(sf, plan1, oldVMID); got != oldFIPID {
		t.Fatalf("recordedPlanFIP(plan1, oldVMID) = %q, want %q", got, oldFIPID)
	}

	// End-to-end: old plan's FIP is available in the cloud; applying plan2
	// must NOT attach oldFIPID and must leave it untouched.
	base := &faultCloud{
		fips: []faultFIP{{
			ID:    oldFIPID,
			Name:  provision.FitName(plan1.VM.Name, "-fip"),
			IP:    "203.0.113.60",
			State: "available",
		}},
	}
	cloud := &attachTrackingCloud{faultCloud: base}
	r, dir := faultToolsRegistryOver(t, cloud)
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}
	if err := deployplan.Save(dir, plan2); err != nil {
		t.Fatal(err)
	}

	doneText, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
		"plan_id":   plan2.PlanID,
		"confirmed": true,
	})
	if isErr {
		t.Fatalf("plan2 deploy_apply failed: %s", doneText)
	}
	if len(cloud.attachCalls) != 0 {
		t.Fatalf("AttachFloatingIP calls = %v, want 0 for old plan's FIP", cloud.attachCalls)
	}
	if cloud.fipCreateCnt != 1 {
		t.Fatalf("CreateFloatingIP count = %d, want 1 new FIP for plan2", cloud.fipCreateCnt)
	}
	var done map[string]any
	_ = json.Unmarshal([]byte(doneText), &done)
	if done["floating_ip_id"] == oldFIPID {
		t.Fatalf("plan2 inherited oldFIPID %q: %s", oldFIPID, doneText)
	}
	base.mu.Lock()
	oldFIP := base.fips[0]
	base.mu.Unlock()
	if oldFIP.ID != oldFIPID || oldFIP.State != "available" || oldFIP.VMID != "" {
		t.Fatalf("old FIP was modified: %+v", oldFIP)
	}
}

// postFallbackDriftCloud refuses the upfront boot FIP reserve (HTTP 422), then
// occupies the base FIP name before post-boot assignFloatingIP lists FIPs.
type postFallbackDriftCloud struct {
	*faultCloud
	mu            sync.Mutex
	occupyName    string
	upfrontFailed bool
	drifted       bool
	fipCreateCnt  int
	postBootPosts int
}

func (c *postFallbackDriftCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.mu.Lock()
	c.fipCreateCnt++
	if req.InterfaceID == "" && !c.upfrontFailed {
		c.upfrontFailed = true
		c.mu.Unlock()
		return nil, clierrors.Wrap(clierrors.CodeAPIError, "upfront reserve refused", "", &provision.StatusError{Status: 422, Body: "cannot reserve upfront"})
	}
	if req.InterfaceID != "" {
		c.postBootPosts++
	}
	c.mu.Unlock()
	return c.faultCloud.CreateFloatingIP(ctx, req)
}

func (c *postFallbackDriftCloud) ListFloatingIPs(ctx context.Context, projectID string) ([]*provision.FloatingIP, error) {
	c.mu.Lock()
	if c.upfrontFailed && !c.drifted {
		c.drifted = true
		c.faultCloud.mu.Lock()
		c.faultCloud.fips = append(c.faultCloud.fips, faultFIP{
			ID:    "fip-post-fallback-racer",
			Name:  c.occupyName,
			IP:    "203.0.113.79",
			State: "in_use",
			VMID:  "vm-other",
		})
		c.faultCloud.mu.Unlock()
	}
	c.mu.Unlock()
	return c.faultCloud.ListFloatingIPs(ctx, projectID)
}

// After a refused upfront boot FIP reservation and VM boot, keeping the
// expected FIP choice must detect cloud list drift before sending the
// post-boot CreateFloatingIP POST (0 post-boot POSTs).
func TestPostFallbackFIPDrift_StopsBeforePOST(t *testing.T) {
	t.Run("provision", func(t *testing.T) {
		baseName := provision.DefaultBootFIPName("web")
		cloud := &postFallbackDriftCloud{
			faultCloud: &faultCloud{},
			occupyName: baseName,
		}
		r, _ := faultToolsRegistryOver(t, cloud)

		prevText, _ := r.handlers["provision"](context.Background(), map[string]any{"name": "web"})
		st1, _, fip1 := previewFloatingIPName(t, prevText)
		if st1 != "confirmation_required" || fip1 != baseName {
			t.Fatalf("initial preview = (%q, %q), want (confirmation_required, %q)", st1, fip1, baseName)
		}

		driftText, driftErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true})
		if !driftErr {
			t.Fatalf("provision proceeded past post-fallback FIP drift: %s", driftText)
		}
		var obj map[string]any
		_ = json.Unmarshal([]byte(driftText), &obj)
		if obj["status"] != "confirmation_required" {
			t.Fatalf("post-fallback drift answer = %s, want confirmation_required", driftText)
		}
		if cloud.postBootPosts != 0 {
			t.Fatalf("post-boot CreateFloatingIP calls = %d, want 0", cloud.postBootPosts)
		}
	})

	t.Run("deploy", func(t *testing.T) {
		deployDir := t.TempDir()
		composePath := filepath.Join(deployDir, "docker-compose.yml")
		if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		baseName := provision.DefaultBootFIPName("evo-demo")
		cloud := &postFallbackDriftCloud{
			faultCloud: &faultCloud{},
			occupyName: baseName,
		}
		r := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config: config.Config{
					ProjectID:   faultProject,
					ProjectName: "demo",
					Region:      faultZone,
					ImageID:     faultImage,
					Flavor:      "auto",
					KeyID:       "k",
					Secret:      "s",
					ComposeFile: composePath,
				},
				Auth:     staticToken{},
				Cloud:    cloud,
				Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
				StateDir: deployDir,
				Timings: engine.Timings{
					VMPollInterval:    time.Millisecond,
					VMPollTimeout:     time.Minute,
					FIPPollInterval:   time.Millisecond,
					IfacePollInterval: time.Millisecond,
					FIPRetryInterval:  time.Millisecond,
					FIPLookupInterval: time.Millisecond,
				},
			}, nil
		})
		r.SetStateDir(deployDir)

		prevText, _ := r.handlers["deploy"](context.Background(), map[string]any{"compose_file": composePath})
		st1, _, fip1 := previewFloatingIPName(t, prevText)
		if st1 != "confirmation_required" || fip1 != baseName {
			t.Fatalf("deploy initial preview = (%q, %q), want (confirmation_required, %q)", st1, fip1, baseName)
		}

		driftText, driftErr := r.handlers["deploy"](context.Background(), map[string]any{"compose_file": composePath, "confirmed": true})
		if !driftErr {
			t.Fatalf("deploy proceeded past post-fallback FIP drift: %s", driftText)
		}
		var obj map[string]any
		_ = json.Unmarshal([]byte(driftText), &obj)
		if obj["status"] != "confirmation_required" {
			t.Fatalf("deploy post-fallback drift answer = %s, want confirmation_required", driftText)
		}
		if cloud.postBootPosts != 0 {
			t.Fatalf("deploy post-boot CreateFloatingIP calls = %d, want 0", cloud.postBootPosts)
		}
	})
}

// When a remembered preview entry is evicted due to previewMax, a subsequent
// confirmed call for that client must return an updated confirmation_required
// preview rather than proceeding silently, while direct CLI --yes remains
// unaffected.
func TestPreviewSig_EvictedEntryReconfirmsWhileDirectCLIYesProceeds(t *testing.T) {
	cloud := &faultCloud{}
	r, _ := faultToolsRegistry(t, cloud)
	r.previewMax = 1

	ctxA := WithConsentSession(WithClientScope(t.Context(), "http:sess-a"), "a")
	ctxB := WithConsentSession(WithClientScope(t.Context(), "http:sess-b"), "b")

	// Session A previews "web".
	prevA, _ := r.handlers["provision"](ctxA, map[string]any{"name": "web"})
	if !strings.Contains(prevA, "confirmation_required") {
		t.Fatalf("session A preview = %s", prevA)
	}
	// Session B previews "api" -> evicts Session A's entry because previewMax=1.
	prevB, _ := r.handlers["provision"](ctxB, map[string]any{"name": "api"})
	if !strings.Contains(prevB, "confirmation_required") {
		t.Fatalf("session B preview = %s", prevB)
	}

	// Session A confirms after eviction -> must re-confirm, 0 writes.
	evictedAns, evictedErr := r.handlers["provision"](ctxA, map[string]any{"name": "web", "confirmed": true, "preview_id": decode(t, prevA)["preview_id"]})
	if !evictedErr || !strings.Contains(evictedAns, "confirmation_required") {
		t.Fatalf("evicted confirm = (err=%v, %s), want confirmation_required", evictedErr, evictedAns)
	}
	for _, call := range cloud.callLog() {
		if call == "CreateVM" || call == "CreateFloatingIP" {
			t.Fatalf("evicted confirm caused write %q: %v", call, cloud.callLog())
		}
	}

	// Direct CLI --yes still works without prior preview.
	var buf bytes.Buffer
	cliCtx := WithCaller(context.Background(), &Caller{
		Yes:     true,
		Printer: output.NewWithWriter(&buf, output.ModeText, false),
	})
	cliAns, cliErr := withTestApproval(r.handlers["provision"])(cliCtx, map[string]any{"name": "web", "confirmed": true})
	if cliErr || strings.Contains(cliAns, "confirmation_required") {
		t.Fatalf("direct CLI --yes failed: (err=%v, %s)", cliErr, cliAns)
	}
}

func shortenDeployApplyWaits(t *testing.T) {
	t.Helper()
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return errors.New("test no dial") }
	t.Cleanup(func() {
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})
}

func makeNamedPlan(name string) *deployplan.Plan {
	p := withOwnerSSHKey(faultPlan())
	p.VM.Name = name
	return p
}

// An older plan carrying attach_fip_id whose attachment is still pending
// must store the continuation ID separately from release provenance
// (FloatingIPExternal=true, FloatingIPID=""). After retry and restart, default
// destroy must send 0 DeleteFloatingIP calls. Likewise, an older state record
// lacking FloatingIPOwned provenance must give 0 DELETE on default destroy.
func TestDeployApply_LegacyAttachFIPID_PendingToReadyAndRestartDestroyZeroDelete(t *testing.T) {
	shortenDeployApplyWaits(t)

	const userFIPID = "fip-user-attach-1"
	const userFIPName = "corp-prod-ip"
	const userFIPAddr = "203.0.113.88"

	var fipReady atomic.Bool
	var deleteFIPCalls atomic.Int32
	base := &faultCloud{}
	cloud := &legacyAttachFIPCloud{
		faultCloud:     base,
		fipID:          userFIPID,
		fipName:        userFIPName,
		fipAddr:        userFIPAddr,
		ready:          &fipReady,
		deleteFIPCalls: &deleteFIPCalls,
	}
	r, dir := faultToolsRegistryOver(t, cloud)

	plan := makeNamedPlan("legacy-attach")
	plan.Network.AttachFIPID = userFIPID
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}

	// Step 1: FIP is still attaching -> plan kept, PendingFloatingIPID saved,
	// FloatingIPID stays empty and FloatingIPExternal=true.
	_, isErr1 := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID, "confirmed": true})
	if !isErr1 {
		t.Fatalf("step 1 (attaching attach_fip_id): expected pending error")
	}
	sf1, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	rec1 := sf1.ActiveDeployment()
	if rec1 == nil || rec1.FloatingIPID != "" || !rec1.FloatingIPExternal || rec1.FloatingIPOwned || rec1.PendingFloatingIPID != userFIPID {
		t.Fatalf("step 1 state = %+v, want FloatingIPID=\"\" FloatingIPExternal=true FloatingIPOwned=false PendingFloatingIPID=%q", rec1, userFIPID)
	}
	if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
		t.Fatalf("plan not preserved while attach_fip_id pending: %v", err)
	}

	// Step 2 (restart Registry): FIP is now in_use on the VM -> completes with
	// FloatingIPID="", FloatingIPExternal=true, FloatingIPOwned=false, 0 CreateFloatingIP.
	fipReady.Store(true)
	r2 := faultToolsRegistryAt(t, cloud, dir)
	doneText, doneErr := r2.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID, "confirmed": true})
	if doneErr {
		t.Fatalf("step 2 (ready attach_fip_id) failed: %s", doneText)
	}
	sf2, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	rec2 := sf2.ActiveDeployment()
	if rec2 == nil || rec2.VMIP != userFIPAddr || rec2.FloatingIPID != "" || !rec2.FloatingIPExternal || rec2.FloatingIPOwned || rec2.PendingFloatingIPID != "" {
		t.Fatalf("step 2 state = %+v, want VMIP=%q FloatingIPID=\"\" FloatingIPExternal=true FloatingIPOwned=false PendingFloatingIPID=\"\"", rec2, userFIPAddr)
	}
	for _, call := range base.callLog() {
		if call == "CreateFloatingIP" {
			t.Fatalf("unexpected CreateFloatingIP for attach_fip_id plan: %v", base.callLog())
		}
	}

	// Step 3 (restart Registry): default addressed destroy must send 0 DeleteFloatingIP.
	r3 := faultToolsRegistryAt(t, cloud, dir)
	destroyText, destroyErr := r3.handlers["destroy"](context.Background(), map[string]any{"vm_id": rec2.VMID, "confirmed": true})
	if destroyErr {
		t.Fatalf("default destroy failed: %s", destroyText)
	}
	if deleteFIPCalls.Load() != 0 {
		t.Fatalf("DeleteFloatingIP calls = %d, want 0 for external attach_fip_id", deleteFIPCalls.Load())
	}

	// Also verify an older state file that erroneously recorded a user FIP ID
	// without FloatingIPOwned provenance gives 0 DELETE on addressed destroy.
	legacyVMID := faultID(0x77)
	legacyBase := &faultCloud{
		vms: []faultVM{{ID: legacyVMID, Name: "legacy-app", Status: "running", CreatedAt: time.Now()}},
	}
	legacyCloud := &legacyAttachFIPCloud{
		faultCloud:     legacyBase,
		fipID:          userFIPID,
		fipName:        userFIPName,
		fipAddr:        userFIPAddr,
		ready:          &fipReady,
		deleteFIPCalls: &deleteFIPCalls,
	}
	_, legacyDir := faultToolsRegistryOver(t, legacyCloud)
	sfLegacy := &state.File{Version: 1}
	sfLegacy.UpsertDeployment(state.DeploymentRecord{
		ID: legacyVMID, VMID: legacyVMID, VMName: "legacy-app", VMIP: userFIPAddr,
		FloatingIPID: userFIPID, Source: state.SourceDeployApply, PlanID: "plan-old-1",
		ProjectID: faultProject, Region: faultZone, Status: "running", CreatedAt: time.Now(),
	})
	if err := state.Write(state.DefaultPath(legacyDir), sfLegacy); err != nil {
		t.Fatal(err)
	}
	rLegacyRestart := faultToolsRegistryAt(t, legacyCloud, legacyDir)
	dText, dErr := rLegacyRestart.handlers["destroy"](context.Background(), map[string]any{"vm_id": legacyVMID, "confirmed": true})
	if dErr {
		t.Fatalf("legacy state addressed destroy failed: %s", dText)
	}
	if deleteFIPCalls.Load() != 0 {
		t.Fatalf("DeleteFloatingIP calls on legacy unknown-provenance state = %d, want 0", deleteFIPCalls.Load())
	}
}

type legacyAttachFIPCloud struct {
	*faultCloud
	fipID          string
	fipName        string
	fipAddr        string
	ready          *atomic.Bool
	deleteFIPCalls *atomic.Int32
}

func (c *legacyAttachFIPCloud) GetVMDetail(ctx context.Context, vmID string) (*provision.VMDetail, error) {
	detail, err := c.faultCloud.GetVMDetail(ctx, vmID)
	if err != nil || detail == nil {
		return detail, err
	}
	if len(detail.Interfaces) > 0 {
		if c.ready.Load() {
			detail.Interfaces[0].FloatingIP = &provision.IfaceFloatingIP{ID: c.fipID, Name: c.fipName, IPAddress: c.fipAddr, State: "in_use"}
		} else {
			detail.Interfaces[0].FloatingIP = &provision.IfaceFloatingIP{ID: c.fipID, Name: c.fipName, State: "attaching"}
		}
	}
	return detail, nil
}

func (c *legacyAttachFIPCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	if id == c.fipID {
		vmID := ""
		c.mu.Lock()
		if len(c.vms) > 0 {
			vmID = c.vms[0].ID
		}
		c.mu.Unlock()
		if c.ready.Load() {
			return &provision.FloatingIP{ID: c.fipID, Name: c.fipName, IPAddress: c.fipAddr, State: "in_use", VM: json.RawMessage(fmt.Sprintf(`{"id":%q}`, vmID))}, nil
		}
		return &provision.FloatingIP{ID: c.fipID, Name: c.fipName, State: "attaching"}, nil
	}
	return c.faultCloud.GetFloatingIP(ctx, id)
}

func (c *legacyAttachFIPCloud) ListFloatingIPs(ctx context.Context, projectID string) ([]*provision.FloatingIP, error) {
	f, _ := c.GetFloatingIP(ctx, c.fipID)
	return []*provision.FloatingIP{f}, nil
}

func (c *legacyAttachFIPCloud) DeleteFloatingIP(ctx context.Context, id, projectID string) error {
	c.deleteFIPCalls.Add(1)
	return c.faultCloud.DeleteFloatingIP(ctx, id, projectID)
}

func faultToolsRegistryAt(t *testing.T, cloud provision.CloudAPI, dir string) *Registry {
	t.Helper()
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config:   config.Config{ProjectID: faultProject, Region: faultZone, KeyID: "k", Secret: "s", Flavor: "lowcost10-1-1", Image: faultImage},
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			StateDir: dir,
			Timings: engine.Timings{
				VMPollInterval:      time.Millisecond,
				VMPollTimeout:       time.Minute,
				FIPPollInterval:     time.Millisecond,
				IfacePollInterval:   time.Millisecond,
				FIPRetryInterval:    time.Millisecond,
				FIPLookupInterval:   time.Millisecond,
				DestroyPollInterval: time.Millisecond,
				DestroyPollTimeout:  time.Second,
			},
		}, nil
	})
	r.SetStateDir(dir)
	return r
}

// In addressed destroy, a conflicting receipt must remain on disk after VM
// deletion and FIP detachment, so a second addressed destroy after re-reading
// state still sends 0 DELETE for the disputed address.
func TestDestroyAddressed_ConflictingReceiptSurvivesDetachmentAcrossRetries(t *testing.T) {
	const vmID = "00000000-0000-4000-8000-000000000091"
	const disputedID = "fip-disputed-addr"
	const receiptID = "fip-receipt-other"
	const fipName = "web-fip"

	var vmDeleted atomic.Bool
	var disputedDeletes atomic.Int32
	base := &faultCloud{
		vms: []faultVM{{ID: vmID, Name: "web", Status: "running", CreatedAt: time.Now()}},
	}
	cloud := &detachingConflictCloud{
		faultCloud:      base,
		vmID:            vmID,
		disputedID:      disputedID,
		fipName:         fipName,
		vmDeleted:       &vmDeleted,
		disputedDeletes: &disputedDeletes,
	}
	r, dir := faultToolsRegistryOver(t, cloud)

	sf := &state.File{Version: 1}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID: vmID, VMID: vmID, VMName: "web", VMIP: "203.0.113.78",
		FloatingIPID: disputedID, FloatingIPOwned: true,
		ProjectID: faultProject, Region: faultZone, Status: "running", CreatedAt: time.Now(),
	})
	sf.LostFloatingIPs = append(sf.LostFloatingIPs, state.LostFloatingIP{
		Name: fipName, ID: receiptID, ProjectID: faultProject, VMName: "web", VMID: vmID, RequestedAt: time.Now(),
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	// First addressed destroy: VM deleted, FIP detached -> 0 DELETE, receipt kept.
	_, _ = r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
	if disputedDeletes.Load() != 0 {
		t.Fatalf("after first destroy: DELETE count = %d, want 0", disputedDeletes.Load())
	}
	sf1, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if len(sf1.LostFloatingIPs) != 1 || sf1.LostFloatingIPs[0].ID != receiptID {
		t.Fatalf("after first destroy: receipts = %+v, want %q preserved", sf1.LostFloatingIPs, receiptID)
	}

	// Second addressed destroy (fresh Registry re-reading state from disk):
	// still 0 DELETE and receipt still preserved.
	r2 := faultToolsRegistryAt(t, cloud, dir)
	_, _ = r2.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
	if disputedDeletes.Load() != 0 {
		t.Fatalf("after second destroy: DELETE count = %d, want 0", disputedDeletes.Load())
	}
	sf2, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if len(sf2.LostFloatingIPs) != 1 || sf2.LostFloatingIPs[0].ID != receiptID {
		t.Fatalf("after second destroy: receipts = %+v, want %q preserved", sf2.LostFloatingIPs, receiptID)
	}
}

type detachingConflictCloud struct {
	*faultCloud
	vmID            string
	disputedID      string
	fipName         string
	vmDeleted       *atomic.Bool
	disputedDeletes *atomic.Int32
}

func (c *detachingConflictCloud) DeleteVMInProject(ctx context.Context, vmID, projectID string) error {
	if c.vmDeleted.Load() {
		return clierrors.New(clierrors.CodeVMNotFound, "gone", "")
	}
	c.vmDeleted.Store(true)
	c.mu.Lock()
	c.vms = nil
	c.mu.Unlock()
	return nil
}

func (c *detachingConflictCloud) GetVM(ctx context.Context, vmID string) (*provision.VM, error) {
	if c.vmDeleted.Load() {
		return nil, clierrors.New(clierrors.CodeVMNotFound, "gone", "")
	}
	return c.faultCloud.GetVM(ctx, vmID)
}

func (c *detachingConflictCloud) ListFloatingIPs(ctx context.Context, projectID string) ([]*provision.FloatingIP, error) {
	f := &provision.FloatingIP{ID: c.disputedID, Name: c.fipName, IPAddress: "203.0.113.78", State: "in_use", VM: json.RawMessage(fmt.Sprintf(`{"id":%q}`, c.vmID))}
	if c.vmDeleted.Load() {
		f.State = "available"
		f.VM = nil
	}
	return []*provision.FloatingIP{f}, nil
}

func (c *detachingConflictCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	if id == c.disputedID {
		list, _ := c.ListFloatingIPs(ctx, faultProject)
		return list[0], nil
	}
	return nil, clierrors.New(clierrors.CodeNotFound, "gone", "")
}

func (c *detachingConflictCloud) DeleteFloatingIP(ctx context.Context, id, projectID string) error {
	if id == c.disputedID {
		c.disputedDeletes.Add(1)
	}
	return nil
}

// When a second plan adopts the SAME stopped VM originally created by a
// first plan, saving state for plan2 must preserve the VM's recorded evo-owned
// FloatingIPID across plan_id change; after restart, plan2 reuses that free
// FIP instead of creating a second paid address and orphaning the old one.
func TestDeployApply_StoppedVMAdoptedBySecondPlan_PreservesOwnedFIPAfterRestart(t *testing.T) {
	shortenDeployApplyWaits(t)

	const vmID = "00000000-0000-4000-8000-000000000083"
	const oldFIPID = "fip-plan1-free"

	base := &faultCloud{
		vms: []faultVM{{ID: vmID, Name: "same-vm", Status: "stopped", CreatedAt: time.Now()}},
		fips: []faultFIP{{
			ID:    oldFIPID,
			Name:  "same-vm-fip",
			IP:    "203.0.113.65",
			State: "available",
		}},
	}
	cloud := &attachTrackingCloud{faultCloud: base}
	r, dir := faultToolsRegistryOver(t, cloud)

	plan1 := makeNamedPlan("same-vm")
	plan1.PlanID = "plan-111111111111"
	plan2 := makeNamedPlan("same-vm")
	plan2.PlanID = "plan-222222222222"
	if err := deployplan.Save(dir, plan2); err != nil {
		t.Fatal(err)
	}

	sf := &state.File{Version: 1}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID: vmID, VMID: vmID, VMName: "same-vm", PlanID: plan1.PlanID,
		ProjectID: faultProject, Region: faultZone,
		FloatingIPID: oldFIPID, FloatingIPOwned: true,
		Status: "running", Source: state.SourceDeployApply, CreatedAt: time.Now(),
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	// Step 1: plan2 adopts the stopped VM -> returns stopped status, keeps plan2,
	// and preserves the VM's recorded evo-owned oldFIPID.
	adoptText, adoptErr := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan2.PlanID, "confirmed": true})
	if !adoptErr || !strings.Contains(adoptText, `"vm_status": "stopped"`) {
		t.Fatalf("stopped VM adopt by plan2 = (err=%v, %s), want stopped error", adoptErr, adoptText)
	}
	sfAfterAdopt, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	rec := sfAfterAdopt.FindDeployment(vmID)
	if rec == nil || rec.PlanID != plan2.PlanID || rec.FloatingIPID != oldFIPID || !rec.FloatingIPOwned {
		t.Fatalf("after stopped adopt by plan2: record = %+v, want PlanID=%q FloatingIPID=%q FloatingIPOwned=true", rec, plan2.PlanID, oldFIPID)
	}

	// Step 2 (restart): VM is now running; apply plan2 again -> must reuse oldFIPID
	// with 0 second paid CreateFloatingIP calls.
	base.mu.Lock()
	base.vms[0].Status = "running"
	base.mu.Unlock()
	rRestart := faultToolsRegistryAt(t, cloud, dir)
	doneText, doneErr := rRestart.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan2.PlanID, "confirmed": true})
	if doneErr {
		t.Fatalf("plan2 apply after restart failed: %s", doneText)
	}
	if cloud.fipCreateCnt != 0 {
		t.Fatalf("CreateFloatingIP count = %d, want 0 (must reuse %q)", cloud.fipCreateCnt, oldFIPID)
	}
	reused := false
	for _, id := range cloud.attachCalls {
		if id == oldFIPID {
			reused = true
		}
	}
	if !reused {
		t.Fatalf("plan2 did not attach recorded owned FIP %q: %v", oldFIPID, cloud.attachCalls)
	}
	sfAfterDone, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	recDone := sfAfterDone.FindDeployment(vmID)
	if recDone == nil || recDone.FloatingIPID != oldFIPID || !recDone.FloatingIPOwned {
		t.Fatalf("after plan2 apply: record = %+v, want FloatingIPID=%q FloatingIPOwned=true", recDone, oldFIPID)
	}
}

func TestDeployApply_StoppedVMKeepsPendingExternalFIPAcrossPlans(t *testing.T) {
	shortenDeployApplyWaits(t)
	for _, tc := range []struct {
		status, previousIP string
		conflict           bool
	}{
		{"attaching", "", false},
		{"creating", "", false},
		{"attaching", "203.0.113.24", true},
		{"creating", "203.0.113.24", false},
	} {
		t.Run(tc.status+"/"+tc.previousIP, func(t *testing.T) {
			vmID, fipID := faultID(0x84), faultID(0x85)
			plan := makeNamedPlan("resume-vm")
			plan.PlanID = "plan-222222222222"
			cloud := &faultCloud{
				vms:  []faultVM{{ID: vmID, Name: plan.VM.Name, Status: "stopped", CreatedAt: time.Now()}},
				fips: []faultFIP{{ID: fipID, Name: "reserved", State: tc.status}},
			}
			r, dir := faultToolsRegistry(t, cloud)
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}
			path := state.DefaultPath(dir)
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID: vmID, VMID: vmID, VMName: plan.VM.Name, VMIP: tc.previousIP, PlanID: "plan-111111111111",
				ProjectID: faultProject, Region: faultZone, Source: state.SourceDeployApply,
				PendingFloatingIPID: fipID, FloatingIPExternal: true, FloatingIPConflict: tc.conflict,
				Status: "creating", CreatedAt: time.Now(),
			})
			if err := state.Write(path, sf); err != nil {
				t.Fatal(err)
			}
			checkPending := func() {
				t.Helper()
				got, err := state.Read(path)
				if err != nil {
					t.Fatal(err)
				}
				d := got.FindDeployment(vmID)
				if d == nil || d.PlanID != plan.PlanID || d.PendingFloatingIPID != fipID ||
					d.FloatingIPConflict != tc.conflict || !d.FloatingIPExternal || d.FloatingIPOwned || d.FloatingIPID != "" || d.VMIP != "" {
					t.Errorf("pending external floating IP lost or promoted: %+v", d)
				}
			}
			apply := func(r *Registry) (string, bool) {
				return r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID, "confirmed": true})
			}
			if text, failed := apply(r); !failed || !strings.Contains(text, `"vm_status": "stopped"`) {
				t.Fatalf("expected stopped VM, got %s", text)
			}
			checkPending()
			cloud.mu.Lock()
			cloud.vms[0].Status = "running"
			cloud.mu.Unlock()
			if text, failed := apply(faultToolsRegistryAt(t, cloud, dir)); !failed {
				t.Errorf("expected pending address after restart, got %s", text)
			}
			checkPending()
			restarted := faultToolsRegistryAt(t, cloud, dir)
			if text, failed := restarted.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true}); failed {
				t.Errorf("destroy: %s", text)
			}
			for _, call := range cloud.callLog() {
				if call == "CreateFloatingIP" || call == "DeleteFloatingIP" || call == "AttachFloatingIP" {
					t.Fatalf("unexpected %s for pending external address: %v", call, cloud.callLog())
				}
			}
		})
	}
}

// When ListFloatingIPs fails, both provision and deploy must stop
// before the first paid CreateFloatingIP or CreateVM POST (0/0).
func TestProvisionAndDeploy_ListFloatingIPsFailure_StopsBeforePaidPOST(t *testing.T) {
	t.Run("provision", func(t *testing.T) {
		base := &faultCloud{}
		cloud := &failingFIPListCloud{faultCloud: base}
		cloud.failList.Store(true)
		r, _ := faultToolsRegistryOver(t, cloud)

		prevText, _ := r.handlers["provision"](context.Background(), map[string]any{"name": "web"})
		if !strings.Contains(prevText, "confirmation_required") {
			t.Fatalf("provision preview = %s, want confirmation_required", prevText)
		}
		errText, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true})
		if !isErr {
			t.Fatalf("confirmed provision with failing ListFloatingIPs unexpectedly succeeded: %s", errText)
		}
		for _, call := range base.callLog() {
			if call == "CreateFloatingIP" || call == "CreateVM" {
				t.Fatalf("provision sent paid write %q after ListFloatingIPs failure: %v", call, base.callLog())
			}
		}
	})

	t.Run("deploy", func(t *testing.T) {
		deployDir := t.TempDir()
		composePath := filepath.Join(deployDir, "docker-compose.yml")
		if err := os.WriteFile(composePath, []byte("services:\n  app:\n    image: nginx:alpine\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		base := &faultCloud{}
		cloud := &failingFIPListCloud{faultCloud: base}
		cloud.failList.Store(true)
		r := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config: config.Config{
					ProjectID:   faultProject,
					Region:      faultZone,
					KeyID:       "k",
					Secret:      "s",
					Flavor:      "low-1-1",
					Image:       faultImage,
					ComposeFile: composePath,
				},
				Auth:     staticToken{},
				Cloud:    cloud,
				Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
				StateDir: deployDir,
				Timings: engine.Timings{
					VMPollInterval:    time.Millisecond,
					VMPollTimeout:     time.Minute,
					FIPPollInterval:   time.Millisecond,
					IfacePollInterval: time.Millisecond,
					FIPRetryInterval:  time.Millisecond,
					FIPLookupInterval: time.Millisecond,
				},
			}, nil
		})
		r.SetStateDir(deployDir)

		prevText, _ := r.handlers["deploy"](context.Background(), map[string]any{"compose_file": composePath})
		if !strings.Contains(prevText, "confirmation_required") {
			t.Fatalf("deploy preview = %s, want confirmation_required", prevText)
		}
		errText, isErr := r.handlers["deploy"](context.Background(), map[string]any{"compose_file": composePath, "confirmed": true})
		if !isErr {
			t.Fatalf("confirmed deploy with failing ListFloatingIPs unexpectedly succeeded: %s", errText)
		}
		for _, call := range base.callLog() {
			if call == "CreateFloatingIP" || call == "CreateVM" {
				t.Fatalf("deploy sent paid write %q after ListFloatingIPs failure: %v", call, base.callLog())
			}
		}
	})
}

// deploy_apply must carry the chosen reuse action/ID to the
// reserve point so an attaching user FIP stays pending (plan preserved, 0
// CreateFloatingIP), a missing previous VM with a free FIP shows a create
// floating_ip_name in preview, and a disappearing reuse target triggers a fresh
// confirmation_required instead of a silent paid POST.
func TestDeployApply_ReuseActionEnforcedAtReservePoint(t *testing.T) {
	shortenDeployApplyWaits(t)

	t.Run("attaching_user_fip_keeps_plan_zero_create_post", func(t *testing.T) {
		const vmID = "00000000-0000-4000-8000-000000000095"
		const userFIPID = "fip-user-attaching"
		var ready atomic.Bool
		var deletes atomic.Int32
		base := &faultCloud{
			vms: []faultVM{{ID: vmID, Name: "attach-app", Status: "running", CreatedAt: time.Now()}},
		}
		cloud := &legacyAttachFIPCloud{
			faultCloud:     base,
			fipID:          userFIPID,
			fipName:        "user-attaching-fip",
			fipAddr:        "203.0.113.95",
			ready:          &ready,
			deleteFIPCalls: &deletes,
		}
		r, dir := faultToolsRegistryOver(t, cloud)
		plan := makeNamedPlan("attach-app")
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}
		sf := &state.File{Version: 1}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID: vmID, VMID: vmID, VMName: "attach-app", PlanID: plan.PlanID,
			ProjectID: faultProject, Region: faultZone, Status: "running",
			Source: state.SourceDeployApply, CreatedAt: time.Now(),
		})
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		// Preview selects reuse of the attaching FIP (omits floating_ip_name).
		prevText, _ := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID})
		st, _, prevFIP := previewFloatingIPName(t, prevText)
		if st != "confirmation_required" || prevFIP != "" {
			t.Fatalf("preview = (status=%q, fip=%q), want confirmation_required with omitted floating_ip_name", st, prevFIP)
		}

		// Confirmed apply with unchanged attaching state must NOT issue CreateFloatingIP and must keep the plan.
		_, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID, "confirmed": true})
		if !isErr {
			t.Fatalf("expected pending error while user FIP is still attaching")
		}
		for _, call := range base.callLog() {
			if call == "CreateFloatingIP" {
				t.Fatalf("unexpected CreateFloatingIP while user FIP was attaching: %v", base.callLog())
			}
		}
		if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
			t.Fatalf("plan was deleted while user FIP was still attaching: %v", err)
		}
	})

	t.Run("missing_previous_vm_with_free_fip_names_create_in_preview", func(t *testing.T) {
		const oldVMID = "00000000-0000-4000-8000-000000000096"
		const oldFIPID = "fip-old-free"
		base := &faultCloud{
			// Old VM is already gone from the cloud; its old FIP is free.
			fips: []faultFIP{{ID: oldFIPID, Name: "recreate-app-fip", IP: "203.0.113.96", State: "available"}},
		}
		r, dir := faultToolsRegistryOver(t, base)
		plan := makeNamedPlan("recreate-app")
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}
		sf := &state.File{Version: 1}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID: oldVMID, VMID: oldVMID, VMName: "recreate-app", PlanID: plan.PlanID,
			ProjectID: faultProject, Region: faultZone, FloatingIPID: oldFIPID, FloatingIPOwned: true,
			Status: "running", Source: state.SourceDeployApply, CreatedAt: time.Now(),
		})
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		// Preview must show the next free floating_ip_name (create action), NOT omit it!
		prevText, _ := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID})
		st, _, prevFIP := previewFloatingIPName(t, prevText)
		wantName := provision.NextFIPName("recreate-app-fip", 1)
		if st != "confirmation_required" || prevFIP != wantName {
			t.Fatalf("preview when old VM is gone = (status=%q, fip=%q), want (confirmation_required, %q)", st, prevFIP, wantName)
		}
	})

	t.Run("reuse_target_disappears_before_reserve_reconfirms_without_post", func(t *testing.T) {
		const vmID = "00000000-0000-4000-8000-000000000097"
		const goneFIPID = "fip-disappears"
		base := &faultCloud{
			vms: []faultVM{{ID: vmID, Name: "vanish-app", Status: "running", CreatedAt: time.Now()}},
		}
		cloud := &disappearingReuseCloud{faultCloud: base, fipID: goneFIPID}
		r, dir := faultToolsRegistryOver(t, cloud)
		plan := makeNamedPlan("vanish-app")
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}
		sf := &state.File{Version: 1}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID: vmID, VMID: vmID, VMName: "vanish-app", PlanID: plan.PlanID,
			ProjectID: faultProject, Region: faultZone, FloatingIPID: goneFIPID, FloatingIPOwned: true,
			Status: "running", Source: state.SourceDeployApply, CreatedAt: time.Now(),
		})
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		// Preview sees goneFIPID as reusable.
		prevText, _ := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID})
		st, _, prevFIP := previewFloatingIPName(t, prevText)
		if st != "confirmation_required" || prevFIP != "" {
			t.Fatalf("preview = (%q, %q), want confirmation_required with omitted floating_ip_name", st, prevFIP)
		}

		// Confirmed apply: preflight still sees goneFIPID, then GetFloatingIP
		// returns 404 inside ensureFloatingIP -> must NOT call CreateFloatingIP,
		// must keep the plan and return confirmation_required with floating_ip_name.
		ansText, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": plan.PlanID, "confirmed": true})
		if !isErr {
			t.Fatalf("expected confirmation_required when reuse target disappeared, got success: %s", ansText)
		}
		st2, _, newFIP := previewFloatingIPName(t, ansText)
		if st2 != "confirmation_required" || newFIP != "vanish-app-fip" {
			t.Fatalf("answer after disappeared reuse = (%q, %q), want (confirmation_required, vanish-app-fip): %s", st2, newFIP, ansText)
		}
		for _, call := range base.callLog() {
			if call == "CreateFloatingIP" {
				t.Fatalf("unexpected CreateFloatingIP when reuse target disappeared: %v", base.callLog())
			}
		}
		if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
			t.Fatalf("plan was deleted after reuse->create change: %v", err)
		}
	})
}

type disappearingReuseCloud struct {
	*faultCloud
	fipID string
	gets  atomic.Int32
}

func (c *disappearingReuseCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	if id == c.fipID {
		// Calls 1 (preview) and 2 (apply preflight) see the FIP; call 3 (ensureFloatingIP) gets 404.
		if c.gets.Add(1) <= 2 {
			return &provision.FloatingIP{ID: c.fipID, Name: "vanish-app-fip", IPAddress: "203.0.113.97", State: "available"}, nil
		}
		return nil, clierrors.New(clierrors.CodeNotFound, "not found", "")
	}
	return c.faultCloud.GetFloatingIP(ctx, id)
}

// After >1024 stale markers set previewStaleAll, a stateless (and named)
// client must still be able to confirm its own freshly obtained preview, while
// an evicted/unknown key still fails closed.
func TestPreviewSig_StaleAllDoesNotBlockFreshStatelessConfirm(t *testing.T) {
	r := New(nil)
	r.previewMax = 2

	// Trigger > maxPreviewStaleKeys stale markers so previewStaleAll becomes true.
	for i := 0; i < maxPreviewStaleKeys+10; i++ {
		sCtx := WithClientScope(context.Background(), fmt.Sprintf("http:stateless:old-%d", i))
		r.rememberPreviewSig(sCtx, fmt.Sprintf("old-key-%d", i), fmt.Sprintf("sig-%d", i))
	}
	r.previewMu.Lock()
	staleAll := r.previewStaleAll
	r.previewMu.Unlock()
	if !staleAll {
		t.Fatalf("expected previewStaleAll to be true after >%d evictions", maxPreviewStaleKeys)
	}

	// Evicted key must still be reported stale.
	checkOldCtx := WithClientScope(context.Background(), "http:stateless:check-old")
	if _, st := r.checkPreviewSig(checkOldCtx, "old-key-0"); st != previewSigStale {
		t.Fatalf("evicted key status = %v, want previewSigStale", st)
	}

	// Fresh stateless preview must confirm cleanly both with its preview_token
	// and without a token (when unambiguous).
	freshCtx1 := WithClientScope(context.Background(), "http:stateless:fresh-1")
	tok := r.rememberPreviewSig(freshCtx1, "fresh-key", "fresh-sig")
	if tok == "" {
		t.Fatalf("expected non-empty preview_token for stateless scope")
	}
	freshCtx2 := WithClientScope(context.Background(), "http:stateless:fresh-2")
	if got, st := r.checkPreviewSigWithToken(freshCtx2, "fresh-key", tok); st != previewSigValid || got != "fresh-sig" {
		t.Fatalf("fresh stateless token confirm = (%q, %v), want (fresh-sig, previewSigValid)", got, st)
	}
	if got, st := r.checkPreviewSig(freshCtx2, "fresh-key"); st != previewSigValid || got != "fresh-sig" {
		t.Fatalf("fresh stateless confirm after previewStaleAll = (%q, %v), want (fresh-sig, previewSigValid)", got, st)
	}

	// Fresh Registry (server restart) must reject the pre-restart token.
	rRestart := New(nil)
	if _, st := rRestart.checkPreviewSigWithToken(freshCtx2, "fresh-key", tok); st != previewSigStale {
		t.Fatalf("pre-restart token on fresh Registry = %v, want previewSigStale", st)
	}
}

func TestPreviewTokenFor_ScopedByKeyAndSig(t *testing.T) {
	sig := `action=create|id=""|fip="qa-vm-fip-r1"`
	tokA := previewTokenFor("deploy_apply|/dir|proj-1|plan-111111111111|digest-a", sig, "nonce-1")
	tokB := previewTokenFor("deploy_apply|/dir|proj-1|plan-222222222222|digest-b", sig, "nonce-1")
	tokProj := previewTokenFor("deploy_apply|/dir|proj-2|plan-111111111111|digest-a", sig, "nonce-1")
	tokDisk := previewTokenFor("deploy_apply|/dir|proj-1|plan-111111111111|digest-50gb", sig, "nonce-1")
	tokReissue := previewTokenFor("deploy_apply|/dir|proj-1|plan-111111111111|digest-a", sig, "nonce-2")
	if tokA == tokB || tokA == tokProj || tokA == tokDisk || tokB == tokProj || tokB == tokDisk || tokProj == tokDisk || tokA == tokReissue {
		t.Fatalf("expected distinct tokens for distinct keys/nonces, got A=%q B=%q proj=%q disk=%q reissue=%q", tokA, tokB, tokProj, tokDisk, tokReissue)
	}
}

type disappearingReuseSaveFailCloud struct {
	*faultCloud
	fipID       string
	gets        atomic.Int32
	onDisappear func()
}

func (c *disappearingReuseSaveFailCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	if id == c.fipID {
		// Calls 1 (preview), 2 (confirmed preview), and 3 (applyWithPlanLock preflight)
		// see the FIP; call 4 (ensureFloatingIP inside applyDeployPlan) gets 404.
		n := c.gets.Add(1)
		if n <= 3 {
			return &provision.FloatingIP{ID: c.fipID, Name: "vanish-save-fip", IPAddress: "203.0.113.97", State: "available"}, nil
		}
		if n == 4 && c.onDisappear != nil {
			c.onDisappear()
		}
		return nil, clierrors.New(clierrors.CodeNotFound, "not found", "")
	}
	return c.faultCloud.GetFloatingIP(ctx, id)
}

// When a running VM's reusable FIP disappears and persisting the updated
// preview into the plan file fails, deploy_apply must return an error without
// preview_token or --confirm-preview, perform 0 CreateFloatingIP calls, and keep the plan.
func TestDeployApply_FIPActionChangedAfterVMRunning_SavePreviewError(t *testing.T) {
	vmID := faultID(0xe4)
	goneFIPID := faultID(0xf4)
	base := &faultCloud{
		vms: []faultVM{{ID: vmID, Name: "vanish-save", Status: "running", CreatedAt: time.Now()}},
	}
	cloud := &disappearingReuseSaveFailCloud{faultCloud: base, fipID: goneFIPID}
	r, dir := faultToolsRegistryOver(t, cloud)

	plan := &deployplan.Plan{
		PlanID:    "plan-e4e4e4e4e4e4",
		CreatedAt: time.Now().Add(-time.Minute),
		ExpiresAt: time.Now().Add(time.Hour),
		ProjectID: faultProject,
		VM: deployplan.VMSpec{
			Name:   "vanish-save",
			Flavor: deployplan.FlavorSpec{ID: faultFlavor, Name: "low-1-1", VCPUs: 1, RAMGB: 1},
			Image:  deployplan.RefSpec{ID: faultImage, Name: "Ubuntu-24.04"},
			Zone:   deployplan.RefSpec{ID: faultZone, Name: "ru.AZ-1"},
			Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
		},
		Network: deployplan.NetworkSpec{
			SubnetID:        faultSubnet,
			SecurityGroupID: faultSG,
			FloatingIP:      true,
		},
		SSH:        deployplan.SSHSpec{Login: "user1"},
		PublicKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
		MetaStatic: map[string]string{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"},
	}
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}
	sf := &state.File{Version: 1}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID: vmID, VMID: vmID, VMName: "vanish-save", PlanID: plan.PlanID,
		ProjectID: faultProject, Region: faultZone, FloatingIPID: goneFIPID, FloatingIPOwned: true,
		Status: "running", Source: state.SourceDeployApply, CreatedAt: time.Now(),
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	plansDir := filepath.Join(config.DataDir(dir), "plans")
	planPath := filepath.Join(plansDir, plan.PlanID+".json")
	cloud.onDisappear = func() {
		// Keep the plan intact while making its path unwritable on every OS.
		if err := os.Rename(planPath, planPath+".saved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(planPath, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	cliCtx := WithCaller(context.Background(), &Caller{Yes: true})
	// Call 1 (preview): sees goneFIPID as reusable.
	prevText, _ := r.handlers["deploy_apply"](cliCtx, map[string]any{"plan_id": plan.PlanID})
	if st, _, _ := previewFloatingIPName(t, prevText); st != "confirmation_required" {
		t.Fatalf("preview status = %q, want confirmation_required: %s", st, prevText)
	}

	// Call 2 (confirmed): preflight sees goneFIPID, ensureFloatingIP gets 404
	// and flips FIPActionChanged, then SaveFIPPreview fails.
	ansText, isErr := r.handlers["deploy_apply"](cliCtx, map[string]any{"plan_id": plan.PlanID, "confirmed": true})
	if err := os.Remove(planPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(planPath+".saved", planPath); err != nil {
		t.Fatal(err)
	}
	if !isErr {
		t.Fatalf("expected error on SaveFIPPreview failure, got non-error: %s", ansText)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(ansText), &m); err != nil {
		t.Fatalf("unmarshal error answer: %v\n%s", err, ansText)
	}
	if m["status"] != "error" {
		t.Fatalf("status = %v, want error: %s", m["status"], ansText)
	}
	if m["vm_id"] != vmID {
		t.Fatalf("vm_id = %v, want %q: %s", m["vm_id"], vmID, ansText)
	}
	if _, hasTok := m["preview_token"]; hasTok || strings.Contains(ansText, "--confirm-preview") {
		t.Fatalf("error answer leaked unusable preview_token or --confirm-preview: %s", ansText)
	}
	for _, call := range base.callLog() {
		if call == "CreateFloatingIP" {
			t.Fatalf("unexpected CreateFloatingIP on SaveFIPPreview failure: %v", base.callLog())
		}
	}
	if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
		t.Fatalf("plan was not preserved after SaveFIPPreview failure: %v", err)
	}
}

type lateFIPCollisionCloud struct {
	*faultCloud
	collisionName string
	otherVMID     string
	afterCreateVM func()
	onListFIPs    func(call int)
	listCalls     atomic.Int32
	injected      atomic.Bool
}

func (c *lateFIPCollisionCloud) ListFloatingIPs(ctx context.Context, projectID string) ([]*provision.FloatingIP, error) {
	n := int(c.listCalls.Add(1))
	if c.onListFIPs != nil {
		c.onListFIPs(n)
	}
	return c.faultCloud.ListFloatingIPs(ctx, projectID)
}

func (c *lateFIPCollisionCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	vm, err := c.faultCloud.CreateVM(ctx, req)
	if err == nil && c.injected.CompareAndSwap(false, true) {
		if c.afterCreateVM != nil {
			c.afterCreateVM()
		} else {
			c.mu.Lock()
			c.fips = append(c.fips, faultFIP{
				ID:    faultID(0xd9),
				Name:  c.collisionName,
				IP:    "203.0.113.199",
				State: "in_use",
				VMID:  c.otherVMID,
			})
			c.mu.Unlock()
		}
	}
	return vm, err
}

// If the preview-confirmed floating IP name ("web-fip") becomes occupied by
// another VM after CreateVM, deploy_apply must stop before POST /floating-ips,
// keep the plan, return confirmation_required with vm_id, plan_id, updated
// floating_ip_name ("web-fip-r1") and preview_token, and upon fresh consent
// reuse the created VM (1 CreateVM total) without creating a second VM.
func TestDeployApply_LateFIPNameCollisionAfterCreateVM(t *testing.T) {
	base := &faultCloud{}
	cloud := &lateFIPCollisionCloud{
		faultCloud:    base,
		collisionName: "web-fip",
		otherVMID:     faultID(0xbb),
	}
	r, dir := faultToolsRegistryOver(t, cloud)

	plan := &deployplan.Plan{
		PlanID:    "plan-f3f3f3f3f3f3",
		CreatedAt: time.Now().Add(-time.Minute),
		ExpiresAt: time.Now().Add(time.Hour),
		ProjectID: faultProject,
		VM: deployplan.VMSpec{
			Name:   "web",
			Flavor: deployplan.FlavorSpec{ID: faultFlavor, Name: "low-1-1", VCPUs: 1, RAMGB: 1},
			Image:  deployplan.RefSpec{ID: faultImage, Name: "Ubuntu-24.04"},
			Zone:   deployplan.RefSpec{ID: faultZone, Name: "ru.AZ-1"},
			Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
		},
		Network: deployplan.NetworkSpec{
			SubnetID:        faultSubnet,
			SecurityGroupID: faultSG,
			FloatingIP:      true,
		},
		SSH:        deployplan.SSHSpec{Login: "user1"},
		PublicKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
		MetaStatic: map[string]string{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"},
	}
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	// 1. Initial preview confirms "web-fip".
	prevText, _ := r.handlers["deploy_apply"](ctx, map[string]any{"plan_id": plan.PlanID})
	st, _, fipName := previewFloatingIPName(t, prevText)
	if st != "confirmation_required" || fipName != "web-fip" {
		t.Fatalf("initial preview = (%q, %q), want (confirmation_required, web-fip): %s", st, fipName, prevText)
	}
	var prevObj map[string]any
	if err := json.Unmarshal([]byte(prevText), &prevObj); err != nil {
		t.Fatal(err)
	}
	tok1, _ := prevObj["preview_token"].(string)

	// 2. Confirmed apply creates VM; hook occupies "web-fip" for another VM.
	// Must stop before CreateFloatingIP with confirmation_required, vm_id,
	// plan_id, updated name "web-fip-r1", and new preview_token.
	step2Args := map[string]any{"plan_id": plan.PlanID, "confirmed": true}
	if tok1 != "" {
		step2Args["preview_token"] = tok1
	}
	driftText, driftErr := r.handlers["deploy_apply"](ctx, step2Args)
	if !driftErr {
		t.Fatalf("expected confirmation_required error after late collision, got ok: %s", driftText)
	}
	st2, _, fipName2 := previewFloatingIPName(t, driftText)
	if st2 != "confirmation_required" || fipName2 != "web-fip-r1" {
		t.Fatalf("late collision answer = (%q, %q), want (confirmation_required, web-fip-r1): %s", st2, fipName2, driftText)
	}
	var driftObj map[string]any
	if err := json.Unmarshal([]byte(driftText), &driftObj); err != nil {
		t.Fatal(err)
	}
	createdVMID, _ := driftObj["vm_id"].(string)
	tok2, _ := driftObj["preview_token"].(string)
	if createdVMID == "" || driftObj["plan_id"] != plan.PlanID || tok2 == "" {
		t.Fatalf("late collision answer missing vm_id/plan_id/preview_token: %s", driftText)
	}
	assertResumePreview := func(label, raw string, obj map[string]any, wantFIP string) string {
		t.Helper()
		stGot, _, gotFIP := previewFloatingIPName(t, raw)
		if stGot != "confirmation_required" || gotFIP != wantFIP {
			t.Fatalf("%s = (%q, %q), want (confirmation_required, %q): %s", label, stGot, gotFIP, wantFIP, raw)
		}
		if obj["vm_id"] != createdVMID {
			t.Fatalf("%s vm_id = %v, want %q: %s", label, obj["vm_id"], createdVMID, raw)
		}
		if obj["plan_id"] != plan.PlanID {
			t.Fatalf("%s plan_id = %v, want %q: %s", label, obj["plan_id"], plan.PlanID, raw)
		}
		msg, _ := obj["message"].(string)
		if strings.Contains(msg, "it creates VM") || !strings.Contains(msg, createdVMID) || !strings.Contains(msg, "no new VM is created") {
			t.Fatalf("%s message should describe finishing existing VM %q (not creating a new VM), got %q", label, createdVMID, msg)
		}
		tok, _ := obj["preview_token"].(string)
		if tok == "" {
			t.Fatalf("%s missing preview_token: %s", label, raw)
		}
		return tok
	}
	assertResumePreview("first late collision (FIPActionChanged)", driftText, driftObj, "web-fip-r1")
	createVMCount, createFIPCount := 0, 0
	for _, call := range base.callLog() {
		switch call {
		case "CreateVM":
			createVMCount++
		case "CreateFloatingIP":
			createFIPCount++
		}
	}
	if createVMCount != 1 || createFIPCount != 0 {
		t.Fatalf("before fresh consent: CreateVM=%d CreateFloatingIP=%d, want (1, 0) (calls=%v)", createVMCount, createFIPCount, base.callLog())
	}
	if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
		t.Fatalf("plan was not preserved after late FIP collision: %v", err)
	}

	// 2b. Second FIP collision before finishing network step (caught by preview/gate):
	// occupy "web-fip-r1" so retry with tok2 must re-confirm "web-fip-r2" while keeping
	// the exact same vm_id, plan_id, resume wording, and 0 extra CreateVM/CreateFloatingIP.
	base.mu.Lock()
	base.fips = append(base.fips, faultFIP{
		ID:    faultID(0xda),
		Name:  "web-fip-r1",
		IP:    "203.0.113.200",
		State: "in_use",
		VMID:  faultID(0xbc),
	})
	base.mu.Unlock()
	drift2Text, drift2Err := r.handlers["deploy_apply"](ctx, map[string]any{
		"plan_id":       plan.PlanID,
		"confirmed":     true,
		"preview_token": tok2,
		"vm_id":         createdVMID,
	})
	if !drift2Err {
		t.Fatalf("expected confirmation_required on second FIP collision, got ok: %s", drift2Text)
	}
	var drift2Obj map[string]any
	if err := json.Unmarshal([]byte(drift2Text), &drift2Obj); err != nil {
		t.Fatal(err)
	}
	tok3 := assertResumePreview("second collision (preview/gate)", drift2Text, drift2Obj, "web-fip-r2")
	createVMCount, createFIPCount = 0, 0
	for _, call := range base.callLog() {
		switch call {
		case "CreateVM":
			createVMCount++
		case "CreateFloatingIP":
			createFIPCount++
		}
	}
	if createVMCount != 1 || createFIPCount != 0 {
		t.Fatalf("after second collision: CreateVM=%d CreateFloatingIP=%d, want (1, 0) (calls=%v)", createVMCount, createFIPCount, base.callLog())
	}

	// 2c. Third FIP collision between previewDeployApply and applyWithPlanLock:
	// occupy "web-fip-r2" on applyWithPlanLock's live ListFloatingIPs check -> must
	// re-confirm "web-fip-r3" with vm_id, plan_id, resume wording, and 0 extra CreateVM/FIP.
	listsBeforeStep2c := int(cloud.listCalls.Load())
	cloud.onListFIPs = func(call int) {
		// listsBeforeStep2c+1 is previewDeployApply; listsBeforeStep2c+2 is applyWithPlanLock.
		if call == listsBeforeStep2c+2 {
			base.mu.Lock()
			base.fips = append(base.fips, faultFIP{
				ID:    faultID(0xdb),
				Name:  "web-fip-r2",
				IP:    "203.0.113.201",
				State: "in_use",
				VMID:  faultID(0xbd),
			})
			base.mu.Unlock()
			cloud.onListFIPs = nil
		}
	}
	drift3Text, drift3Err := r.handlers["deploy_apply"](ctx, map[string]any{
		"plan_id":       plan.PlanID,
		"confirmed":     true,
		"preview_token": tok3,
		"vm_id":         createdVMID,
	})
	if !drift3Err {
		t.Fatalf("expected confirmation_required on third FIP collision (applyWithPlanLock), got ok: %s", drift3Text)
	}
	var drift3Obj map[string]any
	if err := json.Unmarshal([]byte(drift3Text), &drift3Obj); err != nil {
		t.Fatal(err)
	}
	tok4 := assertResumePreview("third collision (applyWithPlanLock)", drift3Text, drift3Obj, "web-fip-r3")
	createVMCount, createFIPCount = 0, 0
	for _, call := range base.callLog() {
		switch call {
		case "CreateVM":
			createVMCount++
		case "CreateFloatingIP":
			createFIPCount++
		}
	}
	if createVMCount != 1 || createFIPCount != 0 {
		t.Fatalf("after third collision: CreateVM=%d CreateFloatingIP=%d, want (1, 0) (calls=%v)", createVMCount, createFIPCount, base.callLog())
	}

	// 3. Fresh confirmation continues with the same plan and created VM (no 2nd VM).
	doneText, doneErr := r.handlers["deploy_apply"](ctx, map[string]any{
		"plan_id":       plan.PlanID,
		"confirmed":     true,
		"preview_token": tok4,
		"vm_id":         createdVMID,
	})
	if doneErr {
		t.Fatalf("continuation after fresh consent failed: %s", doneText)
	}
	var doneObj map[string]any
	if err := json.Unmarshal([]byte(doneText), &doneObj); err != nil {
		t.Fatal(err)
	}
	if doneObj["vm_id"] != createdVMID {
		t.Fatalf("continuation vm_id = %v, want %q: %s", doneObj["vm_id"], createdVMID, doneText)
	}
	createVMCount, createFIPCount = 0, 0
	for _, call := range base.callLog() {
		switch call {
		case "CreateVM":
			createVMCount++
		case "CreateFloatingIP":
			createFIPCount++
		}
	}
	if createVMCount != 1 || createFIPCount != 1 {
		t.Fatalf("after continuation: CreateVM=%d CreateFloatingIP=%d, want (1, 1) (calls=%v)", createVMCount, createFIPCount, base.callLog())
	}
	base.mu.Lock()
	var createdFIPName string
	for _, f := range base.fips {
		if f.Name == "web-fip-r3" {
			createdFIPName = f.Name
		}
	}
	base.mu.Unlock()
	if createdFIPName != "web-fip-r3" {
		t.Fatalf("expected floating IP web-fip-r3 to be created, got %+v", base.fips)
	}

	// Late local receipt collision after CreateVM in both unrestricted and
	// --allow-project (SetProjectPolicy) modes: FreshLostFIPs must re-read
	// fresh receipts from disk under the state lock (respecting project policy),
	// stop before POST /floating-ips, keep the plan, return an updated preview
	// with web-fip-r1, and finish with 1 CreateVM and 1 CreateFloatingIP after
	// fresh consent.
	const hexCaseProject = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	for _, tc := range []struct {
		name             string
		projectBound     bool
		policyProjectID  string
		planProjectID    string
		receiptProjectID string
	}{
		{name: "late_local_receipt_unrestricted", projectBound: false, policyProjectID: faultProject, planProjectID: faultProject, receiptProjectID: faultProject},
		{name: "late_local_receipt_allow_project", projectBound: true, policyProjectID: faultProject, planProjectID: faultProject, receiptProjectID: faultProject},
		{name: "late_local_receipt_unrestricted_lower_to_upper", projectBound: false, policyProjectID: hexCaseProject, planProjectID: strings.ToLower(hexCaseProject), receiptProjectID: strings.ToUpper(hexCaseProject)},
		{name: "late_local_receipt_unrestricted_upper_to_lower", projectBound: false, policyProjectID: hexCaseProject, planProjectID: strings.ToUpper(hexCaseProject), receiptProjectID: strings.ToLower(hexCaseProject)},
		{name: "late_local_receipt_allow_project_lower_to_upper", projectBound: true, policyProjectID: hexCaseProject, planProjectID: strings.ToLower(hexCaseProject), receiptProjectID: strings.ToUpper(hexCaseProject)},
		{name: "late_local_receipt_allow_project_upper_to_lower", projectBound: true, policyProjectID: hexCaseProject, planProjectID: strings.ToUpper(hexCaseProject), receiptProjectID: strings.ToLower(hexCaseProject)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if (strings.Contains(tc.name, "lower_to_upper") || strings.Contains(tc.name, "upper_to_lower")) && tc.planProjectID == tc.receiptProjectID {
				t.Fatalf("case-mismatch subtest must use distinct cases: plan=%q receipt=%q", tc.planProjectID, tc.receiptProjectID)
			}
			base := &faultCloud{}
			cloud := &lateFIPCollisionCloud{
				faultCloud:    base,
				collisionName: "web-fip",
				otherVMID:     faultID(0xbc),
			}
			r, dir := faultToolsRegistryOver(t, cloud)
			r.SetStateDir(dir)
			origNewEngine := r.newEngine
			r.newEngine = func(overrides map[string]any) (*engine.Engine, error) {
				eng, err := origNewEngine(overrides)
				if err != nil {
					return nil, err
				}
				eng.Config.ProjectID = tc.policyProjectID
				return eng, nil
			}
			if tc.projectBound {
				r.SetProjectPolicy(projectscope.New([]string{tc.policyProjectID}))
			}
			cloud.afterCreateVM = func() {
				if err := state.Update(state.DefaultPath(dir), time.Second, func(sf *state.File) error {
					floatingip.Note(sf, state.LostFloatingIP{
						Name:        "web-fip",
						Attempt:     "attempt-concurrent-1",
						ProjectID:   tc.receiptProjectID,
						VMName:      "other-web",
						VMID:        faultID(0xbc),
						RequestedAt: time.Now(),
					})
					return nil
				}); err != nil {
					t.Errorf("inject concurrent local receipt: %v", err)
				}
			}

			plan := &deployplan.Plan{
				PlanID:    "plan-f5f5f5f5f5f5",
				CreatedAt: time.Now().Add(-time.Minute),
				ExpiresAt: time.Now().Add(time.Hour),
				ProjectID: tc.planProjectID,
				VM: deployplan.VMSpec{
					Name:   "web",
					Flavor: deployplan.FlavorSpec{ID: faultFlavor, Name: "low-1-1", VCPUs: 1, RAMGB: 1},
					Image:  deployplan.RefSpec{ID: faultImage, Name: "Ubuntu-24.04"},
					Zone:   deployplan.RefSpec{ID: faultZone, Name: "ru.AZ-1"},
					Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
				},
				Network: deployplan.NetworkSpec{
					SubnetID:        faultSubnet,
					SecurityGroupID: faultSG,
					FloatingIP:      true,
				},
				SSH:        deployplan.SSHSpec{Login: "user1"},
				PublicKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
				MetaStatic: map[string]string{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"},
			}
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}

			tool, ok := r.Lookup("deploy_apply")
			if !ok {
				t.Fatal("deploy_apply tool not found")
			}
			ctx := context.Background()
			baseArgs := func(extra map[string]any) map[string]any {
				a := map[string]any{"plan_id": plan.PlanID}
				for k, v := range extra {
					a[k] = v
				}
				return a
			}

			// 1. Initial preview confirms "web-fip".
			prevText, _ := tool.Handler(ctx, baseArgs(nil))
			st, _, fipName := previewFloatingIPName(t, prevText)
			if st != "confirmation_required" || fipName != "web-fip" {
				t.Fatalf("initial preview = (%q, %q), want (confirmation_required, web-fip): %s", st, fipName, prevText)
			}
			var prevObj map[string]any
			if err := json.Unmarshal([]byte(prevText), &prevObj); err != nil {
				t.Fatal(err)
			}
			tok1, _ := prevObj["preview_token"].(string)

			// 2. Confirmed apply creates VM; concurrent receipt occupies "web-fip".
			step2Extra := map[string]any{"confirmed": true}
			if tok1 != "" {
				step2Extra["preview_token"] = tok1
			}
			driftText, driftErr := tool.Handler(ctx, baseArgs(step2Extra))
			if !driftErr {
				t.Fatalf("expected confirmation_required after late local receipt collision, got ok: %s", driftText)
			}
			st2, _, fipName2 := previewFloatingIPName(t, driftText)
			if st2 != "confirmation_required" || fipName2 != "web-fip-r1" {
				t.Fatalf("late local receipt answer = (%q, %q), want (confirmation_required, web-fip-r1): %s", st2, fipName2, driftText)
			}
			var driftObj map[string]any
			if err := json.Unmarshal([]byte(driftText), &driftObj); err != nil {
				t.Fatal(err)
			}
			createdVMID, _ := driftObj["vm_id"].(string)
			tok2, _ := driftObj["preview_token"].(string)
			if createdVMID == "" || driftObj["plan_id"] != plan.PlanID || tok2 == "" {
				t.Fatalf("late local receipt answer missing vm_id/plan_id/preview_token: %s", driftText)
			}
			createVMCount, createFIPCount := 0, 0
			for _, call := range base.callLog() {
				switch call {
				case "CreateVM":
					createVMCount++
				case "CreateFloatingIP":
					createFIPCount++
				}
			}
			if createVMCount != 1 || createFIPCount != 0 {
				t.Fatalf("before fresh consent: CreateVM=%d CreateFloatingIP=%d, want (1, 0) (calls=%v)", createVMCount, createFIPCount, base.callLog())
			}
			if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
				t.Fatalf("plan was not preserved after late local receipt collision: %v", err)
			}

			// 3. Fresh confirmation continues with the created VM and reserves "web-fip-r1".
			doneText, doneErr := tool.Handler(ctx, baseArgs(map[string]any{
				"confirmed":     true,
				"preview_token": tok2,
				"vm_id":         createdVMID,
			}))
			if doneErr {
				t.Fatalf("continuation after fresh consent failed: %s", doneText)
			}
			var doneObj map[string]any
			if err := json.Unmarshal([]byte(doneText), &doneObj); err != nil {
				t.Fatal(err)
			}
			if doneObj["vm_id"] != createdVMID {
				t.Fatalf("continuation vm_id = %v, want %q: %s", doneObj["vm_id"], createdVMID, doneText)
			}
			createVMCount, createFIPCount = 0, 0
			for _, call := range base.callLog() {
				switch call {
				case "CreateVM":
					createVMCount++
				case "CreateFloatingIP":
					createFIPCount++
				}
			}
			if createVMCount != 1 || createFIPCount != 1 {
				t.Fatalf("after continuation: CreateVM=%d CreateFloatingIP=%d, want (1, 1) (calls=%v)", createVMCount, createFIPCount, base.callLog())
			}
			base.mu.Lock()
			var gotFIPName string
			for _, f := range base.fips {
				if f.Name == "web-fip-r1" {
					gotFIPName = f.Name
				}
			}
			base.mu.Unlock()
			if gotFIPName != "web-fip-r1" {
				t.Fatalf("expected floating IP web-fip-r1 to be created, got %+v", base.fips)
			}
		})
	}
}

type nonReadyDeployApplyCloud struct {
	*faultCloud
	fipCard   *provision.FloatingIP
	detailFIP *provision.IfaceFloatingIP
}

func (c *nonReadyDeployApplyCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	detail, err := c.faultCloud.GetVMDetail(ctx, id)
	if err != nil || detail == nil || c.detailFIP == nil || len(detail.Interfaces) == 0 {
		return detail, err
	}
	cp := *c.detailFIP
	detail.Interfaces[0].FloatingIP = &cp
	return detail, nil
}

func (c *nonReadyDeployApplyCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	if c.fipCard != nil && c.fipCard.ID == id {
		cp := *c.fipCard
		return &cp, nil
	}
	return c.faultCloud.GetFloatingIP(ctx, id)
}

func (c *nonReadyDeployApplyCloud) ListFloatingIPs(ctx context.Context, projectID string) ([]*provision.FloatingIP, error) {
	if c.fipCard != nil {
		cp := *c.fipCard
		return []*provision.FloatingIP{&cp}, nil
	}
	return c.faultCloud.ListFloatingIPs(ctx, projectID)
}

func TestDeployApply_NonReadyFIPStatesKeepPlanAndZeroExtraPosts(t *testing.T) {
	cases := []struct {
		name   string
		state  string
		status string
	}{
		{name: "status_deleting", status: "deleting"},
		{name: "status_attaching", status: "attaching"},
		{name: "status_error_deleting", status: "error_deleting"},
		{name: "state_erasing", state: "ERASING"},
		{name: "state_deleted", state: "deleted"},
		{name: "state_erased", state: "ERASED"},
		{name: "state_failed", state: "FAILED"},
	}

	for _, detailMode := range []struct {
		name      string
		detailFIP bool
	}{
		{name: "without_nested_detail_fip", detailFIP: false},
		{name: "incomplete_nested_detail_fip", detailFIP: true},
	} {
		for _, tc := range cases {
			t.Run(detailMode.name+"/"+tc.name, func(t *testing.T) {
				vmID := faultID(0xf1)
				fipID := faultID(0xf2)
				base := &faultCloud{
					vms: []faultVM{{ID: vmID, Name: "web-nonready", Status: "running", CreatedAt: time.Now()}},
				}
				var nested *provision.IfaceFloatingIP
				if detailMode.detailFIP {
					nested = &provision.IfaceFloatingIP{
						ID:        fipID,
						IPAddress: "203.0.113.88",
					}
				}
				cloud := &nonReadyDeployApplyCloud{
					faultCloud: base,
					detailFIP:  nested,
					fipCard: &provision.FloatingIP{
						ID:        fipID,
						Name:      "web-nonready-fip",
						IPAddress: "203.0.113.88",
						State:     tc.state,
						Status:    tc.status,
						VM:        json.RawMessage(fmt.Sprintf(`{"id":%q}`, vmID)),
					},
				}
				r, dir := faultToolsRegistryOver(t, cloud)

				plan := &deployplan.Plan{
					PlanID:    "plan-f4f4f4f4f4f4",
					CreatedAt: time.Now().Add(-time.Minute),
					ExpiresAt: time.Now().Add(time.Hour),
					ProjectID: faultProject,
					VM: deployplan.VMSpec{
						Name:   "web-nonready",
						Flavor: deployplan.FlavorSpec{ID: faultFlavor, Name: "low-1-1", VCPUs: 1, RAMGB: 1},
						Image:  deployplan.RefSpec{ID: faultImage, Name: "Ubuntu-24.04"},
						Zone:   deployplan.RefSpec{ID: faultZone, Name: "ru.AZ-1"},
						Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
					},
					Network: deployplan.NetworkSpec{
						SubnetID:        faultSubnet,
						SecurityGroupID: faultSG,
						FloatingIP:      true,
					},
					SSH:        deployplan.SSHSpec{Login: "user1"},
					PublicKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
					MetaStatic: map[string]string{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"},
				}
				if err := deployplan.Save(dir, plan); err != nil {
					t.Fatal(err)
				}
				sf := &state.File{Version: 1}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID: vmID, VMID: vmID, VMName: "web-nonready", PlanID: plan.PlanID,
					ProjectID: faultProject, Region: faultZone,
					FloatingIPID: fipID, FloatingIPOwned: true,
					Status: "running", Source: state.SourceDeployApply, CreatedAt: time.Now(),
				})
				if err := state.Write(state.DefaultPath(dir), sf); err != nil {
					t.Fatal(err)
				}

				ansText, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
					"plan_id":   plan.PlanID,
					"confirmed": true,
					"vm_id":     vmID,
				})
				if !isErr {
					t.Fatalf("deploy_apply treated non-ready FIP (detailFIP=%t state=%q status=%q) as ready: %s", detailMode.detailFIP, tc.state, tc.status, ansText)
				}
				if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
					t.Fatalf("plan was deleted despite non-ready FIP: %v", err)
				}
				for _, call := range base.callLog() {
					if call == "CreateFloatingIP" {
						t.Fatalf("unexpected paid CreateFloatingIP for non-ready FIP: %v", base.callLog())
					}
				}
				sfAfter, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				if active := sfAfter.ActiveDeployment(); active == nil || active.FloatingIPID != fipID {
					t.Fatalf("state did not preserve FloatingIPID=%q: %+v", fipID, active)
				}
			})
		}
	}

	// When the nested GetVMDetail floating IP card omits both state and status,
	// apply must require positive full-card confirmation (matching ID, IP, and
	// target VM/interface binding). A 404/empty list, a full card bound to
	// another VM, or a full card carrying a different IP must never report
	// running, must keep plan_id and FloatingIPID, and must send 0 extra POSTs.
	vmID := faultID(0xf3)
	otherVMID := faultID(0xf4)
	fipID := faultID(0xf5)
	for _, tc := range []struct {
		name    string
		fipCard *provision.FloatingIP
	}{
		{
			name:    "nested_empty_state_get_404_empty_list",
			fipCard: nil,
		},
		{
			name: "nested_empty_state_full_bound_to_other_vm",
			fipCard: &provision.FloatingIP{
				ID:        fipID,
				Name:      "web-nonready-fip",
				IPAddress: "203.0.113.88",
				State:     "in_use",
				VM:        json.RawMessage(fmt.Sprintf(`{"id":%q}`, otherVMID)),
			},
		},
		{
			name: "nested_empty_state_full_different_ip",
			fipCard: &provision.FloatingIP{
				ID:        fipID,
				Name:      "web-nonready-fip",
				IPAddress: "203.0.113.99",
				State:     "in_use",
				VM:        json.RawMessage(fmt.Sprintf(`{"id":%q}`, vmID)),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := &faultCloud{
				vms: []faultVM{{ID: vmID, Name: "web-nonready", Status: "running", CreatedAt: time.Now()}},
			}
			cloud := &nonReadyDeployApplyCloud{
				faultCloud: base,
				detailFIP: &provision.IfaceFloatingIP{
					ID:        fipID,
					IPAddress: "203.0.113.88",
				},
				fipCard: tc.fipCard,
			}
			r, dir := faultToolsRegistryOver(t, cloud)

			plan := &deployplan.Plan{
				PlanID:    "plan-f6f6f6f6f6f6",
				CreatedAt: time.Now().Add(-time.Minute),
				ExpiresAt: time.Now().Add(time.Hour),
				ProjectID: faultProject,
				VM: deployplan.VMSpec{
					Name:   "web-nonready",
					Flavor: deployplan.FlavorSpec{ID: faultFlavor, Name: "low-1-1", VCPUs: 1, RAMGB: 1},
					Image:  deployplan.RefSpec{ID: faultImage, Name: "Ubuntu-24.04"},
					Zone:   deployplan.RefSpec{ID: faultZone, Name: "ru.AZ-1"},
					Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
				},
				Network: deployplan.NetworkSpec{
					SubnetID:        faultSubnet,
					SecurityGroupID: faultSG,
					FloatingIP:      true,
				},
				SSH:        deployplan.SSHSpec{Login: "user1"},
				PublicKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
				MetaStatic: map[string]string{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"},
			}
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}
			sf := &state.File{Version: 1}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID: vmID, VMID: vmID, VMName: "web-nonready", PlanID: plan.PlanID,
				ProjectID: faultProject, Region: faultZone,
				FloatingIPID: fipID, FloatingIPOwned: true,
				Status: "running", Source: state.SourceDeployApply, CreatedAt: time.Now(),
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			ansText, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{
				"plan_id":   plan.PlanID,
				"confirmed": true,
				"vm_id":     vmID,
			})
			if !isErr {
				t.Fatalf("%s: deploy_apply returned ok instead of error: %s", tc.name, ansText)
			}
			var ans map[string]any
			if err := json.Unmarshal([]byte(ansText), &ans); err != nil {
				t.Fatalf("%s: decode answer: %v\n%s", tc.name, err, ansText)
			}
			if ans["status"] == "running" {
				t.Fatalf("%s: falsely reported running: %s", tc.name, ansText)
			}
			if ans["plan_id"] != plan.PlanID || ans["floating_ip_id"] != fipID {
				t.Fatalf("%s: answer missing plan_id=%q or floating_ip_id=%q: %s", tc.name, plan.PlanID, fipID, ansText)
			}
			if _, err := deployplan.Load(dir, plan.PlanID); err != nil {
				t.Fatalf("%s: plan was deleted: %v", tc.name, err)
			}
			for _, call := range base.callLog() {
				if call == "CreateFloatingIP" {
					t.Fatalf("%s: unexpected paid CreateFloatingIP: %v", tc.name, base.callLog())
				}
			}
			sfAfter, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			if active := sfAfter.ActiveDeployment(); active == nil || active.FloatingIPID != fipID {
				t.Fatalf("%s: state did not preserve FloatingIPID=%q: %+v", tc.name, fipID, active)
			}
		})
	}
}

// After the 15-minute preview TTL expires while the selection is unchanged,
// re-issuing preview_token over MCP produces tok2 != tok1, keeps expired tok1
// strictly invalid (0 writes), and allows tok2 to succeed.
func TestDeployApplyMCP_PreviewTTLExpired_UniqueTokenInvalidatesExpiredToken(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	origNow := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = origNow })

	base := &faultCloud{}
	r, dir := faultToolsRegistryOver(t, base)
	plan := &deployplan.Plan{
		PlanID:    "plan-e1e2e3e4e5e6",
		CreatedAt: now.Add(-time.Minute),
		ExpiresAt: now.Add(time.Hour),
		ProjectID: faultProject,
		VM: deployplan.VMSpec{
			Name:   "ttl-mcp-vm",
			Flavor: deployplan.FlavorSpec{ID: faultFlavor, Name: "low-1-1", VCPUs: 1, RAMGB: 1},
			Image:  deployplan.RefSpec{ID: faultImage, Name: "Ubuntu-24.04"},
			Zone:   deployplan.RefSpec{ID: faultZone, Name: "ru.AZ-1"},
			Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
		},
		Network: deployplan.NetworkSpec{
			SubnetID:        faultSubnet,
			SecurityGroupID: faultSG,
			FloatingIP:      true,
		},
		SSH:        deployplan.SSHSpec{Login: "user1"},
		PublicKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
		MetaStatic: map[string]string{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"},
	}
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	countWrites := func() (vms, fips int) {
		for _, call := range base.callLog() {
			switch call {
			case "CreateVM":
				vms++
			case "CreateFloatingIP":
				fips++
			}
		}
		return vms, fips
	}

	// Step 1 (T=0): initial preview issues tok1 for ttl-mcp-vm-fip.
	prev1Text, _ := r.handlers["deploy_apply"](ctx, map[string]any{"plan_id": plan.PlanID})
	var prev1 map[string]any
	if err := json.Unmarshal([]byte(prev1Text), &prev1); err != nil {
		t.Fatal(err)
	}
	tok1, _ := prev1["preview_token"].(string)
	if tok1 == "" {
		t.Fatalf("initial preview missing preview_token: %s", prev1Text)
	}

	// Step 2 (T+16m): TTL expired while choice is unchanged -> confirming tok1 fails
	// with expired warning, issues tok2 != tok1, and performs 0 paid writes.
	now = now.Add(16 * time.Minute)
	expText, expErr := r.handlers["deploy_apply"](ctx, map[string]any{
		"plan_id":       plan.PlanID,
		"confirmed":     true,
		"preview_token": tok1,
	})
	if !expErr {
		t.Fatalf("expected expired preview refusal, got ok: %s", expText)
	}
	var expObj map[string]any
	if err := json.Unmarshal([]byte(expText), &expObj); err != nil {
		t.Fatal(err)
	}
	tok2, _ := expObj["preview_token"].(string)
	if expObj["status"] != "confirmation_required" || tok2 == "" {
		t.Fatalf("expected confirmation_required with fresh preview_token, got: %s", expText)
	}
	if tok2 == tok1 {
		t.Fatalf("re-issued token after TTL expiry reused expired token %q", tok1)
	}
	if vms, fips := countWrites(); vms != 0 || fips != 0 {
		t.Fatalf("writes on expired tok1 = (vm=%d, fip=%d), want (0, 0)", vms, fips)
	}

	// Step 3 (T+16m, AFTER tok2 is issued): old tok1 MUST STILL be strictly rejected with 0 writes.
	staleText, staleErr := r.handlers["deploy_apply"](ctx, map[string]any{
		"plan_id":       plan.PlanID,
		"confirmed":     true,
		"preview_token": tok1,
	})
	if !staleErr {
		t.Fatalf("old expired tok1 unexpectedly succeeded after tok2 issuance: %s", staleText)
	}
	if vms, fips := countWrites(); vms != 0 || fips != 0 {
		t.Fatalf("writes on replayed expired tok1 = (vm=%d, fip=%d), want (0, 0)", vms, fips)
	}

	// Step 4 (T+16m): confirming fresh tok2 succeeds with 1 VM and 1 FIP.
	okText, okErr := r.handlers["deploy_apply"](ctx, map[string]any{
		"plan_id":       plan.PlanID,
		"confirmed":     true,
		"preview_token": tok2,
	})
	if okErr {
		t.Fatalf("fresh tok2 failed: %s", okText)
	}
	if vms, fips := countWrites(); vms != 1 || fips != 1 {
		t.Fatalf("writes on fresh tok2 = (vm=%d, fip=%d), want (1, 1)", vms, fips)
	}
}

type postReserveConflictCloud struct {
	*faultCloud
}

func (c *postReserveConflictCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	f, err := c.faultCloud.CreateFloatingIP(ctx, req)
	if err != nil {
		return nil, err
	}
	// Simulate a created floating IP whose attachment is bound to another VM (unconfirmed conflict).
	c.mu.Lock()
	for i := range c.fips {
		if c.fips[i].ID == f.ID {
			c.fips[i].State = "in_use"
			c.fips[i].VMID = faultID(0xf9)
		}
	}
	c.mu.Unlock()
	cp := *f
	cp.State = "in_use"
	cp.VM = json.RawMessage(fmt.Sprintf(`{"id":%q}`, faultID(0xf9)))
	return &cp, nil
}

// Post-reserve conflict hint in deploy_apply uses CLI commands on CLI
// ('evo vpc fips', 'evo deploy apply <plan-id>') and MCP tool names on MCP
// ('list_floating_ips', 'deploy_apply') for both EN and RU.
func TestDeployApply_PostReserveConflictHint_CLIAndMCP_RUEN(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, tc := range []struct {
		name         string
		lang         string
		isCLI        bool
		wantContains []string
		wantAbsent   []string
	}{
		{
			name:         "cli_en",
			lang:         i18n.EN,
			isCLI:        true,
			wantContains: []string{"evo vpc fips", "evo deploy apply plan-c0c1c2c3c4c5"},
			wantAbsent:   []string{"list_floating_ips", "deploy_apply"},
		},
		{
			name:         "cli_ru",
			lang:         i18n.RU,
			isCLI:        true,
			wantContains: []string{"evo vpc fips", "evo deploy apply plan-c0c1c2c3c4c5"},
			wantAbsent:   []string{"list_floating_ips", "deploy_apply"},
		},
		{
			name:         "mcp_en",
			lang:         i18n.EN,
			isCLI:        false,
			wantContains: []string{"list_floating_ips", "deploy_apply"},
			wantAbsent:   []string{"evo vpc fips", "evo deploy apply"},
		},
		{
			name:         "mcp_ru",
			lang:         i18n.RU,
			isCLI:        false,
			wantContains: []string{"list_floating_ips", "deploy_apply"},
			wantAbsent:   []string{"evo vpc fips", "evo deploy apply"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			base := &faultCloud{}
			cloud := &postReserveConflictCloud{faultCloud: base}
			r, dir := faultToolsRegistryOver(t, cloud)

			plan := &deployplan.Plan{
				PlanID:    "plan-c0c1c2c3c4c5",
				CreatedAt: time.Now().Add(-time.Minute),
				ExpiresAt: time.Now().Add(time.Hour),
				ProjectID: faultProject,
				VM: deployplan.VMSpec{
					Name:   "hint-vm",
					Flavor: deployplan.FlavorSpec{ID: faultFlavor, Name: "low-1-1", VCPUs: 1, RAMGB: 1},
					Image:  deployplan.RefSpec{ID: faultImage, Name: "Ubuntu-24.04"},
					Zone:   deployplan.RefSpec{ID: faultZone, Name: "ru.AZ-1"},
					Disk:   deployplan.DiskSpec{SizeGB: 10, Type: "SSD"},
				},
				Network: deployplan.NetworkSpec{
					SubnetID:        faultSubnet,
					SecurityGroupID: faultSG,
					FloatingIP:      true,
				},
				SSH:        deployplan.SSHSpec{Login: "user1"},
				PublicKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
				MetaStatic: map[string]string{"public_key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test"},
			}
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}

			ctx := context.Background()
			if tc.isCLI {
				ctx = WithCaller(ctx, &Caller{Yes: true})
			}
			ansText, isErr := r.handlers["deploy_apply"](ctx, map[string]any{
				"plan_id":   plan.PlanID,
				"confirmed": true,
			})
			if !isErr {
				t.Fatalf("expected post-reserve conflict error, got ok: %s", ansText)
			}
			var ans map[string]any
			if err := json.Unmarshal([]byte(ansText), &ans); err != nil {
				t.Fatalf("decode answer: %v (%s)", err, ansText)
			}
			hint, _ := ans["hint"].(string)
			for _, want := range tc.wantContains {
				if !strings.Contains(hint, want) {
					t.Errorf("hint = %q, want substring %q", hint, want)
				}
			}
			for _, bad := range tc.wantAbsent {
				if strings.Contains(hint, bad) {
					t.Errorf("hint = %q, must not contain %q", hint, bad)
				}
			}
		})
	}
}

type asyncApplyCloud struct {
	*faultCloud
	reads          int
	hold           bool
	failure        string
	fipID, ifaceID string
}

func (c *asyncApplyCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	f, err := c.faultCloud.CreateFloatingIP(ctx, req)
	if err == nil {
		c.fipID, c.ifaceID = f.ID, req.InterfaceID
		f.State = "creating"
	}
	return f, err
}

func (c *asyncApplyCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	f, err := c.faultCloud.GetFloatingIP(ctx, id)
	if err != nil {
		return nil, err
	}
	c.reads++
	switch {
	case c.reads == 1 || c.hold:
		f.State, f.VM, f.Interface = "creating", nil, nil
	case c.reads == 2:
		f.State, f.VM, f.Interface = "attaching", nil, nil
		switch c.failure {
		case "error":
			f.State = "error_attaching"
		case "foreign":
			f.VM = json.RawMessage(fmt.Sprintf(`{"id":%q}`, faultID(0xee)))
		}
	default:
		f.Interface = json.RawMessage(fmt.Sprintf(`{"id":%q}`, c.ifaceID))
	}
	return f, nil
}

func TestDeployApply_WaitsForFloatingIPBinding(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(fmt.Sprintf("resume=%t", resume), func(t *testing.T) {
			c := &asyncApplyCloud{faultCloud: &faultCloud{}, hold: resume}
			r, dir := faultToolsRegistryOver(t, c)
			plan := withOwnerSSHKey(faultPlan())
			plan.Ports = []int{80}
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}
			oldDial := deployplan.DialSSH
			t.Cleanup(func() { deployplan.DialSSH = oldDial })
			dials := 0
			deployplan.DialSSH = func(context.Context, string, time.Duration) error {
				dials++
				if c.hold || c.reads < 3 {
					t.Error("SSH before confirmed binding")
				}
				return nil
			}
			args := map[string]any{"plan_id": plan.PlanID, "confirmed": true}
			if resume {
				r.SetCallBudget(time.Second)
				text, failed := r.handlers["deploy_apply"](t.Context(), args)
				out := decode(t, text)
				vmID, _ := out["vm_id"].(string)
				args, _ = out["next_args"].(map[string]any)
				if failed || out["status"] != "creating" || out["vm_status"] != "running" || out["next_tool"] != "deploy_apply" ||
					vmID == "" || c.fipID == "" || out["floating_ip_id"] != c.fipID || args["vm_id"] != vmID || args["confirmed"] != true || args["plan_id"] != plan.PlanID {
					t.Fatalf("expected continuation for the same VM and address: %s", text)
				}
				saved, err := deployplan.Load(dir, plan.PlanID)
				if err != nil || saved.Continuation == nil || saved.Continuation.FloatingIPID != c.fipID || saved.Continuation.VMID != vmID {
					t.Fatalf("missing continuation: %+v, %v", saved, err)
				}
				sf, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				rec := sf.FindDeployment(vmID)
				if rec == nil || rec.FloatingIPID != c.fipID || !rec.FloatingIPUnconfirmed || !rec.FloatingIPOwned || rec.VMIP != "" || dials != 0 || strings.Contains(strings.Join(c.callLog(), ","), "AddSecurityGroupRule") {
					t.Fatalf("unexpected pending state: %+v, dials=%d, calls=%v", rec, dials, c.callLog())
				}
				c.hold, c.reads = false, 0
				r = faultToolsRegistryAt(t, c, dir)
			}
			r.SetCallBudget(2 * time.Second)
			text, failed := r.handlers["deploy_apply"](t.Context(), args)
			out := decode(t, text)
			calls := strings.Join(c.callLog(), ",")
			if failed || out["status"] != "running" || out["floating_ip_id"] != c.fipID || out["public_ip"] != faultIP(2) ||
				!deployplan.Gone(dir, plan.PlanID) || dials != 1 || c.reads != 3 ||
				strings.Count(calls, "CreateVM") != 1 || strings.Count(calls, "CreateFloatingIP") != 1 || strings.Count(calls, "AddSecurityGroupRule") != 1 {
				t.Fatalf("expected one deployment after binding: %s, dials=%d reads=%d calls=%s", text, dials, c.reads, calls)
			}
		})
	}
}

func TestDeployApply_RejectsFailedFloatingIPBinding(t *testing.T) {
	old := deployplan.DialSSH
	t.Cleanup(func() { deployplan.DialSSH = old })
	deployplan.DialSSH = func(context.Context, string, time.Duration) error {
		t.Error("SSH on an unconfirmed address")
		return nil
	}
	for _, failure := range []string{"error", "foreign"} {
		t.Run(failure, func(t *testing.T) {
			c := &asyncApplyCloud{faultCloud: &faultCloud{}, failure: failure}
			r, dir := faultToolsRegistryOver(t, c)
			r.SetCallBudget(time.Second)
			plan := withOwnerSSHKey(faultPlan())
			plan.Ports = []int{80}
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}
			text, failed := r.handlers["deploy_apply"](t.Context(), map[string]any{"plan_id": plan.PlanID, "confirmed": true})
			out := decode(t, text)
			calls := strings.Join(c.callLog(), ",")
			if !failed || out["next_tool"] != nil || out["floating_ip_id"] != c.fipID || deployplan.Gone(dir, plan.PlanID) ||
				c.reads != 2 || strings.Count(calls, "CreateFloatingIP") != 1 || strings.Contains(calls, "SecurityGroupRule") {
				t.Fatalf("unsafe result after %s: %s reads=%d calls=%s", failure, text, c.reads, calls)
			}
			sf, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			rec := sf.ActiveDeployment()
			if rec == nil || rec.FloatingIPID != c.fipID || !rec.FloatingIPUnconfirmed || rec.FloatingIPConflict != (failure == "foreign") || rec.VMIP != "" {
				t.Fatalf("unexpected state after %s: %+v", failure, rec)
			}
		})
	}
}

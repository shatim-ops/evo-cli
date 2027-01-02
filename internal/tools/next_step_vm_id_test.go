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
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// D102: the next step of provision and deploy_apply names the VM it goes
// on with (vm_id), and a step whose VM is gone refuses — with consent and
// without it alike — saying no new VM was made and naming no next call.
// Nothing billable is made on the way to the refusal: no VM, no floating
// IP. TestNextStep_VMGoneBetweenTheCallsIsNotMadeAgain holds the count of
// creates; this one holds the answer.
func TestNextStep_VMGoneRefusesWithoutANextStep(t *testing.T) {
	for _, c := range []struct {
		tool   string
		args   map[string]any
		noDial bool
		plan   bool
	}{
		{tool: "provision", args: map[string]any{"name": "web", "confirmed": true}},
		{tool: "deploy_apply", args: map[string]any{"plan_id": "plan-0123456789ab", "confirmed": true}, noDial: true, plan: true},
	} {
		t.Run(c.tool, func(t *testing.T) {
			faultToolsIsolate(t)
			cloud := &faultCloud{noDial: c.noDial}
			dir := t.TempDir()
			if c.plan {
				if err := deployplan.Save(dir, withOwnerSSHKey(faultPlan())); err != nil {
					t.Fatal(err)
				}
			}
			cloud.mu.Lock()
			cloud.slow = true
			cloud.mu.Unlock()
			r := toctouBudgetRegistry(t, cloud, dir)
			call := func(args map[string]any) (map[string]any, string, bool) {
				text, isErr := testToolHandler(r, c.tool)(context.Background(), args)
				var m map[string]any
				if err := json.Unmarshal([]byte(text), &m); err != nil {
					t.Fatalf("not JSON: %s", text)
				}
				return m, text, isErr
			}
			first, text, isErr := call(c.args)
			if isErr || first["status"] != "creating" {
				t.Fatalf("the first call: %s", text)
			}
			next, _ := first["next_args"].(map[string]any)
			if id, _ := first["vm_id"].(string); id == "" || next["vm_id"] != id {
				t.Fatalf("next_args do not name the VM of the answer (vm_id %v): %s", first["vm_id"], text)
			}
			count := func(op string) int {
				cloud.mu.Lock()
				defer cloud.mu.Unlock()
				return cloud.seen[op]
			}
			vms, fips := count("CreateVM"), count("CreateFloatingIP")

			cloud.mu.Lock()
			cloud.vms = nil
			cloud.mu.Unlock()

			for _, confirmed := range []bool{true, false} {
				args := map[string]any{}
				for k, v := range next {
					args[k] = v
				}
				args["confirmed"] = confirmed
				m, text, isErr := call(args)
				if !isErr || m["reason"] != clerrors.CodeVMNotFound {
					t.Fatalf("confirmed=%v: the step on a VM that is gone: %s", confirmed, text)
				}
				if !strings.Contains(text, "no new VM was created") && !strings.Contains(text, "новая не создана") {
					t.Errorf("confirmed=%v: the refusal does not say that nothing was made: %s", confirmed, text)
				}
				if _, has := m["next_tool"]; has {
					t.Errorf("confirmed=%v: the refusal names a next call: %s", confirmed, text)
				}
			}
			if a, b := count("CreateVM"), count("CreateFloatingIP"); a != vms || b != fips {
				t.Errorf("the refused steps made something: CreateVM %d→%d, CreateFloatingIP %d→%d", vms, a, fips, b)
			}
		})
	}
}

// The step whose VM is there goes on as before: the VM is adopted, no
// second one is made (the answer of the usual path does not change).
func TestNextStep_VMThereIsAdopted(t *testing.T) {
	faultToolsIsolate(t)
	cloud := &faultCloud{}
	dir := t.TempDir()
	cloud.mu.Lock()
	cloud.slow = true
	cloud.mu.Unlock()
	r := progressed(budgetComputeRegistry(t, cloud, dir, engine.Timings{}))
	text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true})
	var first map[string]any
	if err := json.Unmarshal([]byte(text), &first); err != nil || isErr {
		t.Fatalf("the first call: %s", text)
	}
	next, _ := first["next_args"].(map[string]any)
	if text, isErr = r.handlers["provision"](context.Background(), next); isErr {
		t.Fatalf("the step on a VM that is there: %s", text)
	}
	cloud.mu.Lock()
	n := cloud.seen["CreateVM"]
	cloud.mu.Unlock()
	if n != 1 {
		t.Errorf("CreateVM %d times, want 1: the step did not adopt the VM", n)
	}
}

// The hint of the refusal names no way round the question («Риск»,
// conclusion 129, У1): it says a new VM needs a new consent and that the
// call to make is one without confirmed — not «a call without vm_id»,
// which, sent with the step's consent, made the second VM. And it names
// what the cut call may have left and its way out (У2, axis 3).
func TestNextStep_VMGoneHintAsksForANewConsentAndNamesTheLeftover(t *testing.T) {
	faultToolsIsolate(t)
	cloud := &faultCloud{slow: true}
	r := progressed(budgetComputeRegistry(t, cloud, t.TempDir(), engine.Timings{}))
	text, _ := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true})
	var first map[string]any
	if err := json.Unmarshal([]byte(text), &first); err != nil {
		t.Fatal(err)
	}
	next, _ := first["next_args"].(map[string]any)
	cloud.mu.Lock()
	cloud.vms = nil
	cloud.mu.Unlock()
	text, _ = r.handlers["provision"](context.Background(), next)
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatal(err)
	}
	hint, _ := m["hint"].(string)
	for _, want := range []string{"new consent", "ask the person", "without confirmed", "floating IP", "destroy vm_id=" + first["vm_id"].(string)} {
		if !strings.Contains(hint, want) {
			t.Errorf("the hint does not say %q: %q", want, hint)
		}
	}
}

// A step whose vm_id is a VM of another name is not gone on with: the
// adoption is by the name, and under another name the call would make a
// new VM on the consent of this one. Refused before anything is made.
func TestNextStep_VMOfAnotherNameIsRefused(t *testing.T) {
	faultToolsIsolate(t)
	cloud := &faultCloud{slow: true}
	r := progressed(budgetComputeRegistry(t, cloud, t.TempDir(), engine.Timings{}))
	text, _ := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true})
	var first map[string]any
	if err := json.Unmarshal([]byte(text), &first); err != nil {
		t.Fatal(err)
	}
	next, _ := first["next_args"].(map[string]any)
	next["name"] = "other"
	text, isErr := r.handlers["provision"](context.Background(), next)
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatal(err)
	}
	cloud.mu.Lock()
	n := cloud.seen["CreateVM"]
	cloud.mu.Unlock()
	if !isErr || m["reason"] != clerrors.CodeUsage || n != 1 {
		t.Errorf("the step under another name: %s (CreateVM %d times, want 1)", text, n)
	}
}

type toctouCloud struct {
	*faultCloud
	hookMu      sync.Mutex
	getCalls    int
	afterGetNth int
	onAfterGet  func()
}

func (c *toctouCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	vm, err := c.faultCloud.GetVM(ctx, id)
	c.hookMu.Lock()
	c.getCalls++
	fire := c.afterGetNth > 0 && c.getCalls == c.afterGetNth && c.onAfterGet != nil
	fn := c.onAfterGet
	if fire {
		c.onAfterGet = nil
	}
	c.hookMu.Unlock()
	if fire {
		fn()
	}
	return vm, err
}

func toctouBudgetRegistry(t *testing.T, cloud provision.CloudAPI, dir string) *Registry {
	t.Helper()
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config: config.Config{ProjectID: faultProject, Region: faultZone, ImageID: faultImage,
				Flavor: "low-1-1", DiskSize: 10, KeyID: "k", Secret: "s"},
			Auth:      staticToken{},
			Cloud:     cloud,
			Printer:   output.NewWithWriter(&buf, output.ModeText, false),
			StateDir:  dir,
			SSHKeyPEM: []byte("fake-key"),
			SSHPubKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
		}, nil
	})
	r.SetStateDir(dir)
	return progressed(r)
}

// Targeted continuation TOCTOU regression: even when the pre-check
// (continuedVM) succeeds and sees the target UUID, if the target VM vanishes,
// is replaced by a namesake with another UUID, or loses its local record before
// execution runs, both deploy_apply and provision must refuse BEFORE sending
// any billable CreateVM or CreateFloatingIP request.
func TestNextStep_TOCTOU_TargetLostBetweenPreCheckAndExecution(t *testing.T) {
	const namesakeID = "00000000-0000-4000-8000-0000000000fe"

	t.Run("deploy_apply_vm_disappears_after_precheck", func(t *testing.T) {
		faultToolsIsolate(t)
		base := &faultCloud{noDial: true, slow: true}
		cloud := &toctouCloud{faultCloud: base}
		dir := t.TempDir()
		if err := deployplan.Save(dir, withOwnerSSHKey(faultPlan())); err != nil {
			t.Fatal(err)
		}
		r := toctouBudgetRegistry(t, cloud, dir)

		text, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": "plan-0123456789ab", "confirmed": true})
		var first map[string]any
		if err := json.Unmarshal([]byte(text), &first); err != nil || isErr || first["status"] != "creating" {
			t.Fatalf("first deploy_apply: isErr=%v %s", isErr, text)
		}
		next, _ := first["next_args"].(map[string]any)
		base.mu.Lock()
		base.slow = false
		vmsBefore, fipsBefore := base.seen["CreateVM"], base.seen["CreateFloatingIP"]
		base.mu.Unlock()

		// Pre-check GetVM succeeds (1st call of step 2), then deletes the VM
		// before ApplyWithOptions lists VMs under the apply lock.
		cloud.hookMu.Lock()
		cloud.getCalls = 0
		cloud.afterGetNth = 1
		cloud.onAfterGet = func() {
			base.mu.Lock()
			base.vms = nil
			base.mu.Unlock()
		}
		cloud.hookMu.Unlock()

		text, isErr = r.handlers["deploy_apply"](context.Background(), next)
		var m map[string]any
		if err := json.Unmarshal([]byte(text), &m); err != nil {
			t.Fatalf("not JSON: %s", text)
		}
		if !isErr || m["reason"] != clerrors.CodeVMNotFound {
			t.Fatalf("expected VM_NOT_FOUND refusal on TOCTOU vanish, got isErr=%v %s", isErr, text)
		}
		if !strings.Contains(text, "no new VM was created") && !strings.Contains(text, "новая не создана") {
			t.Errorf("refusal must state nothing was created: %s", text)
		}
		base.mu.Lock()
		vmsAfter, fipsAfter := base.seen["CreateVM"], base.seen["CreateFloatingIP"]
		base.mu.Unlock()
		if vmsAfter != vmsBefore || fipsAfter != fipsBefore {
			t.Errorf("TOCTOU vanish created billable resources: CreateVM %d→%d, CreateFloatingIP %d→%d", vmsBefore, vmsAfter, fipsBefore, fipsAfter)
		}
	})

	t.Run("deploy_apply_vm_replaced_by_namesake_after_precheck", func(t *testing.T) {
		faultToolsIsolate(t)
		base := &faultCloud{noDial: true, slow: true}
		cloud := &toctouCloud{faultCloud: base}
		dir := t.TempDir()
		if err := deployplan.Save(dir, withOwnerSSHKey(faultPlan())); err != nil {
			t.Fatal(err)
		}
		r := toctouBudgetRegistry(t, cloud, dir)

		text, isErr := r.handlers["deploy_apply"](context.Background(), map[string]any{"plan_id": "plan-0123456789ab", "confirmed": true})
		var first map[string]any
		if err := json.Unmarshal([]byte(text), &first); err != nil || isErr || first["status"] != "creating" {
			t.Fatalf("first deploy_apply: isErr=%v %s", isErr, text)
		}
		next, _ := first["next_args"].(map[string]any)
		base.mu.Lock()
		base.slow = false
		vmsBefore, fipsBefore := base.seen["CreateVM"], base.seen["CreateFloatingIP"]
		origName := base.vms[0].Name
		base.mu.Unlock()

		// After pre-check GetVM succeeds, replace the original VM with a
		// different UUID carrying the exact same name.
		cloud.hookMu.Lock()
		cloud.getCalls = 0
		cloud.afterGetNth = 1
		cloud.onAfterGet = func() {
			base.mu.Lock()
			base.vms = []faultVM{{ID: namesakeID, Name: origName, Status: "running", CreatedAt: time.Now()}}
			base.mu.Unlock()
		}
		cloud.hookMu.Unlock()

		text, isErr = r.handlers["deploy_apply"](context.Background(), next)
		var m map[string]any
		if err := json.Unmarshal([]byte(text), &m); err != nil {
			t.Fatalf("not JSON: %s", text)
		}
		if !isErr || m["reason"] != clerrors.CodeVMNotFound {
			t.Fatalf("expected VM_NOT_FOUND refusal on namesake swap, got isErr=%v %s", isErr, text)
		}
		if strings.Contains(text, namesakeID) {
			t.Errorf("must not adopt or leak namesake VM %s: %s", namesakeID, text)
		}
		base.mu.Lock()
		vmsAfter, fipsAfter := base.seen["CreateVM"], base.seen["CreateFloatingIP"]
		base.mu.Unlock()
		if vmsAfter != vmsBefore || fipsAfter != fipsBefore {
			t.Errorf("namesake swap created billable resources: CreateVM %d→%d, CreateFloatingIP %d→%d", vmsBefore, vmsAfter, fipsBefore, fipsAfter)
		}
	})

	t.Run("deploy_apply_state_continuation_preview_target_lost_without_vm_id", func(t *testing.T) {
		faultToolsIsolate(t)
		prevDial := deployplan.DialSSH
		sshCalls := 0
		deployplan.DialSSH = func(context.Context, string, time.Duration) error {
			sshCalls++
			return nil
		}
		t.Cleanup(func() { deployplan.DialSSH = prevDial })

		const planID = "plan-0123456789ab"
		const existingVMID = "00000000-0000-4000-8000-00000000aa55"

		base := &faultCloud{
			noDial: true,
			vms: []faultVM{{
				ID:        existingVMID,
				Name:      "web",
				Status:    "running",
				CreatedAt: time.Now(),
			}},
		}
		cloud := &toctouCloud{faultCloud: base}
		dir := t.TempDir()
		p := withOwnerSSHKey(faultPlan())
		if err := deployplan.Save(dir, p); err != nil {
			t.Fatal(err)
		}
		sf := &state.File{
			Version: 1,
			Deployments: []state.DeploymentRecord{{
				ID:        existingVMID,
				VMID:      existingVMID,
				VMName:    p.VM.Name,
				ProjectID: p.ProjectID,
				Status:    "provisioned",
				Source:    state.SourceDeployApply,
				PlanID:    planID,
			}},
		}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		r := toctouBudgetRegistry(t, cloud, dir)
		sessCtx := WithConsentSession(context.Background(), "mcp:stdio:next-step-check")

		// 1. Preview with ONLY plan_id (no vm_id): finds existing VM from state
		//    and promises continuation (continue_existing_vm=true, no new VM).
		prevText, prevErr := r.handlers["deploy_apply"](sessCtx, map[string]any{"plan_id": planID})
		var prev map[string]any
		if err := json.Unmarshal([]byte(prevText), &prev); err != nil || !prevErr {
			t.Fatalf("preview deploy_apply: isErr=%v %s", prevErr, prevText)
		}
		if prev["status"] != "confirmation_required" || prev["continue_existing_vm"] != true || prev["vm_id"] != existingVMID {
			t.Fatalf("expected continuation preview bound to %s, got %s", existingVMID, prevText)
		}

		// 2. Between preview and confirmation: VM is deleted in cloud AND state is cleared.
		base.mu.Lock()
		base.vms = nil
		vmsBefore, fipsBefore := base.seen["CreateVM"], base.seen["CreateFloatingIP"]
		base.mu.Unlock()
		if err := state.Write(state.DefaultPath(dir), &state.File{Version: 1}); err != nil {
			t.Fatal(err)
		}

		// 3. Confirmed call with ONLY plan_id (no vm_id): MUST refuse instead of
		//    silently creating a new billable VM or FIP; plan must stay on disk.
		for attempt := 1; attempt <= 2; attempt++ {
			text, isErr := r.handlers["deploy_apply"](sessCtx, map[string]any{"plan_id": planID, "confirmed": true})
			var m map[string]any
			if err := json.Unmarshal([]byte(text), &m); err != nil {
				t.Fatalf("attempt %d not JSON: %s", attempt, text)
			}
			if !isErr || m["reason"] != clerrors.CodeVMNotFound {
				t.Fatalf("attempt %d: expected VM_NOT_FOUND refusal on lost state-preview target, got isErr=%v %s", attempt, isErr, text)
			}
			if !strings.Contains(text, "no new VM was created") && !strings.Contains(text, "новая не создана") {
				t.Errorf("attempt %d: refusal must state nothing was created: %s", attempt, text)
			}
			base.mu.Lock()
			vmsAfter, fipsAfter := base.seen["CreateVM"], base.seen["CreateFloatingIP"]
			base.mu.Unlock()
			if vmsAfter != vmsBefore || fipsAfter != fipsBefore || sshCalls != 0 {
				t.Fatalf("attempt %d: TOCTOU created billable resources or dialed SSH: CreateVM %d→%d, CreateFloatingIP %d→%d, DialSSH=%d",
					attempt, vmsBefore, vmsAfter, fipsBefore, fipsAfter, sshCalls)
			}
			if deployplan.Gone(dir, planID) {
				t.Fatalf("attempt %d: plan %s was deleted on refused continuation", attempt, planID)
			}
		}

		// 4. Requesting a preview again (without confirmed) after local state
		//    is cleared must preserve plan.Continuation (vm_id, continue_existing_vm,
		//    creates) on disk rather than silently resetting to new-VM creation;
		//    a subsequent confirmed call still refuses with VM_NOT_FOUND.
		for attempt := 1; attempt <= 2; attempt++ {
			freshText, freshErr := r.handlers["deploy_apply"](sessCtx, map[string]any{"plan_id": planID})
			var fresh map[string]any
			if err := json.Unmarshal([]byte(freshText), &fresh); err != nil || !freshErr {
				t.Fatalf("fresh preview #%d: isErr=%v %s", attempt, freshErr, freshText)
			}
			if fresh["status"] != "confirmation_required" || fresh["continue_existing_vm"] != true || fresh["vm_id"] != existingVMID {
				t.Fatalf("fresh preview #%d must preserve continuation bound to %s, got %s", attempt, existingVMID, freshText)
			}
			loaded, err := deployplan.Load(dir, planID, false)
			if err != nil || loaded.Continuation == nil || loaded.Continuation.VMID != existingVMID {
				t.Fatalf("fresh preview #%d corrupted plan.Continuation: err=%v cont=%+v", attempt, err, loaded)
			}
		}
		afterText, afterErr := r.handlers["deploy_apply"](sessCtx, map[string]any{"plan_id": planID, "confirmed": true})
		var after map[string]any
		if err := json.Unmarshal([]byte(afterText), &after); err != nil || !afterErr || after["reason"] != clerrors.CodeVMNotFound {
			t.Fatalf("confirmed call after repeated previews must still refuse VM_NOT_FOUND, got isErr=%v %s", afterErr, afterText)
		}
		base.mu.Lock()
		vmsFinal, fipsFinal := base.seen["CreateVM"], base.seen["CreateFloatingIP"]
		base.mu.Unlock()
		if vmsFinal != vmsBefore || fipsFinal != fipsBefore || sshCalls != 0 {
			t.Fatalf("after repeated previews: CreateVM %d→%d, CreateFloatingIP %d→%d, DialSSH=%d", vmsBefore, vmsFinal, fipsBefore, fipsFinal, sshCalls)
		}
		if deployplan.Gone(dir, planID) {
			t.Fatalf("plan %s was deleted after refused continuation", planID)
		}
	})

	t.Run("provision_vm_disappears_after_preview_before_execute", func(t *testing.T) {
		faultToolsIsolate(t)
		base := &faultCloud{slow: true}
		cloud := &toctouCloud{faultCloud: base}
		dir := t.TempDir()
		r := toctouBudgetRegistry(t, cloud, dir)

		text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true})
		var first map[string]any
		if err := json.Unmarshal([]byte(text), &first); err != nil || isErr || first["status"] != "creating" {
			t.Fatalf("first provision: isErr=%v %s", isErr, text)
		}
		next, _ := first["next_args"].(map[string]any)
		base.mu.Lock()
		base.slow = false
		vmsBefore, fipsBefore := base.seen["CreateVM"], base.seen["CreateFloatingIP"]
		base.mu.Unlock()

		// Step 2 calls GetVM in continuedVM (call 1), then in planProvision's
		// creatingVMTarget (call 2), and then in provisionVM's creatingVMTarget (call 3).
		// Delete the VM right after call 2 so pre-check AND preview succeed,
		// and execution sees 404.
		cloud.hookMu.Lock()
		cloud.getCalls = 0
		cloud.afterGetNth = 2
		cloud.onAfterGet = func() {
			base.mu.Lock()
			base.vms = nil
			base.mu.Unlock()
		}
		cloud.hookMu.Unlock()

		text, isErr = r.handlers["provision"](context.Background(), next)
		var m map[string]any
		if err := json.Unmarshal([]byte(text), &m); err != nil {
			t.Fatalf("not JSON: %s", text)
		}
		if !isErr || m["reason"] != clerrors.CodeVMNotFound {
			t.Fatalf("expected VM_NOT_FOUND refusal on provision TOCTOU vanish, got isErr=%v %s", isErr, text)
		}
		if !strings.Contains(text, "no new VM was created") && !strings.Contains(text, "новая не создана") {
			t.Errorf("refusal must state nothing was created: %s", text)
		}
		base.mu.Lock()
		vmsAfter, fipsAfter := base.seen["CreateVM"], base.seen["CreateFloatingIP"]
		base.mu.Unlock()
		if vmsAfter != vmsBefore || fipsAfter != fipsBefore {
			t.Errorf("provision TOCTOU vanish created billable resources: CreateVM %d→%d, CreateFloatingIP %d→%d", vmsBefore, vmsAfter, fipsBefore, fipsAfter)
		}
	})

	t.Run("provision_record_swapped_after_preview_before_execute", func(t *testing.T) {
		faultToolsIsolate(t)
		base := &faultCloud{slow: true}
		cloud := &toctouCloud{faultCloud: base}
		dir := t.TempDir()
		r := toctouBudgetRegistry(t, cloud, dir)

		text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true})
		var first map[string]any
		if err := json.Unmarshal([]byte(text), &first); err != nil || isErr || first["status"] != "creating" {
			t.Fatalf("first provision: isErr=%v %s", isErr, text)
		}
		next, _ := first["next_args"].(map[string]any)
		base.mu.Lock()
		base.slow = false
		vmsBefore, fipsBefore := base.seen["CreateVM"], base.seen["CreateFloatingIP"]
		base.mu.Unlock()

		// Right after preview succeeds, replace the local creating record with
		// a namesake record pointing to a different VM ID.
		cloud.hookMu.Lock()
		cloud.getCalls = 0
		cloud.afterGetNth = 2
		cloud.onAfterGet = func() {
			path := state.DefaultPath(dir)
			sf, err := state.Read(path)
			if err != nil {
				return
			}
			for i := range sf.Deployments {
				sf.Deployments[i].ID = namesakeID
				sf.Deployments[i].VMID = namesakeID
			}
			_ = state.Write(path, sf)
		}
		cloud.hookMu.Unlock()

		text, isErr = r.handlers["provision"](context.Background(), next)
		var m map[string]any
		if err := json.Unmarshal([]byte(text), &m); err != nil {
			t.Fatalf("not JSON: %s", text)
		}
		if !isErr || m["reason"] != clerrors.CodeVMNotFound {
			t.Fatalf("expected VM_NOT_FOUND refusal on record swap, got isErr=%v %s", isErr, text)
		}
		if !strings.Contains(text, "no new VM was created") && !strings.Contains(text, "новая не создана") {
			t.Errorf("refusal must state nothing was created: %s", text)
		}
		base.mu.Lock()
		vmsAfter, fipsAfter := base.seen["CreateVM"], base.seen["CreateFloatingIP"]
		base.mu.Unlock()
		if vmsAfter != vmsBefore || fipsAfter != fipsBefore {
			t.Errorf("provision record swap created billable resources: CreateVM %d→%d, CreateFloatingIP %d→%d", vmsBefore, vmsAfter, fipsBefore, fipsAfter)
		}
	})
}

// Corrupt, unsupported-version, or unreadable state.json during targeted
// provision continuation must preserve the original STATE_CORRUPTED error and
// recovery hint instead of masking it as VM_NOT_FOUND ("local creating record
// is no longer present"), and must never create a duplicate VM or FIP.
func TestProvision_ContinuedVM_CorruptAndUnreadableStatePreservesError(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, tc := range []struct {
		name       string
		breakState func(t *testing.T, statePath string)
		wantReason string
		wantHintEN string
		wantHintRU string
	}{
		{
			name: "corrupt_json",
			breakState: func(t *testing.T, statePath string) {
				t.Helper()
				if err := os.WriteFile(statePath, []byte("{corrupt json"), 0600); err != nil {
					t.Fatal(err)
				}
			},
			wantReason: clerrors.CodeStateCorrupted,
			wantHintEN: "Fix the JSON",
			wantHintRU: "Исправьте JSON",
		},
		{
			name: "unsupported_version",
			breakState: func(t *testing.T, statePath string) {
				t.Helper()
				if err := os.WriteFile(statePath, []byte(`{"version":999,"deployments":[]}`), 0600); err != nil {
					t.Fatal(err)
				}
			},
			wantReason: clerrors.CodeStateCorrupted,
			wantHintEN: "Upgrade evo",
			wantHintRU: "Обновите evo",
		},
		{
			name: "unreadable_state_dir_in_place",
			breakState: func(t *testing.T, statePath string) {
				t.Helper()
				if err := os.Remove(statePath); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(statePath, 0700); err != nil {
					t.Fatal(err)
				}
			},
			wantReason: clerrors.CodeConfigInvalid,
			wantHintEN: "Remove it",
			wantHintRU: "Удалите его",
		},
		{
			name: "valid_state_missing_record",
			breakState: func(t *testing.T, statePath string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(statePath), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(statePath, []byte(`{"version":1,"deployments":[]}`), 0600); err != nil {
					t.Fatal(err)
				}
			},
			wantReason: clerrors.CodeVMNotFound,
			wantHintEN: "ask the person",
			wantHintRU: "спросите человека",
		},
	} {
		for _, lang := range []string{i18n.EN, i18n.RU} {
			t.Run(tc.name+"/"+lang, func(t *testing.T) {
				i18n.SetLang(lang)
				faultToolsIsolate(t)
				cloud := &faultCloud{slow: true}
				dir := t.TempDir()
				r := progressed(budgetComputeRegistry(t, cloud, dir, engine.Timings{}))

				text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "web", "confirmed": true})
				var first map[string]any
				if err := json.Unmarshal([]byte(text), &first); err != nil || isErr || first["status"] != "creating" {
					t.Fatalf("first provision: isErr=%v %s", isErr, text)
				}
				next, _ := first["next_args"].(map[string]any)
				vmID, _ := first["vm_id"].(string)

				cloud.mu.Lock()
				cloud.slow = false
				vmsBefore, fipsBefore := cloud.seen["CreateVM"], cloud.seen["CreateFloatingIP"]
				cloud.mu.Unlock()

				tc.breakState(t, state.DefaultPath(dir))

				text, isErr = r.handlers["provision"](context.Background(), next)
				var m map[string]any
				if err := json.Unmarshal([]byte(text), &m); err != nil {
					t.Fatalf("not JSON: %s", text)
				}
				if !isErr || m["reason"] != tc.wantReason {
					t.Fatalf("got isErr=%v reason=%v, want isErr=true reason=%s\nbody=%s", isErr, m["reason"], tc.wantReason, text)
				}
				errText, _ := m["error"].(string)
				hint, _ := m["hint"].(string)
				if !strings.Contains(errText, vmID) {
					t.Errorf("error missing vm_id %s: %q", vmID, errText)
				}
				if lang == i18n.EN {
					if !strings.Contains(errText, "no new VM was created") {
						t.Errorf("EN error must state no new VM was created: %q", errText)
					}
					if !strings.Contains(hint, tc.wantHintEN) {
						t.Errorf("EN hint = %q, want substring %q", hint, tc.wantHintEN)
					}
				} else {
					if !strings.Contains(errText, "новая ВМ не создана") {
						t.Errorf("RU error must state no new VM was created: %q", errText)
					}
					if !strings.Contains(hint, tc.wantHintRU) {
						t.Errorf("RU hint = %q, want substring %q", hint, tc.wantHintRU)
					}
				}
				if tc.wantReason == clerrors.CodeStateCorrupted {
					if strings.Contains(errText, "is no longer present") || strings.Contains(errText, "больше не найдена") {
						t.Errorf("state read error was masked as missing record: %q", errText)
					}
				}
				cloud.mu.Lock()
				vmsAfter, fipsAfter := cloud.seen["CreateVM"], cloud.seen["CreateFloatingIP"]
				cloud.mu.Unlock()
				if vmsAfter != vmsBefore || fipsAfter != fipsBefore {
					t.Errorf("state failure created billable resources: CreateVM %d→%d, CreateFloatingIP %d→%d", vmsBefore, vmsAfter, fipsBefore, fipsAfter)
				}
			})
		}
	}
}

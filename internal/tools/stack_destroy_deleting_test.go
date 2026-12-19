// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/stack"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// stack_destroy answered status=destroyed while the cloud was still
// deleting some of the stack (deleting not empty): "deleted" must mean the
// resource is gone (axis 3 of CLAUDE.md §6). Until a destroy finds them
// gone, the answer is status=deleting with the next step, exit code 0; the
// job holds resources — stack_plan warns of it, stack_apply refuses it.
// External review 11.11, item (1); Risk conclusion 98.
func TestStackDestroy_DeletingUntilTheCloudFinishes(t *testing.T) {
	stackHome(t)
	r := newTestServer(t)
	j := planJob(t, `{"name":"g","secrets":[{"path":"a","value":"b"}]}`)
	key := j.Steps[0].Key
	j.Steps[0].Status, j.Status = "done", "done"
	j.Outputs[key], j.Steps[0].ResourceID = "ok", "a"
	if err := j.Save(); err != nil {
		t.Fatal(err)
	}
	answer := "deleting"
	var deletes int32
	r.handlers["secret_delete"] = func(context.Context, map[string]any) (string, bool) {
		atomic.AddInt32(&deletes, 1)
		return toJSON(map[string]any{"status": answer}), false
	}
	destroy := func(confirmed bool) (map[string]any, bool) {
		t.Helper()
		text, isErr := r.gated("stack_destroy", r.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID, "confirmed": confirmed})
		var m map[string]any
		if err := json.Unmarshal([]byte(text), &m); err != nil {
			t.Fatalf("%v: %s", err, text)
		}
		return m, isErr
	}

	m, isErr := destroy(true)
	if isErr || m["status"] != "deleting" || m["next_tool"] != "stack_destroy" || stringArg(m, "next") == "" {
		t.Fatalf("call 1, the cloud still deleting: want status=deleting with the next step, code 0; got %v (error %v)", m, isErr)
	}
	saved, err := stack.LoadJob(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Status != "deleting" {
		t.Errorf("the job must be saved as deleting, not %q", saved.Status)
	}
	if refs := stack.FindResourcefulJobs("g", ""); len(refs) != 1 {
		t.Errorf("a job the cloud is still deleting holds resources: stack_plan must warn of it, got %v", refs)
	}
	if _, err := r.appliableJob(j.ID); err == nil {
		t.Error("stack_apply must refuse a job being torn down")
	}
	if m, _ := destroy(false); m["status"] != "confirmation_required" {
		t.Errorf("the preview of a job still being deleted asks again (the CLI's --yes goes on), got %v", m)
	}

	answer = "already_deleted"
	if m, isErr := destroy(true); isErr || m["status"] != "destroyed" || m["deleting"] != nil {
		t.Fatalf("call 2, all gone: want destroyed, got %v", m)
	}
	if m, _ := destroy(true); m["status"] != "already_destroyed" {
		t.Fatalf("call 3: want already_destroyed, got %v", m)
	}
	if n := atomic.LoadInt32(&deletes); n != 2 {
		t.Errorf("deletes %d, want 2", n)
	}
}

// A job saved by 1.8.0-rc.1 or earlier as destroyed with deleting not
// empty is a teardown not finished: it reads as deleting everywhere — the
// preview asks, stack_plan warns, the confirmed call re-checks.
func TestStackDestroy_OldDestroyedWithDeletingIsUnfinished(t *testing.T) {
	stackHome(t)
	r := newTestServer(t)
	j := planJob(t, `{"name":"g","secrets":[{"path":"a","value":"b"}]}`)
	key := j.Steps[0].Key
	j.Steps[0].Status = "done"
	j.Status, j.Deleting = "destroyed", []string{key}
	j.Outputs[key], j.Steps[0].ResourceID = "ok", "a"
	if err := j.Save(); err != nil {
		t.Fatal(err)
	}
	if refs := stack.FindResourcefulJobs("g", ""); len(refs) != 1 {
		t.Errorf("an old job with deletions in progress holds resources, got %v", refs)
	}
	text, _ := r.gated("stack_destroy", r.planStackDestroy)(context.Background(), map[string]any{"job_id": j.ID})
	if !strings.Contains(text, "confirmation_required") {
		t.Errorf("preview: %s", text)
	}
	r.handlers["secret_delete"] = fakeOK(map[string]any{"status": "deleting"})
	got := callTool(t, r.gated("stack_destroy", r.planStackDestroy), map[string]any{"job_id": j.ID, "confirmed": true})
	if got["status"] != "deleting" {
		t.Errorf("re-check still deleting: %v", got)
	}
}

// A job destroyed with nothing left: stack_status answers destroyed with no
// next step, the other side of DeletionsPending (Risk conclusion 101). The
// deleting side and the preview: TestStackStatus_DeletingJobSaysWhatIsLeft-
// AndTheNextStep, TestStackDestroy_PreviewOfDeletingJobDoesNotSayDestroyed.
// The description names the deleting outcome (FB180-15).
func TestStackStatus_DestroyedHasNoNextStep(t *testing.T) {
	// Destroyed, nothing left: no next step.
	stackHome(t)
	r := newTestServer(t)
	j := planJob(t, `{"name":"g","secrets":[{"path":"a","value":"b"}]}`)
	j.Steps[0].Status, j.Status = "done", "destroyed"
	if err := j.Save(); err != nil {
		t.Fatal(err)
	}
	if got := callTool(t, r.handleStackStatus, map[string]any{"job_id": j.ID, "wait_seconds": float64(1)}); got["status"] != "destroyed" || got["next_tool"] != nil || got["deleting"] != nil {
		t.Errorf("stack_status of a destroyed job: want destroyed without a next step, got %v", got)
	}
	tl, _ := newTestServer(t).Lookup("stack_status")
	if !strings.Contains(tl.Description, "status=deleting") {
		t.Errorf("the stack_status description does not name the deleting outcome: %s", tl.Description)
	}
}

// Regression test for stack_destroy handling nested destroy cleanup_pending:
//
//	(a) only evo-owned FIP A -> destroyed;
//	(b) evo FIP A + user FIP B -> cleanup_pending, 0 DELETE on B, retry after
//	    restart re-checks without a second DELETE VM and still 0 DELETE on B;
//	(c) FIP inventory error -> cleanup_pending, after restart and FIP list
//	    recovery retry finishes teardown as destroyed without a second DELETE VM;
//	(d) evo FIP A + user FIP B -> cleanup_pending, then restart + transient VM
//	    list API_ERROR -> destroy_failed preserves CleanupPending and B's ID,
//	    then after VM list recovery retry re-checks FIPs without falsely
//	    marking destroyed and keeps B intact (0 DELETE on B, 1 DELETE VM total).
func TestStackDestroy_CleanupPendingFIPScenarios(t *testing.T) {
	const (
		projA = "11111111-1111-4111-8111-111111111111"
		vmID  = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa901"
		ifA   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbb901"
		ifB   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbb902"
		fipA  = "cccccccc-cccc-4ccc-8ccc-ccccccccc901"
		fipB  = "cccccccc-cccc-4ccc-8ccc-ccccccccc902"
		ipA   = "203.0.113.101"
		ipB   = "203.0.113.102"
	)

	newReg := func(t *testing.T, cloud *provisionReceiptCloud, root string, bound bool) *Registry {
		t.Helper()
		r := New(func(overrides map[string]any) (*engine.Engine, error) {
			proj := projA
			if p, ok := overrides["ProjectID"].(string); ok && p != "" {
				proj = p
			}
			return &engine.Engine{
				Config: config.Config{
					ProjectID: proj,
					Region:    "z",
					ImageID:   "img-1",
					Flavor:    "lowcost10-1-1",
					KeyID:     "key-stack-fip-1111",
					Secret:    "secret-stack-fip-1111",
				},
				Auth:     staticToken{},
				Cloud:    cloud,
				Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
				StateDir: root,
				Timings: engine.Timings{
					DestroyPollInterval: 5 * time.Millisecond,
					DestroyPollTimeout:  200 * time.Millisecond,
					FIPRetryInterval:    5 * time.Millisecond,
				},
			}, nil
		})
		r.SetStateDir(root)
		if bound {
			r.SetProjectPolicy(projectscope.New([]string{projA}))
		}
		return r
	}

	callDestroy := func(t *testing.T, r *Registry, jobID string, confirmed bool) (map[string]any, string, bool) {
		t.Helper()
		args := map[string]any{"job_id": jobID}
		if confirmed {
			args["confirmed"] = true
		}
		text, isErr := r.handlers["stack_destroy"](context.Background(), args)
		var out map[string]any
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatalf("unmarshal stack_destroy output (%v): %s", err, text)
		}
		return out, text, isErr
	}

	setupJob := func(t *testing.T, root string) *stack.Job {
		t.Helper()
		j := stack.Plan(stack.Manifest{Name: "fip-stack", VM: &stack.VMSpec{Name: "web"}})
		j.ProjectID = projA
		j.Status = "done"
		j.Outputs["vm"] = vmID
		j.Steps[0].Status = "done"
		j.Steps[0].ResourceID = vmID
		if err := j.Save(); err != nil {
			t.Fatal(err)
		}
		sf := &state.File{Version: 1}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID:              vmID,
			VMID:            vmID,
			VMName:          "web",
			ProjectID:       projA,
			VMIP:            ipA,
			FloatingIPID:    fipA,
			FloatingIPOwned: true,
			Status:          "running",
			CreatedAt:       time.Now(),
			UpdatedAt:       time.Now(),
		})
		if err := state.Write(state.DefaultPath(root), sf); err != nil {
			t.Fatal(err)
		}
		return j
	}

	for _, mode := range []struct {
		name  string
		bound bool
	}{
		{name: "unrestricted", bound: false},
		{name: "project_bound", bound: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Run("a_only_own_fip_A_destroys_cleanly", func(t *testing.T) {
				stackHome(t)
				root := t.TempDir()
				cloud := newProvisionReceiptCloud()
				cloud.vmsByProject[projA] = []*provision.VM{{
					ID: vmID, Name: "web", Status: "active", FloatingIP: ipA,
					InterfaceIDs:         []string{ifA},
					InterfaceFloatingIPs: []provision.IfaceFloatingIP{{ID: fipA, IPAddress: ipA}},
					AvailabilityZone:     &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
				}}
				cloud.fipsByProject[projA] = []*provision.FloatingIP{
					{ID: fipA, Name: "evo-web", IPAddress: ipA, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifA + `","vm_id":"` + vmID + `"}`)},
				}
				cloud.ifacesByProject[projA] = []*provision.Interface{
					{ID: ifA, VM: &provision.InterfaceVM{ID: vmID}},
				}
				job := setupJob(t, root)
				r := newReg(t, cloud, root, mode.bound)

				out1, text1, err1 := callDestroy(t, r, job.ID, true)
				if err1 || out1["status"] != stack.StatusDestroyed || out1["cleanup_pending"] == true {
					t.Fatalf("call 1 want destroyed without cleanup_pending, got err=%v text=%s", err1, text1)
				}
				saved, err := stack.LoadJob(job.ID)
				if err != nil || !saved.Destroyed() {
					t.Fatalf("saved job want Destroyed(), got err=%v job=%+v", err, saved)
				}
				cloud.mu.Lock()
				vmDels := cloud.deleteVMCalls
				fipDels := slices.Clone(cloud.deletedFIPs)
				cloud.mu.Unlock()
				if vmDels != 1 || !slices.Equal(fipDels, []string{fipA}) {
					t.Fatalf("deletes: vm=%d fips=%v, want vm=1 fips=[%s]", vmDels, fipDels, fipA)
				}

				// Repeat returns already_destroyed with no extra deletes.
				out2, text2, err2 := callDestroy(t, r, job.ID, true)
				if err2 || out2["status"] != "already_destroyed" {
					t.Fatalf("call 2 want already_destroyed, got err=%v text=%s", err2, text2)
				}
			})

			t.Run("b_fip_A_and_user_fip_B_keeps_cleanup_pending_and_preserves_B", func(t *testing.T) {
				stackHome(t)
				root := t.TempDir()
				cloud := newProvisionReceiptCloud()
				cloud.vmsByProject[projA] = []*provision.VM{{
					ID: vmID, Name: "web", Status: "active", FloatingIP: ipA,
					InterfaceIDs: []string{ifA, ifB},
					InterfaceFloatingIPs: []provision.IfaceFloatingIP{
						{ID: fipA, IPAddress: ipA},
						{ID: fipB, IPAddress: ipB},
					},
					AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
				}}
				cloud.fipsByProject[projA] = []*provision.FloatingIP{
					{ID: fipA, Name: "evo-web", IPAddress: ipA, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifA + `","vm_id":"` + vmID + `"}`)},
					{ID: fipB, Name: "user-reserved-b", IPAddress: ipB, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
				}
				cloud.ifacesByProject[projA] = []*provision.Interface{
					{ID: ifA, VM: &provision.InterfaceVM{ID: vmID}},
					{ID: ifB, VM: &provision.InterfaceVM{ID: vmID}},
				}
				job := setupJob(t, root)
				r1 := newReg(t, cloud, root, mode.bound)

				out1, text1, err1 := callDestroy(t, r1, job.ID, true)
				if err1 || out1["status"] == stack.StatusDestroyed || out1["status"] == "already_destroyed" || out1["cleanup_pending"] != true {
					t.Fatalf("call 1 want unfinished cleanup_pending=true, got err=%v text=%s", err1, text1)
				}
				if out1["next_tool"] != "stack_destroy" {
					t.Fatalf("call 1 want next_tool=stack_destroy, got %s", text1)
				}
				if deleted, _ := out1["deleted"].([]any); len(deleted) != 0 {
					t.Fatalf("call 1 must not classify cleanup_pending step as deleted: %s", text1)
				}
				saved1, err := stack.LoadJob(job.ID)
				if err != nil || saved1.Destroyed() || !saved1.CleanupStillPending() || !slices.Equal(saved1.CleanupPending, []string{"vm"}) {
					t.Fatalf("saved job after call 1 want CleanupStillPending([vm]), got err=%v job=%+v", err, saved1)
				}
				cloud.mu.Lock()
				vmDels1 := cloud.deleteVMCalls
				fipDels1 := slices.Clone(cloud.deletedFIPs)
				cloud.mu.Unlock()
				if vmDels1 != 1 || !slices.Equal(fipDels1, []string{fipA}) {
					t.Fatalf("call 1 deletes: vm=%d fips=%v, want vm=1 fips=[%s] (0 DELETE on B)", vmDels1, fipDels1, fipA)
				}
				if !slices.Equal(saved1.CleanupState["vm"].RetainedFIPIDs, []string{fipB}) {
					t.Fatalf("expected job.CleanupState[vm] to record user FIP B (%s), got %+v", fipB, saved1.CleanupState)
				}

				// Simulate restart: VM and FIP A are gone, user FIP B remains detached in project.
				cloud.mu.Lock()
				cloud.vmsByProject[projA] = nil
				cloud.ifacesByProject[projA] = nil
				cloud.fipsByProject[projA] = []*provision.FloatingIP{
					{ID: fipB, Name: "user-reserved-b", IPAddress: ipB, State: "available"},
				}
				cloud.mu.Unlock()

				r2 := newReg(t, cloud, root, mode.bound)
				prev2, prevText2, _ := callDestroy(t, r2, job.ID, false)
				if prev2["status"] != "confirmation_required" {
					t.Fatalf("retry preview after restart must ask again (not already_destroyed): %s", prevText2)
				}
				out2, text2, err2 := callDestroy(t, r2, job.ID, true)
				if err2 || out2["status"] == stack.StatusDestroyed || out2["status"] == "already_destroyed" || out2["cleanup_pending"] != true {
					t.Fatalf("call 2 after restart must keep cleanup_pending=true while user FIP B remains, got err=%v text=%s", err2, text2)
				}
				cloud.mu.Lock()
				vmDels2 := cloud.deleteVMCalls
				fipDels2 := slices.Clone(cloud.deletedFIPs)
				cloud.mu.Unlock()
				if vmDels2 != 1 {
					t.Fatalf("call 2 must not issue a second DELETE VM: got %d", vmDels2)
				}
				if slices.Contains(fipDels2, fipB) || !slices.Equal(fipDels2, []string{fipA}) {
					t.Fatalf("user FIP B must never be auto-deleted: fipDels=%v", fipDels2)
				}

				// Call 2b: floatingip.Gone read error must keep cleanup_pending and preserve B.
				cloud.mu.Lock()
				cloud.getFIPErr = clierrors.New(clierrors.CodeAPIError, "floating IP read failed", "")
				cloud.mu.Unlock()
				r2b := newReg(t, cloud, root, mode.bound)
				out2b, text2b, err2b := callDestroy(t, r2b, job.ID, true)
				if err2b || out2b["status"] == stack.StatusDestroyed || out2b["cleanup_pending"] != true {
					t.Fatalf("call 2b with floatingip.Gone read error must keep cleanup_pending=true, got err=%v text=%s", err2b, text2b)
				}
				saved2b, err := stack.LoadJob(job.ID)
				if err != nil || !saved2b.CleanupStillPending() || !slices.Equal(saved2b.CleanupState["vm"].RetainedFIPIDs, []string{fipB}) {
					t.Fatalf("saved job after call 2b must preserve retained FIP B (%s), got err=%v job=%+v", fipB, err, saved2b)
				}

				// Call 3: user manually releases B -> stack_destroy confirms B gone via floatingip.Gone
				// and finishes as destroyed with 0 extra VM or FIP deletes.
				cloud.mu.Lock()
				cloud.getFIPErr = nil
				cloud.fipsByProject[projA] = nil
				cloud.mu.Unlock()
				r3 := newReg(t, cloud, root, mode.bound)
				out3, text3, err3 := callDestroy(t, r3, job.ID, true)
				if err3 || out3["status"] != stack.StatusDestroyed || out3["cleanup_pending"] == true {
					t.Fatalf("call 3 after user released B want status=destroyed without cleanup_pending, got err=%v text=%s", err3, text3)
				}
				saved3, err := stack.LoadJob(job.ID)
				if err != nil || !saved3.Destroyed() || saved3.CleanupStillPending() || len(saved3.CleanupState) != 0 {
					t.Fatalf("saved job after call 3 want Destroyed() with empty CleanupState, got err=%v job=%+v", err, saved3)
				}
				cloud.mu.Lock()
				vmDels3 := cloud.deleteVMCalls
				fipDels3 := slices.Clone(cloud.deletedFIPs)
				cloud.mu.Unlock()
				if vmDels3 != 1 || !slices.Equal(fipDels3, []string{fipA}) {
					t.Fatalf("call 3 deletes: vm=%d fips=%v, want vm=1 fips=[%s]", vmDels3, fipDels3, fipA)
				}
			})

			t.Run("c_fip_inventory_error_recovers_on_retry_without_second_delete_vm", func(t *testing.T) {
				stackHome(t)
				root := t.TempDir()
				cloud := newProvisionReceiptCloud()
				cloud.vmsByProject[projA] = []*provision.VM{{
					ID: vmID, Name: "web", Status: "active", FloatingIP: ipA,
					InterfaceIDs:         []string{ifA},
					InterfaceFloatingIPs: []provision.IfaceFloatingIP{{ID: fipA, IPAddress: ipA}},
					AvailabilityZone:     &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
				}}
				cloud.fipsByProject[projA] = []*provision.FloatingIP{
					{ID: fipA, Name: "evo-web", IPAddress: ipA, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifA + `","vm_id":"` + vmID + `"}`)},
				}
				cloud.ifacesByProject[projA] = []*provision.Interface{
					{ID: ifA, VM: &provision.InterfaceVM{ID: vmID}},
				}
				cloud.listFIPsErr = clierrors.New(clierrors.CodeAPIError, "floating IP inventory temporarily unavailable", "")
				job := setupJob(t, root)
				r1 := newReg(t, cloud, root, mode.bound)

				out1, text1, err1 := callDestroy(t, r1, job.ID, true)
				if err1 || out1["status"] == stack.StatusDestroyed || out1["status"] == "already_destroyed" || out1["cleanup_pending"] != true {
					t.Fatalf("call 1 with FIP inventory error want unfinished cleanup_pending=true, got err=%v text=%s", err1, text1)
				}
				if deleted, _ := out1["deleted"].([]any); len(deleted) != 0 {
					t.Fatalf("call 1 with FIP inventory error must not list step in deleted: %s", text1)
				}
				saved1, err := stack.LoadJob(job.ID)
				if err != nil || saved1.Destroyed() || !saved1.CleanupStillPending() {
					t.Fatalf("saved job after call 1 want CleanupStillPending(), got err=%v job=%+v", err, saved1)
				}
				cloud.mu.Lock()
				vmDels1 := cloud.deleteVMCalls
				cloud.mu.Unlock()
				if vmDels1 != 1 {
					t.Fatalf("call 1 VM deletes = %d, want 1", vmDels1)
				}

				// Simulate restart + FIP inventory recovery (VM & FIP A are gone).
				cloud.mu.Lock()
				cloud.listFIPsErr = nil
				cloud.vmsByProject[projA] = nil
				cloud.ifacesByProject[projA] = nil
				cloud.fipsByProject[projA] = nil
				cloud.mu.Unlock()

				r2 := newReg(t, cloud, root, mode.bound)
				out2, text2, err2 := callDestroy(t, r2, job.ID, true)
				if err2 || out2["status"] != stack.StatusDestroyed || out2["cleanup_pending"] == true {
					t.Fatalf("call 2 after FIP inventory recovery want destroyed without cleanup_pending, got err=%v text=%s", err2, text2)
				}
				saved2, err := stack.LoadJob(job.ID)
				if err != nil || !saved2.Destroyed() || saved2.CleanupStillPending() {
					t.Fatalf("saved job after call 2 want Destroyed(), got err=%v job=%+v", err, saved2)
				}
				cloud.mu.Lock()
				vmDels2 := cloud.deleteVMCalls
				cloud.mu.Unlock()
				if vmDels2 != 1 {
					t.Fatalf("call 2 must not issue a second DELETE VM: got %d", vmDels2)
				}
				if left := intent.Pending(intent.Dir(root)); len(left) != 0 {
					t.Fatalf("expected all intents closed after recovery, got %+v", left)
				}

				// Third call now returns already_destroyed.
				out3, text3, err3 := callDestroy(t, r2, job.ID, true)
				if err3 || out3["status"] != "already_destroyed" {
					t.Fatalf("call 3 want already_destroyed, got err=%v text=%s", err3, text3)
				}
			})

			t.Run("d_transient_vm_list_error_preserves_cleanup_pending_and_retained_B", func(t *testing.T) {
				stackHome(t)
				root := t.TempDir()
				cloud := newProvisionReceiptCloud()
				cloud.vmsByProject[projA] = []*provision.VM{{
					ID: vmID, Name: "web", Status: "active", FloatingIP: ipA,
					InterfaceIDs: []string{ifA, ifB},
					InterfaceFloatingIPs: []provision.IfaceFloatingIP{
						{ID: fipA, IPAddress: ipA},
						{ID: fipB, IPAddress: ipB},
					},
					AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
				}}
				cloud.fipsByProject[projA] = []*provision.FloatingIP{
					{ID: fipA, Name: "evo-web", IPAddress: ipA, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifA + `","vm_id":"` + vmID + `"}`)},
					{ID: fipB, Name: "user-reserved-b", IPAddress: ipB, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
				}
				cloud.ifacesByProject[projA] = []*provision.Interface{
					{ID: ifA, VM: &provision.InterfaceVM{ID: vmID}},
					{ID: ifB, VM: &provision.InterfaceVM{ID: vmID}},
				}
				job := setupJob(t, root)
				r1 := newReg(t, cloud, root, mode.bound)

				// Call 1: deletes VM and evo FIP A, leaves user FIP B pending.
				out1, text1, err1 := callDestroy(t, r1, job.ID, true)
				if err1 || out1["status"] == stack.StatusDestroyed || out1["cleanup_pending"] != true {
					t.Fatalf("call 1 want cleanup_pending=true, got err=%v text=%s", err1, text1)
				}
				saved1, err := stack.LoadJob(job.ID)
				if err != nil || saved1.Destroyed() || !saved1.CleanupStillPending() || !slices.Equal(saved1.CleanupPending, []string{"vm"}) {
					t.Fatalf("saved job after call 1 want CleanupPending=[vm], got err=%v job=%+v", err, saved1)
				}
				if !slices.Equal(saved1.CleanupState["vm"].RetainedFIPIDs, []string{fipB}) {
					t.Fatalf("saved job after call 1 want CleanupState[vm]=[%s], got %+v", fipB, saved1.CleanupState)
				}

				// Call 2 after restart: VM and FIP A are gone, user FIP B remains,
				// and ListVMsInProject transiently fails with API_ERROR.
				cloud.mu.Lock()
				cloud.vmsByProject[projA] = nil
				cloud.ifacesByProject[projA] = nil
				cloud.fipsByProject[projA] = []*provision.FloatingIP{
					{ID: fipB, Name: "user-reserved-b", IPAddress: ipB, State: "available"},
				}
				cloud.listVMsErr = clierrors.New(clierrors.CodeAPIError, "compute VM list temporarily unavailable", "")
				cloud.mu.Unlock()

				r2 := newReg(t, cloud, root, mode.bound)
				out2, text2, err2 := callDestroy(t, r2, job.ID, true)
				if !err2 || out2["status"] != "destroy_failed" {
					t.Fatalf("call 2 with VM list API_ERROR want destroy_failed error, got err=%v text=%s", err2, text2)
				}
				saved2, err := stack.LoadJob(job.ID)
				if err != nil || saved2.Destroyed() || saved2.Status != "destroy_failed" {
					t.Fatalf("saved job after call 2 want destroy_failed (not Destroyed), got err=%v job=%+v", err, saved2)
				}
				if !slices.Equal(saved2.CleanupPending, []string{"vm"}) {
					t.Fatalf("call 2 must preserve CleanupPending=[vm], got %+v", saved2.CleanupPending)
				}
				if !slices.Equal(saved2.CleanupState["vm"].RetainedFIPIDs, []string{fipB}) {
					t.Fatalf("call 2 must preserve CleanupState[vm] retained FIP B (%s), got %+v", fipB, saved2.CleanupState)
				}

				// Call 3 after VM list recovers: must re-read FIPs, keep cleanup_pending,
				// never mark destroyed, and never delete VM again or touch user FIP B.
				cloud.mu.Lock()
				cloud.listVMsErr = nil
				fipCallsBefore3 := cloud.listFIPCalls
				cloud.mu.Unlock()

				r3 := newReg(t, cloud, root, mode.bound)
				prev3, prevText3, _ := callDestroy(t, r3, job.ID, false)
				if prev3["status"] != "confirmation_required" {
					t.Fatalf("call 3 preview after recovery must ask confirmation (not already_destroyed): %s", prevText3)
				}
				out3, text3, err3 := callDestroy(t, r3, job.ID, true)
				if err3 || out3["status"] == stack.StatusDestroyed || out3["status"] == "already_destroyed" || out3["cleanup_pending"] != true {
					t.Fatalf("call 3 after VM list recovery must keep cleanup_pending=true (not destroyed), got err=%v text=%s", err3, text3)
				}
				saved3, err := stack.LoadJob(job.ID)
				if err != nil || saved3.Destroyed() || !saved3.CleanupStillPending() || !slices.Equal(saved3.CleanupPending, []string{"vm"}) {
					t.Fatalf("saved job after call 3 want CleanupStillPending([vm]), got err=%v job=%+v", err, saved3)
				}
				if !slices.Equal(saved3.CleanupState["vm"].RetainedFIPIDs, []string{fipB}) {
					t.Fatalf("saved job after call 3 must keep retained FIP B (%s), got %+v", fipB, saved3.CleanupState)
				}
				cloud.mu.Lock()
				fipCallsAfter3 := cloud.listFIPCalls
				vmDels3 := cloud.deleteVMCalls
				fipDels3 := slices.Clone(cloud.deletedFIPs)
				remainingFIPs3 := slices.Clone(cloud.fipsByProject[projA])
				cloud.mu.Unlock()
				if fipCallsAfter3 <= fipCallsBefore3 {
					t.Fatalf("call 3 must re-read FIP list (before=%d after=%d)", fipCallsBefore3, fipCallsAfter3)
				}
				if vmDels3 != 1 {
					t.Fatalf("call 3 must keep DELETE VM == 1, got %d", vmDels3)
				}
				if slices.Contains(fipDels3, fipB) || !slices.Equal(fipDels3, []string{fipA}) {
					t.Fatalf("user FIP B must never be deleted: deletedFIPs=%v", fipDels3)
				}
				if len(remainingFIPs3) != 1 || remainingFIPs3[0].ID != fipB {
					t.Fatalf("user FIP B must remain in project, got %+v", remainingFIPs3)
				}
			})

			t.Run("e_lost_delete_vm_response_persists_B_before_delete_and_preserves_on_restart", func(t *testing.T) {
				stackHome(t)
				root := t.TempDir()
				cloud := newProvisionReceiptCloud()
				cloud.vmsByProject[projA] = []*provision.VM{{
					ID: vmID, Name: "web", Status: "active", FloatingIP: ipA,
					InterfaceIDs: []string{ifA, ifB},
					InterfaceFloatingIPs: []provision.IfaceFloatingIP{
						{ID: fipA, IPAddress: ipA},
						{ID: fipB, IPAddress: ipB},
					},
					AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
				}}
				cloud.fipsByProject[projA] = []*provision.FloatingIP{
					{ID: fipA, Name: "evo-web", IPAddress: ipA, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifA + `","vm_id":"` + vmID + `"}`)},
					{ID: fipB, Name: "user-reserved-b", IPAddress: ipB, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
				}
				cloud.ifacesByProject[projA] = []*provision.Interface{
					{ID: ifA, VM: &provision.InterfaceVM{ID: vmID}},
					{ID: ifB, VM: &provision.InterfaceVM{ID: vmID}},
				}
				job := setupJob(t, root)

				// Verify CleanupState on disk already records user FIP B BEFORE DeleteVM finishes,
				// and simulate a lost transport response after the cloud accepted DELETE VM.
				var persistedBeforeDelete bool
				cloud.onDeleteVM = func() {
					if snap, err := stack.LoadJob(job.ID); err == nil && slices.Equal(snap.CleanupState["vm"].RetainedFIPIDs, []string{fipB}) {
						persistedBeforeDelete = true
					}
				}
				cloud.deleteVMErr = clierrors.New(clierrors.CodeAPIUnreachable, "transport timeout after DELETE accepted", "")

				r1 := newReg(t, cloud, root, mode.bound)
				out1, text1, err1 := callDestroy(t, r1, job.ID, true)
				if !err1 || out1["status"] != "destroy_failed" {
					t.Fatalf("call 1 on lost DELETE response want destroy_failed, got err=%v text=%s", err1, text1)
				}
				if !persistedBeforeDelete {
					t.Fatalf("expected user FIP B (%s) durably saved in job.CleanupState before DELETE VM went out", fipB)
				}
				saved1, err := stack.LoadJob(job.ID)
				if err != nil || !slices.Equal(saved1.CleanupState["vm"].RetainedFIPIDs, []string{fipB}) || !slices.Equal(saved1.CleanupPending, []string{"vm"}) {
					t.Fatalf("saved job after lost response must retain B (%s): err=%v job=%+v", fipB, err, saved1)
				}

				// Restart: VM is already gone in cloud (DELETE was accepted), FIP A and user FIP B are detached.
				cloud.mu.Lock()
				cloud.onDeleteVM = nil
				cloud.deleteVMErr = nil
				cloud.vmsByProject[projA] = nil
				cloud.ifacesByProject[projA] = nil
				cloud.fipsByProject[projA] = []*provision.FloatingIP{
					{ID: fipA, Name: "evo-web", IPAddress: ipA, State: "available"},
					{ID: fipB, Name: "user-reserved-b", IPAddress: ipB, State: "available"},
				}
				cloud.mu.Unlock()

				r2 := newReg(t, cloud, root, mode.bound)
				out2, text2, err2 := callDestroy(t, r2, job.ID, true)
				if err2 || out2["status"] == stack.StatusDestroyed || out2["cleanup_pending"] != true {
					t.Fatalf("call 2 after restart must keep cleanup_pending=true for B, got err=%v text=%s", err2, text2)
				}
				saved2, err := stack.LoadJob(job.ID)
				if err != nil || !saved2.CleanupStillPending() || !slices.Equal(saved2.CleanupState["vm"].RetainedFIPIDs, []string{fipB}) {
					t.Fatalf("saved job after call 2 must keep B (%s): err=%v job=%+v", fipB, err, saved2)
				}
				cloud.mu.Lock()
				vmDels := cloud.deleteVMCalls
				fipDels := slices.Clone(cloud.deletedFIPs)
				cloud.mu.Unlock()
				if vmDels != 1 {
					t.Fatalf("must not issue a second DELETE VM after restart: got %d", vmDels)
				}
				if slices.Contains(fipDels, fipB) || !slices.Equal(fipDels, []string{fipA}) {
					t.Fatalf("must release only evo FIP A and never auto-delete B: fipDels=%v", fipDels)
				}
			})

			t.Run("f_status_deleting_persists_B_before_delete_and_preserves_on_restart", func(t *testing.T) {
				stackHome(t)
				root := t.TempDir()
				cloud := newProvisionReceiptCloud()
				cloud.vmsByProject[projA] = []*provision.VM{{
					ID: vmID, Name: "web", Status: "active", FloatingIP: ipA,
					InterfaceIDs: []string{ifA, ifB},
					InterfaceFloatingIPs: []provision.IfaceFloatingIP{
						{ID: fipA, IPAddress: ipA},
						{ID: fipB, IPAddress: ipB},
					},
					AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
				}}
				cloud.fipsByProject[projA] = []*provision.FloatingIP{
					{ID: fipA, Name: "evo-web", IPAddress: ipA, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifA + `","vm_id":"` + vmID + `"}`)},
					{ID: fipB, Name: "user-reserved-b", IPAddress: ipB, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
				}
				cloud.ifacesByProject[projA] = []*provision.Interface{
					{ID: ifA, VM: &provision.InterfaceVM{ID: vmID}},
					{ID: ifB, VM: &provision.InterfaceVM{ID: vmID}},
				}
				cloud.keepDeletingOnDelete = true
				job := setupJob(t, root)

				r1 := New(func(overrides map[string]any) (*engine.Engine, error) {
					proj := projA
					if p, ok := overrides["ProjectID"].(string); ok && p != "" {
						proj = p
					}
					return &engine.Engine{
						Config: config.Config{
							ProjectID: proj,
							Region:    "z",
							ImageID:   "img-1",
							Flavor:    "lowcost10-1-1",
							KeyID:     "key-stack-fip-1111",
							Secret:    "secret-stack-fip-1111",
						},
						Auth:     staticToken{},
						Cloud:    cloud,
						Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
						StateDir: root,
						Timings: engine.Timings{
							DestroyPollInterval: 10 * time.Millisecond,
							DestroyPollTimeout:  2 * time.Second,
							FIPRetryInterval:    5 * time.Millisecond,
						},
					}, nil
				})
				r1.SetStateDir(root)
				if mode.bound {
					r1.SetProjectPolicy(projectscope.New([]string{projA}))
				}
				r1.SetCallBudget(500 * time.Millisecond)
				out1, text1, err1 := callDestroy(t, r1, job.ID, true)
				if err1 || out1["status"] != stack.StatusDeleting {
					t.Fatalf("call 1 while VM stays deleting want status=deleting, got err=%v text=%s", err1, text1)
				}
				saved1, err := stack.LoadJob(job.ID)
				if err != nil || saved1.Status != stack.StatusDeleting || !slices.Equal(saved1.CleanupState["vm"].RetainedFIPIDs, []string{fipB}) {
					t.Fatalf("saved job in status=deleting must retain B (%s): err=%v job=%+v", fipB, err, saved1)
				}

				// Restart: VM has finished deleting in cloud; B remains detached.
				cloud.mu.Lock()
				cloud.keepDeletingOnDelete = false
				cloud.vmsByProject[projA] = nil
				cloud.ifacesByProject[projA] = nil
				cloud.fipsByProject[projA] = []*provision.FloatingIP{
					{ID: fipA, Name: "evo-web", IPAddress: ipA, State: "available"},
					{ID: fipB, Name: "user-reserved-b", IPAddress: ipB, State: "available"},
				}
				cloud.mu.Unlock()

				r2 := newReg(t, cloud, root, mode.bound)
				out2, text2, err2 := callDestroy(t, r2, job.ID, true)
				if err2 || out2["status"] == stack.StatusDestroyed || out2["cleanup_pending"] != true {
					t.Fatalf("call 2 after restart from deleting must keep cleanup_pending=true for B, got err=%v text=%s", err2, text2)
				}
				saved2, err := stack.LoadJob(job.ID)
				if err != nil || !saved2.CleanupStillPending() || !slices.Equal(saved2.CleanupState["vm"].RetainedFIPIDs, []string{fipB}) {
					t.Fatalf("saved job after call 2 must retain B (%s): err=%v job=%+v", fipB, err, saved2)
				}
				cloud.mu.Lock()
				vmDels := cloud.deleteVMCalls
				fipDels := slices.Clone(cloud.deletedFIPs)
				cloud.mu.Unlock()
				if vmDels != 1 {
					t.Fatalf("must not issue a second DELETE VM after restart: got %d", vmDels)
				}
				if slices.Contains(fipDels, fipB) || !slices.Equal(fipDels, []string{fipA}) {
					t.Fatalf("must release only evo FIP A and never auto-delete B: fipDels=%v", fipDels)
				}
			})

			t.Run("g_cleanup_state_save_error_aborts_before_delete_vm", func(t *testing.T) {
				stackHome(t)
				root := t.TempDir()
				cloud := newProvisionReceiptCloud()
				cloud.vmsByProject[projA] = []*provision.VM{{
					ID: vmID, Name: "web", Status: "active", FloatingIP: ipA,
					InterfaceIDs: []string{ifA, ifB},
					InterfaceFloatingIPs: []provision.IfaceFloatingIP{
						{ID: fipA, IPAddress: ipA},
						{ID: fipB, IPAddress: ipB},
					},
					AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
				}}
				cloud.fipsByProject[projA] = []*provision.FloatingIP{
					{ID: fipA, Name: "evo-web", IPAddress: ipA, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifA + `","vm_id":"` + vmID + `"}`)},
					{ID: fipB, Name: "user-reserved-b", IPAddress: ipB, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifB + `"}`)},
				}
				cloud.ifacesByProject[projA] = []*provision.Interface{
					{ID: ifA, VM: &provision.InterfaceVM{ID: vmID}},
					{ID: ifB, VM: &provision.InterfaceVM{ID: vmID}},
				}
				job := setupJob(t, root)
				// Fail only the cleanup checkpoint after ListFloatingIPs. The final
				// save must succeed so it cannot cause destroy_failed on its own.
				var listed, syncFailed atomic.Bool
				cloud.onListFIPs = func() { listed.Store(true) }
				syncFile := stack.DurableSyncFile
				stack.DurableSyncFile = func(f *os.File) error {
					if listed.Load() && syncFailed.CompareAndSwap(false, true) {
						return os.ErrPermission
					}
					return syncFile(f)
				}
				t.Cleanup(func() { stack.DurableSyncFile = syncFile })

				r1 := newReg(t, cloud, root, mode.bound)
				out1, text1, err1 := callDestroy(t, r1, job.ID, true)
				if !err1 || out1["status"] != "destroy_failed" {
					t.Fatalf("save failure before DELETE VM want destroy_failed, got err=%v text=%s", err1, text1)
				}
				if !listed.Load() || !syncFailed.Load() {
					t.Fatal("expected a failed checkpoint after listing floating IPs")
				}
				cloud.mu.Lock()
				vmDels := cloud.deleteVMCalls
				cloud.mu.Unlock()
				if vmDels != 0 {
					t.Fatalf("CleanupState save failure MUST abort before DELETE VM, got deleteVMCalls=%d", vmDels)
				}
				saved, err := stack.LoadJob(job.ID)
				if err != nil {
					t.Fatal(err)
				}
				if saved.Status != "destroy_failed" || len(saved.CleanupPending) != 0 || len(saved.CleanupState) != 0 {
					t.Fatalf("failed checkpoint must roll back before the final save: status=%q pending=%v state=%v", saved.Status, saved.CleanupPending, saved.CleanupState)
				}
			})
		})
	}
}

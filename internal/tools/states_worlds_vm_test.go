// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// vmLifecycleRow is what a VM lifecycle tool (deploy, deploy_apply, destroy,
// provision) answers for a VM in a specification state (compute:VmState).
type vmLifecycleRow string

const (
	// deploy: stopped/stopping VM is refused before the question with
	// SSH_TIMEOUT, cause=vm_stopped, next_tool=vm_start; 0 SSH connects.
	vmRowDeployStopped vmLifecycleRow = "deploy: refused vm_stopped"
	// deploy: asks on confirmed=false; confirmed=true proceeds to SSH connect.
	vmRowDeployAsks vmLifecycleRow = "deploy: asks then connects"
	// deploy_apply: asks on confirmed=false; confirmed=true adopts running VM and finishes.
	vmRowApplyRunning vmLifecycleRow = "deploy_apply: adopts running"
	// deploy_apply: asks on confirmed=false; confirmed=true waits until poll timeout (VM_PROVISION_FAILED).
	vmRowApplyWaitsTimeout vmLifecycleRow = "deploy_apply: waits then timeout"
	// deploy_apply: asks on confirmed=false; confirmed=true refuses failed VM (VM_PROVISION_FAILED, error state).
	vmRowApplyFailed vmLifecycleRow = "deploy_apply: adopts error state"
	// deploy_apply: asks on confirmed=false; confirmed=true refuses non-running VM with vm_status=state.
	vmRowApplyOtherState vmLifecycleRow = "deploy_apply: adopts other state"
	vmRowDestroyBusy     vmLifecycleRow = "destroy: refuses during a rebuild"
	// destroy: asks on confirmed=false; confirmed=true sends 1 DeleteVMInProject and answers ok.
	vmRowDestroyDeletes vmLifecycleRow = "destroy: asks then deletes"
	// destroy: asks on confirmed=false; confirmed=true skips DeleteVMInProject (0 deletes) and waits;
	// if VM stays deleting, answers partial (unconfirmed).
	vmRowDestroyWaitsDeleting vmLifecycleRow = "destroy: skips delete, waits"
	// provision: foreign VM with the name in any state is refused before the question (USAGE, existing_id).
	vmRowProvisionTaken vmLifecycleRow = "provision: refused name taken"
)

// vmLifecycleStateRows is the table «state → answer» of deploy, deploy_apply,
// destroy, and provision, one row per state of compute:VmState in
// scripts/api-contract-states.json.
var vmLifecycleStateRows = map[string]map[string]vmLifecycleRow{
	"deploy": {
		"running":        vmRowDeployAsks,
		"stopped":        vmRowDeployStopped,
		"error":          vmRowDeployAsks,
		"error_creating": vmRowDeployAsks,
		"error_deleting": vmRowDeployAsks,
		"creating":       vmRowDeployAsks,
		"starting":       vmRowDeployAsks,
		"stopping":       vmRowDeployStopped,
		"rebooting":      vmRowDeployAsks,
		"rebuilding":     vmRowDeployAsks,
		"deleting":       vmRowDeployAsks,
		"updating":       vmRowDeployAsks,
	},
	"deploy_apply": {
		"running":        vmRowApplyRunning,
		"stopped":        vmRowApplyOtherState,
		"error":          vmRowApplyFailed,
		"error_creating": vmRowApplyFailed,
		"error_deleting": vmRowApplyFailed,
		"creating":       vmRowApplyWaitsTimeout,
		"starting":       vmRowApplyWaitsTimeout,
		"stopping":       vmRowApplyOtherState,
		"rebooting":      vmRowApplyOtherState,
		"rebuilding":     vmRowApplyWaitsTimeout,
		"deleting":       vmRowApplyOtherState,
		"updating":       vmRowApplyOtherState,
	},
	"destroy": {
		"running":        vmRowDestroyDeletes,
		"stopped":        vmRowDestroyDeletes,
		"error":          vmRowDestroyDeletes,
		"error_creating": vmRowDestroyDeletes,
		"error_deleting": vmRowDestroyDeletes,
		"creating":       vmRowDestroyDeletes,
		"starting":       vmRowDestroyDeletes,
		"stopping":       vmRowDestroyDeletes,
		"rebooting":      vmRowDestroyDeletes,
		"rebuilding":     vmRowDestroyBusy,
		"deleting":       vmRowDestroyWaitsDeleting,
		"updating":       vmRowDestroyDeletes,
	},
	"provision": {
		"running":        vmRowProvisionTaken,
		"stopped":        vmRowProvisionTaken,
		"error":          vmRowProvisionTaken,
		"error_creating": vmRowProvisionTaken,
		"error_deleting": vmRowProvisionTaken,
		"creating":       vmRowProvisionTaken,
		"starting":       vmRowProvisionTaken,
		"stopping":       vmRowProvisionTaken,
		"rebooting":      vmRowProvisionTaken,
		"rebuilding":     vmRowProvisionTaken,
		"deleting":       vmRowProvisionTaken,
		"updating":       vmRowProvisionTaken,
	},
}

func init() { addStateRows(stateRowsOf, vmLifecycleStateRows) }

func TestStates_VMLifecycle_EveryStateOfTheSpecHasAWorld(t *testing.T) {
	t.Run("deploy", func(t *testing.T) {
		for state, row := range vmLifecycleStateRows["deploy"] {
			for _, confirmed := range []bool{false, true} {
				r, _, cloud, seen := stoppedVMWorld(t, state, false)
				beforeCreates := countCloudCalls(cloud, "CreateVM")
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				text, isErr := r.handlers["deploy"](ctx, map[string]any{"confirmed": confirmed})
				cancel()
				var m map[string]any
				_ = json.Unmarshal([]byte(text), &m)
				connect, _ := seen.counts()
				creates := countCloudCalls(cloud, "CreateVM") - beforeCreates
				var problem string
				switch row {
				case vmRowDeployStopped:
					if !isErr || m["reason"] != clerrors.CodeSSHTimeout || m["cause"] != "vm_stopped" || m["vm_state"] != state || m["next_tool"] != "vm_start" {
						problem = "not SSH_TIMEOUT with cause=vm_stopped, vm_state, next_tool=vm_start"
					}
					if connect != 0 {
						problem = "connected via SSH to a stopped/stopping VM"
					}
				case vmRowDeployAsks:
					if confirmed {
						if connect == 0 {
							problem = "confirmed deploy did not proceed to SSH connect"
						}
					} else {
						if m["status"] != "confirmation_required" {
							problem = "no question"
						}
						if connect != 0 {
							problem = "unconfirmed deploy attempted SSH connect"
						}
					}
				}
				if problem != "" {
					t.Errorf("deploy of VM in %s (%s), confirmed=%v: %s: %s", state, row, confirmed, problem, text)
				}
				if creates != 0 {
					t.Errorf("deploy of VM in %s (%s), confirmed=%v: created %d VMs, want 0", state, row, confirmed, creates)
				}
			}
		}
	})

	t.Run("deploy_apply", func(t *testing.T) {
		for state, row := range vmLifecycleStateRows["deploy_apply"] {
			for _, confirmed := range []bool{false, true} {
				cloud := &faultCloud{}
				vm, err := cloud.CreateVM(context.Background(), provision.CreateVMRequest{Name: "web", ProjectID: faultProject})
				if err != nil {
					t.Fatal(err)
				}
				cloud.setVMState(vm.ID, state)
				r, dir := faultToolsRegistry(t, cloud)
				// Use an explicit owner SSH key so deploy_apply passes the access gate
				// without local password-file storage (unsupported on Windows) and
				// exercises every VM state on every OS.
				plan := withOwnerSSHKey(faultPlan())
				plan.PlanID = "plan-0123456789ab"
				plan.VM.Name = "web"
				plan.Network.FloatingIP = false
				plan.Owned = []string{vm.ID}
				if err := writePlanFile(dir, plan.PlanID, plan); err != nil {
					t.Fatal(err)
				}
				beforeCreates := countCloudCalls(cloud, "CreateVM")
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				text, isErr := r.handlers["deploy_apply"](ctx, map[string]any{"plan_id": plan.PlanID, "confirmed": confirmed})
				cancel()
				var m map[string]any
				_ = json.Unmarshal([]byte(text), &m)
				creates := countCloudCalls(cloud, "CreateVM") - beforeCreates
				var problem string
				if !confirmed {
					if m["status"] != "confirmation_required" {
						problem = "no question"
					}
				} else {
					switch row {
					case vmRowApplyRunning:
						if isErr || m["status"] != "running" || m["vm_id"] != vm.ID || !strings.Contains(text, "adopted") {
							problem = "did not adopt running VM cleanly"
						}
					case vmRowApplyWaitsTimeout:
						if !isErr || m["reason"] != clerrors.CodeVMProvisionFailed || m["vm_status"] != "timeout" {
							problem = "not VM_PROVISION_FAILED with vm_status=timeout"
						}
					case vmRowApplyFailed:
						if !isErr || m["reason"] != clerrors.CodeVMProvisionFailed || !strings.Contains(text, "error state") {
							problem = "not VM_PROVISION_FAILED naming error state"
						}
					case vmRowApplyOtherState:
						if !isErr || m["reason"] != clerrors.CodeVMProvisionFailed || m["vm_status"] != state {
							problem = "not VM_PROVISION_FAILED with vm_status=" + state
						}
					}
				}
				if problem != "" {
					t.Errorf("deploy_apply of owned VM in %s (%s), confirmed=%v: %s: %s", state, row, confirmed, problem, text)
				}
				if creates != 0 {
					t.Errorf("deploy_apply of owned VM in %s (%s), confirmed=%v: created %d VMs, want 0", state, row, confirmed, creates)
				}
			}
		}
	})

	t.Run("destroy", func(t *testing.T) {
		for state, row := range vmLifecycleStateRows["destroy"] {
			for _, confirmed := range []bool{false, true} {
				cloud := &faultCloud{}
				vm, err := cloud.CreateVM(context.Background(), provision.CreateVMRequest{Name: "web", ProjectID: faultProject})
				if err != nil {
					t.Fatal(err)
				}
				cloud.setVMState(vm.ID, state)
				r, _ := faultToolsRegistry(t, cloud)
				beforeDeletes := countCloudCalls(cloud, "DeleteVM")
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				text, isErr := r.handlers["destroy"](ctx, map[string]any{"vm_id": vm.ID, "confirmed": confirmed})
				cancel()
				var m map[string]any
				_ = json.Unmarshal([]byte(text), &m)
				deletes := countCloudCalls(cloud, "DeleteVM") - beforeDeletes
				wantDeletes := 0
				var problem string
				if row == vmRowDestroyBusy {
					if !isErr || m["reason"] != clerrors.CodeUsage || !strings.Contains(text, state) {
						problem = "not USAGE naming the busy state"
					}
				} else if !confirmed {
					if m["status"] != "confirmation_required" {
						problem = "no question"
					}
				} else {
					switch row {
					case vmRowDestroyDeletes:
						wantDeletes = 1
						if isErr || m["status"] != "ok" {
							problem = "delete after consent did not succeed"
						}
					case vmRowDestroyWaitsDeleting:
						wantDeletes = 0
						if !isErr || m["status"] != "partial" {
							problem = "deleting VM did not skip delete and answer partial while still listed"
						}
					}
				}
				if problem != "" {
					t.Errorf("destroy of VM in %s (%s), confirmed=%v: %s: %s", state, row, confirmed, problem, text)
				}
				if deletes != wantDeletes {
					t.Errorf("destroy of VM in %s (%s), confirmed=%v: %d deletes, want %d", state, row, confirmed, deletes, wantDeletes)
				}
			}
		}
	})

	t.Run("provision", func(t *testing.T) {
		for state, row := range vmLifecycleStateRows["provision"] {
			for _, confirmed := range []bool{false, true} {
				cloud := &faultCloud{}
				vm, err := cloud.CreateVM(context.Background(), provision.CreateVMRequest{Name: "web", ProjectID: faultProject})
				if err != nil {
					t.Fatal(err)
				}
				cloud.setVMState(vm.ID, state)
				r, _ := faultToolsRegistry(t, cloud)
				beforeCreates := countCloudCalls(cloud, "CreateVM")
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				text, isErr := withTestApproval(r.handlers["provision"])(ctx, map[string]any{
					"name":         "web",
					"no_public_ip": true,
					"confirmed":    confirmed,
				})
				cancel()
				var m map[string]any
				_ = json.Unmarshal([]byte(text), &m)
				creates := countCloudCalls(cloud, "CreateVM") - beforeCreates
				var problem string
				if row == vmRowProvisionTaken {
					if !isErr || m["reason"] != clerrors.CodeUsage || m["existing_id"] != vm.ID || !strings.Contains(text, state) {
						problem = "not USAGE naming existing_id and state"
					}
				}
				if problem != "" {
					t.Errorf("provision with existing VM in %s (%s), confirmed=%v: %s: %s", state, row, confirmed, problem, text)
				}
				if creates != 0 {
					t.Errorf("provision with existing VM in %s (%s), confirmed=%v: created %d VMs, want 0", state, row, confirmed, creates)
				}
			}
		}
	})
}

func countCloudCalls(c *faultCloud, prefix string) int {
	n := 0
	for _, op := range c.callLog() {
		if strings.HasPrefix(op, prefix) {
			n++
		}
	}
	return n
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func recordDeployment(dir string, maker *state.Maker, plan *deployplan.Plan, result *deployplan.ApplyResult, status string) error {
	return recordDeploymentFor(nil, dir, maker, plan, result, status)
}

func TestDeploymentPlanRecheckedUnderApplyLock(t *testing.T) {
	for _, replacement := range []string{"another project", "no project", "same project, new parameters", "different plan id"} {
		t.Run(replacement, func(t *testing.T) {
			cloud := &faultCloud{noDial: true}
			r, dir := faultToolsRegistry(t, cloud)
			r.SetProjectBound()
			p := withOwnerSSHKey(faultPlan())
			p.Network.FloatingIP = false
			if err := deployplan.Save(dir, p); err != nil {
				t.Fatal(err)
			}
			saved, err := r.loadCallPlan("deploy_apply", p.PlanID, "")
			if err != nil {
				t.Fatal(err)
			}
			ctx := withCallProject(context.WithValue(t.Context(), admittedPlanKey{}, saved), p.ProjectID)
			approved, err := r.planDeployApply(ctx, map[string]any{"plan_id": p.PlanID})
			if err != nil || approved.Execute == nil {
				t.Fatalf("preview: %v", err)
			}
			requested := p.PlanID
			switch replacement {
			case "another project":
				p.ProjectID = "elsewhere"
			case "no project":
				p.ProjectID = ""
			case "different plan id":
				p.PlanID = "plan-00cafe123456"
			default:
				p.VM.Flavor.Name = "replacement-flavor"
			}
			if err := writePlanFile(dir, requested, p); err != nil {
				t.Fatal(err)
			}
			text, refused := approved.Execute(ctx)
			if !refused || len(cloud.callLog()) != 0 || strings.Contains(text, "replacement-flavor") {
				t.Fatalf("stale plan was accepted: %s (%v)", text, cloud.callLog())
			}
			path := filepath.Join(config.DataDir(dir), "plans", requested+".json")
			data, err := os.ReadFile(path)
			var disk deployplan.Plan
			if err != nil || json.Unmarshal(data, &disk) != nil || disk.ProjectID != p.ProjectID || disk.PlanID != p.PlanID || disk.VM.Flavor.Name != p.VM.Flavor.Name {
				t.Fatal("replacement plan changed")
			}
		})
	}
}

func TestPlanAdoptionSeesOnlyVMsInItsProject(t *testing.T) {
	cloud := &faultCloud{noDial: true}
	r, dir := faultToolsRegistry(t, cloud)
	r.SetProjectBound()
	vm, err := cloud.CreateVM(t.Context(), provision.CreateVMRequest{Name: "web", ProjectID: faultProject})
	if err != nil {
		t.Fatal(err)
	}
	plan := withOwnerSSHKey(faultPlan())
	plan.CreatedAt = time.Now().Add(time.Hour)
	plan.Network.FloatingIP = false
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{"elsewhere", ""} {
		rec := state.DeploymentRecord{ID: vm.ID, VMID: vm.ID, ProjectID: project, Status: "running"}
		writeRecords(t, dir, rec)
		text, refused := r.handlers["deploy_apply"](t.Context(), map[string]any{"plan_id": plan.PlanID, "confirmed": true})
		if !refused || !strings.Contains(text, "did not create") {
			t.Fatalf("unrelated receipt permitted adoption: %s", text)
		}
		f, err := state.Read(state.DefaultPath(dir))
		if err != nil || len(f.Deployments) != 1 || f.Deployments[0].ProjectID != project || f.Deployments[0].Status != rec.Status {
			t.Fatal("unrelated receipt changed")
		}
	}
}

func TestPlanKeepsStoredAddressIdentity(t *testing.T) {
	r, dir := faultToolsRegistry(t, &faultCloud{})
	base := r.newEngine
	const project = "00000000-0000-4000-8000-0000000000ab"
	r.newEngine = func(o map[string]any) (*engine.Engine, error) {
		eng, err := base(o)
		eng.Config.ProjectID = project
		return eng, err
	}
	r.SetProjectBound()
	plan := withOwnerSSHKey(faultPlan())
	plan.ProjectID = project
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}
	mark := state.LostFloatingIP{RequestedAt: time.Now().UTC(), ProjectID: strings.ToUpper(project), VMName: plan.VM.Name, Name: plan.VM.Name + "-fip", Attempt: "fixture-receipt"}
	if _, err := r.loadCallPlan("deploy_apply", plan.PlanID, " "+strings.ToUpper(project)+" "); err != nil {
		t.Fatal(err)
	}
	if _, err := r.loadCallPlan("deploy_apply", plan.PlanID, faultProject); err == nil {
		t.Fatal("loaded plan from an unrelated project")
	}
	foreign, legacy := mark, mark
	foreign.ProjectID, legacy.ProjectID = "unavailable", ""
	path := state.DefaultPath(dir)
	if err := state.Write(path, &state.File{LostFloatingIPs: []state.LostFloatingIP{foreign, legacy, mark}}); err != nil {
		t.Fatal(err)
	}
	text, _ := r.handlers["deploy_apply"](t.Context(), map[string]any{"plan_id": plan.PlanID})
	if !strings.Contains(text, "interrupted") || !strings.Contains(text, mark.Name) {
		t.Fatalf("missing address question: %s", text)
	}
	sf, err := state.Read(path)
	if err != nil || len(sf.LostFloatingIPs) != 3 {
		t.Fatal("missing receipts after question")
	}
	mark.Answered = true
	if !reflect.DeepEqual(sf.LostFloatingIPs, []state.LostFloatingIP{foreign, legacy, mark}) {
		t.Fatalf("question changed another receipt: %+v", sf.LostFloatingIPs)
	}
	ctx := withCallProject(t.Context(), project)
	eng, err := r.localEngine(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	populatePlanState(planDeploymentView(ctx, eng), plan)
	if plan.FloatingIPName == mark.Name || len(plan.LostFIPs) != 1 || plan.LostFIPs[0].ProjectID != project || !reflect.DeepEqual(plan.LostFIPs[0].Stored(), mark) {
		t.Fatalf("incorrect address reservation inputs: %+v %s", plan.LostFIPs, plan.FloatingIPName)
	}
	result := &deployplan.ApplyResult{VMID: "vm-fixture", FloatingIPID: "address-fixture", FIPReceipt: state.LostFloatingIP{Name: mark.Name, Attempt: mark.Attempt, ID: "address-fixture"}}
	if err := recordDeploymentFor(r.sameRecordProject(project), dir, nil, plan, result, "running"); err != nil {
		t.Fatal(err)
	}
	sf, err = state.Read(path)
	if err != nil || !reflect.DeepEqual(sf.LostFloatingIPs, []state.LostFloatingIP{foreign, legacy}) {
		t.Fatalf("recovery receipts: %+v %v", sf, err)
	}
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// ForeignVMNamed is the VM of project projectID named name that own does
// not take — one this folder's evo did not make (D73): nil when the name
// is free. A list that cannot be read is an error, the name cannot be
// told free; a key that cannot read the project tells nothing (nil, nil):
// the call itself is refused for the key.
func ForeignVMNamed(ctx context.Context, cloud provision.CloudAPI, projectID, name string, own func(id string) bool) (*provision.VM, error) {
	if name == "" || cloud == nil {
		return nil, nil
	}
	vms, err := cloud.ListVMsInProject(ctx, projectID)
	switch reason := clerrors.Reason(err); {
	case err == nil:
	case reason == clerrors.CodeAuthFailed || reason == clerrors.CodeAuthExpired || reason == clerrors.CodeAuthRequired:
		return nil, nil
	default:
		return nil, fmt.Errorf(i18n.T("check the VM name is free: %w", "проверка, что имя ВМ свободно: %w"), err)
	}
	for _, vm := range vms {
		if vm != nil && vm.MatchesProject(projectID) && vm.Name == name && !own(vm.ID) {
			return vm, nil
		}
	}
	return nil, nil
}

// RecordedIn is the own of ForeignVMNamed for the VMs the state sf of a
// folder records.
func RecordedIn(sf *state.File) func(id string) bool {
	var ids []string
	if sf != nil {
		for _, d := range sf.ActiveDeployments() {
			ids = append(ids, d.VMID)
		}
	}
	return func(id string) bool { return slices.Contains(ids, id) }
}

// deployNameHint is the way out of a VM name of deploy that another VM
// has: deploy's VM is evo-<project_name>, so another project_name; a
// delete is the person's own decision (#829, FB170-2).
func deployNameHint() string {
	return i18n.T("deploy names its VM evo-<project_name>: set another project_name in .evo.yaml, or deploy from a directory with another name. Whether to delete that VM, ask the person: it may be someone else's.",
		"deploy называет ВМ evo-<project_name>: задайте другой project_name в .evo.yaml или разверните из каталога с другим именем. Удалять ли ту ВМ, спросите человека: она может быть чужой.")
}

// foreignDeployVM is deploy's refusal, before the question, of the VM name
// another VM has (FB170-2; D73, as provision and deploy_plan): USAGE with
// its id (existing_id); nothing is created.
func foreignDeployVM(vm *provision.VM) error {
	return &clerrors.CLIError{Code: clerrors.CodeUsage,
		Message: i18n.Tf("a VM named %q already exists (%s), and this folder's evo did not create it (its state does not record it); nothing was created",
			"ВМ с именем %q уже есть (%s), и её создал не evo этой папки (в её state её нет); ничего не создано",
			vm.Name, provision.VMIDStatus(vm.ID, vm.Status)),
		Hint:    deployNameHint(),
		Details: map[string]any{"existing_id": vm.ID}}
}

// deployNameFree refuses the name of deploy's new VM when another VM of
// the project has it (foreignDeployVM).
func (e *Engine) deployNameFree(ctx context.Context, projectID, name string, sf *state.File) error {
	vm, err := ForeignVMNamed(ctx, e.Cloud, projectID, name, RecordedIn(sf))
	if err != nil {
		return err
	}
	if vm != nil {
		return foreignDeployVM(vm)
	}
	return nil
}

func (e *Engine) savedContinuationPlans(projectID string) ([]*deployplan.Plan, error) {
	if e == nil || e.StateDir == "" || projectID == "" {
		return nil, nil
	}
	wantProject := projectscope.Canonical(projectID)
	admits := func(p string) bool {
		return p != "" && projectscope.Canonical(p) == wantProject
	}
	return deployplan.ListContinuationPlans(e.StateDir, admits)
}

func (e *Engine) savedPlansReadError(err error) error {
	if e != nil && e.DeploymentView != nil {
		// Under --allow-project, never disclose unverified plan filenames,
		// local paths, raw file contents, or foreign project identifiers.
		return clerrors.New(clerrors.CodeStateCorrupted,
			i18n.T("saved deployment plans are unavailable or unreadable; no new VM was created",
				"сохранённые планы развёртывания недоступны или нечитаемы; новая ВМ не создана"),
			i18n.T("Ask the server operator to check and restore local deployment state and saved plans before retrying deploy.",
				"Попросите оператора сервера проверить и восстановить локальное состояние и сохранённые планы перед повтором deploy."))
	}
	var pfe *deployplan.PlanFileError
	if errors.As(err, &pfe) {
		if pfe.Corrupt {
			return clerrors.Wrap(clerrors.CodeStateCorrupted,
				i18n.Tf("cannot verify saved deployment plan %q in .evo/plans (file is corrupt or incomplete); no new VM was created",
					"не удалось проверить сохранённый план развёртывания %q в .evo/plans (файл повреждён или неполон); новая ВМ не создана",
					pfe.PlanID),
				i18n.T("Inspect or restore .evo/plans and check existing VMs in the cloud before retrying deploy; do not create a duplicate VM.",
					"Проверьте или восстановите каталог .evo/plans и проверьте существующие ВМ в облаке перед повтором deploy; не создавайте дубликат ВМ."),
				err)
		}
		return clerrors.Wrap(clerrors.CodeStateCorrupted,
			i18n.Tf("cannot read saved deployment plan %q in .evo/plans; no new VM was created",
				"не удалось прочитать сохранённый план развёртывания %q в .evo/plans; новая ВМ не создана",
				pfe.PlanID),
			i18n.T("Restore read permissions on .evo/plans and check existing VMs in the cloud before retrying deploy; do not create a duplicate VM.",
				"Восстановите права чтения для .evo/plans и проверьте существующие ВМ в облаке перед повтором deploy; не создавайте дубликат ВМ."),
			err)
	}
	return clerrors.Wrap(clerrors.CodeStateCorrupted,
		i18n.T("cannot check saved deployment plans in this folder; no new VM was created",
			"не удалось проверить сохранённые планы развёртывания в этой папке; новая ВМ не создана"),
		i18n.T("Check and restore .evo/plans permissions and contents before retrying deploy.",
			"Проверьте и восстановите права и содержимое каталога .evo/plans перед повтором deploy."),
		err)
}

// checkSavedPlanVMs inspects unfinished saved deploy plans in this folder that
// belong to projectID and record a continuation VM UUID. Before ordinary deploy
// plans or creates a new VM, it checks each recorded VM directly via
// GetVMDetail so an empty or stale VM list (after state.json is removed) cannot
// cause a duplicate billable VM or floating IP to be created.
func (e *Engine) checkSavedPlanVMs(ctx context.Context, projectID string) error {
	if e == nil || e.Cloud == nil || e.StateDir == "" || projectID == "" {
		return nil
	}
	plans, err := e.savedContinuationPlans(projectID)
	if err != nil {
		return e.savedPlansReadError(err)
	}
	if len(plans) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(plans))
	now := clock.Now()
	for _, p := range plans {
		if p == nil || p.ExpiresAt.IsZero() || now.After(p.ExpiresAt) {
			continue
		}
		vmID, _, ok := p.ConfirmedCreatedVM()
		if !ok || !isUUID(vmID) || seen[vmID] {
			continue
		}
		seen[vmID] = true
		detail, derr := e.Cloud.GetVMDetail(ctx, vmID)
		if derr != nil {
			reason := clerrors.Reason(derr)
			if reason == clerrors.CodeVMNotFound || reason == clerrors.CodeNotFound {
				continue
			}
			code := reason
			if code == "" || code == clerrors.ReasonGeneral {
				code = clerrors.CodeAPIError
			}
			var hint string
			if e.mcp {
				hint = i18n.Tf(
					"Check VM %[1]s with vm_get or continue plan %[2]q with deploy_apply (plan_id %[2]q, vm_id %[1]s); do not create a duplicate VM.",
					"Проверьте ВМ %[1]s через vm_get или продолжите план %[2]q через deploy_apply (plan_id %[2]q, vm_id %[1]s); не создавайте дубликат ВМ.",
					quoteCloud(vmID), p.PlanID,
				)
			} else {
				hint = i18n.Tf(
					"Check VM %[1]s with evo vm get %[1]s or continue plan %[2]q with evo deploy apply %[2]q --vm-id %[1]s; do not create a duplicate VM.",
					"Проверьте ВМ %[1]s командой evo vm get %[1]s или продолжите план %[2]q командой evo deploy apply %[2]q --vm-id %[1]s; не создавайте дубликат ВМ.",
					quoteCloud(vmID), p.PlanID,
				)
			}
			ce := clerrors.Wrap(code,
				i18n.Tf("cannot verify whether VM %s from unfinished plan %q still exists; no new VM was created",
					"не удалось проверить, существует ли ещё ВМ %s из незавершённого плана %q; новая ВМ не создана",
					quoteCloud(vmID), p.PlanID),
				hint, derr)
			ce.Details = map[string]any{"vm_id": vmID}
			return ce
		}
		if detail == nil || (detail.ID != "" && detail.ID != vmID) {
			ce := clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("cloud returned an inconsistent card while checking VM %s from unfinished plan %q; no new VM was created",
					"облако вернуло несогласованную карточку при проверке ВМ %s из незавершённого плана %q; новая ВМ не создана",
					quoteCloud(vmID), p.PlanID),
				i18n.T("Check the VM in the cloud before retrying deploy; do not create a duplicate VM.",
					"Проверьте ВМ в облаке перед повтором deploy; не создавайте дубликат ВМ."))
			ce.Details = map[string]any{"vm_id": vmID}
			return ce
		}
		var hint string
		if e.mcp {
			hint = i18n.Tf(
				"Finish that VM with deploy_apply (plan_id %[1]q, vm_id %[2]s) or inspect it with vm_get (vm_id %[2]s). Whether to delete it instead (destroy vm_id %[2]s) — ask the person.",
				"Завершите эту ВМ через deploy_apply (plan_id %[1]q, vm_id %[2]s) или проверьте её через vm_get (vm_id %[2]s). Удалять ли её (destroy vm_id %[2]s) — спросите человека.",
				p.PlanID, quoteCloud(vmID),
			)
		} else {
			hint = i18n.Tf(
				"Finish that VM with evo deploy apply %[1]q --vm-id %[2]s or inspect it with evo vm get %[2]s. Whether to delete it instead (evo vm delete %[2]s) — ask the person.",
				"Завершите эту ВМ командой evo deploy apply %[1]q --vm-id %[2]s или проверьте её командой evo vm get %[2]s. Удалять ли её (evo vm delete %[2]s) — спросите человека.",
				p.PlanID, quoteCloud(vmID),
			)
		}
		return &clerrors.CLIError{
			Code: clerrors.CodeUsage,
			Message: i18n.Tf(
				"an unfinished deployment plan %q in this folder already created VM %s (%s); no new VM was created",
				"в этой папке уже есть незавершённый план развёртывания %q с ВМ %s (%s); новая ВМ не создана",
				p.PlanID, quoteCloud(vmID), provision.VMIDStatus(vmID, detail.State),
			),
			Hint:    hint,
			Details: map[string]any{"vm_id": vmID, "existing_id": vmID},
		}
	}
	return nil
}

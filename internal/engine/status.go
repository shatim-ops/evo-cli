// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"context"
	stderrors "errors"
	"fmt"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// StatusOptions holds parameters for the status command.
type StatusOptions struct {
	NoRefresh bool // read the local state only, no request to the cloud
}

// CloudCheck is what one GET /vms/{id} said about a deployment's VM. status
// shows it next to the local record, which alone kept a VM deleted in the
// console "running" (ревью r5 U12). It never changes the state file.
type CloudCheck struct {
	// Checked: the cloud answered — with the VM (State) or 404 (NotFound).
	Checked bool `json:"cloud_checked"`
	// State is the VM's live state ("running", "stopped", ...).
	State string `json:"cloud_state,omitempty"`
	// NotFound: Cloud.ru answered 404 — the VM was deleted outside evo;
	// 'evo destroy' cleans up the record.
	NotFound bool `json:"not_found_in_cloud,omitempty"`
	// Error says why the cloud was not checked (no key, network, 5xx),
	// as a phrase without the error code; empty when Checked or when the
	// check was skipped.
	Error string `json:"cloud_error,omitempty"`
	// Reason is the error code of Error (API_UNREACHABLE, AUTH_REQUIRED,
	// …), as reason of a tool error (ревью r5 M5).
	Reason string `json:"cloud_reason,omitempty"`
}

// DeploymentStatus is the status answer: the local record plus what the
// cloud said about its VM.
type DeploymentStatus struct {
	state.DeploymentRecord
	AccessFile string `json:"access_file,omitempty"`
	CloudCheck
	// The VMs of the other active records of the directory, when there are
	// several (provision next to a deploy): status shows deploy's
	// (PrimaryDeployment).
	OtherActiveVMs []string `json:"other_active_vm_ids,omitempty"`
}

// OtherActiveVMs is the VM IDs of the active records but the one status
// shows (PrimaryDeployment).
func OtherActiveVMs(sf *state.File) []string {
	shown := sf.PrimaryDeployment()
	var ids []string
	for _, rec := range sf.ActiveDeployments() {
		if rec.ID != shown.ID {
			ids = append(ids, rec.VMID)
		}
	}
	return ids
}

// CheckCloud asks Cloud.ru for the record's VM: one GET /vms/{id}, at most
// Timings.StatusRefreshTimeout including authentication. A failure is reported in
// the result, never returned: the local state is still worth showing.
// Read-only — the state file is not touched.
func (e *Engine) CheckCloud(ctx context.Context, rec *state.DeploymentRecord) CloudCheck {
	c, _, _ := e.checkCloud(ctx, rec)
	return c
}

// checkCloud also returns the verified card for its name. A card that
// fails identity verification is fatal even though refresh is optional.
func (e *Engine) checkCloud(ctx context.Context, rec *state.DeploymentRecord) (CloudCheck, *provision.VM, error) {
	notChecked := func(err error) (CloudCheck, *provision.VM, error) {
		c := CloudCheck{Error: err.Error(), Reason: clerrors.CodeAPIError}
		var ce *clerrors.CLIError
		if stderrors.As(err, &ce) {
			if ce.Message != "" {
				c.Error = ce.Message
			}
			if clerrors.IsCode(ce.Code) {
				c.Reason = ce.Code
			}
		}
		if provision.IsVMIDMismatch(err) {
			return c, nil, err
		}
		return c, nil, nil
	}
	if rec.VMID == "" {
		return notChecked(fmt.Errorf("%s", i18n.T("no VM ID in state", "в state нет ID ВМ")))
	}
	if e.Auth == nil || e.Cloud == nil {
		return notChecked(fmt.Errorf("%s", i18n.T("no Cloud.ru client", "нет клиента Cloud.ru")))
	}
	// GET /vms/{id} carries no project: for a record of another project a
	// 404 would read as "deleted outside evo" while the VM lives there
	// (ревью Fable на #81) — and destroy by vm_id would then drop the
	// record and release the floating IP of a live VM.
	if rec.ProjectID != "" && e.Config.ProjectID != "" && rec.ProjectID != e.Config.ProjectID {
		return notChecked(clerrors.New(clerrors.CodeConfigInvalid,
			i18n.T("the record is from another project than the active one", "запись из другого проекта, чем активный"), ""))
	}
	timeout := e.timings().StatusRefreshTimeout
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	timedOut := func(err error) error {
		if !provision.IsVMIDMismatch(err) && stderrors.Is(cctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return fmt.Errorf(i18n.T("no answer within %s", "нет ответа за %s"), timeout)
		}
		return err
	}

	tok, err := e.Auth.Token(cctx)
	if err != nil {
		return notChecked(timedOut(err))
	}
	e.Cloud.SetToken(tok.Value)
	vm, err := e.CheckedVM(cctx, rec.VMID)
	if err != nil {
		var ce *clerrors.CLIError
		if stderrors.As(err, &ce) && ce.Code == clerrors.CodeVMNotFound {
			// Under another key than the record's a 404 is «not checked»,
			// not «deleted outside evo» (L3, «Риск» 43).
			if nv := e.NotVisibleToThisKey(*rec); nv != nil {
				return notChecked(nv)
			}
			return CloudCheck{Checked: true, NotFound: true}, nil, nil
		}
		return notChecked(timedOut(err))
	}
	if vm == nil {
		return notChecked(fmt.Errorf("%s", i18n.T("empty answer", "пустой ответ")))
	}
	return CloudCheck{Checked: true, State: vm.Status}, vm, nil
}

// Status displays the current deployment status: the local record and,
// unless opts.NoRefresh, the VM's live state from one bounded GET.
func (e *Engine) Status(ctx context.Context, opts StatusOptions) error {
	stateFile, err := e.ReadDeploymentView()
	if err != nil {
		return err
	}

	active := stateFile.PrimaryDeployment()
	if active == nil {
		if e.Printer.IsJSON() {
			// The answer of the MCP status tool, which prints it: --json
			// must print JSON.
			return e.Printer.JSON(map[string]any{"status": "none", "message": noActiveDeployment()})
		}
		ShowNoDeployment(e.Printer)
		return nil
	}

	var check CloudCheck
	shown := *active
	if !opts.NoRefresh {
		var vm *provision.VM
		check, vm, err = e.checkCloud(ctx, active)
		if err != nil {
			failure := clerrors.Wrap(clerrors.CodeAPIError, check.Error,
				i18n.T("Use evo status --no-refresh to see the local record.", "Посмотреть локальную запись можно через evo status --no-refresh."), err)
			failure.Details = map[string]any{
				"vm_id": active.VMID, "local_status": active.Status,
				"cloud_checked": false, "cloud_reason": check.Reason, "cloud_error": check.Error,
			}
			return failure
		}
		// Names for the UUIDs of the record: the VM's from the GET just
		// made, the zone's and flavor's from their lists — only when the
		// cloud answered, so a status without network is not slowed twice.
		if check.Checked {
			shown = e.withNames(ctx, shown, vm, false)
		}
	}

	if e.DeploymentView != nil {
		shown.ComposePath = ""
	}
	st := DeploymentStatus{DeploymentRecord: shown, AccessFile: config.VMAccessPath(active.VMAccessID(e.Config.ProjectID, e.Maker())), CloudCheck: check, OtherActiveVMs: OtherActiveVMs(stateFile)}
	if e.Printer.IsJSON() {
		return e.Printer.JSON(st)
	}
	ShowStatus(e.Printer, st, !opts.NoRefresh)
	return nil
}

func noActiveDeployment() string {
	return i18n.T("No active deployment.", "Активного развёртывания нет.")
}

// ShowNoDeployment is status of a directory without a deployment, as a
// person reads it.
func ShowNoDeployment(p *output.Printer) {
	p.Success(noActiveDeployment())
	p.Hint(i18n.T("Run 'evo deploy' to create one.", "Создать: 'evo deploy'."))
}

// ShowStatus is the status answer as a person reads it: a table of the
// record, with the VM's state in the cloud when it was asked for
// (refreshed). 'evo status' shows the answer of the status tool so.
func ShowStatus(p *output.Printer, st DeploymentStatus, refreshed bool) {
	shown, others, check := st.DeploymentRecord, st.OtherActiveVMs, st.CloudCheck
	active := &shown
	headers := []string{i18n.T("Property", "Параметр"), i18n.T("Value", "Значение")}
	rows := [][]string{{"ID", shown.ID}}
	if shown.ProjectID != "" {
		rows = append(rows, []string{i18n.T("Project", "Проект"), shown.ProjectID})
	}
	if shown.VMName != "" {
		rows = append(rows, []string{i18n.T("VM name", "Имя ВМ"), shown.VMName})
	}
	rows = append(rows,
		[]string{i18n.T("VM ID", "ID ВМ"), shown.VMID},
		[]string{i18n.T("VM IP", "IP ВМ"), shown.VMIP},
	)
	if shown.SSHUser != "" {
		rows = append(rows, []string{i18n.T("SSH user", "Пользователь SSH"), shown.SSHUser})
	}
	if st.AccessFile != "" {
		rows = append(rows, []string{i18n.T("Owner’s password file (evo configuration directory)", "Файл с паролем для владельца (в каталоге настроек evo)"), st.AccessFile})
	}
	if shown.FloatingIPID != "" {
		// VMIP can describe a replacement address while FloatingIPID still
		// names the original resource awaiting cleanup.
		rows = append(rows, []string{
			i18n.T("Recorded floating IP", "Плавающий IP по квитанции"),
			i18n.Tf("ID %q (address not verified)", "ID %q (адрес не проверен)", shown.FloatingIPID),
		})
	}
	rows = append(rows,
		[]string{"Flavor", recordFlavorText(&shown)},
		[]string{i18n.T("Region", "Зона"), recordZoneText(&shown)},
		[]string{i18n.T("Status", "Состояние"), shown.Status},
	)
	if refreshed {
		rows = append(rows, []string{i18n.T("In the cloud", "В облаке"), cloudCell(check)})
	}
	rows = append(rows,
		[]string{i18n.T("Compose Hash", "Хеш compose"), active.ComposeHash},
		[]string{i18n.T("Created", "Создано"), active.CreatedAt.Format("2006-01-02 15:04:05")},
		[]string{i18n.T("Updated", "Обновлено"), active.UpdatedAt.Format("2006-01-02 15:04:05")},
	)

	if len(active.ExposedPorts) > 0 {
		ports := fmt.Sprintf("%v", active.ExposedPorts)
		rows = append(rows, []string{i18n.T("Exposed Ports", "Открытые порты"), ports})
	}

	p.Table(headers, rows)
	if len(others) > 0 {
		p.Warning(i18n.Tf("this directory has other active VMs too: %s; delete each with 'evo vm delete <VM ID>'",
			"в этом каталоге есть и другие активные ВМ: %s; удаляйте каждую через 'evo vm delete <ID ВМ>'",
			strings.Join(others, "; ")))
	}
	if check.NotFound {
		p.Hint(i18n.T("The record is stale: the VM was deleted outside evo. Ask the person whether to run 'evo destroy': it removes the record and releases its floating IP and port rules.",
			"Запись устарела: ВМ удалили вне evo. Спросите человека, выполнить ли 'evo destroy': он уберёт запись и освободит её floating IP и правила портов."))
	}
}

// cloudCell is the "In the cloud" row of status.
func cloudCell(c CloudCheck) string {
	switch {
	case c.NotFound:
		return i18n.T("not found (deleted outside evo) → evo destroy — ask the person", "не найдена (удалена вне evo) → evo destroy — спросите человека")
	case c.Checked && c.State == "":
		return i18n.T("found, state unknown", "есть, состояние неизвестно")
	case c.Checked:
		return c.State
	default:
		return i18n.T("not checked: ", "не проверено: ") + c.Error
	}
}

// List displays all deployments.
func (e *Engine) List(ctx context.Context) error {
	statePath := state.DefaultPath(e.StateDir)
	stateFile, err := state.Read(statePath)
	if err != nil {
		return err
	}

	if len(stateFile.Deployments) == 0 {
		e.Printer.Success(i18n.T("No deployments found.", "Развёртываний нет."))
		return nil
	}

	if e.Printer.IsJSON() {
		return e.Printer.JSON(stateFile.Deployments)
	}

	headers := []string{"ID", i18n.T("VM IP", "IP ВМ"), i18n.T("Status", "Состояние"), "Flavor", i18n.T("Created", "Создано")}
	var rows [][]string
	for _, d := range stateFile.Deployments {
		rows = append(rows, []string{
			d.ID,
			d.VMIP,
			d.Status,
			cmp.Or(d.FlavorName, d.VMFlavor),
			d.CreatedAt.Format("2006-01-02 15:04"),
		})
	}

	e.Printer.Table(headers, rows)
	return nil
}

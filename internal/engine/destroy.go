// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/sgrules"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// DestroyOptions holds parameters for the destroy command.
type DestroyOptions struct {
	// Result identifies the target and incomplete cleanup under the state lock.
	Result *DestroyResult
	Force  bool // skip confirmation prompt (--force / --yes)
	DryRun bool // show what would be deleted and stop
	// Gate, when set, asks for consent to the preview instead of
	// confirm.Ask: the destroy tool sets it for 'evo destroy', which shows
	// the preview with the tool's answer as its details (spec REQ-4).
	Gate func(ctx context.Context, p confirm.Preview) (bool, error)
	// HasPriorRetainedFIP, when set, reports whether an earlier incomplete
	// delete intent for this VM already observed a retained floating IP.
	HasPriorRetainedFIP func(projectID, vmID, vmName string) bool
	// BeforeDeleteVM, when set, runs after floating IP checks and before
	// VM deletion is sent. Returning an error aborts before DELETE.
	BeforeDeleteVM func(ctx context.Context, retainedFIP bool) error
}

type DestroyResult struct {
	Status                   string
	VMID                     string
	VMName                   string
	ProjectID                string
	VMAlreadyDeleted         bool
	RulesOnly                bool
	FloatingIPID             string
	FloatingIPRetained       bool
	UnconfirmedFloatingIPIDs []string
	CleanupPending           bool
	RuleCleanupPending       bool
	SecurityGroupRules       sgrules.CloseResult
}

// gate asks for consent to p: through opts.Gate, else confirm.Ask.
func (e *Engine) destroyGate(ctx context.Context, opts DestroyOptions, p confirm.Preview) (bool, error) {
	if opts.Gate != nil {
		return opts.Gate(ctx, p)
	}
	return confirm.Ask(ctx, p, e.confirmOptions(opts.Force, opts.DryRun, false))
}

// DestroyPreview is the preview destroy asks consent to, in the directory
// as it is: the VM of the deployment (named after the cloud's lists), its
// floating IP and port rules, or the port rules an earlier destroy left.
// False when destroy would ask nothing: no deployment; an error when it
// refuses before the question — several deployments (as Destroy does,
// with the same answer: a call bound to fail asks nothing, agent run of
// 1.7.0, №3), a VM evo did not make (D73).
// Reads only; the destroy tool answers it without confirmed=true.
func (e *Engine) DestroyPreview(ctx context.Context) (confirm.Preview, bool, error) {
	sf, err := state.Read(state.DefaultPath(e.StateDir))
	if err != nil {
		if bound, _ := ctx.Value(boundDestroyKey{}).(bool); bound {
			return confirm.Preview{}, false, unknownBoundDeployment()
		}
		return confirm.Preview{}, false, err
	}
	pending := sgrules.Pending(sf)
	active := sf.ActiveDeployment()
	if err := e.checkDestroyScope(ctx, sf, active, pending); err != nil {
		return confirm.Preview{}, false, err
	}
	switch {
	case active == nil && len(pending) > 0:
		_, unchecked := e.retryRuleScans(ctx, sf, pending)
		return pendingRulesPreview(sf, pending, unchecked), true, nil
	case active == nil:
		return confirm.Preview{}, false, nil
	}
	// A VM evo did not make is refused before the question (D73).
	vm, vmGone, passed, err := e.checkedRecord(ctx, *active)
	if err != nil {
		return confirm.Preview{}, false, err
	}
	shown := e.withNames(ctx, *active, vm, true)
	labeled, uncheckedErr := e.labeledRules(ctx, sf, active)
	_, pendingErr := e.retryRuleScans(ctx, sf, pending)
	uncheckedErr = stderrors.Join(uncheckedErr, pendingErr)
	retained, priorRetained := e.previewRetainedFloatingIP(ctx, sf, active, vm, vmGone, shown.VMName, nil)
	return destroyPreviewWithRetained(&shown, sf, pending, labeled, uncheckedErr, e.openLeftOf(ctx, sf, active, pending, labeled), e.projectOf(active), e.projectFrom(active), madeAt(vm), passed, retained, priorRetained), true, nil
}

// Destroy tears down the active deployment.
func (e *Engine) Destroy(ctx context.Context, opts DestroyOptions) error {
	statePath := state.DefaultPath(e.StateDir)
	if !opts.DryRun {
		unlock, err := state.Lock(statePath)
		if err != nil {
			return err
		}
		defer unlock()
	}
	stateFile, err := state.Read(statePath)
	if err != nil {
		if bound, _ := ctx.Value(boundDestroyKey{}).(bool); bound {
			return unknownBoundDeployment()
		}
		return err
	}

	active := stateFile.ActiveDeployment()
	// Deployments destroyed earlier whose port rules could not be deleted
	// then: this run tries again.
	pending := sgrules.Pending(stateFile)
	if err := e.checkDestroyScope(ctx, stateFile, active, pending); err != nil {
		return err
	}
	if active == nil {
		if len(pending) > 0 {
			return e.finishPendingRules(ctx, opts, statePath, stateFile, pending)
		}
		if e.Printer.IsJSON() {
			return e.Printer.JSON(noDeploymentAnswer())
		}
		e.Printer.Success(noDeploymentToDestroy())
		return nil
	}

	// A VM evo did not make is refused before the question (D73).
	vm, vmGone, passed, err := e.checkedRecord(ctx, *active)
	if err != nil {
		return err
	}

	e.Printer.Step(1, 3, i18n.T("Reading deployment info...", "Чтение сведений о развёртывании..."))
	// The names, not only the UUIDs: with several VMs the person approving
	// must see which one goes (first real run, v1.0.1).
	shown := e.withNames(ctx, *active, vm, true)
	e.Printer.StepDone(destroyTarget(&shown))

	// Without a terminal nobody can answer: confirm.Ask fails with exit code 3
	// instead of reading EOF as a refusal and exiting 0.
	labeled, activeScanErr := e.labeledRules(ctx, stateFile, active)
	completedScans, pendingErr := e.retryRuleScans(ctx, stateFile, pending)
	uncheckedErr := stderrors.Join(activeScanErr, pendingErr)
	previewRetained, previewPriorRetained := e.previewRetainedFloatingIP(ctx, stateFile, active, vm, vmGone, shown.VMName, opts.HasPriorRetainedFIP)
	proceed, err := e.destroyGate(ctx, opts, destroyPreviewWithRetained(&shown, stateFile, pending, labeled, uncheckedErr, e.openLeftOf(ctx, stateFile, active, pending, labeled), e.projectOf(active), e.projectFrom(active), madeAt(vm), passed, previewRetained, previewPriorRetained))
	if err != nil {
		return err
	}
	if !proceed {
		return nil // --dry-run
	}

	if opts.Result != nil {
		opts.Result.VMID = active.VMID
		opts.Result.ProjectID = e.projectOf(active)
		if vm != nil && vm.Name != "" {
			opts.Result.VMName = vm.Name
		} else {
			opts.Result.VMName = active.VMName
		}
		opts.Result.FloatingIPID = active.FloatingIPID
		opts.Result.CleanupPending = true
	}

	// The membership proof for a legacy target must survive the VM DELETE.
	// Do not alter ProjectID: it is part of the original address receipt ID.
	if active.ProjectID == "" && active.VMID != "" {
		active.CleanupProjectID = e.projectOf(active)
	}
	// Auth.
	e.Printer.Step(2, 3, i18n.T("Authenticating...", "Аутентификация..."))
	tok, err := e.Auth.Token(ctx)
	if err != nil {
		return err
	}
	if ts, ok := e.Cloud.(interface{ SetToken(string) }); ok {
		ts.SetToken(tok.Value)
	}
	e.Printer.StepDone(i18n.T("Authenticated", "Аутентификация пройдена"))

	// Delete VM, then its floating IP and the port rules deploy created.
	e.Printer.Step(3, 3, i18n.T("Deleting VM, floating IP and port rules...", "Удаление ВМ, floating IP и правил портов..."))
	// Older receipts may lack the address ID. Capture a proven binding while
	// the VM still exists, and persist it before deletion detaches the IP.
	// Also check for any retained floating IP (such as a user-owned address
	// attached via an interface) without granting authority to delete it.
	var fipErr error
	var retainedCheck RetainedFloatingIPCheck
	lost := floatingip.Of(stateFile, e.projectOf(active), active.VMName, active.VMID)
	priorRetained := opts.HasPriorRetainedFIP != nil && active.VMID != "" &&
		opts.HasPriorRetainedFIP(e.projectOf(active), active.VMID, firstNonEmpty(active.VMName, shown.VMName))
	if active.FloatingIPID == "" && (active.VMID != "" || active.VMIP != "" || active.LegacyFloatingIPPending) {
		fips, listErr := e.Cloud.ListFloatingIPs(ctx, e.projectOf(active))
		fipErr = e.RecordLegacyFloatingIPFromList(active, vm, fips, listErr, lost...)
		if !vmGone && active.FloatingIPID == "" && fipErr == nil && active.VMID != "" {
			retainedCheck = FindRetainedFloatingIP(ctx, e.Cloud, e.projectOf(active), localTargetVM(active, vm, shown.VMName), func() ([]*provision.FloatingIP, error) {
				return fips, listErr
			}, func(name string) bool {
				return e.ReconciledUnboundFloatingIP(active, lost, name)
			})
		}
	}
	retainedFIP := retainedCheck.Retained || (active.FloatingIPID == "" && fipErr != nil) ||
		(priorRetained && active.FloatingIPID == "" && len(lost) == 0)
	if opts.Result != nil {
		opts.Result.FloatingIPID = active.FloatingIPID
		opts.Result.FloatingIPRetained = retainedFIP
	}
	// Persist the labelled IDs with the target while the approval is current.
	// A retry can reconcile them even if discovery omits a deleting rule.
	sgrules.TrackLabeled(stateFile, active, labeled)
	if activeScanErr != nil {
		active.NoteRuleScan(e.projectOf(active), e.Maker())
	}
	prevStatus := active.Status
	active.Status = "destroying"
	active.UpdatedAt = time.Now()
	stateFile.UpsertDeployment(*active)
	if err := state.Write(statePath, stateFile); err != nil {
		return err
	}
	if active.VMID != "" && opts.BeforeDeleteVM != nil {
		if err := opts.BeforeDeleteVM(ctx, retainedFIP); err != nil {
			active.Status = prevStatus
			stateFile.UpsertDeployment(*active)
			_ = state.Write(statePath, stateFile)
			return err
		}
	}

	if active.VMID == "" {
		// No ID to delete by: DELETE /vms/ with an empty ID is not a VM.
		e.Printer.Warning(i18n.T("No VM ID in state; nothing to delete in the cloud", "В state нет ID ВМ; удалять в облаке нечего"))
	} else if err = e.deleteVMWhenDeletable(ctx, active.VMID, e.projectOf(active)); err != nil {
		// If VM is already gone (VM_NOT_FOUND), that's fine — unless the
		// record is of another project than the active one: DELETE
		// /vms/{id} carries no project, so a key that does not see that
		// project gets a 404 for a VM that lives on, and "already deleted"
		// would drop the record of a billed VM (ревью Fable, A2; status and
		// the MCP destroy refuse the same way).
		var cliErr *clerrors.CLIError
		otherProject := active.ProjectID != "" && e.Config.ProjectID != "" && active.ProjectID != e.Config.ProjectID
		if stderrors.As(err, &cliErr) && cliErr.Code == clerrors.CodeVMNotFound && otherProject {
			active.Status = prevStatus
			stateFile.UpsertDeployment(*active)
			_ = state.Write(statePath, stateFile)
			return clerrors.Wrap(clerrors.CodeConfigInvalid,
				i18n.Tf("VM %s is recorded for project %s, not the active one (%s), and the active key does not see it; nothing was deleted and its record is kept",
					"ВМ %s записана для проекта %s, а активный — %s, и ключ активного проекта её не видит; ничего не удалено, запись сохранена",
					strconv.Quote(active.VMID), active.ProjectID, e.Config.ProjectID),
				i18n.Tf("Switch to the record's project ('evo project use %s' or CLOUDRU_PROJECT_ID) and run 'evo destroy' again.",
					"Переключитесь на проект записи ('evo project use %s' или CLOUDRU_PROJECT_ID) и повторите 'evo destroy'.",
					active.ProjectID), err)
		} else if stderrors.As(err, &cliErr) && cliErr.Code == clerrors.CodeVMNotFound {
			if opts.Result != nil {
				opts.Result.VMAlreadyDeleted = true
			}
			e.Printer.StepDone(i18n.T("VM already deleted", "ВМ уже удалена"))
		} else {
			// The VM is still there: the record keeps saying what it was.
			active.Status = prevStatus
			stateFile.UpsertDeployment(*active)
			_ = state.Write(statePath, stateFile)
			if st := provision.HTTPStatus(err); st == http.StatusConflict || st == http.StatusUnprocessableEntity {
				return e.RefusedVMDelete(ctx, active, err, i18n.T(" The deployment record is kept.", " Запись развёртывания сохранена."),
					i18n.Tf("Check VM %q with 'evo vm get' and re-run 'evo destroy' once deletion is possible.", "Проверьте ВМ %q командой 'evo vm get' и повторите 'evo destroy', когда удаление будет возможно.", active.VMID), "evo vpc fip-release")
			}
			return err
		}
	} else {
		// Poll until gone.
		t := e.timings()
		deadline := time.After(t.DestroyPollTimeout)
		pollTick, stopPoll := newPollTicker(t.DestroyPollInterval)
		defer stopPoll()
		confirmed := false
		// The poll owns the retry interval. A refused token can still be renewed.
		pollCtx := httpretry.Once(ctx)
	pollLoop:
		for {
			select {
			case <-deadline:
				e.Printer.Warning(i18n.T("Timeout waiting for VM deletion confirmation", "Не дождались подтверждения удаления ВМ"))
				break pollLoop
			case <-pollTick:
				_, getErr := e.Cloud.GetVM(pollCtx, active.VMID)
				if clerrors.Reason(getErr) == clerrors.CodeVMNotFound {
					confirmed = true
					break pollLoop
				}
				if terminalVMConfirmationError(getErr) {
					return clerrors.Wrap(clerrors.CodeAPIError,
						i18n.Tf("Cloud.ru accepted deletion of VM %q, but its state could not be checked: %v",
							"Cloud.ru принял удаление ВМ %q, но проверить её состояние не удалось: %v", active.VMID, getErr),
						i18n.T("The deployment record is kept. Check the VM and repeat destroy to finish cleanup.",
							"Запись о развёртывании сохранена. Проверьте ВМ и повторите destroy для завершения уборки."),
						stderrors.Join(ErrDeletionUnconfirmed, getErr))
				}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if !confirmed {
			// Accepted but not confirmed: the VM may still exist, its FIP
			// stays attached and its app may still serve. The record stays
			// "destroying" with the FIP and the rules; nothing is released
			// and destroy does not answer "destroyed" — a re-run finishes
			// once the VM is gone (release audit, A-005, L-11).
			e.Printer.StepDone(i18n.Tf("VM deletion requested (not confirmed within %s)",
				"Удаление ВМ запрошено (подтверждения за %s не было)", t.DestroyPollTimeout))
			stateFile.UpsertDeployment(*active)
			if err := state.Write(statePath, stateFile); err != nil {
				return err
			}
			return deletionUnconfirmed(active.VMID, t.DestroyPollTimeout)
		}
		e.Printer.StepDone(i18n.T("VM deleted", "ВМ удалена"))
	}

	// The VM is gone but its floating IP is billed until released. On failure
	// the record stays ("destroying"), so re-running destroy retries.
	stateFile.UpsertDeployment(*active)
	if fipErr == nil {
		// The checkpoint on disk already says "destroying". The previous status
		// tells the release whether an earlier attempt may have sent its DELETE.
		receipt := *active
		receipt.Status = prevStatus
		fipErr = e.releaseFloatingIP(ctx, &receipt)
	}

	// Port rules only now that the VM is gone: had its delete failed, the
	// app would still be serving and must keep its ports. A failed rule
	// delete is a warning, not a failed destroy: the record stays (as
	// "destroyed") with the rule marked, and the next destroy retries.
	rules := e.closeRules(ctx, stateFile, append([]string{active.ID}, pending...))
	if opts.Result != nil {
		opts.Result.SecurityGroupRules = rules
	}
	left := portLabels(active.PortsAlreadyOpen)
	if len(left) > 0 {
		e.Printer.StepDone(notOursText(left))
	}
	ipPending := stderrors.Is(fipErr, errFloatingIPReleaseUnconfirmed)
	if fipErr != nil && !ipPending {
		_ = state.Write(statePath, stateFile)
		return fipErr
	}

	// A lost create stays on the deployment until its own address is
	// identified and the final GET confirms its removal.
	lostReleased, lostMissing, extraErr := e.releaseLostAddresses(ctx, stateFile, active)
	remaining := floatingip.Of(stateFile, e.projectOf(active), active.VMName, active.VMID)

	var addressHint string
	switch {
	case ipPending && active.FloatingIPID != "":
		addressHint = i18n.T("The deployment record keeps this address ID. Run 'evo destroy' again in this directory and project to finish cleanup. Use 'evo cleanup receipts' for separate address requests whose creation was never confirmed.",
			"ID этого адреса сохранён в записи развёртывания. Чтобы завершить уборку, повторите 'evo destroy' в том же каталоге и проекте. Отдельные заявки, для которых создание адреса не подтвердилось, показывает 'evo cleanup receipts'.")
	case ipPending || extraErr != nil:
		addressHint = FloatingIPReceiptHint()
	}

	if activeScanErr == nil && !ipPending && extraErr == nil {
		completedScans = append(completedScans, active.ID)
	}
	finishRuleScans(stateFile, completedScans)
	// Clean up state. Retire moves records: active points into the slice.
	recID, vmID, vmIP, fipID := active.ID, active.VMID, active.VMIP, fipRef(active)
	for _, id := range append([]string{active.ID}, pending...) {
		if (ipPending || extraErr != nil) && id == recID {
			// The receipt and VM ID are needed to retry the address.
			continue
		}
		sgrules.Retire(stateFile, id)
	}
	if uncheckedErr != nil {
		e.Printer.Warning(UncheckedRules(uncheckedErr))
	}
	if err := state.Write(statePath, stateFile); err != nil {
		if opts.Result != nil {
			// Even a confirmed release still has a receipt on disk if this save fails.
			opts.Result.UnconfirmedFloatingIPIDs = floatingip.ReceiptIDs(append(remaining, lostReleased...))
		}
		return err
	}

	unconfirmedIDs := floatingip.ReceiptIDs(remaining)
	cleanupPending := ipPending || extraErr != nil || len(rules.Failed) > 0 || uncheckedErr != nil || len(lostMissing) > 0 || retainedFIP
	status := "destroyed"
	if cleanupPending {
		status = "partial"
	}
	if opts.Result != nil {
		opts.Result.Status = status
		opts.Result.CleanupPending = cleanupPending
		opts.Result.FloatingIPRetained = retainedFIP
		opts.Result.UnconfirmedFloatingIPIDs = unconfirmedIDs
		opts.Result.RuleCleanupPending = len(rules.Failed) > 0 || uncheckedErr != nil
	}

	var retainedNotice string
	switch {
	case retainedCheck.Bound != nil:
		retainedNotice = i18n.Tf("floating IP %s was kept (not released automatically; may remain billed)",
			"floating IP %s сохранён (не освобождается автоматически; может оставаться платным)",
			fipLabel(retainedCheck.Bound.IPAddress, retainedCheck.Bound.ID))
	case retainedCheck.Candidate != nil:
		retainedNotice = i18n.Tf("floating IP %s may remain (VM binding unconfirmed; not released automatically)",
			"floating IP %s может остаться (привязка к ВМ не подтверждена; не освобождается автоматически)",
			fipLabel(retainedCheck.Candidate.IPAddress, retainedCheck.Candidate.ID))
	case retainedCheck.Err != nil:
		retainedNotice = i18n.Tf("could not check floating IPs (%s); an address may remain billed",
			"не удалось проверить floating IP (%s); адрес может оставаться платным",
			PreviewText(retainedCheck.Err.Error()))
	case retainedFIP && !ipPending:
		retainedNotice = i18n.T("a floating IP observed on an earlier delete attempt may remain billed",
			"floating IP, обнаруженный на предыдущей попытке удаления, может оставаться платным")
	}

	if e.Printer.IsJSON() {
		out := map[string]any{"status": status, "cleanup_pending": cleanupPending, "vm_id": vmID, "vm_ip": vmIP}
		if shown.VMName != "" {
			out["vm_name"] = shown.VMName
		}
		if ipPending {
			out["floating_ip_unconfirmed"] = fipID
			out["floating_ip_warning"] = fipErr.Error()
		}
		if retainedNotice != "" {
			out["floating_ip"] = retainedNotice
		}
		if len(rules.Failed) > 0 {
			out["hint"] = sgrules.RuleRetryHint()
		}
		if !rules.Empty() {
			out["security_group_rules"] = rules
		}
		if uncheckedErr != nil {
			out["labelled_rules_unchecked"] = clerrors.Reason(uncheckedErr)
		}
		if len(left) > 0 {
			out["ports_left_open"] = left
		}
		if len(lostReleased) > 0 {
			names := make([]string, 0, len(lostReleased))
			for _, mark := range lostReleased {
				names = append(names, mark.Name)
			}
			out["lost_floating_ips_released"] = names
		}
		if addressHint != "" {
			out["cleanup_hint"] = addressHint
		}
		if extraErr != nil {
			out["warning"] = extraErr.Error()
		}
		if len(unconfirmedIDs) > 0 {
			out["lost_floating_ip_ids_unconfirmed"] = unconfirmedIDs
		}
		if len(lostMissing) > 0 {
			out["lost_floating_ips_not_found"] = lostMissing
		}
		return e.printDestroyJSON(out)
	}
	if ipPending {
		e.Printer.Warning(fipErr.Error())
	}
	if retainedNotice != "" {
		e.Printer.Warning(retainedNotice)
	}
	if addressHint != "" {
		e.Printer.Warning(addressHint)
	}
	if cleanupPending {
		e.warnIncompleteCleanup()
		return nil
	}
	e.Printer.Success(i18n.T("Deployment destroyed successfully.", "Развёртывание удалено."))
	return nil
}

func (e *Engine) warnIncompleteCleanup() {
	e.Printer.Warning(i18n.T("Resource cleanup is incomplete.", "Уборка ресурсов не завершена."))
}

// releaseLostAddresses reports released addresses and unresolved create receipts.
func (e *Engine) releaseLostAddresses(ctx context.Context, sf *state.File, rec *state.DeploymentRecord) (released []state.LostFloatingIP, missing []string, releaseErr error) {
	rel, miss, err := floatingip.Release(ctx, e.Cloud, sf, e.projectOf(rec), rec.VMName, rec.VMID, rec.FloatingIPID)
	for _, m := range rel {
		e.Printer.StepDone(i18n.Tf("Floating IP %s, requested with no answer, released", "Floating IP %s, запрошенный без ответа облака, освобождён", m.Name))
	}
	for _, m := range miss {
		missing = append(missing, m.Name)
		e.Printer.Warning(i18n.Tf("floating IP %s, requested %s with no answer, is not listed. The receipt was kept. Check the request and address ID in the cloud before deciding whether to release it",
			"floating IP %s, запрошенный %s без ответа облака, в списке не найден. Квитанция сохранена. Перед решением об освобождении сверьте запрос и ID адреса в облаке", m.Name, m.RequestedAt.Local().Format("02.01.2006 15:04")))
	}
	if err != nil {
		e.Printer.Warning(i18n.Tf("cleanup of the floating IPs requested with no answer is unconfirmed (%v); the next destroy checks the receipts again",
			"уборка floating IP, запрошенных без ответа облака, не подтверждена (%v). Повтор destroy проверит сохранённые квитанции", err))
	}
	return rel, missing, err
}

// ErrDeletionUnconfirmed is the cause of the error destroy returns when
// Cloud.ru accepted the delete but the VM's disappearance was not confirmed:
// the MCP tool answers it as partial.
var ErrDeletionUnconfirmed = stderrors.New("VM deletion not confirmed")

func terminalVMConfirmationError(err error) bool {
	// Compute represents a 429 with a CLI reason instead of a StatusError.
	status := provision.HTTPStatus(err)
	return status >= 400 && status < 500 && !isNotDeletableYet(err) || clerrors.Reason(err) == clerrors.CodeAPIRateLimited
}

// deletionUnconfirmed is that error: API_ERROR (exit 5) — the outcome is
// Cloud.ru's, as for a VM that "cannot be deleted in its current state"
// above; the record is kept and a re-run finishes.
func deletionUnconfirmed(vmID string, waited time.Duration) error {
	return clerrors.Wrap(clerrors.CodeAPIError,
		i18n.Tf("Cloud.ru accepted the deletion of VM %s, but the VM is still there after %s; its floating IP and port rules are kept, and the deployment record stays (destroying)",
			"Cloud.ru принял удаление ВМ %s, но через %s она всё ещё есть; её floating IP и правила портов оставлены, запись о развёртывании сохранена (destroying)", vmID, waited),
		i18n.Tf("While the VM exists, it and its floating IP are billed. Check it with 'evo vm get %s' and re-run 'evo destroy': once the VM is gone it releases the floating IP and closes the ports.",
			"Пока ВМ существует, она и её floating IP оплачиваются. Проверьте её: 'evo vm get %s' — и повторите 'evo destroy': когда ВМ не станет, он освободит floating IP и закроет порты.", vmID),
		ErrDeletionUnconfirmed)
}

// destroyTarget is the first line of destroy: which VM, at what address,
// in which zone.
// severalDeployments refuses destroy without a VM when the directory holds
// more than one active deployment, naming each VM.
func severalDeployments(all []*state.DeploymentRecord) error {
	vms := make([]string, len(all))
	for i, rec := range all {
		vms[i] = vmText(rec)
	}
	return clerrors.New(clerrors.CodeConfigInvalid,
		i18n.Tf("this directory has several active deployments (%d: %s); destroy without a VM would delete only the first",
			"в этом каталоге несколько активных развёртываний (%d: %s); destroy без указания ВМ удалил бы только первое",
			len(all), strings.Join(vms, "; ")),
		i18n.T("Delete each VM by its ID: 'evo vm delete <VM ID>' (MCP: destroy with vm_id). Its record in the state is updated.",
			"Удалите каждую ВМ по её ID: 'evo vm delete <ID ВМ>' (в MCP: destroy с vm_id). Её запись в состоянии обновится."))
}

func destroyTarget(rec *state.DeploymentRecord) string {
	s := i18n.T("VM ", "ВМ ") + vmText(rec)
	if rec.VMIP != "" {
		s += ", " + rec.VMIP
	}
	if z := zoneText(rec.ZoneName, rec.Region); z != "" {
		s += i18n.T(", zone ", ", зона ") + z
	}
	return s
}

// portLabels turns state port keys into labels ("80/tcp" → "80").
func portLabels(keys []string) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = sgrules.Label(k)
	}
	return out
}

// notOursText: destroy leaves the ports deploy found already open.
func notOursText(labels []string) string {
	if len(labels) == 1 {
		return i18n.Tf("port %s was not opened by this deploy — left open", "порт %s открывался не этим deploy — оставлен", labels[0])
	}
	return i18n.Tf("ports %s were not opened by this deploy — left open", "порты %s открывались не этим deploy — оставлены", strings.Join(labels, ","))
}

func noDeploymentToDestroy() string {
	return i18n.T("No active deployment to destroy.", "Активного развёртывания нет, удалять нечего.")
}

// noDeploymentAnswer is the JSON answer of a destroy with nothing to
// destroy, as 'evo destroy --json' has given it since v1.0.
func noDeploymentAnswer() map[string]any {
	return map[string]any{"status": "none", "message": noDeploymentToDestroy()}
}

// NothingToDestroy is the answer of a destroy of this directory with
// nothing to destroy — no active deployment and no port rules an earlier
// destroy left — the one 'evo destroy --json' gives; false when there is
// something to destroy or the state cannot be read (the destroy meets it).
// The MCP destroy answers it with no question, as the CLI does (owner's
// decision 24.10, W5).
func (e *Engine) NothingToDestroy() (map[string]any, bool) {
	sf, err := state.Read(state.DefaultPath(e.StateDir))
	if err != nil || sf.ActiveDeployment() != nil || len(sgrules.Pending(sf)) > 0 {
		return nil, false
	}
	return noDeploymentAnswer(), true
}

// LabeledRules are the rules labelled for the VM vmID that no record of
// sf holds (sgrules.FindLabeled, P6): what a delete of the VM closes beside
// the rules its records hold. zoneID or zoneName, the VM's zone when known,
// limits the reads to that zone's groups. Read within the time of a
// preview's lookups. The error is a list not read: the answer says the
// rules were not checked (UncheckedRules), and the VM's delete goes on.
func (e *Engine) LabeledRules(ctx context.Context, sf *state.File, projectID, vmID, zoneID, zoneName string) ([]sgrules.Planned, error) {
	if e.Cloud == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, PreviewLookupTimeout)
	defer cancel()
	return sgrules.FindLabeled(ctx, e.Cloud, projectID, vmID, zoneID, zoneName, sf)
}

// UncheckedRules says that the rules labelled for the VM were not all
// checked, and why (the class of the error): the same words in the
// preview and the answer of every delete of a VM, CLI and MCP.
func UncheckedRules(err error) string {
	return i18n.Tf("the security group rules labelled for the VM were not all checked (%s); to close them, repeat the same call with the VM's id",
		"правила группы безопасности с меткой ВМ проверены не все (%s); чтобы закрыть их, повторите тот же вызов с id ВМ", clerrors.Reason(err))
}

// openLeftOf is OpenLeft for the VM of rec: its group, less the rules this
// destroy deletes (those of rec and of pending, and the labelled ones).
func (e *Engine) openLeftOf(ctx context.Context, sf *state.File, rec *state.DeploymentRecord, pending []string, labeled []sgrules.Planned) *OpenLeft {
	if rec == nil {
		return nil
	}
	var groups []string
	if rec.SecurityGroupID != "" {
		groups = []string{rec.SecurityGroupID}
	}
	closing := ClosingRules(append(sgrules.Plan(sf, append([]string{rec.ID}, pending...)...), labeled...))
	return e.OpenLeft(ctx, e.projectOf(rec), rec.VMID, groups, closing)
}

// labeledRules is LabeledRules for the VM of rec, in its zone.
func (e *Engine) labeledRules(ctx context.Context, sf *state.File, rec *state.DeploymentRecord) ([]sgrules.Planned, error) {
	if rec == nil {
		return nil, nil
	}
	return e.LabeledRules(ctx, sf, e.projectOf(rec), rec.VMID, rec.Region, rec.ZoneName)
}

// closeRules deletes the port rules the given deployments created and
// reports it; see sgrules.Close.
func (e *Engine) closeRules(ctx context.Context, sf *state.File, ids []string) sgrules.CloseResult {
	var res sgrules.CloseResult
	for _, id := range ids {
		res.Add(sgrules.Close(ctx, e.Cloud, sf, id, e.projectOf(sf.FindDeployment(id)), e.Maker()))
	}
	plain := slices.DeleteFunc(slices.Clone(res.Closed), func(label string) bool { return slices.Contains(res.LabeledClosed, label) })
	if len(plain) > 0 {
		e.Printer.StepDone(i18n.Tf("Closed ports %s in the security group", "Закрыты порты %s в группе безопасности", strings.Join(plain, ",")))
	}
	if len(res.LabeledClosed) > 0 {
		e.Printer.StepDone(i18n.Tf("Closed the security group rules labelled for the VM: ports %s", "Закрыты правила группы безопасности, помеченные для ВМ: порты %s", strings.Join(res.LabeledClosed, ", ")))
	}

	for _, k := range res.Kept {
		e.Printer.StepDone(i18n.T("Kept port ", "Оставлен порт ") + k)
	}
	if len(res.Failed) > 0 {
		e.Printer.Warning(i18n.Tf("Could not delete the security group rules for ports %s"+
			". They stay in state: re-run 'evo destroy' to retry, or delete them in the Cloud.ru console.",
			"Не удалось удалить правила группы безопасности для портов %s"+
				". Они остаются в state: повторите 'evo destroy' или удалите их в консоли Cloud.ru.", strings.Join(res.Failed, "; ")))
	}
	return res
}

// finishPendingRules is destroy with no active deployment, only rules left
// by an earlier destroy.
func (e *Engine) finishPendingRules(ctx context.Context, opts DestroyOptions, statePath string, sf *state.File, pending []string) error {
	completedScans, uncheckedErr := e.retryRuleScans(ctx, sf, pending)
	proceed, err := e.destroyGate(ctx, opts, pendingRulesPreview(sf, pending, uncheckedErr))
	if err != nil {
		return err
	}
	if !proceed {
		return nil // --dry-run
	}
	var vmID string
	if len(pending) == 1 {
		vmID = sf.FindDeployment(pending[0]).VMID
	}
	if opts.Result != nil {
		opts.Result.CleanupPending = true
		opts.Result.RuleCleanupPending = true
		opts.Result.RulesOnly = true
		opts.Result.VMID = vmID
	}
	tok, err := e.Auth.Token(ctx)
	if err != nil {
		return err
	}
	if ts, ok := e.Cloud.(interface{ SetToken(string) }); ok {
		ts.SetToken(tok.Value)
	}
	e.Printer.Step(1, 1, i18n.T("Deleting port rules left by an earlier destroy...", "Удаление правил портов, оставшихся от прошлого destroy..."))
	// Persist every approved ID before issuing a rule DELETE.
	if err := state.Write(statePath, sf); err != nil {
		return err
	}
	rules := e.closeRules(ctx, sf, pending)
	if opts.Result != nil {
		opts.Result.SecurityGroupRules = rules
	}
	finishRuleScans(sf, completedScans)
	for _, id := range pending {
		sgrules.Retire(sf, id)
	}
	if err := state.Write(statePath, sf); err != nil {
		return err
	}
	cleanupPending := len(rules.Failed) > 0 || uncheckedErr != nil
	status := "destroyed"
	if cleanupPending {
		status = "rules_pending"
	}
	if uncheckedErr != nil {
		e.Printer.Warning(UncheckedRules(uncheckedErr))
	}
	if opts.Result != nil {
		opts.Result.Status = status
		opts.Result.CleanupPending = cleanupPending
		opts.Result.RuleCleanupPending = cleanupPending
	}
	if e.Printer.IsJSON() {
		out := map[string]any{"status": status, "cleanup_pending": cleanupPending, "security_group_rules": rules}
		if cleanupPending && vmID != "" {
			out["vm_id"] = vmID
		}
		if uncheckedErr != nil {
			out["labelled_rules_unchecked"] = clerrors.Reason(uncheckedErr)
		}
		if cleanupPending {
			out["hint"] = sgrules.RuleRetryHint()
		}
		return e.printDestroyJSON(out)
	}
	if cleanupPending {
		e.warnIncompleteCleanup()
	} else {
		e.Printer.Success(i18n.T("Security group rules deleted.", "Правила группы безопасности удалены."))
	}
	return nil
}

func (e *Engine) printDestroyJSON(out map[string]any) error {
	var untrusted []string
	for _, field := range []string{
		"floating_ip",
		"floating_ip_unconfirmed",
		"floating_ip_warning",
		"lost_floating_ip_ids_unconfirmed",
		"lost_floating_ips_not_found",
		"lost_floating_ips_released",
		"ports_left_open",
		"security_group_rules",
		"vm_id",
		"vm_ip",
		"vm_name",
		"warning",
	} {
		v, ok := out[field]
		if !ok {
			continue
		}
		if s, isStr := v.(string); isStr && s == "" {
			continue
		}
		untrusted = append(untrusted, field)
	}
	out["_untrusted"] = untrusted
	return e.Printer.JSON(out)
}

// fipReleaseAttempts bounds DeleteFloatingIP retries: right after the VM is
// deleted the platform may still report the FIP as attached.
const fipReleaseAttempts = 5

// RecordLegacyFloatingIP resolves an old receipt before the VM is deleted.
// A matching name or recorded address selects candidates. Only the current
// VM binding proves which ID can be released. An empty list cannot retire
// a receipt for a previously recorded external address or ambiguous candidate.
func (e *Engine) RecordLegacyFloatingIP(ctx context.Context, rec *state.DeploymentRecord, vm *provision.VM, lost ...state.LostFloatingIP) error {
	if rec.FloatingIPID != "" || rec.VMID == "" && rec.VMIP == "" && !rec.LegacyFloatingIPPending {
		return nil
	}
	fips, err := e.Cloud.ListFloatingIPs(ctx, e.projectOf(rec))
	return e.RecordLegacyFloatingIPFromList(rec, vm, fips, err, lost...)
}

// RecordLegacyFloatingIPFromList resolves an old receipt against an already
// fetched ListFloatingIPs result, allowing callers to reuse one snapshot.
func (e *Engine) RecordLegacyFloatingIPFromList(rec *state.DeploymentRecord, vm *provision.VM, fips []*provision.FloatingIP, listErr error, lost ...state.LostFloatingIP) error {
	if rec.FloatingIPID != "" || rec.VMID == "" && rec.VMIP == "" && !rec.LegacyFloatingIPPending {
		return nil
	}
	if listErr != nil {
		return clerrors.Wrap(clerrors.CodeAPIError,
			i18n.T("Could not check the recorded floating IP. It may still be billed.",
				"Не удалось проверить записанный floating IP. Он может оставаться платным."), "", errFloatingIPReleaseUnconfirmed)
	}
	resolution := legacyIPResolution(e.projectOf(rec), rec)
	proved, matched, ambiguous := legacyBinding(rec, vm, fips, lost, resolution)
	// A previously released ID that still exists is itself a contradiction,
	// even after a rename or detachment. It supplies no authority to DELETE.
	releasedStillListed := listsReleasedAddress(fips, resolution)
	if resolution != nil && (resolution.Contradicted || rec.LegacyFloatingIPPending || releasedStillListed || proved != nil || ambiguous) {
		resolution.Contradicted = true
		if resolution.ConflictingAddressID == "" {
			if releasedStillListed {
				resolution.ConflictingAddressID = resolution.AddressID
			} else if proved != nil {
				resolution.ConflictingAddressID = proved.ID
			}
		}
		rec.LegacyFloatingIPPending = true
		return clerrors.Wrap(clerrors.CodeAPIError,
			i18n.T("Current cloud evidence contradicted the recorded outcome. The floating IP may still be billed. Check the receipt and provide fresh independent evidence.",
				"Данные облака опровергли записанный исход. Плавающий IP может оставаться платным. Проверьте квитанцию и укажите новое независимое свидетельство."), "", errFloatingIPReleaseUnconfirmed)
	}
	if ambiguous {
		rec.LegacyFloatingIPPending = true
		return clerrors.Wrap(clerrors.CodeAPIError, i18n.T("Conflicting evidence for the deployment's floating IP. The receipt was kept.", "Данные об адресе развёртывания расходятся. Квитанция сохранена."), "", errFloatingIPReleaseUnconfirmed)
	}
	if proved != nil {
		rec.LegacyFloatingIPPending = false
		rec.FloatingIPID, rec.VMIP = proved.ID, proved.IPAddress
		return nil
	}
	if resolution != nil {
		return nil
	}
	if matched || rec.LegacyFloatingIPPending || rec.ID != "" && recordedExternalIP(rec.VMIP) {
		rec.LegacyFloatingIPPending = true
		return clerrors.Wrap(clerrors.CodeAPIError,
			i18n.T("The floating IP's binding to this VM could not be verified. Check the address in the Cloud.ru console before releasing it.",
				"Не удалось подтвердить привязку floating IP к этой ВМ. До освобождения проверьте адрес в консоли Cloud.ru."), "", errFloatingIPReleaseUnconfirmed)
	}
	return nil
}

func legacyBinding(rec *state.DeploymentRecord, vm *provision.VM, fips []*provision.FloatingIP, lost []state.LostFloatingIP, resolution *state.FloatingIPResolution) (proved *provision.FloatingIP, matched, ambiguous bool) {
	// The oldest records have no VM name. An actual VM card read by
	// the recorded ID may supply the name for candidate selection only.
	vmName := rec.VMName
	if vmName == "" && vm != nil && rec.VMID != "" && vm.ID == rec.VMID {
		vmName = vm.Name
	}
	for _, f := range fips {
		if f == nil {
			continue
		}
		// A legacy decision may predate the first observation of the address
		// on the VM. Never rewrite that receipt's identity with a live value.
		fromDecision := resolution != nil && ((resolution.AddressID != "" && resolution.AddressID == f.ID) ||
			(vm != nil && vm.ID == rec.VMID && vm.FloatingIP != "" && vm.FloatingIP == f.IPAddress))
		if !fromDecision && !(recordedExternalIP(rec.VMIP) && f.IPAddress == rec.VMIP) && !provision.IsEvoFIPOf(f.Name, rec.VMID, vmName) {
			continue
		}
		// A name-only candidate of an explicitly tracked create belongs to
		// that receipt. Counting its unbound namesake once again here
		// would manufacture a second receipt after reconciliation.
		if recordedExternalIP(rec.VMIP) || !nameOfLostRequest(rec, lost, f.Name) {
			matched = true
		}
		var bound struct{ ID string }
		_ = json.Unmarshal(f.VM, &bound)
		onVM := rec.VMID != "" && bound.ID == rec.VMID
		// Old responses may name the bound IP only on the VM itself.
		if !f.Bound() && vm != nil && vm.ID == rec.VMID && vm.FloatingIP != "" && vm.FloatingIP == f.IPAddress {
			onVM = true
		}
		if !onVM || f.ID == "" || f.OnNATGateway() {
			continue
		}
		if proved != nil && proved.ID != f.ID {
			return nil, matched, true
		}
		proved = f
	}
	return proved, matched, false
}

// RecordedExternalIP reports whether address looks like an external (billed)
// IP rather than empty or a private/non-routable VM address.
func RecordedExternalIP(address string) bool {
	return recordedExternalIP(address)
}

// RetainedFloatingIPCheck describes a floating IP that may remain billed after
// VM deletion when primary resolution did not authorize automatic release.
// Detection never grants authority to DELETE the address.
type RetainedFloatingIPCheck struct {
	Retained  bool
	Bound     *provision.FloatingIP
	Candidate *provision.FloatingIP
	Err       error
}

// FindRetainedFloatingIP inspects the project's floating IPs before VM
// deletion when primary resolution did not already establish the address's
// fate. It matches direct VM bindings, VM network interface bindings, live
// external VM addresses, and unconfirmed candidates (such as evo-named
// addresses or bound addresses whose owning VM cannot be disproved). Only an
// explicit binding to a different VM (in floating IP vm or in ListInterfaces)
// excludes a bound candidate. Any read error fails closed without authorizing
// floating IP deletion.
func FindRetainedFloatingIP(ctx context.Context, cloud provision.CloudAPI, projectID string, target *provision.VM, listFIPs func() ([]*provision.FloatingIP, error), ignoreUnbound ...func(name string) bool) RetainedFloatingIPCheck {
	fips, err := listFIPs()
	if err != nil {
		return RetainedFloatingIPCheck{Retained: true, Err: err}
	}
	var targetID, targetName string
	var vmIfaceIDs []string
	var liveExternalIP string
	if target != nil {
		targetID = target.ID
		targetName = target.Name
		vmIfaceIDs = slices.Clone(target.InterfaceIDs)
		if addr := firstNonEmpty(target.FloatingIP, target.PublicIP); recordedExternalIP(addr) {
			liveExternalIP = addr
		}
	}
	var live []*provision.FloatingIP
	for _, f := range fips {
		if f == nil || f.OnNATGateway() {
			continue
		}
		live = append(live, f)
	}
	if len(live) == 0 {
		if liveExternalIP != "" {
			return RetainedFloatingIPCheck{
				Retained: true,
				Bound:    &provision.FloatingIP{IPAddress: liveExternalIP},
			}
		}
		return RetainedFloatingIPCheck{}
	}

	otherIfaceIDs := map[string]bool{}
	var ifaceFIP *provision.IfaceFloatingIP
	needIfaces := false
	initialIDs := append([]string{targetID}, vmIfaceIDs...)
	for _, f := range live {
		if f.BoundToOtherVM(targetID) {
			continue
		}
		if f.BoundToAny(initialIDs...) || (liveExternalIP != "" && f.IPAddress == liveExternalIP) {
			continue
		}
		needIfaces = true
		break
	}
	if needIfaces && cloud != nil {
		ifaces, ifErr := cloud.ListInterfaces(ctx, projectID)
		if ifErr == nil {
			for _, in := range ifaces {
				if in == nil || in.VMUnknown {
					continue
				}
				if in.VM == nil || strings.TrimSpace(in.VM.ID) == "" {
					continue
				}
				if strings.EqualFold(strings.TrimSpace(in.VM.ID), strings.TrimSpace(targetID)) {
					if id := strings.TrimSpace(in.ID); id != "" && !slices.Contains(vmIfaceIDs, id) {
						vmIfaceIDs = append(vmIfaceIDs, id)
					}
					if ifaceFIP == nil && in.FloatingIP != nil && (in.FloatingIP.ID != "" || in.FloatingIP.IPAddress != "") {
						cp := *in.FloatingIP
						ifaceFIP = &cp
					}
				} else if id := strings.ToLower(strings.TrimSpace(in.ID)); id != "" {
					otherIfaceIDs[id] = true
				}
			}
		}
	}

	ownIDs := append([]string{targetID}, vmIfaceIDs...)
	var bound *provision.FloatingIP
	var candidate *provision.FloatingIP
	for _, f := range live {
		if f.BoundToOtherVM(targetID) {
			continue
		}
		boundToTarget := f.BoundToAny(ownIDs...)
		if !boundToTarget && liveExternalIP != "" && f.IPAddress == liveExternalIP {
			boundToTarget = true
		}
		if !boundToTarget && ifaceFIP != nil {
			if (ifaceFIP.ID != "" && strings.EqualFold(f.ID, ifaceFIP.ID)) ||
				(ifaceFIP.IPAddress != "" && f.IPAddress == ifaceFIP.IPAddress) {
				boundToTarget = true
			}
		}
		if boundToTarget {
			if bound == nil {
				cp := *f
				bound = &cp
			}
			continue
		}
		fIfID := strings.ToLower(f.BoundInterfaceID())
		if fIfID != "" && otherIfaceIDs[fIfID] {
			continue
		}
		if provision.IsEvoFIPOf(f.Name, targetID, targetName) {
			if !f.Bound() && len(ignoreUnbound) > 0 && ignoreUnbound[0] != nil && ignoreUnbound[0](f.Name) {
				continue
			}
			if candidate == nil {
				cp := *f
				candidate = &cp
			}
			continue
		}
		// Any remaining bound FIP without a resolved VM owner (for example,
		// ListInterfaces failed, returned VMUnknown, omitted interface.id, or
		// carried no VM on that interface) cannot be disproved as belonging to
		// this VM.
		if f.Bound() && f.BoundVMID() == "" {
			if candidate == nil {
				cp := *f
				candidate = &cp
			}
		}
	}
	if bound != nil {
		return RetainedFloatingIPCheck{Retained: true, Bound: bound}
	}
	if ifaceFIP != nil {
		return RetainedFloatingIPCheck{
			Retained: true,
			Bound: &provision.FloatingIP{
				ID:        ifaceFIP.ID,
				Name:      ifaceFIP.Name,
				IPAddress: ifaceFIP.IPAddress,
				State:     ifaceFIP.State,
			},
		}
	}
	if liveExternalIP != "" {
		return RetainedFloatingIPCheck{
			Retained: true,
			Bound:    &provision.FloatingIP{IPAddress: liveExternalIP},
		}
	}
	if candidate != nil {
		return RetainedFloatingIPCheck{Retained: true, Candidate: candidate}
	}
	return RetainedFloatingIPCheck{}
}

func localTargetVM(rec *state.DeploymentRecord, vm *provision.VM, vmName string) *provision.VM {
	if vm != nil {
		return vm
	}
	if rec == nil || rec.VMID == "" {
		return nil
	}
	return &provision.VM{ID: rec.VMID, Name: firstNonEmpty(rec.VMName, vmName)}
}

func (e *Engine) previewRetainedFloatingIP(ctx context.Context, sf *state.File, active *state.DeploymentRecord, vm *provision.VM, vmGone bool, vmName string, hasPrior func(string, string, string) bool) (RetainedFloatingIPCheck, bool) {
	if active == nil || active.FloatingIPID != "" {
		return RetainedFloatingIPCheck{}, false
	}
	prior := hasPrior != nil && active.VMID != "" && hasPrior(e.projectOf(active), active.VMID, firstNonEmpty(active.VMName, vmName))
	if e.Cloud == nil || active.VMID == "" {
		return RetainedFloatingIPCheck{Retained: prior}, prior
	}
	cctx, cancel := context.WithTimeout(ctx, PreviewLookupTimeout)
	defer cancel()
	if e.Auth != nil {
		tok, err := e.Auth.Token(cctx)
		if err != nil {
			return RetainedFloatingIPCheck{Retained: prior}, prior
		}
		e.Cloud.SetToken(tok.Value)
	}
	fips, listErr := e.Cloud.ListFloatingIPs(cctx, e.projectOf(active))
	probe := *active
	probe.FloatingIPResolutions = slices.Clone(active.FloatingIPResolutions)
	lost := floatingip.Of(sf, e.projectOf(active), active.VMName, active.VMID)
	probeErr := e.RecordLegacyFloatingIPFromList(&probe, vm, fips, listErr, lost...)
	if probe.FloatingIPID != "" {
		return RetainedFloatingIPCheck{}, false
	}
	if probeErr != nil {
		if listErr != nil {
			return RetainedFloatingIPCheck{Retained: true, Err: listErr}, prior
		}
		return RetainedFloatingIPCheck{Retained: true, Err: probeErr}, prior
	}
	if vmGone {
		return RetainedFloatingIPCheck{Retained: prior && len(lost) == 0}, prior
	}
	check := FindRetainedFloatingIP(cctx, e.Cloud, e.projectOf(active), localTargetVM(active, vm, vmName), func() ([]*provision.FloatingIP, error) {
		return fips, listErr
	}, func(name string) bool {
		return e.ReconciledUnboundFloatingIP(active, lost, name)
	})
	if !check.Retained && prior && len(lost) == 0 {
		check.Retained = true
	}
	return check, prior
}

// ReconciledUnboundFloatingIP reports whether an unbound floating IP with name
// is already accounted for by an explicit lost-request entry or a non-contradicted
// reconciliation on rec.
func (e *Engine) ReconciledUnboundFloatingIP(rec *state.DeploymentRecord, lost []state.LostFloatingIP, name string) bool {
	if rec == nil {
		return false
	}
	if r := legacyIPResolution(e.projectOf(rec), rec); r != nil && !r.Contradicted {
		return true
	}
	return nameOfLostRequest(rec, lost, name)
}

// A private-only VM may have its private address in VMIP. Emptiness or a
// non-routable address alone is not a receipt for a billed floating IP.
func recordedExternalIP(address string) bool {
	if address == "" {
		return false
	}
	ip, err := netip.ParseAddr(address)
	if err != nil {
		return true
	} // keep ambiguous old data for reconciliation
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate()
}

func nameOfLostRequest(rec *state.DeploymentRecord, lost []state.LostFloatingIP, name string) bool {
	for _, m := range lost {
		if name != "" && m.Name == name {
			return true
		}
	}
	for _, r := range rec.FloatingIPResolutions {
		if name != "" && r.Kind == "lost_request" && r.Name == name {
			return true
		}
	}
	return false
}

// releaseFloatingIP releases only a recorded or verified ID.
func (e *Engine) releaseFloatingIP(ctx context.Context, rec *state.DeploymentRecord) error {
	projectID, fipID := e.projectOf(rec), rec.FloatingIPID
	if fipID == "" {
		return nil
	}
	t := e.timings()
	var lastErr error
	for attempt := 0; attempt < fipReleaseAttempts; attempt++ {
		if rec.Status == "destroying" || attempt > 0 {
			// A previous DELETE may have landed, or the address may now belong to another VM.
			fip, err := provision.ReadFloatingIPForCleanup(ctx, e.Cloud, fipID)
			if floatingip.ServiceNotFound(err) {
				e.Printer.StepDone(i18n.T("Floating IP already released", "Floating IP уже освобождён"))
				return nil
			}
			if err != nil || fip == nil || fip.ID != fipID || fip.State == "deleting" || fip.OnNATGateway() || !floatingip.FreeOrOf(rec.VMID)(*fip) {
				return unconfirmedFloatingIP(ctx, fipID, rec.VMIP)
			}
		}
		err := e.Cloud.DeleteFloatingIP(httpretry.Once(ctx), fipID, projectID)
		if err == nil || floatingip.NotFound(err) || clerrors.Reason(err) == clerrors.CodeAPIUnreachable {
			return e.confirmFloatingIPReleased(ctx, fipID, rec.VMIP, err != nil)
		}
		lastErr = err
		if attempt == fipReleaseAttempts-1 {
			break
		}
		e.Printer.StepDone(i18n.Tf("Waiting to release floating IP %s after a refused request", "Ожидание освобождения floating IP %s после отказа", fipLabel(rec.VMIP, fipID)))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(t.FIPRetryInterval):
		}
	}
	return clerrors.Wrap(clerrors.CodeAPIError,
		i18n.Tf("VM deleted, but floating IP %s was not released", "ВМ удалена, но floating IP %s не освобождён", fipLabel(rec.VMIP, fipID)),
		i18n.T("The floating IP is still billed. Re-run 'evo destroy --yes' or release it in the Cloud.ru console.",
			"Floating IP по-прежнему тарифицируется. Повторите 'evo destroy --yes' или освободите его в консоли Cloud.ru."),
		lastErr)
}

var errFloatingIPReleaseUnconfirmed = stderrors.New("floating IP release not confirmed")

// An accepted DELETE can leave the address billed. A definite GET 404 on
// its recorded ID confirms release. An uncertain read keeps it for retry.
func (e *Engine) confirmFloatingIPReleased(ctx context.Context, id, ip string, alreadyGone bool) error {
	gone, _ := floatingip.Gone(ctx, e.Cloud, id)
	if gone {
		if alreadyGone {
			e.Printer.StepDone(i18n.T("Floating IP already released", "Floating IP уже освобождён"))
		} else {
			e.Printer.StepDone(i18n.Tf("Floating IP %s released", "Floating IP %s освобождён", fipLabel(ip, id)))
		}
		return nil
	}
	return unconfirmedFloatingIP(ctx, id, ip)
}

func unconfirmedFloatingIP(ctx context.Context, id, ip string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return clerrors.Wrap(clerrors.CodeAPIError,
		i18n.Tf("Floating IP %s: release not confirmed; it may still be billed.",
			"Floating IP %s: освобождение не подтверждено, начисления могут продолжаться.", fipLabel(ip, id)),
		"", errFloatingIPReleaseUnconfirmed)
}

// projectOf is the project a deployment lives in: the one recorded at
// deploy, else (records from older versions) the configured one.
func (e *Engine) projectOf(rec *state.DeploymentRecord) string {
	if rec.ProjectID != "" {
		return rec.ProjectID
	}
	if rec.CleanupProjectID != "" {
		return rec.CleanupProjectID
	}
	if scan := rec.PendingRuleScan; scan != nil {
		return scan.ProjectID
	}
	return e.Config.ProjectID
}

func fipLabel(ip, id string) string {
	if ip != "" {
		ip = PreviewText(ip)
	}
	if id != "" {
		id = strconv.Quote(id)
	}
	if ip == "" || id == "" {
		return ip + id
	}
	return fmt.Sprintf("%s (%s)", ip, id)
}

// isNotDeletableYet reports whether DeleteVM refused because the VM is in a
// transitional state (Cloud.ru answers 409 or 422 while it is being created
// or changes state).
func isNotDeletableYet(err error) bool {
	st := provision.HTTPStatus(err)
	return st == http.StatusConflict || st == http.StatusUnprocessableEntity
}

// A server error on the same VM's DELETE does not end an ongoing wait.
func isTransientServerError(err error) bool {
	status := provision.HTTPStatus(err)
	return status >= 500 && status < 600
}

// deleteVMWhenDeletable deletes the VM, waiting while Cloud.ru refuses
// because it is still being created: a VM stuck in "creating" (seen in
// cloud-e2e on 15.10.2026) is billed with its floating IP, and giving up at
// once left both behind. It retries until Timings.DeletableWaitTimeout, then
// returns the last refusal.
func (e *Engine) deleteVMWhenDeletable(ctx context.Context, vmID, projectID string) error {
	return explainDeleteRefusal(vmID, e.waitAndDeleteVM(ctx, vmID, projectID))
}

// explainDeleteRefusal names the documented 405 of DELETE /api/v1/vms/{id}
// ("the VM has related entities", openapi-v3; api-contract §4.8): without a
// hint it read as a bare API error.
func explainDeleteRefusal(vmID string, err error) error {
	if provision.HTTPStatus(err) != http.StatusMethodNotAllowed {
		return err
	}
	return clerrors.Wrap(clerrors.CodeAPIError,
		i18n.Tf("Cloud.ru does not delete VM %s: other resources are attached to it (HTTP 405)",
			"Cloud.ru не удаляет ВМ %s: к ней привязаны другие ресурсы (HTTP 405)", vmID),
		i18n.T("Detach its extra disks and floating IPs in the Cloud.ru console (or 'evo vpc fip-release'), then run 'evo destroy' again; the deployment record is kept.",
			"Отвяжите дополнительные диски и floating IP ВМ в консоли Cloud.ru (или 'evo vpc fip-release') и повторите 'evo destroy'; запись развёртывания сохранена."),
		err)
}

func (e *Engine) waitAndDeleteVM(ctx context.Context, vmID, projectID string) (err error) {
	remove := e.Cloud.DeleteVM
	if projectID != "" {
		remove = func(ctx context.Context, id string) error { return e.Cloud.DeleteVMInProject(ctx, id, projectID) }
	}
	err = remove(ctx, vmID)
	if err == nil || !isNotDeletableYet(err) {
		return err
	}
	t := e.timings()
	start := time.Now()
	deadline := start.Add(t.DeletableWaitTimeout)
	shown := clock.Now() // the duration the reports print
	// The state it is read in now, not a guess (#558): the line of the wait
	// names it, and the refusal falls back to it (refusedVMDelete).
	lastSeen := ""
	if vm, gerr := e.Cloud.GetVM(ctx, vmID); gerr == nil && vm != nil {
		lastSeen = vm.Status
	}
	if lastSeen != "" {
		e.Printer.StepDone(i18n.Tf("VM %s cannot be deleted yet (state %s); waiting up to %s...",
			"ВМ %s пока нельзя удалить (состояние %s); ждём до %s...", vmID, strconv.Quote(lastSeen), t.DeletableWaitTimeout))
	} else {
		e.Printer.StepDone(i18n.Tf("VM %s cannot be deleted yet; waiting up to %s...",
			"ВМ %s пока нельзя удалить; ждём до %s...", vmID, t.DeletableWaitTimeout))
	}
	lastReport := start
	defer func() {
		if err != nil && lastSeen != "" {
			err = &seenStateError{status: lastSeen, err: err}
		}
	}()
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(t.DeletablePollInterval):
		}
		// The wait loop decides whether this DELETE should be sent again.
		err = remove(httpretry.NoStatusRetries(ctx), vmID)
		if err == nil || !(isNotDeletableYet(err) || isTransientServerError(err)) {
			return err
		}
		if time.Since(lastReport) >= time.Minute {
			lastReport = time.Now()
			status := i18n.T("unknown (the status request failed)", "неизвестно (запрос состояния не удался)")
			if vm, gerr := e.Cloud.GetVM(ctx, vmID); gerr == nil && vm != nil {
				// The cloud's status in quotes; the words above are evo's.
				status, lastSeen = strconv.Quote(vm.Status), vm.Status
			}
			e.Printer.StepDone(i18n.Tf("still waiting: VM is %s (%s elapsed)", "всё ещё ждём: состояние ВМ — %s (прошло %s)",
				status, clock.Since(shown).Round(time.Second)))
		}
	}
	return err
}

// RefusedVMDelete is the answer to a VM Cloud.ru would not delete (409 or
// 422), by the CLI destroy and the destroy tool by vm_id alike: the state
// the VM is read in now and the way out of it (DeleteWayOut, one place with
// the deletes of the tools), not a guess (release plan 1.6, #558: a VM read
// in deleting was answered «probably still being created»). In a state it
// does not leave by itself, identify the address from the receipt. A VM
// refusal alone does not establish its current binding or charges.
func (e *Engine) RefusedVMDelete(ctx context.Context, rec *state.DeploymentRecord, err error, kept, retry, releaseTool string) error {
	vmID := rec.VMID
	status := ""
	if vm, gerr := e.Cloud.GetVM(ctx, vmID); gerr == nil && vm != nil {
		status = vm.Status
	} else if se := (*seenStateError)(nil); stderrors.As(err, &se) {
		status = se.status // the read now failed: the last one of the wait
	}
	if status == "" {
		return clerrors.Wrap(clerrors.CodeAPIError,
			i18n.Tf("VM %q cannot be deleted in its current state, and its state could not be read", "ВМ %q нельзя удалить в её текущем состоянии, а её состояние прочитать не удалось", vmID),
			retry+kept,
			err)
	}
	_, hint := DeleteWayOut(status, vmID)
	address, _ := netip.ParseAddr(rec.VMIP)
	address = address.Unmap()
	if FinalDeleteState(status) && (rec.FloatingIPID != "" || address.IsGlobalUnicast() && !address.IsPrivate()) {
		hint += i18n.Tf(" This call stopped before releasing the floating IP %q. If the address is still allocated, it may incur charges.",
			" Вызов остановился до освобождения floating IP %q. Если адрес всё ещё выделен, за него может начисляться плата.", fipRef(rec))
		if releaseTool != "" {
			hint += i18n.Tf(" After the VM is gone, ask the person whether to release the address by its verified ID with %s.",
				" После удаления ВМ спросите человека, освобождать ли адрес по проверенному ID через %s.", releaseTool)
		}
	}

	if !FinalDeleteState(status) {
		hint = strings.TrimSpace(hint + " " + retry)
	}
	return clerrors.Wrap(clerrors.CodeAPIError,
		i18n.Tf("VM %q cannot be deleted in state %q", "ВМ %q нельзя удалить в состоянии %q", vmID, status),
		hint+kept, err)
}

// seenStateError is the refusal of a VM delete with the last state the
// wait read, for when the read after it fails (refusedVMDelete).
type seenStateError struct {
	status string
	err    error
}

func (e *seenStateError) Error() string { return e.err.Error() }
func (e *seenStateError) Unwrap() error { return e.err }

// fipRef is how a record names its floating IP for a hint: its id, else
// its address; "" when it has none.
func fipRef(rec *state.DeploymentRecord) string {
	if rec.FloatingIPID != "" {
		return rec.FloatingIPID
	}
	return rec.VMIP
}

// Only mutates the snapshot. The caller persists the approved IDs before
// deleting any; an incomplete search remains a receipt even with no rule IDs.
func (e *Engine) retryRuleScans(ctx context.Context, sf *state.File, ids []string) (completed []string, unchecked error) {
	for _, id := range ids {
		rec := sf.FindDeployment(id)
		if rec.PendingRuleScan == nil {
			continue
		}
		found, err := e.labeledRules(ctx, sf, rec)
		sgrules.TrackLabeled(sf, rec, found)
		if err == nil {
			completed = append(completed, id)
		} else {
			unchecked = stderrors.Join(unchecked, err)
		}
	}
	return completed, unchecked
}

// Keep the scope through consent and exact rule readback, including retries
// of an older deployment whose project was first recorded by the scan.
func finishRuleScans(sf *state.File, completed []string) {
	for _, id := range completed {
		rec := sf.FindDeployment(id)
		if rec != nil && len(rec.OpenedRules) == 0 {
			rec.PendingRuleScan = nil
		}
	}
}

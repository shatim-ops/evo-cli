// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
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
	// PendingRulesOnly limits an untargeted destroy (H15) to leftover rule
	// cleanup: under the state lock, any active deployment is refused with
	// UntargetedDestroyActiveError before touching the VM.
	PendingRulesOnly bool
	// Gate, when set, asks for consent to the preview instead of
	// confirm.Ask: the destroy tool sets it for 'evo destroy', which shows
	// the preview with the tool's answer as its details (spec REQ-4).
	Gate func(ctx context.Context, p confirm.Preview) (bool, error)
}

// UntargetedDestroyActiveError reports that an untargeted non-terminal destroy
// restricted to leftover rule cleanup encountered an active deployment under
// the state lock (H15).
type UntargetedDestroyActiveError struct {
	VMID string
}

func (e *UntargetedDestroyActiveError) Error() string {
	return i18n.T("destroy without vm_id or name deletes nothing when confirmed without a terminal: name the target from the preview",
		"destroy без vm_id или name с подтверждением без терминала ничего не удаляет: назовите цель из превью")
}

func (e *UntargetedDestroyActiveError) Unwrap() error {
	return clerrors.New(clerrors.CodeUsage, e.Error(), "")
}

type DestroyResult struct {
	Status                   string
	VMID                     string
	FloatingIPID             string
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
	case active == nil && len(sf.AllPendingEngineDeployAttempts()) > 0:
		return confirm.Preview{}, false, e.pendingDeployAttemptsDestroyError()
	case active == nil:
		return confirm.Preview{}, false, nil
	}
	// A VM evo did not make is refused before the question (D73).
	vm, passed, err := e.checkedRecord(ctx, *active)
	if err != nil {
		return confirm.Preview{}, false, err
	}
	shown := e.withNames(ctx, *active, nil, true)
	labeled, uncheckedErr := e.labeledRules(ctx, sf, active)
	_, pendingErr := e.retryRuleScans(ctx, sf, pending)
	uncheckedErr = stderrors.Join(uncheckedErr, pendingErr)
	fipDecision := e.PreviewDestroyFIP(ctx, sf, active, vm, false, floatingip.Of(sf, e.projectOf(active), active.VMName, active.VMID)...)
	return destroyPreviewWithFIP(&shown, sf, pending, labeled, uncheckedErr, e.openLeftOf(ctx, sf, active, pending, labeled), e.projectOf(active), e.projectFrom(active), madeAt(vm), passed, fipDecision), true, nil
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
	if opts.PendingRulesOnly && active != nil {
		return &UntargetedDestroyActiveError{VMID: active.VMID}
	}
	if active == nil {
		if len(pending) > 0 {
			return e.finishPendingRules(ctx, opts, statePath, stateFile, pending)
		}
		if len(stateFile.AllPendingEngineDeployAttempts()) > 0 {
			return e.pendingDeployAttemptsDestroyError()
		}
		if e.Printer.IsJSON() {
			return e.Printer.JSON(noDeploymentAnswer())
		}
		e.Printer.Success(noDeploymentToDestroy())
		return nil
	}

	// A VM evo did not make is refused before the question (D73).
	vm, passed, err := e.checkedRecord(ctx, *active)
	if err != nil {
		return err
	}

	e.Printer.Step(1, 3, i18n.T("Reading deployment info...", "Чтение сведений о развёртывании..."))
	// The names, not only the UUIDs: with several VMs the person approving
	// must see which one goes (first real run, v1.0.1).
	shown := e.withNames(ctx, *active, nil, true)
	e.Printer.StepDone(destroyTarget(&shown))

	// Without a terminal nobody can answer: confirm.Ask fails with exit code 3
	// instead of reading EOF as a refusal and exiting 0.
	labeled, activeScanErr := e.labeledRules(ctx, stateFile, active)
	completedScans, pendingErr := e.retryRuleScans(ctx, stateFile, pending)
	uncheckedErr := stderrors.Join(activeScanErr, pendingErr)
	var fipDecision DestroyFIPPreviewDecision
	previewedFIP := false
	needJSONConfirmPreview := opts.Force && e.Printer.IsJSON() && (opts.Gate != nil || (e.Printer.ErrWriter() != nil && e.Printer.ErrWriter() != io.Discard))
	if opts.DryRun || !opts.Force || needJSONConfirmPreview {
		fipDecision = e.PreviewDestroyFIP(ctx, stateFile, active, vm, false, floatingip.Of(stateFile, e.projectOf(active), active.VMName, active.VMID)...)
		previewedFIP = !opts.Force
	}
	proceed, err := e.destroyGate(ctx, opts, destroyPreviewWithFIP(&shown, stateFile, pending, labeled, uncheckedErr, e.openLeftOf(ctx, stateFile, active, pending, labeled), e.projectOf(active), e.projectFrom(active), madeAt(vm), passed, fipDecision))
	if err != nil {
		return err
	}
	if !proceed {
		return nil // --dry-run
	}

	if opts.Result != nil {
		opts.Result.VMID = active.VMID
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
	lostFIPs := floatingip.Of(stateFile, e.projectOf(active), active.VMName, active.VMID)
	preparedFIP, fipErr := e.PrepareDestroyFIPRecord(ctx, active, vm, lostFIPs...)
	active.FloatingIPID = preparedFIP.FloatingIPID
	active.FloatingIPOwned = preparedFIP.FloatingIPOwned
	active.LegacyFloatingIPPending = preparedFIP.LegacyFloatingIPPending
	active.FloatingIPResolutions = preparedFIP.FloatingIPResolutions
	if preparedFIP.VMIP != "" && preparedFIP.VMIP != active.VMIP && active.FloatingIPID != "" && !hasLegacyDeploymentResolution(active) {
		active.VMIP = preparedFIP.VMIP
	}
	vmAlreadyGone := active.VMID == "" || (vm == nil && !active.CreatedAt.IsZero() && passed == nil && e.Auth != nil && e.Cloud != nil)
	if fipErr == nil && !vmAlreadyGone {
		checkRec := *active
		if checkRec.VMIP == "" {
			checkRec.VMIP = firstNonEmpty(preparedFIP.VMIP, observedVMIP(&checkRec, vm))
		}
		if _, cerr := e.CheckFIPCardConflictBeforeDelete(ctx, &checkRec); cerr != nil {
			active.FloatingIPConflict = active.FloatingIPConflict || checkRec.FloatingIPConflict
			fipErr = cerr
		}
	}
	if active.VMID != "" && len(lostFIPs) > 0 {
		keepID := active.FloatingIPID
		if keepID == "" && active.FloatingIPConflict {
			keepID = active.PendingFloatingIPID
		}
		e.CheckLostFIPsBeforeDelete(ctx, stateFile, e.projectOf(active), active.VMID, keepID, lostFIPs)
	}
	if opts.Result != nil {
		opts.Result.FloatingIPID = active.FloatingIPID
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

	var primaryIfaceID string
	if active.VMID != "" && active.FloatingIPID != "" && active.NeedsFIPReleaseCheck() {
		primaryIfaceID = e.PrimaryInterfaceIDForCleanup(ctx, active.VMID)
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
		if receipt.VMIP == "" && !receipt.NeedsFIPReleaseCheck() {
			receipt.VMIP = firstNonEmpty(preparedFIP.VMIP, observedVMIP(&receipt, vm))
		}
		keepExternal, keptWhy, provErr := e.CheckRecordedFIPProvenance(ctx, &receipt, false, lostFIPs...)
		if provErr != nil {
			fipErr = provErr
		} else if keepExternal {
			if keptWhy != "" {
				e.Printer.Warning(i18n.Tf("Floating IP %s kept: %s — release it explicitly if you want to remove it.",
					"Floating IP %s сохранён: %s — освободите его явно, если нужно удалить.", fipLabel(active.VMIP, active.FloatingIPID), keptWhy))
			}
		} else {
			releaseCtx := ctx
			if previewedFIP && receipt.FloatingIPID != "" {
				if fipDecision.Action != DestroyFIPRelease || (fipDecision.ID != "" && fipDecision.ID != receipt.FloatingIPID) {
					releaseCtx = WithBlockFIPDelete(ctx)
				}
			}
			fipErr = e.releaseFloatingIP(releaseCtx, &receipt, primaryIfaceID)
		}
		if receipt.FloatingIPConflict && !active.FloatingIPConflict {
			active.FloatingIPConflict = true
			stateFile.UpsertDeployment(*active)
		}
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
	if !ipPending && extraErr == nil && len(remaining) == 0 {
		stateFile.ClearDestroyLostApproval(e.projectOf(active), vmID)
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
	cleanupPending := ipPending || extraErr != nil || len(rules.Failed) > 0 || uncheckedErr != nil || len(lostMissing) > 0
	status := "destroyed"
	if cleanupPending {
		status = "partial"
	}
	if opts.Result != nil {
		opts.Result.Status = status
		opts.Result.CleanupPending = cleanupPending
		opts.Result.UnconfirmedFloatingIPIDs = unconfirmedIDs
		opts.Result.RuleCleanupPending = len(rules.Failed) > 0 || uncheckedErr != nil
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
	keep := rec.FloatingIPID
	if keep == "" && rec.FloatingIPConflict {
		keep = rec.PendingFloatingIPID
	}
	rel, miss, err := floatingip.Release(ctx, e.Cloud, sf, e.projectOf(rec), rec.VMName, rec.VMID, keep)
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
var ErrDeletionUnconfirmed = i18n.Err("VM deletion not confirmed", "удаление ВМ не подтверждено")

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
func (e *Engine) pendingDeployAttemptsDestroyError() error {
	hint := i18n.T("Check the VM list ('evo vm list') and 'evo cleanup receipts'. If the VM exists (including in error_creating), ask the person whether to delete it by VM UUID ('evo vm delete <vm_id>'). If no VM was created, close the receipt explicitly with 'evo cleanup resolve'.",
		"Проверьте список ВМ ('evo vm list') и 'evo cleanup receipts'. Если ВМ существует (в том числе в состоянии error_creating), спросите человека, удалить ли её по UUID ('evo vm delete <vm_id>'). Если ВМ не создавалась, закройте квитанцию явно через 'evo cleanup resolve'.")
	if e != nil && e.mcp {
		hint = i18n.T("Check the VM list ('evo vm list' / vm_list) and 'evo cleanup receipts'. If the VM exists (including in error_creating), ask the person whether to delete it by VM UUID ('evo vm delete <vm_id>'; MCP: destroy with vm_id). If no VM was created, close the receipt explicitly with 'evo cleanup resolve'.",
			"Проверьте список ВМ ('evo vm list' / vm_list) и 'evo cleanup receipts'. Если ВМ существует (в том числе в состоянии error_creating), спросите человека, удалить ли её по UUID ('evo vm delete <vm_id>'; в MCP: destroy с vm_id). Если ВМ не создавалась, закройте квитанцию явно через 'evo cleanup resolve'.")
	}
	return clerrors.New(clerrors.CodeUsage,
		i18n.T("this directory has an unresolved deploy attempt receipt rather than an active deployment; untargeted destroy cannot choose a VM",
			"в этом каталоге есть незакрытая квитанция попытки deploy, а не активное развёртывание; безадресный destroy не может выбрать ВМ"),
		hint)
}

func (e *Engine) NothingToDestroy() (map[string]any, bool) {
	sf, err := state.Read(state.DefaultPath(e.StateDir))
	if err != nil || sf.ActiveDeployment() != nil || len(sgrules.Pending(sf)) > 0 || len(sf.AllPendingEngineDeployAttempts()) > 0 {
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

// DestroyFIPPreviewAction classifies what destroy will do with the
// deployment's floating IP across CLI text, CLI JSON, untargeted MCP, and
// targeted MCP previews so every preview matches execution.
type DestroyFIPPreviewAction string

const (
	DestroyFIPNone        DestroyFIPPreviewAction = ""
	DestroyFIPRelease     DestroyFIPPreviewAction = "release"
	DestroyFIPKeep        DestroyFIPPreviewAction = "keep"
	DestroyFIPAlreadyGone DestroyFIPPreviewAction = "already_gone"
	DestroyFIPConflict    DestroyFIPPreviewAction = "conflict"
)

// DestroyLostFIPPreview is the preview decision for one lost-create floating IP
// receipt associated with a deployment or targeted VM.
type DestroyLostFIPPreview struct {
	Name        string
	ID          string
	Address     string
	RequestedAt time.Time
	Action      DestroyFIPPreviewAction
	Reason      string
	RetainState bool
}

// DestroyFIPPreviewDecision is the unified preview decision for a deployment's
// floating IP, any associated lost-create floating IP receipts, and whether
// the local deployment record will be retained for retry.
type DestroyFIPPreviewDecision struct {
	Action  DestroyFIPPreviewAction
	ID      string
	Address string
	Reason  string
	// A live binding check failed for an unconfirmed receipt. The address
	// stays blocked, but a later delete will check its binding again.
	RecheckBinding bool
	RetainState    bool
	RetainWhy      string
	Lost           []DestroyLostFIPPreview
}

// ObservedVMFloatingIP performs a read-only lookup for an existing floating or
// public IP attached to rec.VMID when local state lacks FloatingIPID and VMIP.
// Used to report a consistent "keep" preview decision for explicitly foreign
// addresses across all preview surfaces without authorizing automatic release.
func (e *Engine) ObservedVMFloatingIP(ctx context.Context, rec *state.DeploymentRecord, vm *provision.VM) (id, addr string) {
	if rec != nil {
		addr = rec.VMIP
	}
	if addr == "" && vm != nil {
		addr = firstNonEmpty(vm.FloatingIP, vm.PublicIP)
	}
	if addr != "" || rec == nil || rec.VMID == "" || e.Cloud == nil {
		return "", addr
	}
	pctx, cancel := context.WithTimeout(ctx, PreviewLookupTimeout)
	defer cancel()
	if e.Auth != nil {
		tok, err := e.Auth.Token(pctx)
		if err != nil {
			return "", ""
		}
		if ts, ok := e.Cloud.(interface{ SetToken(string) }); ok {
			ts.SetToken(tok.Value)
		}
	}
	if vm == nil {
		if fetched, err := e.Cloud.GetVM(pctx, rec.VMID); err == nil && fetched != nil {
			if a := firstNonEmpty(fetched.FloatingIP, fetched.PublicIP); a != "" {
				return "", a
			}
		}
	}
	if projectID := e.projectOf(rec); projectID != "" {
		if fips, err := e.Cloud.ListFloatingIPs(pctx, projectID); err == nil {
			for _, f := range fips {
				if f != nil && f.BoundTo(rec.VMID) && !f.OnNATGateway() && f.IPAddress != "" {
					return f.ID, f.IPAddress
				}
			}
		}
	}
	if detail, err := e.Cloud.GetVMDetail(pctx, rec.VMID); err == nil && detail != nil && (detail.ID == "" || detail.ID == rec.VMID) {
		for _, iface := range detail.Interfaces {
			if iface.FloatingIP != nil && iface.FloatingIP.IPAddress != "" {
				return iface.FloatingIP.ID, iface.FloatingIP.IPAddress
			}
		}
	}
	return "", ""
}

// PreviewDestroyFIP runs the same legacy-binding, provenance, and cloud card
// checks as destroy execution (without mutating rec or sf) so CLI text, CLI
// JSON, untargeted MCP, and targeted MCP previews stay aligned with execution.
func (e *Engine) PreviewDestroyFIP(ctx context.Context, sf *state.File, rec *state.DeploymentRecord, vm *provision.VM, explicitRelease bool, lost ...state.LostFloatingIP) DestroyFIPPreviewDecision {
	dec, workRec := e.previewDestroyPrimaryFIP(ctx, sf, rec, vm, explicitRelease, lost...)
	if len(lost) > 0 {
		lostRec := workRec
		if lostRec == nil {
			lostRec = rec
		}
		primaryKept := dec.Action == DestroyFIPKeep || dec.Action == DestroyFIPConflict
		lostItems, lostRetain, lostWhy := e.PreviewDestroyLostFIPs(ctx, lostRec, true, primaryKept, lost)
		dec.Lost = lostItems
		if lostRetain {
			dec.RetainState = true
			if dec.RetainWhy == "" {
				dec.RetainWhy = lostWhy
			}
		}
	}
	return dec
}

// PreviewDestroyLostFIPs evaluates each lost-create floating IP receipt of rec
// using the same identification, conflict, DeletingState(EffectiveState()), and
// ReleasableOrOf checks as floatingip.Release without mutating state.
func (e *Engine) PreviewDestroyLostFIPs(ctx context.Context, rec *state.DeploymentRecord, releaseIP, primaryKept bool, lost []state.LostFloatingIP) ([]DestroyLostFIPPreview, bool, string) {
	if len(lost) == 0 {
		return nil, false, ""
	}
	items := make([]DestroyLostFIPPreview, 0, len(lost))
	if !releaseIP {
		for _, m := range lost {
			items = append(items, DestroyLostFIPPreview{
				Name:        m.Name,
				ID:          m.ID,
				RequestedAt: m.RequestedAt,
				Action:      DestroyFIPKeep,
				Reason:      "release_ip=false",
				RetainState: true,
			})
		}
		return items, true, i18n.T("floating IP create receipt is kept for retry", "квитанция запроса floating IP сохраняется для повтора")
	}
	if e.Cloud == nil {
		for _, m := range lost {
			items = append(items, DestroyLostFIPPreview{
				Name:        m.Name,
				ID:          m.ID,
				RequestedAt: m.RequestedAt,
			})
		}
		return items, false, ""
	}

	pctx, cancel := context.WithTimeout(ctx, PreviewLookupTimeout)
	defer cancel()
	if e.Auth != nil {
		tok, err := e.Auth.Token(pctx)
		if err != nil {
			reason := i18n.T("floating IP state could not be verified — automatic release is blocked", "состояние floating IP не удалось проверить — автоматическое освобождение заблокировано")
			for _, m := range lost {
				items = append(items, DestroyLostFIPPreview{
					Name:        m.Name,
					ID:          m.ID,
					RequestedAt: m.RequestedAt,
					Action:      DestroyFIPConflict,
					Reason:      reason,
					RetainState: true,
				})
			}
			return items, true, i18n.T("floating IP create receipt could not be verified; the record is kept for retry", "квитанцию запроса floating IP не удалось проверить; запись сохраняется для повтора")
		}
		e.Cloud.SetToken(tok.Value)
	}

	var projectID, vmID, keep string
	if rec != nil {
		projectID = e.projectOf(rec)
		vmID = rec.VMID
		keep = rec.FloatingIPID
		if keep == "" && rec.FloatingIPConflict {
			keep = rec.PendingFloatingIPID
		}
	}
	if projectID == "" {
		projectID = e.Config.ProjectID
	}
	if projectID == "" {
		projectID = lost[0].ProjectID
	}

	var fips []*provision.FloatingIP
	var listErr error
	listed := false
	ensureList := func() ([]*provision.FloatingIP, error) {
		if !listed {
			fips, listErr = e.Cloud.ListFloatingIPs(pctx, projectID)
			listed = true
		}
		return fips, listErr
	}
	var keepCard *provision.FloatingIP
	var keepErr error
	keepChecked := false
	ensureKeepCard := func() (*provision.FloatingIP, error) {
		if keep == "" || keepChecked {
			return keepCard, keepErr
		}
		keepChecked = true
		list, lerr := ensureList()
		if lerr != nil {
			keepErr = lerr
			return nil, keepErr
		}
		for _, f := range list {
			if f != nil && f.ID == keep {
				keepCard = f
				return keepCard, nil
			}
		}
		card, gerr := e.readFloatingIPForCleanup(pctx, keep)
		if gerr != nil && !floatingip.ServiceNotFound(gerr) {
			keepErr = gerr
			return nil, keepErr
		}
		if card != nil && card.ID == keep {
			keepCard = card
		}
		return keepCard, nil
	}

	retainState := false
	for _, m := range lost {
		item := DestroyLostFIPPreview{
			Name:        m.Name,
			ID:          m.ID,
			RequestedAt: m.RequestedAt,
		}
		if m.Conflict {
			item.Action = DestroyFIPConflict
			item.Reason = i18n.T("conflicting or unconfirmed floating IP ownership — automatic release is blocked", "конфликт или неподтверждённая привязка floating IP — автоматическое освобождение заблокировано")
			item.RetainState = true
			retainState = true
			items = append(items, item)
			continue
		}
		targetID := m.ID
		var matchedByIdentity *provision.FloatingIP
		if targetID == "" {
			list, lerr := ensureList()
			if lerr != nil {
				item.Action = DestroyFIPConflict
				item.Reason = i18n.T("floating IP list could not be read — automatic release is blocked", "не удалось прочитать список floating IP — автоматическое освобождение заблокировано")
				item.RetainState = true
				retainState = true
				items = append(items, item)
				continue
			}
			matched := floatingip.MatchMark(list, m, nil)
			if matched == nil {
				item.Action = DestroyFIPConflict
				item.Reason = i18n.T("requested with no answer from the cloud; address could not be confirmed in the list — automatic release is blocked", "запрошен без ответа облака; адрес не удалось подтвердить в списке — автоматическое освобождение заблокировано")
				item.RetainState = true
				retainState = true
				items = append(items, item)
				continue
			}
			matchedByIdentity = matched
			targetID = matched.ID
			item.ID = targetID
			item.Address = matched.IPAddress
		} else {
			list, lerr := ensureList()
			if lerr != nil {
				item.Action = DestroyFIPConflict
				item.Reason = i18n.T("floating IP list could not be read — automatic release is blocked", "не удалось прочитать список floating IP — автоматическое освобождение заблокировано")
				item.RetainState = true
				retainState = true
				items = append(items, item)
				continue
			}
			if keep != "" && keep != targetID {
				kc, kerr := ensureKeepCard()
				if kerr != nil {
					item.Action = DestroyFIPConflict
					item.Reason = i18n.T("floating IP state could not be verified — automatic release is blocked", "состояние floating IP не удалось проверить — автоматическое освобождение заблокировано")
					item.RetainState = true
					retainState = true
					items = append(items, item)
					continue
				}
				if kc != nil && floatingip.ReceiptConflict(list, kc, []state.LostFloatingIP{m}, projectID) {
					item.Action = DestroyFIPConflict
					item.Reason = i18n.T("cloud address ID conflicts with the receipt — automatic release is blocked", "ID адреса в облаке расходится с квитанцией — автоматическое освобождение заблокировано")
					item.RetainState = true
					retainState = true
					items = append(items, item)
					continue
				}
			}
			if slices.ContainsFunc(list, func(f *provision.FloatingIP) bool {
				if f == nil || f.ID == "" || f.ID == targetID {
					return false
				}
				if m.Attempt != "" && f.Description == m.Attempt {
					return true
				}
				return f.Name == m.Name && ((vmID != "" && f.BoundTo(vmID)) || (keep != "" && f.ID == keep))
			}) {
				item.Action = DestroyFIPConflict
				item.Reason = i18n.T("cloud address ID conflicts with the receipt — automatic release is blocked", "ID адреса в облаке расходится с квитанцией — автоматическое освобождение заблокировано")
				item.RetainState = true
				retainState = true
				items = append(items, item)
				continue
			}
		}

		f, gerr := e.readFloatingIPForCleanup(pctx, targetID)
		if floatingip.ServiceNotFound(gerr) {
			if matchedByIdentity != nil && !floatingip.FreeOrOf(vmID)(*matchedByIdentity) {
				item.Action = DestroyFIPConflict
				item.Reason = i18n.T("could not confirm floating IP is free or belongs to this VM — automatic release is blocked", "не удалось подтвердить, что floating IP свободен или принадлежит этой ВМ — автоматическое освобождение заблокировано")
				item.RetainState = true
				retainState = true
				items = append(items, item)
				continue
			}
			item.Action = DestroyFIPAlreadyGone
			item.Reason = i18n.T("already absent in the cloud", "уже отсутствует в облаке")
			items = append(items, item)
			continue
		}
		if gerr != nil || f == nil || f.ID != targetID {
			item.Action = DestroyFIPConflict
			item.Reason = i18n.T("floating IP state could not be verified — automatic release is blocked", "состояние floating IP не удалось проверить — автоматическое освобождение заблокировано")
			item.RetainState = true
			retainState = true
			items = append(items, item)
			continue
		}
		if f.IPAddress != "" {
			item.Address = f.IPAddress
		}
		if f.OnNATGateway() || fipIsDeleting(f) || !floatingip.ReleasableOrOf(vmID)(*f) {
			reason := i18n.T("could not confirm floating IP is free or belongs to this VM — automatic release is blocked", "не удалось подтвердить, что floating IP свободен или принадлежит этой ВМ — автоматическое освобождение заблокировано")
			switch {
			case f.OnNATGateway():
				reason = i18n.T("it belongs to a NAT gateway — automatic release is blocked", "он принадлежит NAT-шлюзу — автоматическое освобождение заблокировано")
			case fipIsDeleting(f):
				reason = i18n.T("floating IP is currently deleting — release cannot be confirmed yet", "floating IP сейчас удаляется — освобождение пока нельзя подтвердить")
			case f.Bound() && !f.BoundTo(vmID):
				reason = i18n.T("attached to another VM — automatic release is blocked", "привязан к другой ВМ — автоматическое освобождение заблокировано")
			}
			item.Action = DestroyFIPConflict
			item.Reason = reason
			item.RetainState = true
			retainState = true
			items = append(items, item)
			continue
		}
		if targetID == keep && primaryKept {
			item.Action = DestroyFIPConflict
			item.Reason = i18n.T("floating IP is kept and its create receipt cannot be closed automatically", "floating IP сохранён, и его квитанцию нельзя закрыть автоматически")
			item.RetainState = true
			retainState = true
			items = append(items, item)
			continue
		}
		item.Action = DestroyFIPRelease
		item.Reason = i18n.T("requested with no answer from the cloud", "запрошен без ответа облака")
		items = append(items, item)
	}
	var retainWhy string
	if retainState {
		retainWhy = i18n.T("floating IP create receipt cannot be cleared automatically; the record is kept for retry", "квитанцию запроса floating IP нельзя закрыть автоматически; запись сохраняется для повтора")
	}
	return items, retainState, retainWhy
}

func (e *Engine) previewDestroyPrimaryFIP(ctx context.Context, sf *state.File, rec *state.DeploymentRecord, vm *provision.VM, explicitRelease bool, lost ...state.LostFloatingIP) (DestroyFIPPreviewDecision, *state.DeploymentRecord) {
	if rec == nil {
		return DestroyFIPPreviewDecision{}, nil
	}
	if rec.ExplicitForeignFloatingIP() && rec.FloatingIPID == "" && !explicitRelease {
		fipID, addr := e.ObservedVMFloatingIP(ctx, rec, vm)
		if addr == "" {
			return DestroyFIPPreviewDecision{}, rec
		}
		return DestroyFIPPreviewDecision{
			Action:  DestroyFIPKeep,
			ID:      fipID,
			Address: addr,
			Reason:  i18n.T("evo did not make it", "его создал не evo"),
		}, rec
	}
	if rec.FloatingIPConflict {
		return DestroyFIPPreviewDecision{
			Action:      DestroyFIPConflict,
			ID:          firstNonEmpty(rec.FloatingIPID, rec.PendingFloatingIPID),
			Address:     rec.VMIP,
			Reason:      i18n.T("conflicting evidence — automatic release is blocked", "данные об адресе расходятся — автоматическое освобождение заблокировано"),
			RetainState: true,
			RetainWhy:   i18n.T("floating IP conflict blocks automatic release; the record is kept for retry", "конфликт floating IP блокирует автоматическое освобождение; запись сохраняется для повтора"),
		}, rec
	}
	if rec.FloatingIPID == "" && rec.VMID == "" && rec.VMIP == "" && !rec.LegacyFloatingIPPending {
		return DestroyFIPPreviewDecision{}, rec
	}
	if e.Cloud == nil {
		if rec.VMIP == "" && rec.FloatingIPID == "" {
			return DestroyFIPPreviewDecision{}, rec
		}
		return DestroyFIPPreviewDecision{
			Action:  DestroyFIPRelease,
			ID:      rec.FloatingIPID,
			Address: rec.VMIP,
		}, rec
	}

	pctx, cancel := context.WithTimeout(ctx, PreviewLookupTimeout)
	defer cancel()
	if e.Auth != nil {
		tok, err := e.Auth.Token(pctx)
		if err != nil {
			if rec.FloatingIPID == "" && rec.VMIP == "" {
				return DestroyFIPPreviewDecision{}, rec
			}
			return DestroyFIPPreviewDecision{
				Action:      DestroyFIPConflict,
				ID:          rec.FloatingIPID,
				Address:     rec.VMIP,
				Reason:      i18n.T("floating IP ownership could not be verified — automatic release is blocked", "принадлежность floating IP не удалось проверить — автоматическое освобождение заблокировано"),
				RetainState: true,
				RetainWhy:   i18n.T("floating IP ownership could not be verified; the record is kept for retry", "принадлежность floating IP не удалось проверить; запись сохраняется для повтора"),
			}, rec
		}
		e.Cloud.SetToken(tok.Value)
	}

	workRec, lerr := e.PrepareDestroyFIPRecord(pctx, rec, vm, lost...)
	if lerr != nil {
		return DestroyFIPPreviewDecision{
			Action:      DestroyFIPConflict,
			ID:          workRec.FloatingIPID,
			Address:     workRec.VMIP,
			Reason:      i18n.T("floating IP binding could not be verified — automatic release is blocked", "не удалось подтвердить привязку floating IP — автоматическое освобождение заблокировано"),
			RetainState: true,
			RetainWhy:   i18n.T("floating IP binding could not be verified; the record is kept for retry", "привязку floating IP не удалось подтвердить; запись сохраняется для повтора"),
		}, &workRec
	}
	if workRec.FloatingIPID == "" {
		if !explicitRelease {
			if addr := observedVMFloatingAddress(&workRec, vm); addr != "" {
				return DestroyFIPPreviewDecision{
					Action:  DestroyFIPKeep,
					Address: addr,
					Reason:  i18n.T("evo did not make it", "его создал не evo"),
				}, &workRec
			}
		}
		return DestroyFIPPreviewDecision{}, &workRec
	}

	keepExternal, keptWhy, provErr := e.CheckRecordedFIPProvenance(pctx, &workRec, explicitRelease, lost...)
	if provErr != nil {
		if workRec.FloatingIPConflict {
			return DestroyFIPPreviewDecision{
				Action:      DestroyFIPConflict,
				ID:          workRec.FloatingIPID,
				Address:     workRec.VMIP,
				Reason:      i18n.T("conflicting evidence — automatic release is blocked", "данные об адресе расходятся — автоматическое освобождение заблокировано"),
				RetainState: true,
				RetainWhy:   i18n.T("floating IP conflict blocks automatic release; the record is kept for retry", "конфликт floating IP блокирует автоматическое освобождение; запись сохраняется для повтора"),
			}, &workRec
		}
		return DestroyFIPPreviewDecision{
			Action:      DestroyFIPConflict,
			ID:          workRec.FloatingIPID,
			Address:     workRec.VMIP,
			Reason:      i18n.T("evo ownership could not be verified — automatic release is blocked", "не удалось подтвердить принадлежность evo — автоматическое освобождение заблокировано"),
			RetainState: true,
			RetainWhy:   i18n.T("floating IP ownership could not be verified; the record is kept for retry", "принадлежность floating IP не удалось подтвердить; запись сохраняется для повтора"),
		}, &workRec
	}
	if keepExternal {
		if keptWhy == "" {
			return DestroyFIPPreviewDecision{
				Action:  DestroyFIPAlreadyGone,
				ID:      workRec.FloatingIPID,
				Address: workRec.VMIP,
				Reason:  i18n.T("already absent in the cloud", "уже отсутствует в облаке"),
			}, &workRec
		}
		return DestroyFIPPreviewDecision{
			Action:  DestroyFIPKeep,
			ID:      workRec.FloatingIPID,
			Address: workRec.VMIP,
			Reason:  keptWhy,
		}, &workRec
	}

	// Execution calls releaseFloatingIP, which verifies the current cloud card
	// before DELETE: 404 means already absent, while NAT gateway / deleting /
	// foreign VM attachment / incomplete unconfirmed card / read failure keep
	// the address and retain the deployment record for retry.
	fip, rerr := e.readFloatingIPForCleanup(pctx, workRec.FloatingIPID)
	if floatingip.ServiceNotFound(rerr) {
		return DestroyFIPPreviewDecision{
			Action:  DestroyFIPAlreadyGone,
			ID:      workRec.FloatingIPID,
			Address: workRec.VMIP,
			Reason:  i18n.T("already absent in the cloud", "уже отсутствует в облаке"),
		}, &workRec
	}
	if rerr != nil || fip == nil || fip.ID != workRec.FloatingIPID {
		return DestroyFIPPreviewDecision{
			Action:      DestroyFIPConflict,
			ID:          workRec.FloatingIPID,
			Address:     workRec.VMIP,
			Reason:      i18n.T("floating IP state could not be verified — automatic release is blocked", "состояние floating IP не удалось проверить — автоматическое освобождение заблокировано"),
			RetainState: true,
			RetainWhy:   i18n.T("floating IP state could not be verified; the record is kept for retry", "состояние floating IP не удалось проверить; запись сохраняется для повтора"),
		}, &workRec
	}
	ownedOrFree := floatingip.ReleasableOrOf(workRec.VMID)(*fip)
	if workRec.NeedsFIPReleaseCheck() {
		ownedOrFree = unconfirmedFIPDeletable(fip, &workRec, e.PrimaryInterfaceIDForCleanup(pctx, workRec.VMID))
	}
	cardConflict, conflictReason := fipCardConflictsWithRecord(fip, &workRec)
	if fip.OnNATGateway() || fipIsDeleting(fip) || !ownedOrFree || cardConflict {
		reason := i18n.T("floating IP state blocks automatic release", "состояние floating IP блокирует автоматическое освобождение")
		switch {
		case fip.OnNATGateway():
			reason = i18n.T("it belongs to a NAT gateway — automatic release is blocked", "он принадлежит NAT-шлюзу — автоматическое освобождение заблокировано")
		case fipIsDeleting(fip):
			reason = i18n.T("floating IP is currently deleting — release cannot be confirmed yet", "floating IP сейчас удаляется — освобождение пока нельзя подтвердить")
		case cardConflict:
			reason = conflictReason
		case fip.Bound() && !fip.BoundTo(workRec.VMID):
			reason = i18n.T("attached to another VM — automatic release is blocked", "привязан к другой ВМ — автоматическое освобождение заблокировано")
		}
		return DestroyFIPPreviewDecision{
			Action:         DestroyFIPConflict,
			ID:             workRec.FloatingIPID,
			Address:        firstNonEmpty(workRec.VMIP, fip.IPAddress),
			Reason:         reason,
			RecheckBinding: workRec.NeedsFIPReleaseCheck() && !fip.OnNATGateway() && !fipIsDeleting(fip),
			RetainState:    true,
			RetainWhy:      i18n.T("floating IP cannot be released automatically; the record is kept for retry", "floating IP нельзя освободить автоматически; запись сохраняется для повтора"),
		}, &workRec
	}
	return DestroyFIPPreviewDecision{
		Action:  DestroyFIPRelease,
		ID:      workRec.FloatingIPID,
		Address: firstNonEmpty(workRec.VMIP, fip.IPAddress),
	}, &workRec
}

// CheckRecordedFIPProvenance verifies both receipt consistency and evo
// ownership provenance for rec.FloatingIPID before an automatic DELETE.
// When explicitRelease is false and rec.FloatingIPOwned is not set (older
// state written before provenance tracking), it reads the floating IP card
// and refuses default DELETE when provenance cannot be confirmed as evo-owned.
func (e *Engine) CheckRecordedFIPProvenance(ctx context.Context, rec *state.DeploymentRecord, explicitRelease bool, lost ...state.LostFloatingIP) (keepExternal bool, keptWhy string, err error) {
	if rec == nil || (rec.FloatingIPID == "" && !rec.FloatingIPConflict) {
		return false, "", nil
	}
	if rec.FloatingIPConflict {
		return false, "", clerrors.Wrap(clerrors.CodeAPIError,
			i18n.T("Conflicting evidence for the deployment's floating IP: previously recorded cloud card data contradicted this deployment record. Automatic release is blocked and the receipt was kept.",
				"Обнаружен конфликт для floating IP развёртывания: ранее данные карточки floating IP в облаке противоречили записи развёртывания. Автоматическое освобождение заблокировано, квитанция сохранена."),
			i18n.T("Verify the floating IP ID, address, state, and current attachment in the Cloud.ru console before deciding whether to release it manually.",
				"Проверьте ID, адрес, состояние и текущую привязку floating IP в консоли Cloud.ru перед решением об освобождении вручную."),
			errFloatingIPReleaseUnconfirmed)
	}
	if err := e.CheckRecordedFIPReceiptConflict(ctx, rec, lost...); err != nil {
		return false, "", err
	}
	if explicitRelease || rec.FloatingIPOwned {
		return false, "", nil
	}
	requireProvenance := requireFIPProvenance(rec)
	card, gerr := e.Cloud.GetFloatingIP(ctx, rec.FloatingIPID)
	if refusedToken(gerr) && ctx.Err() == nil {
		e.refreshTokenForRetry(ctx)
		card, gerr = e.Cloud.GetFloatingIP(ctx, rec.FloatingIPID)
	}
	if gerr != nil {
		if floatingip.ServiceNotFound(gerr) {
			return true, "", nil
		}
		if !requireProvenance {
			return false, "", nil
		}
		return false, "", clerrors.Wrap(clerrors.CodeAPIError,
			i18n.T("Could not verify floating IP ownership before release. The address was kept.",
				"Не удалось подтвердить принадлежность floating IP перед освобождением. Адрес сохранён."),
			"", errFloatingIPReleaseUnconfirmed)
	}
	if card == nil || card.ID != rec.FloatingIPID {
		if !requireProvenance {
			return false, "", nil
		}
		return false, "", clerrors.Wrap(clerrors.CodeAPIError,
			i18n.T("Could not verify floating IP ownership before release. The address was kept.",
				"Не удалось подтвердить принадлежность floating IP перед освобождением. Адрес сохранён."),
			"", errFloatingIPReleaseUnconfirmed)
	}
	// A plan may name an existing address without proving ownership or
	// attachment. Keep that unresolved receipt for review on cleanup, even
	// if the cloud now reports the address as available.
	if rec.Source == state.SourceDeployApply && rec.NeedsFIPReleaseCheck() {
		return false, "", unconfirmedFloatingIP(ctx, rec.FloatingIPID, rec.ExpectedPublicIP())
	}
	if card.OnNATGateway() {
		return true, i18n.T("it belongs to a NAT gateway", "он принадлежит NAT-шлюзу"), nil
	}
	if conflict, reason := fipCardConflictsWithRecord(card, rec); conflict {
		rec.FloatingIPConflict = true
		return false, "", clerrors.Wrap(clerrors.CodeAPIError, reason, "", errFloatingIPReleaseUnconfirmed)
	}
	if rec.ExplicitForeignFloatingIP() {
		return true, i18n.T("evo ownership is not confirmed", "принадлежность evo не подтверждена"), nil
	}
	if !rec.FloatingIPUnconfirmed && provision.IsRecordedEvoFIPOf(card.Name, rec.VMID, rec.VMName) {
		return false, "", nil
	}
	if len(lost) > 0 {
		projectID := e.projectOf(rec)
		if fips, lerr := e.Cloud.ListFloatingIPs(ctx, projectID); lerr == nil {
			if floatingip.ConfirmedByReceipt(fips, card, lost, projectID, floatingip.FreeOrOf(rec.VMID)) {
				return false, "", nil
			}
		}
	}
	// Unconfirmed addresses with incomplete or conflicting evidence need
	// a retry even when the receipt cannot prove who created the address.
	if rec.FloatingIPUnconfirmed && (card.IPAddress == "" ||
		rec.ExpectedVMIP != "" && card.IPAddress != rec.ExpectedVMIP ||
		rec.VMIP != "" && card.IPAddress != rec.VMIP ||
		!card.Available() && !isConfirmedFIPState(card.EffectiveState())) {
		return false, "", unconfirmedFloatingIP(ctx, rec.FloatingIPID, rec.ExpectedPublicIP())
	}
	if card.Name != "" || requireProvenance {
		return true, i18n.T("evo ownership is not confirmed", "принадлежность evo не подтверждена"), nil
	}
	return false, "", nil
}

// CheckRecordedFIPReceiptConflict verifies that no local lost-create receipt
// for rec contradicts or leaves rec.FloatingIPID ambiguous. When receipts
// exist for the VM and the cloud list or address card cannot be verified, it
// fails closed rather than authorizing an automatic DELETE.
func (e *Engine) CheckRecordedFIPReceiptConflict(ctx context.Context, rec *state.DeploymentRecord, lost ...state.LostFloatingIP) error {
	if rec == nil || rec.FloatingIPID == "" || len(lost) == 0 {
		return nil
	}
	projectID := e.projectOf(rec)
	hasProjectReceipt := false
	for _, m := range lost {
		if projectID == "" || m.ProjectID == projectID {
			hasProjectReceipt = true
			break
		}
	}
	if !hasProjectReceipt {
		return nil
	}
	fips, err := e.Cloud.ListFloatingIPs(ctx, projectID)
	if err != nil {
		return clerrors.Wrap(clerrors.CodeAPIError,
			i18n.T("Could not verify floating IP receipts before release. The address and receipt were kept.",
				"Не удалось сверить квитанции floating IP перед освобождением. Адрес и квитанция сохранены."),
			"", errFloatingIPReleaseUnconfirmed)
	}
	var target *provision.FloatingIP
	for _, f := range fips {
		if f != nil && f.ID == rec.FloatingIPID {
			target = f
			break
		}
	}
	if target == nil {
		card, gerr := e.Cloud.GetFloatingIP(ctx, rec.FloatingIPID)
		if gerr != nil {
			if floatingip.ServiceNotFound(gerr) {
				return nil
			}
			return clerrors.Wrap(clerrors.CodeAPIError,
				i18n.T("Could not verify floating IP receipts before release. The address and receipt were kept.",
					"Не удалось сверить квитанции floating IP перед освобождением. Адрес и квитанция сохранены."),
				"", errFloatingIPReleaseUnconfirmed)
		}
		if card != nil && card.ID == rec.FloatingIPID {
			target = card
		}
	}
	if target != nil && floatingip.ReceiptConflict(fips, target, lost, projectID) {
		return clerrors.Wrap(clerrors.CodeAPIError,
			i18n.T("Conflicting evidence for the deployment's floating IP. The receipt was kept.",
				"Данные об адресе развёртывания расходятся. Квитанция сохранена."),
			"", errFloatingIPReleaseUnconfirmed)
	}
	return nil
}

// RecordLegacyFloatingIP resolves an old receipt before the VM is deleted.
// A matching name or recorded address selects candidates. Only the current
// VM binding proves which ID can be released. An empty list cannot retire
// a receipt for a previously recorded external address or ambiguous candidate.
func (e *Engine) RecordLegacyFloatingIP(ctx context.Context, rec *state.DeploymentRecord, vm *provision.VM, lost ...state.LostFloatingIP) error {
	if rec.FloatingIPID != "" {
		return e.CheckRecordedFIPReceiptConflict(ctx, rec, lost...)
	}
	if rec.ExplicitForeignFloatingIP() || rec.VMID == "" && rec.VMIP == "" && !rec.LegacyFloatingIPPending {
		return nil
	}
	if rec.Source == state.SourceDeployApply && rec.VMIP == "" && !rec.LegacyFloatingIPPending && len(lost) == 0 && len(rec.FloatingIPResolutions) == 0 {
		return nil
	}
	fips, err := e.Cloud.ListFloatingIPs(ctx, e.projectOf(rec))
	if err != nil {
		return clerrors.Wrap(clerrors.CodeAPIError,
			i18n.T("Could not check the recorded floating IP. It may still be billed.",
				"Не удалось проверить записанный floating IP. Он может оставаться платным."), "", errFloatingIPReleaseUnconfirmed)
	}
	resolution := legacyIPResolution(e.projectOf(rec), rec)
	proved, matched, ambiguous := legacyBinding(e.projectOf(rec), rec, vm, fips, lost, resolution)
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
		vmName := rec.VMName
		if vmName == "" && vm != nil && rec.VMID != "" && vm.ID == rec.VMID {
			vmName = vm.Name
		}
		if (!rec.FloatingIPUnconfirmed && provision.IsEvoFIPOf(proved.Name, rec.VMID, vmName)) ||
			floatingip.ConfirmedByReceipt(fips, proved, lost, e.projectOf(rec), floatingip.FreeOrOf(rec.VMID)) {
			rec.FloatingIPOwned = true
		}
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

func legacyBinding(projectID string, rec *state.DeploymentRecord, vm *provision.VM, fips []*provision.FloatingIP, lost []state.LostFloatingIP, resolution *state.FloatingIPResolution) (proved *provision.FloatingIP, matched, ambiguous bool) {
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
		if !fromDecision && !(rec.VMIP != "" && f.IPAddress == rec.VMIP) && !provision.IsEvoFIPOf(f.Name, rec.VMID, vmName) {
			continue
		}
		// A name-only candidate of an explicitly tracked create belongs to
		// that receipt. Counting its unbound namesake once again here
		// would manufacture a second receipt after reconciliation.
		if rec.VMIP != "" || !nameOfLostRequest(rec, lost, f.Name) {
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
		if floatingip.ReceiptConflict(fips, f, lost, projectID) {
			return nil, true, true
		}
		if proved != nil && proved.ID != f.ID {
			return nil, matched, true
		}
		proved = f
	}
	return proved, matched, false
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

// PrimaryInterfaceIDForCleanup reads the VM's explicit single primary interface
// ID while the VM still exists so unconfirmed floating IP cleanup can verify
// interface ownership after VM deletion. Returns "" if unreadable or ambiguous.
func (e *Engine) PrimaryInterfaceIDForCleanup(ctx context.Context, vmID string) string {
	if e == nil || e.Cloud == nil || strings.TrimSpace(vmID) == "" {
		return ""
	}
	detail, err := e.Cloud.GetVMDetail(ctx, vmID)
	if err != nil || detail == nil || floatingip.ValidateVMDetail(detail, vmID) != nil {
		return ""
	}
	if detail.PrimaryInterfaceCount() != 1 {
		return ""
	}
	primary := detail.ExplicitPrimaryInterface()
	if primary == nil {
		return ""
	}
	return strings.TrimSpace(primary.ID)
}

type blockFIPDeleteKey struct{}

// WithBlockFIPDelete marks ctx so releaseFloatingIP still runs all read-only
// conflict/deleting verification checks (preserving exact status and warnings)
// but refuses to send DELETE /floating-ips when release was not approved in
// the preview.
func WithBlockFIPDelete(ctx context.Context) context.Context {
	return context.WithValue(ctx, blockFIPDeleteKey{}, true)
}

func blockFIPDelete(ctx context.Context) bool {
	v, _ := ctx.Value(blockFIPDeleteKey{}).(bool)
	return v
}

// releaseFloatingIP releases only a recorded or verified ID.
func (e *Engine) releaseFloatingIP(ctx context.Context, rec *state.DeploymentRecord, primaryIfaceID ...string) error {
	projectID, fipID := e.projectOf(rec), rec.FloatingIPID
	if fipID == "" {
		return nil
	}
	if rec.FloatingIPConflict {
		return clerrors.Wrap(clerrors.CodeAPIError,
			i18n.T("Conflicting evidence for the deployment's floating IP: automatic release is blocked and the receipt was kept.",
				"Обнаружен конфликт для floating IP развёртывания: автоматическое освобождение заблокировано, квитанция сохранена."),
			"", errFloatingIPReleaseUnconfirmed)
	}
	ifaceID := ""
	if len(primaryIfaceID) > 0 {
		ifaceID = strings.TrimSpace(primaryIfaceID[0])
	}
	t := e.timings()
	var lastErr error
	for attempt := 0; attempt < fipReleaseAttempts; attempt++ {
		// Always read a fresh cloud card by ID and verify exact ID, current
		// state, VM attachment, address, and NAT gateway before every DELETE
		// attempt (including attempt 0, after DELETE VM has completed).
		fip, err := e.readFloatingIPForCleanup(ctx, fipID)
		if floatingip.ServiceNotFound(err) {
			e.Printer.StepDone(i18n.T("Floating IP already released", "Floating IP уже освобождён"))
			return nil
		}
		ownedOrFree := fip != nil && floatingip.ReleasableOrOf(rec.VMID)(*fip)
		if rec.NeedsFIPReleaseCheck() {
			// An unconfirmed floating IP requires a complete,
			// self-consistent cloud card: explicitly "available" with no
			// VM/interface/NAT references, or structurally bound to this
			// exact VM.
			ownedOrFree = unconfirmedFIPDeletable(fip, rec, ifaceID)
		}
		var cardConflict bool
		if rec.Status == "destroying" {
			cardConflict, _ = fipCardConflictsWithRecord(fip, rec)
		} else {
			cardConflict, _ = fipPreDeleteCardConflict(fip, rec)
		}
		if cardConflict {
			rec.FloatingIPConflict = true
		}
		if !cardConflict && err == nil && fip != nil && fip.ID == fipID && fipIsDeleting(fip) {
			return unconfirmedDeletingFloatingIP(ctx, fipID, rec.VMIP)
		}
		if err != nil || fip == nil || fip.ID != fipID || fip.OnNATGateway() || !ownedOrFree || cardConflict {
			return unconfirmedFloatingIP(ctx, fipID, rec.ExpectedPublicIP())
		}
		if blockFIPDelete(ctx) {
			return clerrors.Wrap(clerrors.CodeConfirmationRequired,
				i18n.T("floating IP release was not approved in the preview (review the updated preview and confirm again)",
					"освобождение floating IP не было одобрено в превью (проверьте обновлённое превью и подтвердите снова)"),
				"", errFloatingIPReleaseUnconfirmed)
		}
		err = e.Cloud.DeleteFloatingIP(httpretry.Once(ctx), fipID, projectID)
		if err == nil || floatingip.NotFound(err) || clerrors.Reason(err) == clerrors.CodeAPIUnreachable {
			return e.confirmFloatingIPReleased(ctx, fipID, rec.VMIP, err != nil)
		}
		lastErr = err
		if ctx.Err() != nil {
			return ctx.Err()
		}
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

type floatingIPDeletingErr struct{}

func (floatingIPDeletingErr) Error() string {
	return i18n.T("floating IP is deleting", "floating IP удаляется")
}

var (
	errFloatingIPReleaseUnconfirmed       = i18n.Err("floating IP release not confirmed", "освобождение floating IP не подтверждено")
	errFloatingIPDeleting           error = floatingIPDeletingErr{}
)

// IsFloatingIPDeleting reports whether err indicates that the floating IP card
// is already in a cloud deleting state (such as deleting or ERASING) and was
// held without sending another DELETE.
func IsFloatingIPDeleting(err error) bool {
	return stderrors.Is(err, errFloatingIPDeleting)
}

// CheckFIPCardConflictBeforeDelete checks the recorded floating IP cloud card
// before DELETE VM strictly as a prohibition (or already-absent confirmation):
// a pre-existing conflict (such as NAT gateway ownership, foreign VM or
// interface binding even on an available card, status=in_use/active without
// confirmed structural VM binding, or an address mismatch) is captured and
// persisted in state.json before VM deletion can transition the card to
// available. Callers must persist rec before sending DELETE VM, and
// releaseFloatingIP always reads a fresh card after DELETE VM before any
// DELETE FIP attempt.
func (e *Engine) CheckFIPCardConflictBeforeDelete(ctx context.Context, rec *state.DeploymentRecord) (alreadyGone bool, err error) {
	if rec == nil || rec.FloatingIPID == "" || rec.FloatingIPConflict || e.Cloud == nil {
		return false, nil
	}
	fip, err := e.readFloatingIPForCleanup(ctx, rec.FloatingIPID)
	if floatingip.ServiceNotFound(err) {
		return true, nil
	}
	if err != nil || fip == nil || fip.ID != rec.FloatingIPID {
		return false, nil
	}
	if conflict, reason := fipPreDeleteCardConflict(fip, rec); conflict {
		rec.FloatingIPConflict = true
		return false, clerrors.Wrap(clerrors.CodeAPIError, reason, "", errFloatingIPReleaseUnconfirmed)
	}
	return false, nil
}

// CheckLostFIPsBeforeDelete inspects each linked LostFloatingIP receipt before
// DELETE VM strictly as a prohibition: if a receipt already shows a blocking
// condition (such as status=in_use/active without confirmed binding to vmID,
// binding to another VM or interface without VM, NAT gateway, or ID conflict)
// that made preview promise "keep", the receipt is marked Conflict=true in sf
// before VM deletion can transition the card to available. Callers must persist
// sf before sending DELETE VM, and floatingip.ReleaseMarks still reads a fresh
// card before any DELETE FIP attempt.
func (e *Engine) CheckLostFIPsBeforeDelete(ctx context.Context, sf *state.File, projectID, vmID, keep string, lost []state.LostFloatingIP) (changed bool) {
	if sf == nil || len(lost) == 0 || e.Cloud == nil {
		return false
	}
	list, listErr := e.Cloud.ListFloatingIPs(ctx, projectID)
	if refusedToken(listErr) && ctx.Err() == nil {
		e.refreshTokenForRetry(ctx)
		list, listErr = e.Cloud.ListFloatingIPs(ctx, projectID)
	}
	var keepCard *provision.FloatingIP
	var keepChecked bool
	ensureKeepCard := func() *provision.FloatingIP {
		if keep == "" || keepChecked {
			return keepCard
		}
		keepChecked = true
		if listErr == nil {
			for _, f := range list {
				if f != nil && f.ID == keep {
					keepCard = f
					return keepCard
				}
			}
		}
		if card, gerr := e.readFloatingIPForCleanup(ctx, keep); gerr == nil && card != nil && card.ID == keep {
			keepCard = card
		}
		return keepCard
	}
	markConflict := func(m state.LostFloatingIP) {
		if m.Conflict {
			return
		}
		m.Conflict = true
		floatingip.Note(sf, m)
		changed = true
	}
	cardBlockedBeforeDelete := func(card *provision.FloatingIP) bool {
		if card == nil {
			return false
		}
		deletingOurs := fipIsDeleting(card) && !card.OnNATGateway() && (card.BoundVMID() == "" || (vmID != "" && card.BoundVMID() == vmID))
		return card.OnNATGateway() || (!deletingOurs && !floatingip.ReleasableOrOf(vmID)(*card))
	}
	for _, m := range lost {
		if m.Conflict {
			continue
		}
		targetID := m.ID
		var listCard *provision.FloatingIP
		if targetID == "" {
			if listErr != nil {
				continue
			}
			matched := floatingip.MatchMark(list, m, nil)
			if matched == nil {
				continue
			}
			targetID = matched.ID
			listCard = matched
		} else if listErr == nil {
			if keep != "" && keep != m.ID {
				if kc := ensureKeepCard(); kc != nil && floatingip.ReceiptConflict(list, kc, []state.LostFloatingIP{m}, projectID) {
					markConflict(m)
					continue
				}
			}
			if slices.ContainsFunc(list, func(f *provision.FloatingIP) bool {
				if f == nil || f.ID == "" || f.ID == m.ID {
					return false
				}
				if m.Attempt != "" && f.Description == m.Attempt {
					return true
				}
				return f.Name == m.Name && ((vmID != "" && f.BoundTo(vmID)) || (keep != "" && f.ID == keep))
			}) {
				markConflict(m)
				continue
			}
			for _, f := range list {
				if f != nil && f.ID == m.ID {
					listCard = f
					break
				}
			}
		}
		fresh, gerr := e.readFloatingIPForCleanup(ctx, targetID)
		if floatingip.ServiceNotFound(gerr) {
			if m.ID == "" && listCard != nil && cardBlockedBeforeDelete(listCard) {
				markConflict(m)
			}
			continue
		}
		if gerr == nil && fresh != nil && fresh.ID == targetID {
			if cardBlockedBeforeDelete(fresh) {
				markConflict(m)
			}
			continue
		}
		if listCard != nil && cardBlockedBeforeDelete(listCard) {
			markConflict(m)
		}
	}
	return changed
}

func (e *Engine) refreshTokenForRetry(ctx context.Context) {
	if e.Auth == nil {
		return
	}
	if tok, err := e.Auth.Token(ctx); err == nil {
		if ts, ok := e.Cloud.(interface{ SetToken(string) }); ok {
			ts.SetToken(tok.Value)
		}
	}
}

func (e *Engine) readFloatingIPForCleanup(ctx context.Context, id string) (*provision.FloatingIP, error) {
	fip, err := provision.ReadFloatingIPForCleanup(ctx, e.Cloud, id)
	if refusedToken(err) && ctx.Err() == nil {
		e.refreshTokenForRetry(ctx)
		fip, err = provision.ReadFloatingIPForCleanup(ctx, e.Cloud, id)
	}
	return fip, err
}

// PrepareDestroyFIPRecord runs legacy floating IP resolution on a copy of rec
// without mutating rec.VMIP beforehand (preserving legacy receipt identity and
// ensuring preview and execution make identical legacy retention decisions),
// then fills VMIP from vm — or from GetVM by ID when vm is nil or lacks both
// FloatingIP and PublicIP — once FloatingIPID is known. An unconfirmed binding
// must never use a live VM address as local proof for an available floating IP.
// Callers must verify VM project membership before calling.
func (e *Engine) PrepareDestroyFIPRecord(ctx context.Context, rec *state.DeploymentRecord, vm *provision.VM, lost ...state.LostFloatingIP) (state.DeploymentRecord, error) {
	work := *rec
	work.FloatingIPResolutions = slices.Clone(rec.FloatingIPResolutions)
	err := e.RecordLegacyFloatingIP(ctx, &work, vm, lost...)
	if work.FloatingIPID != "" && work.VMIP == "" && !work.NeedsFIPReleaseCheck() {
		addr := observedVMIP(&work, vm)
		if addr == "" && work.VMID != "" && e.Cloud != nil && (vm == nil || (vm.FloatingIP == "" && vm.PublicIP == "")) {
			fetched, gerr := e.Cloud.GetVM(ctx, work.VMID)
			if refusedToken(gerr) && ctx.Err() == nil {
				e.refreshTokenForRetry(ctx)
				fetched, gerr = e.Cloud.GetVM(ctx, work.VMID)
			}
			if gerr == nil && fetched != nil {
				addr = observedVMIP(&work, fetched)
			}
		}
		if addr != "" {
			work.VMIP = addr
		}
	}
	return work, err
}

func observedVMIP(rec *state.DeploymentRecord, vm *provision.VM) string {
	if rec == nil || vm == nil || (vm.ID != "" && rec.VMID != "" && vm.ID != rec.VMID) {
		return ""
	}
	return firstNonEmpty(vm.FloatingIP, vm.PublicIP)
}

func observedVMFloatingAddress(rec *state.DeploymentRecord, vm *provision.VM) string {
	if rec == nil || vm == nil || (vm.ID != "" && rec.VMID != "" && vm.ID != rec.VMID) {
		return ""
	}
	if vm.FloatingIP != "" {
		return vm.FloatingIP
	}
	if recordedExternalIP(vm.PublicIP) {
		return vm.PublicIP
	}
	return ""
}

func hasLegacyDeploymentResolution(rec *state.DeploymentRecord) bool {
	if rec == nil {
		return false
	}
	for _, r := range rec.FloatingIPResolutions {
		if r.Kind == "legacy_deployment" {
			return true
		}
	}
	return false
}

func requireFIPProvenance(rec *state.DeploymentRecord) bool {
	if rec == nil {
		return false
	}
	return rec.Source == state.SourceDeployApply || rec.VMName != "" || rec.FloatingIPUnconfirmed || rec.ExplicitForeignFloatingIP()
}

// fipIsDeleting reports whether a floating IP cloud card is in a deleting
// state (normalized across State and Status, matching preview and execution).
func fipIsDeleting(f *provision.FloatingIP) bool {
	return f != nil && DeletingState(f.EffectiveState())
}

// fipPreDeleteCardConflict reports whether a floating IP cloud card read before
// DELETE VM (or on an initial release attempt) contradicts automatic release
// for rec: NAT gateway ownership, foreign or inconsistent VM/interface binding
// regardless of card state (including available), recorded IP mismatch, or
// in_use/active without confirmed structural binding to rec.VMID.
func fipPreDeleteCardConflict(f *provision.FloatingIP, rec *state.DeploymentRecord) (bool, string) {
	if f == nil || rec == nil {
		return false, ""
	}
	if f.OnNATGateway() {
		return true, i18n.T("floating IP belongs to a NAT gateway — automatic release is blocked",
			"floating IP принадлежит NAT-шлюзу — автоматическое освобождение заблокировано")
	}
	boundToTarget := rec.VMID != "" && f.BoundTo(rec.VMID) && fipOwnerRefsConsistentWithVM(f, rec.VMID)
	if f.Bound() && !boundToTarget {
		return true, i18n.T("floating IP is bound to another resource — automatic release is blocked",
			"floating IP привязан к другому ресурсу — автоматическое освобождение заблокировано")
	}
	return fipCardConflictsWithRecord(f, rec)
}

// fipCardConflictsWithRecord reports whether a floating IP cloud card
// contradicts the recorded deployment IP or is reported in_use/active without
// confirmed structural binding to rec.VMID.
func fipCardConflictsWithRecord(f *provision.FloatingIP, rec *state.DeploymentRecord) (bool, string) {
	if f == nil || rec == nil {
		return false, ""
	}
	boundToTarget := rec.VMID != "" && f.BoundTo(rec.VMID) && fipOwnerRefsConsistentWithVM(f, rec.VMID)
	if rec.VMIP != "" && f.IPAddress != "" && f.IPAddress != rec.VMIP && !boundToTarget {
		return true, i18n.Tf("floating IP %s has address %s instead of recorded %s without confirmed binding to this VM — automatic release is blocked",
			"у floating IP %s адрес %s вместо записанного %s без подтверждённой привязки к этой ВМ — автоматическое освобождение заблокировано",
			strconv.Quote(firstNonEmpty(f.ID, rec.FloatingIPID)), PreviewText(f.IPAddress), PreviewText(rec.VMIP))
	}
	st := strings.ToLower(f.EffectiveState())
	if !boundToTarget && (st == "in_use" || st == "active") {
		return true, i18n.T("floating IP is in use without confirmed binding to this VM — automatic release is blocked",
			"floating IP используется без подтверждённой привязки к этой ВМ — автоматическое освобождение заблокировано")
	}
	return false, ""
}

// unconfirmedFIPDeletable reports whether a floating IP whose binding was never
// confirmed before SSH has a complete, self-consistent cloud card proving it is
// safe to delete: either explicitly "available" with no bindings AND matching a
// locally recorded non-deploy_apply IP, or positively bound to rec.VMID (and to
// primaryIfaceID whenever f carries an interface ID) in a confirmed attached
// state with a non-empty IPAddress (matching rec.ExpectedPublicIP() when
// recorded) and consistent owner references. Incomplete cards, detaching/deleting
// states, mismatched interfaces, and unproven available cards are refused.
func unconfirmedFIPDeletable(f *provision.FloatingIP, rec *state.DeploymentRecord, primaryIfaceID string) bool {
	if f == nil || f.OnNATGateway() || rec == nil {
		return false
	}
	st := f.EffectiveState()
	if st == "" || DeletingState(st) || strings.HasPrefix(st, "error") {
		return false
	}
	// VMIP and ExpectedVMIP are independent constraints when both are set.
	gotIP := strings.TrimSpace(f.IPAddress)
	if gotIP == "" || rec.ExpectedVMIP != "" && gotIP != strings.TrimSpace(rec.ExpectedVMIP) {
		return false
	}
	wantIP := rec.ExpectedPublicIP()
	if wantIP != "" && gotIP != wantIP {
		return false
	}
	if st == "available" {
		return !f.Bound() && rec.Source != state.SourceDeployApply && wantIP != ""
	}
	if rec.VMID == "" || !f.BoundTo(rec.VMID) || !fipOwnerRefsConsistentWithVM(f, rec.VMID) {
		return false
	}
	if f.BoundElsewhere(rec.VMID, primaryIfaceID) {
		return false
	}
	if f.BoundInterfaceID() != "" && strings.TrimSpace(primaryIfaceID) == "" {
		return false
	}
	return isConfirmedFIPState(st)
}

// An accepted DELETE can leave the address billed. A definite GET 404 on
// its recorded ID confirms release. An uncertain read keeps it for retry.
func (e *Engine) confirmFloatingIPReleased(ctx context.Context, id, ip string, alreadyGone bool) error {
	gone, err := floatingip.Gone(ctx, e.Cloud, id)
	if !gone && refusedToken(err) && ctx.Err() == nil {
		e.refreshTokenForRetry(ctx)
		gone, _ = floatingip.Gone(ctx, e.Cloud, id)
	}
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

func unconfirmedDeletingFloatingIP(ctx context.Context, id, ip string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return clerrors.Wrap(clerrors.CodeAPIError,
		i18n.Tf("Floating IP %s: release not confirmed; it may still be billed.",
			"Floating IP %s: освобождение не подтверждено, начисления могут продолжаться.", fipLabel(ip, id)),
		"", stderrors.Join(errFloatingIPReleaseUnconfirmed, errFloatingIPDeleting))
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

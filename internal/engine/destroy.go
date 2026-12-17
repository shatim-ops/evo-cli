// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	stderrors "errors"
	"fmt"
	"net/http"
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
	"github.com/shatim-ops/evo-cli/internal/projectscope"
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
	// HasPriorRetainedFIP, when set, reports retained floating IPs observed on
	// an earlier incomplete delete intent for this VM.
	HasPriorRetainedFIP func(projectID, vmID, vmName string) PriorRetainedFIP
	// BeforeDeleteVM, when set, runs after floating IP checks and before
	// VM deletion is sent. Returning an error aborts before DELETE.
	BeforeDeleteVM func(ctx context.Context, retained PriorRetainedFIP) error
}

// PriorRetainedFIP summarizes retained floating IPs recorded on an earlier
// incomplete delete intent for the same VM (or to be recorded before DELETE).
type PriorRetainedFIP struct {
	Retained bool
	IDs      []string
	Unknown  bool
}

// UnresolvedExcluding removes confirmed-released known IDs from p.IDs (using
// canonical UUID matching) while preserving p's Unknown uncertainty until a
// separate complete-list proof clears it via ClearUnknown.
func (p PriorRetainedFIP) UnresolvedExcluding(releasedIDs ...string) PriorRetainedFIP {
	if !p.Retained {
		return PriorRetainedFIP{}
	}
	unknown := p.Unknown || len(p.IDs) == 0
	var left []string
	for _, id := range p.IDs {
		id = strings.TrimSpace(id)
		if id == "" || containsFold(releasedIDs, id) {
			continue
		}
		if !containsFold(left, id) {
			left = append(left, id)
		}
	}
	if unknown {
		return PriorRetainedFIP{Retained: true, IDs: left, Unknown: true}
	}
	if len(left) == 0 {
		return PriorRetainedFIP{}
	}
	return PriorRetainedFIP{Retained: true, IDs: left}
}

// ClearUnknown drops Unknown uncertainty only when canClear is true and no
// unresolved known floating IP IDs remain in p. It returns the resulting
// PriorRetainedFIP and reports whether Unknown clearing was proven.
func (p PriorRetainedFIP) ClearUnknown(canClear bool) (PriorRetainedFIP, bool) {
	if !canClear || len(p.IDs) > 0 {
		return p, false
	}
	return PriorRetainedFIP{}, true
}

// Merge combines two retained-FIP summaries without losing IDs or uncertainty.
func (p PriorRetainedFIP) Merge(other PriorRetainedFIP) PriorRetainedFIP {
	if !p.Retained && !other.Retained {
		return PriorRetainedFIP{}
	}
	out := PriorRetainedFIP{
		Retained: true,
		Unknown:  p.Unknown || other.Unknown,
	}
	for _, id := range append(slices.Clone(p.IDs), other.IDs...) {
		id = strings.TrimSpace(id)
		if id != "" && !containsFold(out.IDs, id) {
			out.IDs = append(out.IDs, id)
		}
	}
	if (p.Retained && len(p.IDs) == 0) || (other.Retained && len(other.IDs) == 0) {
		out.Unknown = true
	}
	return out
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
	Status                           string
	VMID                             string
	VMName                           string
	ProjectID                        string
	VMAlreadyDeleted                 bool
	RulesOnly                        bool
	FloatingIPID                     string
	FloatingIPRetained               bool
	RetainedFloatingIPIDs            []string
	RetainedFloatingIPUnknown        bool
	RetainedFloatingIPUnknownCleared bool
	ReleasedFloatingIPIDs            []string
	UnconfirmedFloatingIPIDs         []string
	CleanupPending                   bool
	RetainedFIPOnlyCleanup           bool
	RuleCleanupPending               bool
	SecurityGroupRules               sgrules.CloseResult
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
	vm, vmGone, _, passed, err := e.checkedRecord(ctx, *active)
	if err != nil {
		return confirm.Preview{}, false, err
	}
	shown := e.withNames(ctx, *active, vm, true)
	labeled, uncheckedErr := e.labeledRules(ctx, sf, active)
	_, pendingErr := e.retryRuleScans(ctx, sf, pending)
	uncheckedErr = stderrors.Join(uncheckedErr, pendingErr)
	fipPlan := e.reconcileDestroyFloatingIPs(ctx, sf, active, vm, vmGone, shown.VMName, nil, true)
	applyDestroyFIPPlanToPreview(&shown, fipPlan)
	previewRetained := fipPlan.retainedCheck
	if previewRetained.Err == nil && vmGone && active.VMID != "" && fipPlan.listErr != nil {
		previewRetained.Err = fipPlan.listErr
	}
	return destroyPreviewWithRetained(&shown, sf, pending, labeled, uncheckedErr, e.openLeftOf(ctx, sf, active, pending, labeled), e.projectOf(active), e.projectFrom(active), madeAt(vm), passed, previewRetained, fipPlan.priorUnresolved), true, nil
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
	vm, vmGone, listContradictedGet, passed, err := e.checkedRecord(ctx, *active)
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
	fipPlan := e.reconcileDestroyFloatingIPs(ctx, stateFile, active, vm, vmGone, shown.VMName, opts.HasPriorRetainedFIP, true)
	applyDestroyFIPPlanToPreview(&shown, fipPlan)
	previewRetained := fipPlan.retainedCheck
	if previewRetained.Err == nil && vmGone && active.VMID != "" && fipPlan.listErr != nil {
		previewRetained.Err = fipPlan.listErr
	}
	proceed, err := e.destroyGate(ctx, opts, destroyPreviewWithRetained(&shown, stateFile, pending, labeled, uncheckedErr, e.openLeftOf(ctx, stateFile, active, pending, labeled), e.projectOf(active), e.projectFrom(active), madeAt(vm), passed, previewRetained, fipPlan.priorUnresolved))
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
	// Reuse the single floating IP reconciliation performed for the preview
	// (or run it now if preview could not authenticate). Capture any proven
	// legacy binding before VM deletion detaches the address, and check all
	// remaining floating IPs on the VM even when a primary FloatingIPID exists.
	if !fipPlan.checked {
		fipPlan = e.reconcileDestroyFloatingIPs(ctx, stateFile, active, vm, vmGone, shown.VMName, opts.HasPriorRetainedFIP, false)
	}
	active.FloatingIPID = fipPlan.probe.FloatingIPID
	active.VMIP = fipPlan.probe.VMIP
	active.LegacyFloatingIPPending = fipPlan.probe.LegacyFloatingIPPending
	active.FloatingIPResolutions = fipPlan.probe.FloatingIPResolutions
	fipErr := fipPlan.fipErr
	retainedCheck := fipPlan.retainedCheck
	beforeDeleteRetained := retainedCheck.ToPrior().Merge(fipPlan.prior)
	if active.FloatingIPID == "" && fipErr != nil && !active.LegacyFloatingIPPending {
		beforeDeleteRetained = beforeDeleteRetained.Merge(PriorRetainedFIP{Retained: true, Unknown: true})
	}
	if opts.Result != nil {
		opts.Result.FloatingIPID = active.FloatingIPID
		opts.Result.FloatingIPRetained = beforeDeleteRetained.Retained
		opts.Result.RetainedFloatingIPIDs = slices.Clone(beforeDeleteRetained.IDs)
		opts.Result.RetainedFloatingIPUnknown = beforeDeleteRetained.Unknown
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
	if !vmGone && active.VMID != "" && opts.BeforeDeleteVM != nil {
		if err := opts.BeforeDeleteVM(ctx, beforeDeleteRetained); err != nil {
			active.Status = prevStatus
			stateFile.UpsertDeployment(*active)
			_ = state.Write(statePath, stateFile)
			return err
		}
	}

	var primaryIfaceID string
	if active.VMID != "" && active.FloatingIPID != "" && active.NeedsFIPReleaseCheck() {
		primaryIfaceID = e.PrimaryInterfaceIDForCleanup(ctx, active.VMID)
	}
	if active.VMID == "" {
		// No ID to delete by: DELETE /vms/ with an empty ID is not a VM.
		e.Printer.Warning(i18n.T("No VM ID in state; nothing to delete in the cloud", "В state нет ID ВМ; удалять в облаке нечего"))
	} else {
		otherProject := active.ProjectID != "" && e.Config.ProjectID != "" && active.ProjectID != e.Config.ProjectID
		confirmedAbsentByList := strings.EqualFold(prevStatus, "destroying") && vmGone && e.projectOf(active) != "" && !otherProject
		skipDelete := confirmedAbsentByList || (listContradictedGet && vm != nil && strings.EqualFold(vm.Status, "deleting"))
		alreadyGone := confirmedAbsentByList
		var delErr error
		if !skipDelete {
			delErr = e.deleteVMWhenDeletable(ctx, active.VMID, e.projectOf(active))
		}
		if alreadyGone {
			if opts.Result != nil {
				opts.Result.VMAlreadyDeleted = true
			}
			e.Printer.StepDone(i18n.T("VM already deleted", "ВМ уже удалена"))
		} else if delErr != nil {
			// If VM is already gone (VM_NOT_FOUND), that's fine — unless the
			// record is of another project than the active one: DELETE
			// /vms/{id} carries no project, so a key that does not see that
			// project gets a 404 for a VM that lives on, and "already deleted"
			// would drop the record of a billed VM (status and
			// the MCP destroy refuse the same way).
			var cliErr *clerrors.CLIError
			if stderrors.As(delErr, &cliErr) && cliErr.Code == clerrors.CodeVMNotFound && otherProject {
				active.Status = prevStatus
				stateFile.UpsertDeployment(*active)
				_ = state.Write(statePath, stateFile)
				return clerrors.Wrap(clerrors.CodeConfigInvalid,
					i18n.Tf("VM %s is recorded for project %s, not the active one (%s), and the active key does not see it; nothing was deleted and its record is kept",
						"ВМ %s записана для проекта %s, а активный — %s, и ключ активного проекта её не видит; ничего не удалено, запись сохранена",
						strconv.Quote(active.VMID), active.ProjectID, e.Config.ProjectID),
					i18n.Tf("Switch to the record's project ('evo project use %s' or CLOUDRU_PROJECT_ID) and run 'evo destroy' again.",
						"Переключитесь на проект записи ('evo project use %s' или CLOUDRU_PROJECT_ID) и повторите 'evo destroy'.",
						active.ProjectID), delErr)
			} else if stderrors.As(delErr, &cliErr) && cliErr.Code == clerrors.CodeVMNotFound {
				if projectID := e.projectOf(active); projectID == "" {
					alreadyGone = true
				} else if _, confirmedAbsent := e.ListedVMInProject(ctx, projectID, active.VMID); confirmedAbsent {
					alreadyGone = true
				}
				if alreadyGone {
					if opts.Result != nil {
						opts.Result.VMAlreadyDeleted = true
					}
					e.Printer.StepDone(i18n.T("VM already deleted", "ВМ уже удалена"))
				} else {
					e.Printer.Warning(i18n.T("DELETE VM returned 404, but the project VM list could not confirm that the VM is gone",
						"DELETE ВМ вернул 404, но по списку ВМ проекта не удалось подтвердить отсутствие ВМ"))
					stateFile.UpsertDeployment(*active)
					if err := state.Write(statePath, stateFile); err != nil {
						return err
					}
					return deletion404Unconfirmed(active.VMID)
				}
			} else {
				// The VM is still there: the record keeps saying what it was.
				active.Status = prevStatus
				stateFile.UpsertDeployment(*active)
				_ = state.Write(statePath, stateFile)
				if st := provision.HTTPStatus(delErr); st == http.StatusConflict || st == http.StatusUnprocessableEntity {
					return e.RefusedVMDelete(ctx, active, delErr, i18n.T(" The deployment record is kept.", " Запись развёртывания сохранена."),
						i18n.Tf("Check VM %q with 'evo vm get' and re-run 'evo destroy' once deletion is possible.", "Проверьте ВМ %q командой 'evo vm get' и повторите 'evo destroy', когда удаление будет возможно.", active.VMID), "evo vpc fip-release")
				}
				return delErr
			}
		}
		if !alreadyGone {
			// Poll until gone.
			t := e.timings()
			deadline := time.After(t.DestroyPollTimeout)
			pollTick, stopPoll := newPollTicker(t.DestroyPollInterval)
			defer stopPoll()
			confirmed := false
			projectID := e.projectOf(active)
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
						if projectID == "" {
							confirmed = true
							break pollLoop
						}
						if _, confirmedAbsent := e.ListedVMInProject(pollCtx, projectID, active.VMID); confirmedAbsent {
							confirmed = true
							break pollLoop
						}
						continue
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
				// once the VM is gone.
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
	}

	// The VM is gone but its floating IP is billed until released. On failure
	// the record stays ("destroying"), so re-running destroy retries.
	stateFile.UpsertDeployment(*active)
	if fipErr == nil {
		// The checkpoint on disk already says "destroying". The previous status
		// tells the release whether an earlier attempt may have sent its DELETE.
		receipt := *active
		receipt.Status = prevStatus
		fipErr = e.releaseFloatingIP(ctx, &receipt, primaryIfaceID)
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

	// Clean up state. Retire moves records: active points into the slice.
	recID, vmID, vmIP, fipID, activeFIPID, activeLegacyPending := active.ID, active.VMID, active.VMIP, fipRef(active), active.FloatingIPID, active.LegacyFloatingIPPending
	unresolvedAddressReceipts := activeLegacyPending || len(remaining) > 0 || e.StateHasUnresolvedDestroyAddressReceipts(stateFile, e.projectOf(active), vmID)

	var releasedIDs []string
	if fipErr == nil && activeFIPID != "" {
		releasedIDs = append(releasedIDs, activeFIPID)
	}
	for _, m := range lostReleased {
		if m.ID != "" && !containsFold(releasedIDs, m.ID) {
			releasedIDs = append(releasedIDs, m.ID)
		}
	}
	if vmGone && vmID != "" && fipPlan.checked && fipPlan.listErr == nil {
		postCheck := PostDeleteRetainedFloatingIPs(vmID, firstNonEmpty(active.VMName, shown.VMName), fipPlan.fips, releasedIDs, func(name string) bool {
			return e.ReconciledUnboundFloatingIP(active, remaining, name)
		})
		if postCheck.Retained {
			retainedCheck.Candidates = append(retainedCheck.Candidates, postCheck.Candidates...)
			retainedCheck.Unknown = retainedCheck.Unknown || postCheck.Unknown
			retainedCheck.Retained = true
			if retainedCheck.Candidate == nil && len(retainedCheck.Candidates) > 0 {
				retainedCheck.Candidate = retainedCheck.Candidates[0]
			}
		}
	}
	fipListPending := vmGone && vmID != "" && fipPlan.listErr != nil
	priorLeft := fipPlan.prior.UnresolvedExcluding(releasedIDs...)
	canClearUnknown := vmGone && vmID != "" && fipErr == nil && !ipPending && extraErr == nil && !unresolvedAddressReceipts && fipPlan.checked &&
		!retainedCheck.Retained &&
		PriorUnknownClearedByList(vmID, fipPlan.fips, fipPlan.listErr, releasedIDs...)
	priorLeft, unknownCleared := priorLeft.ClearUnknown(canClearUnknown)
	finalRetained := retainedCheck.ToPrior().Merge(priorLeft)
	if activeFIPID == "" && fipErr != nil && !activeLegacyPending {
		finalRetained = finalRetained.Merge(PriorRetainedFIP{Retained: true, Unknown: true})
	}
	retainedFIP := finalRetained.Retained

	var addressHint string
	switch {
	case ipPending && activeFIPID != "":
		addressHint = i18n.T("The deployment record keeps this address ID. Run 'evo destroy' again in this directory and project to finish cleanup. Use 'evo cleanup receipts' for separate address requests whose creation was never confirmed.",
			"ID этого адреса сохранён в записи развёртывания. Чтобы завершить уборку, повторите 'evo destroy' в том же каталоге и проекте. Отдельные заявки, для которых создание адреса не подтвердилось, показывает 'evo cleanup receipts'.")
	case fipListPending && activeFIPID != "":
		addressHint = i18n.T("The deployment record keeps this address ID. Run 'evo destroy' again in this directory and project once floating IP listing succeeds to finish cleanup.",
			"ID этого адреса сохранён в записи развёртывания. Чтобы завершить уборку, повторите 'evo destroy' в том же каталоге и проекте после восстановления списка floating IP.")
	case ipPending || extraErr != nil || fipListPending:
		addressHint = FloatingIPReceiptHint()
	}

	keepDeployment := ipPending || extraErr != nil || unresolvedAddressReceipts || fipListPending || (vmGone && finalRetained.Unknown)
	if activeScanErr == nil && !ipPending && extraErr == nil && !fipListPending && !(vmGone && finalRetained.Unknown) {
		completedScans = append(completedScans, active.ID)
	}
	finishRuleScans(stateFile, completedScans)
	for _, id := range append([]string{active.ID}, pending...) {
		if keepDeployment && id == recID {
			// The receipt and VM ID are needed to retry the address or verify floating IP inventory.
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
	cleanupPending := ipPending || extraErr != nil || unresolvedAddressReceipts || len(rules.Failed) > 0 || uncheckedErr != nil || len(lostMissing) > 0 || fipListPending || retainedFIP
	status := "destroyed"
	if cleanupPending {
		status = "partial"
	}
	if opts.Result != nil {
		opts.Result.Status = status
		opts.Result.CleanupPending = cleanupPending
		opts.Result.RetainedFIPOnlyCleanup = cleanupPending && retainedFIP && !(vmGone && finalRetained.Unknown) && !fipListPending && !ipPending && extraErr == nil && !unresolvedAddressReceipts && len(rules.Failed) == 0 && uncheckedErr == nil && len(lostMissing) == 0
		opts.Result.FloatingIPRetained = retainedFIP
		opts.Result.RetainedFloatingIPIDs = slices.Clone(finalRetained.IDs)
		opts.Result.RetainedFloatingIPUnknown = finalRetained.Unknown
		opts.Result.RetainedFloatingIPUnknownCleared = unknownCleared
		opts.Result.ReleasedFloatingIPIDs = slices.Clone(releasedIDs)
		opts.Result.UnconfirmedFloatingIPIDs = unconfirmedIDs
		opts.Result.RuleCleanupPending = len(rules.Failed) > 0 || uncheckedErr != nil
	}

	bounds, cands := retainedCheck.Deduplicated()
	var noticeParts []string
	if len(bounds) > 0 {
		noticeParts = append(noticeParts, i18n.Tf("floating IP %s was kept (not released automatically; may remain billed)",
			"floating IP %s сохранён (не освобождается автоматически; может оставаться платным)",
			fipLabels(bounds)))
	}
	if len(cands) > 0 {
		noticeParts = append(noticeParts, i18n.Tf("floating IP %s may remain (VM binding unconfirmed; not released automatically)",
			"floating IP %s может остаться (привязка к ВМ не подтверждена; не освобождается автоматически)",
			fipLabels(cands)))
	}
	if retainedCheck.Err != nil {
		noticeParts = append(noticeParts, i18n.Tf("could not check floating IPs (%s); an address may remain billed",
			"не удалось проверить floating IP (%s); адрес может оставаться платным",
			PreviewText(retainedCheck.Err.Error())))
	} else if fipListPending {
		noticeParts = append(noticeParts, i18n.Tf("could not check floating IPs (%s); an address may remain billed",
			"не удалось проверить floating IP (%s); адрес может оставаться платным",
			PreviewText(fipPlan.listErr.Error())))
	}
	if len(noticeParts) == 0 && priorLeft.Retained && !ipPending {
		if len(priorLeft.IDs) > 0 {
			noticeParts = append(noticeParts, i18n.Tf("floating IP %s observed on an earlier delete attempt may remain billed",
				"floating IP %s, обнаруженный на предыдущей попытке удаления, может оставаться платным",
				fipIDLabels(priorLeft.IDs)))
		} else {
			noticeParts = append(noticeParts, i18n.T("a floating IP observed on an earlier delete attempt may remain billed",
				"floating IP, обнаруженный на предыдущей попытке удаления, может оставаться платным"))
		}
	}
	retainedNotice := strings.Join(noticeParts, "; ")

	if e.Printer.IsJSON() {
		out := map[string]any{"status": status, "cleanup_pending": cleanupPending, "vm_id": vmID, "vm_ip": vmIP}
		if shown.VMName != "" {
			out["vm_name"] = shown.VMName
		}
		if fipErr == nil && activeFIPID != "" {
			out["released_floating_ip_id"] = activeFIPID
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
		e.Printer.StepDone(retainedNotice)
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

func deletion404Unconfirmed(vmID string) error {
	return clerrors.Wrap(clerrors.CodeAPIError,
		i18n.Tf("Cloud.ru returned 404 (not found) on DELETE for VM %s, but the project VM list could not confirm that the VM is gone; its floating IP, port rules, and local deployment record are kept (destroying)",
			"Cloud.ru вернул 404 (не найдена) на DELETE ВМ %s, но по списку ВМ проекта не удалось подтвердить её отсутствие; её floating IP, правила портов и локальная запись о развёртывании сохранены (destroying)", vmID),
		i18n.Tf("Check VM %s with 'evo vm list' and 'evo vm get %s', then re-run 'evo destroy' once the cloud state converges.",
			"Проверьте ВМ %s командами 'evo vm list' и 'evo vm get %s', затем повторите 'evo destroy', когда состояние облака стабилизируется.", vmID, vmID),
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
		"released_floating_ip_id",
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

func needsLegacyFloatingIPLookup(rec *state.DeploymentRecord, lost []state.LostFloatingIP) bool {
	if rec.FloatingIPID != "" || rec.VMID == "" && rec.VMIP == "" && !rec.LegacyFloatingIPPending {
		return false
	}
	// A plan without a recorded address must not adopt a later attachment.
	if rec.Source == state.SourceDeployApply && rec.VMIP == "" && !rec.LegacyFloatingIPPending && len(lost) == 0 && len(rec.FloatingIPResolutions) == 0 {
		return false
	}
	return true
}

// RecordLegacyFloatingIP resolves an old receipt before the VM is deleted.
// A matching name or recorded address selects candidates. Only the current
// VM binding proves which ID can be released. An empty list cannot retire
// a receipt for a previously recorded external address or ambiguous candidate.
func (e *Engine) RecordLegacyFloatingIP(ctx context.Context, rec *state.DeploymentRecord, vm *provision.VM, lost ...state.LostFloatingIP) error {
	if !needsLegacyFloatingIPLookup(rec, lost) {
		return nil
	}
	fips, err := e.Cloud.ListFloatingIPs(ctx, e.projectOf(rec))
	return e.RecordLegacyFloatingIPFromList(rec, vm, fips, err, lost...)
}

// RecordLegacyFloatingIPFromList resolves an old receipt against an already
// fetched ListFloatingIPs result, allowing callers to reuse one snapshot.
func (e *Engine) RecordLegacyFloatingIPFromList(rec *state.DeploymentRecord, vm *provision.VM, fips []*provision.FloatingIP, listErr error, lost ...state.LostFloatingIP) error {
	if !needsLegacyFloatingIPLookup(rec, lost) {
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

// FIPBoundToVM reports whether f carries a live VM or interface binding to vm
// without a contradictory binding to another VM or NAT gateway.
func FIPBoundToVM(f *provision.FloatingIP, vm *provision.VM) bool {
	if f == nil || vm == nil || f.OnNATGateway() {
		return false
	}
	vmID := strings.TrimSpace(vm.ID)
	if vmID == "" || f.BoundToOtherVM(vmID) {
		return false
	}
	boundVMID, vmState := f.BoundVM()
	if vmState == provision.RefID && sameCanonicalID(boundVMID, vmID) {
		return true
	}
	boundIfID, ifState := f.BoundInterface()
	if vmState == provision.RefEmpty && ifState == provision.RefID && containsFold(vm.InterfaceIDs, boundIfID) {
		return true
	}
	fID := strings.TrimSpace(f.ID)
	if fID != "" && vmState == provision.RefEmpty {
		for _, in := range vm.ExternalAddresses().IfaceFIPs {
			if sameCanonicalID(in.ID, fID) {
				return true
			}
		}
	}
	return false
}

// ConflictingExternalIPs returns the set of canonical external IP addresses
// shared by two or more distinct non-empty floating IP UUIDs across fips and
// ifaceFIPs.
func ConflictingExternalIPs(fips []*provision.FloatingIP, ifaceFIPs ...provision.IfaceFloatingIP) map[string]bool {
	uuidsByIP := map[string]map[string]bool{}
	record := func(ip, id string) {
		idKey := projectscope.CanonicalResourceIDKey(id)
		if idKey == "" {
			return
		}
		if kind, canon, _ := provision.ClassifyIP(ip); kind == provision.IPExternal {
			if uuidsByIP[canon] == nil {
				uuidsByIP[canon] = map[string]bool{}
			}
			uuidsByIP[canon][idKey] = true
		}
	}
	for _, f := range fips {
		if f == nil || f.OnNATGateway() {
			continue
		}
		record(f.IPAddress, f.ID)
	}
	for _, in := range ifaceFIPs {
		record(in.IPAddress, in.ID)
	}
	conflicts := map[string]bool{}
	for canon, ids := range uuidsByIP {
		if len(ids) > 1 {
			conflicts[canon] = true
		}
	}
	return conflicts
}

func legacyBinding(rec *state.DeploymentRecord, vm *provision.VM, fips []*provision.FloatingIP, lost []state.LostFloatingIP, resolution *state.FloatingIPResolution) (proved *provision.FloatingIP, matched, ambiguous bool) {
	// The oldest records have no VM name. An actual VM card read by
	// the recorded ID may supply the name and interface IDs.
	recVMID := strings.TrimSpace(rec.VMID)
	vmMatchesRec := vm != nil && sameCanonicalID(vm.ID, recVMID)
	vmName := rec.VMName
	if vmName == "" && vmMatchesRec {
		vmName = vm.Name
	}
	var vmAddrs provision.VMAddressInfo
	if vmMatchesRec {
		vmAddrs = vm.ExternalAddresses()
	}
	conflictingIPs := ConflictingExternalIPs(fips, vmAddrs.IfaceFIPs...)
	for _, f := range fips {
		if f == nil {
			continue
		}
		// A legacy decision may predate the first observation of the address
		// on the VM. Never rewrite that receipt's identity with a live value.
		fromDecision := resolution != nil && (sameCanonicalID(resolution.AddressID, f.ID) ||
			(vmMatchesRec && hasSameExternalIP(vmAddrs.ExternalIPs, f.IPAddress)))
		recIPMatch := provision.SameExternalIP(f.IPAddress, rec.VMIP)
		if !fromDecision && !recIPMatch && !provision.IsEvoFIPOf(f.Name, recVMID, vmName) {
			continue
		}
		// A name-only candidate of an explicitly tracked create belongs to
		// that receipt. Counting its unbound namesake once again here
		// would manufacture a second receipt after reconciliation.
		if recIPMatch || fromDecision || !nameOfLostRequest(rec, lost, f.Name) {
			matched = true
		}
		// Unified VM/interface binding check (both object {"id":...} and string
		// forms). A contradictory binding to another VM never proves ownership,
		// and a literal IP match without a live binding never grants authority
		// to auto-delete.
		if f.BoundToOtherVM(recVMID) {
			continue
		}
		boundVMID, vmState := f.BoundVM()
		boundIfID, ifState := f.BoundInterface()
		onVM := false
		if vmState == provision.RefID && recVMID != "" && sameCanonicalID(boundVMID, recVMID) {
			onVM = true
		} else if vmState == provision.RefEmpty && ifState == provision.RefID && vmMatchesRec && containsFold(vm.InterfaceIDs, boundIfID) {
			onVM = true
		} else if vmState == provision.RefEmpty && vmMatchesRec && strings.TrimSpace(f.ID) != "" {
			for _, in := range vmAddrs.IfaceFIPs {
				if in.ID != "" && sameCanonicalID(in.ID, f.ID) {
					onVM = true
					break
				}
			}
		}
		if !onVM || strings.TrimSpace(f.ID) == "" || f.OnNATGateway() {
			continue
		}
		// Different non-empty UUIDs sharing the same external IP: never infer
		// ownership across UUIDs by IP string match; fail closed as ambiguous.
		if kind, canon, _ := provision.ClassifyIP(f.IPAddress); kind == provision.IPExternal && conflictingIPs[canon] {
			return nil, true, true
		}
		if proved != nil && !sameCanonicalID(proved.ID, f.ID) {
			return nil, matched, true
		}
		proved = f
	}
	return proved, matched, false
}

// RecordedExternalIP reports whether address looks like an external (billed)
// IP rather than empty/whitespace or a private/non-routable VM address.
func RecordedExternalIP(address string) bool {
	return recordedExternalIP(address)
}

// RetainedFloatingIPOptions configures FindRetainedFloatingIPWithOptions.
type RetainedFloatingIPOptions struct {
	// ReleaseIDs are floating IP IDs proven and scheduled for automatic release
	// by this destroy call. They are excluded from the retained remainder.
	ReleaseIDs []string
	// ReleaseIPs are external IP addresses corresponding to ReleaseIDs (used
	// only when ReleaseIDs is non-empty to avoid flagging the same primary IP
	// from the VM card when ListFloatingIPs omits it).
	ReleaseIPs []string
	// ExcludeIPs are external IP addresses already accounted for as kept by an
	// earlier check (to avoid duplicate reporting while still scanning for
	// additional floating IPs).
	ExcludeIPs []string
	// IgnoreUnbound reports whether an unbound floating IP with the given name
	// is already accounted for by an explicit lost-request entry or a
	// non-contradicted reconciliation.
	IgnoreUnbound func(name string) bool
}

// RetainedFloatingIPCheck describes floating IPs that may remain billed after
// VM deletion beside any address proven for automatic release.
// Detection never grants authority to DELETE an address.
type RetainedFloatingIPCheck struct {
	Retained   bool
	Bound      *provision.FloatingIP
	Bounds     []*provision.FloatingIP
	Candidate  *provision.FloatingIP
	Candidates []*provision.FloatingIP
	Err        error
	Unknown    bool
}

// AllBounds returns all confirmed retained floating IPs bound to this VM.
func (c RetainedFloatingIPCheck) AllBounds() []*provision.FloatingIP {
	if len(c.Bounds) > 0 {
		return c.Bounds
	}
	if c.Bound != nil {
		return []*provision.FloatingIP{c.Bound}
	}
	return nil
}

// AllCandidates returns all unconfirmed/ambiguous floating IP candidates.
func (c RetainedFloatingIPCheck) AllCandidates() []*provision.FloatingIP {
	if len(c.Candidates) > 0 {
		return c.Candidates
	}
	if c.Candidate != nil {
		return []*provision.FloatingIP{c.Candidate}
	}
	return nil
}

// DedupFloatingIPs deduplicates floating IP entries by ID and canonical
// external IP while preserving conflicts when two entries share the same
// external IP with different non-empty UUIDs.
func DedupFloatingIPs(fips []*provision.FloatingIP) []*provision.FloatingIP {
	var out []*provision.FloatingIP
	seenIDs := map[string]int{}
	seenIPIdx := map[string][]int{}
	for _, f := range fips {
		if f == nil {
			continue
		}
		id := strings.TrimSpace(f.ID)
		ip := strings.TrimSpace(f.IPAddress)
		if id == "" && ip == "" {
			continue
		}
		idKey := projectscope.CanonicalResourceIDKey(id)
		if idKey != "" {
			if idx, ok := seenIDs[idKey]; ok {
				if out[idx].IPAddress == "" && ip != "" {
					out[idx].IPAddress = ip
				}
				continue
			}
		}
		kind, canon, _ := provision.ClassifyIP(ip)
		if kind == provision.IPExternal {
			if idxs := seenIPIdx[canon]; len(idxs) > 0 {
				if id == "" {
					continue
				}
				merged := false
				for _, idx := range idxs {
					if out[idx].ID == "" {
						out[idx].ID = id
						seenIDs[idKey] = idx
						merged = true
						break
					}
				}
				if merged {
					continue
				}
				// Different non-empty UUIDs on the same external IP: keep both
				// entries so the conflict stays visible.
			}
		}
		cp := *f
		cp.ID = id
		cp.IPAddress = ip
		idx := len(out)
		out = append(out, &cp)
		if idKey != "" {
			seenIDs[idKey] = idx
		}
		if kind == provision.IPExternal {
			seenIPIdx[canon] = append(seenIPIdx[canon], idx)
		}
	}
	return out
}

// Deduplicated returns the deduplicated confirmed bounds and unconfirmed
// candidates while preserving each entry's status and any UUID conflict on the
// same external IP. When the same non-empty UUID has both confirmed and
// contradictory/unconfirmed evidence, it is kept once as a candidate (never
// promoted to confirmed).
func (c RetainedFloatingIPCheck) Deduplicated() (bounds, candidates []*provision.FloatingIP) {
	rawBounds := DedupFloatingIPs(c.AllBounds())
	rawCands := DedupFloatingIPs(c.AllCandidates())
	if len(rawCands) == 0 {
		return rawBounds, nil
	}
	candIDs := map[string]bool{}
	for _, cand := range rawCands {
		if idKey := projectscope.CanonicalResourceIDKey(cand.ID); idKey != "" {
			candIDs[idKey] = true
		}
	}
	boundIPs := map[string]bool{}
	for _, b := range rawBounds {
		if idKey := projectscope.CanonicalResourceIDKey(b.ID); idKey != "" && candIDs[idKey] {
			continue
		}
		bounds = append(bounds, b)
		if kind, canon, _ := provision.ClassifyIP(b.IPAddress); kind == provision.IPExternal {
			boundIPs[canon] = true
		}
	}
	for _, cand := range rawCands {
		idKey := projectscope.CanonicalResourceIDKey(cand.ID)
		// Drop an IP-only candidate when the same external IP is already
		// confirmed in bounds; keep candidates with a different non-empty UUID
		// on the same IP so the conflict remains visible.
		if idKey == "" {
			if kind, canon, _ := provision.ClassifyIP(cand.IPAddress); kind == provision.IPExternal && boundIPs[canon] {
				continue
			}
		}
		candidates = append(candidates, cand)
	}
	return bounds, candidates
}

// ToPrior converts the check into a durable PriorRetainedFIP summary.
func (c RetainedFloatingIPCheck) ToPrior() PriorRetainedFIP {
	if !c.Retained {
		return PriorRetainedFIP{}
	}
	bounds, cands := c.Deduplicated()
	out := PriorRetainedFIP{
		Retained: true,
		Unknown:  c.Unknown || c.Err != nil || len(cands) > 0,
	}
	for _, b := range bounds {
		if b == nil {
			continue
		}
		if id := strings.TrimSpace(b.ID); id != "" {
			if !containsFold(out.IDs, id) {
				out.IDs = append(out.IDs, id)
			}
		} else {
			out.Unknown = true
		}
	}
	if len(out.IDs) == 0 {
		out.Unknown = true
	}
	return out
}

// FindRetainedFloatingIPWithOptions inspects ALL floating IPs of the project
// and VM interfaces before VM deletion, separating addresses proven for
// automatic release (opts.ReleaseIDs) from addresses that remain or require
// verification. It handles direct VM bindings, multi-interface bindings,
// independent VM address fields (FloatingIP, PublicIP, interface floating_ip,
// direct_ip), IPv4-mapped IPv6 normalization, and contradictory bindings. Any
// read error or unverified binding fails closed without granting DELETE
// authority.
func FindRetainedFloatingIPWithOptions(ctx context.Context, cloud provision.CloudAPI, projectID string, target *provision.VM, listFIPs func() ([]*provision.FloatingIP, error), opts RetainedFloatingIPOptions) RetainedFloatingIPCheck {
	fips, err := listFIPs()
	if err != nil {
		return RetainedFloatingIPCheck{Retained: true, Err: err, Unknown: true}
	}

	releaseIDSet := map[string]bool{}
	for _, id := range opts.ReleaseIDs {
		if k := projectscope.CanonicalResourceIDKey(id); k != "" {
			releaseIDSet[k] = true
		}
	}
	// Keep two separate IP sets:
	// 1) coveredIPSet: IPs already accounted for by ReleaseIDs/ExcludeIPs, used
	//    only to suppress duplicate IP-only (empty-UUID) entries.
	// 2) observedTargetIPs: every external IP observed on this target VM (even
	//    when covered by a primary ReleaseID), used to detect contradictory
	//    bindings or UUID conflicts involving a different non-empty UUID.
	coveredIPSet := map[string]bool{}
	observedTargetIPs := map[string]bool{}
	noteObservedIP := func(raw string) {
		if kind, canon, _ := provision.ClassifyIP(raw); kind == provision.IPExternal {
			observedTargetIPs[canon] = true
		}
	}
	if len(releaseIDSet) > 0 {
		for _, raw := range opts.ReleaseIPs {
			if kind, canon, _ := provision.ClassifyIP(raw); kind == provision.IPExternal {
				coveredIPSet[canon] = true
				observedTargetIPs[canon] = true
			}
		}
	}
	for _, raw := range opts.ExcludeIPs {
		if kind, canon, _ := provision.ClassifyIP(raw); kind == provision.IPExternal {
			coveredIPSet[canon] = true
			observedTargetIPs[canon] = true
		}
	}

	var live []*provision.FloatingIP
	for _, f := range fips {
		if f == nil || f.OnNATGateway() {
			continue
		}
		if k := projectscope.CanonicalResourceIDKey(f.ID); k != "" && releaseIDSet[k] {
			if kind, canon, _ := provision.ClassifyIP(f.IPAddress); kind == provision.IPExternal {
				coveredIPSet[canon] = true
				observedTargetIPs[canon] = true
			}
			continue
		}
		live = append(live, f)
	}

	var targetID, targetName string
	var vmIfaceIDs []string
	var vmAddrs provision.VMAddressInfo
	if target != nil {
		targetID = strings.TrimSpace(target.ID)
		targetName = target.Name
		vmIfaceIDs = slices.Clone(target.InterfaceIDs)
		vmAddrs = target.ExternalAddresses()
		for _, ip := range vmAddrs.ExternalIPs {
			observedTargetIPs[ip] = true
		}
	}

	var extraVMIFIPs []provision.IfaceFloatingIP
	var allTargetIfaceFIPs []provision.IfaceFloatingIP
	for _, in := range vmAddrs.IfaceFIPs {
		noteObservedIP(in.IPAddress)
		allTargetIfaceFIPs = append(allTargetIfaceFIPs, in)
		if k := projectscope.CanonicalResourceIDKey(in.ID); k != "" && releaseIDSet[k] {
			if kind, canon, _ := provision.ClassifyIP(in.IPAddress); kind == provision.IPExternal {
				coveredIPSet[canon] = true
			}
			continue
		}
		if in.ID == "" {
			if kind, canon, _ := provision.ClassifyIP(in.IPAddress); kind == provision.IPExternal && coveredIPSet[canon] {
				continue
			}
		}
		extraVMIFIPs = append(extraVMIFIPs, in)
	}
	var unaccountedExtIPs []string
	for _, ip := range vmAddrs.ExternalIPs {
		if !coveredIPSet[ip] {
			unaccountedExtIPs = append(unaccountedExtIPs, ip)
		}
	}

	otherIfaceIDs := map[string]bool{}
	var extraIfaceFIPs []provision.IfaceFloatingIP
	var unknownIfaceFIPs []*provision.FloatingIP
	var ifaceListErr error
	if cloud != nil && targetID != "" {
		ifaces, ifErr := cloud.ListInterfaces(provision.WithCompleteList(ctx), projectID)
		if ifErr != nil {
			ifaceListErr = ifErr
		} else {
			for _, in := range ifaces {
				if in == nil {
					continue
				}
				if in.VMUnknown {
					if in.FloatingIP != nil {
						cp := &provision.FloatingIP{
							ID:        strings.TrimSpace(in.FloatingIP.ID),
							Name:      strings.TrimSpace(in.FloatingIP.Name),
							IPAddress: strings.TrimSpace(in.FloatingIP.IPAddress),
							State:     strings.TrimSpace(in.FloatingIP.State),
						}
						if k := projectscope.CanonicalResourceIDKey(cp.ID); k == "" || !releaseIDSet[k] {
							if cp.ID != "" || cp.IPAddress != "" {
								unknownIfaceFIPs = append(unknownIfaceFIPs, cp)
							}
						}
					}
					continue
				}
				if in.VM == nil || strings.TrimSpace(in.VM.ID) == "" {
					continue
				}
				if sameCanonicalID(in.VM.ID, targetID) {
					if id := strings.TrimSpace(in.ID); id != "" && !containsFold(vmIfaceIDs, id) {
						vmIfaceIDs = append(vmIfaceIDs, id)
					}
					if in.FloatingIP != nil {
						cp := provision.IfaceFloatingIP{
							ID:        strings.TrimSpace(in.FloatingIP.ID),
							Name:      strings.TrimSpace(in.FloatingIP.Name),
							IPAddress: strings.TrimSpace(in.FloatingIP.IPAddress),
							State:     strings.TrimSpace(in.FloatingIP.State),
						}
						noteObservedIP(cp.IPAddress)
						allTargetIfaceFIPs = append(allTargetIfaceFIPs, cp)
						if k := projectscope.CanonicalResourceIDKey(cp.ID); k != "" && releaseIDSet[k] {
							if kind, canon, _ := provision.ClassifyIP(cp.IPAddress); kind == provision.IPExternal {
								coveredIPSet[canon] = true
							}
							continue
						}
						if cp.ID == "" {
							if kind, canon, _ := provision.ClassifyIP(cp.IPAddress); kind == provision.IPExternal && coveredIPSet[canon] {
								continue
							}
						}
						if cp.ID != "" || cp.IPAddress != "" {
							extraIfaceFIPs = append(extraIfaceFIPs, cp)
						}
					}
				} else if id := projectscope.CanonicalResourceIDKey(in.ID); id != "" {
					otherIfaceIDs[id] = true
				}
			}
		}
	}

	allIfaceFIPs := append(slices.Clone(extraVMIFIPs), extraIfaceFIPs...)
	var bounds []*provision.FloatingIP
	var candidates []*provision.FloatingIP
	unknown := false
	seenBoundIDs := map[string]bool{}
	seenBoundIPs := map[string]bool{}
	addBound := func(f *provision.FloatingIP) {
		if f == nil {
			return
		}
		idKey := projectscope.CanonicalResourceIDKey(f.ID)
		kind, canon, _ := provision.ClassifyIP(f.IPAddress)
		if idKey != "" && seenBoundIDs[idKey] {
			return
		}
		if kind == provision.IPExternal && seenBoundIPs[canon] {
			if idKey == "" {
				return
			}
			for _, existing := range bounds {
				if existing != nil && existing.ID == "" && provision.SameExternalIP(existing.IPAddress, canon) {
					existing.ID = strings.TrimSpace(f.ID)
					if existing.Name == "" {
						existing.Name = strings.TrimSpace(f.Name)
					}
					if existing.State == "" {
						existing.State = strings.TrimSpace(f.State)
					}
					seenBoundIDs[idKey] = true
					return
				}
			}
		}
		cp := *f
		cp.ID = strings.TrimSpace(cp.ID)
		cp.IPAddress = strings.TrimSpace(cp.IPAddress)
		if idKey != "" {
			seenBoundIDs[idKey] = true
		}
		if kind == provision.IPExternal {
			seenBoundIPs[canon] = true
		}
		if cp.ID == "" {
			unknown = true
		}
		bounds = append(bounds, &cp)
	}
	seenCandIDs := map[string]bool{}
	addCandidate := func(f *provision.FloatingIP) {
		if f == nil {
			return
		}
		idKey := projectscope.CanonicalResourceIDKey(f.ID)
		if idKey != "" && seenCandIDs[idKey] {
			return
		}
		cp := *f
		cp.ID = strings.TrimSpace(cp.ID)
		cp.IPAddress = strings.TrimSpace(cp.IPAddress)
		if idKey != "" {
			seenCandIDs[idKey] = true
		}
		candidates = append(candidates, &cp)
	}

	conflictingIPs := ConflictingExternalIPs(fips, allTargetIfaceFIPs...)

	matchesIfaceByID := func(f *provision.FloatingIP) bool {
		fID := strings.TrimSpace(f.ID)
		if fID == "" {
			return false
		}
		for _, in := range allIfaceFIPs {
			if sameCanonicalID(fID, in.ID) {
				return true
			}
		}
		return false
	}
	matchesIfaceByIPOnly := func(f *provision.FloatingIP) bool {
		for _, in := range allIfaceFIPs {
			if in.ID == "" && provision.SameExternalIP(f.IPAddress, in.IPAddress) {
				return true
			}
		}
		return false
	}
	matchesObservedTargetIP := func(f *provision.FloatingIP) bool {
		kind, canon, _ := provision.ClassifyIP(f.IPAddress)
		return kind == provision.IPExternal && observedTargetIPs[canon]
	}

	for _, f := range live {
		fVMID, fVMState := f.BoundVM()
		fIfID, fIfState := f.BoundInterface()
		onTargetIface := fIfState == provision.RefID && containsFold(vmIfaceIDs, fIfID)
		directIfaceID := matchesIfaceByID(f)
		directBound := (fVMState == provision.RefID && sameCanonicalID(fVMID, targetID)) ||
			onTargetIface || directIfaceID
		fKind, fCanon, _ := provision.ClassifyIP(f.IPAddress)
		hasIPConflict := fKind == provision.IPExternal && conflictingIPs[fCanon]
		matchesAnyTargetIP := matchesObservedTargetIP(f)

		// Contradictory binding: f explicitly names another VM, yet also points
		// to one of target's interfaces, matches an interface FIP ID, or shares
		// any external IP observed on target (even if another UUID covers that IP).
		// Never auto-delete, never ignore: surface as unconfirmed candidate.
		if f.BoundToOtherVM(targetID) {
			if onTargetIface || directIfaceID || matchesAnyTargetIP {
				unknown = true
				addCandidate(f)
			}
			continue
		}

		// Contradictory/unknown f.VM shape (non-empty JSON without a parseable ID).
		if fVMState == provision.RefUnknown {
			unknown = true
			addCandidate(f)
			continue
		}

		// When two distinct non-empty UUIDs share the same external IP, only a
		// direct VM/interface/UUID binding confirms ownership; another UUID
		// sharing the target's IP without a direct binding stays an unconfirmed
		// conflicting candidate.
		if hasIPConflict && strings.TrimSpace(f.ID) != "" {
			if directBound {
				addBound(f)
				continue
			}
			if matchesAnyTargetIP {
				unknown = true
				addCandidate(f)
				continue
			}
		}

		boundToTarget := directBound || matchesIfaceByIPOnly(f) || hasSameExternalIP(unaccountedExtIPs, f.IPAddress)
		if boundToTarget {
			addBound(f)
			continue
		}

		if fIfState == provision.RefID && otherIfaceIDs[projectscope.CanonicalResourceIDKey(fIfID)] {
			continue
		}
		if provision.IsEvoFIPOf(f.Name, targetID, targetName) {
			if !f.Bound() && opts.IgnoreUnbound != nil && opts.IgnoreUnbound(f.Name) {
				continue
			}
			addCandidate(f)
			continue
		}
		// Any remaining bound FIP without a resolved VM owner (for example,
		// ListInterfaces failed, returned VMUnknown, omitted interface.id, or
		// carried no VM on that interface) cannot be disproved as belonging to
		// this VM.
		if f.Bound() && fVMState != provision.RefID {
			unknown = true
			addCandidate(f)
		}
	}

	for _, in := range allIfaceFIPs {
		idKey := projectscope.CanonicalResourceIDKey(in.ID)
		if idKey != "" && (seenBoundIDs[idKey] || seenCandIDs[idKey]) {
			continue
		}
		if idKey == "" {
			if kind, canon, _ := provision.ClassifyIP(in.IPAddress); kind == provision.IPExternal && (seenBoundIPs[canon] || hasCandidateIP(candidates, canon)) {
				continue
			}
		}
		addBound(&provision.FloatingIP{
			ID:        in.ID,
			Name:      in.Name,
			IPAddress: in.IPAddress,
			State:     in.State,
		})
	}
	for _, ip := range unaccountedExtIPs {
		if seenBoundIPs[ip] || hasCandidateIP(candidates, ip) {
			continue
		}
		unknown = true
		addBound(&provision.FloatingIP{IPAddress: ip})
	}
	for _, u := range unknownIfaceFIPs {
		unknown = true
		addCandidate(u)
	}
	for _, raw := range vmAddrs.UnknownIPs {
		unknown = true
		addCandidate(&provision.FloatingIP{IPAddress: raw})
	}

	res := RetainedFloatingIPCheck{
		Bounds:     bounds,
		Candidates: candidates,
		Unknown:    unknown,
	}
	if len(bounds) > 0 {
		res.Bound = bounds[0]
	}
	if len(candidates) > 0 {
		res.Candidate = candidates[0]
	}
	if ifaceListErr != nil {
		res.Err = ifaceListErr
		res.Unknown = true
	}
	res.Retained = len(bounds) > 0 || len(candidates) > 0 || res.Err != nil || res.Unknown
	return res
}

type destroyFIPPlan struct {
	checked         bool
	probe           state.DeploymentRecord
	fipErr          error
	fips            []*provision.FloatingIP
	listErr         error
	retainedCheck   RetainedFloatingIPCheck
	prior           PriorRetainedFIP
	priorUnresolved PriorRetainedFIP
}

// PriorUnknownClearedByList reports whether a complete ListFloatingIPs snapshot
// after VM deletion proves no unidentified floating IP can remain billed for
// vmID once releasedIDs are released. It fails closed unless every remaining
// floating IP is positively and consistently bound to another VM (in an active
// non-available state) or to a valid NAT gateway (with a non-empty gateway ID
// and no conflicting VM/interface binding).
func PriorUnknownClearedByList(vmID string, fips []*provision.FloatingIP, listErr error, releasedIDs ...string) bool {
	if listErr != nil || projectscope.Canonical(vmID) == "" {
		return false
	}
	for _, f := range fips {
		if f == nil {
			continue
		}
		if fID := strings.TrimSpace(f.ID); fID != "" && containsFold(releasedIDs, fID) {
			continue
		}
		if !fipConsistentlyBoundElsewhere(f, vmID) {
			return false
		}
	}
	return true
}

func fipConsistentlyBoundElsewhere(f *provision.FloatingIP, vmID string) bool {
	if f == nil || projectscope.Canonical(vmID) == "" {
		return false
	}
	if f.Available() {
		return false
	}
	fVMID, fVMState := f.BoundVM()
	fIfID, fIfState := f.BoundInterface()
	fNATID, fNATState := f.BoundNATGateway()

	if fVMState == provision.RefUnknown || fIfState == provision.RefUnknown || fNATState == provision.RefUnknown {
		return false
	}
	if (fVMState == provision.RefID && sameCanonicalID(fVMID, vmID)) ||
		(fIfState == provision.RefID && sameCanonicalID(fIfID, vmID)) {
		return false
	}

	st := strings.ToLower(strings.TrimSpace(f.State))
	if f.OnNATGateway() {
		if fNATState != provision.RefID || fNATID == "" {
			return false
		}
		if fVMState != provision.RefEmpty || fIfState != provision.RefEmpty {
			return false
		}
		return st == "" || st == "in_use" || st == "active" || st == "available"
	}

	if st != "in_use" && st != "active" {
		return false
	}
	return fVMState == provision.RefID && !sameCanonicalID(fVMID, vmID)
}

// PostDeleteRetainedFloatingIPs inspects a post-VM-deletion ListFloatingIPs
// snapshot for remaining non-released floating IPs that still reference vmID or
// carry an unreconciled evo name for vmID/vmName. Unrelated free addresses are
// ignored unless prior unknown uncertainty keeps them suspect via
// PriorUnknownClearedByList.
func PostDeleteRetainedFloatingIPs(vmID, vmName string, fips []*provision.FloatingIP, releasedIDs []string, ignoreUnbound func(string) bool) RetainedFloatingIPCheck {
	if projectscope.Canonical(vmID) == "" {
		return RetainedFloatingIPCheck{}
	}
	var candidates []*provision.FloatingIP
	for _, f := range fips {
		if f == nil {
			continue
		}
		if fID := strings.TrimSpace(f.ID); fID != "" && containsFold(releasedIDs, fID) {
			continue
		}
		if fipConsistentlyBoundElsewhere(f, vmID) {
			continue
		}
		fVMID, fVMState := f.BoundVM()
		fIfID, fIfState := f.BoundInterface()
		boundToTarget := (fVMState == provision.RefID && sameCanonicalID(fVMID, vmID)) ||
			(fIfState == provision.RefID && sameCanonicalID(fIfID, vmID))
		if boundToTarget {
			cp := *f
			cp.ID = strings.TrimSpace(cp.ID)
			cp.IPAddress = strings.TrimSpace(cp.IPAddress)
			candidates = append(candidates, &cp)
			continue
		}
		if provision.IsEvoFIPOf(f.Name, vmID, vmName) {
			if !f.Bound() && ignoreUnbound != nil && ignoreUnbound(f.Name) {
				continue
			}
			cp := *f
			cp.ID = strings.TrimSpace(cp.ID)
			cp.IPAddress = strings.TrimSpace(cp.IPAddress)
			candidates = append(candidates, &cp)
		}
	}
	if len(candidates) == 0 {
		return RetainedFloatingIPCheck{}
	}
	return RetainedFloatingIPCheck{
		Retained:   true,
		Candidate:  candidates[0],
		Candidates: candidates,
		Unknown:    true,
	}
}

func applyDestroyFIPPlanToPreview(shown *state.DeploymentRecord, plan destroyFIPPlan) {
	if shown == nil || !plan.checked {
		return
	}
	shown.FloatingIPID = plan.probe.FloatingIPID
	if plan.probe.VMIP != "" {
		shown.VMIP = plan.probe.VMIP
	}
	shown.LegacyFloatingIPPending = plan.probe.LegacyFloatingIPPending
	shown.FloatingIPResolutions = slices.Clone(plan.probe.FloatingIPResolutions)
}

func (e *Engine) reconcileDestroyFloatingIPs(ctx context.Context, sf *state.File, active *state.DeploymentRecord, vm *provision.VM, vmGone bool, vmName string, hasPrior func(string, string, string) PriorRetainedFIP, forPreview bool) destroyFIPPlan {
	if active == nil {
		return destroyFIPPlan{}
	}
	plan := destroyFIPPlan{
		probe: *active,
	}
	plan.probe.FloatingIPResolutions = slices.Clone(active.FloatingIPResolutions)
	if hasPrior != nil && active.VMID != "" {
		plan.prior = hasPrior(e.projectOf(active), active.VMID, firstNonEmpty(active.VMName, vmName))
	}
	if e.Cloud == nil {
		plan.priorUnresolved = plan.prior.UnresolvedExcluding(nonEmptySlice(plan.probe.FloatingIPID)...)
		return plan
	}
	callCtx := ctx
	if forPreview {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, PreviewLookupTimeout)
		defer cancel()
		if e.Auth != nil {
			tok, err := e.Auth.Token(callCtx)
			if err != nil {
				plan.priorUnresolved = plan.prior.UnresolvedExcluding(nonEmptySlice(plan.probe.FloatingIPID)...)
				return plan
			}
			e.Cloud.SetToken(tok.Value)
		}
	}
	plan.checked = true
	lost := floatingip.Of(sf, e.projectOf(active), active.VMName, active.VMID)
	fips, listErr := e.Cloud.ListFloatingIPs(provision.WithCompleteList(callCtx), e.projectOf(active))
	plan.fips = fips
	plan.listErr = listErr
	if plan.probe.FloatingIPID == "" && (plan.probe.VMID != "" || plan.probe.VMIP != "" || plan.probe.LegacyFloatingIPPending) {
		plan.fipErr = e.RecordLegacyFloatingIPFromList(&plan.probe, vm, fips, listErr, lost...)
	}
	var releaseIDs, releaseIPs []string
	if plan.probe.FloatingIPID != "" && plan.fipErr == nil {
		releaseIDs = []string{plan.probe.FloatingIPID}
		if provision.IsExternalIP(plan.probe.VMIP) {
			releaseIPs = []string{plan.probe.VMIP}
		}
	}
	priorLeft := plan.prior.UnresolvedExcluding(releaseIDs...)
	unresolvedPreviewReceipts := plan.probe.LegacyFloatingIPPending || len(lost) > 0 || e.StateHasUnresolvedDestroyAddressReceipts(sf, e.projectOf(&plan.probe), plan.probe.VMID)
	canClearUnknown := vmGone && plan.probe.VMID != "" && plan.fipErr == nil && !unresolvedPreviewReceipts &&
		PriorUnknownClearedByList(plan.probe.VMID, fips, listErr, releaseIDs...)
	plan.priorUnresolved, _ = priorLeft.ClearUnknown(canClearUnknown)
	if plan.fipErr != nil && (listErr != nil || len(plan.probe.FloatingIPResolutions) > 0) {
		if !plan.probe.LegacyFloatingIPPending {
			errToShow := plan.fipErr
			if listErr != nil {
				errToShow = listErr
			}
			plan.retainedCheck = RetainedFloatingIPCheck{Retained: true, Err: errToShow, Unknown: true}
		}
		return plan
	}
	if vmGone && plan.probe.VMID != "" && listErr == nil {
		plan.retainedCheck = PostDeleteRetainedFloatingIPs(plan.probe.VMID, firstNonEmpty(plan.probe.VMName, vmName), fips, releaseIDs, func(name string) bool {
			return e.ReconciledUnboundFloatingIP(&plan.probe, lost, name)
		})
	} else if !vmGone && plan.probe.VMID != "" {
		plan.retainedCheck = FindRetainedFloatingIPWithOptions(callCtx, e.Cloud, e.projectOf(active), localTargetVM(&plan.probe, vm, vmName), func() ([]*provision.FloatingIP, error) {
			return fips, listErr
		}, RetainedFloatingIPOptions{
			ReleaseIDs: releaseIDs,
			ReleaseIPs: releaseIPs,
			IgnoreUnbound: func(name string) bool {
				return e.ReconciledUnboundFloatingIP(&plan.probe, lost, name)
			},
		})
	}
	return plan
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

// A private-only VM may have its private address in VMIP. Emptiness, whitespace,
// or a non-routable address alone is not a receipt for a billed floating IP.
func recordedExternalIP(address string) bool {
	return provision.IsExternalOrUnknownIP(address)
}

func sameCanonicalID(a, b string) bool {
	ca := projectscope.Canonical(a)
	cb := projectscope.Canonical(b)
	return ca != "" && ca == cb
}

func containsFold(list []string, target string) bool {
	canon := projectscope.Canonical(target)
	if canon == "" {
		return false
	}
	for _, s := range list {
		if projectscope.Canonical(s) == canon {
			return true
		}
	}
	return false
}

func hasSameExternalIP(ips []string, candidate string) bool {
	for _, ip := range ips {
		if provision.SameExternalIP(ip, candidate) {
			return true
		}
	}
	return false
}

func hasCandidateIP(cands []*provision.FloatingIP, ip string) bool {
	for _, c := range cands {
		if c != nil && provision.SameExternalIP(c.IPAddress, ip) {
			return true
		}
	}
	return false
}

func nonEmptySlice(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return []string{strings.TrimSpace(s)}
}

func fipLabels(fips []*provision.FloatingIP) string {
	dedup := DedupFloatingIPs(fips)
	parts := make([]string, 0, len(dedup))
	for _, f := range dedup {
		if lbl := fipLabel(f.IPAddress, f.ID); lbl != "" {
			parts = append(parts, lbl)
		}
	}
	return strings.Join(parts, ", ")
}

func fipIDLabels(ids []string) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			parts = append(parts, strconv.Quote(id))
		}
	}
	return strings.Join(parts, ", ")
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
	if err != nil || detail == nil || (detail.ID != "" && detail.ID != vmID) {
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

// releaseFloatingIP releases only a recorded or verified ID.
func (e *Engine) releaseFloatingIP(ctx context.Context, rec *state.DeploymentRecord, primaryIfaceID ...string) error {
	projectID, fipID := e.projectOf(rec), rec.FloatingIPID
	if fipID == "" {
		return nil
	}
	ifaceID := ""
	if len(primaryIfaceID) > 0 {
		ifaceID = strings.TrimSpace(primaryIfaceID[0])
	}
	t := e.timings()
	var lastErr error
	for attempt := 0; attempt < fipReleaseAttempts; attempt++ {
		if rec.Status == "destroying" || rec.NeedsFIPReleaseCheck() || attempt > 0 {
			// A previous DELETE may have landed, the FIP binding was never
			// confirmed before SSH, or the address may now belong to another VM.
			fip, err := provision.ReadFloatingIPForCleanup(ctx, e.Cloud, fipID)
			if floatingip.ServiceNotFound(err) {
				e.Printer.StepDone(i18n.T("Floating IP already released", "Floating IP уже освобождён"))
				return nil
			}
			ownedOrFree := fip != nil && floatingip.FreeOrOf(rec.VMID)(*fip)
			if rec.NeedsFIPReleaseCheck() {
				// An unconfirmed floating IP requires a complete,
				// self-consistent cloud card proving safe ownership: never
				// auto-delete on detaching/deleting, mismatched interface ID,
				// or an available card without proven local IP provenance.
				ownedOrFree = unconfirmedFIPDeletable(fip, rec, ifaceID)
			}
			if err != nil || fip == nil || !sameCanonicalID(fip.ID, fipID) || DeletingState(fip.EffectiveState()) || fip.OnNATGateway() || !ownedOrFree {
				return unconfirmedFloatingIP(ctx, fipID, rec.ExpectedPublicIP())
			}
		}
		err := e.Cloud.DeleteFloatingIP(httpretry.Once(ctx), fipID, projectID)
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

var errFloatingIPReleaseUnconfirmed = i18n.Err("floating IP release not confirmed", "освобождение floating IP не подтверждено")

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
	if FinalDeleteState(status) && (rec.FloatingIPID != "" || provision.IsExternalIP(rec.VMIP)) {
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

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/pricing"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func saveAddressMarksCommitted(path string, before, after []state.LostFloatingIP) ([]state.LostFloatingIP, error) {
	if len(before) == 0 && len(after) == 0 {
		return nil, nil
	}
	var committed []state.LostFloatingIP
	err := state.Update(path, stateLockWait, func(f *state.File) error {
		committed = floatingip.ApplyCommitted(f, before, after)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return committed, nil
}

func saveAddressMarks(path string, before, after []state.LostFloatingIP) error {
	_, err := saveAddressMarksCommitted(path, before, after)
	return err
}

func withAddressMarksFlush(statePath string, reserve func(sf *state.File, flush func() error) error) (rerr, werr error) {
	sf, err := state.Read(statePath)
	if err != nil {
		sf = &state.File{}
	}
	lastSaved := slices.Clone(sf.LostFloatingIPs)
	var firstWerr error
	flush := func() error {
		cur := slices.Clone(sf.LostFloatingIPs)
		if slices.Equal(lastSaved, cur) {
			return nil
		}
		if err := saveAddressMarks(statePath, lastSaved, cur); err != nil {
			if firstWerr == nil {
				firstWerr = err
			}
			return err
		}
		lastSaved = cur
		return nil
	}
	rerr = reserve(sf, flush)
	if err := flush(); err != nil && firstWerr == nil {
		firstWerr = err
	}
	return rerr, firstWerr
}

func withProvisionAddressMarksFlush(ctx context.Context, path string, reserve func(sf *state.File, flush func() error) error) (error, error) {
	project := callProject(ctx)
	if project == "" {
		return withAddressMarksFlush(path, reserve)
	}
	sf, err := state.Read(path)
	if err != nil {
		return state.UnavailableError(err), nil
	}
	view := addressProjectView(sf, project)
	lastSaved := view.StoredAddressMarks()
	var firstWerr error
	flush := func() error {
		cur := view.StoredAddressMarks()
		if slices.Equal(lastSaved, cur) {
			return nil
		}
		if err := saveAddressMarks(path, lastSaved, cur); err != nil {
			if firstWerr == nil {
				firstWerr = err
			}
			return err
		}
		lastSaved = cur
		return nil
	}
	rerr := reserve(view, flush)
	if err := flush(); err != nil && firstWerr == nil {
		firstWerr = err
	}
	return rerr, firstWerr
}

func forgetProvisionAddressMark(ctx context.Context, path, projectID, fipID string) {
	if fipID == "" {
		return
	}
	project := callProject(ctx)
	if project == "" {
		project = projectID
	}
	_ = state.Update(path, stateLockWait, func(sf *state.File) error {
		floatingip.ForgetByID(sf, project, fipID)
		return nil
	})
}

func addressProjectView(sf *state.File, project string) *state.File {
	want := projectscope.Canonical(project)
	return sf.ProjectView(func(id string) bool { return projectscope.Canonical(id) == want })
}

// releaseTargetAddresses keeps the IDs of receipts that could not be settled
// in this directory, including when their cloud check succeeded but saving failed.
// Only receipts whose identity matches the preview-approved snapshot are passed
// to floatingip.ReleaseMarks; any new or modified receipts stay untouched for a
// new destroy preview and consent. approvedAfter returns the caller's
// preview-approved set adjusted only for this operation's own confirmed
// persistence changes (removed released receipts and resolved address IDs).
func releaseTargetAddresses(ctx context.Context, eng *engine.Engine, rec state.DeploymentRecord, project string, approved, approvedOnDisk []state.LostFloatingIP) (released, missing, approvedAfter []state.LostFloatingIP, ids []string, hasUnapproved bool, err error) {
	approvedAfter = slices.Clone(approvedOnDisk)
	path := state.DefaultPath(eng.StateDir)
	sf, err := state.Read(path)
	if err != nil {
		return nil, nil, approvedAfter, floatingip.ReceiptIDs(approved), false, err
	}
	if err := eng.CheckDestroyReceipt(sf, &rec, project); err != nil {
		// The refreshed snapshot can contain another profile's receipts.
		current := floatingip.ReceiptIDs(floatingip.Of(sf, project, rec.VMName, rec.VMID))
		ids = slices.DeleteFunc(floatingip.ReceiptIDs(approved), func(id string) bool { return !slices.Contains(current, id) })
		return nil, nil, approvedAfter, ids, false, err
	}
	currentMarks := floatingip.Of(sf, project, rec.VMName, rec.VMID)
	eligible, unapproved := partitionApprovedMarks(approved, currentMarks)
	var saveErr error
	var committed []state.LostFloatingIP
	if len(eligible) > 0 {
		before := slices.Clone(sf.LostFloatingIPs)
		released, missing, err = floatingip.ReleaseMarks(ctx, eng.Cloud, sf, project, rec.VMName, rec.VMID, rec.FloatingIPID, eligible)
		committed, saveErr = saveAddressMarksCommitted(path, before, sf.LostFloatingIPs)
		if saveErr == nil {
			approvedAfter = reconcileApprovedMarks(approvedOnDisk, released, committed)
		}
	}
	if len(unapproved) > 0 {
		hasUnapproved = true
		unapprovedErr := unapprovedDestroyReceiptsError()
		err = errors.Join(err, unapprovedErr)
	}
	remaining := floatingip.Of(sf, project, rec.VMName, rec.VMID)
	if saveErr != nil {
		remaining = append(remaining, released...)
	}
	return released, missing, approvedAfter, floatingip.ReceiptIDs(remaining), hasUnapproved, errors.Join(err, saveErr)
}

func unapprovedDestroyReceiptsError() error {
	return errors.New(i18n.T(
		"new or modified floating IP create receipts appeared after the preview and were left untouched; ask the person to review the new destroy preview before confirming",
		"после предпросмотра появились новые или изменённые квитанции floating IP — они оставлены нетронутыми; попросите человека проверить новый предпросмотр удаления перед подтверждением",
	))
}

func partitionApprovedMarks(approved, current []state.LostFloatingIP) (eligible, unapproved []state.LostFloatingIP) {
	used := make([]bool, len(approved))
	for _, cur := range current {
		matchedIdx := -1
		for i, app := range approved {
			if used[i] {
				continue
			}
			if sameApprovedReceipt(app, cur) {
				matchedIdx = i
				break
			}
		}
		if matchedIdx >= 0 {
			used[matchedIdx] = true
			if approved[matchedIdx].Conflict {
				cur.Conflict = true
			}
			eligible = append(eligible, cur)
		} else {
			unapproved = append(unapproved, cur)
		}
	}
	return eligible, unapproved
}

// partitionExactApprovedMarks splits current disk receipts under the state lock
// into receipts that exactly match approved (including Conflict) and any
// newly arrived or modified receipts that were never part of the approved set.
func partitionExactApprovedMarks(approved, current []state.LostFloatingIP) (matched, unapproved []state.LostFloatingIP) {
	used := make([]bool, len(approved))
	for _, cur := range current {
		matchedIdx := -1
		for i, app := range approved {
			if used[i] {
				continue
			}
			if sameApprovedReceipt(app, cur) && app.Conflict == cur.Conflict {
				matchedIdx = i
				break
			}
		}
		if matchedIdx >= 0 {
			used[matchedIdx] = true
			matched = append(matched, cur)
		} else {
			unapproved = append(unapproved, cur)
		}
	}
	return matched, unapproved
}

// reconcileApprovedMarks updates the preview-approved receipts with only this
// operation's own confirmed mutations: dropping receipts that were released and
// removed, and adopting address IDs that ReleaseMarks itself resolved and
// persisted onto disk.
func reconcileApprovedMarks(approved, released, committed []state.LostFloatingIP) []state.LostFloatingIP {
	usedReleased := make([]bool, len(released))
	out := make([]state.LostFloatingIP, 0, len(approved))
	for _, app := range approved {
		wasReleased := false
		for i, rel := range released {
			if usedReleased[i] {
				continue
			}
			if sameApprovedReceiptOrResolvedID(app, rel) {
				usedReleased[i] = true
				wasReleased = true
				break
			}
		}
		if wasReleased {
			continue
		}
		if app.ID == "" && app.Attempt != "" {
			for _, cur := range committed {
				if cur.ID != "" && cur.Conflict == app.Conflict && sameApprovedReceiptOrResolvedID(app, cur) {
					app.ID = cur.ID
					break
				}
			}
		}
		out = append(out, app)
	}
	return out
}

func sameApprovedReceiptOrResolvedID(app, cur state.LostFloatingIP) bool {
	if app.ID == "" && cur.ID != "" {
		app.ID = cur.ID
	}
	return sameApprovedReceipt(app, cur)
}

func sameApprovedReceipt(a, b state.LostFloatingIP) bool {
	return floatingip.SameReceiptIdentity(a, b)
}

func destroyTargetLostPreviewKey(statePath, projectID, vmID string, releaseIP, explicitRelease bool) string {
	if statePath == "" || vmID == "" {
		return ""
	}
	return fmt.Sprintf("destroy:%s:%s:%s:%t:%t", statePath, projectscope.Canonical(projectID), vmID, releaseIP, explicitRelease)
}

func destroyTargetLostPreviewSig(marks []state.LostFloatingIP) string {
	h := sha256.New()
	fmt.Fprintf(h, "n=%d\n", len(marks))
	for _, m := range marks {
		var sa, key string
		if m.CreatedBy != nil {
			sa, key = m.CreatedBy.ServiceAccountID, m.CreatedBy.KeyID
		}
		fmt.Fprintf(h, "%q|%q|%q|%q|%q|%q|%q|%t|%t|%q|%q\n",
			m.ProjectID, m.ID, m.Name, m.VMName, m.VMID, m.Attempt,
			m.RequestedAt.UTC().Format(time.RFC3339Nano), m.Answered, m.Conflict, sa, key)
	}
	return "destroy-lost:" + hex.EncodeToString(h.Sum(nil)[:16])
}

func destroyTargetPreviewSig(marks []state.LostFloatingIP, primary engine.DestroyFIPPreviewDecision) string {
	// A conditional release authorizes a fresh binding check for this ID.
	// Execution still requires a matching owner before releasing it.
	if primary.RecheckBinding {
		primary.Action = engine.DestroyFIPRelease
	}
	return fmt.Sprintf("primary=%s|id=%q|%s", primary.Action, primary.ID, destroyTargetLostPreviewSig(marks))
}

func parseDestroyTargetPreviewSig(sig string) (action engine.DestroyFIPPreviewAction, id, lostPart string) {
	if rest, ok := strings.CutPrefix(sig, "primary="); ok {
		if actStr, afterAct, ok := strings.Cut(rest, "|id="); ok {
			if idQuoted, lp, ok := strings.Cut(afterAct, "|"); ok {
				if u, err := strconv.Unquote(idQuoted); err == nil {
					return engine.DestroyFIPPreviewAction(actStr), u, lp
				}
			}
		}
	}
	return "", "", sig
}

func destroyTargetPreviewSigMatches(prior, current string) bool {
	if prior == current {
		return true
	}
	priorAct, priorID, priorLost := parseDestroyTargetPreviewSig(prior)
	curAct, curID, curLost := parseDestroyTargetPreviewSig(current)
	if priorLost != curLost {
		return false
	}
	if curAct == engine.DestroyFIPRelease {
		return priorAct == engine.DestroyFIPRelease && priorID == curID
	}
	return true
}

func inspectHeldFIP(ctx context.Context, eng *engine.Engine, rec *state.DeploymentRecord) engine.HeldFIPSnapshot {
	readCtx, cancel := callEndCtx(ctx)
	defer cancel()
	return eng.InspectHeldFIP(readCtx, rec.FloatingIPID, rec.VMID, rec.VMIP)
}

// plannedBootFloatingIP previews the boot floating IP step for provision:
// it returns the floating IP name that CreateBootFIP will reuse or reserve
// (matching Settle, leftBootFIP, or FreeName), whether the cloud list was
// checked, and any AskError from an unresolved receipt. It reads only; marks
// are not mutated.
func plannedBootFloatingIP(ctx context.Context, eng *engine.Engine, projectID, vmName string) engine.BootFIPPreview {
	sf, receiptProject := receiptSnapshot(ctx, eng, projectID)
	readCtx, cancel := callEndCtx(ctx)
	defer cancel()
	return eng.InspectBootFIP(readCtx, projectID, receiptProject, vmName, sf)
}

// plannedAdoptedFloatingIP previews the post-boot floating IP step when
// provision continues an already recorded creating VM (same rule as
// AssignFloatingIPNamed / giveFloatingIP).
func plannedAdoptedFloatingIP(ctx context.Context, eng *engine.Engine, projectID, vmID, vmName, recordedFIPID string) engine.BootFIPPreview {
	return plannedAdoptedFloatingIPWithBase(ctx, eng, projectID, vmID, vmName, recordedFIPID, "")
}

func plannedAdoptedFloatingIPWithBase(ctx context.Context, eng *engine.Engine, projectID, vmID, vmName, recordedFIPID, fipBase string) engine.BootFIPPreview {
	sf, receiptProject := receiptSnapshot(ctx, eng, projectID)
	readCtx, cancel := callEndCtx(ctx)
	defer cancel()
	return eng.InspectVMFloatingIPWithBase(readCtx, projectID, receiptProject, vmID, vmName, recordedFIPID, fipBase, sf)
}

func receiptSnapshot(ctx context.Context, eng *engine.Engine, projectID string) (*state.File, string) {
	sf, err := eng.ReadDeploymentView()
	if err != nil {
		sf = nil
	}
	receiptProject := projectID
	if project := callProject(ctx); project != "" {
		receiptProject = project
		if sf != nil {
			sf = addressProjectView(sf, project)
		}
	}
	return sf, receiptProject
}

// deployApplyFIPPlan is the unified floating IP selection shared by
// previewDeployApply and applyWithPlanLock: target VM identity, primary
// interface, already attached IP or plan.Network.AttachFIPID, lost-address
// receipts, and occupied cloud floating IP names.
type deployApplyFIPPlan struct {
	Name           string
	ID             string
	TargetVMID     string
	Reused         bool
	Attached       bool
	Foreign        bool
	OmitPreviewKey bool
	Ask            *floatingip.AskError
	Checked        bool
	VMListChecked  bool
	Err            error
}

func (p deployApplyFIPPlan) fipAction() string {
	if p.Attached {
		return "attached"
	}
	if p.Foreign {
		return "foreign"
	}
	if p.Reused {
		return "reuse"
	}
	if !p.Checked && p.Err != nil {
		return "unchecked"
	}
	return "create"
}

func (p deployApplyFIPPlan) previewAction() string {
	if p.Attached {
		return "attached"
	}
	if p.Foreign {
		return "foreign"
	}
	if p.Reused {
		return "reuse"
	}
	return ""
}

func (p deployApplyFIPPlan) vmAction() string {
	if p.TargetVMID != "" {
		return "adopt"
	}
	return "create"
}

func sigVMAction(sig string) string {
	if rest, ok := strings.CutPrefix(sig, "vm="); ok {
		action, _, _ := strings.Cut(rest, "|")
		return action
	}
	return ""
}

func (p deployApplyFIPPlan) sig() string {
	vmAction := p.vmAction()
	action := p.fipAction()
	if p.OmitPreviewKey {
		return fmt.Sprintf("vm=%s|vm_id=%q|reused|action=%s|id=%q", vmAction, p.TargetVMID, action, p.ID)
	}
	return fmt.Sprintf("vm=%s|vm_id=%q|action=%s|id=%q|fip=%q", vmAction, p.TargetVMID, action, p.ID, p.Name)
}

func sigFIPAction(sig string) string {
	_, after, ok := strings.Cut(sig, "|action=")
	if !ok {
		return ""
	}
	action, _, _ := strings.Cut(after, "|")
	return action
}

func sigTargetVMID(sig string) string {
	const prefix = "|vm_id="
	_, after, ok := strings.Cut(sig, prefix)
	if !ok {
		return ""
	}
	quoted, _, _ := strings.Cut(after, "|")
	id, err := strconv.Unquote(quoted)
	if err != nil {
		return ""
	}
	return id
}

func sigIsOmitPreviewKey(sig, id string) bool {
	if strings.Contains(sig, "|reused|") {
		return true
	}
	return sig == fmt.Sprintf("reused|id=%q", id)
}

func sigFIPName(sig string) string {
	const prefix = "|fip="
	_, after, ok := strings.Cut(sig, prefix)
	if !ok {
		return ""
	}
	name, err := strconv.Unquote(after)
	if err != nil {
		return ""
	}
	return name
}

// settleStateForTarget returns the state view whose receipts apply to
// targetVMID: when targetVMID is empty (a new VM has not been created yet),
// receipts bound to an earlier VM's ID cannot match the new VM and are
// excluded from Settle while remaining in sf for FreeName collision avoidance.
func settleStateForTarget(sf *state.File, projectID, vmName, targetVMID string) *state.File {
	if sf == nil || targetVMID != "" {
		return sf
	}
	want := projectscope.Canonical(projectID)
	var filtered []state.LostFloatingIP
	for _, m := range sf.LostFloatingIPs {
		if projectscope.Canonical(m.ProjectID) == want && m.VMName == vmName && m.VMID == "" {
			filtered = append(filtered, m)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return &state.File{LostFloatingIPs: filtered}
}

// resolveDeployApplyTargetVM finds an existing VM that deploy_apply would
// continue/adopt for plan (explicit continuedID, pending deploy attempt, or
// folder-owned adoptable VM), independent of whether the plan uses a floating IP.
func resolveDeployApplyTargetVM(ctx context.Context, eng *engine.Engine, plan *deployplan.Plan, continuedID string, forExecute bool) (targetVMID string, listChecked bool) {
	if continuedID != "" {
		return continuedID, true
	}
	sf, _ := receiptSnapshot(ctx, eng, plan.ProjectID)
	owned := folderVMs(eng)
	hasLocalCandidate := false
	var pendingAttempts []state.DeployAccessAttempt
	if sf != nil {
		pendingAttempts = sf.PendingDeployAttempts(plan.ProjectID, plan.PlanID)
		if len(pendingAttempts) > 0 {
			hasLocalCandidate = true
		}
		for _, d := range sf.ActiveDeployments() {
			if d.VMName == plan.VM.Name && sameCallProject(ctx, d.ProjectID, plan.ProjectID) {
				hasLocalCandidate = true
			}
		}
	}
	if !forExecute && !hasLocalCandidate {
		return "", false
	}
	if eng.Cloud == nil {
		return "", false
	}
	lctx, cancel := context.WithTimeout(ctx, engine.PreviewLookupTimeout)
	defer cancel()
	if eng.Auth != nil {
		tok, terr := eng.Auth.Token(lctx)
		if terr != nil {
			return "", false
		}
		eng.Cloud.SetToken(tok.Value)
	}
	vms, verr := eng.Cloud.ListVMsInProject(pager.InventoryRead(lctx), plan.ProjectID)
	if verr != nil {
		return "", false
	}
	for _, a := range pendingAttempts {
		found := provision.MatchCreatedVM(vms, plan.ProjectID, plan.VM.Name, plan.CreatedAt, a.Description)
		if found != nil && deployplan.ValidCreatedVMID(found.ID, plan) {
			return found.ID, true
		}
	}
	if len(pendingAttempts) == 0 {
		planCheck := *plan
		planCheck.Owned = owned
		for _, v := range vms {
			if v != nil && v.Name == plan.VM.Name && deployplan.AdoptableVM(&planCheck, v) {
				if v.Status == "creating" && !isUUID(v.ID) {
					// A malformed ID cannot be a target for carried consent.
					// Leave the create guard in place for the execution read.
					return "", true
				}
				return v.ID, true
			}
		}
	}
	return "", true
}

// resolveDeployApplyFloatingIP computes the floating IP step for deploy_apply
// using the same target-VM, interface, AttachFIPID, receipt, and cloud-list
// rules as deployplan.ApplyWithOptions and deployplan.ensureFloatingIP.
// When forExecute is false (preview) and there are no local receipts, local
// target VMs, or AttachFIPID, no cloud call is made.
func resolveDeployApplyFloatingIP(ctx context.Context, eng *engine.Engine, plan *deployplan.Plan, continuedID string, forExecute bool) (res deployApplyFIPPlan) {
	targetVMID := continuedID
	vmListChecked := false
	defer func() {
		if res.TargetVMID == "" {
			res.TargetVMID = targetVMID
		}
		if vmListChecked {
			res.VMListChecked = true
		}
	}()
	base := provision.FitName(plan.VM.Name, "-fip")
	sf, receiptProject := receiptSnapshot(ctx, eng, plan.ProjectID)
	owned := folderVMs(eng)
	hasLocalCandidate := continuedID != ""
	hasContinuationRecord := false
	var pendingAttempts []state.DeployAccessAttempt
	if sf != nil {
		pendingAttempts = sf.PendingDeployAttempts(plan.ProjectID, plan.PlanID)
		if len(pendingAttempts) > 0 {
			hasLocalCandidate = true
		}
		for _, d := range sf.ActiveDeployments() {
			if continuedID != "" && d.VMID == continuedID && d.PlanID == plan.PlanID && sameCallProject(ctx, d.ProjectID, plan.ProjectID) {
				hasContinuationRecord = true
			}
			if (continuedID != "" && d.VMID == continuedID) || (d.VMName == plan.VM.Name && sameCallProject(ctx, d.ProjectID, plan.ProjectID)) {
				hasLocalCandidate = true
			}
		}
	}
	allMarks := floatingip.Of(sf, receiptProject, plan.VM.Name, "")
	if !forExecute && len(allMarks) == 0 && plan.Network.AttachFIPID == "" && !hasLocalCandidate {
		return deployApplyFIPPlan{Name: floatingip.NameFor(sf, receiptProject, base)}
	}
	if eng.Cloud == nil {
		if plan.Network.AttachFIPID != "" {
			return deployApplyFIPPlan{ID: plan.Network.AttachFIPID, Reused: true, OmitPreviewKey: true}
		}
		return deployApplyFIPPlan{Name: floatingip.NameFor(sf, receiptProject, base)}
	}
	lctx, cancel := context.WithTimeout(ctx, engine.PreviewLookupTimeout)
	defer cancel()
	if eng.Auth != nil {
		tok, terr := eng.Auth.Token(lctx)
		if terr != nil {
			settleSF := settleStateForTarget(sf, receiptProject, plan.VM.Name, "")
			_, ask := floatingip.PeekSettle(nil, settleSF, receiptProject, plan.VM.Name, "", deployplan.FloatingIPMatch("", ""))
			return deployApplyFIPPlan{
				Name: floatingip.NameFor(sf, receiptProject, base),
				Ask:  ask,
				Err:  terr,
			}
		}
		eng.Cloud.SetToken(tok.Value)
	}

	if targetVMID == "" && (len(pendingAttempts) > 0 || forExecute || hasLocalCandidate || len(allMarks) > 0) {
		// Read the project's VM list at most once under the caller-bounded
		// context, then match pending deploy attempts and adoptable VMs in memory.
		vms, verr := eng.Cloud.ListVMsInProject(pager.InventoryRead(lctx), plan.ProjectID)
		if verr == nil {
			vmListChecked = true
			for _, a := range pendingAttempts {
				found := provision.MatchCreatedVM(vms, plan.ProjectID, plan.VM.Name, plan.CreatedAt, a.Description)
				if found != nil && deployplan.ValidCreatedVMID(found.ID, plan) {
					targetVMID = found.ID
					break
				}
			}
			if targetVMID == "" && len(pendingAttempts) == 0 {
				planCheck := *plan
				planCheck.Owned = owned
				for _, v := range vms {
					if v != nil && v.Name == plan.VM.Name && deployplan.AdoptableVM(&planCheck, v) {
						targetVMID = v.ID
						break
					}
				}
			}
		} else if lctx.Err() != nil {
			settleSF := settleStateForTarget(sf, receiptProject, plan.VM.Name, "")
			_, ask := floatingip.PeekSettle(nil, settleSF, receiptProject, plan.VM.Name, "", deployplan.FloatingIPMatch("", ""))
			return deployApplyFIPPlan{
				Name: floatingip.NameFor(sf, receiptProject, base),
				Ask:  ask,
				Err:  verr,
			}
		}
	}
	var recordedFIPID, pendingFIPID string
	var recordedFIPOwned, recordedFIPConflict bool
	if targetVMID != "" && sf != nil {
		recordedFIPID, _, recordedFIPOwned, _, pendingFIPID, _, recordedFIPConflict = recordedPlanFIPState(sf, plan, targetVMID)
	}
	continuing := targetVMID != "" && plan.Continuation != nil && plan.Continuation.VMID == targetVMID
	if continuing && !hasContinuationRecord && recordedFIPID == "" && pendingFIPID == "" {
		// The plan can outlive state.json, but a surviving deployment record
		// with a cleared address requires a new preview before paid creation.
		recordedFIPID = strings.TrimSpace(plan.Continuation.FloatingIPID)
	}
	if id := plan.Network.AttachFIPID; continuedID != "" && id != "" && pendingFIPID == "" &&
		(recordedFIPID == "" || provision.SameFloatingIPID(id, recordedFIPID)) && !recordedFIPOwned && len(allMarks) == 0 {
		// A continuation with an explicit external address pins both IDs.
		// Apply checks the VM, list and card together, before ports or SSH,
		// so a failed read retains the unconfirmed address for recovery.
		return deployApplyFIPPlan{ID: id, Reused: true, OmitPreviewKey: true}
	}
	var fips []*provision.FloatingIP
	var listErr error
	fipsLoaded := false
	loadFIPs := func() ([]*provision.FloatingIP, error) {
		if !fipsLoaded {
			fips, listErr = eng.Cloud.ListFloatingIPs(pager.InventoryRead(lctx), plan.ProjectID)
			fipsLoaded = true
		}
		if listErr != nil {
			return nil, listErr
		}
		return fips, nil
	}
	type cachedFIPRead struct {
		f   *provision.FloatingIP
		err error
	}
	fipCache := map[string]cachedFIPRead{}
	cachedGetFIP := func(id string) (*provision.FloatingIP, error) {
		if id == "" {
			return nil, nil
		}
		if c, ok := fipCache[id]; ok {
			return c.f, c.err
		}
		f, gerr := eng.Cloud.GetFloatingIP(lctx, id)
		fipCache[id] = cachedFIPRead{f: f, err: gerr}
		return f, gerr
	}
	var detail *provision.VMDetail
	var detailErr error
	var binding floatingip.VMBindingResult
	if targetVMID != "" {
		detail, detailErr = eng.CheckedVMDetail(lctx, targetVMID)
		if provision.IsVMIDMismatch(detailErr) {
			return deployApplyFIPPlan{Name: floatingip.FreeName(sf, nil, receiptProject, base), Err: detailErr}
		}
		if continuing && clierrors.Reason(detailErr) == clierrors.CodeVMNotFound {
			return deployApplyFIPPlan{ID: recordedFIPID, OmitPreviewKey: true, Err: detailErr}
		}
		if !forExecute && clierrors.Reason(detailErr) == clierrors.CodeVMNotFound {
			// A gone VM's free address is no longer an attached address.
			// Keep the VM pin; a preview cannot authorize its replacement.
			list, err := loadFIPs()
			return deployApplyFIPPlan{Name: floatingip.FreeName(sf, list, receiptProject, base), Checked: err == nil, Err: err}
		}
		expectedID := firstNonEmptyStr(recordedFIPID, pendingFIPID, plan.Network.AttachFIPID)
		primary := detail.ExplicitPrimaryInterface()
		_, mismatch, missing := detail.PrimaryFloatingIPMismatch(expectedID, false)
		if primary == nil || strings.TrimSpace(primary.ID) == "" || detail.ConflictingFloatingIPInterface() != nil || mismatch != "" || missing {
			// Never read an address before identifying its interface. Apply
			// reports a partial result with the original ID and recovery hint.
			return deployApplyFIPPlan{ID: expectedID, Reused: expectedID != "", OmitPreviewKey: true}
		}
		boundList, boundListErr := loadFIPs()
		if boundListErr != nil && provision.IsIncompleteList(boundListErr) {
			return deployApplyFIPPlan{
				Name:    floatingip.FreeName(sf, nil, receiptProject, base),
				Checked: false,
				Err:     boundListErr,
			}
		}
		binding = floatingip.ResolveVMBound(detail, targetVMID, boundList)
		trackedIDs := []string{recordedFIPID, plan.Network.AttachFIPID, pendingFIPID}
		for _, m := range allMarks {
			if m.ID != "" {
				trackedIDs = append(trackedIDs, m.ID)
			}
		}
		binding.CheckTrackedIDs(trackedIDs...)
		if binding.Ambiguous && !binding.IsSingleTrackedConflict(recordedFIPID, plan.Network.AttachFIPID, pendingFIPID) {
			return deployApplyFIPPlan{
				Name:    floatingip.FreeName(sf, boundList, receiptProject, base),
				Checked: false,
				Err:     binding.AmbiguousErr(targetVMID),
			}
		}
		if continuing && recordedFIPID != "" && !recordedFIPOwned && !recordedFIPConflict &&
			provision.SameFloatingIPID(plan.Continuation.FloatingIPID, recordedFIPID) &&
			plan.Network.AttachFIPID == "" && pendingFIPID == "" && binding.Attached == nil {
			// The unfinished plan already identifies the single address to
			// check. Its card must be read during Apply, before opening ports.
			return deployApplyFIPPlan{ID: recordedFIPID, Reused: true, OmitPreviewKey: true}
		}
		if detail != nil {
			// Validate all nested interface FIPs that omit state/status against
			// their full cloud card BEFORE returning Attached=true.
			nestedForeign := map[string]bool{}
			for _, in := range detail.Interfaces {
				if in.FloatingIP == nil || in.FloatingIP.EffectiveState() != "" {
					continue
				}
				full, ferr := binding.NestedCard(in, targetVMID, cachedGetFIP, loadFIPs)
				if ferr != nil {
					return deployApplyFIPPlan{ID: in.FloatingIP.ID, Name: in.FloatingIP.Name, OmitPreviewKey: true, Checked: false, Err: ferr}
				}
				if full != nil && binding.CardBoundToOther(full, targetVMID) {
					nestedForeign[in.FloatingIP.ID] = true
				}
			}
			for _, in := range detail.Interfaces {
				if in.FloatingIP == nil || (in.FloatingIP.IPAddress == "" && in.FloatingIP.ID == "") {
					continue
				}
				st := strings.ToLower(in.FloatingIP.EffectiveState())
				if provision.DeletingState(st) || st == "detaching" || strings.HasPrefix(st, "error") {
					continue
				}
				id := in.FloatingIP.ID
				if id != "" && nestedForeign[id] {
					continue
				}
				if (recordedFIPID == "" || id == recordedFIPID) && (plan.Network.AttachFIPID == "" || id == plan.Network.AttachFIPID) && (pendingFIPID == "" || id == pendingFIPID) {
					return deployApplyFIPPlan{ID: id, Name: in.FloatingIP.Name, Reused: true, Attached: true, OmitPreviewKey: true, Checked: true}
				}
			}
		}
	} else if plan.Network.AttachFIPID != "" {
		boundList, boundListErr := loadFIPs()
		if boundListErr != nil && provision.IsIncompleteList(boundListErr) {
			return deployApplyFIPPlan{
				Name:    floatingip.FreeName(sf, nil, receiptProject, base),
				Checked: false,
				Err:     boundListErr,
			}
		}
		if boundListErr == nil {
			b := floatingip.ResolveVMBound(nil, "", boundList)
			b.CheckTrackedIDs(plan.Network.AttachFIPID)
			if b.Ambiguous {
				return deployApplyFIPPlan{
					Name:    floatingip.FreeName(sf, boundList, receiptProject, base),
					Checked: false,
					Err:     b.AmbiguousErr(""),
				}
			}
		}
	}
	isBoundToTarget := func(f *provision.FloatingIP) bool {
		if f == nil || targetVMID == "" {
			return false
		}
		return binding.CardBoundToTarget(f, targetVMID)
	}
	missingCardErr := func(id string) error {
		return clierrors.New(clierrors.CodeAPIError,
			i18n.Tf("floating IP %q read returned no card", "чтение floating IP %q не вернуло карточку", id), "")
	}
	if plan.Network.AttachFIPID != "" {
		if f, gerr := cachedGetFIP(plan.Network.AttachFIPID); gerr == nil && f != nil && f.ID == plan.Network.AttachFIPID {
			if binding.CardSelfContradicts(f, targetVMID) {
				return deployApplyFIPPlan{ID: f.ID, Name: f.Name, Checked: false, Err: floatingip.CardContradictionErr(f, targetVMID)}
			}
			if targetVMID != "" && detailErr != nil && f.Bound() && f.BoundVMID() == "" {
				return deployApplyFIPPlan{ID: f.ID, Name: f.Name, OmitPreviewKey: true, Checked: false, Err: detailErr}
			}
			bound := isBoundToTarget(f)
			foreign := binding.CardBoundToOther(f, targetVMID)
			return deployApplyFIPPlan{ID: f.ID, Name: f.Name, Reused: true, Attached: bound, Foreign: foreign, OmitPreviewKey: true, Checked: true}
		} else if gerr != nil && !floatingip.ServiceNotFound(gerr) {
			return deployApplyFIPPlan{ID: plan.Network.AttachFIPID, OmitPreviewKey: true, Checked: false, Err: gerr}
		} else if gerr == nil {
			return deployApplyFIPPlan{ID: plan.Network.AttachFIPID, OmitPreviewKey: true, Checked: false, Err: missingCardErr(plan.Network.AttachFIPID)}
		}
	}
	if recordedFIPID != "" {
		if f, gerr := cachedGetFIP(recordedFIPID); gerr == nil && f != nil && f.ID == recordedFIPID {
			if binding.CardSelfContradicts(f, targetVMID) {
				return deployApplyFIPPlan{ID: f.ID, Name: f.Name, Checked: false, Err: floatingip.CardContradictionErr(f, targetVMID)}
			}
			if targetVMID != "" && detailErr != nil && f.Bound() && f.BoundVMID() == "" {
				return deployApplyFIPPlan{ID: f.ID, Name: f.Name, OmitPreviewKey: true, Checked: false, Err: detailErr}
			}
			bound := isBoundToTarget(f)
			foreign := binding.CardBoundToOther(f, targetVMID)
			return deployApplyFIPPlan{ID: f.ID, Name: f.Name, Reused: true, Attached: bound, Foreign: foreign, OmitPreviewKey: true, Checked: true}
		} else if recordedFIPConflict && floatingip.ServiceNotFound(gerr) {
			// A previously observed foreign-binding conflict on recordedFIPID
			// survives a subsequent 404: hold recordedFIPID so apply reports
			// the conflict instead of proposing or creating a new floating IP.
			return deployApplyFIPPlan{ID: recordedFIPID, Reused: true, OmitPreviewKey: true, Checked: true}
		} else if !floatingip.ServiceNotFound(gerr) {
			if gerr == nil {
				gerr = missingCardErr(recordedFIPID)
			}
			return deployApplyFIPPlan{ID: recordedFIPID, OmitPreviewKey: true, Checked: false, Err: gerr}
		}
	}
	if pendingFIPID != "" && pendingFIPID != plan.Network.AttachFIPID && pendingFIPID != recordedFIPID {
		if f, gerr := cachedGetFIP(pendingFIPID); gerr == nil && f != nil && f.ID == pendingFIPID {
			if binding.CardSelfContradicts(f, targetVMID) {
				return deployApplyFIPPlan{ID: f.ID, Name: f.Name, Checked: false, Err: floatingip.CardContradictionErr(f, targetVMID)}
			}
			if targetVMID != "" && detailErr != nil && f.Bound() && f.BoundVMID() == "" {
				return deployApplyFIPPlan{ID: f.ID, Name: f.Name, OmitPreviewKey: true, Checked: false, Err: detailErr}
			}
			bound := isBoundToTarget(f)
			foreign := binding.CardBoundToOther(f, targetVMID)
			return deployApplyFIPPlan{ID: f.ID, Name: f.Name, Reused: true, Attached: bound, Foreign: foreign, OmitPreviewKey: true, Checked: true}
		} else if recordedFIPConflict && floatingip.ServiceNotFound(gerr) {
			return deployApplyFIPPlan{ID: pendingFIPID, Reused: true, OmitPreviewKey: true, Checked: true}
		} else if !floatingip.ServiceNotFound(gerr) {
			if gerr == nil {
				gerr = missingCardErr(pendingFIPID)
			}
			return deployApplyFIPPlan{ID: pendingFIPID, OmitPreviewKey: true, Checked: false, Err: gerr}
		}
	}

	list, lerr := loadFIPs()
	if lerr != nil && provision.IsIncompleteList(lerr) {
		return deployApplyFIPPlan{
			Name:    floatingip.FreeName(sf, nil, receiptProject, base),
			Checked: false,
			Err:     lerr,
		}
	}
	checked := lerr == nil
	if !checked {
		list = nil
	}
	settleSF := settleStateForTarget(sf, receiptProject, plan.VM.Name, targetVMID)
	own := deployplan.FloatingIPMatch(targetVMID, binding.IfaceIDs...)
	if f, ask := floatingip.PeekSettle(list, settleSF, receiptProject, plan.VM.Name, targetVMID, own); f != nil {
		if targetVMID != "" && detailErr != nil {
			errOut := lerr
			if errOut == nil {
				errOut = detailErr
			}
			return deployApplyFIPPlan{Name: f.Name, ID: f.ID, Reused: false, Checked: false, Err: errOut}
		}
		return deployApplyFIPPlan{Name: f.Name, ID: f.ID, Reused: true, Attached: isBoundToTarget(f), Checked: checked, Err: lerr}
	} else if ask != nil {
		return deployApplyFIPPlan{
			Name:    floatingip.FreeName(sf, list, receiptProject, base),
			Ask:     ask,
			Checked: checked,
			Err:     lerr,
		}
	}
	if checked && targetVMID != "" && binding.Attached != nil {
		if detailErr != nil {
			return deployApplyFIPPlan{ID: binding.Attached.ID, Name: binding.Attached.Name, Reused: false, OmitPreviewKey: true, Checked: false, Err: detailErr}
		}
		return deployApplyFIPPlan{ID: binding.Attached.ID, Name: binding.Attached.Name, Reused: true, Attached: true, OmitPreviewKey: true, Checked: true}
	}
	return deployApplyFIPPlan{
		Name:    floatingip.FreeName(sf, list, receiptProject, base),
		Checked: checked,
		Err:     lerr,
	}
}

// addressQuestion is the answer of a call of tool that would reserve a
// floating IP while the address of an earlier call with no answer is not
// listed: the question of the call — answer, its preview with the price,
// when the call has one — with the address named in it, in the field and
// by the mechanism of a cut call (interrupted, read_tool). Nothing was sent.
// Over MCP the question goes to the model, which is told to ask the person:
// the mark is answered now (closeAsked does so for a cut call), so the call
// with confirmed that follows reserves the address. A command of the CLI asks
// the person itself and answers it when they do (CutCallAnswered).
func addressQuestionReadOnly(ctx context.Context, tool string, ask *floatingip.AskError, answer map[string]any) string {
	m := ask.Mark.Stored()
	price := pricing.FloatingIPMonthlyRub()
	out := map[string]any{}
	for k, v := range answer {
		out[k] = v
	}
	out["status"] = "confirmation_required"
	interrupted := map[string]any{"tool": tool, "read_tool": "list_floating_ips", "floating_ip": m.Name,
		"started_at": m.RequestedAt.UTC().Format(time.RFC3339), "calls": 1, "floating_ip_monthly_rub": price}
	toolLabel := tool
	listLabel := "list_floating_ips"
	if callerOf(ctx) != nil {
		toolLabel = cliCommand(tool)
		if tool == "deploy_apply" {
			if planID, _ := answer["plan_id"].(string); planID != "" {
				toolLabel = "evo deploy apply " + planID
				if vmID, _ := answer["vm_id"].(string); isUUID(vmID) {
					toolLabel += " --vm-id " + vmID
				}
			}
		}
		listLabel = "evo vpc fips"
	}
	message := i18n.Tf("Floating IP %s, which an earlier %s asked for %s, got no answer from the cloud, and %s could not identify the address of that request: the request may have been accepted, and the address billed. No second address was requested. A yes reserves another address, billed at about %s ₽ a month, beside the first one if that one comes: check %s for the name %s again first; whether to reserve another is the person's to answer — ask them and proceed with %s only on their explicit yes.",
		"Floating IP %s, который запросил прошлый вызов %s %s, не получил ответа облака, и %s не позволяет установить адрес этого запроса: запрос мог быть принят, а адрес — тарифицироваться. Второй адрес не запрашивался. «Да» зарезервирует ещё один адрес, около %s ₽ в месяц, рядом с первым, если тот появится: сначала ещё раз проверьте %s по имени %s; резервировать ли другой адрес, решает человек — спросите его и продолжайте %s только с его «да».",
		m.Name, toolLabel, m.RequestedAt.Local().Format("02.01.2006 15:04"), listLabel,
		fmt.Sprintf("%.2f", price), listLabel, m.Name, toolLabel)
	if was, _ := answer["message"].(string); was != "" {
		message += " " + was
	}
	out["message"], out["interrupted"] = message, interrupted
	return toJSON(out)
}

func (r *Registry) addressQuestion(ctx context.Context, tool string, eng *engine.Engine, ask *floatingip.AskError, answer map[string]any) string {
	m := ask.Mark.Stored()
	res := addressQuestionReadOnly(ctx, tool, ask, answer)
	if callerOf(ctx) == nil {
		_ = state.Update(state.DefaultPath(eng.StateDir), stateLockWait, func(f *state.File) error {
			if r.projectBound {
				answered := m
				answered.Answered = true
				floatingip.Apply(f, []state.LostFloatingIP{m}, []state.LostFloatingIP{answered})
			} else {
				floatingip.Answer(f, m.ProjectID, m.Name)
			}
			return nil
		})
	}
	return res
}

// addressAnswered records that a person answered at the terminal the
// question that named a lost floating IP (interrupted.floating_ip): the
// mark stays, and the next call reserves an address without asking.
func (r *Registry) addressAnswered(args map[string]any, interrupted any) {
	var in map[string]any
	switch v := interrupted.(type) {
	case map[string]any:
		in = v
	default:
		b, _ := json.Marshal(v)
		_ = json.Unmarshal(b, &in)
	}
	name, _ := in["floating_ip"].(string)
	if name == "" {
		return
	}
	eng, err := r.engineOfCall(args)
	if err != nil || eng == nil {
		return
	}
	project := firstNonEmptyStr(stringArg(args, "project_id"), eng.Config.ProjectID)
	_ = state.Update(state.DefaultPath(eng.StateDir), stateLockWait, func(f *state.File) error {
		floatingip.Answer(f, project, name)
		return nil
	})
}

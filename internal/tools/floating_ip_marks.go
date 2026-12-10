// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/pricing"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// withAddressMarks runs reserve with the marks of lost floating IPs the
// folder's state holds (floatingip) and writes back, under the lock, what
// it changed of them: a call that reserves an address for a VM reads them
// first and leaves one when its own create gets no answer (D107; «Риск»,
// conclusion 180, У3). A state that cannot be written is reported with
// the error of reserve: the mark is what destroy and doctor name.
func withAddressMarks(statePath string, reserve func(sf *state.File) error) (rerr, werr error) {
	sf, err := state.Read(statePath)
	if err != nil {
		sf = &state.File{}
	}
	before := slices.Clone(sf.LostFloatingIPs)
	rerr = reserve(sf)
	return rerr, saveAddressMarks(statePath, before, sf.LostFloatingIPs)
}

func saveAddressMarks(path string, before, after []state.LostFloatingIP) error {
	if len(before) == 0 && len(after) == 0 {
		return nil
	}
	return state.Update(path, stateLockWait, func(f *state.File) error {
		floatingip.Apply(f, before, after)
		return nil
	})
}

func withProvisionAddressMarks(ctx context.Context, path string, reserve func(*state.File) error) (error, error) {
	project := callProject(ctx)
	if project == "" {
		return withAddressMarks(path, reserve)
	}
	sf, err := state.Read(path)
	if err != nil {
		return state.UnavailableError(err), nil
	}
	view := addressProjectView(sf, project)
	before := view.StoredAddressMarks()
	err = reserve(view)
	after := view.StoredAddressMarks()
	if slices.Equal(before, after) {
		return err, nil
	}
	return err, saveAddressMarks(path, before, after)
}

func addressProjectView(sf *state.File, project string) *state.File {
	return sf.ProjectView(func(id string) bool { return projectscope.Canonical(id) == project })
}

// releaseTargetAddresses keeps the IDs of receipts that could not be settled
// in this directory, including when their cloud check succeeded but saving failed.
func releaseTargetAddresses(ctx context.Context, eng *engine.Engine, rec state.DeploymentRecord, project string, approved []state.LostFloatingIP) (released, missing []state.LostFloatingIP, ids []string, err error) {
	path := state.DefaultPath(eng.StateDir)
	sf, err := state.Read(path)
	if err != nil {
		return nil, nil, floatingip.ReceiptIDs(approved), err
	}
	if err := eng.CheckDestroyReceipt(sf, &rec, project); err != nil {
		// The refreshed snapshot can contain another profile's receipts.
		current := floatingip.ReceiptIDs(floatingip.Of(sf, project, rec.VMName, rec.VMID))
		ids = slices.DeleteFunc(floatingip.ReceiptIDs(approved), func(id string) bool { return !slices.Contains(current, id) })
		return nil, nil, ids, err
	}
	before := slices.Clone(sf.LostFloatingIPs)
	released, missing, err = floatingip.Release(ctx, eng.Cloud, sf, project, rec.VMName, rec.VMID, rec.FloatingIPID)
	saveErr := saveAddressMarks(path, before, sf.LostFloatingIPs)
	remaining := floatingip.Of(sf, project, rec.VMName, rec.VMID)
	if saveErr != nil {
		remaining = append(remaining, released...)
	}
	return released, missing, floatingip.ReceiptIDs(remaining), errors.Join(err, saveErr)
}

// confirmedReceiptFIP reports whether f is proved to have been created by evo
// via a local creation receipt (matching its recorded ID or its unique create
// attempt marker in Description).
func confirmedReceiptFIP(f *provision.FloatingIP, receipts []state.LostFloatingIP) bool {
	if f == nil || f.ID == "" {
		return false
	}
	for _, m := range receipts {
		if m.ID != "" && f.ID == m.ID {
			return true
		}
		if m.Attempt != "" && f.Name == m.Name && f.Description == m.Attempt {
			return true
		}
	}
	return false
}

// plannedBootFloatingIP previews the boot floating IP step for provision:
// it returns the floating IP name that CreateBootFIP will reuse or reserve
// (matching Settle, leftBootFIP, or FreeName), whether the cloud list was
// checked, and any AskError from an unresolved receipt. It reads only; marks
// are not mutated.
func plannedBootFloatingIP(ctx context.Context, eng *engine.Engine, projectID, vmName string) engine.BootFIPPreview {
	sf, receiptProject := receiptSnapshot(ctx, eng, projectID)
	return eng.InspectBootFIP(ctx, projectID, receiptProject, vmName, sf)
}

// plannedAdoptedFloatingIP previews the post-boot floating IP step when
// provision continues an already recorded creating VM (same rule as
// AssignFloatingIPNamed / giveFloatingIP).
func plannedAdoptedFloatingIP(ctx context.Context, eng *engine.Engine, projectID, vmID, vmName, recordedFIPID string) engine.BootFIPPreview {
	sf, receiptProject := receiptSnapshot(ctx, eng, projectID)
	return eng.InspectVMFloatingIP(ctx, projectID, receiptProject, vmID, vmName, recordedFIPID, sf)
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
	OmitPreviewKey bool
	Ask            *floatingip.AskError
	Checked        bool
	Err            error
}

func (p deployApplyFIPPlan) sig() string {
	if p.OmitPreviewKey {
		return "reused"
	}
	return "fip=" + p.Name
}

// settleStateForTarget returns the state view whose receipts apply to
// targetVMID: when targetVMID is empty (a new VM has not been created yet),
// receipts bound to an earlier VM's ID cannot match the new VM and are
// excluded from Settle while remaining in sf for FreeName collision avoidance.
func settleStateForTarget(sf *state.File, projectID, vmName, targetVMID string) *state.File {
	if sf == nil || targetVMID != "" {
		return sf
	}
	var filtered []state.LostFloatingIP
	for _, m := range sf.LostFloatingIPs {
		if m.ProjectID == projectID && m.VMName == vmName && m.VMID == "" {
			filtered = append(filtered, m)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return &state.File{LostFloatingIPs: filtered}
}

// resolveDeployApplyFloatingIP computes the floating IP step for deploy_apply
// using the same target-VM, interface, AttachFIPID, receipt, and cloud-list
// rules as deployplan.ApplyWithOptions and deployplan.ensureFloatingIP.
// When forExecute is false (preview) and there are no local receipts, local
// target VMs, or AttachFIPID, no cloud call is made.
func resolveDeployApplyFloatingIP(ctx context.Context, eng *engine.Engine, plan *deployplan.Plan, continuedID string, forExecute bool) deployApplyFIPPlan {
	base := provision.FitName(plan.VM.Name, "-fip")
	sf, receiptProject := receiptSnapshot(ctx, eng, plan.ProjectID)
	owned := folderVMs(eng)
	hasLocalCandidate := continuedID != ""
	if !hasLocalCandidate && sf != nil {
		if len(sf.PendingDeployAttempts(plan.ProjectID, plan.PlanID)) > 0 {
			hasLocalCandidate = true
		} else {
			for _, d := range sf.ActiveDeployments() {
				if d.VMName == plan.VM.Name && sameCallProject(ctx, d.ProjectID, plan.ProjectID) {
					hasLocalCandidate = true
					break
				}
			}
		}
	}
	allMarks := floatingip.Of(sf, receiptProject, plan.VM.Name, "")
	if len(allMarks) == 0 && plan.Network.AttachFIPID == "" && !hasLocalCandidate {
		return deployApplyFIPPlan{Name: floatingip.NameFor(sf, receiptProject, base)}
	}
	if eng.Cloud == nil {
		if plan.Network.AttachFIPID != "" {
			return deployApplyFIPPlan{OmitPreviewKey: true}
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

	targetVMID := continuedID
	targetIfaceID := ""
	if targetVMID == "" && sf != nil {
		for _, a := range sf.PendingDeployAttempts(plan.ProjectID, plan.PlanID) {
			found := provision.FindCreatedVM(eng.Cloud, plan.ProjectID, plan.VM.Name, plan.CreatedAt, a.Description)
			if found != nil && deployplan.ValidCreatedVMID(found.ID, plan) {
				targetVMID = found.ID
				break
			}
		}
	}
	if targetVMID == "" && (forExecute || hasLocalCandidate || len(allMarks) > 0) {
		if vms, verr := eng.Cloud.ListVMsInProject(lctx, plan.ProjectID); verr == nil {
			planCheck := *plan
			planCheck.Owned = owned
			for _, v := range vms {
				if v != nil && v.Name == plan.VM.Name && deployplan.AdoptableVM(&planCheck, v) {
					targetVMID = v.ID
					break
				}
			}
		}
	}
	if targetVMID != "" {
		if detail, derr := eng.Cloud.GetVMDetail(lctx, targetVMID); derr == nil && detail != nil {
			if ip, _ := detail.AttachedFloatingIP(); ip != "" {
				return deployApplyFIPPlan{OmitPreviewKey: true, Checked: true}
			}
			if len(detail.Interfaces) > 0 {
				targetIfaceID = detail.Interfaces[0].ID
				for _, in := range detail.Interfaces {
					if in.Primary {
						targetIfaceID = in.ID
						break
					}
				}
			}
		}
	}
	if plan.Network.AttachFIPID != "" {
		if f, gerr := eng.Cloud.GetFloatingIP(lctx, plan.Network.AttachFIPID); gerr == nil && f != nil && f.IPAddress != "" {
			return deployApplyFIPPlan{OmitPreviewKey: true, Checked: true}
		}
	}

	var fips []*provision.FloatingIP
	list, lerr := eng.Cloud.ListFloatingIPs(lctx, plan.ProjectID)
	checked := lerr == nil
	if checked {
		fips = list
	}
	settleSF := settleStateForTarget(sf, receiptProject, plan.VM.Name, targetVMID)
	own := deployplan.FloatingIPMatch(targetVMID, targetIfaceID)
	if f, ask := floatingip.PeekSettle(fips, settleSF, receiptProject, plan.VM.Name, targetVMID, own); f != nil {
		return deployApplyFIPPlan{Name: f.Name, Checked: checked, Err: lerr}
	} else if ask != nil {
		return deployApplyFIPPlan{
			Name:    floatingip.FreeName(sf, fips, receiptProject, base),
			Ask:     ask,
			Checked: checked,
			Err:     lerr,
		}
	}
	return deployApplyFIPPlan{
		Name:    floatingip.FreeName(sf, fips, receiptProject, base),
		Checked: checked,
		Err:     lerr,
	}
}

// addressQuestion is the answer of a call of tool that would reserve a
// floating IP while the address of an earlier call with no answer is not
// listed: the question of the call — answer, its preview with the price,
// when the call has one — with the address named in it, in the field and
// by the mechanism of a cut call (interrupted, read_tool; «Риск»,
// conclusions 176 and 180, Т1). Nothing was sent. Over MCP the question
// goes to the model, which is told to ask the person: the mark is answered
// now (closeAsked does so for a cut call), so the call with confirmed that
// follows reserves the address. A command of the CLI asks the person
// itself and answers it when they do (CutCallAnswered).
func (r *Registry) addressQuestion(ctx context.Context, tool string, eng *engine.Engine, ask *floatingip.AskError, answer map[string]any) string {
	m := ask.Mark.Stored()
	price := pricing.FloatingIPMonthlyRub()
	out := map[string]any{}
	for k, v := range answer {
		out[k] = v
	}
	out["status"] = "confirmation_required"
	interrupted := map[string]any{"tool": tool, "read_tool": "list_floating_ips", "floating_ip": m.Name,
		"started_at": m.RequestedAt.UTC().Format(time.RFC3339), "calls": 1, "floating_ip_monthly_rub": price}
	message := i18n.Tf("Floating IP %s, which an earlier %s asked for %s, got no answer from the cloud, and %s could not identify the address of that request: the request may have been accepted, and the address billed. No second address was requested. A yes reserves another address, billed at about %s ₽ a month, beside the first one if that one comes: check %s for the name %s again first; whether to reserve another is the person's to answer — ask them, and with their yes call %s with confirmed=true.",
		"Floating IP %s, который запросил прошлый вызов %s %s, не получил ответа облака, и %s не позволяет установить адрес этого запроса: запрос мог быть принят, а адрес — тарифицироваться. Второй адрес не запрашивался. «Да» зарезервирует ещё один адрес, около %s ₽ в месяц, рядом с первым, если тот появится: сначала ещё раз проверьте %s по имени %s; резервировать ли другой адрес, решает человек — спросите его и с его «да» вызовите %s с confirmed=true.",
		m.Name, tool, m.RequestedAt.Local().Format("02.01.2006 15:04"), "list_floating_ips",
		fmt.Sprintf("%.2f", price), "list_floating_ips", m.Name, tool)
	if was, _ := answer["message"].(string); was != "" {
		message += " " + was
	}
	out["message"], out["interrupted"] = message, interrupted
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
	return toJSON(out)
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

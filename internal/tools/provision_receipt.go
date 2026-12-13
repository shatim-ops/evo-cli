// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func recordProvisionAccess(ctx context.Context, eng *engine.Engine, project, name, id string) error {
	var intentID string
	if c, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && c.hasOpen {
		intentID = c.open.ID
	}
	return state.Update(state.DefaultPath(eng.StateDir), stateLockWait, func(sf *state.File) error {
		sf.NoteVMAccess(id, project, name, intentID, eng.Maker())
		return nil
	})
}

func recordDeployAccess(ctx context.Context, eng *engine.Engine, project, name, planID, id, description string) error {
	var intentID string
	if c, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && c.hasOpen {
		intentID = c.open.ID
	}
	return state.Update(state.DefaultPath(eng.StateDir), stateLockWait, func(sf *state.File) error {
		sf.NoteDeployVMAccess(id, project, name, planID, intentID, description, eng.Maker())
		return nil
	})
}

func recordDeployAttempt(ctx context.Context, eng *engine.Engine, project, name, planID, description string) error {
	var intentID string
	if c, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && c.hasOpen {
		intentID = c.open.ID
	}
	return state.Update(state.DefaultPath(eng.StateDir), stateLockWait, func(sf *state.File) error {
		sf.NoteDeployAttempt(project, name, planID, intentID, description, eng.Maker())
		return nil
	})
}

func forgetDeployAttempt(root, description string) {
	if description == "" {
		return
	}
	_ = state.Update(state.DefaultPath(root), stateLockWait, func(sf *state.File) error {
		sf.ForgetDeployAttempt(description)
		return nil
	})
}

func forgetProvisionAccess(root, id string) error {
	return state.Update(state.DefaultPath(root), stateLockWait, func(sf *state.File) error {
		sf.ForgetVMAccess(id)
		return nil
	})
}

func (r *Registry) provisionAccessNote(a state.VMAccessLocation) string {
	if r.projectBound {
		return i18n.Tf("The owner's VM password file is %s in the evo configuration directory",
			"Файл с паролем ВМ для владельца — %s в каталоге настроек evo", a.Path)
	}
	return i18n.Tf("VM request %s: the owner's password file is %s in the evo configuration directory",
		"Запрос на создание ВМ %s: файл с паролем для владельца — %s в каталоге настроек evo", quoteCloud(a.Name), a.Path)
}

// Return only receipts for this intent and the principal checking its project.
func (r *Registry) pendingAccessHint(in intent.Intent, checked *engine.Engine) string {
	if in.ID == "" || in.ProjectID == "" || checked == nil || (in.Tool != "provision" && in.Tool != "deploy_apply") || !r.admitRecordProject(in.ProjectID) {
		return ""
	}
	root, ok := r.stateDir()
	if !ok || r.newEngine == nil {
		return ""
	}
	sf, err := state.Read(state.DefaultPath(root))
	if err != nil {
		return ""
	}
	project := in.ProjectID
	if r.projectBound {
		project = projectscope.Canonical(project)
		if projectscope.Canonical(checked.Config.ProjectID) != project {
			return ""
		}
		sf = sf.ProjectView(func(id string) bool { return projectscope.Canonical(id) == project })
	}
	maker := checked.Maker()
	receipts := sf.PendingVMAccess(project, maker, in.ID)
	if len(receipts) == 0 {
		return ""
	}
	var eng *engine.Engine
	if r.projectBound {
		eng, err = r.engineForRecord(project)
	} else {
		eng, err = r.newEngine(nil)
		if err == nil && eng != nil && eng.Config.ProjectID != project {
			return ""
		}
	}
	if err != nil || eng == nil || eng.Maker().VMAccessOwner() != maker.VMAccessOwner() {
		return ""
	}
	var note string
	for _, a := range receipts {
		note += ". " + r.provisionAccessNote(a)
	}
	return note
}

// provisionRetryReview is the declarative RetryReview hook for provision.
// Before sending a new VM create request, it checks for any open sent
// provision receipt for the same project and VM name. If the VM is now
// listed in vm_list, non-held receipts are settled and normal planning
// proceeds (which adopts a creating VM or refuses a taken name without
// sending another create). While the VM is not listed, a repeat with the
// prior consent (--yes / confirmed=true) stops and requires an explicit
// one-use retry_confirmation decision.
var provisionRetryReviewImpl func(ctx context.Context, r *Registry, t Tool, args map[string]any, token string, confirmed bool, preview Handler) string

func init() {
	provisionRetryReviewImpl = reviewProvisionRetry
}

func provisionRetryReview(ctx context.Context, r *Registry, t Tool, args map[string]any, token string, confirmed bool, preview Handler) string {
	return provisionRetryReviewImpl(ctx, r, t, args, token, confirmed, preview)
}

func reviewProvisionRetry(ctx context.Context, r *Registry, t Tool, args map[string]any, token string, confirmed bool, preview Handler) string {
	// A continuation targeting an existing VM by vm_id does not start a new
	// VM create; only reject an unexpected retry token once project checks pass.
	if stringArg(args, continuedVMArg) != "" {
		if token != "" && r.provisionHasProject(ctx, args) {
			return safeRetryStop(false)
		}
		return ""
	}
	vmName := stringArg(args, "name")
	root, rooted := r.stateDir()
	if !rooted || vmName == "" {
		if token != "" && r.provisionHasProject(ctx, args) {
			return safeRetryStop(false)
		}
		return ""
	}
	var candidates []intent.Intent
	for _, in := range r.pendingIn(ctx, root) {
		if in.Tool != t.Name || in.Name != vmName {
			continue
		}
		if in.Counts && !in.Sent && !in.Held && !in.Ended && !in.InFlight() {
			continue
		}
		candidates = append(candidates, in)
	}
	if len(candidates) == 0 {
		if token != "" && r.provisionHasProject(ctx, args) {
			return safeRetryStop(false)
		}
		return ""
	}
	eng, err := r.engineOfProjectCall(ctx, args)
	if err != nil || eng == nil {
		if r.projectBound {
			return safeRetryStop(false)
		}
		return ""
	}
	project := firstNonEmptyStr(callProject(ctx), stringArg(args, "project_id"), eng.Config.ProjectID)
	project = projectscope.Canonical(project)
	if project == "" {
		return ""
	}
	cur, fingerprint := eng.Maker(), makerFingerprint(eng)
	sf, _ := state.Read(state.DefaultPath(root))

	var pending []intent.Intent
	var going []intent.Intent
	var sources []string
	for _, in := range candidates {
		inProj := projectscope.Canonical(in.ProjectID)
		if r.projectBound {
			if inProj == "" || project == "" || inProj != project {
				continue
			}
			if !in.SameMaker(cur, fingerprint) {
				if !in.DifferentMaker(cur, fingerprint) {
					return safeRetryStop(false)
				}
				continue
			}
		} else {
			if inProj != "" && project != "" && inProj != project {
				continue
			}
			if inProj == "" && project != "" {
				if in.Key == nil || in.DifferentMaker(cur, fingerprint) || !in.SameMaker(cur, fingerprint) {
					continue
				}
			}
			if in.Key != nil {
				if cur == nil || in.Key.Other(cur) || in.DifferentMaker(cur, fingerprint) {
					continue
				}
				if (in.KeyFingerprint != "" || in.Key.ServiceAccountID != "") && !in.SameMaker(cur, fingerprint) {
					continue
				}
			}
		}
		if in.InFlight() {
			going = append(going, in)
			continue
		}
		if in.Counts && !in.Sent && !in.Held {
			continue
		}
		if provisionStoppedAtBootFIP(sf, project, vmName, in) || provisionHasCreatingState(sf, project, in) {
			continue
		}
		listCtx := ctx
		if project != "" {
			listCtx = withCallProject(listCtx, project)
		}
		if _, listed, listedID := r.checkByList(listCtx, in, project); listed {
			if !in.Held {
				intent.Close(in, settledOutcome(in, listedID))
				forgetPending(ctx)
			}
			continue
		}
		pending = append(pending, in)
		sources = append(sources, in.Dir+"\x00"+in.ID)
	}
	if len(going) > 0 {
		last := going[len(going)-1]
		return toJSON(map[string]any{
			"status":   "confirmation_required",
			"reason":   clierrors.CodeConfirmationRequired,
			"going_on": map[string]any{"calls": len(going), "read": "vm_list"},
			"message": i18n.Tf(
				"An earlier %s of %s, started %s, has not returned yet: it is going on. A call now would create a second billed VM, so nothing was sent. Once it returns, %s shows the VM; whether to create another is the person's decision.",
				"Предыдущий вызов %s для %s, начатый %s, ещё не вернулся: он идёт. Новый вызов может создать вторую платную ВМ, поэтому ничего не отправлено. Когда он вернётся, ВМ покажет %s; создавать ли ещё одну — решение человека.",
				t.Name, quoteCloud(vmName), last.StartedAt.Local().Format("02.01.2006 15:04"), "vm_list",
			),
		})
	}
	if len(pending) == 0 {
		if token != "" {
			return safeRetryStop(false)
		}
		return ""
	}
	if !confirmed {
		token = ""
	}
	fresh, authorized := r.retryDecision(project, fingerprint, t.Name, vmName, "", r.canonArgs(t.Name, args), sources, token)
	if authorized {
		if own, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && own != nil {
			own.retireOnSend = append(own.retireOnSend, pending...)
		}
		return ""
	}

	out := map[string]any{"status": "confirmation_required"}
	if text, _ := preview(ctx, withoutConsent(args)); answerStatus(text) == "confirmation_required" {
		_ = json.Unmarshal([]byte(text), &out)
	} else if answerReason(text) == clierrors.CodeUsage {
		return text
	}
	last := pending[len(pending)-1]
	interrupted := map[string]any{
		"tool":               t.Name,
		"read_tool":          "vm_list",
		"started_at":         last.StartedAt.UTC().Format(time.RFC3339),
		"calls":              len(pending),
		"retry_confirmation": fresh,
	}
	if last.AcceptedID != "" {
		interrupted["vm_id"] = last.AcceptedID
	}
	warning := i18n.Tf(
		"An earlier %s of %s, started %s, got no final confirmation — the request may have been accepted and the VM may not be listed in %s yet. Nothing was sent. A yes now may create a second billed VM: check %s first, ask the person whether to send one more %s, and pass retry_confirmation only after their explicit yes.",
		"Предыдущий вызов %s для %s, начатый %s, не получил итогового подтверждения — запрос мог быть принят, а ВМ может ещё не отображаться в %s. Ничего не отправлено. «Да» сейчас может создать вторую платную ВМ: сначала проверьте %s, спросите человека, отправлять ли ещё один %s, и передавайте retry_confirmation только после его явного «да».",
		t.Name, quoteCloud(vmName), last.StartedAt.Local().Format("02.01.2006 15:04"), "vm_list", "vm_list", t.Name,
	)
	if was, _ := out["message"].(string); was != "" {
		warning += " " + was
	}
	out["reason"] = clierrors.CodeConfirmationRequired
	out["message"] = warning
	out["interrupted"] = interrupted
	return toJSON(out)
}

func (r *Registry) provisionHasProject(ctx context.Context, args map[string]any) bool {
	if callProject(ctx) != "" || stringArg(args, "project_id") != "" {
		return true
	}
	eng, err := r.engineOfProjectCall(ctx, args)
	return err == nil && eng != nil && eng.Config.ProjectID != ""
}

// provisionStoppedAtBootFIP reports whether an ID-less provision receipt came
// from a lost boot floating IP reservation before CreateVM was ever sent
// (which has its own addressQuestion recovery flow in planProvision).
func provisionStoppedAtBootFIP(sf *state.File, project, vmName string, in intent.Intent) bool {
	if sf == nil || in.AcceptedID != "" || in.Held {
		return false
	}
	for _, m := range sf.LostFloatingIPs {
		if m.VMID != "" || m.VMName != vmName {
			continue
		}
		if project != "" && m.ProjectID != "" && projectscope.Canonical(m.ProjectID) != project {
			continue
		}
		if !m.RequestedAt.Before(in.StartedAt.Add(-time.Second)) {
			return true
		}
	}
	return false
}

// provisionHasCreatingState reports whether local state already tracks an
// in-progress creating deployment for the held receipt's accepted VM ID
// (so planProvision's creatingVM handles adoption or safe error reporting
// without issuing a new CreateVM).
func provisionHasCreatingState(sf *state.File, project string, in intent.Intent) bool {
	if sf == nil || !in.Held || in.AcceptedID == "" {
		return false
	}
	for _, d := range sf.Deployments {
		if d.VMID != in.AcceptedID || d.Status != "creating" {
			continue
		}
		if project != "" && d.ProjectID != "" && projectscope.Canonical(d.ProjectID) != project {
			continue
		}
		return true
	}
	return false
}

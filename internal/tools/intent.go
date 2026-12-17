// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type madeCreateScopeKey struct{}

var madePublishLockTimeout = engine.PreviewLookupTimeout

// beginIntent writes the intent of a consented call before it goes to the
// cloud, at the one gate of consent (D35): a process cut between the
// consent and the cloud's answer leaves it, and the next run names it
// (release plan 1.8, (и); «Риск», conclusion 46). Every consented call
// writes one — a create, a delete, a change: each can leave the cloud in a
// state no record names. end takes the answer: an answer with an outcome
// removes the intent and settles the earlier ones of the same tool and
// name; a cut call (its context done, INTERRUPTED) keeps it. A record of
// the same call another key left is not settled by this one
// (intent.Settle), and the answer names it (namedKept). An intent that
// cannot be written refuses the call before it goes out.
func (r *Registry) beginIntent(ctx context.Context, name string, args map[string]any) (end func(answer string) string, err error) {
	if r.newEngine == nil {
		return func(answer string) string { return answer }, nil
	}
	// The directory is the registry's, declared at its build: a record
	// that cannot be placed refuses the call before it goes out.
	root, ok := r.stateDir()
	if !ok {
		return nil, errNoStateDir()
	}
	in := intent.Intent{Tool: name, Surface: "mcp", PID: os.Getpid(), StartedAt: clock.Now(), Canon: r.canonArgs(name, args), TrimSelectors: decls[name].TrimSelectors}
	// Its writes are counted (intended): the first marks the record
	// before it goes out, and a record of a killed call without the mark
	// sent nothing (intent.Intent.Counts).
	_, in.Counts = httpretry.Writes(ctx)
	// The project and the key are those the call goes with: the engine of
	// its own arguments — a server bound to projects (--allow-project) has
	// none without them, and the call with project_id goes out all the
	// same. A call no engine is built for is recorded without them: its
	// handler may yet reach the cloud, and no repeat settles a record
	// whose key is not known (the interim delta audit of 1.9, FB19I-32;
	// «Риск», conclusion 177, У9).
	eng, noEngine := r.engineOfProjectCall(ctx, args)
	if eng != nil {
		in.Zone, in.Key = eng.Config.Region, pinnedMaker(ctx, eng)
		in.KeyFingerprint = makerFingerprint(eng)
		in.KeyAuthDigest = intent.KeyAuthDigest(eng.Config.KeyID, eng.Config.Secret)
	}
	// The surface as the journal (D46) has it: a call of the CLI carries
	// its Caller, a call over MCP none.
	if callerOf(ctx) != nil {
		in.Surface = "cli"
	}
	for k := range args {
		if k != "confirmed" && k != "preview_id" && k != "preview_token" {
			in.Args = append(in.Args, k)
		}
	}
	// Named as the tool resolves the resource; the read that failed
	// refuses the call before it goes out (intended), so here it has not.
	if in.Name, in.Target, err = r.resourceOf(ctx, name, args); err != nil {
		return nil, err
	}
	in.ProjectID = firstNonEmptyStr(callProject(ctx), projectOfCall(eng, in, args))
	if planID := stringArg(args, "plan_id"); planID != "" && callProject(ctx) == "" {
		if plan, lErr := deployplan.Load(root, planID); lErr == nil && plan != nil && plan.ProjectID != "" {
			in.ProjectID = plan.ProjectID
		}
	}
	if z, _ := args["zone"].(string); z != "" {
		in.Zone = z
	}
	dir := intent.Dir(root)
	rec, err := intent.Open(dir, in)
	if err != nil {
		// The call would be refused for its own reason — no key, a
		// project the server does not allow: that is what the caller
		// is told, not the directory of a record it would not need.
		if noEngine != nil {
			return nil, noEngine
		}
		return nil, r.intentWriteError(name, err)
	}
	noteStepIntent(ctx, rec.ID)
	if own, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok {
		own.ids = append(own.ids, rec.ID)
		own.open, own.hasOpen = rec, true
	}
	forgetPending(ctx)
	madeScope, _ := ctx.Value(madeCreateScopeKey{}).(string)
	return func(answer string) string {
		// Whatever the end does to the record, the call reads the
		// directory anew after it.
		defer forgetPending(ctx)
		// The journal of changes is kept in its bounds after the line is
		// written and the record ended: not on the way of the change, once
		// a day, with a limit of time (history.Prune).
		if !r.projectBound {
			defer r.pruneJournal(dir)
		}
		// The parties the mark of its first write named (markSent): the
		// record keeps them, and its settling compares them. A call that
		// wrote nothing — the resource as it asks already (already_attached,
		// already_open) — names those its handler resolved, read the same
		// way: its settling is told by them too («Риск», conclusion 233, У1).
		if own, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && own.hasOpen && own.open.ID == rec.ID {
			rec.Parties = own.open.Parties
			rec.Target = own.open.Target
			rec.SentAt = own.open.SentAt
		}
		if eng != nil {
			if pm := pinnedMaker(ctx, eng); pm != nil && pm.ServiceAccountID != "" {
				rec.Key = pm
			}
		}
		if rec.Parties == nil {
			rec.Parties = r.partiesOf(ctx, name, args)
		}
		out := historyOutcome(name, args, answer)
		if networkCreate(name) {
			rec.AcceptedID = madeReceiptID(name, out.ResourceID)
			if opID, ok := validCloudUUID(out.OperationID); ok {
				rec.AcceptedOperation = opID
			}
			rec.OperationMAC = networkReceipt(rec).operationMAC(eng)
		}
		if name == "deploy" && out.ResourceID != "" {
			var res struct {
				Region string `json:"region"`
			}
			if json.Unmarshal([]byte(answer), &res) == nil && res.Region != "" {
				rec.Zone = res.Region
			}
		}
		if answerStatus(answer) == "confirmation_required" {
			if n, counted := httpretry.Writes(ctx); !counted || n == 0 {
				// Stopped at a re-preview before any cloud write: discard the
				// intent without recording a creation or settling prior calls.
				intent.Discard(rec)
				return answer
			}
		}
		if callerErr(ctx) != nil || answerOutcomeUnknown(answer) {
			// No write went out — every client of evo counts its writes,
			// and so do kubectl, helm and ssh (httpretry.NoteWrite): the
			// call changed nothing, whatever cut it («Риск», conclusion
			// 187, У2).
			if n, counted := httpretry.Writes(ctx); counted && n == 0 {
				out.Result = history.Error
				if out.Reason == "" {
					out.Reason = clierrors.ReasonInterrupted
				}
				intent.Close(rec, out)
				return answer
			}
			// The call returned, the record stays: a later call of the
			// same may settle it (intent.Settle).
			rec.Sent = rec.Sent || callSent(ctx)
			intent.End(rec, out)
			return answer
		}
		// The call ended and the operation goes on: its answer names the
		// same tool as the next step. The record stays, named as that
		// step names the resource, until a call of the step ends the
		// operation (settleHeld) — and its StartedAt is the start the
		// limit of the repeats counts from. An error here is a refusal
		// the outcome of which is known (not intent.OutcomeUnknown):
		// nothing goes on, though its next step is the same call — a
		// delete refused while a restore runs (FB19I-22).
		if next, goesOn := sameToolNext(name, answer); goesOn && answerReason(answer) == "" {
			// Named as a call of the step would be (the same rule of the
			// project of a call addressed by id).
			rec.Name, rec.Target = intentResource(name, next)
			if _, _, byID := intentTarget(rec); byID && callProject(ctx) == "" && stringArg(next, "project_id") == "" {
				rec.ProjectID = ""
			}
			intent.Hold(rec, out)
			rec.Held = true
			intent.Settle(dir, rec, settledOf(out), r.sameRecordProject(rec.ProjectID))
			return answer
		}
		// A create the platform took whose operation goes on: the same
		// call again reads it (rememberMade, repeatOfMade); a delete that
		// answers its resource gone ends it (forgetMadeOf). When madeScope is
		// set, serialize made/ publication and intent retirement under the
		// shared target lock; if acquiring that lock fails, never publish made/
		// unlocked — keep the sent intent with the accepted identifiers so
		// repeats never send a second create.
		if id, _, nextArgs, goesOn := madeGoesOn(name, answer); goesOn {
			var publishLock *os.File
			var lockErr error
			if madeScope != "" {
				lockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), madePublishLockTimeout)
				publishLock, lockErr = intent.LockCreate(lockCtx, dir, madeScope)
				cancel()
				if publishLock != nil {
					defer publishLock.Close()
				}
			}
			published := lockErr == nil && r.rememberMade(rec, args, answer, eng)
			if !published && (networkCreate(name) || rec.Key != nil || madeScope != "") {
				rec.Sent = true
				rec.AcceptedID = firstNonEmptyStr(rec.AcceptedID, madeReceiptID(name, id), madeReceiptID(name, out.ResourceID))
				if rec.AcceptedOperation == "" {
					for _, cand := range []string{strings.TrimSpace(stringArg(nextArgs, "operation_id")), answerOperationID(answer), out.OperationID} {
						if opID, ok := validCloudUUID(cand); ok {
							rec.AcceptedOperation = opID
							break
						}
					}
				}
				if rec.AcceptedOperation != "" && len(rec.OperationMAC) == 0 && eng != nil {
					if rec.KeyFingerprint == "" {
						rec.KeyFingerprint = makerFingerprint(eng)
					}
					rec.OperationMAC = networkReceipt(rec).operationMAC(eng)
				}
				intent.End(rec, out)
				return answer
			}
		}
		forgetDeletedMade(root, name, args, answer, r.sameRecordProject(rec.ProjectID))
		intent.Close(rec, out)
		if networkCreate(name) {
			return answer // Earlier sends are closed only by observed evidence or a redeemed decision.
		}
		if !answerSettlesEarlier(name, answer, out) {
			return answer
		}
		settled, _ := intent.SettleRecords(dir, rec, settledOf(out), r.sameRecordProject(rec.ProjectID))
		return enrichSettledDelete(name, answer, settled)
	}, nil
}

func listsCreatedVM(tool string) bool {
	d, ok := decls[tool]
	if !ok || d.Created.id != continuedVMArg {
		return false
	}
	if d.Created.list != "" {
		return true
	}
	for _, a := range d.IDArgs {
		if a.name == continuedVMArg {
			return true
		}
	}
	return false
}

// recordResolvedTarget attaches a resolved resource ID (such as a floating IP
// UUID resolved from ip_address) to the open intent record before the write is
// sent, so interrupted receipts carry both the caller's selector and the ID.
func recordResolvedTarget(ctx context.Context, arg, id string) {
	if arg == "" || id == "" {
		return
	}
	if own, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok {
		target := arg + "=" + id
		if own.resolvedTarget == "" {
			own.resolvedTarget = target
		}
		if own.hasOpen && own.open.Target == "" {
			own.open.Target = target
		}
	}
}

// answerSettlesEarlier reports whether this call's answer confirms enough about
// the resource to retire earlier pending receipts of the same call. A failed
// pre-check read (such as 403/401/429) or a refusal closes only the current
// call's own intent; an earlier sent delete receipt stays open until a later
// call observes the resource's actual state.
func answerSettlesEarlier(tool, answer string, out history.Outcome) bool {
	if out.CleanupPending {
		return false
	}
	reason := answerReason(answer)
	if _, isDelete := deleteOf(tool); isDelete {
		if reason != "" {
			return false
		}
		switch answerStatus(answer) {
		case "confirmation_required", "refused", "error", "partial":
			return false
		}
		return true
	}
	return !refusedTheCall[reason]
}

// priorDeleteTargetMismatch reports whether an unresolved sent delete receipt
// for the same tool, key, project, and mutable selector targeted a different
// resolved resource ID than resolvedID.
func (r *Registry) priorDeleteTargetMismatch(ctx context.Context, eng *engine.Engine, tool, projectID, selector, targetArg, resolvedID string) (string, bool) {
	selector = strings.TrimSpace(selector)
	resolvedID = strings.TrimSpace(resolvedID)
	if tool == "" || selector == "" || targetArg == "" || resolvedID == "" {
		return "", false
	}
	root, ok := r.stateDir()
	if !ok {
		return "", false
	}
	sameProject := r.sameRecordProject(projectID)
	records := intent.PendingFor(intent.Dir(root), sameProject)
	if len(records) == 0 {
		return "", false
	}
	own, _ := ctx.Value(callRecordsKey{}).(*callRecords)
	cur := pinnedMaker(ctx, eng)
	fp := makerFingerprint(eng)
	wantProject := projectscope.Canonical(projectID)
	var (
		matched   intent.Intent
		matchedID string
		found     bool
	)
	for _, in := range records {
		if own != nil && own.hasOpen && in.ID == own.open.ID {
			continue
		}
		if in.Tool != tool || strings.TrimSpace(in.Name) != selector {
			continue
		}
		if !(in.Sent || !in.Counts) {
			continue
		}
		if sameProject == nil && projectscope.Canonical(in.ProjectID) != wantProject {
			continue
		}
		if sameProject != nil {
			if !in.SameMaker(cur, fp) {
				continue
			}
		} else if in.DifferentMaker(cur, fp) {
			continue
		}
		arg, priorID, ok := strings.Cut(in.Target, "=")
		priorID = strings.TrimSpace(priorID)
		if !ok || arg != targetArg || priorID == "" || priorID == resolvedID {
			continue
		}
		if !found || in.StartedAt.After(matched.StartedAt) {
			matched, matchedID, found = in, priorID, true
		}
	}
	return matchedID, found
}

// settleConfirmedDelete settles earlier open delete intents when a CLI caller
// gave advance consent (--yes, not --dry-run) and the preview read already
// established already_deleted or deleting without sending another DELETE.
func (r *Registry) settleConfirmedDelete(ctx context.Context, name string, args map[string]any, answer string) string {
	if _, isDelete := deleteOf(name); !isDelete {
		return answer
	}
	c := callerOf(ctx)
	if c == nil || !c.consented() {
		return answer
	}
	st := answerStatus(answer)
	if st != "already_deleted" && st != "deleting" {
		return answer
	}
	root, ok := r.stateDir()
	if !ok {
		return answer
	}
	resource, target := r.named(ctx, name, args)
	if resource == "" && target == "" {
		return answer
	}
	eng, _ := r.engineOfProjectCall(ctx, args)
	rec := intent.Intent{
		Tool:          name,
		Name:          resource,
		Target:        target,
		StartedAt:     clock.Now(),
		Canon:         r.canonArgs(name, args),
		TrimSelectors: decls[name].TrimSelectors,
		Parties:       r.partiesOf(ctx, name, args),
	}
	if eng != nil {
		rec.Key = pinnedMaker(ctx, eng)
		rec.KeyFingerprint = makerFingerprint(eng)
	}
	rec.ProjectID = firstNonEmptyStr(callProject(ctx), projectOfCall(eng, rec, args))
	if own, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && rec.Target == "" && own.resolvedTarget != "" {
		rec.Target = own.resolvedTarget
	}
	out := historyOutcome(name, args, answer)
	settled, _ := intent.SettleRecords(intent.Dir(root), rec, settledOf(out), r.sameRecordProject(rec.ProjectID))
	if len(settled) == 0 {
		return answer
	}
	forgetPending(ctx)
	return enrichSettledDelete(name, answer, settled)
}

// enrichSettledDelete carries facts from a settled earlier sent DELETE receipt
// into a confirmed repeat's already_deleted or deleting answer, so the caller
// sees that a prior DELETE was sent rather than a generic wrong-ID caveat.
func enrichSettledDelete(tool, answer string, settled []intent.Intent) string {
	t, ok := deleteOf(tool)
	if !ok || len(settled) == 0 {
		return answer
	}
	var last intent.Intent
	hasSent := false
	for _, in := range settled {
		if in.Sent || !in.Counts {
			if !hasSent || in.StartedAt.After(last.StartedAt) {
				last = in
				hasSent = true
			}
		}
	}
	if !hasSent {
		return answer
	}
	st := answerStatus(answer)
	if st != "already_deleted" && st != "deleting" {
		return answer
	}
	var m map[string]any
	if json.Unmarshal([]byte(answer), &m) != nil || m == nil {
		return answer
	}
	prev := map[string]any{
		"tool":       last.Tool,
		"started_at": last.StartedAt.UTC().Format(time.RFC3339),
		"sent":       true,
		"settled":    true,
	}
	if last.Target != "" {
		prev["target"] = last.Target
	}
	if last.Name != "" {
		prev["name"] = last.Name
	}
	m["previous_delete"] = prev
	cloudText(m, "previous_delete")
	if st == "already_deleted" {
		what := i18n.T(t.what, t.whRU)
		if stringArg(m, "resource_status") != "" {
			m["note"] = i18n.Tf(
				"after an earlier %s was sent (see previous_delete), this %s is in a terminal deleted state (see resource_status); nothing was sent",
				"после ранее отправленного %s (см. previous_delete) этот %s находится в терминальном состоянии (см. resource_status); ничего не отправлено",
				tool, what,
			)
		} else {
			m["note"] = i18n.Tf(
				"after an earlier %s was sent (see previous_delete), this %s is no longer visible; its absence is observed now, though this read does not prove what removed it",
				"после ранее отправленного %s (см. previous_delete) этот %s больше не виден; сейчас фиксируется отсутствие, хотя само чтение не доказывает причину исчезновения",
				tool, what,
			)
		}
	}
	return toJSON(m)
}

// Record the accepted create against the original call before reporting progress.
// Keep its input target (such as the image ID) intact for repeat matching.
func recordAcceptedVM(ctx context.Context, vmID string) error {
	own, _ := ctx.Value(callRecordsKey{}).(*callRecords)
	if own == nil || !own.hasOpen || !listsCreatedVM(own.open.Tool) {
		return nil // a stack step has its own recovery record
	}
	in := own.open
	line := history.Line{
		Time: clock.Now().UTC().Format(time.RFC3339), IntentID: in.ID, Tool: in.Tool,
		Surface: in.Surface, ProjectID: in.ProjectID, Zone: in.Zone, Key: in.Key,
		Name: in.Name, Target: in.Target, StateDir: filepath.Dir(filepath.Dir(in.Dir)),
		Kind: resourceKind(in.Tool), Outcome: history.Unknown, ResourceID: vmID,
	}
	// Journal fields have a size limit. Only use this store for standard VM IDs.
	if projectscope.IsUUID(vmID) && history.Append(history.DirOf(in.Dir), line) == nil {
		return nil
	}
	// Preserve the full ID in the sent intent if the journal cannot store it.
	own.open.Target = continuedVMArg + "=" + vmID
	return intent.MarkSent(own.open)
}

// intentWriteError retains the local cause for callers while presenting an
// operator action that can be shared with a project-bound client.
func (r *Registry) intentWriteError(tool string, err error) error {
	if r.projectBound || networkCreate(tool) {
		return clierrors.Wrap(clierrors.CodeConfigInvalid,
			i18n.T("Could not record this change. Nothing was sent to the cloud.", "Не удалось записать намерение. В облако ничего не отправлено."),
			i18n.T("Ask the server operator to check write access to the state directory, then retry.", "Попросите оператора сервера проверить права записи в каталог состояния и повторите вызов."), err)
	}
	return err
}

// checkIntentDirWritable verifies that the intent directory can accept a
// record before evo asks for consent (#2517).
func (r *Registry) checkIntentDirWritable(tool string) error {
	if r.newEngine == nil {
		return nil
	}
	root, ok := r.stateDir()
	if !ok {
		return errNoStateDir()
	}
	if err := intent.CheckWritable(intent.Dir(root)); err != nil {
		return r.intentWriteError(tool, err)
	}
	return nil
}

// checkWritableForConsent verifies that the intent directory is writable
// before asking for consent. Dry-run previews do not write an intent and skip it.
func (r *Registry) checkWritableForConsent(ctx context.Context, tool string) error {
	if c := callerOf(ctx); c != nil && c.DryRun {
		return nil
	}
	return r.checkIntentDirWritable(tool)
}

// sameRecordProject narrows local mutation to the admitted project of the call.
// A nil predicate retains the storage rules used by unrestricted callers.
func (r *Registry) sameRecordProject(project string) func(string) bool {
	if !r.projectBound {
		return nil
	}
	project = projectscope.Canonical(project)
	admitted := r.admitRecordProject(project)
	return func(p string) bool { return admitted && project == projectscope.Canonical(p) }
}

// engineOfCall is the engine a call with args goes with: that of its own
// project_id, when it names one. nil with the error when none is built.
func (r *Registry) engineOfCall(args map[string]any) (*engine.Engine, error) {
	var over map[string]any
	if p := stringArg(args, "project_id"); p != "" {
		over = map[string]any{"ProjectID": p}
	}
	eng, err := r.newEngine(over)
	if err != nil {
		return nil, err
	}
	return eng, nil
}

func (r *Registry) engineOfProjectCall(ctx context.Context, args map[string]any) (*engine.Engine, error) {
	if r.newEngine == nil {
		return nil, clierrors.ProjectRequired()
	}
	if pin := callAuthPinOf(ctx); pin != nil && pin.pinnedEngine() != nil {
		callCtx := ctx
		if callProject(ctx) == "" {
			if p := stringArg(args, "project_id"); p != "" {
				callCtx = withCallProject(ctx, p)
			}
		}
		return r.pinnedEngineFor(callCtx)
	}
	if id := callProject(ctx); id != "" {
		return r.newEngine(map[string]any{"ProjectID": id})
	}
	return r.engineOfCall(args)
}

func makerFingerprint(eng *engine.Engine) string {
	if eng == nil {
		return ""
	}
	return intent.KeyFingerprint(eng.Config.KeyID)
}

func (r *Registry) matchesRecord(ctx context.Context, in intent.Intent, eng *engine.Engine) bool {
	var cur *state.Maker
	if eng != nil {
		cur = eng.Maker()
	}
	if !r.projectBound {
		return !in.Key.Other(cur)
	}
	if target, ok := targetOfCall(ctx, in.Tool); ok && !target.matches(in.Target) {
		return false
	}
	project := callProject(ctx)
	if project == "" && eng != nil {
		// A layer used directly can establish a named create's project
		// through its engine. A by-ID target always needs its own proof.
		if len(targetArgs(in.Tool)) != 0 || !r.admitRecordProject(eng.Config.ProjectID) {
			return false
		}
		project = projectscope.Canonical(eng.Config.ProjectID)
	}
	return project != "" && project == projectscope.Canonical(in.ProjectID) && in.SameMaker(cur, makerFingerprint(eng))
}

// projectOfCall is the project the record of a call names: the one its
// engine goes with, or the project_id it gives. The write of a call
// addressed by id lands in the project of the resource, which the call's
// project does not tell (namedProject): its record names no project rather
// than the profile's (R-82). The one rule for the record of a call and for
// the search of the cut calls of a repeat: a resource of the same name in
// another project is another resource.
func projectOfCall(eng *engine.Engine, in intent.Intent, args map[string]any) string {
	project := ""
	if eng != nil {
		project = eng.Config.ProjectID
	}
	if _, _, byID := intentTarget(in); byID && !networkCreate(in.Tool) {
		project = ""
	}
	if p := stringArg(args, "project_id"); p != "" {
		project = p
	}
	return project
}

// waitArgs are the arguments that say how long the call waits, not what
// it does: two calls that differ in them are the same call.
var waitArgs = map[string]bool{"wait": true, "wait_seconds": true}

// normalizeDeleteSelector applies the whitespace trimming declared on
// Decl.TrimSelectors so intent names, canonical arguments, and repeat checks
// agree with the planner.
func normalizeDeleteSelector(tool, arg, value string) string {
	if slices.Contains(decls[tool].TrimSelectors, arg) {
		return strings.TrimSpace(value)
	}
	return value
}

func sameIntentName(tool, a, b string) bool {
	if len(decls[tool].TrimSelectors) > 0 {
		return strings.TrimSpace(a) == strings.TrimSpace(b)
	}
	return a == b
}

func sameIntentTarget(tool, a, b string) bool {
	if a == b {
		return true
	}
	if len(decls[tool].TrimSelectors) == 0 {
		return false
	}
	argA, valA, okA := strings.Cut(a, "=")
	argB, valB, okB := strings.Cut(b, "=")
	return okA && okB && argA == argB && slices.Contains(decls[tool].TrimSelectors, argA) &&
		strings.TrimSpace(valA) == strings.TrimSpace(valB)
}

// canonArgs is the canonical form of the arguments that make a call of
// tool name what it is, for the print of its record (intent.Intent.Print):
// its arguments as JSON with sorted keys, without the consent and the wait
// (waitArgs) and without the arguments that hold a secret
// (CLISpec.SecretFiles) — a secret does not enter the print at all, so two
// calls that differ only in it are one call, as they were before the
// print («Риск», conclusion 177, У4).
func (r *Registry) canonArgs(name string, args map[string]any) []byte {
	t, _ := r.Lookup(name)
	sig := make(map[string]any, len(args))
	for k, v := range args {
		if k != "confirmed" && k != "preview_id" && k != "preview_token" && !waitArgs[k] && !t.CLI.SecretFiles[k] {
			if sv, ok := v.(string); ok {
				v = normalizeDeleteSelector(name, k, sv)
			}
			sig[k] = v
		}
	}
	canon, err := json.Marshal(sig)
	if err != nil {
		return []byte{}
	}
	return canon
}

// changeRule is what a tool every send of which is a change declares to
// the layer of intents.
type changeRule struct {
	// read is the tool that shows the resource after a call whose outcome
	// is not known.
	read string
	// target resolves the resource a call names to the one way the layer
	// tells it by — the record's name and target («argument=id») — when
	// the tool takes it spelled more than one way (a VM by its id or its
	// name): a cut call is found however the repeat spells the resource
	// («Риск», conclusion 177, У11). nil: the call names it one way
	// (intentResource). It reads the cloud as the plan of the tool does,
	// through the same resolver, so the call reads once.
	target func(ctx context.Context, r *Registry, args map[string]any) (name, target string, err error)
	// nameSeparator divides the parts of a compound journal name. Notices
	// display a space between those parts.
	nameSeparator string
	// made: the tool makes a resource its list shows by name (Decl.Created).
	// A cut call whose resource is listed has an outcome that can be read:
	// its record closes and the repeat is answered as any call on a name
	// that is taken — the question is asked only while the list does not
	// show it («Риск», conclusion 179, У1).
	made bool
	// observe reports the live ID for the full key and whether the list
	// was complete enough to establish presence or absence.
	observe func(context.Context, *Registry, intent.Intent) (map[string]any, bool)
	// projectScopedObserve marks tools whose observed key (name and shared
	// catalogue zone) is only unique within a project, so a historical receipt
	// without project_id must not be settled from the active project's list.
	projectScopedObserve bool
	// checkList checks a recorded create against its list when the tool
	// scopes names to a source resource or requires a specific state
	// (backup_create: resource_id + resource_type + state == "created", #2517).
	checkList func(ctx context.Context, r *Registry, in intent.Intent) (found string, settled bool, listedID string)
	// notBilled: what the tool makes has no price of its own — a database
	// or a user of a cluster, which is billed. The question after a cut
	// call names a second billed resource only of a billed one: a price
	// is said where a tariff says it (CLAUDE.md §6, axis 4; «Риск»,
	// conclusion 288, У4). The zero value is billed.
	notBilled bool
	// settledBy reads the resource and says what the record of a cut call
	// of the tool means now: the change is made (the record closes, no
	// question), it goes on (no question, the plan waits for it), or the
	// resource is where the change started or elsewhere (the question). nil:
	// the question, always. An error is a question too.
	settledBy func(ctx context.Context, r *Registry, args map[string]any) (outcome, error)
}

// outcome is what the resource of a cut call says of it (settledBy).
type outcome int

const (
	// outcomeAsk: the resource is where the change started, or anywhere
	// but where it leads: a person decides whether to send one more.
	outcomeAsk outcome = iota
	// outcomeMade: the change is made; the record closes.
	outcomeMade
	// outcomeGoesOn: the change goes on; the record stays, nobody is asked.
	outcomeGoesOn
)

// paidCreate is the rule of a create of a resource billed from its first
// minute at the price of a cluster: the repeat of a call whose answer was
// lost would make a second one while the list does not show the first yet
// (release plan 1.9, «Повтор платного создания после потерянного ответа
// спрашивает заново»; D107). The resource is told by its name — and by
// the parent it is made in, parent, when it has one — whatever the other
// arguments of the repeat are.
func paidCreate(tool, parent string, name func(args map[string]any) string) changeRule {
	return changeRule{read: decls[tool].Created.list, made: true,
		target: func(_ context.Context, _ *Registry, args map[string]any) (string, string, error) {
			target := ""
			if id := stringArg(args, parent); parent != "" && id != "" {
				target = parent + "=" + id
			}
			return name(args), target, nil
		}}
}

// unbilledCreate is paidCreate of a resource with no price of its own
// (notBilled).
func unbilledCreate(tool, parent string, name func(args map[string]any) string) changeRule {
	rule := paidCreate(tool, parent, name)
	rule.notBilled = true
	return rule
}

// nameArg is the name of what a create makes when the call must give it.
func nameArg(args map[string]any) string { return stringArg(args, "name") }

// everySendIsAChange are the tools with no repeat that is a success: every
// call that reaches the cloud is one more change (a reboot). A tool
// declares itself here; the layer names no tool. For such a tool the
// record of a cut call is not settled by «the same call again» — that
// call would be a second change — so a consented call that finds one asks
// again (askAgainAfterACut), and the record's words send to the read, not
// to a repeat (release plan 1.9, «Слепой повтор действия, где каждый
// вызов — новое изменение»; «Риск», conclusion 138). The list is of new
// tools: a shipped tool does not join it without a decision — its
// consented call would start to answer a question.
var everySendIsAChange = map[string]changeRule{
	"dns_record_create": {read: "dns_records", made: true, notBilled: true, target: dnsRecordTarget, nameSeparator: "\x00", observe: observedDNSRecord},
	"vpc_route_create":  {read: "vpc_routes", made: true, target: vpcRouteTarget, observe: observedVPCRoute},
	"snat_create":       {read: "snat_list", made: true, projectScopedObserve: true, target: snatTarget, observe: observedGateway},
	// A reboot has no «already»: the VM runs before it and after it
	// (docs/internal/briefs/ops-wave-1.md §5).
	"vm_reboot": {read: "vm_get", target: vmTarget("vm_reboot")},
	// A start or a stop is made once the VM is where it leads: the state
	// of the VM tells the outcome of a cut call, and only a VM back where
	// the change started is asked about (the interim delta audit of 1.9,
	// FB19I-2; «Риск», conclusion 177, У13).
	"vm_start": {read: "vm_get", target: vmTarget("vm_start"), settledBy: vmSettled("vm_start")},
	"vm_stop":  {read: "vm_get", target: vmTarget("vm_stop"), settledBy: vmSettled("vm_stop")},
	// A backup by the same name is found before the question, but a lost
	// answer may leave it not yet listed: a repeat would make a second,
	// billed with no term («Риск», conclusion 164, У5; the audit of #1544,
	// Б2).
	"backup_create": {read: "backup_list", checkList: checkBackupCreateList},
	// A restore makes a new disk each time it is sent: the disk of a cut
	// one may come and be billed though the list does not show it yet
	// («Риск», conclusion 164, У5; the probe of #1580).
	"backup_restore": {read: "disk_list"},
	// The same rule is found before the question, but after a lost answer
	// the list of rules may not show it yet: a repeat would make a second
	// rule (the interim delta audit of 1.9, FB19I-12).
	// The group is told by its id however the call names it (#1608).
	"sg_rule_create": {read: "list_security_groups", target: groupTarget("sg_rule_create", "security_group", sgRuleArgsValid)},
	// The creates billed at the price of a cluster (D107).
	// The name is the one the plan of the tool makes the resource by:
	// the same function, where the tool has a default of its own.
	"pg_create":        paidCreate("pg_create", "", nameArg),
	"kafka_create":     paidCreate("kafka_create", "", nameArg),
	"redis_create":     paidCreate("redis_create", "", nameArg),
	"k8s_create":       paidCreate("k8s_create", "", k8sClusterNameArg),
	"k8s_add_nodepool": paidCreate("k8s_add_nodepool", "cluster_id", nodePoolName),
	"lb_create":        paidCreate("lb_create", "", nameArg),
	// The five more of D107 (the owner's decision of 13.11): a resource
	// billed or limited by the platform, its repeat after a lost answer a
	// second one while the list does not show the first.
	"vpc_create":       paidCreate("vpc_create", "", nameArg),
	"tg_create":        paidCreate("tg_create", "", nameArg),
	"ar_create":        paidCreate("ar_create", "", nameArg),
	"cert_import":      paidCreate("cert_import", "", nameArg),
	"pg_backup_create": paidCreate("pg_backup_create", "cluster_id", nameArg),
	// D112 (the owner's decision of 17.11, #1999): a create whose 2xx
	// names nothing it made (receipt.ErrUnusable) has an unknown outcome,
	// and no second create follows it — the same call again asks, as a
	// repeat of D107 does: a database or a user of a cluster while its list
	// does not show the name, a version of a secret always, for a second
	// version is a second change (Астра, #2113).
	"pg_db_create":   unbilledCreate("pg_db_create", "cluster_id", nameArg),
	"pg_user_create": unbilledCreate("pg_user_create", "cluster_id", nameArg),
	"secret_add_version": {read: "secret_get", target: func(_ context.Context, _ *Registry, args map[string]any) (string, string, error) {
		if path := stringArg(args, "path"); path != "" {
			return "", "path=" + path, nil
		}
		return "", "", nil
	}},
}

// spelledArgs are the arguments that name the resource of the record in
// as its call did: its target («argument=id») and its name, by the
// argument the tool names a resource by (intentResource).
func spelledArgs(in intent.Intent) map[string]any {
	args := map[string]any{}
	if arg, id, ok := strings.Cut(in.Target, "="); ok && id != "" {
		args[arg] = id
	}
	if in.Name != "" {
		arg := "name"
		if c, ok := createdOf(in.Tool); ok && c.arg != "" {
			arg = c.arg
		}
		args[arg] = in.Name
	}
	return args
}

// named is resourceOf for a layer that reads the answer of a call already
// made: a resolver that fails leaves the resource as the call spelled it.
func (r *Registry) named(ctx context.Context, name string, args map[string]any) (resource, target string) {
	if resource, target, err := r.resourceOf(ctx, name, args); err == nil {
		return resource, target
	}
	return intentResource(name, args)
}

// resourceOf is what the layer tells the resource of a call of tool name
// by: as the tool resolves it (changeRule.target), else as the call names
// it (intentResource). An error is the read of the resolver that failed.
func (r *Registry) resourceOf(ctx context.Context, name string, args map[string]any) (resource, target string, err error) {
	if rule := everySendIsAChange[name]; rule.target != nil {
		return rule.target(ctx, r, args)
	}
	resource, target = intentResource(name, args)
	if proven, ok := targetOfCall(ctx, name); ok {
		// VM actions accept a name as the alternative to vm_id. Their
		// continuation uses the resolved VM ID and has no output name.
		if proven.argument == "vm_id" && target == "" {
			resource = ""
		}
		_, target = intentResource(name, map[string]any{proven.argument: proven.id})
	}
	return resource, target, nil
}

// cutCalls are the records of this caller's own cut calls of the tool name
// on the resource the call names, for a tool of everySendIsAChange: the
// same tool, the same resource, the same key, not held, returned. A record
// of another key is not this caller's cut call, a held one is an
// operation going on, and one whose call has not returned is a call going
// on (callsGoingOn).
func (r *Registry) cutCalls(ctx context.Context, name string, args map[string]any) []intent.Intent {
	return r.callsOn(ctx, name, args, false)
}

// callsGoingOn are the records of this caller's own calls of the tool name
// on the resource the call names that have not returned (InFlight): the
// same as cutCalls, by the rule of intent.Settle — their outcome is not
// read and their records are not closed here (A19-9, #2429).
func (r *Registry) callsGoingOn(ctx context.Context, name string, args map[string]any) []intent.Intent {
	return r.callsOn(ctx, name, args, true)
}

// callsOn is cutCalls, or callsGoingOn when inFlight.
func (r *Registry) callsOn(ctx context.Context, name string, args map[string]any, inFlight bool) []intent.Intent {
	if everySendIsAChange[name].read == "" {
		return nil
	}
	// A resource that cannot be resolved names no cut call here: the call
	// with consent was refused for that before (intended), and a call
	// without consent gets the same refusal from the plan of the tool,
	// which reads through the same resolver.
	resource, target, err := r.resourceOf(ctx, name, args)
	root, ok := r.stateDir()
	if err != nil || !ok || (resource == "" && target == "") {
		return nil
	}
	// Records of the tool first: with none, no engine is built for the
	// key and the project of the call — a preview stays one engine.
	var ofTool []intent.Intent
	for _, in := range r.pendingIn(ctx, root) {
		// A held record is an operation evo goes on with, not a cut call
		// — unless a send of it was cut (CutSend: cutSendOf, or a cut
		// call whose change was seen going on, HoldCut).
		if (in.Held && in.CutSend.IsZero()) || in.Tool != name || in.Key == nil {
			continue
		}
		// A call that has not returned is going on, not cut: its record
		// is not this call's to read the outcome of or to close — the
		// rule of intent.Settle (A19-9, #2429; FB19I-34).
		if in.InFlight() != inFlight {
			continue
		}
		ofTool = append(ofTool, in)
	}
	if len(ofTool) == 0 {
		return nil
	}
	eng, _ := r.engineOfProjectCall(ctx, args)
	project := projectOfCall(eng, intent.Intent{Tool: name, Name: resource, Target: target}, args)
	var cut []intent.Intent
	for _, in := range ofTool {
		if (r.projectBound && !r.matchesRecord(ctx, in, eng)) || (!r.projectBound && in.ProjectID != project) {
			continue
		}
		if networkCreate(name) {
			if !networkTargetsOverlap(name, resource, target, in.Name, in.Target) {
				continue
			}
		} else if in.Name != resource || in.Target != target {
			if r.projectBound {
				continue
			}
			// A record written before the target was resolved names the
			// resource as its call spelled it: it is resolved the same
			// way. One that cannot be resolved now is not this call's.
			was, wasTarget, err := r.resourceOf(ctx, name, spelledArgs(in))
			if err != nil || was != resource || wasTarget != target {
				continue
			}
		}
		cut = append(cut, in)
	}
	if len(cut) == 0 {
		return nil
	}
	// The key the call goes with — that of its own project_id on a server
	// bound to projects, which has no engine without one.
	var cur *state.Maker
	if eng != nil {
		cur = eng.Maker()
	}
	var mine []intent.Intent
	for _, in := range cut {
		if cur == nil || in.Key.Other(cur) {
			continue
		}
		if inFlight {
			mine = append(mine, in)
			continue
		}
		// What the cut call made is listed: its outcome is read, the
		// record closes, and nobody is asked about it.
		if everySendIsAChange[name].made {
			if _, listed, id, row := r.checkListedResourceObserved(ctx, in, in.ProjectID, ""); listed {
				if r.settleObservedIntent(in, id, row, eng) {
					forgetPending(ctx)
					continue
				}
			}
		}
		// The resource tells the outcome (settledBy): made — the record
		// closes; going on — nobody is asked, the plan waits for it.
		if settled := everySendIsAChange[name].settledBy; settled != nil {
			switch o, err := settled(ctx, r, args); {
			case err == nil && o == outcomeMade:
				// The change is made on a resource that was there.
				intent.Close(in, history.Outcome{Result: history.Changed})
				forgetPending(ctx)
				continue
			case err == nil && o == outcomeGoesOn:
				// A transition is no outcome of the cut call: it may fall
				// back. The record becomes the operation the call waits
				// for, marked as a cut send — the call opens none of its
				// own to settle it with, and the next call finds it
				// wherever the VM ends up («Риск», the conclusion on #1652,
				// У14).
				if in.CutSend.IsZero() {
					intent.HoldCut(in, in.StartedAt)
					forgetPending(ctx)
				}
				continue
			}
		}
		mine = append(mine, in)
	}
	return mine
}

func displayIntentName(tool, name string) string {
	if separator := everySendIsAChange[tool].nameSeparator; separator != "" {
		return strings.ReplaceAll(name, separator, " ")
	}
	return name
}

// cutCallWarning is what the question says of the cut calls mine of tool
// name, and the field that names them: the last one, how many there were —
// cut, or answered with no word of what was done (a 2xx with no receipt,
// D112): the record does not tell the two apart, and the words fit both
// («Риск», conclusion 288, У3) —
// each may have taken effect — and the read that shows the resource
// (read_tool: a command of the CLI names its own command by it). It sends to the person, not to
// «confirmed again»: the consent given was to one change («Риск»,
// conclusion 145, У1).
func cutCallWarning(name string, mine []intent.Intent) (message string, interrupted map[string]any) {
	last := mine[len(mine)-1]
	what := firstNonEmptyStr(displayIntentName(name, last.Name), last.Target)
	rule := everySendIsAChange[name]
	interrupted = map[string]any{"tool": name, "read_tool": rule.read, "started_at": last.StartedAt.UTC().Format(time.RFC3339), "calls": len(mine)}
	if rule.made {
		// A create: what is at stake is a second resource — billed, unless
		// the rule says it has no price of its own (notBilled) — and the
		// list is where the first one shows — when it shows, which evo
		// does not say of the platform (a hypothesis, no run).
		stake := i18n.T("A yes now makes a second billed resource of the name if the first request was taken",
			"«Да» сейчас создаст второй платный ресурс с этим именем, если первый запрос был принят")
		if rule.notBilled {
			stake = i18n.T("A yes now sends the create of the name a second time, though the first may have made it",
				"«Да» сейчас отправит создание с этим именем ещё раз, хотя первое могло его сделать")
		}
		return i18n.Tf("An earlier %s of %s, started %s, got no answer that names what it made — it was cut, or the cloud's answer did not name it: the request may have been accepted, and what it made may not be listed yet — %s does not show it now. Nothing was sent. %s: check %s again first, ask the person whether to send one more %s, and proceed only with their yes.",
			"Предыдущий вызов %s для %s, начатый %s, не получил ответа, который называет созданное, — он оборван или ответ облака его не назвал: запрос мог быть принят, а созданное может ещё не быть в списке — %s сейчас его не показывает. Ничего не отправлено. %s: сначала проверьте %s ещё раз, спросите человека, отправлять ли ещё один %s, и продолжайте только с его «да».",
			name, quoteCloud(what), last.StartedAt.Local().Format("02.01.2006 15:04"), rule.read, stake, rule.read, name), interrupted
	}
	return i18n.Tf("An earlier %s of %s, started %s, was cut, or the cloud's answer did not name what was done: its outcome is unknown, and it may have taken effect. A call now is one more change, not a repeat of that one, so nothing was sent. %s shows the resource now; ask the person whether to send one more %s, and proceed only with their yes.",
			"Предыдущий вызов %s для %s, начатый %s, оборван или ответ облака не назвал сделанное: исход неизвестен, изменение могло произойти. Вызов сейчас — ещё одно изменение, а не повтор того, поэтому ничего не отправлено. Ресурс сейчас показывает %s; спросите человека, отправлять ли ещё одно (%s), и продолжайте только с его «да».",
			name, quoteCloud(what), last.StartedAt.Local().Format("02.01.2006 15:04"), rule.read, name),
		interrupted
}

// askAgainAfterACut answers a consented call of a tool of
// everySendIsAChange that finds the record of its own cut call: the call
// is not sent. A client that timed out and sends the same call again,
// with the consent of the first one, would make a second change the
// person consented to once. The answer is the question again, saying what
// is known; the record is closed (closeAsked), so the next consented call
// is sent as any other.
//
// The question is the one the call would get without its consent, with
// the cut call named in it: plan — the call without its consent (the
// gate makes it, withoutConsent) — gives the preview, so the person asked about «one more»
// sees what it costs, as the CLI shows it (CLAUDE.md §6, axis 4; «Риск»,
// the conclusion on D107, У9). A plan that does not answer a question —
// a read of it failed, it refuses — leaves the question as it is, with no
// preview: nothing is sent either way.
func (r *Registry) askAgainAfterACut(ctx context.Context, name string, args map[string]any, plan func(context.Context) (string, bool)) (string, bool) {
	if going := r.callsGoingOn(ctx, name, args); len(going) > 0 {
		return goingOnAnswer(name, going), true
	}
	mine := r.cutCalls(ctx, name, args)
	if len(mine) == 0 {
		return "", false
	}
	if err := r.checkWritableForConsent(ctx, name); err != nil {
		return errResult(err), true
	}
	message, interrupted := cutCallWarning(name, mine)
	out := map[string]any{"status": "confirmation_required"}
	if text, _ := plan(ctx); answerStatus(text) == "confirmation_required" {
		var m map[string]any
		if json.Unmarshal([]byte(text), &m) == nil {
			out = m
			if was, _ := m["message"].(string); was != "" {
				message += " " + was
			}
		}
	}
	out["message"], out["interrupted"] = message, interrupted
	r.closeAsked(ctx, mine)
	return toJSON(out), true
}

// goingOnAnswer answers a consented call of a tool of everySendIsAChange
// that finds its own earlier call on the resource not returned yet: a
// client that timed out sends the same call again while the first goes
// on, and a send now would be a second change on one consent («Риск»,
// conclusion 138). Nothing is sent, and the record stays the earlier
// call's: once it returns, its outcome is its own (A19-9, #2429).
func goingOnAnswer(name string, going []intent.Intent) string {
	last := going[len(going)-1]
	what := firstNonEmptyStr(displayIntentName(name, last.Name), last.Target)
	rule := everySendIsAChange[name]
	// The reason is that of every question (the CLI exits 3 on it): the
	// cloud was not called («Риск», conclusion 401, У3).
	return toJSON(map[string]any{"status": "confirmation_required", "reason": clierrors.CodeConfirmationRequired, "going_on": map[string]any{"calls": len(going), "read": rule.read},
		"message": i18n.Tf("An earlier %s of %s, started %s, has not returned yet: it is going on. A call now would be one more change, not a repeat of that one, so nothing was sent. Once it returns, %s shows the resource; whether to send one more is the person's decision.",
			"Предыдущий вызов %s для %s, начатый %s, ещё не вернулся: он идёт. Вызов сейчас — ещё одно изменение, а не повтор того, поэтому ничего не отправлено. Когда он вернётся, ресурс покажет %s; отправлять ли ещё одно — решение человека.",
			name, quoteCloud(what), last.StartedAt.Local().Format("02.01.2006 15:04"), rule.read)})
}

// closeAsked closes the records mine of the cut calls a question has just
// named — when the question is the answer of the call: over MCP it goes to
// the model, which is told to ask the person. A command of the CLI makes
// the call without consent itself and then answers the question — with
// --yes, by a script, by nobody under --dry-run — so its question closes
// nothing: the command says when a person answered it (CutCallAnswered).
// Until then every run finds the record and asks again (the interim delta
// audit of 1.9, high; «Риск», conclusion 176, У1 and У2).
func (r *Registry) closeAsked(ctx context.Context, mine []intent.Intent) {
	if callerOf(ctx) != nil {
		return
	}
	for _, in := range mine {
		if networkCreate(in.Tool) {
			// A question leaves the evidence available to every process.
			continue
		}
		// The person is asked; what the cut call did is still not
		// known: its line stays unknown — live for the journal.
		intent.Close(in, history.Outcome{Result: history.Unknown})
	}
	forgetPending(ctx)
}

// CutCallAnswered closes the records of the caller's own cut calls of the
// tool name on the resource args name: a person read the question that
// named them (the answer's "interrupted") and answered it at the terminal,
// yes or no. The call with consent that follows a yes is sent as any
// other; after a no nothing is sent, and the cut call is asked about no
// more. A question that named a floating IP whose create got no answer
// (interrupted.floating_ip, addressQuestion) records the person's answer
// on its mark.
func (r *Registry) CutCallAnswered(ctx context.Context, name string, args map[string]any, interrupted any) {
	if networkCreate(name) {
		return // Only redemption or an observed outcome may retire these sends.
	}
	r.addressAnswered(args, interrupted)
	for _, in := range r.cutCalls(ctx, name, args) {
		// Answered, not known: the line stays unknown (closeAsked).
		intent.Close(in, history.Outcome{Result: history.Unknown})
	}
	forgetPending(ctx)
}

// questionNamesTheCut is the question of a call without consent, with the
// caller's own cut call named in it: one question that says everything —
// the preview and the cut call — and the record closed (closeAsked), so
// the consented call that follows is sent as any other, not asked a second
// time («Риск», conclusion 145, У2). An answer that is not a question (a
// refusal, an answer with nothing to consent to) stays as it is, and so
// does the record.
func (r *Registry) questionNamesTheCut(ctx context.Context, name string, args map[string]any, answer string) string {
	if answerStatus(answer) != "confirmation_required" {
		return answer
	}
	mine := r.cutCalls(ctx, name, args)
	if len(mine) == 0 {
		return answer
	}
	var m map[string]any
	if json.Unmarshal([]byte(answer), &m) != nil {
		return answer
	}
	message, interrupted := cutCallWarning(name, mine)
	if was, _ := m["message"].(string); was != "" {
		message += " " + was
	}
	m["message"], m["interrupted"] = message, interrupted
	r.closeAsked(ctx, mine)
	return toJSON(m)
}

// sameToolNext reads the next step of answer when it is a call of tool
// itself (next_tool, next_args): the operation goes on, and that call
// goes on with it.
func sameToolNext(tool, answer string) (args map[string]any, ok bool) {
	var a struct {
		NextTool string         `json:"next_tool"`
		NextArgs map[string]any `json:"next_args"`
	}
	if json.Unmarshal([]byte(answer), &a) != nil || a.NextTool != tool {
		return nil, false
	}
	return a.NextArgs, true
}

// settleHeld closes the held records of this call of tool name once its
// answer is an outcome with no further step of the same tool: evo itself
// goes on with the operation no more — it ended, or the call handed the
// wait to a read. The step of a wait carries no consent (nextSameCall), so
// it writes no intent of its own, and nothing else would close the record
// of the call that started the operation. A question is not an outcome,
// and a record another key left is not this call's to close
// (intent.Settle). The record is of this call when the call names its
// resource as the record does — or when its answer does: a held record is
// named by id (its step's), and a call that names the VM by its name
// answers with that id («Риск», conclusion 137, У1).
func (r *Registry) settleHeld(ctx context.Context, name string, args map[string]any, answer string) {
	resource, target := r.named(ctx, name, args)
	root, ok := r.stateDir()
	if !ok {
		return
	}
	var held []intent.Intent
	for _, in := range r.pendingIn(ctx, root) {
		if !in.Held || in.Tool != name {
			continue
		}
		// The answer names the record's target for a call that named
		// the resource another way; a record that names what the
		// operation makes (a restore: the copy and the new disk) is of
		// the call that names the same — another disk of the same copy
		// is another operation («Риск», conclusion 176, У4).
		if (in.Name == resource && in.Target == target && (resource != "" || target != "")) ||
			(in.Name == "" && answerNames(answer, in.Target)) {
			held = append(held, in)
		}
	}
	if len(held) == 0 || answerOutcomeUnknown(answer) || answerStatus(answer) == "confirmation_required" ||
		refusedTheCall[answerReason(answer)] {
		return
	}
	if _, goesOn := sameToolNext(name, answer); goesOn {
		return
	}
	eng, _ := r.engineOfProjectCall(ctx, args)
	out := historyOutcome(name, args, answer)
	for _, in := range held {
		if r.matchesRecord(ctx, in, eng) {
			intent.Close(in, out)
			forgetPending(ctx)
		}
	}
}

// goesOn tells a call of tool name on the resource args name whose
// operation this caller began and evo still goes on with: its held record,
// named as the call names the resource.
func (r *Registry) goesOn(ctx context.Context, name string, args map[string]any) (held intent.Intent, ok bool) {
	resource, target, err := r.resourceOf(ctx, name, args)
	root, rooted := r.stateDir()
	if err != nil || !rooted || (resource == "" && target == "") {
		return intent.Intent{}, false
	}
	for _, in := range r.pendingIn(ctx, root) {
		if in.Held && in.Tool == name && in.Name == resource && in.Target == target {
			eng, _ := r.engineOfProjectCall(ctx, args)
			if !r.matchesRecord(ctx, in, eng) {
				continue
			}
			return in, true
		}
	}
	return intent.Intent{}, false
}

// cutSendOf marks the held record of the operation a call went on with
// when the call sent its write again (callSent) and ended with no outcome:
// the next call asks rather than sends a third time («Риск», conclusion
// 177, У13). A call that sent nothing — it only read the operation — or
// that has its outcome leaves the record as it was.
func cutSendOf(ctx context.Context, held intent.Intent, answer string) {
	if callerErr(ctx) == nil && !answerOutcomeUnknown(answer) {
		return
	}
	if !callSent(ctx) {
		return
	}
	intent.MarkCutSend(held, clock.Now())
	forgetPending(ctx)
}

// heldSince is the start of the operation of tool on target («argument=id»)
// that a call with this key began and evo still goes on with — its held
// record; ok false when there is none: the operation is somebody else's, or
// another key's, or evo stopped waiting for it. The limit of the repeats
// of the operation counts from there, not from each repeat.
func (r *Registry) heldSince(ctx context.Context, eng *engine.Engine, tool, arg, id string) (since time.Time, ok bool) {
	root, ok := r.stateDir()
	if eng == nil || !ok {
		return time.Time{}, false
	}
	target := arg + "=" + id
	for _, in := range r.pendingIn(ctx, root) {
		if in.Held && in.Tool == tool && in.Target == target && r.matchesRecord(ctx, in, eng) {
			return in.StartedAt, true
		}
	}
	return time.Time{}, false
}

// refusedTheCall are the reasons of a refusal that speaks of the call, not
// of the operation it asked about: the request was throttled, or the key
// or the setup did not let it through. The operation may go on all the
// same, so a held record stays. (For the call that sends the write they
// are an outcome — nothing was sent: intent.OutcomeUnknown.)
var refusedTheCall = map[string]bool{
	clierrors.CodeAPIRateLimited: true, clierrors.CodeAuthRequired: true, clierrors.CodeAuthExpired: true,
	clierrors.CodeAuthFailed: true, clierrors.CodeConfigInvalid: true,
}

// answerNames tells an answer that names the resource of target
// («argument=id») in the field of that argument: vm_id of a VM's answer.
func answerNames(answer, target string) bool {
	arg, id, ok := strings.Cut(target, "=")
	if !ok || id == "" {
		return false
	}
	var m map[string]any
	if json.Unmarshal([]byte(answer), &m) != nil {
		return false
	}
	got, _ := m[arg].(string)
	return got == id
}

// answerStatus is the status of a tool's answer, "" when it has none.
func answerStatus(answer string) string {
	var a struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal([]byte(answer), &a)
	return a.Status
}

// namedKept is the answer of a call of tool name with the records of the
// same call on the same resource that another key left
// (pending_operations): this call does not settle them, with consent or
// without — an already_deleted of this key says what this key sees — so
// every answer of it names them, not only the first answer of the process
// («Риск», conclusions 128 and 135).
func (r *Registry) namedKept(ctx context.Context, name string, args map[string]any, answer string) string {
	resource, target := r.named(ctx, name, args)
	root, ok := r.stateDir()
	if !ok || (resource == "" && target == "") {
		return answer
	}
	// The records of this directory, as the first notice reads them; the key
	// of the call is asked for only when one of them is of this call — a
	// call with nothing left builds no engine.
	own, _ := ctx.Value(callRecordsKey{}).(*callRecords)
	var same []intent.Intent
	for _, in := range r.pendingIn(ctx, root) {
		if r.projectBound && (in.OpenedHere() || (own != nil && slices.Contains(own.ids, in.ID))) {
			continue
		}
		if in.Tool == name && sameIntentName(name, in.Name, resource) && sameIntentTarget(name, in.Target, target) && in.Key != nil {
			same = append(same, in)
		}
	}
	if len(same) == 0 {
		return answer
	}
	eng, _ := r.engineOfProjectCall(ctx, args)
	if eng == nil {
		return answer
	}
	var notes []string
	var noteSnap *pendingAccessSnap
	if callerOf(ctx) != nil {
		noteSnap = &pendingAccessSnap{cli: true}
	}
	for _, in := range same {
		if (r.projectBound && in.DifferentMaker(eng.Maker(), makerFingerprint(eng))) || (!r.projectBound && in.Key.Other(eng.Maker())) {
			note, _ := r.pendingNote(in, eng, noteSnap)
			notes = append(notes, note)
			if r.projectBound && own != nil {
				if own.kept == nil {
					own.kept = make(map[pendingRecordID]bool)
				}
				own.kept[pendingRecordID{in.Dir, in.ID}] = true
			}
		}
	}
	if named, ok := withNotes(answer, notes); ok {
		return named
	}
	return answer
}

// intentResource is what a call names its resource by: the argument the create
// declares (Decl.Created: name, bucket, path…), else the first of the
// arguments it names what it makes by (Decl.CreateName) the call gives — a
// DNS zone by its name, else by its domain, the name the platform gives a
// zone without one (#1989) — else name; and, for a call on an existing
// resource, its first declared id argument (Decl.IDArgs) as «argument=id»
// («Риск», conclusion 46, condition 2).
func intentResource(tool string, args map[string]any) (name, target string) {
	arg := "name"
	if c, ok := createdOf(tool); ok && c.arg != "" {
		arg = c.arg
	}
	name, _ = args[arg].(string)
	if c, ok := createNameOf(tool); ok && name == "" {
		for _, a := range c.args {
			if name, _ = args[a].(string); name != "" {
				break
			}
		}
	}
	for _, a := range decls[tool].IDArgs {
		if a.why == whyProjectArg {
			continue
		}
		if v, _ := args[a.name].(string); v != "" {
			if v = normalizeDeleteSelector(tool, a.name, v); v != "" {
				return name, a.name + "=" + v
			}
		}
	}
	// A delete that also accepts an alternative selector (such as ip_address
	// alongside id) still names its resource when called by that selector.
	if name == "" {
		if d, ok := deleteOf(tool); ok {
			for _, set := range decls[tool].RequiredOneOf {
				if !slices.Contains(set, d.arg) {
					continue
				}
				for _, alt := range set {
					if alt == d.arg {
						continue
					}
					if v, _ := args[alt].(string); v != "" {
						if v = normalizeDeleteSelector(tool, alt, v); v != "" {
							return v, ""
						}
					}
				}
			}
		}
	}
	return name, ""
}

// intentTarget is the resource in addresses by id when its write lands
// there: the declared target of its tool (idArg.target) that the record
// names (Target, «argument=id»).
func intentTarget(in intent.Intent) (a idArg, id string, ok bool) {
	arg, id, found := strings.Cut(in.Target, "=")
	if !found || id == "" {
		return idArg{}, "", false
	}
	for _, a := range targetArgs(in.Tool) {
		if a.name == arg {
			return a, id, true
		}
	}
	return idArg{}, "", false
}

// apiStatusField carries the status of the API's answer from errAnswer to
// the record of the call, inside the handler; outer takes it out of the
// answer (withoutAPIStatus).
const apiStatusField = "_api_status"

const apiRefusedField = "_api_refused"

const apiLocalTimeoutField = "_api_local_timeout"

func answerLocalTimeout(answer string) bool {
	if !strings.Contains(answer, `"`+apiLocalTimeoutField+`"`) {
		return false
	}
	var a struct {
		LocalTimeout bool `json:"_api_local_timeout"`
	}
	return json.Unmarshal([]byte(answer), &a) == nil && a.LocalTimeout
}

func answerOutcomeUnknown(answer string) bool {
	if strings.Contains(answer, `"`+apiRefusedField+`"`) {
		var result struct {
			Refused bool `json:"_api_refused"`
		}
		if json.Unmarshal([]byte(answer), &result) == nil && result.Refused {
			return false
		}
	}
	return intent.OutcomeUnknown(answerReason(answer), answerHTTPStatus(answer))
}

// answerHTTPStatus is the status of the API's answer a tool's error answer
// carries (apiStatusField), 0 when none: a refusal of the platform (4xx)
// is an outcome known, though its reason is API_ERROR as a 5xx's is.
func answerHTTPStatus(answer string) int {
	var a struct {
		Status float64 `json:"_api_status"`
	}
	if json.Unmarshal([]byte(answer), &a) != nil {
		return 0
	}
	return int(a.Status)
}

// withoutAPIStatus is answer without apiStatusField: the status is the
// record's, not the caller's — the answer stays the same whichever 4xx
// the platform gave (CMP-7).
func withoutAPIStatus(answer string) string {
	if !strings.Contains(answer, `"`+apiStatusField+`"`) &&
		!strings.Contains(answer, `"`+apiRefusedField+`"`) &&
		!strings.Contains(answer, `"`+apiLocalTimeoutField+`"`) {
		return answer
	}
	var m map[string]any
	if json.Unmarshal([]byte(answer), &m) != nil {
		return answer
	}
	delete(m, apiStatusField)
	delete(m, apiRefusedField)
	delete(m, apiLocalTimeoutField)
	return toJSON(m)
}

// answerReason is the reason of a tool's answer, "" when it has none.
func answerReason(answer string) string {
	// "error" is a string in a tool's answer and an object in the CLI's
	// --json one: one struct of both failed to decode a tool's error, and
	// every such answer read as one with no reason — an outcome — so the
	// record of a call whose answer was lost was closed (the audit of
	// #1544, Б2).
	var a map[string]any
	if json.Unmarshal([]byte(answer), &a) != nil {
		return ""
	}
	if r, _ := a["reason"].(string); r != "" {
		return r
	}
	if e, _ := a["error"].(map[string]any); e != nil {
		r, _ := e["reason"].(string)
		return r
	}
	return ""
}

// PendingNotes are the intents root's earlier runs left, in words: what
// was sent, where, when, and where to look — no advice to delete: the
// resource may be the person's now (R-56). The lines are the same in
// doctor and in the first answer of a tool over MCP.
func (r *Registry) PendingNotes(root string) []string {
	notes, _ := r.pendingNotes(root, nil, callResource{})
	return notes
}

// PendingNotesCLI returns PendingNotes formatted for the CLI surface, using
// CLI commands (such as "evo vm list" / "evo vm create") instead of MCP tool
// identifiers.
func (r *Registry) PendingNotesCLI(root string) []string {
	notes, _, _ := r.selectPending(root, nil, callResource{}, nil, nil, false, true)
	return notes
}

// PendingNotesReadOnly returns the same notes as PendingNotes without
// cleaning up abandoned unsent receipts or creating lock files on disk.
func (r *Registry) PendingNotesReadOnly(root string) []string {
	notes, _, _ := r.selectPending(root, nil, callResource{}, nil, nil, true, false)
	return notes
}

// PendingNotesReadOnlyCLI returns the same read-only notes formatted for the
// CLI surface, using CLI commands instead of MCP tool identifiers.
func (r *Registry) PendingNotesReadOnlyCLI(root string) []string {
	notes, _, _ := r.selectPending(root, nil, callResource{}, nil, nil, true, true)
	return notes
}

// pendingNotes are PendingNotes without the records of the ids own, and
// whether any was left out.
func (r *Registry) pendingNotes(root string, own []string, call callResource) (notes []string, leftOut bool) {
	notes, leftOut, _ = r.selectPending(root, own, call, nil, nil, false, false)
	return notes, leftOut
}

type pendingRecordID struct{ dir, id string }

func (r *Registry) selectPending(root string, own []string, call callResource, shown, kept map[pendingRecordID]bool, readOnly, cli bool) (notes []string, leftOut bool, delivered []pendingRecordID) {
	var records []intent.Intent
	if readOnly {
		records = r.pendingIntentsReadOnly(root)
	} else {
		records = r.pendingIntents(root)
	}
	if len(records) == 0 {
		return nil, false, nil
	}
	var named []intent.Intent
	engines := map[string]*engine.Engine{}
	engineFor := func(in intent.Intent) *engine.Engine {
		project := ""
		if r.projectBound {
			project = projectscope.Canonical(in.ProjectID)
		}
		eng, found := engines[project]
		if !found {
			eng = r.noticeEngine(project)
			engines[project] = eng
		}
		return eng
	}
	hasDecisions := intent.HasManualDecisions()
	manuallyClosed := 0
	for _, in := range records {
		if (r.projectBound && in.OpenedHere()) || slices.Contains(own, in.ID) {
			leftOut = true
			continue
		}
		k := pendingRecordID{in.Dir, in.ID}
		if hasDecisions && manualReviewClosed(root, in, engineFor(in)) {
			if !shown[k] {
				delivered = append(delivered, k)
				manuallyClosed++
			}
			continue
		}
		if shown[k] && !kept[k] {
			continue
		}
		delivered = append(delivered, k)
		named = append(named, in)
	}
	// The newest are named in full, oldest of them first; the rest in one
	// line that sends to doctor, which names every one. Nothing is closed
	// by the fold («Риск», conclusion 187, У3). A record of the resource
	// the call names is never folded, however old, and takes none of the
	// places of the newest: for a tool that asks no question after a cut
	// call the note is the only word of it (У3-1).
	slices.SortStableFunc(named, func(a, b intent.Intent) int { return a.StartedAt.Compare(b.StartedAt) })
	matches := func(in intent.Intent) bool { return kept[pendingRecordID{in.Dir, in.ID}] || call.names(in) }
	others := 0
	for _, in := range named {
		if !matches(in) {
			others++
		}
	}
	if len(named) == 0 && manuallyClosed == 0 {
		return nil, leftOut, nil // nothing to name: no engine is built for the key
	}
	fold := max(others-foldPendingAfter, 0)
	folded := 0

	var noteSnap *pendingAccessSnap
	if cli {
		noteSnap = &pendingAccessSnap{cli: true}
	}
	for _, in := range named {
		if folded < fold && !matches(in) {
			folded++
			continue
		}
		note, _ := r.pendingNote(in, engineFor(in), noteSnap)
		notes = append(notes, note)
	}
	if folded > 0 {
		if cli {
			notes = append(notes, i18n.Tf("and %d more, started before these: evo doctor shows every one",
				"и ещё %d, начатых раньше этих: evo doctor показывает все", folded))
		} else {
			// One text on both surfaces; over HTTP the server has no doctor
			// tool, so the default text points to evo doctor and stdio MCP.
			notes = append(notes, i18n.Tf("and %d more, started before these: evo doctor (over MCP on stdio — the doctor tool) shows every one",
				"и ещё %d, начатых раньше этих: evo doctor (по MCP по stdio — инструмент doctor) показывает все", folded))
		}
	}
	if manuallyClosed > 0 {
		notes = append(notes, manualClosedSummary(manuallyClosed))
	}
	return notes, leftOut, delivered
}

// callResource is the resource a call names (intentResource), whose
// records the fold of the first answer never hides.
type callResource struct{ name, target string }

// callOn is the resource of a call of tool with args.
func callOn(tool string, args map[string]any) callResource {
	name, target := intentResource(tool, args)
	return callResource{name, target}
}

// names tells a record of the resource: by its name or by its target,
// whichever tool left it — a delete after a cut create of it.
func (c callResource) names(in intent.Intent) bool {
	return c.name != "" && sameIntentName(in.Tool, in.Name, c.name) || c.target != "" && sameIntentTarget(in.Tool, in.Target, c.target)
}

// foldPendingAfter is how many records of cut calls the first answer and
// the CLI's stderr name in full (pendingNotes).
const foldPendingAfter = 5

// pendingIntents are the intents a run in root reads: the folder's and the
// configuration directory's (evo login's key, № 37), oldest first in each.
func (r *Registry) pendingIntents(root string) []intent.Intent {
	var out []intent.Intent
	for _, dir := range intent.Dirs(root) {
		out = append(out, intent.PendingFor(dir, r.admitRecordProject)...)
	}
	return out
}

// pendingIntentsReadOnly reads pending intents without cleaning up abandoned
// unsent receipts or creating lock files on disk.
func (r *Registry) pendingIntentsReadOnly(root string) []intent.Intent {
	var out []intent.Intent
	for _, dir := range intent.Dirs(root) {
		out = append(out, intent.PendingForReadOnly(dir, r.admitRecordProject)...)
	}
	return out
}

// pendingNote is one intent in words. A record is a file of the project
// directory, which comes with git clone as well as evo wrote it: each of
// its strings goes into evo's sentence on one line and in quotes, as a
// name from the cloud does (quoteCloud; FB180-2, R-67).
func (r *Registry) pendingNote(in intent.Intent, eng *engine.Engine, snap ...*pendingAccessSnap) (note string, hasAccess bool) {
	cli := len(snap) > 0 && snap[0] != nil && snap[0].cli
	formatTool := func(name string) string {
		if cli {
			return cliCommand(name)
		}
		return name
	}
	var cur *state.Maker
	if eng != nil {
		cur = eng.Maker()
		defer func() {
			var ah string
			if len(snap) > 0 && snap[0] != nil && snap[0].sf != nil {
				ah = r.pendingAccessHintFrom(snap[0].sf, in, eng, snap[0].shown)
			} else {
				ah = r.pendingAccessHint(in, eng)
			}
			if ah != "" {
				note += ah
				hasAccess = true
			}
		}()
	}
	started := in.StartedAt.Local().Format("02.01.2006 15:04")
	if in.Note != "" {
		if r.projectBound {
			return i18n.Tf("An earlier call in project %s needs review. Ask the server operator to check its local record.",
				"Прежний вызов в проекте %s требует проверки. Попросите оператора сервера проверить локальную запись.", quoteCloud(in.ProjectID)), false
		}
		// Its own words; the record stays until the person removes it:
		// no list of a tool tells its outcome.
		return i18n.Tf("%s, started %s (%s, pid %d); once checked, delete the record %s",
			"%s, начат %s (%s, pid %d); после проверки удалите запись %s",
			quoteCloud(in.Note), started, quoteCloud(in.Surface), in.PID, filepath.Join(in.Dir, in.ID+".json")), false
	}
	where := ""
	if in.ProjectID != "" {
		where = i18n.Tf(" in project %s", " в проекте %s", quoteCloud(in.ProjectID))
	}
	if in.Zone != "" {
		where += i18n.Tf(", zone %s", ", зона %s", quoteCloud(in.Zone))
	}
	// A call on an existing resource is named by its id (Target).
	name := firstNonEmptyStr(displayIntentName(in.Tool, in.Name), in.Target)
	if name == "" {
		name = i18n.T("(no name)", "(без имени)")
	} else {
		name = quoteCloud(name)
	}
	tool := quoteCloud(formatTool(in.Tool))
	// A call that has not returned: no outcome to tell yet — the same
	// rule as the answer that sends nothing beside it (goingOnAnswer;
	// «Риск», conclusion 401, У2).
	if in.InFlight() {
		return i18n.Tf("%s %s%s, started %s (%s, pid %d): the call has not returned yet, it is going on",
			"%s %s%s, начат %s (%s, pid %d): вызов ещё не вернулся, он идёт",
			tool, name, where, started, quoteCloud(in.Surface), in.PID), false
	}
	outcome := i18n.T("the cloud did not answer, the outcome is unknown", "облако не ответило, исход неизвестен")
	if in.Tool == "ca_delete" {
		// The DELETE may have answered before cancellation interrupted the poll.
		outcome = i18n.T("deletion has not been confirmed", "удаление не подтверждено")
	}
	head := i18n.Tf("%s %s%s, started %s (%s, pid %d): %s",
		"%s %s%s, начат %s (%s, pid %d): %s",
		tool, name, where, started, quoteCloud(in.Surface), in.PID, outcome)
	// An operation that goes on: the call that started it ended at its
	// time limit, and the step its answer named goes on with it.
	other := in.Key.Other(cur)
	same := !other
	if r.projectBound {
		fingerprint := makerFingerprint(eng)
		other = in.DifferentMaker(cur, fingerprint)
		same = in.SameMaker(cur, fingerprint)
	}
	if in.Held && same {
		return i18n.Tf("%s %s%s, started %s (%s, pid %d): the call ended at its time limit and the operation was still going — the same %s on it goes on; the record stays while evo goes on with the operation, and closes when a call of %s ends it or stops waiting for it",
			"%s %s%s, начат %s (%s, pid %d): вызов закончился на пределе времени, операция ещё шла — тот же %s на нём продолжит; запись остаётся, пока evo сам продолжает операцию, и закрывается, когда вызов %s её завершит или перестанет её ждать",
			tool, name, where, started, quoteCloud(in.Surface), in.PID, tool, tool), false
	}
	// A record another key left: a call with this key does not settle it
	// (intent.Settle), and this key may not see what that one changed.
	if other {
		return head + i18n.Tf(" — sent with another key (%s): a call with this key does not close the record; run evo doctor with that key",
			" — отправлено другим ключом (%s): вызов этим ключом запись не закроет; запустите evo doctor с тем ключом", quoteCloud(in.Key.KeyID)), false
	}
	if in.Tool == "ca_delete" {
		return head + i18n.T(" — check the app by name with ca_get (evo ca get in the CLI)",
			" — проверьте приложение по имени через ca_get (в CLI — evo ca get)"), false
	}
	// Every call of the tool is one more change: the same call again does
	// not settle the record, it changes the resource a second time.
	if read := everySendIsAChange[in.Tool].read; read != "" {
		return head + i18n.Tf(" — check the result with %s; the same %s again is one more change, not a repeat: whether to send it is the person's decision",
			" — проверьте результат через %s; тот же %s ещё раз — это ещё одно изменение, а не повтор: слать ли его — решает человек", quoteCloud(read), tool), false
	}
	// A delete addressed by id is not looked up in the list of the call's
	// project, which does not tell a deleted resource from one of another
	// project (R-82): doctor reads it by id and says what to do.
	if _, k, id, byID := deleteByID(in); byID {
		if k.card == nil {
			if in.Name != "" && in.ProjectID != "" && k.listTool != "" {
				return head + i18n.Tf(" — check %s for %s (id %s); the same %s with the same arguments settles the record",
					" — проверьте %s по %s (id %s); тот же %s с теми же аргументами закроет запись", quoteCloud(formatTool(k.listTool)), name, quoteCloud(id), tool), false
			}
			// No read by id closes it: doctor says the same and no more.
			return head + i18n.Tf(" — evo has no read by id that tells a deleted %s from one of another project: check %s where it was — the same %s with the same arguments settles the record",
				" — у evo нет чтения по id, которое отличит удалённый ресурс «%s» от ресурса другого проекта: проверьте %s там, где он был, — тот же %s с теми же аргументами закроет запись", k.what, quoteCloud(id), tool), false
		}
		return head + i18n.T(" — evo doctor checks it by id", " — evo doctor проверит по id"), false
	}
	// The same call is the same arguments (intent.Settle): another call
	// of the tool on the resource leaves the record.
	return head + i18n.Tf(" — check %s for %s; the same %s with the same arguments settles it",
		" — проверьте %s по %s; тот же %s с теми же аргументами закроет запись", quoteCloud(formatTool(r.listToolOf(in.Tool))), name, tool), false
}

// noticeEngine uses the admitted record's project even if the default
// project cannot be used with the current credentials.
func (r *Registry) noticeEngine(project string) *engine.Engine {
	if r.newEngine == nil {
		return nil
	}
	if project != "" {
		eng, _ := r.engineForRecord(project)
		return eng
	}
	eng, _ := r.newEngine(nil)
	return eng
}

// deleteByID tells an intent of a delete of the resource it addresses by
// id: its kind and the id. The target of a delete inside a parent is the
// parent, and reading it tells nothing of the child: not one.
func deleteByID(in intent.Intent) (a idArg, k *ownerKind, id string, ok bool) {
	a, id, ok = intentTarget(in)
	if !ok {
		return idArg{}, nil, "", false
	}
	if d, isDelete := deleteOf(in.Tool); !isDelete || d.parent == a.name {
		return idArg{}, nil, "", false
	}
	return a, a.kind, id, true
}

// checkPending is what doctor finds out about the intent in and whether
// its outcome is now known (the record closes): a delete of a resource
// addressed by id is checked by a read of that id (checkByID), any other
// by the list of what it names (checkByList).
func (r *Registry) checkPending(ctx context.Context, in intent.Intent, eng *engine.Engine, recordedVMID string) (found string, settled bool, listedID string, row map[string]any) {
	_, k, id, byID := deleteByID(in)
	if r.projectBound {
		// Disk cards verify the key for both diagnostics in readSkipOf.
		if in.InFlight() || (k != kindDisk && !in.SameMaker(eng.Maker(), makerFingerprint(eng))) {
			return "", false, "", nil
		}
		ctx = withCallProject(ctx, in.ProjectID)
	}
	if byID {
		found, settled, listedID = r.checkByID(ctx, in, k, id, eng)
		return found, settled, listedID, nil
	}
	return r.checkListedResourceObserved(ctx, in, eng.Config.ProjectID, recordedVMID)
}

func settledRecordSuffix(ctx context.Context) string {
	if isDryRun(ctx) {
		return i18n.T("; dry-run: record remains open", "; dry-run: запись оставлена открытой")
	}
	return i18n.T("; the record is closed", "; запись закрыта")
}

// checkByID checks a cut delete of the resource id by reading it by id
// (readByID). found is "" when doctor has nothing to add to the record's
// words.
func (r *Registry) checkByID(ctx context.Context, in intent.Intent, k *ownerKind, id string, eng *engine.Engine) (found string, settled bool, gone string) {
	what, tool := quoteCloud(id), quoteCloud(in.Tool)
	m, isGone, skip, err := r.readByID(ctx, k, id, in.Key, in.KeyFingerprint, eng)
	switch {
	case k == kindDisk && skip == readOtherKey:
		return i18n.T("not checked: the delete was sent with another key", "не проверено: удаление было отправлено другим ключом"), false, ""
	case skip == readNoKeyProof:
		return i18n.T("not checked: the record does not identify the original access key", "не проверено: запись не позволяет подтвердить исходный ключ доступа"), false, ""
	case skip == readNoCard || skip == readOtherKey:
		// Never closed here; the record's own words say why (pendingNote).
		return "", false, ""
	case skip == readUnverified:
		return i18n.T("not checked: disk identity or project membership could not be verified", "не проверено: не удалось подтвердить ID диска или его принадлежность проекту"), false, ""
	case skip == readNoKey:
		return i18n.Tf("not checked: the record or this run names no key, and another key may not see %s — run doctor with the key that sent the delete",
			"не проверено: запись или этот запуск не называет ключ, а другой ключ может не видеть %s — запустите doctor с ключом, который отправил удаление", what), false, ""
	case err == nil && k == kindDisk && !diskCardMatches(m, id, firstNonEmptyStr(in.ProjectID, eng.Config.ProjectID)):
		return i18n.T("not checked: the disk card does not match the recorded target", "не проверено: карточка диска не соответствует цели записи"), false, ""
	case err == nil:
		status := firstNonEmptyStr(stringArg(m, "status"), stringArg(m, "state"))
		return i18n.Tf("%s %s is still there (status %s): the delete did not take effect, or is still going — run doctor again, or the same %s",
			"%s %s ещё есть (статус %s): удаление не прошло или ещё идёт — повторите doctor или тот же %s", k.what, what, quoteCloud(status), tool), false, ""
	case isGone:
		return i18n.Tf("the read of %s %s by id, with the key that sent the delete, answers that it is not there: the delete took effect%s",
			"чтение ресурса «%s» %s по id ключом, который отправил удаление, отвечает, что его нет: удаление прошло%s", k.what, what, settledRecordSuffix(ctx)), true, ""
	}
	reason, _, _ := errReason(err, nil)
	return i18n.Tf("could not read %s %s by id (%s): not checked — run doctor again",
		"не удалось прочитать ресурс «%s» %s по id (%s): не проверено — повторите doctor", k.what, what, quoteCloud(reason)), false, ""
}

// readSkip is why a read by id was not sent.
type readSkip int

const (
	readSent readSkip = iota
	// readNoCard: the kind has no read by id.
	readNoCard
	// readOtherKey: this run's key is surely not the one that sent the
	// call.
	readOtherKey
	// readNoKey: the call or this run names no key.
	readNoKey
	// readNoKeyProof: the record cannot identify the original access key.
	readNoKeyProof
	// readUnverified: the target could not be admitted for a card read.
	readUnverified
)

// readByID checks a recorded target with the key that sent the operation.
// Only absence on the card can settle the record. A restricted disk read
// first requires membership in the record's project.
func (r *Registry) readByID(ctx context.Context, k *ownerKind, id string, key *state.Maker, fingerprint string, eng *engine.Engine) (m map[string]any, gone bool, skip readSkip, err error) {
	if skip := readSkipOf(k, key, fingerprint, eng); skip != readSent {
		return nil, false, skip, nil
	}
	if k == kindDisk && !isUUID(id) {
		return nil, false, readUnverified, nil
	}
	c := &ownerCall{r: r}
	if r.projectBound || k == kindDisk {
		if err := authorize(ctx, eng); err != nil {
			return nil, false, readSent, err
		}
		c.eng = eng
		c.args = map[string]any{"project_id": eng.Config.ProjectID}
	}
	// Only the card can establish absence. Even a list returning 404
	// leaves the delete open and must never lead to a global lookup.
	if r.projectBound && k == kindDisk {
		if err := k.check(ctx, c, k, id); err != nil {
			return nil, false, readUnverified, nil
		}
	}
	m, err = k.card(ctx, c, id)
	return m, err != nil && notThere(err), readSent, err
}

// readSkipOf is why readByID would send no read of kind k for a call sent
// with key, in a run with the key cur; readSent when it would.
func readSkipOf(k *ownerKind, key *state.Maker, fingerprint string, eng *engine.Engine) readSkip {
	cur := eng.Maker()
	switch {
	case k == nil || k.card == nil:
		return readNoCard
	case key.Other(cur):
		return readOtherKey
	case key == nil || cur == nil:
		return readNoKey
	case k == kindDisk && (key.KeyID == "" || cur.KeyID == ""):
		return readNoKey
	}
	if k == kindDisk {
		if key.KeyID != cur.KeyID || fingerprint != "" && fingerprint != makerFingerprint(eng) {
			return readOtherKey
		}
		// An account can have two keys with the same display mask.
		if fingerprint == "" {
			return readNoKeyProof
		}
	}
	return readSent
}

// checkByListWithStatus settles a create by its recorded VM ID or a unique
// name in the declared list and returns its status. A delete is settled when
// its target is absent.
func (r *Registry) checkByListWithStatus(ctx context.Context, in intent.Intent, active string) (found string, settled bool, listedID, listedStatus string) {
	found, settled, listedID, listedStatus, _ = r.checkListedResourceDetail(ctx, in, active, "")
	return found, settled, listedID, listedStatus
}

func (r *Registry) checkListedResourceObserved(ctx context.Context, in intent.Intent, active, recordedVMID string) (found string, settled bool, listedID string, row map[string]any) {
	found, settled, listedID, _, row = r.checkListedResourceDetail(ctx, in, active, recordedVMID)
	return found, settled, listedID, row
}

func (r *Registry) checkListedResourceDetail(ctx context.Context, in intent.Intent, active, recordedVMID string) (found string, settled bool, listedID, listedStatus string, row map[string]any) {
	// The list is the active project's: an intent of another one is not
	// read in it — a target of a delete there is «not listed» here
	// whatever happened to it («Риск», conclusion 47; the lesson of L3).
	if in.ProjectID != "" && active != "" && projectscope.Canonical(in.ProjectID) != projectscope.Canonical(active) {
		return i18n.Tf("the record is of project %s, the active one is %s: check it there", "запись из проекта %s, активный — %s: проверьте в нём", quoteCloud(in.ProjectID), active), false, "", "", nil
	}
	rule := everySendIsAChange[in.Tool]
	if checkList := rule.checkList; checkList != nil {
		if active != "" {
			ctx = withCallProject(ctx, active)
		}
		found, settled, listedID = checkList(ctx, r, in)
		return found, settled, listedID, "", nil
	}
	if observe := rule.observe; observe != nil {
		// When the observed resource key is scoped to a project rather than a
		// globally unique parent ID, a historical receipt without project_id
		// cannot be attributed to the active project from the list alone.
		if rule.projectScopedObserve && projectscope.Canonical(in.ProjectID) == "" {
			readLabel := rule.read
			if callerOf(ctx) != nil {
				readLabel = cliCommand(rule.read)
			}
			return i18n.Tf("the record does not specify a project: check %s in the original project before closing it",
				"в записи не указан проект: проверьте %s в исходном проекте перед закрытием", quoteCloud(readLabel)), false, "", "", nil
		}
		if active != "" {
			ctx = withCallProject(ctx, active)
		}
		row, _ = observe(ctx, r, in)
		id := stringArg(row, "id")
		if id == "" || in.AcceptedID != "" && id != in.AcceptedID || recordedVMID != "" && id != recordedVMID {
			return "", false, "", "", nil
		}
		list := decls[in.Tool].Created.list
		if callerOf(ctx) != nil {
			list = cliCommand(list)
		}
		st := firstNonEmptyStr(stringArg(row, "status"), stringArg(row, "state"))
		if isDryRun(ctx) {
			return i18n.Tf("%s lists the resource with ID %s (dry-run: record remains open).",
				"%s показывает ресурс с ID %s (dry-run: запись оставлена открытой).", list, quoteCloud(id)), true, id, st, row
		}
		return i18n.Tf("%s lists the resource with ID %s.", "%s показывает ресурс с ID %s.", list, quoteCloud(id)), true, id, st, row
	}
	found, settled, listedID, listedStatus = r.checkListedResourceFallback(ctx, in, recordedVMID)
	return found, settled, listedID, listedStatus, nil
}

func (r *Registry) checkListedResourceFallback(ctx context.Context, in intent.Intent, recordedVMID string) (found string, settled bool, listedID, listedStatus string) {
	c, isCreate := createdOf(in.Tool)
	if isCreate && c.list == "" && listsCreatedVM(in.Tool) {
		c.list = r.listToolOf(in.Tool)
		c.field = "vms"
	}
	parentArg, targetID, isDelete := strings.Cut(in.Target, "=")
	// A continuation of provision targets the VM itself. Other targets
	// of creates can be inputs (an image, subnet or parent cluster).
	if c.id == continuedVMArg && parentArg == continuedVMArg && targetID != "" {
		recordedVMID = targetID
	}
	if !isCreate {
		for _, cc := range allCreated() {
			if cc.delete == in.Tool && cc.list != "" {
				c = cc
				break
			}
		}
	}
	t, ok := r.Lookup(c.list)
	h := t.Handler
	// The list of a part of a parent needs the parent (listArgs): a
	// create inside it names the parent as its target.
	inParent := isCreate && len(c.listArgs) == 1 && c.listArgs[0] == parentArg && targetID != ""
	if c.list == "" || c.field == "" || (len(c.listArgs) > 0 && !inParent) || !ok || h == nil || (isCreate && in.Name == "" && recordedVMID == "") || (!isCreate && !isDelete) {
		return "", false, "", ""
	}
	listArgs := map[string]any{}
	if inParent {
		listArgs[parentArg] = targetID
	}
	if props, _ := t.InputSchema["properties"].(map[string]any); props["project_id"] != nil && in.ProjectID != "" {
		listArgs["project_id"] = in.ProjectID
	}
	for k, v := range listedCheckArgs(in.Tool) {
		listArgs[k] = v
	}
	text, isErr := h(ctx, listArgs)
	var m map[string]any
	if isErr || json.Unmarshal([]byte(text), &m) != nil {
		return "", false, "", ""
	}
	items, _ := m[c.field].([]any)
	// Count matching rows even for lists that omit IDs, such as PostgreSQL users.
	matches := 0
	listed := ""
	listedName := in.Name
	matchedStatus := ""
	var ids []string
	wantedID := recordedVMID
	if !isCreate {
		wantedID = targetID
	}
	for _, it := range items {
		o, _ := it.(map[string]any)
		if !listedRowMatchesTool(in.Tool, o) {
			continue
		}
		id, _ := o["id"].(string)
		name, _ := o["name"].(string)
		st := firstNonEmptyStr(stringArg(o, "status"), stringArg(o, "state"))
		if isCreate && statusGone(st) {
			continue
		}
		if !isCreate || wantedID != "" {
			if projectscope.Canonical(id) == projectscope.Canonical(wantedID) {
				matches, listed, listedName, matchedStatus = 1, id, name, st
				break
			}
		} else if name == in.Name {
			matches++
			listed = id
			matchedStatus = st
			if id != "" {
				ids = append(ids, quoteCloud(id))
			}
		}
	}
	idPart := func(id string) string {
		if id == "" {
			return ""
		}
		return i18n.Tf(" (id %s)", " (id %s)", quoteCloud(id))
	}
	listLabel := c.list
	toolLabel := in.Tool
	if callerOf(ctx) != nil {
		listLabel = cliCommand(c.list)
		toolLabel = cliCommand(in.Tool)
	}
	switch {
	case matches > 1:
		detail := i18n.Tf("the name %s is ambiguous (%d matches). The record remains open.",
			"имя %s неоднозначно (совпадений: %d). Запись остаётся открытой.", quoteCloud(in.Name), matches)
		if len(ids) != 0 {
			detail += i18n.T(" Matching IDs: ", " ID совпадений: ") + strings.Join(ids, ", ")
		}
		return detail, false, "", ""
	case isCreate && matches == 1 && (listed != "" || c.arg != "") && (wantedID == "" || listed == wantedID):
		return i18n.Tf("%s lists %s%s: the create took effect%s", "%s показывает %s%s: создание прошло%s", listLabel, quoteCloud(listedName), idPart(listed), settledRecordSuffix(ctx)), true, listed, matchedStatus
	case recordedVMID != "":
		return i18n.Tf("no VM in the list has the recorded ID %s. The record remains open.",
			"в списке нет ВМ с сохранённым ID %s. Запись остаётся открытой.", quoteCloud(recordedVMID)), false, "", ""
	case isCreate:
		return i18n.Tf("%s has no %s yet: the cloud did not make it, or still makes it — run doctor again, or the same %s", "в %s пока нет %s: облако его не создало или ещё создаёт — повторите doctor или тот же %s", listLabel, quoteCloud(in.Name), quoteCloud(toolLabel)), false, "", ""
	case matches == 0:
		return i18n.Tf("%s no longer lists %s: the delete took effect%s", "%s больше не показывает %s: удаление прошло%s", listLabel, quoteCloud(targetID), settledRecordSuffix(ctx)), true, "", ""
	}
	return i18n.Tf("%s still lists %s: the delete did not take effect (yet) — run doctor again, or the same %s", "%s ещё показывает %s: удаление не прошло (или идёт) — повторите doctor или тот же %s", listLabel, quoteCloud(targetID), quoteCloud(toolLabel)), false, "", ""
}

// checkBackupCreateList settles a cut backup_create intent only when
// backup_list shows a unique backup with the recorded name, matching source
// resource (vm_id or disk_id, both resource_id and resource_type) and state
// "created" (#2517).
func checkBackupCreateList(ctx context.Context, r *Registry, in intent.Intent) (found string, settled bool, listedID string) {
	if in.Name == "" {
		return "", false, ""
	}
	targetArg, targetID, _ := strings.Cut(in.Target, "=")
	t, ok := r.Lookup("backup_list")
	if !ok || t.Handler == nil {
		return "", false, ""
	}
	listArgs := map[string]any{}
	if props, _ := t.InputSchema["properties"].(map[string]any); props["project_id"] != nil && in.ProjectID != "" {
		listArgs["project_id"] = in.ProjectID
	}
	text, isErr := t.Handler(provision.WithCompleteList(ctx), listArgs)
	var m map[string]any
	if isErr || json.Unmarshal([]byte(text), &m) != nil {
		return "", false, ""
	}
	items, _ := m["backups"].([]any)
	wantType := backupSourceTypeForArg(targetArg)
	if wantType == "" || projectscope.Canonical(targetID) == "" {
		return "", false, ""
	}
	rows := make([]map[string]any, 0, len(items))
	for _, it := range items {
		if o, ok := it.(map[string]any); ok {
			rows = append(rows, o)
		}
	}
	match := matchBackupCreateRows(rows, in.Name, wantType, targetID)
	switch {
	case match.total() > 1:
		detail := i18n.Tf("the name %s is ambiguous (%d matches). The record remains open.",
			"имя %s неоднозначно (совпадений: %d). Запись остаётся открытой.", quoteCloud(in.Name), match.total())
		if len(match.ids) != 0 {
			detail += i18n.T(" Matching IDs: ", " ID совпадений: ") + strings.Join(match.ids, ", ")
		}
		return detail, false, ""
	case len(match.exact) == 0 && len(match.unknown) > 0:
		return i18n.Tf("backup_list lists %s without complete source details (resource_id/resource_type). The record remains open.",
			"backup_list показывает %s без полных данных источника (resource_id/resource_type). Запись остаётся открытой.", quoteCloud(in.Name)), false, ""
	case len(match.exact) == 1:
		row := match.exact[0]
		listed, ok := usableBackupID(stringArg(row, "id"))
		listedState := firstNonEmptyStr(stringArg(row, "status"), stringArg(row, "state"))
		if !ok {
			return i18n.Tf("backup_list lists %s without a usable backup ID. The record remains open.",
				"backup_list показывает %s без пригодного ID резервной копии. Запись остаётся открытой.", quoteCloud(in.Name)), false, ""
		}
		idPart := i18n.Tf(" (id %s)", " (id %s)", quoteCloud(listed))
		if strings.ToLower(strings.TrimSpace(listedState)) == "created" {
			return i18n.Tf("backup_list lists %s%s: the create took effect%s",
				"backup_list показывает %s%s: создание прошло%s", quoteCloud(in.Name), idPart, settledRecordSuffix(ctx)), true, listed
		}
		st := strings.TrimSpace(listedState)
		switch strings.ToLower(st) {
		case "creating", "updating":
			return i18n.Tf("backup_list lists %s%s in state %s: the backup is still being made — run doctor again, or backup_get",
				"backup_list показывает %s%s в состоянии %s: копия ещё делается — повторите doctor или backup_get",
				quoteCloud(in.Name), idPart, quoteCloud(st)), false, ""
		}
		if st == "" {
			st = "unknown"
		}
		return i18n.Tf("backup_list lists %s%s in state %s: the backup is not created — check backup_get",
			"backup_list показывает %s%s в состоянии %s: копия не создана — проверьте backup_get",
			quoteCloud(in.Name), idPart, quoteCloud(st)), false, ""
	}
	return i18n.Tf("backup_list has no %s yet: the cloud did not make it, or still makes it — run doctor again, or the same %s",
		"в backup_list пока нет %s: облако его не создало или ещё создаёт — повторите doctor или тот же %s", quoteCloud(in.Name), quoteCloud(in.Tool)), false, ""
}

func backupSourceTypeForArg(targetArg string) string {
	switch targetArg {
	case "disk_id":
		return "disk"
	case "vm_id":
		return "virtual_machine"
	default:
		return ""
	}
}

// listToolOf is the read that names what tool may have made: <service>_list
// of a <service>_create, vm_list of the VM tools, else the tool itself
// (its preview names the resource).
func (r *Registry) listToolOf(tool string) string {
	switch tool {
	case "provision", "deploy", "deploy_apply", "destroy":
		return "vm_list"
	case "stack_apply", "stack_destroy":
		return "stack_status"
	}
	if c, ok := createdOf(tool); ok && c.list != "" {
		return c.list
	}
	for _, suffix := range []string{"_create", "_delete"} {
		if base, ok := strings.CutSuffix(tool, suffix); ok {
			if _, found := r.Lookup(base + "_list"); found {
				return base + "_list"
			}
		}
	}
	if d, ok := deleteOf(tool); ok {
		for _, a := range decls[tool].IDArgs {
			if a.name == d.arg && a.kind != nil && a.kind.listTool != "" {
				return a.kind.listTool
			}
		}
	}
	return tool
}

// PendingNotice tracks the initial delivery on a single stream or session.
type PendingNotice struct {
	mu    sync.Mutex
	done  bool
	shown map[pendingRecordID]bool
}

type pendingNoticeKey struct{}

// WithPendingNotice associates a transport's notice with its tool calls.
func WithPendingNotice(ctx context.Context, n *PendingNotice) context.Context {
	return context.WithValue(ctx, pendingNoticeKey{}, n)
}

// withNotes is answer with notes in pending_operations; false when the
// answer is not an object.
func withNotes(answer string, notes []string) (string, bool) {
	if len(notes) == 0 {
		return answer, true
	}
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(answer), &m) != nil || m == nil {
		return answer, false
	}
	m["pending_operations"], _ = json.Marshal(notes)
	var labels []string
	_ = json.Unmarshal(m["_untrusted"], &labels)
	labels = slices.DeleteFunc(labels, func(label string) bool { return label == "pending_operations" })
	m["_untrusted"], _ = json.Marshal(append(labels, "pending_operations"))
	return toJSON(m), true
}

// notePending defers records that are still open until another call can
// present them. The lock covers both selection and delivery accounting.
func (r *Registry) notePending(ctx context.Context, answer string, own []string, call callResource) string {
	n := &r.pending
	if session, ok := ctx.Value(pendingNoticeKey{}).(*PendingNotice); r.projectBound && ok && session != nil {
		n = session
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.done {
		return answer
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(answer), &obj) != nil || obj == nil {
		return answer
	}
	root, ok := r.stateDir()
	if !ok {
		n.done = true
		if r.stateDirUndeclared() {
			message := i18n.T("the records of earlier calls were not read: evo was built without their directory (a defect of evo; report it)",
				"записи прежних вызовов не прочитаны: evo собран без их каталога (дефект evo; сообщите о нём)")
			if r.projectBound {
				obj["pending_warning"], _ = json.Marshal(message)
				return toJSON(obj)
			}
			answer, _ = withNotes(answer, []string{message})
		}
		return answer
	}
	var kept map[pendingRecordID]bool
	if c, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok {
		kept = c.kept
	}
	notes, deferred, delivered := r.selectPending(root, own, call, n.shown, kept, isReadOnlyPreview(ctx), callerOf(ctx) != nil)
	answer, _ = withNotes(answer, notes)
	n.done = !deferred
	if r.projectBound && deferred {
		if n.shown == nil {
			n.shown = make(map[pendingRecordID]bool)
		}
		for _, k := range delivered {
			n.shown[k] = true
		}
	} else {
		n.shown = nil
	}
	return answer
}

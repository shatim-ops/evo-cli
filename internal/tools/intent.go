// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/gateway"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/s3"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type madeCreateScopeKey struct{}

var madePublishLockTimeout = engine.PreviewLookupTimeout

// markAccepted runs in the sending goroutine, before any follow-up GET.
// Use the engine captured at open, even when the caller has disconnected.
func markAccepted(ctx context.Context, operation, resource string) string {
	own, _ := ctx.Value(callRecordsKey{}).(*callRecords)
	if own == nil || !own.hasOpen {
		return ""
	}
	in := own.open
	if in.ProjectID == "" {
		in.ProjectID = own.deletedProject
	}
	op, _ := validCloudUUID(operation)
	id := madeReceiptID(in.Tool, resource)
	if op == "" && id == "" {
		return ""
	}
	in.AcceptedOperation, in.AcceptedID = op, id
	in.Sent, in.VerificationPending = true, true
	if in.SentAt.IsZero() {
		in.SentAt = clock.Now()
	}
	if eng := own.openEngine; eng != nil {
		in.Key = pinnedMaker(ctx, eng)
		in.KeyFingerprint = makerFingerprint(eng)
		in.OperationMAC = networkReceipt(in).operationMAC(eng)
	}
	if err := intent.MarkAccepted(context.WithoutCancel(ctx), in); err != nil {
		fields := map[string]any{"receipt_save_error": clierrors.CodeConfigInvalid}
		if op != "" {
			fields["operation_id"] = op
		}
		return errAnswer(clierrors.Wrap(clierrors.CodeConfigInvalid,
			i18n.T("The cloud accepted the request, but evo could not save its receipt.", "Облако приняло запрос, но evo не удалось сохранить квитанцию."),
			i18n.T("Check the resource before repeating the request.", "Проверьте ресурс перед повторной отправкой запроса."), err), fields)
	}
	own.open = in
	forgetPending(ctx)
	return ""
}

// beginIntent writes the intent of a consented call before it goes to the
// cloud, at the one gate of consent (D35): a process cut between the
// consent and the cloud's answer leaves it, and the next run names it
// (release plan 1.8, (и); «Риск», conclusion 46). Every consented call
// writes one — a create, a delete, a change: each can leave the cloud in a
// state no record names. end takes the answer (and optional typed isErr flag):
// an answer with an outcome removes the intent and settles the earlier ones of
// the same tool and name; a cut call (its context done, INTERRUPTED) keeps it.
// A record of the same call another key left is not settled by this one
// (intent.Settle), and the answer names it (namedKept). An intent that
// cannot be written refuses the call before it goes out.
func (r *Registry) beginIntent(ctx context.Context, name string, args map[string]any) (end func(answer string, errFlag ...bool) string, err error) {
	d := r.declOf(name)
	if r.newEngine == nil && !d.External {
		return func(answer string, _ ...bool) string { return answer }, nil
	}
	// The directory is the registry's, declared at its build: a record
	// that cannot be placed refuses the call before it goes out.
	root, ok := r.stateDir()
	if !ok {
		return nil, errNoStateDir()
	}
	in := intent.Intent{Tool: name, Surface: "mcp", PID: os.Getpid(), StartedAt: clock.Now(), Canon: r.canonArgs(name, args), TrimSelectors: d.TrimSelectors}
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
	var eng *engine.Engine
	var noEngine error
	if !d.External || !d.Op.Keyless() {
		eng, noEngine = r.engineOfProjectCall(ctx, args)
		if d.External && noEngine != nil {
			return nil, noEngine
		}
	}
	if eng != nil {
		in.Zone, in.Key = eng.Config.Region, pinnedMaker(ctx, eng)
		in.KeyFingerprint = makerFingerprint(eng)
		in.KeyAuthDigest = intent.KeyAuthDigest(eng.Config.KeyID, eng.Config.Secret)
		if !d.External && groupOf(name) == "s3" && eng.Config.S3.AccessKey != "" {
			in.S3Endpoint = s3.CanonicalEndpoint(eng.Config.S3.Endpoint)
			in.S3Principal = s3PrincipalFingerprint(eng.Config.S3.AccessKey)
		}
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
	if d.External {
		op := d.Op
		in.External, in.Module, in.Version, in.Operation = true, op.Module, op.Version, op.Name
		in.TokenSource, in.TargetID = op.TokenSource, canonicalExternalTarget(stringArg(args, op.TargetArg))
		in.ProjectID = firstNonEmptyStr(callProject(ctx), stringArg(args, "project_id"))
		in.ExternalCanon = in.Canon
		if d.Embedded {
			// Only persist evidence required to review the operation. The
			// full input is bound to consent in memory, including branch,
			// related IDs and every other non-target argument.
			proof := map[string]any{"project_id": in.ProjectID}
			if op.TargetArg != "" {
				proof[op.TargetArg] = args[op.TargetArg]
			}
			in.ExternalCanon = marshalArgs(proof)
		}
	} else {
		if d.RepeatCard != nil {
			in.MadeFingerprint = madeFingerprint(name, in.Canon, in.Name, in.Target)
		}
		in.ProjectID = firstNonEmptyStr(callProject(ctx), projectOfCall(eng, in, args))
		if planID := stringArg(args, "plan_id"); planID != "" {
			if plan, lErr := deployplan.Load(root, planID); lErr == nil && plan != nil {
				if callProject(ctx) == "" && plan.ProjectID != "" {
					in.ProjectID = plan.ProjectID
				}
				if in.Name == "" && plan.VM.Name != "" {
					in.Name = plan.VM.Name
				}
			}
		}
		if in.Name == "" && r.isNamelessCreateByID(name) && r.listsCreatedVM(name) && eng != nil {
			in.Name = eng.DeployTargetVMName(boolArg(args, "force", false))
		}
		if z, _ := args["zone"].(string); z != "" {
			in.Zone = z
		}
		if scopeFn := d.IntentScope; scopeFn != nil {
			in.Visibility, in.LinkedVPCID = scopeFn(args)
		}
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
		own.open, own.hasOpen, own.openEngine = rec, true, eng
	}
	forgetPending(ctx)
	madeScope, _ := ctx.Value(madeCreateScopeKey{}).(string)
	return func(answer string, errFlag ...bool) string {
		isErr := len(errFlag) > 0 && errFlag[0]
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
			rec.ProjectID = firstNonEmptyStr(rec.ProjectID, own.open.ProjectID)
			rec.Visibility = firstNonEmptyStr(rec.Visibility, own.open.Visibility)
			rec.LinkedVPCID = firstNonEmptyStr(rec.LinkedVPCID, own.open.LinkedVPCID)
			rec.AcceptedID = firstNonEmptyStr(rec.AcceptedID, own.open.AcceptedID)
			rec.AcceptedOperation = firstNonEmptyStr(own.open.AcceptedOperation, rec.AcceptedOperation)
			if len(own.open.OperationMAC) > 0 {
				rec.OperationMAC = own.open.OperationMAC
			}
			rec.KeyFingerprint = firstNonEmptyStr(own.open.KeyFingerprint, rec.KeyFingerprint)
			rec.VerificationPending = rec.VerificationPending || own.open.VerificationPending
			rec.Sent = rec.Sent || own.open.Sent
			rec.SentAt = own.open.SentAt
			mergeRetainedFIPIntoIntent(&rec, engine.PriorRetainedFIP{
				Retained: own.open.FloatingIPRetained,
				IDs:      own.open.RetainedFloatingIPIDs,
				Unknown:  own.open.RetainedFloatingIPUnknown,
			})
		}
		if eng != nil {
			if pm := pinnedMaker(ctx, eng); pm != nil && pm.ServiceAccountID != "" {
				rec.Key = pm
			}
		}
		if rec.Parties == nil {
			rec.Parties = r.partiesOf(ctx, name, args)
		}
		out := r.historyOutcome(name, args, answer, isErr)
		if d.External {
			// Never infer settlement from a name, another send, or a paired delete.
			switch {
			case !rec.Sent && !callSent(ctx):
				intent.Discard(rec)
			case out.Result == history.Unknown:
				intent.End(rec, out)
			default:
				intent.Close(rec, out)
			}
			return answer
		}
		if (rec.Sent || callSent(ctx)) && strings.Contains(answer, `"receipt_save_error"`) {
			var fields map[string]json.RawMessage
			if json.Unmarshal([]byte(answer), &fields) == nil && fields["receipt_save_error"] != nil {
				intent.LeaveSent(rec)
				return answer
			}
		}
		if c, isCreate := createdOf(name); isCreate && !networkCreate(name) && rec.AcceptedID == "" && c.id != "" && out.ResourceID != "" {
			rec.AcceptedID = out.ResourceID
		}
		if groupOf(name) == "s3" {
			if ver := answerS3VersionID(answer); ver != "" {
				rec.S3VersionID = ver
			}
		}
		if networkCreate(name) {
			rec.AcceptedID = firstNonEmptyStr(rec.AcceptedID, madeReceiptID(name, out.ResourceID))
			if opID, ok := validCloudUUID(out.OperationID); ok {
				rec.AcceptedOperation = firstNonEmptyStr(rec.AcceptedOperation, opID)
			}
			if len(rec.OperationMAC) == 0 {
				rec.OperationMAC = networkReceipt(rec).operationMAC(eng)
			}
		}
		if rec.VerificationPending {
			// A successful publication below hands recovery to the durable
			// create receipt. Other intermediate answers keep the original intent.
			_, _, _, publishing := madeGoesOn(name, answer)
			status := answerStatus(answer)
			var result map[string]json.RawMessage
			if isErr {
				_ = json.Unmarshal([]byte(answer), &result)
			}
			refused := string(result[apiRefusedField]) == "true"
			if !refused && (status == "updating" || !publishing && status != "deleted" && status != "created" && status != "already_deleted") {
				intent.End(rec, out)
				return answer
			}
		}
		if r.declOf(name).IntentZoneFromRegion && out.ResourceID != "" {
			var parsed struct {
				Region string `json:"region"`
			}
			if json.Unmarshal([]byte(answer), &parsed) == nil && parsed.Region != "" {
				rec.Zone = parsed.Region
			}
		}
		if _, isDelete := deleteOf(name); isDelete {
			writes, counted := httpretry.Writes(ctx)
			noMutation := counted && writes == 0 && !rec.Sent && !callSent(ctx)
			if isErr && (answerStateReadError(answer) || answerBoundCleanupPending(answer)) {
				if noMutation && r.hasOpenDeleteReceipt(ctx, dir, rec, eng) {
					intent.Discard(rec)
					return answer
				}
				intent.Close(rec, out)
				return answer
			}
			if noMutation && answerDeleteStillInProgress(name, answer, isErr, out) &&
				r.hasCoveringOpenDeleteReceipt(ctx, dir, rec, eng, answerRetainedFloatingIP(answer)) {
				intent.Discard(rec)
				return answer
			}
		}
		if r.declOf(name).DurableTeardown {
			writes, counted := httpretry.Writes(ctx)
			noMutation := counted && writes == 0 && !rec.Sent && !callSent(ctx)
			// A confirmed call can observe the terminal job before doing
			// any work. The handler already settled prior receipts for it.
			if noMutation && !isErr && out.Result == history.Deleted && answerStatus(answer) == "already_destroyed" {
				intent.Discard(rec)
				return answer
			}
			if noMutation && isErr {
				if r.hasOpenDeleteReceipt(ctx, dir, rec, eng) {
					intent.Discard(rec)
					return answer
				}
				out.Result = history.Error
				if out.Reason == "" {
					out.Reason = clierrors.ReasonGeneral
				}
				intent.Close(rec, out)
				return answer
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
		if callerErr(ctx) != nil || answerOutcomeUnknown(answer) || (rec.AcceptedID != "" && answerAcceptedPollTimeout(answer)) {
			// No write went out — every client of evo counts its writes,
			// and so do kubectl, helm and ssh (httpretry.NoteWrite): the
			// call changed nothing, whatever cut it. A record already marked sent (for example once a VM
			// create was accepted) must stay open.
			if n, counted := httpretry.Writes(ctx); counted && n == 0 && !rec.Sent {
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
			if ret := answerRetainedFloatingIP(answer); ret.Retained {
				mergeRetainedFIPIntoIntent(&rec, ret)
			}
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
		retireApproved := func() {
			if own, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && own != nil && len(own.retireOnSend) > 0 {
				for _, old := range own.retireOnSend {
					intent.Close(old, history.Outcome{Result: history.Unknown})
				}
				own.retireOnSend = nil
			}
		}
		if next, goesOn := sameToolNext(name, answer); goesOn && !isErr && answerReason(answer) == "" {
			// Named as a call of the step would be (the same rule of the
			// project of a call addressed by id).
			rec.Name, rec.Target = r.intentResource(name, next)
			if _, _, byID := intentTarget(rec); byID && callProject(ctx) == "" && stringArg(next, "project_id") == "" {
				rec.ProjectID = ""
			}
			if ret := answerRetainedFloatingIP(answer); ret.Retained {
				mergeRetainedFIPIntoIntent(&rec, ret)
			}
			intent.Hold(rec, out)
			rec.Held = true
			retireApproved()
			// Only a terminal result may settle an earlier create; an
			// intermediate in-progress step keeps earlier cut creates open.
			if _, isCreate := createdOf(name); !isCreate {
				if sameProject, ok := r.settleProjectPredicate(rec); ok {
					intent.Settle(dir, rec, settledOf(out), sameProject)
				}
			}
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
			published := lockErr == nil && r.rememberMade(ctx, rec, args, answer, eng)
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
		deletedProject, _, _ := deletedTargetOf(ctx)
		callProj := firstNonEmptyStr(callProject(ctx), rec.ProjectID)
		if callProj == "" && eng != nil {
			callProj = eng.Config.ProjectID
		}
		callProj = projectscope.Canonical(callProj)
		deletedProject = projectscope.Canonical(deletedProject)
		if callProj == "" || deletedProject == "" || callProj == deletedProject {
			doneForMade := rec
			if deletedProject != "" {
				doneForMade.ProjectID = deletedProject
			}
			forgetDeletedMadeFor(root, doneForMade, args, answer, r.sameRecordProject(firstNonEmptyStr(deletedProject, callProj)), eng)
		}
		if _, isDelete := deleteOf(name); isDelete && !isErr && answerFloatingIPRetained(answer) {
			ret := answerRetainedFloatingIP(answer)
			releasedIDs := answerReleasedFloatingIPIDs(answer)
			rec.FloatingIPRetained = true
			rec.RetainedFloatingIPIDs = slices.Clone(ret.IDs)
			rec.RetainedFloatingIPUnknown = ret.Unknown || len(ret.IDs) == 0
			if rec.Target == "" {
				if vmID := answerDeletedVM(answer); vmID != "" {
					rec.Target = "vm_id=" + vmID
				}
			}
			// On a repeated destroy of an already-deleted VM (or incomplete cleanup
			// retry), preserve an existing open retained-FIP receipt untouched
			// (same file, Intent ID, SHA-256, StartedAt) instead of duplicating
			// receipts whenever the existing receipt already covers all retained FIPs.
			// If an open Held destroy receipt exists for the same target without yet
			// recording the newly observed retained FIPs, merge them onto that Held
			// receipt so CLI retries do not leave a duplicate non-Held receipt.
			covered := r.hasCoveringRetainedDestroy(dir, rec, ret)
			if !covered && (out.Result == history.AlreadyDeleted || out.Result == history.Unknown) {
				if r.carryRetainedIntoHeld(dir, rec, ret) {
					forgetPending(ctx)
					covered = r.hasCoveringRetainedDestroy(dir, rec, ret)
				}
			}
			if covered {
				if out.Result == history.Unknown && len(releasedIDs) == 0 && !rec.Sent && !callSent(ctx) {
					intent.Discard(rec)
					return answer
				}
				if out.Result == history.AlreadyDeleted || out.Result == history.Unknown {
					intent.Close(rec, out)
					return answer
				}
			}
			rec.Sent = rec.Sent || callSent(ctx)
			intent.Keep(rec, out)
			r.settleRetainedDestroy(ctx, dir, rec, releasedIDs, answerUnknownRetainedFIPCleared(answer), settledOf(out))
			return answer
		}
		if r.declOf(name).DurableTeardown && !isErr && answerReason(answer) == "" && (answerStatus(answer) == "destroyed" || answerStatus(answer) == "already_destroyed") {
			_ = intent.CloseWithDurableJournal(rec, out)
		} else {
			intent.Close(rec, out)
		}
		if !isErr && answerReason(answer) == "" {
			retireApproved()
		}
		if networkCreate(name) {
			return answer // Earlier sends are closed only by observed evidence or a redeemed decision.
		}
		if r.declOf(name).RetryReview != nil && (isErr || out.Reason != "" || out.Result == history.Error) {
			return answer // A failed or refused retry never resolves an earlier unknown send.
		}
		if !r.answerSettlesEarlier(name, answer, out) {
			return answer
		}
		settledOut := settledOf(out)
		if answerRulesOnlyDestroy(answer) && !out.CleanupPending {
			if vmID := answerDeletedVM(answer); vmID != "" {
				// Completing a rules-only retry settles an earlier interrupted
				// destroy intent for that VM as deleted, while this call's own
				// journal line (written above) stays changed and never settles
				// open create receipts.
				settledOut = history.Outcome{Kind: out.Kind, Result: history.Deleted, ResourceID: vmID}
			}
		}
		settled := r.settleCall(ctx, dir, rec, settledOut)
		if _, isDelete := deleteOf(name); isDelete && !isErr && !out.CleanupPending && (out.Result == history.Deleted || out.Result == history.AlreadyDeleted) {
			r.settleRetainedDestroy(ctx, dir, rec, answerReleasedFloatingIPIDs(answer), answerUnknownRetainedFIPCleared(answer), settledOut)
		}
		if !answerRulesOnlyDestroy(answer) {
			r.settleCreatedByDelete(ctx, dir, rec, args, out, eng)
		}
		return r.enrichSettledDelete(name, answer, settled, eng)
	}, nil
}

func (r *Registry) isNamelessCreateByID(tool string) bool {
	d := r.declOf(tool)
	return d.Nameless != "" && d.Created.id != "" && d.Created.arg == "" && resourceParent(tool) == ""
}

func (r *Registry) settleCall(ctx context.Context, dir string, done intent.Intent, out history.Outcome) []intent.Intent {
	sameProject, ok := r.settleProjectPredicate(done)
	if !ok {
		return nil
	}
	requireByID := r.isNamelessCreateByID(done.Tool)
	byID := requireByID || (done.Name == "" && done.Target == "")
	if byID {
		if done.AcceptedID == "" || out.CleanupPending || out.Reason != "" ||
			(out.Result != history.Found && out.Result != history.Changed && out.Result != history.Created) {
			return nil
		}
		records, readErr := intent.ReadRecords(dir, sameProject)
		if readErr != nil {
			return nil
		}
		var legacy []intent.Intent
		for _, cand := range records {
			if cand.Counts && !cand.Sent && !cand.Ended && !cand.Held && !cand.InFlight() {
				continue
			}
			if cand.ID == done.ID || cand.Tool != done.Tool || cand.AcceptedID != "" {
				continue
			}
			if sameProject == nil && cand.ProjectID != done.ProjectID {
				continue
			}
			if cand.StartedAt.After(done.StartedAt) || cand.Held || cand.InFlight() {
				continue
			}
			if !cand.SameCall(done.Canon) || !cand.SameMaker(done.Key, done.KeyFingerprint) {
				continue
			}
			legacy = append(legacy, cand)
		}
		var journalIDs map[string]string
		if len(legacy) > 0 {
			journalIDs = r.recordedCreateIDs(ctx, dir, legacy)
		}
		settled, _ := intent.SettleRecordsWithIDs(dir, done, out, sameProject, requireByID, func(in intent.Intent) string {
			return journalIDs[in.ID]
		})
		return settled
	}
	settled, _ := intent.SettleRecords(dir, done, out, sameProject)
	return settled
}

func answerDeleteStillInProgress(tool, answer string, isErr bool, out history.Outcome) bool {
	status := answerStatus(answer)
	if !isErr && answerReason(answer) == "" && status == "deleting" {
		_, goesOn := sameToolNext(tool, answer)
		return goesOn
	}
	return isErr && status == "partial" && out.CleanupPending
}

// hasOpenDeleteReceipt reports whether dir already holds an earlier open
// unfinished delete receipt for the same tool, resource, project, and maker.
func (r *Registry) hasOpenDeleteReceipt(ctx context.Context, dir string, current intent.Intent, eng *engine.Engine) bool {
	return r.hasCoveringOpenDeleteReceipt(ctx, dir, current, eng, engine.PriorRetainedFIP{})
}

// hasCoveringOpenDeleteReceipt reports whether dir already holds an earlier
// open delete receipt for the same tool, resource, project, and maker that
// also covers every retained floating IP detail in ret (when ret.Retained).
func (r *Registry) hasCoveringOpenDeleteReceipt(ctx context.Context, dir string, current intent.Intent, eng *engine.Engine, ret engine.PriorRetainedFIP) bool {
	if current.Target == "" && current.Name == "" {
		return false
	}
	sameProject := r.sameRecordProject(current.ProjectID)
	records, err := intent.ReadRecords(dir, sameProject)
	if err != nil {
		return false
	}
	matchCtx := ctx
	if current.ProjectID != "" && callProject(ctx) == "" {
		matchCtx = withCallProject(ctx, current.ProjectID)
	}
	wantUnknown := ret.Unknown || len(ret.IDs) == 0
	for _, in := range records {
		if in.ID == current.ID || in.Tool != current.Tool {
			continue
		}
		if in.InFlight() || in.StartedAt.After(current.StartedAt) {
			continue
		}
		if in.Counts && !in.Sent && !in.Ended && !in.Held && !in.InFlight() {
			continue
		}
		sameTarget := false
		switch {
		case current.Target != "" && in.Target != "":
			sameTarget = sameCanonicalIntentTarget(in.Target, current.Target)
		case current.Target == "" && in.Target == "" && current.Name != "":
			sameTarget = in.Name == current.Name
		}
		if !sameTarget {
			continue
		}
		if sameProject == nil && projectscope.Canonical(in.ProjectID) != projectscope.Canonical(current.ProjectID) {
			continue
		}
		if !r.matchesRecord(matchCtx, in, eng) {
			continue
		}
		if in.Key != nil && (in.Key.Other(current.Key) || in.DifferentMaker(current.Key, current.KeyFingerprint) || !in.SameMaker(current.Key, current.KeyFingerprint)) {
			continue
		}
		if ret.Retained {
			if !in.FloatingIPRetained || (wantUnknown && !in.RetainedFloatingIPUnknown) {
				continue
			}
			coversAll := true
			for _, id := range ret.IDs {
				id = strings.TrimSpace(id)
				if id == "" {
					continue
				}
				if !slices.ContainsFunc(in.RetainedFloatingIPIDs, func(existing string) bool {
					return sameResourceID(existing, id)
				}) {
					coversAll = false
					break
				}
			}
			if !coversAll {
				continue
			}
		}
		return true
	}
	return false
}

// hasOpenDeleteForTarget reports whether the state directory already holds an
// earlier open delete receipt (excluding the current call's own in-flight
// intent) for the given VM in this project and maker scope.
func (r *Registry) hasOpenDeleteForTarget(ctx context.Context, projectID, vmID, vmName string, eng *engine.Engine) bool {
	root, ok := r.stateDir()
	if !ok {
		return false
	}
	var admit func(string) bool
	if r.projectBound {
		admit = r.admitRecordProject
	}
	records, err := intent.ReadRecords(intent.Dir(root), admit)
	if err != nil {
		return false
	}
	own, _ := ctx.Value(callRecordsKey{}).(*callRecords)
	matchCtx := ctx
	if projectID != "" && callProject(ctx) == "" {
		matchCtx = withCallProject(ctx, projectID)
	}
	wantTarget := ""
	if vmID != "" {
		wantTarget = "vm_id=" + vmID
	}
	for _, in := range records {
		if _, isDelete := deleteOf(in.Tool); !isDelete {
			continue
		}
		if own != nil && slices.Contains(own.ids, in.ID) {
			continue
		}
		if in.InFlight() {
			continue
		}
		if in.Counts && !in.Sent && !in.Ended && !in.Held && !in.InFlight() {
			continue
		}
		if !((wantTarget != "" && sameCanonicalIntentTarget(in.Target, wantTarget)) || (in.Target == "" && vmName != "" && in.Name == vmName)) {
			continue
		}
		if !r.matchesRecord(matchCtx, in, eng) {
			continue
		}
		return true
	}
	return false
}

// hasCoveringRetainedDestroy reports whether dir already holds an open
// retained-FIP destroy receipt for the same tool, target, project, and maker
// that covers every retained floating IP ID and uncertainty flag in ret.
func (r *Registry) hasCoveringRetainedDestroy(dir string, current intent.Intent, ret engine.PriorRetainedFIP) bool {
	if current.Target == "" || !ret.Retained {
		return false
	}
	sameProject := r.sameRecordProject(current.ProjectID)
	records, err := intent.ReadRecords(dir, sameProject)
	if err != nil {
		return false
	}
	wantUnknown := ret.Unknown || len(ret.IDs) == 0
	for _, in := range records {
		if in.ID == current.ID || in.Tool != current.Tool || !sameCanonicalIntentTarget(in.Target, current.Target) || !in.FloatingIPRetained {
			continue
		}
		if in.InFlight() || in.StartedAt.After(current.StartedAt) {
			continue
		}
		if sameProject == nil && projectscope.Canonical(in.ProjectID) != projectscope.Canonical(current.ProjectID) {
			continue
		}
		if in.Key.Other(current.Key) || in.DifferentMaker(current.Key, current.KeyFingerprint) || !in.SameMaker(current.Key, current.KeyFingerprint) {
			continue
		}
		if wantUnknown && !in.RetainedFloatingIPUnknown {
			continue
		}
		coversAll := true
		for _, id := range ret.IDs {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if !slices.ContainsFunc(in.RetainedFloatingIPIDs, func(existing string) bool {
				return sameResourceID(existing, id)
			}) {
				coversAll = false
				break
			}
		}
		if coversAll {
			return true
		}
	}
	return false
}

// carryRetainedIntoHeld merges newly discovered retained floating-IP info into
// an existing open Held destroy receipt for the same tool, target, project, and
// maker. Returns true when at least one Held receipt was updated durably.
func (r *Registry) carryRetainedIntoHeld(dir string, current intent.Intent, ret engine.PriorRetainedFIP) bool {
	if current.Target == "" || !ret.Retained {
		return false
	}
	sameProject := r.sameRecordProject(current.ProjectID)
	records, err := intent.ReadRecords(dir, sameProject)
	if err != nil {
		return false
	}
	updatedAny := false
	for _, in := range records {
		if !in.Held || in.ID == current.ID || in.Tool != current.Tool || !sameCanonicalIntentTarget(in.Target, current.Target) {
			continue
		}
		if in.InFlight() || in.StartedAt.After(current.StartedAt) {
			continue
		}
		if sameProject == nil && projectscope.Canonical(in.ProjectID) != projectscope.Canonical(current.ProjectID) {
			continue
		}
		if in.Key.Other(current.Key) || in.DifferentMaker(current.Key, current.KeyFingerprint) || !in.SameMaker(current.Key, current.KeyFingerprint) {
			continue
		}
		merged := in
		if !mergeRetainedFIPIntoIntent(&merged, ret) {
			continue
		}
		if intent.MarkFloatingIPRetainedInfo(in, merged.RetainedFloatingIPIDs, merged.RetainedFloatingIPUnknown) == nil {
			updatedAny = true
		}
	}
	return updatedAny
}

func sameRetainedFloatingIP(in intent.Intent, remaining engine.PriorRetainedFIP) bool {
	wantUnknown := remaining.Unknown || len(remaining.IDs) == 0
	if !in.FloatingIPRetained ||
		in.RetainedFloatingIPUnknown != wantUnknown ||
		len(in.RetainedFloatingIPIDs) != len(remaining.IDs) {
		return false
	}
	for _, id := range remaining.IDs {
		id = strings.TrimSpace(id)
		if !slices.ContainsFunc(in.RetainedFloatingIPIDs, func(existing string) bool {
			return sameResourceID(existing, id)
		}) {
			return false
		}
	}
	return true
}

func boundHeldDeletedOutcome(in intent.Intent, out history.Outcome) history.Outcome {
	terminalOut := out
	terminalOut.Result = history.Deleted
	terminalOut.Reason = ""
	terminalOut.CleanupPending = true
	if terminalOut.ResourceID == "" {
		if _, id, ok := strings.Cut(in.Target, "="); ok && id != "" {
			terminalOut.ResourceID = id
		}
	}
	return terminalOut
}

// recordBoundHeldDeletedOutcome records the terminal deletion outcome for a
// project-bound Held retained-FIP delete receipt once the allowed project's
// full list confirms the resource is gone. When the receipt's retained FIP set
// is unchanged it preserves the receipt file untouched on disk and appends a
// single journal line only if the intent is still live in history.
func (r *Registry) recordBoundHeldDeletedOutcome(dir string, in intent.Intent, remaining engine.PriorRetainedFIP, out history.Outcome) error {
	if !sameRetainedFloatingIP(in, remaining) {
		return intent.KeepFloatingIPRetained(in, remaining.IDs, remaining.Unknown, out)
	}
	r.recordBoundHeldDeletedJournal(dir, in, out)
	return nil
}

// recordBoundHeldDeletedJournal appends a single terminal deleted journal line
// for a project-bound Held delete receipt only while it is still live in
// history, leaving the receipt file untouched on disk.
func (r *Registry) recordBoundHeldDeletedJournal(dir string, in intent.Intent, out history.Outcome) {
	project := projectscope.Canonical(in.ProjectID)
	j, err := history.ReadSelected(history.DirOf(dir), r.historyCheck, func(p string) bool {
		return projectscope.Canonical(p) == project
	})
	if err == nil {
		isLive := false
		for _, l := range history.LiveByProject(j.Lines) {
			if l.IntentID == in.ID && projectscope.Canonical(l.ProjectID) == project {
				isLive = true
				break
			}
		}
		if !isLive {
			return
		}
	}
	intent.RecordOutcome(in, out)
}

// settleRetainedDestroy retires earlier Ended destroy intents for the same VM
// target once a terminal delete outcome confirms their retained floating IP
// evidence is completely carried forward by current or explicitly confirmed
// released. It never drops retained floating IP warnings, never touches Held
// records, and never writes an unknown journal line onto an earlier receipt.
func (r *Registry) settleRetainedDestroy(ctx context.Context, dir string, current intent.Intent, releasedIDs []string, unknownCleared bool, out history.Outcome) {
	if current.Target == "" || (out.Result != history.Deleted && out.Result != history.AlreadyDeleted) {
		return
	}
	sameProject := r.sameRecordProject(current.ProjectID)
	records, err := intent.ReadRecords(dir, sameProject)
	if err != nil {
		return
	}
	coveredID := func(id string) bool {
		id = strings.TrimSpace(id)
		if id == "" {
			return false
		}
		if current.FloatingIPRetained {
			for _, cur := range current.RetainedFloatingIPIDs {
				if sameResourceID(cur, id) {
					return true
				}
			}
		}
		for _, rel := range releasedIDs {
			if sameResourceID(rel, id) {
				return true
			}
		}
		return false
	}
	for _, in := range records {
		if in.ID == current.ID || in.Tool != current.Tool || !sameCanonicalIntentTarget(in.Target, current.Target) {
			continue
		}
		if !current.FloatingIPRetained && !in.FloatingIPRetained {
			continue
		}
		if in.Held || in.InFlight() || in.StartedAt.After(current.StartedAt) {
			continue
		}
		if sameProject == nil && projectscope.Canonical(in.ProjectID) != projectscope.Canonical(current.ProjectID) {
			continue
		}
		if in.Key.Other(current.Key) || in.DifferentMaker(current.Key, current.KeyFingerprint) || !in.SameMaker(current.Key, current.KeyFingerprint) {
			continue
		}
		if in.RetainedFloatingIPUnknown && !unknownCleared && (!current.FloatingIPRetained || !current.RetainedFloatingIPUnknown) {
			continue
		}
		if !current.FloatingIPRetained && len(in.RetainedFloatingIPIDs) == 0 && !unknownCleared {
			continue
		}
		allCovered := true
		for _, id := range in.RetainedFloatingIPIDs {
			if !coveredID(id) {
				allCovered = false
				break
			}
		}
		if !allCovered {
			continue
		}
		intent.Close(in, out)
	}
}

// settleUnchangedDeploy settles earlier interrupted records of the same VM when
// the CLI returns early with deploy_action=unchanged before reaching the
// consent gate. Project, owner, and VM ID are verified against local state.
func (r *Registry) settleUnchangedDeploy(ctx context.Context, name string, args map[string]any, answer string) {
	if !r.isNamelessCreateByID(name) || !isUnchangedDeploy(answer) {
		return
	}
	root, ok := r.stateDir()
	if !ok {
		return
	}
	out := historyOutcome(name, args, answer, false)
	if out.Result != history.Found || out.Reason != "" || out.ResourceID == "" {
		return
	}
	eng, err := r.engineOfProjectCall(ctx, args)
	if err != nil || eng == nil {
		return
	}
	sf, err := eng.ReadDeploymentView()
	if err != nil || sf == nil {
		return
	}
	existing := sf.ActiveComposeDeployment()
	if existing == nil || existing.VMID == "" || !sameResourceID(existing.VMID, out.ResourceID) {
		return
	}
	resName, resTarget, err := r.resourceOf(ctx, name, args)
	if err != nil {
		return
	}
	project := firstNonEmptyStr(callProject(ctx), projectOfCall(eng, intent.Intent{Tool: name, Name: resName, Target: resTarget}, args))
	if existing.ProjectID != "" && project != "" && projectscope.Canonical(existing.ProjectID) != projectscope.Canonical(project) {
		return
	}
	if project == "" {
		project = existing.ProjectID
	}
	if r.projectBound && !r.admitRecordProject(project) {
		return
	}
	if resName == "" && existing.VMName != "" {
		resName = existing.VMName
	}
	done := intent.Intent{
		Tool:           name,
		Name:           resName,
		Target:         resTarget,
		ProjectID:      project,
		Key:            eng.Maker(),
		KeyFingerprint: makerFingerprint(eng),
		AcceptedID:     out.ResourceID,
		StartedAt:      clock.Now(),
		Canon:          r.canonArgs(name, args),
	}
	r.settleCall(ctx, intent.Dir(root), done, settledOf(out))
	forgetPending(ctx)
}

func isUnchangedDeploy(answer string) bool {
	var a struct {
		Status       string `json:"status"`
		DeployAction string `json:"deploy_action"`
	}
	if json.Unmarshal([]byte(answer), &a) != nil {
		return false
	}
	return a.DeployAction == "unchanged" && (a.Status == "ok" || a.Status == "unchanged")
}

// checkDestroyIntentsDir verifies that the project intents directory contains
// no symlink or non-regular receipt boundary before running destructive VM or
// floating IP cleanup.
func (r *Registry) checkDestroyIntentsDir(ctx context.Context) error {
	root, ok := r.stateDir()
	if !ok {
		return nil
	}
	var admit func(string) bool
	if r.projectBound {
		admit = r.admitRecordProject
	}
	dir := intent.Dir(root)
	var pe *os.PathError
	if _, err := intent.ReadRecordsContext(ctx, dir, admit); err != nil && errors.As(err, &pe) && errors.Is(pe.Err, os.ErrInvalid) {
		if r.projectBound {
			return clierrors.New(clierrors.CodeConfigInvalid,
				i18n.T("could not verify operation receipts: unsafe state directory boundary; nothing was deleted",
					"не удалось проверить квитанции операций: небезопасная граница каталога состояния; ничего не удалено"),
				i18n.T("Ask the server operator to inspect the intents directory before retrying destroy.",
					"Попросите оператора проверить каталог квитанций перед повтором destroy."))
		}
		return clierrors.Wrap(clierrors.CodeConfigInvalid,
			i18n.Tf("could not verify operation receipts in %q (%s); nothing was deleted",
				"не удалось проверить квитанции операций в %q (%s); ничего не удалено", dir, quoteCloud(err.Error())),
			i18n.T("Inspect the .evo/intents directory and remove any symlinks or invalid receipt files before retrying destroy.",
				"Проверьте каталог .evo/intents и удалите симлинки или повреждённые файлы квитанций перед повтором destroy."),
			err)
	}
	return nil
}

// hasRetainedFIPDestroyIntent returns retained floating IP information from
// earlier incomplete destroy intents for this VM. On read errors it fails
// closed with Retained=true, Unknown=true.
func (r *Registry) hasRetainedFIPDestroyIntent(ctx context.Context, projectID, vmID, vmName string, eng *engine.Engine) engine.PriorRetainedFIP {
	root, ok := r.stateDir()
	if !ok {
		return engine.PriorRetainedFIP{}
	}
	var admit func(string) bool
	if r.projectBound {
		admit = r.admitRecordProject
	}
	records, err := intent.ReadRecords(intent.Dir(root), admit)
	if err != nil {
		return engine.PriorRetainedFIP{Retained: true, Unknown: true}
	}
	matchCtx := ctx
	if projectID != "" && callProject(ctx) == "" {
		matchCtx = withCallProject(ctx, projectID)
	}
	wantTarget := ""
	if vmID != "" {
		wantTarget = "vm_id=" + vmID
	}
	var combined engine.PriorRetainedFIP
	for _, in := range records {
		if _, isDelete := deleteOf(in.Tool); !isDelete || !in.FloatingIPRetained {
			continue
		}
		if in.Counts && !in.Sent && !in.Ended && !in.Held && !in.InFlight() {
			continue
		}
		if !((wantTarget != "" && sameCanonicalIntentTarget(in.Target, wantTarget)) || (in.Target == "" && vmName != "" && in.Name == vmName)) {
			continue
		}
		if !r.matchesRecord(matchCtx, in, eng) {
			continue
		}
		combined = combined.Merge(engine.PriorRetainedFIP{
			Retained: true,
			IDs:      in.RetainedFloatingIPIDs,
			Unknown:  in.RetainedFloatingIPUnknown || len(in.RetainedFloatingIPIDs) == 0,
		})
	}
	return combined
}

// settleCreatedByDelete closes earlier cut create intents of the same target
// once its declared delete (Decl.Created.delete) finishes deleting the resource.
// An already_deleted answer, a partial/pending cleanup, a delete marker in a
// versioned S3 bucket, or a retained floating IP (including release_ip=false)
// leaves open create records intact so no unconfirmed remainder is hidden.
func (r *Registry) settleCreatedByDelete(ctx context.Context, dir string, done intent.Intent, args map[string]any, out history.Outcome, eng *engine.Engine) {
	d, isDelete := deleteOf(done.Tool)
	if !isDelete || out.Result != history.Deleted || out.CleanupPending || out.ResourceID == "" {
		return
	}
	isS3 := groupOf(done.Tool) == "s3"
	if isS3 && (done.S3Endpoint == "" || done.S3Principal == "") {
		return
	}
	deletedProject, deletedNames, deletedParent := deletedTargetOf(ctx)
	deletedVis, deletedVPCIDs := deletedTargetScopeOf(ctx)
	callProj := firstNonEmptyStr(callProject(ctx), done.ProjectID)
	if callProj == "" && eng != nil {
		callProj = eng.Config.ProjectID
	}
	callProj = projectscope.Canonical(callProj)
	deletedProject = projectscope.Canonical(deletedProject)
	if callProj != "" && deletedProject != "" && callProj != deletedProject {
		return
	}
	deleteProject := firstNonEmptyStr(deletedProject, callProj)
	if !isS3 && deleteProject == "" {
		return
	}
	sameProject := r.sameRecordProject(deleteProject)
	records, readErr := intent.ReadRecords(dir, sameProject)
	if readErr != nil {
		return
	}
	var eligible []intent.Intent
	var needJournal []intent.Intent
	ambiguousName := false
	for _, in := range records {
		if in.Counts && !in.Sent && !in.Ended && !in.Held && !in.InFlight() {
			continue
		}
		c, isCreate := createdOf(in.Tool)
		if !isCreate || c.delete != done.Tool {
			continue
		}
		if in.ID == done.ID {
			continue
		}
		if isS3 || groupOf(in.Tool) == "s3" {
			if in.S3Endpoint == "" || in.S3Endpoint != done.S3Endpoint || in.S3Principal == "" || in.S3Principal != done.S3Principal {
				continue
			}
			// An unversioned delete cannot settle a receipt for a specific
			// uploaded object version in a versioned bucket.
			if in.S3VersionID != "" {
				continue
			}
		}
		if sameProject == nil {
			if in.ProjectID != "" {
				if deleteProject == "" || projectscope.Canonical(in.ProjectID) != deleteProject {
					continue
				}
			} else if isS3 {
				if deleteProject != "" {
					continue
				}
			} else {
				// A projectless create is admitted only when the tool itself is
				// addressed by a parent resource ID (so projectOfCall omits
				// ProjectID on both the create and its delete).
				_, _, inByID := intentTarget(in)
				if !inByID || d.parent == "" || done.ProjectID != "" {
					continue
				}
			}
		}
		if in.Key.Other(done.Key) || !in.SameMaker(done.Key, done.KeyFingerprint) || in.DifferentMaker(done.Key, done.KeyFingerprint) {
			continue
		}
		if !parentMatchesDeleted(in, d, out) {
			continue
		}
		hasTargetID := hasCreateIDTarget(in.Target, c, d)
		// A held create whose continuation explicitly targets the created
		// resource by its own ID (such as provision --wait=false with
		// target=vm_id=<uuid>) can be settled by a confirmed delete of that
		// exact ID. Other held creates, later creates, and in-flight creates
		// stay open, and if ID-less with a matching name they make name-only
		// settlement ambiguous.
		if in.StartedAt.After(done.StartedAt) || in.InFlight() || (in.Held && !hasTargetID) {
			if (in.AcceptedID != "" && sameResourceID(in.AcceptedID, out.ResourceID)) || targetMatchesCreateID(in.Target, c, d, out.ResourceID) {
				ambiguousName = true
			} else if !r.hasSpecializedCreateMatcher(in.Tool) && c.arg == "" && c.id != "" && in.AcceptedID == "" && !hasTargetID &&
				in.Name != "" && slices.Contains(deletedNames, in.Name) &&
				createListParentMatches(in, c, out, deletedParent) &&
				(r.declOf(in.Tool).MatchDeletedScope == nil || r.declOf(in.Tool).MatchDeletedScope(in, deletedVis, deletedVPCIDs)) {
				ambiguousName = true
			}
			continue
		}
		eligible = append(eligible, in)
		if !in.Held && c.arg == "" && c.id != "" && in.AcceptedID == "" && !hasTargetID {
			needJournal = append(needJournal, in)
		}
	}
	if len(eligible) == 0 {
		return
	}
	var journalIDs map[string]string
	var ambiguousJournal map[string]bool
	journalComplete := true
	if len(needJournal) > 0 {
		journalIDs, ambiguousJournal, journalComplete = r.recordedCreateIDsChecked(ctx, dir, needJournal)
	}
	settled := settledOf(out)
	var exactMatches []intent.Intent
	var nameOnlyMatches []intent.Intent
	for _, in := range eligible {
		c, _ := createdOf(in.Tool)
		switch r.classifyCreateMatch(in, c, d, out, journalIDs[in.ID], ambiguousJournal[in.ID], journalComplete, deletedNames, deletedParent, deletedVis, deletedVPCIDs) {
		case createMatchExact:
			exactMatches = append(exactMatches, in)
		case createMatchNameOnly:
			nameOnlyMatches = append(nameOnlyMatches, in)
		}
	}
	for _, in := range exactMatches {
		_ = intent.CloseWithDurableJournal(in, settled)
	}
	// Close an ID-less create receipt by name only when the mapping is
	// unambiguous: no exact-ID receipt (open or previously recorded as
	// history.Found/Deleted in the journal) already claimed the deleted resource,
	// exactly one open ID-less receipt matches the name, and the complete
	// cloud list confirms no other live resource with that name remains.
	if len(exactMatches) == 0 && !ambiguousName && len(nameOnlyMatches) == 1 {
		in := nameOnlyMatches[0]
		c, _ := createdOf(in.Tool)
		if !r.resourceClaimedByJournalFound(ctx, intentJournalScanDirs(dir), in, out.ResourceID, deleteProject) &&
			r.noOtherLiveNamedResource(ctx, in, c, deleteProject, out.ResourceID) {
			_ = intent.CloseWithDurableJournal(in, settled)
		}
	}
}

func parentRef(arg, val string) string {
	if arg == "" || val == "" {
		return ""
	}
	return canonicalParent(arg + "=" + val)
}

func canonicalParent(parent string) string {
	arg, val, ok := strings.Cut(parent, "=")
	if !ok || arg == "" || val == "" {
		return ""
	}
	if projectscope.IsUUID(val) {
		val = projectscope.Canonical(val)
	}
	return arg + "=" + val
}

func parentMatchesDeleted(in intent.Intent, d deleteTarget, out history.Outcome) bool {
	if d.parent == "" && out.Parent == "" {
		return true
	}
	inParent := canonicalParent(in.Target)
	outParent := canonicalParent(out.Parent)
	if inParent == "" || outParent == "" || inParent != outParent {
		return false
	}
	if d.parent != "" && !strings.HasPrefix(outParent, d.parent+"=") {
		return false
	}
	return true
}

func createListParentMatches(in intent.Intent, c created, out history.Outcome, deletedParent string) bool {
	if len(c.listArgs) == 0 {
		return true
	}
	if len(c.listArgs) != 1 {
		return false
	}
	inParent := canonicalParent(in.Target)
	delParent := canonicalParent(firstNonEmptyStr(deletedParent, out.Parent))
	return inParent != "" && delParent != "" && inParent == delParent && strings.HasPrefix(delParent, c.listArgs[0]+"=")
}

func hasCreateIDTarget(target string, c created, d deleteTarget) bool {
	arg, got, ok := strings.Cut(target, "=")
	if !ok || got == "" {
		return false
	}
	return arg == d.arg || (!strings.Contains(c.id, ".") && arg == c.id)
}

func targetMatchesCreateID(target string, c created, d deleteTarget, id string) bool {
	if !hasCreateIDTarget(target, c, d) {
		return false
	}
	_, got, _ := strings.Cut(target, "=")
	return sameResourceID(got, id)
}

type createMatchKind int

const (
	createMatchNone createMatchKind = iota
	createMatchExact
	createMatchNameOnly
)

// hasSpecializedCreateMatcher reports whether a create tool declares its own
// identity matcher (observe or checkList in everySendIsAChange) that depends
// on attributes beyond a plain project-scoped name, such as a SNAT gateway's
// zone and type or a backup's source resource. Such creates must not fall back
// to name-only settlement in settleCreatedByDelete; only an exact confirmed
// resource ID or the tool's specialized settlement path may close them.
func (r *Registry) hasSpecializedCreateMatcher(tool string) bool {
	rule := r.declOf(tool).changeRule()
	return rule.observe != nil || rule.checkList != nil
}

func (r *Registry) classifyCreateMatch(in intent.Intent, c created, d deleteTarget, out history.Outcome, journalID string, journalAmbiguous, journalComplete bool, deletedNames []string, deletedParent, deletedVis string, deletedVPCIDs []string) createMatchKind {
	if out.ResourceID == "" {
		return createMatchNone
	}
	if !parentMatchesDeleted(in, d, out) {
		return createMatchNone
	}
	if c.arg != "" {
		if in.Name != "" && in.Name == out.ResourceID {
			return createMatchExact
		}
		return createMatchNone
	}
	if c.id == "" {
		return createMatchNone
	}
	// When the create receipt already knows its cloud resource ID (on the
	// receipt itself, in its target, or in the journal), only deleting that
	// exact ID may close it — never another resource with the same name.
	hasTargetID := hasCreateIDTarget(in.Target, c, d)
	if in.AcceptedID != "" || hasTargetID {
		if in.AcceptedID != "" && !sameResourceID(in.AcceptedID, out.ResourceID) {
			return createMatchNone
		}
		if hasTargetID && !targetMatchesCreateID(in.Target, c, d, out.ResourceID) {
			return createMatchNone
		}
		return createMatchExact
	}
	if in.Held {
		return createMatchNone
	}
	if journalID != "" {
		if sameResourceID(journalID, out.ResourceID) {
			return createMatchExact
		}
		return createMatchNone
	}
	if journalAmbiguous || !journalComplete {
		return createMatchNone
	}
	if r.hasSpecializedCreateMatcher(in.Tool) {
		return createMatchNone
	}
	// A named create cut before the cloud returned an ID (e.g. SIGKILL or
	// transport drop mid-POST) has no AcceptedID or journal ResourceID; it is
	// a candidate for name-only settlement if no ambiguity remains.
	if in.Name == "" || !slices.Contains(deletedNames, in.Name) {
		return createMatchNone
	}
	if !createListParentMatches(in, c, out, deletedParent) {
		return createMatchNone
	}
	if matchScope := r.declOf(in.Tool).MatchDeletedScope; matchScope != nil && !matchScope(in, deletedVis, deletedVPCIDs) {
		return createMatchNone
	}
	return createMatchNameOnly
}

// noOtherLiveNamedResource checks the declared cloud list after a confirmed
// delete to verify that no other live resource with the same name remains.
// Any list failure, malformed row (missing/invalid name, ID, status, or scope),
// or unexpected shape fails closed (returns false) so an ambiguous ID-less
// receipt stays open for operator review.
func (r *Registry) noOtherLiveNamedResource(ctx context.Context, in intent.Intent, c created, activeProject, deletedID string) bool {
	if r.hasSpecializedCreateMatcher(in.Tool) {
		return false
	}
	if c.list == "" && r.listsCreatedVM(in.Tool) {
		c.list = r.listToolOf(in.Tool)
		c.field = "vms"
	}
	if c.list == "" || c.field == "" {
		return false
	}
	t, ok := r.Lookup(c.list)
	h := t.Handler
	if !ok || h == nil {
		return false
	}
	listArgs := map[string]any{}
	if len(c.listArgs) > 0 {
		parentArg, targetID, hasTarget := strings.Cut(in.Target, "=")
		if len(c.listArgs) != 1 || !hasTarget || c.listArgs[0] != parentArg || targetID == "" {
			return false
		}
		listArgs[parentArg] = targetID
	}
	if props, _ := t.InputSchema["properties"].(map[string]any); props["project_id"] != nil && activeProject != "" {
		listArgs["project_id"] = activeProject
	}
	listCtx := pager.InventoryRead(ctx)
	if activeProject != "" {
		listCtx = withCallProject(listCtx, activeProject)
	}
	text, isErr := h(listCtx, listArgs)
	var m map[string]any
	if isErr || json.Unmarshal([]byte(text), &m) != nil {
		return false
	}
	raw, present := m[c.field]
	if !present || raw == nil {
		return false
	}
	items, ok := raw.([]any)
	if !ok {
		return false
	}
	matchScope := r.declOf(in.Tool).MatchListedRow
	requireStatus := r.listsCreatedVM(in.Tool) || anyListedItemHasNonEmptyStatus(items)
	seenIDs := make(map[string]bool, len(items))
	for _, it := range items {
		o, ok := it.(map[string]any)
		if !ok || o == nil {
			return false
		}
		if matchScope != nil {
			matched, valid := matchScope(in, o)
			if !valid {
				return false
			}
			if !matched {
				continue
			}
		}
		st, stOK := intentRowStatusStrict(o)
		if !stOK || (requireStatus && st == "") {
			return false
		}
		if statusGone(st) {
			continue
		}
		id, hasID := intentRowID(o)
		if c.arg == "" && !hasID {
			return false
		}
		if c.arg == "" && hasID {
			idKey := canonicalResourceIDKey(id)
			if seenIDs[idKey] {
				return false
			}
			seenIDs[idKey] = true
		}
		if id != "" && sameResourceID(id, deletedID) {
			continue
		}
		if !intentRowHasValidName(in.Tool, o) {
			return false
		}
		if itemMatchesIntentName(in.Tool, o, in.Name) {
			return false
		}
	}
	return true
}

func anyListedItemHasNonEmptyStatus(items []any) bool {
	for _, it := range items {
		o, ok := it.(map[string]any)
		if !ok || o == nil {
			continue
		}
		if st, ok := intentRowStatus(o); ok && st != "" {
			return true
		}
	}
	return false
}

var knownCloudStatuses = func() map[string]bool {
	m := map[string]bool{
		"deleted": true, "active": true, "ready": true, "created": true,
		"creating": true, "deleting": true, "updating": true, "running": true,
		"stopped": true, "started": true, "starting": true, "stopping": true,
		"rebooting": true, "deploying": true, "deployed": true, "pending": true,
		"failed": true, "failed_create": true, "failed_delete": true,
		"error": true, "error_creating": true, "error_deleting": true,
		"error_updating": true, "error_suspending": true, "error_resuming": true,
		"available": true, "in_use": true, "in-use": true, "reserved": true,
		"attaching": true, "detaching": true, "suspended": true, "suspending": true,
		"resuming": true, "erased": true, "erasing": true, "rolling_back": true,
		"provisioning": true, "scaling_up": true, "scaling_down": true,
		"upgrading": true, "editing": true, "adding": true, "completed": true,
		"new": true, "issued": true, "issuing": true, "pending_validation": true,
		"validation_failed": true, "expired": true, "revoked": true,
		"enabled": true, "disabled": true, "queued": true, "saving": true,
		"building": true, "shutoff": true, "paused": true, "rescued": true, "ok": true,
	}
	for _, list := range [][]string{
		vmStates, diskStates, fipStates, networkStates, backupStates,
		k8sStatuses, dbaasStatuses, lbStatuses, tgStatuses, arStatuses,
		routeStatuses, pgBackupStatuses,
	} {
		for _, s := range list {
			m[strings.ToLower(s)] = true
		}
	}
	return m
}()

// validCloudStatus validates a non-empty cloud lifecycle status/state value:
// it rejects empty/whitespace-padded strings, spaces, control characters,
// placeholders (<nil>, null, nil, undefined, !!), and unrecognized status
// tokens outside the known cloud lifecycle set, while preserving the original
// raw status casing.
func validCloudStatus(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	if _, ok := projectscope.ValidStrictResourceID(raw); !ok {
		return "", false
	}
	lower := strings.ToLower(raw)
	if knownCloudStatuses[lower] {
		return raw, true
	}
	for _, prefix := range []string{"state_", "status_", "object_status_", "nlb_status_", "target_group_status_", "route_status_", "backup_status_"} {
		if trimmed, ok := strings.CutPrefix(lower, prefix); ok && knownCloudStatuses[trimmed] {
			return raw, true
		}
	}
	return "", false
}

// intentRowStatus validates optional status/state fields on a list row.
// Wrong types, whitespace-only values, and placeholders fail closed, while
// absent/null/empty values yield ("", true) for collections that do not always
// carry lifecycle status.
func intentRowStatus(item map[string]any) (string, bool) {
	if item == nil {
		return "", false
	}
	var statusStr, stateStr string
	if raw, present := item["status"]; present && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return "", false
		}
		if s != "" {
			clean, ok := validCloudStatus(s)
			if !ok {
				return "", false
			}
			statusStr = clean
		}
	}
	if raw, present := item["state"]; present && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return "", false
		}
		if s != "" {
			clean, ok := validCloudStatus(s)
			if !ok {
				return "", false
			}
			stateStr = clean
		}
	}
	return firstNonEmptyStr(statusStr, stateStr), true
}

// intentRowStatusStrict validates status/state for name-only recovery: whenever
// a status or state key is present on the row, null or empty values are also
// rejected alongside wrong types, whitespace, and placeholders.
func intentRowStatusStrict(item map[string]any) (string, bool) {
	if item == nil {
		return "", false
	}
	var statusStr, stateStr string
	if raw, present := item["status"]; present {
		s, ok := raw.(string)
		if !ok {
			return "", false
		}
		clean, ok := validCloudStatus(s)
		if !ok {
			return "", false
		}
		statusStr = clean
	}
	if raw, present := item["state"]; present {
		s, ok := raw.(string)
		if !ok {
			return "", false
		}
		clean, ok := validCloudStatus(s)
		if !ok {
			return "", false
		}
		stateStr = clean
	}
	return firstNonEmptyStr(statusStr, stateStr), true
}

// requiredRowStatus rejects both a missing lifecycle and any malformed alias.
func requiredRowStatus(item map[string]any) (string, bool) {
	st, ok := intentRowStatusStrict(item)
	if state, status := stringArg(item, "state"), stringArg(item, "status"); state != "" && status != "" && statusGone(state) != statusGone(status) {
		return "", false
	}
	return st, ok && st != ""
}

func intentRowID(item map[string]any) (string, bool) {
	if item == nil {
		return "", false
	}
	raw, present := item["id"]
	if !present || raw == nil {
		return "", false
	}
	s, ok := raw.(string)
	if !ok {
		return "", false
	}
	return projectscope.ValidStrictResourceID(s)
}

func intentRowHasValidName(tool string, item map[string]any) bool {
	if item == nil {
		return false
	}
	fields := []string{"name"}
	if cn, ok := createNameOf(tool); ok && len(cn.args) > 0 {
		fields = cn.args
	}
	found := false
	for _, f := range fields {
		raw, present := item[f]
		if !present || raw == nil {
			continue
		}
		s, ok := raw.(string)
		if !ok {
			return false
		}
		if strings.TrimSpace(s) != "" {
			found = true
		}
	}
	return found
}

func itemMatchesIntentName(tool string, item map[string]any, name string) bool {
	if name == "" {
		return false
	}
	if stringArg(item, "name") == name {
		return true
	}
	if cn, ok := createNameOf(tool); ok {
		for _, field := range cn.args {
			v := stringArg(item, field)
			if v == "" {
				continue
			}
			if v == name {
				return true
			}
			if field == "domain" && strings.EqualFold(strings.TrimSuffix(v, "."), strings.TrimSuffix(name, ".")) {
				return true
			}
		}
	}
	return false
}

func isOwnTerminalOutcome(outcome string) bool {
	switch outcome {
	case history.Found, history.Deleted, history.AlreadyDeleted:
		return true
	}
	return false
}

// recordedCreateIDs looks up the unique ResourceID recorded in the journal for
// each open create intent whose ID was not stored on the intent file itself
// (e.g. a call killed after recordAcceptedVM or a terminal Found/Deleted line
// whose receipt unlink failed). It respects the remaining call budget and
// refuses to infer an ID if the journal is incomplete (err != nil or Skipped > 0).
func (r *Registry) recordedCreateIDs(ctx context.Context, dir string, pending []intent.Intent) map[string]string {
	ids, _, _ := r.recordedCreateIDsChecked(ctx, dir, pending)
	return ids
}

func (r *Registry) recordedCreateIDsChecked(ctx context.Context, dir string, pending []intent.Intent) (ids map[string]string, ambiguous map[string]bool, complete bool) {
	ids, _, ambiguous, complete = r.recordedOwnOutcomesChecked(ctx, dir, pending)
	return ids, ambiguous, complete
}

// recordedOwnOutcomesChecked scans the journal for dir and extracts both any
// own recorded resource ID (Unknown, Found, Deleted, AlreadyDeleted) and any
// own terminal outcome resource ID (Found, Deleted, AlreadyDeleted) for each
// intent in pending. Used uniformly by doctor, settleCreatedByDelete,
// reviewProvisionRetry, and callsOn so an own Deleted(A) or Found(A) whose
// receipt unlink failed locks in resource A and never re-binds to a namesake B.
func (r *Registry) recordedOwnOutcomesChecked(ctx context.Context, dir string, pending []intent.Intent) (ids, terminalIDs map[string]string, ambiguous map[string]bool, complete bool) {
	if len(pending) == 0 {
		return nil, nil, nil, true
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, nil, nil, false
	}
	readCtx := ctx
	if readCtx != nil {
		if left, capped := budgetLeft(readCtx); capped {
			if left <= 0 {
				return nil, nil, nil, false
			}
			var cancel context.CancelFunc
			readCtx, cancel = context.WithTimeout(readCtx, left)
			defer cancel()
		}
	}
	records := make(map[string]intent.Intent, len(pending))
	projects := make(map[string]bool, len(pending))
	for _, in := range pending {
		records[in.ID] = in
		projects[projectscope.Canonical(in.ProjectID)] = true
	}
	selectProject := func(p string) bool {
		return projects[projectscope.Canonical(p)]
	}
	var (
		j   history.Journal
		err error
	)
	if readCtx != nil {
		j, err = history.ReadSelectedContext(readCtx, history.DirOf(dir), r.historyCheck, selectProject)
	} else {
		j, err = history.ReadSelected(history.DirOf(dir), r.historyCheck, selectProject)
	}
	if err != nil || j.Skipped > 0 {
		return nil, nil, nil, false
	}
	ids = make(map[string]string, len(pending))
	terminalIDs = make(map[string]string, len(pending))
	for _, line := range j.Lines {
		in, ok := records[line.IntentID]
		if !ok || line.Tool != in.Tool || (line.Outcome != history.Unknown && !isOwnTerminalOutcome(line.Outcome)) || line.ResourceID == "" ||
			projectscope.Canonical(line.ProjectID) != projectscope.Canonical(in.ProjectID) ||
			line.Key.Other(in.Key) || (in.KeyFingerprint != "" && line.KeyFingerprint != "" && line.KeyFingerprint != in.KeyFingerprint) {
			continue
		}
		if prev, exists := ids[in.ID]; exists && !sameResourceID(prev, line.ResourceID) {
			ids[in.ID] = ""
			delete(terminalIDs, in.ID)
			if ambiguous == nil {
				ambiguous = make(map[string]bool)
			}
			ambiguous[in.ID] = true
			continue
		}
		if ambiguous[in.ID] {
			continue
		}
		ids[in.ID] = line.ResourceID
		if isOwnTerminalOutcome(line.Outcome) {
			terminalIDs[in.ID] = line.ResourceID
		}
	}
	return ids, terminalIDs, ambiguous, true
}

func nonEmptyStrings(vals ...string) []string {
	var out []string
	for _, v := range vals {
		if v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// noteDeletedTarget records the cloud-verified canonical project ID, name(s),
// and optional parent ("arg=id") of a resource being deleted on the current
// call's context, without altering the delete call's own intent/journal project.
func noteDeletedTarget(ctx context.Context, project string, names []string, parent string) {
	own, ok := ctx.Value(callRecordsKey{}).(*callRecords)
	if !ok || own == nil {
		return
	}
	if p := projectscope.Canonical(project); p != "" {
		own.deletedProject = p
	}
	if cleaned := nonEmptyStrings(names...); len(cleaned) > 0 {
		own.deletedNames = cleaned
	}
	if parent != "" {
		own.deletedParent = parent
	}
}

func deletedTargetOf(ctx context.Context) (project string, names []string, parent string) {
	own, ok := ctx.Value(callRecordsKey{}).(*callRecords)
	if !ok || own == nil {
		return "", nil, ""
	}
	return own.deletedProject, own.deletedNames, own.deletedParent
}

func noteDeletedTargetScope(ctx context.Context, visibility string, vpcIDs []string) {
	own, ok := ctx.Value(callRecordsKey{}).(*callRecords)
	if !ok || own == nil {
		return
	}
	if v := strings.ToLower(strings.TrimSpace(visibility)); v != "" {
		own.deletedVisibility = v
	}
	if cleaned := nonEmptyStrings(vpcIDs...); len(cleaned) > 0 {
		own.deletedVPCIDs = cleaned
	}
}

func deletedTargetScopeOf(ctx context.Context) (visibility string, vpcIDs []string) {
	own, ok := ctx.Value(callRecordsKey{}).(*callRecords)
	if !ok || own == nil {
		return "", nil
	}
	return own.deletedVisibility, own.deletedVPCIDs
}

func noteIntentScope(ctx context.Context, visibility, linkedVPCID string) {
	own, ok := ctx.Value(callRecordsKey{}).(*callRecords)
	if !ok || own == nil || !own.hasOpen {
		return
	}
	if v := strings.ToLower(strings.TrimSpace(visibility)); v != "" && own.open.Visibility == "" {
		own.open.Visibility = v
	}
	if vpc := projectscope.CanonicalResourceIDKey(linkedVPCID); vpc != "" && own.open.LinkedVPCID == "" {
		own.open.LinkedVPCID = vpc
	}
}

func (r *Registry) listsCreatedVM(tool string) bool {
	return r.declOf(tool).Created.id == continuedVMArg
}

// noteIntentProject records a resource's proven canonical project on the active
// intent receipt when a by-ID non-delete tool (such as backup_restore,
// k8s_add_nodepool, or dns_record_create) establishes project membership from
// the cloud API.
func noteIntentProject(ctx context.Context, projectID string) {
	p := projectscope.Canonical(projectID)
	if p == "" {
		return
	}
	if own, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && own.hasOpen && own.open.ProjectID == "" {
		own.open.ProjectID = p
	}
}

// persistRetainedFloatingIP durably records retained floating IP info on the
// active delete intent (and on the parent stack_destroy job CleanupState for
// nested destroy steps) before VM deletion goes out, failing closed on error.
func (r *Registry) persistRetainedFloatingIP(ctx context.Context, retained engine.PriorRetainedFIP) error {
	if !retained.Retained {
		return nil
	}
	if sc := stackDestroyCleanupOf(ctx); sc != nil {
		if sc.persistPrior != nil {
			if err := sc.persistPrior(retained); err != nil {
				return err
			}
		}
		sc.final = sc.final.Merge(retained)
		sc.hasFinal = true
	}
	return recordRetainedFloatingIPIntent(ctx, retained)
}

// recordRetainedFloatingIPIntent durably records retained floating IP info on
// the active delete intent (either newly opened or a continued Held record)
// before VM deletion goes out, failing closed if the receipt cannot be updated.
// Updating the active record in place ensures subsequent markSent or cutSendOf
// writes preserve the marker alongside original metadata (such as StartedAt).
func recordRetainedFloatingIPIntent(ctx context.Context, retained engine.PriorRetainedFIP) error {
	if !retained.Retained {
		return nil
	}
	own, ok := ctx.Value(callRecordsKey{}).(*callRecords)
	if !ok || own == nil {
		return nil
	}
	var active *intent.Intent
	switch {
	case own.hasOpen:
		active = &own.open
	case own.hasHeld:
		active = &own.held
	default:
		return nil
	}
	updated := *active
	if !mergeRetainedFIPIntoIntent(&updated, retained) {
		return nil
	}
	if err := intent.MarkFloatingIPRetainedInfo(*active, updated.RetainedFloatingIPIDs, updated.RetainedFloatingIPUnknown); err != nil {
		return err
	}
	*active = updated
	forgetPending(ctx)
	return nil
}

func mergeRetainedFIPIntoIntent(in *intent.Intent, retained engine.PriorRetainedFIP) bool {
	if !retained.Retained {
		return false
	}
	changed := false
	if !in.FloatingIPRetained {
		in.FloatingIPRetained = true
		changed = true
	}
	for _, id := range retained.IDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if !slices.ContainsFunc(in.RetainedFloatingIPIDs, func(existing string) bool {
			return sameResourceID(existing, id)
		}) {
			in.RetainedFloatingIPIDs = append(in.RetainedFloatingIPIDs, id)
			changed = true
		}
	}
	if (retained.Unknown || len(retained.IDs) == 0) && !in.RetainedFloatingIPUnknown {
		in.RetainedFloatingIPUnknown = true
		changed = true
	}
	return changed
}

// recordAcceptedDeployVM persists AcceptedID atomically onto the open deploy
// intent receipt as soon as the VM ID is known (before state.Write), without
// duplicating a journal line on normal return.
func (r *Registry) recordAcceptedDeployVM(ctx context.Context, vmID string) error {
	own, _ := ctx.Value(callRecordsKey{}).(*callRecords)
	if own == nil || !own.hasOpen || !r.listsCreatedVM(own.open.Tool) {
		return nil
	}
	own.open.AcceptedID = vmID
	if err := intent.MarkSent(own.open); err != nil {
		return err
	}
	own.open.Sent = true
	return nil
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
func (r *Registry) answerSettlesEarlier(tool, answer string, out history.Outcome) bool {
	if out.CleanupPending {
		return false
	}
	if r.declOf(tool).DurableTeardown {
		// Earlier teardown receipts are closed strictly by the tool's durable
		// settlement path after flushing job state and journal durability.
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
	if _, isCreate := createdOf(tool); isCreate && (reason == clierrors.CodeUsage || out.Result == history.Error) {
		return false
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
		if !ok || arg != targetArg || priorID == "" || sameResourceID(priorID, resolvedID) {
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
		TrimSelectors: r.declOf(name).TrimSelectors,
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
	return r.enrichSettledDelete(name, answer, settled, eng)
}

// enrichSettledDelete carries facts from a settled earlier sent DELETE receipt
// into a confirmed repeat's already_deleted or deleting answer, so the caller
// sees that a prior DELETE was sent rather than a generic wrong-ID caveat.
func (r *Registry) enrichSettledDelete(tool, answer string, settled []intent.Intent, eng *engine.Engine) string {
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
		r.forgetObservedDelete(last, eng)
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
// Keep its input target (such as the image ID) intact for repeat matching, and
// persist AcceptedID directly onto the intent receipt so even SIGKILL before
// returning leaves a matchable link.
func (r *Registry) recordAcceptedVM(ctx context.Context, vmID string) error {
	own, _ := ctx.Value(callRecordsKey{}).(*callRecords)
	if own == nil || !own.hasOpen || !r.listsCreatedVM(own.open.Tool) {
		return nil // a stack step has its own recovery record
	}
	in := own.open
	line := history.Line{
		Time: clock.Now().UTC().Format(time.RFC3339), IntentID: in.ID, Tool: in.Tool,
		Surface: in.Surface, ProjectID: in.ProjectID, Zone: in.Zone, Key: in.Key,
		Name: in.Name, Target: in.Target, StateDir: filepath.Dir(filepath.Dir(in.Dir)),
		Kind: resourceKind(in.Tool), Outcome: history.Unknown, ResourceID: vmID,
	}
	own.open.AcceptedID = vmID
	// Journal fields have a size limit. Only use this store for standard VM IDs.
	if projectscope.IsUUID(vmID) && history.Append(history.DirOf(in.Dir), line) == nil {
		if err := intent.MarkSent(own.open); err != nil {
			return err
		}
		own.open.Sent = true
		return nil
	}
	// Preserve the full ID in the sent intent if the journal cannot store it.
	own.open.Target = continuedVMArg + "=" + vmID
	if err := intent.MarkSent(own.open); err != nil {
		return err
	}
	own.open.Sent = true
	return nil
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
		if i, ok := r.byName[tool]; !ok || !r.tools[i].Decl.External {
			return nil
		}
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
	admitted := project != "" && r.admitRecordProject(project)
	return func(p string) bool { return admitted && project == projectscope.Canonical(p) }
}

func (r *Registry) settleProjectPredicate(done intent.Intent) (func(string) bool, bool) {
	if r.declOf(done.Tool).SettleRequiresProvenOwner {
		proj := projectscope.Canonical(done.ProjectID)
		if proj == "" || !r.admitRecordProject(proj) {
			return nil, false
		}
		return func(p string) bool {
			cp := projectscope.Canonical(p)
			return cp != "" && cp == proj
		}, true
	}
	return r.sameRecordProject(done.ProjectID), true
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

func s3PrincipalFingerprint(accessKey string) string {
	if accessKey == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("evo-s3-access-key\x00" + accessKey))
	return hex.EncodeToString(sum[:])
}

func (r *Registry) matchesRecord(ctx context.Context, in intent.Intent, eng *engine.Engine) bool {
	var cur *state.Maker
	if eng != nil {
		cur = eng.Maker()
	}
	if !r.projectBound {
		if in.Key != nil {
			if cur == nil || in.Key.Other(cur) || in.DifferentMaker(cur, makerFingerprint(eng)) {
				return false
			}
			if (in.KeyFingerprint != "" || in.Key.ServiceAccountID != "") && !in.SameMaker(cur, makerFingerprint(eng)) {
				return false
			}
		}
		curProject := callProject(ctx)
		if curProject == "" && eng != nil {
			curProject = eng.Config.ProjectID
		}
		if in.ProjectID != "" {
			return curProject != "" && projectscope.Canonical(in.ProjectID) == projectscope.Canonical(curProject)
		}
		if _, _, byID := intentTarget(in); !byID && curProject != "" {
			return false
		}
		return true
	}
	if target, ok := targetOfCall(ctx, in.Tool); ok && !target.matches(in.Target) {
		return false
	}
	project := callProject(ctx)
	if project == "" && eng != nil {
		// A layer used directly can establish a named create's project
		// through its engine. A by-ID target always needs its own proof.
		if len(r.declOf(in.Tool).targetArgs()) != 0 || !r.admitRecordProject(eng.Config.ProjectID) {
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
func (d Decl) normalizeDeleteSelector(arg, value string) string {
	if slices.Contains(d.TrimSelectors, arg) {
		return strings.TrimSpace(value)
	}
	return value
}

func (r *Registry) sameIntentName(tool, a, b string) bool {
	if len(r.declOf(tool).TrimSelectors) > 0 {
		return strings.TrimSpace(a) == strings.TrimSpace(b)
	}
	return a == b
}

func (r *Registry) sameIntentTarget(tool, a, b string) bool {
	if a == b {
		return true
	}
	if len(r.declOf(tool).TrimSelectors) == 0 {
		return false
	}
	argA, valA, okA := strings.Cut(a, "=")
	argB, valB, okB := strings.Cut(b, "=")
	return okA && okB && argA == argB && slices.Contains(r.declOf(tool).TrimSelectors, argA) &&
		strings.TrimSpace(valA) == strings.TrimSpace(valB)
}

func isToolIDArg(d Decl, arg string) bool {
	switch arg {
	case "id", "project_id", "zone", "availability_zone", "availability_zone_id",
		"disk_type", "disk_type_id", "flavor", "flavor_id",
		"security_group", "security_group_id", "subnet", "subnet_id",
		"vpc", "vpc_id", "image", "image_id", "cluster", "cluster_id":
		return true
	}
	if strings.HasSuffix(arg, "_id") || strings.HasSuffix(arg, "_ids") {
		return true
	}
	if slices.ContainsFunc(d.IDArgs, func(a idArg) bool { return a.name == arg }) {
		return true
	}
	if slices.Contains(d.Place, arg) || slices.Contains(d.Choice, arg) {
		return true
	}
	return slices.ContainsFunc(d.RefArgs, func(a nameRef) bool { return a.arg == arg })
}

// canonArgs fingerprints the call without consent, wait settings or secrets.
// Only the fingerprint's copy of each identifier changes spelling.
func (r *Registry) canonArgs(name string, args map[string]any, extra ...string) []byte {
	if op := r.declOf(name).Op; op != nil {
		safe := externalArgs(args)
		for _, key := range op.SecretArgs {
			delete(safe, key)
		}
		for _, key := range op.ObjectArgs {
			if v, ok := safe[key]; ok {
				b, _ := json.Marshal(v)
				sum := sha256.Sum256(b)
				safe[key] = "sha256:" + hex.EncodeToString(sum[:])
			}
		}
		return marshalArgs(safe)
	}
	sig := r.printArgs(name, args, true, extra...)
	delete(sig, "confirmed")
	delete(sig, "preview_id")
	delete(sig, "preview_token")
	return marshalArgs(sig)
}

func (r *Registry) canonArgsRawUUIDs(name string, args map[string]any, extra ...string) []byte {
	return marshalArgs(withoutConsent(r.printArgs(name, args, false, extra...)))
}

func (r *Registry) printArgs(name string, args map[string]any, foldUUID bool, extra ...string) map[string]any {
	t, _ := r.Lookup(name)
	sig := make(map[string]any, len(args)+len(extra)/2)
	add := func(k string, v any) {
		if waitArgs[k] || t.CLI.SecretFiles[k] {
			return
		}
		if sv, ok := v.(string); ok {
			v = r.declOf(name).normalizeDeleteSelector(k, sv)
		}
		sig[k] = t.printValue(k, v, foldUUID)
	}
	for k, v := range args {
		add(k, v)
	}
	for i := 0; i+1 < len(extra); i += 2 {
		if extra[i] != "" && extra[i+1] != "" {
			add(extra[i], extra[i+1])
		}
	}
	return sig
}

func marshalArgs(sig map[string]any) []byte {
	canon, err := json.Marshal(sig)
	if err != nil {
		return []byte{}
	}
	return canon
}

// Arrays keep the enclosing argument's semantics and order. Object members
// have their own identifier declarations (e.g. targets[].id and interface_id).
func (t *Tool) printValue(key string, value any, foldUUID bool) any {
	switch v := value.(type) {
	case string:
		if foldUUID && projectscope.IsUUID(v) && isToolIDArg(t.Decl, key) {
			return projectscope.CanonicalResourceIDKey(v)
		}
	case []string:
		if foldUUID && isToolIDArg(t.Decl, key) {
			out := slices.Clone(v)
			for i, s := range out {
				if projectscope.IsUUID(s) {
					out[i] = projectscope.CanonicalResourceIDKey(s)
				}
			}
			return out
		}
	case []any:
		out := slices.Clone(v)
		for i, elem := range v {
			out[i] = t.printValue(key, elem, foldUUID)
		}
		return out
	case map[string]any:
		if v == nil {
			return nil
		}
		out := make(map[string]any, len(v))
		for k, elem := range v {
			if !t.CLI.SecretFiles[k] {
				out[k] = t.printValue(k, elem, foldUUID)
			}
		}
		return out
	}
	return value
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
func paidCreate(parent string, name func(args map[string]any) string) changeRule {
	return changeRule{made: true,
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
func unbilledCreate(parent string, name func(args map[string]any) string) changeRule {
	rule := paidCreate(parent, name)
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
var everySendIsAChange map[string]changeRule

// RecordsChange reports whether repeated sends need independent receipts.
func (d Decl) RecordsChange() bool { return d.changeRule().read != "" }

func (d Decl) changeRule() changeRule {
	rule := d.Change
	if rule.made && rule.read == "" {
		rule.read = d.Created.list
	}
	return rule
}

func changeIndex(declarations map[string]Decl) map[string]changeRule {
	index := make(map[string]changeRule)
	for name, d := range declarations {
		rule := d.changeRule()
		if rule.read != "" {
			index[name] = rule
		}
	}
	return index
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
	return r.intentResource(name, args)
}

// resourceOf is what the layer tells the resource of a call of tool name
// by: as the tool resolves it (changeRule.target), else as the call names
// it (intentResource). An error is the read of the resolver that failed.
func (r *Registry) resourceOf(ctx context.Context, name string, args map[string]any) (resource, target string, err error) {
	if rule := r.declOf(name).changeRule(); rule.target != nil {
		return rule.target(ctx, r, args)
	}
	resource, target = r.intentResource(name, args)
	if proven, ok := targetOfCall(ctx, name); ok {
		// VM actions accept a name as the alternative to vm_id. Their
		// continuation uses the resolved VM ID and has no output name.
		if proven.argument == "vm_id" && target == "" {
			resource = ""
		}
		_, target = r.intentResource(name, map[string]any{proven.argument: proven.id})
	}
	return resource, target, nil
}

func (r *Registry) intentResource(name string, args map[string]any) (string, string) {
	d := r.declOf(name)
	if op := d.Op; op != nil {
		if d.Embedded && op.MutationKind == "create" {
			return stringArg(args, "name"), ""
		}
		if op.TargetArg == "" {
			return "", ""
		}
		return "", op.TargetArg + "=" + stringArg(args, op.TargetArg)
	}
	return r.declOf(name).intentResource(args)
}

// externalCalls reads only the admitted project. A partial scan cannot
// authorize a write. A directory create has no target. The embedded
// create contract also distinguishes names, never adopting an object
// found by that name as proof of a previous write.
func (r *Registry) externalCalls(ctx context.Context, name string, args map[string]any) (cut, running []intent.Intent, err error) {
	d := r.declOf(name)
	op := d.Op
	project := firstNonEmptyStr(callProject(ctx), stringArg(args, "project_id"))
	root, ok := r.stateDir()
	if !ok {
		return nil, nil, errNoStateDir()
	}
	if !r.admitRecordProject(project) {
		return nil, nil, clierrors.ProjectRequired()
	}
	all, err := intent.PendingForCheckedReadOnly(intent.Dir(root), func(id string) bool { return id == project })
	if err != nil {
		return nil, nil, err
	}
	target := canonicalExternalTarget(stringArg(args, op.TargetArg))
	for _, in := range all {
		if !in.External || in.Module != op.Module || in.Operation != op.Name || in.ProjectID != project || (op.MutationKind != "create" && canonicalExternalTarget(in.TargetID) != target) {
			continue
		}
		if d.Embedded && op.MutationKind == "create" && !strings.EqualFold(in.Name, stringArg(args, "name")) {
			continue
		}
		if in.InFlight() {
			running = append(running, in)
			continue
		}
		// A live reservation serializes writers even across profiles.
		// Only the owner of a completed attempt may replace its receipt.
		if d.Embedded && !ownsEmbeddedReceipt(ctx, op, in) {
			continue
		}
		cut = append(cut, in)
	}
	return cut, running, nil
}

func ownsEmbeddedReceipt(ctx context.Context, op *ExternalOp, in intent.Intent) bool {
	eng := callAuthPinOf(ctx).pinnedEngine()
	if eng == nil || in.TokenSource != "profile" || in.Tool != op.Name || in.Version != op.Version || in.KeyAuthDigest == "" {
		return false
	}
	digest := intent.KeyAuthDigest(eng.Config.KeyID, eng.Config.Secret)
	return hmac.Equal([]byte(digest), []byte(in.KeyAuthDigest)) &&
		!in.DifferentMaker(pinnedMaker(ctx, eng), makerFingerprint(eng))
}

func (r *Registry) closeExternal(ctx context.Context, cut []intent.Intent) error {
	defer forgetPending(ctx)
	for _, in := range cut {
		d := r.declOf(in.Tool)
		if d.Op == nil {
			return externalBusy()
		}
		out := history.Outcome{Result: history.Unknown, Kind: d.Group + "/" + d.Op.ObjectKind, ResourceID: in.TargetID}
		if err := intent.CloseWithDurableJournal(in, out); err != nil {
			return r.intentWriteError(in.Tool, err)
		}
	}
	return nil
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
	if r.declOf(name).External {
		cut, running, _ := r.externalCalls(ctx, name, args)
		if inFlight {
			return running
		}
		return cut
	}
	if r.declOf(name).changeRule().read == "" {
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
		if r.projectBound {
			if !r.matchesRecord(ctx, in, eng) {
				continue
			}
		} else {
			wantProject := project
			if wantProject == "" && in.ProjectID != "" && eng != nil {
				wantProject = eng.Config.ProjectID
			}
			if projectscope.Canonical(in.ProjectID) != projectscope.Canonical(wantProject) {
				continue
			}
		}
		if networkCreate(name) {
			if !networkTargetsOverlap(name, resource, target, in.Name, in.Target) {
				continue
			}
		} else if in.Name != resource || !sameOptionalIntentTarget(in.Target, target) {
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
		// record closes, and nobody is asked about it. First check whether the
		// journal already recorded an own terminal outcome (Found/Deleted) or
		// exact ID for this receipt so a failed earlier unlink never lets a
		// later namesake resource B overwrite resource A.
		if r.declOf(name).changeRule().made {
			recID := ""
			if c, isCreate := createdOf(in.Tool); isCreate && c.arg == "" && c.id != "" {
				jIDs, termIDs, ambig, complete := r.recordedOwnOutcomesChecked(ctx, in.Dir, []intent.Intent{in})
				if !complete || ambig[in.ID] {
					mine = append(mine, in)
					continue
				}
				if termID := termIDs[in.ID]; termID != "" {
					if in.AcceptedID != "" && !sameResourceID(in.AcceptedID, termID) {
						mine = append(mine, in)
						continue
					}
					if !in.InFlight() && !in.Held && (!r.projectBound || in.SameMaker(cur, makerFingerprint(eng))) {
						if intent.RemoveSettled(in) == nil {
							forgetPending(ctx)
							continue
						}
					}
					mine = append(mine, in)
					continue
				}
				recID = firstNonEmptyStr(in.AcceptedID, jIDs[in.ID])
			}
			if _, listed, id, row := r.checkListedResourceObserved(ctx, in, in.ProjectID, recID); listed {
				if recID == "" && id != "" && r.resourceClaimedByJournalFound(ctx, intentJournalScanDirs(in.Dir), in, id, in.ProjectID) {
					mine = append(mine, in)
					continue
				}
				if r.declOf(name).RetryReview != nil && !confirmAttempted(ctx) {
					// The preview will refuse a name that already exists.
					// Leave the receipt for doctor to verify and close.
					continue
				}
				if r.settleObservedIntent(ctx, in, id, row, eng) {
					forgetPending(ctx)
					continue
				}
			}
		}
		// The resource tells the outcome (settledBy): made — the record
		// closes; going on — nobody is asked, the plan waits for it.
		if settled := r.declOf(name).changeRule().settledBy; settled != nil {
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

func (r *Registry) displayIntentName(tool, name string) string {
	if separator := r.declOf(tool).changeRule().nameSeparator; separator != "" {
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
func (r *Registry) cutCallWarning(ctx context.Context, name string, mine []intent.Intent) (message string, interrupted map[string]any) {
	last := mine[len(mine)-1]
	what := firstNonEmptyStr(r.displayIntentName(name, last.Name), last.Target)
	rule := r.declOf(name).changeRule()
	interrupted = map[string]any{"tool": name, "read_tool": rule.read, "started_at": last.StartedAt.UTC().Format(time.RFC3339), "calls": len(mine)}
	action, read := commandForCaller(ctx, name), commandForCaller(ctx, rule.read)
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
			action, quoteCloud(what), last.StartedAt.Local().Format("02.01.2006 15:04"), read, stake, read, action), interrupted
	}
	return i18n.Tf("An earlier %s of %s, started %s, was cut, or the cloud's answer did not name what was done: its outcome is unknown, and it may have taken effect. A call now is one more change, not a repeat of that one, so nothing was sent. %s shows the resource now; ask the person whether to send one more %s, and proceed only with their yes.",
			"Предыдущий вызов %s для %s, начатый %s, оборван или ответ облака не назвал сделанное: исход неизвестен, изменение могло произойти. Вызов сейчас — ещё одно изменение, а не повтор того, поэтому ничего не отправлено. Ресурс сейчас показывает %s; спросите человека, отправлять ли ещё одно (%s), и продолжайте только с его «да».",
			action, quoteCloud(what), last.StartedAt.Local().Format("02.01.2006 15:04"), read, action),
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
		return r.goingOnAnswer(ctx, name, going), true
	}
	mine := r.cutCalls(ctx, name, args)
	if len(mine) == 0 {
		return "", false
	}
	if err := r.checkWritableForConsent(ctx, name); err != nil {
		return errResult(err), true
	}
	message, interrupted := r.cutCallWarning(ctx, name, mine)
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
func (r *Registry) goingOnAnswer(ctx context.Context, name string, going []intent.Intent) string {
	last := going[len(going)-1]
	what := firstNonEmptyStr(r.displayIntentName(name, last.Name), last.Target)
	rule := r.declOf(name).changeRule()
	// The reason is that of every question (the CLI exits 3 on it): the
	// cloud was not called («Риск», conclusion 401, У3).
	return toJSON(map[string]any{"status": "confirmation_required", "reason": clierrors.CodeConfirmationRequired, "going_on": map[string]any{"calls": len(going), "read": rule.read},
		"message": i18n.Tf("An earlier %s of %s, started %s, has not returned yet: it is going on. A call now would be one more change, not a repeat of that one, so nothing was sent. Once it returns, %s shows the resource; whether to send one more is the person's decision.",
			"Предыдущий вызов %s для %s, начатый %s, ещё не вернулся: он идёт. Вызов сейчас — ещё одно изменение, а не повтор того, поэтому ничего не отправлено. Когда он вернётся, ресурс покажет %s; отправлять ли ещё одно — решение человека.",
			commandForCaller(ctx, name), quoteCloud(what), last.StartedAt.Local().Format("02.01.2006 15:04"), commandForCaller(ctx, rule.read))})
}

// closeAsked closes the records mine of the cut calls a question has just
// named — when the question is the answer of the call: over MCP it goes to
// the model, which is told to ask the person. A command of the CLI makes
// the call without consent itself and then answers the question — with
// --yes, by a script, by nobody under --dry-run — so its question closes
// nothing: the command says when a person answered it (CutCallAnswered).
// Until then every run finds the record and asks again (the interim delta
// audit of 1.9, high; «Риск», conclusion 176, У1 and У2).
func isMCPConsentSession(ctx context.Context) bool {
	return strings.HasPrefix(consentSession(ctx), "mcp:")
}

func (r *Registry) closeAsked(ctx context.Context, mine []intent.Intent) {
	if callerOf(ctx) != nil {
		return
	}
	mcpSession := isMCPConsentSession(ctx)
	for _, in := range mine {
		if in.VerificationPending || networkCreate(in.Tool) {
			// A question leaves the evidence available to every process.
			continue
		}
		if mcpSession && r.declOf(in.Tool).changeRule().made {
			// In MCP sessions, issuing confirmation_required for a cut paid/named
			// create must not retire the open receipt, otherwise a follow-up
			// confirmed repeat would send a second paid create while the resource
			// is still unlisted.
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
	if r.declOf(name).External || networkCreate(name) {
		return // Only redemption or an observed outcome may retire these sends.
	}
	r.addressAnswered(args, interrupted)
	for _, in := range r.cutCalls(ctx, name, args) {
		if in.VerificationPending {
			continue
		}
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
	message, interrupted := r.cutCallWarning(ctx, name, mine)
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
func answerCreatedID(tool, answer string) string {
	if _, ok := createdOf(tool); !ok {
		return ""
	}
	var m map[string]any
	if json.Unmarshal([]byte(answer), &m) != nil {
		return ""
	}
	return createdID(tool, m)
}

func (r *Registry) settleHeld(ctx context.Context, name string, args map[string]any, answer string, errFlag ...bool) string {
	isErr := len(errFlag) > 0 && errFlag[0]
	resource, target := r.named(ctx, name, args)
	root, ok := r.stateDir()
	if !ok {
		return answer
	}
	namelessCreate := r.isNamelessCreateByID(name)
	createdAnsID := ""
	if namelessCreate {
		createdAnsID = answerCreatedID(name, answer)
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
		if (in.Name == resource && sameOptionalIntentTarget(in.Target, target) && (resource != "" || target != "")) ||
			(in.Name == "" && answerNames(answer, in.Target)) ||
			(in.Name == resource && resource != "" && target == "" && answerNames(answer, in.Target)) ||
			(namelessCreate && (in.Name == "" || resource == "" || in.Name == resource) && sameOptionalIntentTarget(in.Target, target) && in.AcceptedID != "" && sameResourceID(in.AcceptedID, createdAnsID)) {
			held = append(held, in)
		}
	}
	if len(held) == 0 || answerOutcomeUnknown(answer) || answerAcceptedPollTimeout(answer) || answerStateReadError(answer) || answerStatus(answer) == "confirmation_required" ||
		refusedTheCall[answerReason(answer)] || (isErr && answerReason(answer) == "") {
		return answer
	}
	if _, goesOn := sameToolNext(name, answer); goesOn {
		return answer
	}
	eng, _ := r.engineOfProjectCall(ctx, args)
	out := historyOutcome(name, args, answer, isErr)
	dir := intent.Dir(root)
	var cur *state.Maker
	if eng != nil {
		cur = eng.Maker()
	}
	fp := makerFingerprint(eng)
	for _, in := range held {
		if !r.matchesRecord(ctx, in, eng) {
			continue
		}
		if in.Key != nil && !in.SameMaker(cur, fp) {
			continue
		}
		done := in
		done.ProjectID = firstNonEmptyStr(in.ProjectID, callProject(ctx))
		if done.ProjectID == "" && eng != nil {
			done.ProjectID = eng.Config.ProjectID
		}
		if eng != nil {
			done.Key = cur
			done.KeyFingerprint = fp
		}
		if c, isCreate := createdOf(name); isCreate && c.id != "" && out.ResourceID != "" {
			done.AcceptedID = out.ResourceID
		}
		_, isDelete := deleteOf(name)
		unknownCleared := isDelete && !isErr && answerUnknownRetainedFIPCleared(answer)
		if isDelete && (in.FloatingIPRetained || answerFloatingIPRetained(answer)) {
			priorRet := engine.PriorRetainedFIP{
				Retained: in.FloatingIPRetained,
				IDs:      in.RetainedFloatingIPIDs,
				Unknown:  in.RetainedFloatingIPUnknown || (in.FloatingIPRetained && len(in.RetainedFloatingIPIDs) == 0),
			}
			priorRet = priorRet.UnresolvedExcluding(answerReleasedFloatingIPIDs(answer)...)
			priorRet, _ = priorRet.ClearUnknown(unknownCleared)
			remainingRet := priorRet.Merge(answerRetainedFloatingIP(answer))
			if remainingRet.Retained {
				var writeErr error
				if !isErr && (out.Result == history.Deleted || out.Result == history.AlreadyDeleted) {
					if !withDestroyAddressReceiptCheck(root, done.ProjectID, heldDestroyVMID(in, out), eng, func() {
						writeErr = intent.KeepFloatingIPRetained(in, remainingRet.IDs, remainingRet.Unknown, out)
					}) && !sameRetainedFloatingIP(in, remainingRet) {
						writeErr = intent.SetFloatingIPRetainedInfo(in, remainingRet.IDs, remainingRet.Unknown)
					}
				} else if r.projectBound && isErr && answerBoundAbsentConfirmed(answer) && !answerBoundCleanupPending(answer) && (out.Reason == clierrors.CodeNotFound || out.Reason == clierrors.CodeVMNotFound) {
					if !withDestroyAddressReceiptCheck(root, done.ProjectID, heldDestroyVMID(in, out), eng, func() {
						writeErr = r.recordBoundHeldDeletedOutcome(dir, in, remainingRet, boundHeldDeletedOutcome(in, out))
					}) && !sameRetainedFloatingIP(in, remainingRet) {
						writeErr = intent.SetFloatingIPRetainedInfo(in, remainingRet.IDs, remainingRet.Unknown)
					}
				} else if !sameRetainedFloatingIP(in, remainingRet) {
					writeErr = intent.SetFloatingIPRetainedInfo(in, remainingRet.IDs, remainingRet.Unknown)
				}
				if writeErr != nil {
					answer = appendReceiptWriteWarning(answer, writeErr, r.projectBound)
				}
				forgetPending(ctx)
				continue
			}
		}
		if isDelete && isErr {
			if r.projectBound && answerBoundAbsentConfirmed(answer) && !answerBoundCleanupPending(answer) &&
				(out.Reason == clierrors.CodeNotFound || out.Reason == clierrors.CodeVMNotFound) {
				withDestroyAddressReceiptCheck(root, done.ProjectID, heldDestroyVMID(in, out), eng, func() {
					terminalOut := boundHeldDeletedOutcome(in, out)
					terminalOut.CleanupPending = false
					intent.Close(in, terminalOut)
					if !answerRulesOnlyDestroy(answer) {
						r.settleCreatedByDelete(ctx, dir, done, args, terminalOut, eng)
					}
				})
			}
			forgetPending(ctx)
			continue
		}
		if isDelete && out.CleanupPending {
			forgetPending(ctx)
			continue
		}
		if isDelete {
			withDestroyAddressReceiptCheck(root, done.ProjectID, heldDestroyVMID(in, out), eng, func() {
				intent.Close(in, out)
				if !answerRulesOnlyDestroy(answer) {
					createOut := out
					if in.FloatingIPRetained {
						clearedAll := unknownCleared && len(in.RetainedFloatingIPIDs) == 0
						if !clearedAll && !answerReleasedFloatingIP(answer, in.RetainedFloatingIPIDs, in.RetainedFloatingIPUnknown && !unknownCleared) {
							createOut.CleanupPending = true
						}
					}
					r.settleCreatedByDelete(ctx, dir, done, args, createOut, eng)
				}
			})
			forgetPending(ctx)
			continue
		}
		intent.Close(in, out)
		if r.isNamelessCreateByID(name) {
			r.settleCall(ctx, dir, done, settledOf(out))
		}
		forgetPending(ctx)
	}
	return answer
}

func appendReceiptWriteWarning(answer string, err error, projectBound bool) string {
	var warn string
	if projectBound {
		warn = i18n.T(
			"could not update the retained floating IP receipt on disk; check write access to the state directory — the receipt remains open",
			"не удалось обновить квитанцию удержанного floating IP на диске; проверьте права записи в каталог состояния — квитанция остаётся открытой",
		)
	} else {
		warn = i18n.Tf(
			"could not update the retained floating IP receipt on disk (%v); the receipt remains open",
			"не удалось обновить квитанцию удержанного floating IP на диске (%v); квитанция остаётся открытой",
			err,
		)
	}
	var m map[string]any
	if json.Unmarshal([]byte(answer), &m) != nil {
		config.Warn(warn)
		return answer
	}
	if prev, _ := m["warning"].(string); prev != "" {
		m["warning"] = prev + "; " + warn
	} else {
		m["warning"] = warn
	}
	if msg, _ := m["message"].(string); msg != "" {
		m["message"] = msg + i18n.T(
			"; WARNING: could not update the retained floating IP receipt on disk (see warning)",
			"; ВНИМАНИЕ: не удалось обновить квитанцию удержанного floating IP на диске (см. warning)",
		)
	}
	return toJSON(m)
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
		if in.Held && in.Tool == name && in.Name == resource && sameOptionalIntentTarget(in.Target, target) {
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
	if ret := answerRetainedFloatingIP(answer); ret.Retained {
		updated := held
		if mergeRetainedFIPIntoIntent(&updated, ret) {
			if intent.MarkFloatingIPRetainedInfo(held, updated.RetainedFloatingIPIDs, updated.RetainedFloatingIPUnknown) == nil {
				held = updated
				forgetPending(ctx)
			}
		}
	}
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
		if in.Held && in.Tool == tool && sameCanonicalIntentTarget(in.Target, target) && r.matchesRecord(ctx, in, eng) {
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

func heldDestroyVMID(in intent.Intent, out history.Outcome) string {
	if arg, id, ok := strings.Cut(in.Target, "="); ok && arg == "vm_id" && id != "" {
		return id
	}
	if d, ok := deleteOf(in.Tool); ok && d.arg == "vm_id" {
		return out.ResourceID
	}
	return ""
}

// stateHasUnresolvedDestroyAddressReceipts reports whether an already-read
// state snapshot still holds any unresolved floating-IP address receipt
// (LostFloatingIP or legacy floating-IP cleanup marker) for vmID in projectID.
func stateHasUnresolvedDestroyAddressReceipts(sf *state.File, projectID, vmID string, eng *engine.Engine) bool {
	return eng.StateHasUnresolvedDestroyAddressReceipts(sf, projectID, vmID)
}

// withDestroyAddressReceiptCheck acquires state.lock (non-blocking, fail-closed),
// re-reads state.json under the lock, verifies there are no unresolved destroy
// address receipts for vmID in projectID, and executes fn while still holding
// state.lock so a concurrent state writer cannot race an address receipt
// between the check and settling/closing the Held intent. Non-VM deletes (empty
// root or canonical vmID) run fn directly without touching state.lock.
func withDestroyAddressReceiptCheck(root, projectID, vmID string, eng *engine.Engine, fn func()) bool {
	if root == "" || projectscope.Canonical(vmID) == "" {
		fn()
		return true
	}
	statePath := state.DefaultPath(root)
	unlock, err := state.Lock(statePath)
	if err != nil {
		return false
	}
	defer unlock()
	sf, err := state.Read(statePath)
	if err != nil {
		return false
	}
	if stateHasUnresolvedDestroyAddressReceipts(sf, projectID, vmID, eng) {
		return false
	}
	fn()
	return true
}

// answerNames tells an answer that names the resource of target
// («argument=id») in the field of that argument: vm_id of a VM's answer,
// or deleted_vm for destroy's completed answer.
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
	if got == "" && arg == "vm_id" {
		got, _ = m["deleted_vm"].(string)
	}
	return sameResourceID(got, id)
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
		if in.Tool == name && r.sameIntentName(name, in.Name, resource) && r.sameIntentTarget(name, in.Target, target) && in.Key != nil {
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
// resource, its first declared id argument (Decl.IDArgs) as «argument=id».
func (d Decl) intentResource(args map[string]any) (name, target string) {
	arg := "name"
	if c := d.Created; c.arg != "" {
		arg = c.arg
	}
	name, _ = args[arg].(string)
	if c := d.CreateName; name == "" {
		for _, a := range c.args {
			if name, _ = args[a].(string); name != "" {
				break
			}
		}
	}
	for _, a := range d.IDArgs {
		if a.why == whyProjectArg || a.name == "preview_id" {
			continue
		}
		if v, _ := args[a.name].(string); v != "" {
			if v = d.normalizeDeleteSelector(a.name, v); v != "" {
				return name, a.name + "=" + v
			}
		}
	}
	// A delete that also accepts an alternative selector (such as ip_address
	// alongside id) still names its resource when called by that selector.
	if name == "" {
		if del := d.Delete; del.arg != "" {
			for _, set := range d.RequiredOneOf {
				if !slices.Contains(set, del.arg) {
					continue
				}
				for _, alt := range set {
					if alt == del.arg {
						continue
					}
					if v, _ := args[alt].(string); v != "" {
						if v = d.normalizeDeleteSelector(alt, v); v != "" {
							return v, ""
						}
					}
				}
			}
		}
	}
	if parent := d.resourceParent(); parent != "" {
		if v, _ := args[parent].(string); v != "" {
			return name, parent + "=" + v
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

const apiRefusedField = gateway.RefusedField

const rulesOnlyDestroyField = "_rules_only_destroy"

const floatingIPRetainedField = "_floating_ip_retained"
const retainedFloatingIPIDsField = "_retained_floating_ip_ids"
const retainedFloatingIPUnknownField = "_retained_floating_ip_unknown"
const unknownRetainedFIPClearedField = "_unknown_retained_fip_cleared"
const releasedFloatingIPIDsField = "_released_floating_ip_ids"
const retainedFIPOnlyCleanupField = "_retained_fip_only_cleanup"
const vmAlreadyDeletedField = "_vm_already_deleted"
const boundAbsentConfirmedField = "_bound_absent_confirmed"
const boundCleanupPendingField = "_bound_cleanup_pending"
const stateReadErrorField = "_state_read_error"

const s3VersionIDField = "_s3_version_id"

// canonicalResourceIDKey returns the canonical map key for a resource
// identifier, folding UUID case via projectscope.CanonicalResourceIDKey while
// preserving case sensitivity for non-UUID identifiers.
func canonicalResourceIDKey(id string) string {
	return projectscope.CanonicalResourceIDKey(id)
}

// sameResourceID reports whether a and b refer to the same non-empty resource
// identifier, comparing UUIDs case-insensitively via projectscope.SameResourceID
// while keeping non-UUID identifiers case-sensitive.
func sameResourceID(a, b string) bool {
	return projectscope.SameResourceID(a, b)
}

// sameCanonicalIntentTarget reports whether two "arg=id" target strings address
// the same non-empty resource, folding UUID case via projectscope.Canonical
// while keeping non-UUID identifiers case-sensitive.
func sameCanonicalIntentTarget(a, b string) bool {
	aArg, aID, aOK := strings.Cut(a, "=")
	bArg, bID, bOK := strings.Cut(b, "=")
	if !aOK || !bOK || aArg == "" || aArg != bArg {
		return false
	}
	return sameResourceID(aID, bID)
}

// sameOptionalIntentTarget matches either two empty targets (name-only
// operations) or two non-empty "arg=id" targets addressing the same resource.
func sameOptionalIntentTarget(a, b string) bool {
	if a == "" && b == "" {
		return true
	}
	return sameCanonicalIntentTarget(a, b)
}

// validListRowID validates a list row's ID when checking whether targetID is
// absent from a list response. Blank IDs and non-UUID IDs (when targetID is a
// UUID) are rejected so incomplete or malformed rows never confirm absence.
func validListRowID(rawID, targetID string) (canonical string, ok bool) {
	id := projectscope.Canonical(rawID)
	if id == "" {
		return "", false
	}
	if projectscope.IsUUID(strings.TrimSpace(targetID)) && !projectscope.IsUUID(id) {
		return "", false
	}
	return id, true
}

// listIDScan tracks ID validity and uniqueness across a resource list so
// destroy and doctor apply the same rule when deciding whether targetID is
// confirmed absent.
type listIDScan struct {
	targetID string
	valid    bool
	seen     map[string]bool
}

func newListIDScan(targetID string, n int) listIDScan {
	targetID = strings.TrimSpace(targetID)
	return listIDScan{
		targetID: targetID,
		valid:    targetID != "",
		seen:     make(map[string]bool, n),
	}
}

func (s *listIDScan) markInvalid() { s.valid = false }

// observe validates one list row's ID and reports whether it matches targetID.
func (s *listIDScan) observe(rawID string, present bool) bool {
	if !present {
		s.valid = false
		return false
	}
	canon, ok := validListRowID(rawID, s.targetID)
	if !ok || s.seen[canon] {
		s.valid = false
	} else {
		s.seen[canon] = true
	}
	return sameResourceID(rawID, s.targetID)
}

func (s *listIDScan) canConfirmAbsence() bool { return s.valid }

func answerBoundAbsentConfirmed(answer string) bool {
	if !strings.Contains(answer, `"`+boundAbsentConfirmedField+`"`) {
		return false
	}
	var result struct {
		Confirmed bool `json:"_bound_absent_confirmed"`
	}
	return json.Unmarshal([]byte(answer), &result) == nil && result.Confirmed
}

func answerBoundCleanupPending(answer string) bool {
	if !strings.Contains(answer, `"`+boundCleanupPendingField+`"`) {
		return false
	}
	var result struct {
		Pending bool `json:"_bound_cleanup_pending"`
	}
	return json.Unmarshal([]byte(answer), &result) == nil && result.Pending
}

func answerStateReadError(answer string) bool {
	if !strings.Contains(answer, `"`+stateReadErrorField+`"`) {
		return false
	}
	var result struct {
		ReadErr bool `json:"_state_read_error"`
	}
	return json.Unmarshal([]byte(answer), &result) == nil && result.ReadErr
}

func answerRulesOnlyDestroy(answer string) bool {
	if !strings.Contains(answer, `"`+rulesOnlyDestroyField+`"`) {
		return false
	}
	var result struct {
		RulesOnly bool `json:"_rules_only_destroy"`
	}
	return json.Unmarshal([]byte(answer), &result) == nil && result.RulesOnly
}

func answerFloatingIPRetained(answer string) bool {
	return answerRetainedFloatingIP(answer).Retained
}

func answerRetainedFloatingIP(answer string) engine.PriorRetainedFIP {
	if !strings.Contains(answer, `"`+floatingIPRetainedField+`"`) {
		return engine.PriorRetainedFIP{}
	}
	var result struct {
		Retained bool     `json:"_floating_ip_retained"`
		IDs      []string `json:"_retained_floating_ip_ids"`
		Unknown  bool     `json:"_retained_floating_ip_unknown"`
	}
	if json.Unmarshal([]byte(answer), &result) != nil || !result.Retained {
		return engine.PriorRetainedFIP{}
	}
	return engine.PriorRetainedFIP{
		Retained: true,
		IDs:      result.IDs,
		Unknown:  result.Unknown || len(result.IDs) == 0,
	}
}

func answerUnknownRetainedFIPCleared(answer string) bool {
	if !strings.Contains(answer, `"`+unknownRetainedFIPClearedField+`"`) {
		return false
	}
	var result struct {
		Cleared bool `json:"_unknown_retained_fip_cleared"`
	}
	return json.Unmarshal([]byte(answer), &result) == nil && result.Cleared
}

func answerReleasedFloatingIPIDs(answer string) []string {
	if !strings.Contains(answer, `"`+releasedFloatingIPIDsField+`"`) {
		return nil
	}
	var result struct {
		ReleasedIDs []string `json:"_released_floating_ip_ids"`
	}
	if json.Unmarshal([]byte(answer), &result) != nil {
		return nil
	}
	return result.ReleasedIDs
}

// answerReleasedFloatingIP reports whether answer confirmed release of every
// floating IP ID recorded in retainedIDs. If retainedUnknown is true or
// retainedIDs is empty, releasing any other floating IP never clears the
// retained remainder.
func answerReleasedFloatingIP(answer string, retainedIDs []string, retainedUnknown bool) bool {
	if retainedUnknown || len(retainedIDs) == 0 {
		return false
	}
	released := answerReleasedFloatingIPIDs(answer)
	if len(released) == 0 {
		return false
	}
	for _, want := range retainedIDs {
		want = strings.TrimSpace(want)
		if want == "" {
			return false
		}
		found := false
		for _, got := range released {
			if sameResourceID(got, want) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func answerDeletedVM(answer string) string {
	var result struct {
		DeletedVM string `json:"deleted_vm"`
		VMID      string `json:"vm_id"`
	}
	if json.Unmarshal([]byte(answer), &result) != nil {
		return ""
	}
	return firstNonEmptyStr(result.DeletedVM, result.VMID)
}

func answerS3VersionID(answer string) string {
	if !strings.Contains(answer, `"`+s3VersionIDField+`"`) {
		return ""
	}
	var result struct {
		VersionID string `json:"_s3_version_id"`
	}
	if json.Unmarshal([]byte(answer), &result) != nil {
		return ""
	}
	return result.VersionID
}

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

// A verified rejection settles only this attempt, even when the caller
// cancels while the reply is arriving. Missing evidence stays unknown.
func externalOutcomeUnknown(answer string) bool {
	return answerReason(answer) == "" || answerOutcomeUnknown(answer)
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

// answerAcceptedPollTimeout reports a VM provisioning poll timeout after the
// cloud already accepted the create and returned a VM UUID. Keeping the open
// receipt preserves the accepted UUID until explicit reconciliation or VM
// deletion, matching SIGKILL in the same polling phase.
func answerAcceptedPollTimeout(answer string) bool {
	if answerReason(answer) != clierrors.CodeVMProvisionFailed {
		return false
	}
	var a struct {
		Status   string `json:"status"`
		VMStatus string `json:"vm_status"`
	}
	if json.Unmarshal([]byte(answer), &a) != nil {
		return false
	}
	return a.Status == "timeout" || a.VMStatus == "timeout"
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
		!strings.Contains(answer, `"`+apiLocalTimeoutField+`"`) &&
		!strings.Contains(answer, `"`+rulesOnlyDestroyField+`"`) &&
		!strings.Contains(answer, `"`+floatingIPRetainedField+`"`) &&
		!strings.Contains(answer, `"`+retainedFloatingIPIDsField+`"`) &&
		!strings.Contains(answer, `"`+retainedFloatingIPUnknownField+`"`) &&
		!strings.Contains(answer, `"`+unknownRetainedFIPClearedField+`"`) &&
		!strings.Contains(answer, `"`+releasedFloatingIPIDsField+`"`) &&
		!strings.Contains(answer, `"`+retainedFIPOnlyCleanupField+`"`) &&
		!strings.Contains(answer, `"`+vmAlreadyDeletedField+`"`) &&
		!strings.Contains(answer, `"`+boundAbsentConfirmedField+`"`) &&
		!strings.Contains(answer, `"`+boundCleanupPendingField+`"`) &&
		!strings.Contains(answer, `"`+stateReadErrorField+`"`) &&
		!strings.Contains(answer, `"`+s3VersionIDField+`"`) {
		return answer
	}
	var m map[string]any
	if json.Unmarshal([]byte(answer), &m) != nil {
		return answer
	}
	delete(m, apiStatusField)
	delete(m, apiRefusedField)
	delete(m, apiLocalTimeoutField)
	delete(m, rulesOnlyDestroyField)
	delete(m, floatingIPRetainedField)
	delete(m, retainedFloatingIPIDsField)
	delete(m, retainedFloatingIPUnknownField)
	delete(m, unknownRetainedFIPClearedField)
	delete(m, releasedFloatingIPIDsField)
	delete(m, retainedFIPOnlyCleanupField)
	delete(m, vmAlreadyDeletedField)
	delete(m, boundAbsentConfirmedField)
	delete(m, boundCleanupPendingField)
	delete(m, stateReadErrorField)
	delete(m, s3VersionIDField)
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
	hasDecisions := intent.HasManualDecisions()
	engineFor := func(in intent.Intent) *engine.Engine {
		if in.External && (!hasDecisions || in.TokenSource != "profile") {
			return nil
		}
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
	manuallyClosed := 0
	retained := false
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
				retained = retained || in.FloatingIPRetained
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
	matches := func(in intent.Intent) bool { return kept[pendingRecordID{in.Dir, in.ID}] || call.names(r, in) }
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
		notes = append(notes, manualClosedSummary(manuallyClosed, retained))
	}
	return notes, leftOut, delivered
}

// callResource is the resource a call names (intentResource), whose
// records the fold of the first answer never hides.
type callResource struct{ name, target string }

// callOn is the resource of a call of tool with args.
func (r *Registry) callOn(tool string, args map[string]any) callResource {
	name, target := r.intentResource(tool, args)
	return callResource{name, target}
}

// names tells a record of the resource: by its name or by its target,
// whichever tool left it — a delete after a cut create of it.
func (c callResource) names(r *Registry, in intent.Intent) bool {
	return c.name != "" && r.sameIntentName(in.Tool, in.Name, c.name) || c.target != "" && r.sameIntentTarget(in.Tool, in.Target, c.target)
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
	if in.External {
		d := r.declOf(in.Tool)
		action := in.Tool
		if cli && d.External {
			action = (Tool{Name: in.Tool, Decl: d, CLI: d.CLI}).cliCommand()
		}
		note = i18n.Tf("Outcome of %s in project %s is unknown.", "Исход %s в проекте %s неизвестен.", quoteCloud(action), quoteCloud(in.ProjectID))
		if d.Op != nil {
			if read := d.Op.RecoveryRead(); read != "" {
				note += i18n.Tf(" Check with %s.", " Проверьте через %s.", quoteCloud(read))
			}
		}
		return note, false
	}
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
	// A call on an existing resource is named by its id (Target). For a create,
	// Target may be an input argument (such as image=Ubuntu-24.04 or plan_id=...)
	// rather than the created resource's ID; do not treat input targets as the
	// resource name to look up in the list.
	c, isCreate := createdOf(in.Tool)
	createTargetIsResource := false
	if isCreate && in.Target != "" {
		if arg, val, ok := strings.Cut(in.Target, "="); ok && val != "" {
			createTargetIsResource = arg == continuedVMArg || (!strings.Contains(c.id, ".") && arg == c.id)
		}
	}
	var rawName string
	if isCreate {
		if createTargetIsResource {
			rawName = firstNonEmptyStr(r.displayIntentName(in.Tool, in.Name), in.AcceptedID, in.Target)
		} else {
			rawName = firstNonEmptyStr(r.displayIntentName(in.Tool, in.Name), in.AcceptedID)
		}
	} else {
		rawName = firstNonEmptyStr(r.displayIntentName(in.Tool, in.Name), in.Target, in.AcceptedID)
	}
	name := rawName
	if name == "" {
		name = i18n.T("(no name)", "(без имени)")
	} else {
		name = quoteCloud(name)
	}
	label := name
	if in.AcceptedID != "" && rawName != "" && rawName != in.AcceptedID {
		label = name + i18n.Tf(" (id %s)", " (id %s)", quoteCloud(in.AcceptedID))
	}
	tool := quoteCloud(formatTool(in.Tool))
	// A call that has not returned: no outcome to tell yet — the same
	// rule as the answer that sends nothing beside it (goingOnAnswer;
	// «Риск», conclusion 401, У2).
	if in.InFlight() {
		return i18n.Tf("%s %s%s, started %s (%s, pid %d): the call has not returned yet, it is going on",
			"%s %s%s, начат %s (%s, pid %d): вызов ещё не вернулся, он идёт",
			tool, label, where, started, quoteCloud(in.Surface), in.PID), false
	}
	outcome := i18n.T("the cloud did not answer, the outcome is unknown", "облако не ответило, исход неизвестен")
	var followUp string
	if pending := r.declOf(in.Tool).PendingOutcome; pending != nil {
		outcome, followUp = pending()
	}
	head := i18n.Tf("%s %s%s, started %s (%s, pid %d): %s",
		"%s %s%s, начат %s (%s, pid %d): %s",
		tool, label, where, started, quoteCloud(in.Surface), in.PID, outcome)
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
			tool, label, where, started, quoteCloud(in.Surface), in.PID, tool, tool), false
	}
	// A record another key left: a call with this key does not settle it
	// (intent.Settle), and this key may not see what that one changed.
	if other {
		return head + i18n.Tf(" — sent with another key (%s): a call with this key does not close the record; run evo doctor with that key",
			" — отправлено другим ключом (%s): вызов этим ключом запись не закроет; запустите evo doctor с тем ключом", quoteCloud(in.Key.KeyID)), false
	}
	if followUp != "" {
		return head + followUp, false
	}
	// List-checkable creates with their own retry review explain both
	// discovery and the fresh approval below. Other changes need a read.
	if read := r.declOf(in.Tool).changeRule().read; read != "" && !(isCreate && r.declOf(in.Tool).RetryReview != nil) {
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
	// A list-checkable create refuses with USAGE if the resource already exists
	// in the cloud (creating no duplicate and keeping the record open): send the
	// caller to evo doctor to check the list and close the record when created.
	if isCreate && (c.list != "" || r.listsCreatedVM(in.Tool)) {
		listTool := quoteCloud(formatTool(r.listToolOf(in.Tool)))
		if rawName == "" {
			return head + i18n.Tf(" — check %s; run evo doctor to check the outcome",
				" — проверьте %s; запустите evo doctor, чтобы проверить исход", listTool), false
		}
		if r.isNamelessCreateByID(in.Tool) {
			return head + i18n.Tf(" — check %s for %s; run evo doctor to check the list and close the record if it was created",
				" — проверьте %s по %s; запустите evo doctor — он проверит список и закроет запись, если ресурс создан", listTool, name), false
		}
		if r.declOf(in.Tool).RetryReview != nil {
			return head + i18n.Tf(" — check %s for %s; run evo doctor to close the record if it was created (if it is not there, repeating %s requires a fresh confirmation while the outcome is unknown)",
				" — проверьте %s по %s; запустите evo doctor, чтобы закрыть запись, если ресурс создан (если его нет, повтор %s потребует отдельного подтверждения, пока исход неизвестен)", listTool, name, tool), false
		}
		return head + i18n.Tf(" — check %s for %s; run evo doctor to close the record if it was created (if it is not there, repeating %s with the same arguments settles it)",
			" — проверьте %s по %s; запустите evo doctor, чтобы закрыть запись, если ресурс создан (если его нет, повтор %s с теми же аргументами закроет запись)", listTool, name, tool), false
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
// its outcome is now known. Gateway receipts require manual review.
// For other receipts doctor checks a delete by ID or reads the list.
func (r *Registry) checkPending(ctx context.Context, in intent.Intent, eng *engine.Engine, recordedVMID string) (found string, settled bool, listedID string, row map[string]any) {
	if in.External || in.InFlight() {
		return "", false, "", nil
	}
	_, k, id, byID := deleteByID(in)
	if r.projectBound {
		// Disk cards verify the key for both diagnostics in readSkipOf.
		if k != kindDisk && !in.SameMaker(eng.Maker(), makerFingerprint(eng)) {
			return "", false, "", nil
		}
		ctx = withCallProject(ctx, in.ProjectID)
	}
	if byID {
		found, settled, listedID = r.checkByID(ctx, in, k, id, eng)
	} else {
		found, settled, listedID, row = r.checkListedResourceObserved(ctx, in, eng.Config.ProjectID, recordedVMID)
	}
	if settled && in.FloatingIPRetained {
		if fipNote, fipSettled := r.checkRetainedFloatingIPsForDoctor(ctx, in, eng); !fipSettled {
			return fipNote, false, "", nil
		}
	}
	return found, settled, listedID, row
}

// checkRetainedFloatingIPsForDoctor verifies every retained floating IP UUID
// recorded on a delete intent before doctor may close it. Unidentified
// retained addresses, still-present addresses, key mismatches, or unread API
// checks fail closed so warnings about potentially billed addresses are never
// dropped prematurely.
func (r *Registry) checkRetainedFloatingIPsForDoctor(ctx context.Context, in intent.Intent, eng *engine.Engine) (string, bool) {
	if in.RetainedFloatingIPUnknown || len(in.RetainedFloatingIPIDs) == 0 {
		return i18n.Tf(
			"the VM is no longer listed, but an unconfirmed floating IP was observed before deletion. Check %s. The record remains open.",
			"ВМ больше нет в списке, но перед удалением был замечен неподтверждённый floating IP. Проверьте %s. Запись остаётся открытой.",
			commandForCaller(ctx, "list_floating_ips"),
		), false
	}
	if eng == nil || eng.Cloud == nil {
		return i18n.Tf(
			"the VM is no longer listed, but retained floating IP %s could not be verified; the record remains open",
			"ВМ больше нет в списке, но не удалось проверить удержанный floating IP %s; запись остаётся открытой",
			quoteIDList(in.RetainedFloatingIPIDs),
		), false
	}
	if in.Key != nil && (in.Key.Other(eng.Maker()) || in.DifferentMaker(eng.Maker(), makerFingerprint(eng))) {
		return i18n.Tf(
			"the VM is no longer listed, but retained floating IP %s was recorded by another key; the record remains open",
			"ВМ больше нет в списке, но удержанный floating IP %s записан другим ключом; запись остаётся открытой",
			quoteIDList(in.RetainedFloatingIPIDs),
		), false
	}
	if err := authorize(ctx, eng); err != nil {
		return i18n.Tf(
			"the VM is no longer listed, but retained floating IP %s could not be verified; the record remains open",
			"ВМ больше нет в списке, но не удалось проверить удержанный floating IP %s; запись остаётся открытой",
			quoteIDList(in.RetainedFloatingIPIDs),
		), false
	}
	var stillPresent, unchecked []string
	for _, fipID := range in.RetainedFloatingIPIDs {
		fipID = strings.TrimSpace(fipID)
		if fipID == "" {
			unchecked = append(unchecked, fipID)
			continue
		}
		gone, err := floatingip.Gone(ctx, eng.Cloud, fipID)
		switch {
		case err != nil:
			unchecked = append(unchecked, fipID)
		case !gone:
			stillPresent = append(stillPresent, fipID)
		}
	}
	if len(stillPresent) > 0 {
		return i18n.Tf(
			"the VM is no longer listed, but retained floating IP %s still exists (may remain billed); the record remains open",
			"ВМ больше нет в списке, но удержанный floating IP %s всё ещё существует (может тарифицироваться); запись остаётся открытой",
			quoteIDList(stillPresent),
		), false
	}
	if len(unchecked) > 0 {
		return i18n.Tf(
			"the VM is no longer listed, but retained floating IP %s could not be verified; the record remains open",
			"ВМ больше нет в списке, но не удалось проверить удержанный floating IP %s; запись остаётся открытой",
			quoteIDList(unchecked),
		), false
	}
	return "", true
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
// name in the declared complete list and returns its status. A delete is
// settled when its target is absent.
func (r *Registry) checkByListWithStatus(ctx context.Context, in intent.Intent, active string) (found string, settled bool, listedID, listedStatus string) {
	found, settled, listedID, listedStatus, _, _ = r.checkListedResourceDetail(ctx, in, active, "")
	return found, settled, listedID, listedStatus
}

func (r *Registry) checkListedResourceObserved(ctx context.Context, in intent.Intent, active, recordedVMID string) (found string, settled bool, listedID string, row map[string]any) {
	found, settled, listedID, _, row, _ = r.checkListedResourceDetail(ctx, in, active, recordedVMID)
	return found, settled, listedID, row
}

func (r *Registry) checkListedResourceDetail(ctx context.Context, in intent.Intent, active, recordedVMID string) (found string, settled bool, listedID, listedStatus string, row map[string]any, confirmedAbsent bool) {
	found, settled, listedID, listedStatus, row, confirmedAbsent, _ = r.checkListedResourceDetailExt(ctx, in, active, recordedVMID)
	return found, settled, listedID, listedStatus, row, confirmedAbsent
}

func (r *Registry) checkListedResourceDetailExt(ctx context.Context, in intent.Intent, active, recordedVMID string) (found string, settled bool, listedID, listedStatus string, row map[string]any, confirmedAbsent, nameMatchedUnusable bool) {
	// The list is the active project's: an intent of another one is not
	// read in it — a target of a delete there is «not listed» here
	// whatever happened to it («Риск», conclusion 47; the lesson of L3).
	if in.ProjectID != "" && active != "" && projectscope.Canonical(in.ProjectID) != projectscope.Canonical(active) {
		return i18n.Tf("the record is of project %s, the active one is %s: check it there", "запись из проекта %s, активный — %s: проверьте в нём", quoteCloud(in.ProjectID), active), false, "", "", nil, false, false
	}
	rule := r.declOf(in.Tool).changeRule()
	if checkList := rule.checkList; checkList != nil {
		if active != "" {
			ctx = withCallProject(ctx, active)
		}
		found, settled, listedID = checkList(ctx, r, in)
		return found, settled, listedID, "", nil, false, false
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
				"в записи не указан проект: проверьте %s в исходном проекте перед закрытием", quoteCloud(readLabel)), false, "", "", nil, false, false
		}
		if active != "" {
			ctx = withCallProject(ctx, active)
		}
		var complete bool
		row, complete = observe(pager.InventoryRead(ctx), r, in)
		id := stringArg(row, "id")
		if id == "" || in.AcceptedID != "" && !sameResourceID(id, in.AcceptedID) || recordedVMID != "" && !sameResourceID(id, recordedVMID) {
			return "", false, "", "", nil, complete && id == "", false
		}
		list := r.declOf(in.Tool).Created.list
		if callerOf(ctx) != nil {
			list = cliCommand(list)
		}
		st := firstNonEmptyStr(stringArg(row, "status"), stringArg(row, "state"))
		if isDryRun(ctx) {
			return i18n.Tf("%s lists the resource with ID %s (dry-run: record remains open).",
				"%s показывает ресурс с ID %s (dry-run: запись оставлена открытой).", list, quoteCloud(id)), true, id, st, row, false, false
		}
		return i18n.Tf("%s lists the resource with ID %s.", "%s показывает ресурс с ID %s.", list, quoteCloud(id)), true, id, st, row, false, false
	}
	return r.checkListedResourceFallback(ctx, in, recordedVMID)
}

func (r *Registry) checkListedResourceFallback(ctx context.Context, in intent.Intent, recordedVMID string) (found string, settled bool, listedID, listedStatus string, row map[string]any, confirmedAbsent, nameMatchedUnusable bool) {
	// A gateway list cannot establish the outcome of an earlier write,
	// even when a caller other than doctor asks for list evidence.
	if in.External {
		return "", false, "", "", nil, false, false
	}
	c, isCreate := createdOf(in.Tool)
	if isCreate && c.list == "" && r.listsCreatedVM(in.Tool) {
		c.list = r.listToolOf(in.Tool)
		c.field = "vms"
	}
	parentArg, targetID, isDelete := strings.Cut(in.Target, "=")
	// A create with an accepted ID or an own-resource target ID must match
	// that exact ID in the list for all resource types, never falling back to
	// name-only matching against a different resource.
	if isCreate {
		d, _ := deleteOf(c.delete)
		if in.AcceptedID != "" && recordedVMID != "" && !sameResourceID(in.AcceptedID, recordedVMID) {
			return i18n.Tf("recorded IDs %s and %s do not match. The record remains open.",
				"сохранённые ID %s и %s не совпадают. Запись остаётся открытой.",
				quoteCloud(in.AcceptedID), quoteCloud(recordedVMID)), false, "", "", nil, false, false
		}
		if recordedVMID == "" && hasCreateIDTarget(in.Target, c, d) && targetID != "" {
			recordedVMID = targetID
		}
		if recordedVMID == "" && in.AcceptedID != "" {
			recordedVMID = in.AcceptedID
		}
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
		return "", false, "", "", nil, false, false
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
	listCtx := pager.InventoryRead(ctx)
	text, isErr := h(listCtx, listArgs)
	var m map[string]any
	if isErr || json.Unmarshal([]byte(text), &m) != nil {
		return "", false, "", "", nil, false, false
	}
	listLabel := c.list
	toolLabel := in.Tool
	if callerOf(ctx) != nil {
		listLabel = cliCommand(c.list)
		toolLabel = cliCommand(in.Tool)
	}
	rawItems, hasField := m[c.field]
	items, hasItems := rawItems.([]any)
	if !hasField || rawItems == nil || !hasItems {
		if !isCreate {
			return i18n.Tf("%s returned an incomplete list: absence of %s could not be confirmed; the record remains open",
				"%s вернул неполный список: отсутствие %s не удалось подтвердить; запись остаётся открытой", listLabel, quoteCloud(targetID)), false, "", "", nil, false, false
		}
		return "", false, "", "", nil, false, false
	}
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
	idScan := newListIDScan(wantedID, len(items))
	invalidRow := false
	invalidNameRow := false
	matchedUnusable := false
	if in.Visibility == "" {
		if ctxVis := dnsZoneVisibilityOf(ctx); ctxVis != "" {
			in.Visibility = ctxVis
		}
	}
	matchScope := r.declOf(in.Tool).MatchListedRow
	requireStatus := r.listsCreatedVM(in.Tool) || anyListedItemHasNonEmptyStatus(items)
	seenIDs := make(map[string]bool, len(items))
	for _, it := range items {
		o, ok := it.(map[string]any)
		if !ok || o == nil {
			invalidRow = true
			idScan.markInvalid()
			continue
		}
		if matchScope != nil {
			matched, valid := matchScope(in, o)
			if !valid {
				invalidRow = true
				idScan.markInvalid()
				continue
			}
			if !matched {
				continue
			}
		}
		if !listedRowMatchesTool(in.Tool, o) {
			continue
		}
		var (
			st   string
			stOK bool
		)
		if isCreate && c.requireStatus {
			st, stOK = requiredRowStatus(o)
		} else if isCreate && wantedID == "" {
			st, stOK = intentRowStatusStrict(o)
		} else {
			st, stOK = intentRowStatus(o)
		}
		id, hasID := o["id"].(string)
		name, _ := o["name"].(string)
		if !stOK || (isCreate && wantedID == "" && requireStatus && st == "") {
			invalidRow = true
			idScan.markInvalid()
			if isCreate && wantedID == "" && itemMatchesIntentName(in.Tool, o, in.Name) {
				matches++
				if id != "" {
					ids = append(ids, quoteCloud(id))
				}
			}
			continue
		}
		if isCreate && statusGone(st) {
			continue
		}
		if !isCreate {
			if idScan.observe(id, hasID) {
				matches, listed, listedName = 1, id, name
				break
			}
			continue
		}
		if wantedID != "" {
			if idScan.observe(id, hasID) {
				matches, listed, listedName, matchedStatus, row = 1, id, name, st, o
				break
			}
		} else {
			if !intentRowHasValidName(in.Tool, o) {
				invalidNameRow = true
				continue
			}
			matchedName := itemMatchesIntentName(in.Tool, o, in.Name)
			if matchedName {
				matches++
				if id != "" {
					ids = append(ids, quoteCloud(id))
				}
			}
			if c.arg == "" {
				cleanID, ok := intentRowID(o)
				if !ok {
					invalidNameRow = true
					if matchedName {
						matchedUnusable = true
						if matchedStatus == "" {
							matchedStatus = st
						}
					}
					continue
				}
				id = cleanID
				idKey := canonicalResourceIDKey(cleanID)
				if seenIDs[idKey] {
					invalidNameRow = true
					continue
				}
				seenIDs[idKey] = true
			}
			if matchedName {
				row = o
				listed = id
				if name != "" {
					listedName = name
				}
				matchedStatus = st
			}
		}
	}
	idPart := func(id string) string {
		if id == "" {
			return ""
		}
		return i18n.Tf(" (id %s)", " (id %s)", quoteCloud(id))
	}
	switch {
	case matches > 1:
		detail := i18n.Tf("the name %s is ambiguous (%d matches). The record remains open.",
			"имя %s неоднозначно (совпадений: %d). Запись остаётся открытой.", quoteCloud(in.Name), matches)
		if len(ids) != 0 {
			detail += i18n.T(" Matching IDs: ", " ID совпадений: ") + strings.Join(ids, ", ")
		}
		return detail, false, "", "", nil, false, false
	case isCreate && wantedID == "" && (invalidRow || invalidNameRow):
		return "", false, "", matchedStatus, nil, false, matchedUnusable && matches >= 1
	case isCreate && matches == 1 && (listed != "" || c.arg != "") && (wantedID == "" || sameResourceID(listed, wantedID)):
		return i18n.Tf("%s lists %s%s: the create took effect%s", "%s показывает %s%s: создание прошло%s", listLabel, quoteCloud(listedName), idPart(listed), settledRecordSuffix(ctx)), true, listed, matchedStatus, row, false, false
	case recordedVMID != "":
		if c.id == continuedVMArg {
			return i18n.Tf("no VM in the list has the recorded ID %s. The record remains open.",
				"в списке нет ВМ с сохранённым ID %s. Запись остаётся открытой.", quoteCloud(recordedVMID)), false, "", "", nil, !invalidRow && idScan.canConfirmAbsence(), false
		}
		return i18n.Tf("no resource in %s has the recorded ID %s. The record remains open.",
			"в %s нет ресурса с сохранённым ID %s. Запись остаётся открытой.", listLabel, quoteCloud(recordedVMID)), false, "", "", nil, !invalidRow && idScan.canConfirmAbsence(), false
	case isCreate:
		return i18n.Tf("%s has no %s yet: the cloud did not make it, or still makes it — run doctor again, or the same %s", "в %s пока нет %s: облако его не создало или ещё создаёт — повторите doctor или тот же %s", listLabel, quoteCloud(in.Name), quoteCloud(toolLabel)), false, "", "", nil, !invalidRow, false
	case matches == 0 && !idScan.canConfirmAbsence():
		return i18n.Tf("%s returned rows without valid IDs: absence of %s could not be confirmed; the record remains open",
			"%s вернул строки без корректных ID: отсутствие %s не удалось подтвердить; запись остаётся открытой", listLabel, quoteCloud(targetID)), false, "", "", nil, false, false
	case matches == 0:
		return i18n.Tf("%s no longer lists %s: the delete took effect%s", "%s больше не показывает %s: удаление прошло%s", listLabel, quoteCloud(targetID), settledRecordSuffix(ctx)), true, "", "", nil, true, false
	}
	return i18n.Tf("%s still lists %s: the delete did not take effect (yet) — run doctor again, or the same %s", "%s ещё показывает %s: удаление не прошло (или идёт) — повторите doctor или тот же %s", listLabel, quoteCloud(targetID), quoteCloud(toolLabel)), false, "", "", nil, false, false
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
	text, isErr := t.Handler(pager.InventoryRead(ctx), listArgs)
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

// listToolOf prefers the declared list or status tool, then the service
// list or the delete target's list, then the tool's own preview.
func (r *Registry) listToolOf(tool string) string {
	if op := r.declOf(tool).Op; op != nil {
		return op.RecoveryRead()
	}
	if list := r.declOf(tool).IntentListTool; list != "" {
		return list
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
		for _, a := range r.declOf(tool).IDArgs {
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

func filterPrivateDNSZones(zones []map[string]any, name, vpcID string) ([]map[string]any, error) {
	filtered := make([]map[string]any, 0, len(zones))
	for _, z := range zones {
		if z == nil {
			return nil, errors.New(i18n.T("dns_zones returned a malformed row", "dns_zones вернул некорректную строку"))
		}
		st, stOK := intentRowStatus(z)
		if !stOK {
			return nil, errors.New(i18n.T("dns_zones returned a row with invalid status", "dns_zones вернул строку с некорректным статусом"))
		}
		if statusGone(st) {
			continue
		}
		if !dnsZoneRowHasValidName(z) {
			return nil, errors.New(i18n.T("dns_zones returned a row without a valid name", "dns_zones вернул строку без корректного имени"))
		}
		vpcs, vpcOK, malformed := dnsZoneRowVPCIDs(z)
		if malformed {
			return nil, errors.New(i18n.T("dns_zones returned a row with invalid linkedVpcIds", "dns_zones вернул строку с некорректным полем linkedVpcIds"))
		}
		if !dnsZoneRowMatchesName(z, name) {
			continue
		}
		if !vpcOK {
			return nil, errors.New(i18n.Tf("private DNS zone %q has no linkedVpcIds to confirm VPC ownership", "у приватной зоны DNS %q отсутствует linkedVpcIds для подтверждения принадлежности VPC", name))
		}
		if !slices.ContainsFunc(vpcs, func(v string) bool { return projectscope.SameResourceID(v, vpcID) }) {
			continue
		}
		filtered = append(filtered, z)
	}
	return filtered, nil
}

func dnsZoneIntentScope(args map[string]any) (visibility, linkedVPCID string) {
	vis := dnsVisibility(args)
	if vis == "private" {
		return vis, projectscope.CanonicalResourceIDKey(stringArg(args, "vpc_id"))
	}
	return vis, ""
}

func dnsZoneLinkedVPCIDs(zone map[string]any) []string {
	vpcs, ok, _ := dnsZoneRowVPCIDs(zone)
	if !ok {
		return nil
	}
	return vpcs
}

// dnsZoneRowVPCIDs parses linked_vpc_ids / linkedVpcIds from a DNS zone row.
// presentNonEmpty is true only when a non-empty list of valid non-empty string
// VPC IDs is present; malformed is true when the field is present with a
// non-slice type or contains non-string/invalid elements. Missing, null, or []
// yields (nil, false, false).
func dnsZoneRowVPCIDs(row map[string]any) (vpcs []string, presentNonEmpty, malformed bool) {
	if row == nil {
		return nil, false, true
	}
	raw, present := row["linked_vpc_ids"]
	if !present {
		raw, present = row["linkedVpcIds"]
	}
	if !present || raw == nil {
		return nil, false, false
	}
	switch xs := raw.(type) {
	case []string:
		if len(xs) == 0 {
			return nil, false, false
		}
		for _, s := range xs {
			clean, ok := validCloudID(s)
			if !ok {
				return nil, false, true
			}
			vpcs = append(vpcs, clean)
		}
		return vpcs, true, false
	case []any:
		if len(xs) == 0 {
			return nil, false, false
		}
		for _, it := range xs {
			s, ok := it.(string)
			if !ok {
				return nil, false, true
			}
			clean, ok := validCloudID(s)
			if !ok {
				return nil, false, true
			}
			vpcs = append(vpcs, clean)
		}
		return vpcs, true, false
	default:
		return nil, false, true
	}
}

func dnsZoneIntentVisibility(in intent.Intent) (vis string, provable bool) {
	if v := strings.ToLower(strings.TrimSpace(in.Visibility)); v == "public" || v == "private" {
		return v, true
	}
	if strings.TrimSpace(in.LinkedVPCID) != "" || slices.Contains(in.Args, "vpc_id") {
		return "private", true
	}
	return "", false
}

func dnsZoneRowHasValidName(row map[string]any) bool {
	if row == nil {
		return false
	}
	found := false
	for _, f := range []string{"name", "domain"} {
		raw, present := row[f]
		if !present || raw == nil {
			continue
		}
		s, ok := raw.(string)
		if !ok || hasDisallowedReceiptIDRune(s) {
			return false
		}
		if strings.TrimSpace(s) != "" {
			found = true
		}
	}
	return found
}

func dnsZoneRowMatchesName(row map[string]any, name string) bool {
	if name == "" {
		return false
	}
	if stringArg(row, "name") == name {
		return true
	}
	if d := stringArg(row, "domain"); d != "" {
		if d == name || strings.EqualFold(strings.TrimSuffix(d, "."), strings.TrimSuffix(name, ".")) {
			return true
		}
	}
	return false
}

func dnsZoneMatchListedRow(in intent.Intent, row map[string]any) (matches, valid bool) {
	wantVis, provable := dnsZoneIntentVisibility(in)
	rowVis := strings.ToLower(strings.TrimSpace(stringArg(row, "visibility")))
	// When the receipt already knows its exact zone ID, allow closing on that
	// exact ID even if VPC links were later removed (linkedVpcIds == []),
	// provided visibility does not contradict.
	if in.AcceptedID != "" {
		if rowID, ok := intentRowID(row); ok && sameResourceID(rowID, in.AcceptedID) {
			if provable && rowVis != "" && rowVis != wantVis {
				return false, true
			}
			return true, true
		}
	}
	if provable {
		if rowVis != "public" && rowVis != "private" {
			return false, false
		}
		if rowVis != wantVis {
			return false, true
		}
		if wantVis == "private" {
			wantVPC := strings.TrimSpace(in.LinkedVPCID)
			if wantVPC == "" {
				return false, false
			}
			vpcs, hasVPCs, malformed := dnsZoneRowVPCIDs(row)
			if malformed {
				return false, false
			}
			if !hasVPCs {
				// Missing, null, or [] linkedVpcIds cannot prove VPC ownership
				// for a private zone: fail closed whenever the row matches our
				// name or lacks a valid name.
				if !dnsZoneRowHasValidName(row) || dnsZoneRowMatchesName(row, in.Name) {
					return false, false
				}
				return false, true
			}
			if !slices.ContainsFunc(vpcs, func(v string) bool { return projectscope.SameResourceID(v, wantVPC) }) {
				return false, true
			}
		}
		return true, true
	}
	// Legacy receipt without provable visibility: when Args are absent or
	// explicitly included "type", visibility cannot be proven, so fail closed
	// consistently with dnsZoneMatchDeletedScope.
	if len(in.Args) == 0 || slices.Contains(in.Args, "type") {
		return false, false
	}
	if rowVis != "public" && rowVis != "private" {
		return false, false
	}
	if rowVis == "private" {
		return false, true
	}
	return true, true
}

func dnsZoneMatchDeletedScope(in intent.Intent, deletedVis string, deletedVPCIDs []string) bool {
	deletedVis = strings.ToLower(strings.TrimSpace(deletedVis))
	wantVis, provable := dnsZoneIntentVisibility(in)
	if provable {
		if deletedVis == "" || deletedVis != wantVis {
			return false
		}
		if wantVis == "private" {
			wantVPC := strings.TrimSpace(in.LinkedVPCID)
			if wantVPC == "" || len(deletedVPCIDs) == 0 {
				return false
			}
			return slices.ContainsFunc(deletedVPCIDs, func(v string) bool { return projectscope.SameResourceID(v, wantVPC) })
		}
		return true
	}
	// Legacy receipt without provable visibility: when the delete reports a
	// visibility (all real dns_zone_delete calls do), absent Args, explicit
	// "type", or a private zone leaves visibility unproven, so keep it open.
	if deletedVis != "" {
		if len(in.Args) == 0 || slices.Contains(in.Args, "type") || deletedVis == "private" {
			return false
		}
		return true
	}
	return !slices.Contains(in.Args, "type")
}

// Use the admitted engine for both the receipt owner and the stable, domain-separated cursor key.
func embeddedProfile(ctx context.Context) (gateway.ProfileResolver, [16]byte) {
	eng := callAuthPinOf(ctx).pinnedEngine()
	if eng == nil || eng.Auth == nil || eng.Config.KeyID == "" || eng.Config.Secret == "" {
		return func() (gateway.ProfileTokenSource, string, error) { return nil, "", auth.ErrNoCredentials() }, [16]byte{}
	}
	cfg := eng.Config
	digest := intent.KeyAuthDigest(cfg.KeyID, cfg.Secret)
	mac := hmac.New(sha256.New, []byte(digest))
	mac.Write([]byte("evo-page-v1\x00" + cfg.Profile + "\x00" + cfg.ServiceAccountID))
	key := [16]byte(mac.Sum(nil)[:16])
	fp := gateway.ProfileFingerprint(cfg.ServiceAccountID, cfg.KeyID, cfg.Secret)
	return func() (gateway.ProfileTokenSource, string, error) {
		return eng.Auth.Token, fp, nil
	}, key
}

// handOffDelete transfers verification to a durable deletion receipt. The
// on-disk intent still protects the send until the normal finalizer runs.
func handOffDelete(ctx context.Context, tool, id string) {
	own, _ := ctx.Value(callRecordsKey{}).(*callRecords)
	if own != nil && own.hasOpen && own.open.Tool == tool && sameResourceID(own.open.AcceptedID, id) {
		own.open.VerificationPending = false
	}
}

// resumeAcceptedNetwork handles the gap between the successful HTTP response
// and publication of a service-specific receipt. The create reservation for
// routes, records and gateways already performs its own inventory check.
// A repeat in this path can only read the operation, never send a mutation.
func (r *Registry) resumeAcceptedNetwork(ctx context.Context, tool string, args map[string]any) (string, bool, bool) {
	group := groupOf(tool)
	if group != "vpc" && group != "dns" || networkCreate(tool) {
		return "", false, false
	}
	deletion := decls[tool].Delete.arg
	opTool := asyncCreateOperation(tool)
	if deletion != "" {
		opTool = group + "_operation"
	}
	if opTool == "" {
		return "", false, false
	}
	root, ok := r.stateDir()
	if !ok {
		return "", false, false
	}
	name, target := r.intentResource(tool, args)
	for _, in := range r.pendingIn(ctx, root) {
		if in.Tool != tool || !in.VerificationPending {
			continue
		}
		if deletion != "" {
			if !sameResourceID(in.AcceptedID, stringArg(args, deletion)) {
				continue
			}
		} else if in.Name != name || !sameOptionalIntentTarget(in.Target, target) {
			continue
		}
		project := projectscope.Canonical(in.ProjectID)
		if p := callProject(ctx); p != "" && project != "" && p != project {
			continue
		}
		eng, err := r.engineOfProjectCall(ctx, args)
		if err != nil || eng == nil {
			return safeRetryStop(false), true, true
		}
		if project != "" && projectscope.Canonical(eng.Config.ProjectID) != project {
			continue
		}
		if in.InFlight() {
			return safeRetryStop(true), true, true
		}
		opID, valid := validCloudUUID(in.AcceptedOperation)
		if !valid || !networkReceipt(in).sameNetworkMaker(ctx, eng) {
			return safeRetryStop(false), true, true
		}
		if r.projectBound {
			if project == "" || !r.admitRecordProject(project) {
				return safeRetryStop(false), true, true
			}
			r.ops.rememberOwner(groupOf(opTool), opID, operationOwner{project: project, fingerprint: makerFingerprint(eng)})
		}
		op, _ := r.Lookup(opTool)
		answer, bad := op.Handler(ctx, map[string]any{"operation_id": opID})
		if bad {
			return answer, true, true
		}
		if !madeOperationMatches(answer, opID, in.AcceptedID) {
			return safeRetryStop(false), true, true
		}
		var result map[string]any
		if json.Unmarshal([]byte(answer), &result) != nil {
			return safeRetryStop(false), true, true
		}
		if done, _ := result["done"].(bool); done {
			if msg, code, failed := opFailure(result["error"]); failed {
				intent.Close(in, history.Outcome{Result: history.Error, Reason: clierrors.CodeAPIError, OperationID: opID})
				if deletion != "" {
					text, bad := deleteOperationRefused(ctx, deleteWatch{tool: tool, ref: in.AcceptedID, opID: opID}, msg, code)
					return text, bad, true
				}
				return answer, false, true
			}
			if deletion == "" && isOpOKError(result["error"]) {
				resource := firstNonEmptyStr(in.AcceptedID, stringArg(result, "resource_id"), stringArg(result, "resourceId"))
				if resource != "" {
					intent.Close(in, history.Outcome{Result: history.Created, ResourceID: resource, OperationID: opID})
					return toJSON(map[string]any{"status": "created", decls[tool].Created.id: resource, "operation_id": opID}), false, true
				}
			}
			if deletion != "" && isOpOKError(result["error"]) {
				intent.Close(in, history.Outcome{Result: history.Deleted, ResourceID: in.AcceptedID, OperationID: opID})
				// A repeated delete of an absent top-level resource still
				// reports already_deleted (or NOT_FOUND in a bound project).
				if decls[tool].Delete.parent == "" {
					kind := kindVPC
					if group == "dns" {
						kind = kindDNSZone
					}
					_, err := kind.card(pager.InventoryRead(ctx), &ownerCall{r: r, eng: eng}, in.AcceptedID)
					if text, bad, gone := r.alreadyDeleted(tool, deletion, in.AcceptedID, err); gone {
						return text, bad, true
					}
				}
				out := map[string]any{"status": "deleted", "operation_id": opID, deletion: in.AcceptedID}
				cloudText(out, deletion, "operation_id")
				return toJSON(out), false, true
			}
		}
		progress := map[string]any{"status": "waiting", "operation_id": opID}
		if deletion != "" {
			progress["status"] = "deleting"
			progress["already_deleting"] = true
		}
		nextStep(progress, opTool, map[string]any{"operation_id": opID, "wait_seconds": opWaitMaxSeconds})
		return toJSON(progress), false, true
	}
	return "", false, false
}

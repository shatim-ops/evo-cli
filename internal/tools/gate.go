// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/gateway"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// The gate of consent is one function of the registry (owner's decision
// 24.10, D35): planner → gate → execution. Where each handler read
// confirmed itself, the checks it made after that read were made after
// the question (G13-3, class K1): a call bound to fail asked for consent
// first. A planner finds out, without a write, everything the call can
// know — the form and bounds of its arguments are CheckArgs' (D36), the
// resources it names and their state are the planner's — and answers one
// of three: a refusal (its error), an answer with nothing to consent to
// (a delete of what is not there, D26), or the preview of what the
// execution will do. The gate asks for consent on the preview and runs the
// execution only with it; the handler never sees confirmed. This file is
// the one place production code reads confirmed (internal/testrules,
// TestConfirmedReadOnlyInTheGate).

// Plan is what a call of a gated tool will do, found out without a write.
type Plan struct {
	// Transition supplies the request and its concurrency precondition.
	Transition   *TransitionBinding
	snapshotHash [sha256.Size]byte
	// Preview is the answer the consent is asked on, without its status:
	// the gate answers it as confirmation_required.
	Preview map[string]any
	// PreviewOf builds the preview when asking for consent or rechecking
	// a bound create, including any lookups needed to price the plan. An
	// error refuses the call, as the planner's. It only builds the preview
	// (the price, the quota, the names): every refusal of the call itself
	// is the planner's — one made here would be skipped silently by a call
	// with confirmed=true (docs/internal/risk/1.9.md, conclusion 119).
	PreviewOf func(ctx context.Context) (map[string]any, error)
	// Execute makes the call; the gate runs it only with consent.
	Execute func(ctx context.Context) (string, bool)
	// PreviewKey and PreviewSig bind a confirmed call to the dynamic names
	// (such as generated VM or floating IP names) shown in the last preview
	// for the same scope. When the current PreviewSig differs from the last
	// preview shown for PreviewKey, the gate returns an updated
	// confirmation_required preview instead of executing on changed names.
	PreviewKey            string
	PreviewSig            string
	PreviewAnchorSig      string
	PreviewRequireToken   bool
	PreviewSigMatches     func(prior, current string) bool
	PreviewChangedWarning string
	// OnPreviewIssued, when non-nil, runs after the gate mints a preview_token
	// for a confirmation_required answer (initial preview or previewChanged).
	// Returning (_, true) forgets the minted token and returns errText instead.
	OnPreviewIssued func(ctx context.Context, tok string, previewChanged bool, out map[string]any) (errText string, failed bool)
	// PreviewDeferCheck, when true, tells the gate to keep remembering
	// PreviewSig on unconfirmed previews, but defer comparing priorSig to
	// Execute (used by deploy_apply when preview stays offline and Execute
	// checks cloud floating IP occupancy before CreateVM).
	PreviewDeferCheck bool
	// PreviewBinding, when non-empty, requires a confirmed call to match a
	// preview previously shown for the same transition in PreviewSession.
	// PreviewVerify, when non-nil, validates the finalized preview (after
	// outer decorators such as namedProject) before recording the binding.
	// createProject comes from the client issuing the write. createRequest
	// covers resolved IDs that are not part of the human-readable preview.
	createProject  string
	resumingVM     bool // A verified receipt resumes an existing VM without creating one.
	createRequest  any
	PreviewBinding string
	PreviewSession string
	PreviewVerify  func(finalPreview map[string]any) bool
	// PreviewTargetSession, PreviewTargetKey, and PreviewTarget bind a
	// continuation preview (e.g. deploy_apply continuing an existing VM from
	// state) to that VM and its approved floating-IP creates scope across
	// preview and confirmed execution within the consent session. Showing a
	// continuation preview (non-empty VMID) records the target; showing a fresh
	// creation preview (empty VMID) clears it. OnPreviewShown, when non-nil,
	// runs after a preview is returned so the tool can also persist or clear
	// the binding on disk across restarts and stateless calls.
	PreviewTargetSession string
	PreviewTargetKey     string
	PreviewTarget        previewTarget
	OnPreviewShown       func(previewTarget) (string, bool)
	// deleteDone records a successful terminal operation returned by DELETE.
	// An asynchronous command can still return its usual operation handle.
	deleteDone bool
	// provenProject carries the canonical project ID proved from the cloud API
	// by a by-ID planner without domain handlers calling into the intent layer
	// directly. For creates (such as backup_restore or k8s_add_nodepool), the
	// gate records it on the active intent; for deletes, the gate records it
	// alongside provenNames/provenParent on the call context so settlement
	// matches the resource's real project without altering the delete's own
	// journal project scope.
	provenProject string
	// provenNames and provenParent carry the cloud-verified name(s) and
	// optional parent ("arg=id") of the target read by a delete planner before
	// deletion so the gate records them on the call context before execution.
	provenNames      []string
	provenParent     string
	provenVisibility string
	provenVPCIDs     []string
	// answer is the whole answer of a call with nothing to consent to.
	answer    string
	answerErr bool
}

// answered is the plan of a call with nothing to consent to: its answer,
// given with no question whatever confirmed says.
func answered(text string, isErr bool) *Plan {
	return &Plan{answer: text, answerErr: isErr}
}

// Planner plans a call of a gated tool. An error refuses the call before
// the question.
type Planner func(ctx context.Context, args map[string]any) (*Plan, error)

type stepExecKey struct{}

// stepExecTracker lets stack advance tell a failure inside a tool's read-only
// planner apart from a failure after Execute was entered, and records whether
// post-write name reconciliation observed multiple live candidates or opened a
// network intent receipt.
type stepExecTracker struct {
	usedGate  bool
	executed  bool
	ambiguous bool
	intentID  string
}

func noteStepAmbiguous(ctx context.Context) {
	if tr, _ := ctx.Value(stepExecKey{}).(*stepExecTracker); tr != nil {
		tr.ambiguous = true
	}
}

func noteStepIntent(ctx context.Context, id string) {
	if id == "" {
		return
	}
	if tr, _ := ctx.Value(stepExecKey{}).(*stepExecTracker); tr != nil {
		tr.intentID = id
	}
}

// gated is the handler of tool name on its planner: the plan first, then
// the question when this call needs consent (NeedsConsent), then the
// execution.
func (r *Registry) gated(name string, plan Planner) Handler {
	return func(ctx context.Context, args map[string]any) (string, bool) {
		tr, _ := ctx.Value(stepExecKey{}).(*stepExecTracker)
		if tr != nil {
			tr.usedGate = true
		}
		t, _ := r.Lookup(name)
		confirmed, _ := args["confirmed"].(bool)
		// Nested calls can bypass intended, and a retry can request a fresh
		// preview without the outer call's consent. Plan this invocation only.
		planCtx := withDeleteReceiptMode(ctx, t, args, confirmed)
		if confirmed != confirmAttempted(ctx) {
			planCtx = context.WithValue(planCtx, confirmAttemptedKey{}, confirmed)
		}
		planArgs := args
		if t.Decl.BindsPreview() {
			// Consent metadata must not be echoed as a resource parameter.
			planArgs = withoutConsent(args)
		}
		p, err := plan(planCtx, planArgs)
		if err != nil {
			return errResult(err), true
		}
		if p.Execute == nil && p.Transition == nil {
			return p.answer, p.answerErr
		}
		if err := r.pendingMutationConflict(planCtx, name, planArgs, p); err != nil {
			return errResult(err), true
		}
		previewToken, _ := args["preview_token"].(string)
		var priorSig string
		var hasPriorSig bool
		previewChanged := false
		previewExpired := false
		tokenOnly := false
		caller := callerOf(ctx)
		directCLIYes := caller != nil && caller.Yes
		// Only stack_apply steps (the job owns consent) and a verified
		// provision continuation (no new VM) can skip create binding.
		bind := t.Decl.BindsPreview() && tr == nil && !p.resumingVM
		var digest []byte
		var signed bool
		var issue previewIssue
		var transitionID string
		if p.Transition != nil || t.Decl.RequiresConfirmPreview() || t.Decl.Concurrency != ConcurrencyNone {
			digest, err = p.bindTransition(planCtx, r, t)
			if err != nil {
				return errResult(err), true
			}
			// No new MCP argument. A session has one outstanding preview
			// per target and tool. The value also binds all request bytes.
			x := p.Transition
			transitionID = string(transitionHash("session", consentSession(ctx), name, x.Kind, projectscope.Canonical(x.CanonicalID)))
			if bind && caller != nil && caller.ConfirmPreview != "" {
				issue = verifyTransitionPreview(x.Engine.Config.Secret, digest, caller.ConfirmPreview)
				signed = issue == previewOK
				previewChanged = !signed
			}
			if !bind && HasConsentSession(ctx) && !isStatelessConsentSession(ctx) {
				issue, err = r.checkSnapshot(consentSession(ctx), transitionID, string(digest), p.snapshotHash, confirmed)
				if err != nil {
					return errResult(err), true
				}
				previewChanged = issue != previewOK
			}
		} else if bind && HasConsentSession(ctx) {
			session := consentSession(ctx)
			// Stateless provision has a one-use capability of its own.
			tokenOnly = isStatelessConsentSession(ctx) && supportsPreviewToken(name) && p.PreviewKey != "" && p.PreviewSig != ""
			if tokenOnly {
				session = "stateless"
			}
			if err := p.bindCreate(ctx, session, name, planArgs); err != nil {
				return errResult(err), true
			}
			if tokenOnly {
				p.PreviewSig, p.PreviewBinding = p.PreviewBinding, ""
				previewChanged = confirmed && previewToken == ""
			}
		}
		if bind && confirmed && !signed && (!HasConsentSession(ctx) || (!tokenOnly && p.PreviewBinding == "")) {
			return errResult(clierrors.New(clierrors.CodeConfirmationRequired, i18n.T("Preview consent requires a session.", "Для подтверждения превью нужна сессия."), "")), true
		}
		if confirmed && NeedsConsent(t, args) && p.PreviewKey != "" && p.PreviewSig != "" {
			sig, status := r.lookupPreviewSig(ctx, p.PreviewKey, previewToken, tokenOnly)
			if status == previewSigAbsent && p.PreviewAnchorSig != "" {
				sig, status = p.PreviewAnchorSig, previewSigValid
			}
			switch status {
			case previewSigValid:
				priorSig, hasPriorSig = sig, true
				if !p.PreviewDeferCheck {
					matches := priorSig == p.PreviewSig
					if p.PreviewSigMatches != nil {
						matches = p.PreviewSigMatches(priorSig, p.PreviewSig)
					}
					if !matches {
						previewChanged = true
					}
				}
			case previewSigStale:
				if !directCLIYes || previewToken != "" {
					previewChanged = true
					previewExpired = true
				}
			case previewSigConflict:
				if !directCLIYes || previewToken != "" {
					previewChanged = true
				}
			}
			if !previewChanged && previewToken == "" && directCLIYes && p.PreviewRequireToken {
				previewChanged = true
			}
		}
		ask := (!confirmed || previewChanged) && (bind || NeedsConsent(t, args))
		if p.PreviewBinding != "" && !ask && !signed {
			id := stringArg(args, "preview_id")
			if transitionID != "" {
				id = transitionID
			}
			ask = !confirmed || !r.consumePreviewBinding(p.PreviewBinding, id)
		}
		if ask {
			out, err := previewResponse(ctx, p, confirmed)
			if err != nil {
				return errResult(err), true
			}
			if issue != previewOK {
				out["preview_reason"] = issue
				out["warning"] = issue.message()
			}
			if issue != previewOK || (confirmed || previewChanged) && t.Decl.BindsPreview() {
				out["reason"] = clierrors.CodeConfirmationRequired
			}
			if previewExpired {
				out["warning"] = i18n.T(
					"The previous preview expired or is no longer available. Review the updated preview and confirm again.",
					"Предыдущее превью устарело или больше недоступно. Проверьте обновлённое превью и подтвердите снова.",
				)
			} else if previewChanged && p.PreviewChangedWarning != "" {
				out["warning"] = p.PreviewChangedWarning
			}
			if p.PreviewKey != "" && p.PreviewSig != "" {
				var tok string
				if previewChanged {
					if !supportsPreviewToken(name) {
						r.forgetPreviewSig(ctx, p.PreviewKey)
					}
					tok = r.resetPreviewSig(ctx, p.PreviewKey, p.PreviewSig)
				} else {
					sigToStore := p.PreviewSig
					if directCLIYes && p.PreviewAnchorSig != "" {
						sigToStore = p.PreviewAnchorSig
					}
					tok = r.rememberPreviewSig(ctx, p.PreviewKey, sigToStore)
				}
				if tok != "" && supportsPreviewToken(name) {
					if p.OnPreviewIssued != nil {
						if errText, failed := p.OnPreviewIssued(ctx, tok, previewChanged, out); failed {
							r.forgetPreviewToken(ctx, p.PreviewKey, tok)
							return errText, true
						}
					}
					out["preview_token"] = tok
				}
			}
			if p.PreviewTargetKey != "" {
				if p.OnPreviewShown != nil {
					if errText, errFlag := p.OnPreviewShown(p.PreviewTarget); errText != "" {
						return errText, errFlag
					}
				}
				if p.PreviewTarget.hasBinding() {
					r.recordPreviewTarget(p.PreviewTargetSession, p.PreviewTargetKey, p.PreviewTarget)
				} else {
					r.clearPreviewTarget(p.PreviewTargetKey)
				}
			}
			if caller != nil && bind && p.Transition != nil {
				out["confirm_preview"] = signTransitionPreview(p.Transition.Engine.Config.Secret, digest)
			}
			if p.PreviewBinding != "" && !isStatelessConsentSession(ctx) && (transitionID == "" || HasConsentSession(ctx)) {
				id := transitionID
				if id == "" {
					id = newPreviewID()
					out["preview_id"] = id
				}
				if pending, _ := ctx.Value(pendingPreviewBindingKey{}).(*pendingPreviewBinding); pending != nil {
					*pending = pendingPreviewBinding{session: p.PreviewSession, key: p.PreviewBinding, previewID: id, implicit: transitionID != "", verify: p.PreviewVerify}
				} else {
					r.recordPreviewBinding(p.PreviewSession, p.PreviewBinding, id)
				}
			}
			return toJSON(out), true
		}
		if p.PreviewKey != "" {
			r.forgetPreviewToken(ctx, p.PreviewKey, previewToken)
			if hasPriorSig {
				ctx = withConfirmedPreviewSig(ctx, priorSig)
			}
		}
		if context.Cause(ctx) == errDeleteDeadline {
			return errResult(errDeleteDeadline), true
		}
		if _, isDelete := deleteOf(name); isDelete {
			if p.provenProject != "" || len(p.provenNames) > 0 || p.provenParent != "" {
				noteDeletedTarget(ctx, p.provenProject, p.provenNames, p.provenParent)
			}
			if p.provenVisibility != "" {
				noteDeletedTargetScope(ctx, p.provenVisibility, p.provenVPCIDs)
			}
		} else {
			if p.provenProject != "" {
				noteIntentProject(ctx, p.provenProject)
			}
			// Other planners use VPC IDs only to detect conflicts in memory.
			if t.Decl.IntentScope != nil {
				firstVPC := ""
				if len(p.provenVPCIDs) > 0 {
					firstVPC = p.provenVPCIDs[0]
				}
				noteIntentScope(ctx, p.provenVisibility, firstVPC)
			}
		}
		if p.PreviewTargetKey != "" {
			if bound, ok := r.lookupPreviewTarget(p.PreviewTargetKey); ok && bound.hasBinding() {
				ctx = withPreviewTarget(ctx, bound)
			}
		}
		if p.Transition != nil && confirmed {
			ctx = withConfirmAttempted(ctx)
		}
		if tr != nil {
			tr.executed = true
		}
		text, isErr := p.Execute(withDeleteReceiptMode(ctx, t, args, true))
		if isErr && context.Cause(ctx) == errDeleteDeadline && callSent(ctx) {
			text = deleteDeadlineAnswer(name, args, text)
		}
		return text, isErr
	}
}

func declareExternalConsent(schema map[string]any) {
	schema["properties"].(map[string]any)["confirmed"] = confirmedProp()
}

func externalArgs(args map[string]any) map[string]any {
	out := maps.Clone(args)
	if out == nil {
		out = map[string]any{}
	}
	delete(out, "confirmed")
	delete(out, "preview_id")
	return out
}

var previewMACKey = sync.OnceValue(func() []byte {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	return key
})

// externalBinding lives only in memory. JSON orders object keys, preserves
// json.Number, and keeps types distinct. Each component is length-prefixed.
func externalBinding(session string, op *ExternalOp, project, callerFP string, args, current map[string]any, ids []string) (string, error) {
	h := hmac.New(sha256.New, previewMACKey())
	add := func(b []byte) {
		h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(b))))
		h.Write(b)
	}
	for _, s := range []string{session, op.Module, op.Version, op.ManifestSHA256, op.Address, op.Name, project, op.TokenSource, callerFP} {
		add([]byte(s))
	}
	input, err := json.Marshal(externalArgs(args))
	if err != nil {
		return "", err
	}
	add(input)
	state, err := json.Marshal(current)
	if err != nil {
		return "", err
	}
	fingerprint := sha256.Sum256(state)
	add(fingerprint[:])
	for _, id := range ids {
		add([]byte(id))
	}
	return string(h.Sum(nil)), nil
}

func externalIDs(records []intent.Intent) []string {
	ids := make([]string, len(records))
	for i, in := range records {
		ids[i] = in.ID
	}
	slices.Sort(ids)
	return ids
}

// Only labels compiled into the binary can interpolate public arguments.
// Replace placeholders once, so user text never becomes another template.
func embeddedEffects(op *ExternalOp, shown map[string]any) string {
	var pairs []string
	for key, value := range shown {
		if text, ok := value.(string); ok {
			pairs = append(pairs, "{"+key+"}", strconv.Quote(text))
		}
	}
	return strings.NewReplacer(pairs...).Replace(i18n.T(op.EffectsEN, op.EffectsRU))
}

func externalPreview(op *ExternalOp, args, current map[string]any) map[string]any {
	shown := maps.Clone(args)
	for _, k := range op.SecretArgs {
		if _, ok := shown[k]; ok {
			shown[k] = "***"
		}
	}
	cost := i18n.T("Price unknown, the resource may incur charges", "Цена неизвестна, ресурс может быть платным")
	switch op.Cost {
	case "paid":
		cost = i18n.T("Paid operation, price unknown", "Платная операция, цена неизвестна")
	case "free":
		cost = i18n.Tf("Free according to %s", "Бесплатно по тарифу: %s", op.CostSource)
	}
	p := map[string]any{"operation": op.Name, "project_id": args["project_id"], "arguments": shown,
		"module": map[string]any{"name": op.Module, "version": op.Version}, "cost": cost, "effects": i18n.T(op.EffectsEN, op.EffectsRU)}
	if gateway.IsEmbedded(op.Group) {
		p["effects"] = embeddedEffects(op, shown)
		if op.Destructive {
			delete(p, "cost")
		} else {
			p["price_classes"] = []engine.ResourcePrice{{Resource: op.ObjectKind, Class: engine.PricePaidUnpriced, Note: cost}}
		}
	}
	if current != nil {
		p["current"] = current
	}
	if reason := i18n.T(op.NoDeleteReasonEN, op.NoDeleteReasonRU); reason != "" {
		p["no_delete_reason"] = reason
	}
	if op.ProjectProof == "path_only" {
		p["warning"] = i18n.T("The provider does not confirm project ownership", "Принадлежность проекту поставщик не подтверждает")
	}
	return p
}

func (r *Registry) externalPlanner(t Tool) Planner {
	return func(ctx context.Context, args map[string]any) (*Plan, error) {
		op := r.declOf(t.Name).Op
		project := callProject(ctx)
		if !projectscope.IsUUID(project) {
			return nil, clierrors.ProjectRequired()
		}
		if _, ok := r.stateDir(); !ok {
			return nil, errNoStateDir()
		}
		input := externalArgs(args)
		input["project_id"] = project
		if op.TargetArg != "" && stringArg(input, op.TargetArg) == "" {
			return nil, ruleErr(op.TargetArg, nil, i18n.Tf("%s is required", "нужен %s", op.TargetArg))
		}
		preflight, cancel := context.WithTimeout(ctx, 8*time.Second)
		callerFP, err := op.CallerFingerprint(preflight)
		if err != nil || callerFP == "" {
			cancel()
			if err != nil {
				return nil, err
			}
			return nil, clierrors.New(clierrors.CodeConfigInvalid, i18n.T("Missing module identity", "Не удалось определить учётные данные модуля"), "")
		}
		current, err := op.Plan(gateway.WithCaller(preflight, callerFP), deepCloneSchemaMap(input))
		cancel()
		missing := (op.MutationKind == "delete" || op.MutationKind == "update") && clierrors.Reason(err) == clierrors.CodeNotFound
		if err != nil && !missing {
			return nil, err
		}
		cut, running, scanErr := r.externalCalls(ctx, t.Name, input)
		if scanErr != nil {
			return nil, r.intentWriteError(t.Name, scanErr)
		}
		if missing {
			if len(cut) == 0 {
				return nil, err
			}
			return nil, clierrors.New(clierrors.CodeNotFound, i18n.Tf(
				"Object not found or hidden. Earlier receipts remain open. Check access and object state. After verification, use %q on macOS or Linux to close local review of profile receipts.",
				"Объект не найден или скрыт. Прежние квитанции остаются открытыми. Проверьте доступ и состояние объекта. После сверки на macOS или Linux закройте локальный разбор квитанций профиля командой %q.",
				manualReviewCommand("<id>")), "")
		}
		if len(running) > 0 {
			return nil, externalBusy()
		}
		if t.Decl.Embedded && op.Already != nil && current != nil {
			if status := op.Already(current); status != "" {
				return answered(toJSON(map[string]any{"status": status, "id": input[op.TargetArg]}), false), nil
			}
		}
		if err := r.checkWritableForConsent(ctx, t.Name); err != nil {
			return nil, err
		}
		session := consentSession(ctx)
		ids := externalIDs(cut)
		binding, err := externalBinding(session, op, project, callerFP, input, current, ids)
		if err != nil {
			return nil, clierrors.New(clierrors.CodeUsage, i18n.T("Invalid preview data", "Некорректные данные превью"), "")
		}
		preview := externalPreview(op, input, current)
		out := map[string]any{"preview": preview}
		if t.Decl.Embedded {
			out["message"] = preview["effects"]
		}
		if len(cut) > 0 {
			out["interrupted"] = map[string]any{"ids": ids, "tool": t.Name, "calls": len(ids), "read_tool": op.RecoveryRead()}
			out["message"] = i18n.T("The earlier call may have succeeded. Check its outcome before approving another change.", "Предыдущий вызов мог пройти. Проверьте исход перед согласием на ещё одно изменение.")
		}
		return &Plan{Preview: out, PreviewSession: session, PreviewBinding: binding, Execute: func(ctx context.Context) (string, bool) {
			return r.executeExternal(gateway.WithCaller(ctx, callerFP), t, input, ids)
		}}, nil
	}
}

func externalBusy() error {
	return clierrors.New(clierrors.CodeAPIRateLimited, i18n.T("Another call changed the pending records. Request a new preview.", "Другой вызов изменил записи намерений. Запросите новое превью."), "")
}

// Serialize only the local reservation. After Open, the owner lock on
// the new record protects it until the call has returned.
func (r *Registry) executeExternal(ctx context.Context, t Tool, input map[string]any, ids []string) (string, bool) {
	op := t.Decl.Op
	root, _ := r.stateDir()
	holder := ctx
	ctx = httpretry.CountWrites(ctx, func() (bool, error) { return markSent(holder, nil) })
	scope := []string{"external", op.Module, t.Name, callProject(ctx), canonicalExternalTarget(stringArg(input, op.TargetArg))}
	key, _ := json.Marshal(scope)
	lock, err := intent.LockCreate(ctx, intent.Dir(root), string(key))
	if err != nil {
		return errResult(r.intentWriteError(t.Name, err)), true
	}
	cut, running, err := r.externalCalls(ctx, t.Name, input)
	if err != nil || len(running) > 0 || !slices.Equal(ids, externalIDs(cut)) {
		lock.Close()
		if err != nil {
			return errResult(r.intentWriteError(t.Name, err)), true
		}
		return errResult(externalBusy()), true
	}
	// Recheck after waiting for the reservation, before publishing a receipt.
	left, bounded := budgetLeft(ctx)
	deadline, timed := ctx.Deadline()
	if (bounded && left < 30*time.Second) || (timed && time.Until(deadline) < 30*time.Second) || ctx.Err() != nil {
		lock.Close()
		return errResult(context.DeadlineExceeded), true
	}
	// The module checks its slot, catalog and credential before opening
	// a receipt. Keep the reservation until the owner lock takes over.
	var end func(string, ...bool) string
	var openErr error
	returned := false
	defer func() {
		if lock != nil {
			lock.Close()
		}
		if !returned && end != nil {
			end(toJSON(map[string]any{"reason": clierrors.ReasonInterrupted}), true)
		}
	}()
	begin := func() error {
		if lock == nil {
			return externalBusy()
		}
		end, openErr = r.beginIntent(ctx, t.Name, input)
		lock.Close()
		lock = nil
		if openErr == nil {
			progress, _ := progressOf(ctx)
			progress.Step(0, 0, i18n.Tf("Calling %s", "Вызов %s", t.Name))
		}
		return openErr
	}
	// Keep the dispatch budget checked above. The gateway bounds discovery and the write to 22s.
	send, cancel := context.WithTimeout(httpretry.Once(ctx), 30*time.Second)
	defer cancel()
	noteModuleSecrets(op, send)
	text, failed := op.Send(send, input, begin)
	if openErr != nil {
		return errResult(openErr), true
	}
	if end == nil {
		if failed {
			return text, true
		}
		return errResult(clierrors.New(clierrors.CodeAPIError, i18n.T("Missing module write receipt", "Нет отметки об отправке модулю"), "")), true
	}
	// A definite rejection settles only the new attempt. An unknown
	// outcome replaces the earlier receipt while the new owner lock is held.
	sent := callSent(ctx)
	if sent && len(cut) != 0 && (!failed || externalOutcomeUnknown(text)) {
		if err := r.closeExternal(ctx, cut); err != nil {
			config.Warn(i18n.T("Could not close a previous module call. Check the history before retrying.",
				"Не удалось закрыть прежний вызов модуля. Проверьте историю перед повтором."))
		}
	}
	if err := httpretry.WriteRefused(ctx); err != nil {
		text, failed = errResult(r.intentWriteError(t.Name, err)), true
	} else if !failed && !sent {
		text, failed = errResult(clierrors.New(clierrors.CodeAPIError, i18n.T("Missing module write receipt", "Нет отметки об отправке модулю"), "")), true
	}
	returned = true
	return end(text, failed), failed
}

// engineGated is the gate of a tool the engine drives itself (deploy, the
// destroy of the deployment): the Caller of a CLI command asks for consent
// where the engine reaches its gate (Caller.Gate: live), after the checks
// the engine makes first; any other call gates here on confirmed —
// without it, preview answers; with it, execute runs.
func (r *Registry) engineGated(ctx context.Context, name string, args map[string]any,
	live func(context.Context, *Caller) (string, bool), preview, execute func() (string, bool)) (string, bool) {
	if c := liveCaller(ctx); c != nil {
		if _, counted := httpretry.Writes(ctx); !counted {
			holder := ctx
			ctx = httpretry.CountWrites(ctx, func() (bool, error) {
				return markSent(holder, func() []string { return r.partiesOf(holder, name, args) })
			})
		}
		// The engine asks at its own gate: the intent is written on the
		// yes, before the engine writes anything (Caller.ask); a call with
		// confirmed has it from intended already.
		var end func(string, ...bool) string
		prev := c.consent
		prevPre := c.preConsent
		c.preConsent = func() error {
			if confirmed, _ := args["confirmed"].(bool); end != nil || confirmed {
				return nil
			}
			return r.checkIntentDirWritable(name)
		}
		c.consent = func(p *confirm.Preview) error {
			if confirmed, _ := args["confirmed"].(bool); end != nil || confirmed {
				return nil
			}
			// Record the target the engine actually showed under its lock.
			// Use the same identity and settlement rules as an addressed call.
			journalArgs := args
			if p != nil && len(p.TargetArgs) > 0 {
				journalArgs = make(map[string]any, len(args)+len(p.TargetArgs))
				maps.Copy(journalArgs, args)
				for key, value := range p.TargetArgs {
					journalArgs[key] = value
				}
			}
			e, err := r.beginIntent(ctx, name, journalArgs)
			end = e
			return err
		}
		defer func() {
			c.consent = prev
			c.preConsent = prevPre
		}()
		text, isErr := live(ctx, c)
		if err := httpretry.WriteRefused(ctx); err != nil {
			text, isErr = errResult(r.intentWriteError(name, err)), true
		} else if isErr {
			text = r.deleteUncertainAnswer(ctx, name, args, text)
		}
		if end != nil {
			text = end(text, isErr)
		} else if !isErr && !c.DryRun {
			r.settleUnchangedDeploy(ctx, name, args, text)
		}
		return text, isErr
	}
	t, _ := r.Lookup(name)
	if confirmed, _ := args["confirmed"].(bool); !confirmed && NeedsConsent(t, args) {
		return preview()
	}
	return execute()
}

// isDryRun reports whether ctx belongs to a CLI --dry-run preview call.
func isDryRun(ctx context.Context) bool {
	c := callerOf(ctx)
	return c != nil && c.DryRun
}

type deleteReceiptModeKey struct{}

type deleteReceiptMode uint8

const (
	deleteReceiptWritable deleteReceiptMode = iota
	deleteReceiptReadOnly
	deleteReceiptSettleOnly
)

// withDeleteReceiptMode attaches the local delete-receipt mutation policy for
// a gated tool call. Unconfirmed preview calls (CLI --dry-run, CLI without
// --yes, and MCP without confirmed=true) are strictly read-only; CLI --yes
// without --dry-run may settle receipts only when the plan finishes without
// asking for consent (p.Execute == nil).
func withDeleteReceiptMode(ctx context.Context, t Tool, args map[string]any, confirmed bool) context.Context {
	if isDryRun(ctx) {
		return context.WithValue(ctx, deleteReceiptModeKey{}, deleteReceiptReadOnly)
	}
	if !confirmed && NeedsConsent(t, args) {
		if c := callerOf(ctx); c != nil && c.consented() {
			return context.WithValue(ctx, deleteReceiptModeKey{}, deleteReceiptSettleOnly)
		}
		return context.WithValue(ctx, deleteReceiptModeKey{}, deleteReceiptReadOnly)
	}
	return context.WithValue(ctx, deleteReceiptModeKey{}, deleteReceiptWritable)
}

func deleteReceiptModeOf(ctx context.Context) deleteReceiptMode {
	if isDryRun(ctx) {
		return deleteReceiptReadOnly
	}
	mode, _ := ctx.Value(deleteReceiptModeKey{}).(deleteReceiptMode)
	return mode
}

// deleteReceiptReadOnlyInPreview reports whether a delete planner must leave
// local delete receipts and generation files untouched on disk.
func deleteReceiptReadOnlyInPreview(ctx context.Context, settledWithoutPrompt bool) bool {
	switch deleteReceiptModeOf(ctx) {
	case deleteReceiptReadOnly:
		return true
	case deleteReceiptSettleOnly:
		return !settledWithoutPrompt
	default:
		return false
	}
}

// createReceiptReadOnly reports whether an unconfirmed preview call must leave
// local create receipts, locks, and observed/visibility files untouched on disk.
// CLI --dry-run, CLI without --yes, and MCP without confirmed=true are strictly
// read-only; CLI --yes and confirmed=true may acquire create locks and settle
// observed receipts.
func createReceiptReadOnly(ctx context.Context, t Tool, args map[string]any, confirmed bool) bool {
	if isDryRun(ctx) {
		return true
	}
	if !confirmed && NeedsConsent(t, args) {
		if c := callerOf(ctx); c != nil && c.consented() {
			return false
		}
		return true
	}
	return false
}

// intended is the handler of a tool that takes consent, under its intent:
// a call with confirmed=true that needs consent writes it before the
// handler runs — whether the handler gates on a planner (gated) or reads
// confirmed itself — so no consented call reaches the cloud unrecorded.
// One layer for every such tool, set in New (release plan 1.8, (и)).
func (r *Registry) intended(t Tool, next Handler) Handler {
	// External operations open their intent in Plan.Execute, only after
	// the gate has consumed the approval. No built-in retry policy applies.
	if !takesConsent(t) || t.Decl.External {
		return next
	}
	return func(ctx context.Context, args map[string]any) (string, bool) {
		if resolve := t.Decl.ResolveIntentName; resolve != nil && stringArg(args, "name") != "" {
			confirmed, _ := args["confirmed"].(bool)
			var err error
			args, err = resolve(r, ctx, args, confirmed)
			if err != nil {
				return errResult(err), true
			}
		}
		// Network steps also reserve their own target: another stack or
		// a direct create can address it while the outer job is running.
		// Nested destroy isolates its callRecords so it never mutates the
		// outer stack_destroy intent receipt.
		depth, _ := ctx.Value(journalDepthKey{}).(int)
		if depth > 1 {
			if !t.Decl.NetworkCreate {
				if t.Decl.IsolateNestedRecords {
					ctx = context.WithValue(ctx, callRecordsKey{}, &callRecords{})
				}
				return next(ctx, args)
			}
			ctx = context.WithValue(ctx, callRecordsKey{}, &callRecords{})
		}
		// The holder of what the call reads and says of its records: the
		// call of a tool has it (budgeted); a layer called on its own gets
		// its own, so the mark of its first write is heard (markSent).
		if _, ok := ctx.Value(callRecordsKey{}).(*callRecords); !ok {
			ctx = context.WithValue(ctx, callRecordsKey{}, &callRecords{})
		}
		// No directory for the record of the call: no question is asked
		// about a call that would be refused, and none is sent.
		if r.stateDirUndeclared() {
			return errResult(errNoStateDir()), true
		}
		token, supplied := args["retry_confirmation"].(string)
		if supplied {
			args = maps.Clone(args)
			delete(args, "retry_confirmation")
		}
		confirmed, _ := args["confirmed"].(bool)
		if confirmed {
			ctx = withConfirmAttempted(ctx)
		}
		dryRun := !confirmed && isDryRun(ctx)
		readOnlyPreview := t.Decl.NetworkCreate && createReceiptReadOnly(ctx, t, args, confirmed)
		if readOnlyPreview {
			if own, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && own != nil {
				own.readOnlyPreview = true
			}
		}
		var decision string
		var guarded bool
		var reservation *networkReservation
		if t.Decl.ReserveTarget != nil && !dryRun {
			resCtx, release, err := t.Decl.ReserveTarget(ctx, r, t, args)
			if err != nil {
				return errResult(err), true
			}
			if release != nil {
				defer release()
			}
			if resCtx != nil {
				ctx = resCtx
			}
		}
		if t.Decl.NetworkCreate && r.newEngine != nil {
			if readOnlyPreview {
				ro, err := r.reserveNetworkReadOnly(ctx, t.Name, args, dryRun)
				if err != nil {
					return r.networkPreflightError(ctx, t.Name, args, err), true
				}
				if ro != nil {
					reservation = ro
					defer reservation.release()
					decision = reservation.review(ctx, r, args, token, confirmed, next)
					guarded = true
				}
			} else {
				var err error
				reservation, err = r.reserveNetwork(ctx, t.Name, args)
				if err != nil {
					return r.networkPreflightError(ctx, t.Name, args, err), true
				}
				defer reservation.release()
				decision = reservation.review(ctx, r, args, token, confirmed, next)
				guarded = true
			}
		} else if !dryRun {
			decision, guarded = r.retryByID(ctx, t, args, token, confirmed, next)
		}
		if decision != "" {
			return decision, reservation == nil || answerStatus(decision) != "waiting"
		}
		// The same create before was taken and goes on: its progress is
		// read, with or without consent, and no second create is sent.
		reserveMade := reservation == nil && confirmed && NeedsConsent(t, args) && reservedMadeCreate(t.Name) && r.newEngine != nil
		if reservation == nil && !reserveMade && !dryRun {
			if text, isErr, ok := r.repeatOfMade(ctx, t.Name, args); ok {
				return text, isErr
			}
		}
		if !confirmed || !NeedsConsent(t, args) {
			text, isErr := next(ctx, args)
			if answerStatus(text) == "confirmation_required" {
				if err := r.checkWritableForConsent(ctx, t.Name); err != nil {
					return errResult(err), true
				}
			}
			if !dryRun {
				text = r.settleHeld(ctx, t.Name, args, text, isErr)
				if !isErr {
					text = r.settleConfirmedDelete(ctx, t.Name, args, text)
				}
				if !guarded {
					text = r.questionNamesTheCut(ctx, t.Name, args, text)
				}
			}
			return r.namedKept(ctx, t.Name, args, text), isErr
		}
		// The writes of the call are counted, the first marked in its
		// record before it goes out: a call cut before it sent one changed
		// nothing («Риск», conclusion 187, У2).
		holder := ctx
		ctx = httpretry.CountWrites(ctx, func() (bool, error) {
			marked, err := markSent(holder, func() []string { return r.partiesOf(holder, t.Name, args) })
			if marked && err == nil && depth > 1 {
				err = httpretry.NoteWrite(holder)
			}
			if marked && err == nil && reservation != nil {
				// Readers can now open the durable sent record under the target lock.
				reservation.sent()
			}
			return marked, err
		})
		// The resource the call names cannot be read: nothing is sent,
		// and no record is written by the spelling — a cut call of the
		// same resource spelled another way would not be found («Риск»,
		// conclusion 177, В1).
		if _, _, err := r.resourceOf(ctx, t.Name, args); err != nil {
			return errResult(err), true
		}
		if !guarded {
			if text, asked := r.askAgainAfterACut(ctx, t.Name, args, func(ctx context.Context) (string, bool) {
				return next(ctx, withoutConsent(args))
			}); asked {
				return text, true
			}
		}
		var madeLock *os.File
		var madeScope string
		if reserveMade {
			var earlyText string
			var earlyErr, stop bool
			madeLock, madeScope, earlyText, earlyErr, stop = r.reserveMadeCreate(ctx, t.Name, args)
			if stop {
				return earlyText, earlyErr
			}
			if madeLock == nil {
				if text, isErr, ok := r.repeatOfMade(ctx, t.Name, args); ok {
					return text, isErr
				}
			}
		}
		// The operation of this call goes on under its held record: a
		// repeat with consent is a step of it, not a new call — a new
		// record would take the place of the first and move the start
		// the limit of the repeats counts from («Риск», conclusion 177,
		// У7).
		var end func(string, ...bool) string
		if held, goesOn := r.goesOn(ctx, t.Name, args); goesOn {
			if madeLock != nil {
				_ = madeLock.Close()
				madeLock = nil
			}
			if own, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && own != nil {
				own.held, own.hasHeld = held, true
			}
			end = func(answer string, _ ...bool) string {
				cur := held
				if own, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && own != nil && own.hasHeld && own.held.ID == held.ID {
					cur = own.held
				}
				cutSendOf(ctx, cur, answer)
				return answer
			}
		} else {
			var err error
			intentCtx := ctx
			if madeScope != "" {
				intentCtx = context.WithValue(ctx, madeCreateScopeKey{}, madeScope)
			}
			end, err = r.beginIntent(intentCtx, t.Name, args)
			if madeLock != nil {
				_ = madeLock.Close()
				madeLock = nil
			}
			if err != nil {
				return errResult(err), true
			}
		}
		// A handler that panics does not return: the server recovers it,
		// and the record would read as a call still going on (InFlight)
		// for the life of the server. It ends with its outcome unknown
		// («Риск», conclusion 401, У1).
		returned := false
		defer func() {
			if !returned {
				_ = end(toJSON(map[string]any{"status": "error", "reason": clierrors.ReasonInterrupted,
					"error": i18n.T("the call stopped before it returned", "вызов остановился, не вернувшись")}), true)
			}
		}()
		text, isErr := next(ctx, args)
		returned = true
		// The mark of the first write could not be written: nothing went
		// out, and the call says that, not the handler's error of a request
		// that never left.
		if err := httpretry.WriteRefused(ctx); err != nil {
			text, isErr = errResult(r.intentWriteError(t.Name, err)), true
		} else if isErr {
			text = r.deleteUncertainAnswer(ctx, t.Name, args, text)
		}
		text = end(text, isErr)
		// A held record the call names by another argument than its step
		// (a name, where the record has the id).
		text = r.settleHeld(ctx, t.Name, args, text, isErr)
		return r.namedKept(ctx, t.Name, args, text), isErr
	}
}

// withoutConsent is the same call without the consent it was given: the
// question it answers is the preview of what the call would do.
func withoutConsent(args map[string]any) map[string]any {
	out := maps.Clone(args)
	delete(out, "confirmed")
	delete(out, "preview_id")
	delete(out, "preview_token")
	return out
}

// nextSameCall puts into answer the same call as its next step (nextStep)
// — without the consent this call was given. The step is a wait: it reads
// the resource and sends nothing, so it needs no consent; and consent
// carried into next_args would let an agent that follows them send the
// change again with no question, once the resource is back where the
// change started (a start that fell back between two calls: R-85; «Риск»,
// conclusion 123, К1; the audit of the reference vm_start). The one place
// a next step is made of the arguments of the call: a new operation names
// its next step through it, not through a copy of args.
func nextSameCall(answer map[string]any, tool string, args map[string]any) {
	next := maps.Clone(args)
	delete(next, "confirmed")
	delete(next, "preview_id")
	delete(next, "preview_token")
	nextStep(answer, tool, next)
}

// ReserveTarget shares a lock across all mutations of this resource.
// It is owned by send, never by markSent (which runs before the response).
func (x *TransitionBinding) ReserveTarget(ctx context.Context, r *Registry, project, id string) (func(), error) {
	if !confirmAttempted(ctx) || isDryRun(ctx) {
		return nil, invalidTransition()
	}
	root, ok := r.stateDir()
	if !ok {
		return nil, errNoStateDir()
	}
	scope := string(transitionHash("resource", x.Kind, project, id))
	lock, err := intent.LockCreate(ctx, intent.Dir(root), scope)
	if err == context.Canceled || err == context.DeadlineExceeded {
		message := i18n.T("Timed out waiting for another call to finish changing this resource.", "Истекло время ожидания. Ресурс меняет другой вызов.")
		if err == context.Canceled {
			message = i18n.T("Stopped waiting for another call to finish changing this resource.", "Ожидание отменено. Ресурс меняет другой вызов.")
		}
		return nil, clierrors.Wrap(clierrors.CodeServerBusy, message, "", err)
	}
	if err != nil {
		return nil, clierrors.Wrap(clierrors.CodeConfigInvalid, i18n.T("Cannot lock the resource.", "Не удалось заблокировать ресурс."), "", err)
	}
	return func() { _ = lock.Close() }, nil
}

const transitionTTL = 15 * time.Minute

func transitionMAC(secret string, payload []byte) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("evo/cli-preview-v1\x00"))
	mac.Write(payload)
	return mac.Sum(nil)
}

func signTransitionPreview(secret string, digest []byte) string {
	if secret == "" || len(digest) != sha256.Size {
		return ""
	}
	payload := binary.BigEndian.AppendUint64(nil, uint64(clock.Now().Add(transitionTTL).UnixNano()))
	payload = append(payload, digest...)
	return base64.RawURLEncoding.EncodeToString(append(payload, transitionMAC(secret, payload)...))
}

func verifyTransitionPreview(secret string, digest []byte, token string) previewIssue {
	const n = 8 + sha256.Size
	enc := base64.RawURLEncoding.Strict()
	if secret == "" || len(token) != enc.EncodedLen(n+sha256.Size) {
		return invalidStamp
	}
	b, err := enc.DecodeString(token)
	if err != nil || len(b) != n+sha256.Size || !hmac.Equal(b[n:], transitionMAC(secret, b[:n])) {
		return invalidStamp
	}
	exp := time.Unix(0, int64(binary.BigEndian.Uint64(b)))
	if clock.Now().After(exp) {
		return expiredPreview
	}
	if !hmac.Equal(digest, b[8:n]) {
		return changedRequest
	}
	return previewOK
}

// bindCreate materializes lazy pricing once per call. Only the HMAC and
// the opaque one-use ID survive the call, never the arguments or secrets.
func (p *Plan) bindCreate(ctx context.Context, session, name string, args map[string]any) error {
	if p.PreviewOf != nil {
		preview, err := p.PreviewOf(ctx)
		if err != nil {
			return err
		}
		p.Preview, p.PreviewOf = preview, nil
	}
	project := projectscope.Canonical(p.createProject)
	if project == "" {
		return clierrors.ProjectRequired()
	}
	payload := []any{"create", session, name, project, args, p.Preview, p.createRequest, p.PreviewSig}
	mac := hmac.New(sha256.New, previewMACKey())
	if err := json.NewEncoder(mac).Encode(payload); err != nil {
		return clierrors.New(clierrors.CodeUsage, i18n.T("Invalid preview data", "Некорректные данные превью"), "")
	}
	p.PreviewBinding = string(mac.Sum(nil))
	p.PreviewSession = session
	return nil
}

func previewResponse(ctx context.Context, p *Plan, confirmed bool) (map[string]any, error) {
	preview := p.Preview
	if p.PreviewOf != nil {
		var err error
		if preview, err = p.PreviewOf(ctx); err != nil {
			return nil, err
		}
	}
	out := map[string]any{"status": "confirmation_required"}
	for k, v := range preview {
		out[k] = v
	}
	if (confirmed || confirmAttempted(ctx)) && p.PreviewBinding != "" && isStatelessConsentSession(ctx) {
		guidance := i18n.T(
			"Stateless HTTP mode cannot bind preview consent across requests: call initialize first and send the Mcp-Session-Id header on both preview and confirmed calls.",
			"Режим stateless HTTP не сохраняет привязку согласия между запросами: сначала выполните initialize и передавайте заголовок Mcp-Session-Id в запросах превью и подтверждения.",
		)
		out["hint"] = guidance
		if msg, _ := out["message"].(string); msg != "" {
			out["message"] = msg + " " + guidance
		} else {
			out["message"] = guidance
		}
	}
	return out, nil
}

type pendingPreviewBinding struct {
	session   string
	key       string
	previewID string
	implicit  bool
	verify    func(finalPreview map[string]any) bool
}

type pendingPreviewBindingKey struct{}

// commitPreviewBinding records a preview binding only after outer preview
// decorators (such as namedProject) finish and still return a valid
// confirmation_required preview carrying the issued preview_id.
func (r *Registry) commitPreviewBinding(next Handler) Handler {
	return func(ctx context.Context, args map[string]any) (string, bool) {
		pending := &pendingPreviewBinding{}
		text, isErr := next(context.WithValue(ctx, pendingPreviewBindingKey{}, pending), args)
		if pending.key == "" || pending.previewID == "" || isStatelessConsentSession(ctx) {
			return text, isErr
		}
		var m map[string]any
		if json.Unmarshal([]byte(text), &m) != nil || m["status"] != "confirmation_required" {
			return text, isErr
		}
		if gotID, _ := m["preview_id"].(string); !pending.implicit && gotID != pending.previewID {
			return text, isErr
		}
		if pending.verify != nil && !pending.verify(m) {
			return text, isErr
		}
		r.recordPreviewBinding(pending.session, pending.key, pending.previewID)
		return text, isErr
	}
}

func newPreviewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	// Format as RFC 4122 version 4 UUID so strict format="uuid" checks accept it.
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func declarePreviewID(t Tool) {
	props := t.InputSchema["properties"].(map[string]any)
	if t.Decl.BindsPreview() || t.Decl.External {
		props["preview_id"] = uuidProp("From the approved preview")
		return
	}
	props["preview_id"] = uuidProp("One-use preview_id returned by confirmation_required. Supply with confirmed=true only after the person approves this preview.")
}

const (
	previewBindingTTL     = 30 * time.Minute
	previewBindingMaxSize = 4096
)

type consentSessionKey struct{}
type consentSessionStatelessKey struct{}
type confirmAttemptedKey struct{}
type previewTarget struct {
	VMID           string
	FloatingIPID   string
	AllowCreateFIP *bool
	PlanDigest     string
	RequireDiskPin bool
}

func (t previewTarget) hasBinding() bool {
	return t.VMID != "" || t.PlanDigest != ""
}

type previewTargetKey struct{}

func withPreviewTarget(ctx context.Context, target previewTarget) context.Context {
	return context.WithValue(ctx, previewTargetKey{}, clonePreviewTarget(target))
}

func previewTargetFrom(ctx context.Context) (previewTarget, bool) {
	v, ok := ctx.Value(previewTargetKey{}).(previewTarget)
	if !ok || !v.hasBinding() {
		return previewTarget{}, false
	}
	return clonePreviewTarget(v), true
}

func clonePreviewTarget(t previewTarget) previewTarget {
	if t.AllowCreateFIP != nil {
		v := *t.AllowCreateFIP
		t.AllowCreateFIP = &v
	}
	return t
}

func withConfirmAttempted(ctx context.Context) context.Context {
	return context.WithValue(ctx, confirmAttemptedKey{}, true)
}

func confirmAttempted(ctx context.Context) bool {
	v, _ := ctx.Value(confirmAttemptedKey{}).(bool)
	return v
}

// WithConsentSession binds tool calls under ctx to session so a preview-bound
// tool only accepts confirmed=true for a preview shown in the same session.
func WithConsentSession(ctx context.Context, session string) context.Context {
	return context.WithValue(ctx, consentSessionKey{}, session)
}

// WithStatelessConsentSession binds ctx to a fresh ephemeral session and marks
// it stateless so preview-bound tools keep isolation while guiding clients to
// call initialize and send Mcp-Session-Id.
func WithStatelessConsentSession(ctx context.Context, prefix string) context.Context {
	ctx = WithConsentSession(ctx, NewEphemeralConsentSession(prefix))
	return context.WithValue(ctx, consentSessionStatelessKey{}, true)
}

func isStatelessConsentSession(ctx context.Context) bool {
	v, _ := ctx.Value(consentSessionStatelessKey{}).(bool)
	return v
}

// HasConsentSession reports whether ctx already carries a consent session.
func HasConsentSession(ctx context.Context) bool {
	s, _ := ctx.Value(consentSessionKey{}).(string)
	return s != ""
}

// NewEphemeralConsentSession returns a fresh non-guessable session id with the
// given prefix (used for one CLI invocation or one stateless HTTP call).
func NewEphemeralConsentSession(prefix string) string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return prefix + ":" + hex.EncodeToString(b[:])
}

func consentSession(ctx context.Context) string {
	if s, ok := ctx.Value(consentSessionKey{}).(string); ok && s != "" {
		return s
	}
	return "direct"
}

type previewBindingEntry struct {
	session string
	binding string
	expires time.Time
}

type previewTargetEntry struct {
	session string
	target  previewTarget
	expires time.Time
}

type snapshotApproval struct {
	previewBindingEntry
	resource [sha256.Size]byte
}

type previewBindings struct {
	snapshots map[string]snapshotApproval
	mu        sync.Mutex
	entries   map[string]previewBindingEntry // keyed by one-use preview_id
	targets   map[string]previewTargetEntry  // keyed by session-scoped continuation key
}

func (b *previewBindings) pruneLocked(now time.Time) {
	for id, e := range b.entries {
		if !e.expires.After(now) {
			delete(b.entries, id)
		}
	}
	if len(b.entries) < previewBindingMaxSize {
		return
	}
	var oldestID string
	var oldestExp time.Time
	for id, e := range b.entries {
		if oldestID == "" || e.expires.Before(oldestExp) {
			oldestID, oldestExp = id, e.expires
		}
	}
	if oldestID != "" {
		delete(b.entries, oldestID)
	}
}

func (r *Registry) recordPreviewBinding(session, key, previewID string) {
	if key == "" || previewID == "" {
		return
	}
	r.previews.mu.Lock()
	defer r.previews.mu.Unlock()
	now := clock.Now()
	if r.previews.entries == nil {
		r.previews.entries = map[string]previewBindingEntry{}
	}
	// Replace any older unspent preview for the same (session, transition) binding.
	for id, e := range r.previews.entries {
		if e.session == session && e.binding == key {
			delete(r.previews.entries, id)
		}
	}
	r.previews.pruneLocked(now)
	r.previews.entries[previewID] = previewBindingEntry{
		session: session,
		binding: key,
		expires: now.Add(previewBindingTTL),
	}
}

func (r *Registry) hasPreviewBinding(key, previewID string) bool {
	if key == "" || previewID == "" {
		return false
	}
	r.previews.mu.Lock()
	defer r.previews.mu.Unlock()
	now := clock.Now()
	e, ok := r.previews.entries[previewID]
	if !ok {
		return false
	}
	if !e.expires.After(now) {
		delete(r.previews.entries, previewID)
		return false
	}
	return e.binding == key
}

// A direct resize has no mandatory token, so absence authorizes old
// clients. Never prune an outstanding snapshot into that state. Keep
// bounded hashes until confirmation, replacement or session close. At
// capacity refuse new previews instead of evicting an existing guard.
func (r *Registry) checkSnapshot(session, id, key string, resource [sha256.Size]byte, confirmed bool) (previewIssue, error) {
	b := &r.previews
	b.mu.Lock()
	defer b.mu.Unlock()
	prior, seen := b.snapshots[id]
	now := clock.Now()
	issue := previewOK
	if confirmed {
		if !seen {
			return previewOK, nil
		}
		switch {
		case !prior.expires.After(now):
			issue = expiredPreview
		case prior.resource != resource:
			issue = changedResource
		case prior.binding != key:
			issue = changedRequest
		default:
			delete(b.snapshots, id)
			return previewOK, nil
		}
	}
	if !seen && len(b.snapshots) >= previewBindingMaxSize {
		return previewOK, clierrors.New(clierrors.CodeServerBusy, i18n.T("Too many pending resource previews.", "Слишком много неподтверждённых превью ресурсов."), i18n.T("Finish a pending request or close its session.", "Завершите ожидающий запрос или закройте его сессию."))
	}
	if b.snapshots == nil {
		b.snapshots = make(map[string]snapshotApproval)
	}
	b.snapshots[id] = snapshotApproval{previewBindingEntry: previewBindingEntry{session: session, binding: key, expires: now.Add(previewBindingTTL)}, resource: resource}
	return issue, nil
}

func (r *Registry) consumePreviewBinding(key, previewID string) bool {
	if key == "" || previewID == "" {
		return false
	}
	r.previews.mu.Lock()
	defer r.previews.mu.Unlock()
	now := clock.Now()
	e, ok := r.previews.entries[previewID]
	if !ok {
		return false
	}
	if !e.expires.After(now) {
		delete(r.previews.entries, previewID)
		return false
	}
	if e.binding != key {
		return false
	}
	delete(r.previews.entries, previewID)
	return true
}

func (b *previewBindings) pruneTargetsLocked(now time.Time) {
	for k, e := range b.targets {
		if !e.expires.After(now) {
			delete(b.targets, k)
		}
	}
	if len(b.targets) < previewBindingMaxSize {
		return
	}
	var oldestKey string
	var oldestExp time.Time
	for k, e := range b.targets {
		if oldestKey == "" || e.expires.Before(oldestExp) {
			oldestKey, oldestExp = k, e.expires
		}
	}
	if oldestKey != "" {
		delete(b.targets, oldestKey)
	}
}

func (r *Registry) recordPreviewTarget(session, key string, target previewTarget) {
	if key == "" || !target.hasBinding() {
		return
	}
	r.previews.mu.Lock()
	defer r.previews.mu.Unlock()
	now := clock.Now()
	if r.previews.targets == nil {
		r.previews.targets = map[string]previewTargetEntry{}
	}
	r.previews.pruneTargetsLocked(now)
	r.previews.targets[key] = previewTargetEntry{
		session: session,
		target:  clonePreviewTarget(target),
		expires: now.Add(previewBindingTTL),
	}
}

func (r *Registry) lookupPreviewTarget(key string) (previewTarget, bool) {
	if key == "" {
		return previewTarget{}, false
	}
	r.previews.mu.Lock()
	defer r.previews.mu.Unlock()
	now := clock.Now()
	e, ok := r.previews.targets[key]
	if !ok {
		return previewTarget{}, false
	}
	if !e.expires.After(now) {
		delete(r.previews.targets, key)
		return previewTarget{}, false
	}
	return clonePreviewTarget(e.target), true
}

func (r *Registry) clearPreviewTarget(key string) {
	if key == "" {
		return
	}
	r.previews.mu.Lock()
	defer r.previews.mu.Unlock()
	delete(r.previews.targets, key)
}

// DropConsentSession drops all preview bindings recorded for session (for
// example when an MCP HTTP session is closed or evicted).
func (r *Registry) DropConsentSession(session string) {
	if session == "" {
		return
	}
	r.previews.mu.Lock()
	defer r.previews.mu.Unlock()
	for k, e := range r.previews.snapshots {
		if e.session == session {
			delete(r.previews.snapshots, k)
		}
	}
	for k, e := range r.previews.entries {
		if e.session == session {
			delete(r.previews.entries, k)
		}
	}
	for k, e := range r.previews.targets {
		if e.session == session {
			delete(r.previews.targets, k)
		}
	}
}

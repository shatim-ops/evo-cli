// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// retryDecisions holds outstanding decisions on this server. A new process
// must ask again. Two copies of the same confirmation cannot spend it twice.
type retryDecisions struct {
	mu      sync.Mutex
	pending map[[32]byte]retryDecision
}

type retryDecision struct {
	token   string
	expires time.Time
	inUse   bool
}

func (d *retryDecisions) pruneLocked(now time.Time) {
	for key, old := range d.pending {
		if !old.inUse && !old.expires.After(now) {
			delete(d.pending, key)
		}
	}
}

func (d *retryDecisions) decide(binding [32]byte, token string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := clock.Now()
	d.pruneLocked(now)
	if old, ok := d.pending[binding]; ok {
		if !old.inUse && old.token == token {
			delete(d.pending, binding)
			return "", true
		}
		return old.token, false
	}
	return d.issueLocked(binding, now), false
}

// claim reserves an existing unexpired decision until the write is durably
// marked (commit) or the attempt aborts before sending (unclaim).
func (d *retryDecisions) claim(binding [32]byte, token string) bool {
	if token == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := clock.Now()
	d.pruneLocked(now)
	old, ok := d.pending[binding]
	if !ok || old.inUse || old.token != token {
		return false
	}
	old.inUse = true
	d.pending[binding] = old
	return true
}

func (d *retryDecisions) commit(binding [32]byte, token string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if old, ok := d.pending[binding]; ok && old.token == token {
		delete(d.pending, binding)
	}
}

func (d *retryDecisions) unclaim(binding [32]byte, token string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if old, ok := d.pending[binding]; ok && old.token == token && old.inUse {
		old.inUse = false
		d.pending[binding] = old
	}
}

func (d *retryDecisions) issue(binding [32]byte) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := clock.Now()
	d.pruneLocked(now)
	if old, ok := d.pending[binding]; ok && !old.inUse {
		return old.token
	}
	return d.issueLocked(binding, now)
}

func (d *retryDecisions) issueLocked(binding [32]byte, now time.Time) string {
	if d.pending == nil {
		d.pending = make(map[[32]byte]retryDecision)
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	fresh := hex.EncodeToString(nonce[:])
	d.pending[binding] = retryDecision{token: fresh, expires: now.Add(30 * time.Minute)}
	return fresh
}

func safeRetryStop(going bool) string {
	if going {
		return toJSON(map[string]any{"status": "confirmation_required", "reason": clierrors.CodeConfirmationRequired, "going_on": true,
			"message": i18n.T("An earlier operation may still be running. Check the admitted resource before requesting another change.", "Предыдущая операция ещё может выполняться. Проверьте ресурс перед новым изменением.")})
	}
	return toJSON(map[string]any{"status": "confirmation_required", "reason": clierrors.CodeConfirmationRequired, "interrupted": true,
		"message": i18n.T("The previous operation cannot be attributed to this key. Ask the server operator to check its outcome before requesting another change.", "Не удалось связать предыдущую операцию с этим ключом. Попросите оператора проверить её исход перед новым изменением.")})
}

// retryByID consults projectless records solely for an already admitted
// target. The records stay local and untouched. Issuing the question does
// not authorize a write, and a late duplicate carries no fresh decision.
func (r *Registry) retryByID(ctx context.Context, t Tool, args map[string]any, token string, confirmed bool, preview Handler) (answer string, guarded bool) {
	// A continuation can still reserve a public address. Provision checks
	// its own receipts under the target lock, including on continuations.
	if listsCreatedVM(t.Name) && t.Decl.RetryReview == nil || t.Decl.RepeatCard == kindDisk {
		if root, ok := r.stateDir(); ok {
			pending, err := intent.PendingForCheckedReadOnly(intent.Dir(root), r.admitRecordProject)
			if err != nil {
				return errResult(clierrors.Wrap(clierrors.CodeConfigInvalid,
					i18n.T("Could not check previous creation receipts. Nothing was sent.", "Не удалось проверить предыдущие квитанции создания. Ничего не отправлено."),
					i18n.T("Check .evo/intents for unreadable or damaged files and run evo doctor.", "Проверьте права и целостность файлов в .evo/intents и запустите evo doctor."), err)), true
			}
			if own, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && own != nil {
				own.root, own.pending, own.read = root, pending, true
			}
		}
	}
	if t.Decl.RetryReview != nil {
		return t.Decl.RetryReview(ctx, r, t, args, token, confirmed, preview), true
	}
	proven, hasTarget := targetOfCall(ctx, t.Name)
	if !r.projectBound || !hasTarget {
		if token != "" {
			return safeRetryStop(false), false
		}
		return "", false
	}
	root, ok := r.stateDir()
	if !ok {
		return "", false
	}
	name, target, err := r.resourceOf(ctx, t.Name, args)
	if err != nil {
		return errResult(err), true
	}
	changesEachTime := everySendIsAChange[t.Name].read != ""
	if !proven.matches(target) {
		if changesEachTime {
			return safeRetryStop(false), true
		}
		return "", false
	}
	eng, err := r.engineOfProjectCall(ctx, args)
	if err != nil || eng == nil {
		return safeRetryStop(false), true
	}
	cur, fingerprint := eng.Maker(), makerFingerprint(eng)
	var sources []string
	for _, dir := range intent.Dirs(root) {
		for _, in := range intent.LegacyCalls(dir, t.Name, name, target) {
			if !changesEachTime && !in.Held && !in.InFlight() {
				continue
			}
			if (in.Counts && !in.Sent && !in.Held && !in.InFlight()) || in.DifferentMaker(cur, fingerprint) {
				continue
			}
			if !in.SameMaker(cur, fingerprint) || !slices.Equal(in.Parties, r.partiesOf(ctx, t.Name, args)) {
				return safeRetryStop(false), true
			}
			if in.InFlight() || in.Held {
				return safeRetryStop(true), true
			}
			sources = append(sources, in.Dir+"\x00"+in.ID)
		}
	}
	// An allowed historical record may also predate precise key identities.
	// An ambiguous match cannot authorize an additional send or continuation.
	for _, in := range r.pendingIn(ctx, root) {
		if projectscope.Canonical(in.ProjectID) != callProject(ctx) || in.Tool != t.Name || in.Name != name || in.Target != target {
			continue
		}
		if (changesEachTime || in.Held || in.InFlight()) && !in.SameMaker(cur, fingerprint) && !in.DifferentMaker(cur, fingerprint) {
			return safeRetryStop(false), true
		}
	}
	if !changesEachTime {
		return "", false
	}
	if going := r.callsGoingOn(ctx, t.Name, args); len(going) > 0 {
		return goingOnAnswer(ctx, t.Name, going), true
	}
	for _, in := range r.cutCalls(ctx, t.Name, args) {
		sources = append(sources, in.Dir+"\x00"+in.ID)
	}
	if len(sources) == 0 {
		if token != "" {
			// A stale token never authorizes an ordinary new call.
			return safeRetryStop(false), true
		}
		return "", true
	}
	if !confirmed {
		token = ""
	}
	next, authorized := r.retryDecision(callProject(ctx), fingerprint, t.Name, name, target, r.canonArgs(t.Name, args), sources, token)
	if authorized {
		return "", true
	}
	if err := r.checkWritableForConsent(ctx, t.Name); err != nil {
		return errResult(err), true
	}

	out := map[string]any{"status": "confirmation_required"}
	if text, _ := preview(ctx, withoutConsent(args)); answerStatus(text) == "confirmation_required" {
		_ = json.Unmarshal([]byte(text), &out)
	}
	readTool := everySendIsAChange[t.Name].read
	out["interrupted"] = map[string]any{"read_tool": readTool, "retry_confirmation": next}
	out["message"] = i18n.Tf(
		"The earlier request may have taken effect. Check the resource with %s, ask the person whether to send one additional change, and proceed with the supplied retry_confirmation only after their explicit yes.",
		"Предыдущий запрос мог сработать. Проверьте ресурс через %s, спросите человека, отправлять ли ещё одно изменение, и продолжайте с выданным retry_confirmation только после его явного «да».",
		readTool,
	)
	return toJSON(out), true
}

func retryDecisionBinding(project, fingerprint, tool, name, target string, canon []byte, sources []string) [32]byte {
	sorted := slices.Clone(sources)
	sort.Strings(sorted)
	data, _ := json.Marshal([]any{project, fingerprint, tool, name, target, canon, sorted})
	return sha256.Sum256(data)
}

func (r *Registry) retryDecision(project, fingerprint, tool, name, target string, canon []byte, sources []string, token string) (string, bool) {
	return r.retries.decide(retryDecisionBinding(project, fingerprint, tool, name, target, canon, sources), token)
}

func declareRetryConfirmation(t Tool) {
	props := t.InputSchema["properties"].(map[string]any)
	props["retry_confirmation"] = map[string]any{"type": "string", "minLength": 1, "description": "One-use; explicit person approval."}
}

// Install the hook after initialization. Reading the list of a cut call
// requires the completed declarations, including this hook.
var reviewDiskRetryImpl func(context.Context, *Registry, Tool, map[string]any, string, bool, Handler) string

func init() { reviewDiskRetryImpl = reviewDiskRetry }

func diskRetryReview(ctx context.Context, r *Registry, t Tool, args map[string]any, token string, confirmed bool, preview Handler) string {
	return reviewDiskRetryImpl(ctx, r, t, args, token, confirmed, preview)
}

// The first question leaves the original receipt intact. A decision is bound
// to this key, project, exact arguments and the set of unresolved sends.
func reviewDiskRetry(ctx context.Context, r *Registry, t Tool, args map[string]any, token string, confirmed bool, preview Handler) string {
	if going := r.callsGoingOn(ctx, t.Name, args); len(going) > 0 {
		return goingOnAnswer(ctx, t.Name, going)
	}
	mine := r.cutCalls(ctx, t.Name, args)
	if len(mine) == 0 {
		if token != "" && r.createHasProject(ctx, args) {
			return safeRetryStop(false)
		}
		return ""
	}
	eng, err := r.engineOfProjectCall(ctx, args)
	if err != nil || eng == nil {
		return safeRetryStop(false)
	}
	if err := r.checkWritableForConsent(ctx, t.Name); err != nil {
		return errResult(err)
	}
	sources := make([]string, 0, len(mine))
	for _, in := range mine {
		sources = append(sources, in.Dir+"\x00"+in.ID)
	}
	project := projectscope.Canonical(firstNonEmptyStr(callProject(ctx), stringArg(args, "project_id"), eng.Config.ProjectID))
	binding := retryDecisionBinding(project, makerFingerprint(eng), t.Name, nameArg(args), "", r.canonArgs(t.Name, args), sources)
	if confirmed && r.retries.claim(binding, token) {
		// Let the ordinary settlement path match the original arguments
		// and record the disk ID. Approval alone proves no outcome.
		r.retries.commit(binding, token)
		return ""
	}
	text, _ := preview(ctx, withoutConsent(args))
	var out map[string]any
	if json.Unmarshal([]byte(text), &out) != nil || out == nil {
		return errResult(clierrors.New(clierrors.CodeAPIError, i18n.T("Could not verify the disk creation preview. Nothing was sent.",
			"Не удалось проверить план создания диска. Ничего не отправлено."), ""))
	}
	if out["status"] != "confirmation_required" {
		// Preserve the planner's refusal, including an incomplete disk
		// list. No new approval can override a failed prerequisite.
		out["interrupted"] = map[string]any{"read_tool": t.Decl.Created.list, "blocked": true}
		return toJSON(out)
	}
	warning, interrupted := cutCallWarning(ctx, t.Name, mine)
	interrupted["retry_confirmation"] = r.retries.issue(binding)
	if callerOf(ctx) == nil {
		warning += i18n.T(" Pass retry_confirmation only with that approval.", " Передавайте retry_confirmation только после этого согласия.")
	}
	if msg := stringArg(out, "message"); msg != "" {
		warning += " " + msg
	}
	out["reason"], out["message"], out["interrupted"] = clierrors.CodeConfirmationRequired, warning, interrupted
	return toJSON(out)
}

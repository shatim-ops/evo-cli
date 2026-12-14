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
}

func (d *retryDecisions) decide(binding [32]byte, token string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := clock.Now()
	for key, old := range d.pending {
		if !old.expires.After(now) {
			delete(d.pending, key)
		}
	}
	if old, ok := d.pending[binding]; ok {
		if old.token == token {
			delete(d.pending, binding)
			return "", true
		}
		return old.token, false
	}
	if d.pending == nil {
		d.pending = make(map[[32]byte]retryDecision)
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	fresh := hex.EncodeToString(nonce[:])
	d.pending[binding] = retryDecision{fresh, now.Add(30 * time.Minute)}
	return fresh, false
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
		return goingOnAnswer(t.Name, going), true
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

func (r *Registry) retryDecision(project, fingerprint, tool, name, target string, canon []byte, sources []string, token string) (string, bool) {
	sort.Strings(sources)
	data, _ := json.Marshal([]any{project, fingerprint, tool, name, target, canon, sources})
	return r.retries.decide(sha256.Sum256(data), token)
}

func declareRetryConfirmation(t Tool) {
	props := t.InputSchema["properties"].(map[string]any)
	props["retry_confirmation"] = map[string]any{"type": "string", "minLength": 1, "description": "One-use confirmation from interrupted.retry_confirmation. Supply with confirmed=true only after the person explicitly approves one additional send."}
}

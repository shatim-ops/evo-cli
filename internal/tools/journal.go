// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/journal"
	"github.com/shatim-ops/evo-cli/internal/secretsent"
)

// outer is the outermost layer of a tool's handler, in New and in Wrap
// alike: the session journal over the check of the arguments, so a call
// the check refuses is recorded too (D46).
func outer(t Tool, h Handler) Handler {
	return journaled(t.Name, t.InputSchema, checkedArgs(t, func(ctx context.Context, args map[string]any) (string, bool) {
		ctx = secretsent.Watch(httpretry.TraceRequests(ctx))
		if t.Mutating {
			ctx = context.WithValue(ctx, operationSourceKey{}, operationSource{t.Name, args})
		}
		text, isErr := h(ctx, args)
		text = secretWriteAnswer(ctx, t.Name, args, text, isErr)
		if isErr {
			text = withRequestID(ctx, text)
		}
		return withoutAPIStatus(text), isErr
	}))
}

type journalDepthKey struct{}

// journaled records each call of the tool in the session journal (D46):
// the names of the arguments its schema declares, consent, the reason of
// an error, the duration and the size of the answer — no value and no
// text of the answer. A call the tool makes through the registry (a step
// of a stack) is a record one level deeper.
func journaled(name string, schema map[string]any, next Handler) Handler {
	props, _ := schema["properties"].(map[string]any)
	return func(ctx context.Context, args map[string]any) (string, bool) {
		depth, _ := ctx.Value(journalDepthKey{}).(int)
		start := time.Now()
		text, isErr := next(context.WithValue(ctx, journalDepthKey{}, depth+1), args)
		if !journal.Active() {
			return text, isErr
		}
		rec := journal.Record{Tool: name, Depth: depth, Error: isErr,
			MS: time.Since(start).Milliseconds(), Bytes: len(text)}
		for k := range args {
			if _, ok := props[k]; ok {
				rec.Args = append(rec.Args, k)
			} else {
				rec.UnknownArgs++
			}
		}
		sort.Strings(rec.Args)
		rec.Confirmed, _ = args["confirmed"].(bool)
		var ans struct{ Status, Reason string }
		if json.Unmarshal([]byte(text), &ans) == nil {
			rec.Preview = ans.Status == "confirmation_required"
			if isErr {
				rec.Reason = journalReason(ans.Reason)
			}
		}
		// An engine command (evo deploy, evo destroy) asks at the engine's
		// gate, and its call carries no confirmed: the consent and the
		// dry run are the Caller's (FB140-1).
		if c := liveCaller(ctx); c != nil && depth == 0 {
			rec.Confirmed = rec.Confirmed || c.consented()
			rec.Preview = rec.Preview || c.DryRun
		}
		journal.Write(rec)
		return text, isErr
	}
}

// journalReason keeps a reason that is a code of internal/errors; any
// other text is the caller's or the cloud's, and stays out.
func journalReason(r string) string {
	switch {
	case r == "":
		return ""
	case clierrors.IsCode(r), r == clierrors.ReasonInterrupted, r == clierrors.ReasonGeneral:
		return r
	}
	return "OTHER"
}

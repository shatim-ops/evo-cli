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
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// opwait: a single, uniform "wait for an async operation" contract shared by every
// *_operation tool. The MCP model stays async by default (one call → current state),
// but a caller that wants the RESULT can pass wait_seconds and get it in ONE call —
// the engine polls with capped exponential backoff instead of the agent hammering
// raw get/list every 2-3s. Single resource → optional capped wait here; multi-step
// orchestration → stack_status owns the waiting. No blocking beyond the cap.

// opWaitMaxSeconds is the longest wait_seconds of an *_operation tool: D69's
// budget of an MCP call (MCPCallBudget), in the schema (opWaitProp).
const opWaitMaxSeconds = int(MCPCallBudget / time.Second)

// opWaitDescRU is wait_seconds of the *_operation tools in the CLI's
// Russian (opWaitProp).
var opWaitDescRU = fmt.Sprintf("Ждать итогового состояния до N секунд (не больше %d), опрашивая операцию с нарастающим интервалом. "+
	"Без флага — одна проверка", opWaitMaxSeconds)

// stackStatusMaxWait is the longest wait of one stack_status call.
const stackStatusMaxWait = 20

// opWaitFirstDelay is the first poll interval of waitForOpJSON. A variable only
// so that tests can shorten it; production code never changes it.
var opWaitFirstDelay = 2 * time.Second

// opTerminalStates are the status/state values we treat as "operation finished".
// RUNNING is not one of them: for an operation it means "still in progress", and
// wait_seconds would return on the first poll. An operation that ends without
// one of these states still ends on done=true or a non-empty error; at worst the
// wait runs to its cap and returns the last state.
var opTerminalStates = map[string]bool{
	"DONE": true, "READY": true, "ACTIVE": true, "AVAILABLE": true,
	"COMPLETED": true, "COMPLETE": true, "SUCCEEDED": true, "SUCCESS": true,
	"ERROR": true, "FAILED": true, "FAILURE": true, "CANCELLED": true,
	"CANCELED": true, "DELETED": true,
}

// opTerminal reports whether an operation JSON map looks finished: an explicit
// done flag takes precedence over contradictory status or error fields.
func opTerminal(m map[string]any) bool {
	if m == nil {
		return false
	}
	if b, ok := m["done"].(bool); ok {
		return b
	}
	for _, k := range []string{"status", "state", "phase"} {
		if v, ok := m[k].(string); ok && opTerminalStates[strings.ToUpper(strings.TrimSpace(v))] {
			return true
		}
	}
	if _, _, failed := opFailure(m["error"]); failed {
		return true
	}
	return false
}

// opToMap converts a typed operation value to a generic JSON map so waitForOpJSON
// can inspect status fields uniformly across every service's Operation type.
func opToMap(v any) map[string]any {
	b, err := json.Marshal(v)
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return map[string]any{}
	}
	return m
}

// opWaitText describes a pending operation when a service returns only a
// done flag. The progress line and wait note do not change its API fields.
type opWaitText struct {
	pendingState, pendingNote string
	verify                    opVerify
	resourceRead              bool
}

// A distinct cause identifies the handler's own deadline while preserving
// DeadlineExceeded for HTTP clients that return the context's cause.
var errOperationWaitExpired = errors.Join(context.DeadlineExceeded)

// waitForOpJSON polls for the caller's time limit or the remaining MCP budget,
// whichever comes first. The *_operation tools cap their wait_seconds argument.
func waitForOpJSON(ctx context.Context, waitSeconds int, fetch OpReader, wording ...opWaitText) (map[string]any, error) {
	var options opWaitText
	if len(wording) > 0 {
		options = wording[0]
	}
	tracker := OpTracker{Read: fetch, Verify: options.verify}
	pollCtx, cancel := callCtx(ctx)
	defer cancel()
	if !options.resourceRead {
		// Resource watches retain the transport policy of their service.
		pollCtx = httpretry.Once(pollCtx)
	}
	deadline := time.Now().Add(time.Duration(waitSeconds) * time.Second)
	if until, bounded := pollCtx.Deadline(); bounded && until.Before(deadline) {
		deadline = until
	}
	firstRead := pollCtx
	if waitSeconds > 0 {
		var stop context.CancelFunc
		pollCtx, stop = context.WithDeadlineCause(pollCtx, deadline, errOperationWaitExpired)
		defer stop()
	}
	// cut: the budget, not the caller, ended a read or the sleep.
	cut := func() bool {
		cause := context.Cause(ctx)
		return (cause == nil || cause == errOperationWaitExpired || (cause == errDeleteDeadline && callerErr(ctx) == nil)) && pollCtx.Err() != nil
	}
	delay := opWaitFirstDelay
	pp, _ := progressOf(ctx)
	wait := engine.NewWaitLine(pp, 0, func(elapsed, state string) string {
		return i18n.Tf("waiting for the operation… %s (%s)", "ожидание операции… %s (%s)", elapsed, state)
	})
	defer wait.Done()
	note := fmt.Sprintf("not done after waiting %d s; call again (wait_seconds) to keep waiting", waitSeconds)
	if options.pendingNote != "" {
		note = options.pendingNote
	}
	var last map[string]any
	failures := 0
	for {
		if err := pollCtx.Err(); err != nil && (last != nil || failures > 0) {
			if last != nil && cut() {
				return stillRunning(last, note), nil
			}
			return last, err
		}
		readCtx := pollCtx
		if firstRead != nil {
			readCtx = firstRead
			firstRead = nil
		}
		m, verification, meta, err := tracker.poll(readCtx, options.resourceRead)
		now := time.Now()
		remaining := deadline.Sub(now)
		if err != nil {
			if cut() {
				if last != nil {
					return stillRunning(last, note), nil
				}
				// A transport may report cancellation when our deadline
				// stopped the first read of an acknowledged operation.
				if hasDeleteDeadline(ctx) && errors.Is(err, context.Canceled) {
					return nil, pollCtx.Err()
				}
			}
			failures++
			if options.resourceRead || failures >= 5 || !temporaryOpRead(err) || waitSeconds <= 0 || pollCtx.Err() != nil {
				return last, err
			}
			backoff := min(opWaitFirstDelay, 250*time.Millisecond) << (failures - 1)
			retryAfter := max(meta.RetryAfter, meta.RetryAt.Sub(now))
			backoff = max(backoff, retryAfter)
			if remaining <= backoff {
				if last != nil && retryAfter > 0 {
					return stillRunning(last, note), nil
				}
				return last, err
			}
			if sleepErr := sleepShowing(pollCtx, backoff, wait); sleepErr != nil {
				if last != nil && cut() {
					return stillRunning(last, note), nil
				}
				return last, sleepErr
			}
			continue
		}
		failures = 0
		last = m
		if verification == Desired {
			return m, nil
		}
		state := opState(m)
		if options.pendingState != "" {
			state = options.pendingState
		}
		wait.State(state)
		if remaining <= 0 {
			return stillRunning(m, note), nil
		}
		delay = min(delay, remaining)
		if err := sleepShowing(pollCtx, delay, wait); err != nil {
			if cut() {
				return stillRunning(last, note), nil
			}
			return last, err
		}
		if delay < 15*time.Second {
			delay += delay / 2 // 2 → 3 → 4.5 → 6.75 → 10 → 15 → 15…
		}
	}
}

// sleepShowing waits d, or until ctx ends, keeping the wait line going.
func sleepShowing(ctx context.Context, d time.Duration, wait *engine.WaitLine) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wait.C():
			wait.Show()
		case <-timer.C:
			return nil
		}
	}
}

// opState is the state an operation reports (status, state or phase), as
// the wait line shows it: a state of the cloud quoted on one line — a line
// of progress has no marker — and evo's own done=… as it is (A19-12,
// #2432).
func opState(m map[string]any) string {
	for _, k := range []string{"status", "state", "phase"} {
		if v, ok := m[k].(string); ok && v != "" {
			return quoteCloud(v)
		}
	}
	if b, ok := m["done"].(bool); ok {
		return fmt.Sprintf("done=%t", b)
	}
	return ""
}

// stillRunning marks an operation the wait gave up on: done=false alone
// read as an answer, not as "still going" (release audit re-run, N-08).
func stillRunning(m map[string]any, note string) map[string]any {
	out := make(map[string]any, len(m)+2)
	for k, v := range m {
		out[k] = v
	}
	out["still_running"] = true
	out["note"] = note
	return out
}

// nextStep puts into an answer that a budget or wait=false cut short the
// tool to call next and its arguments (D69): the machine's next step,
// beside the text of "next" for the person. A scope argument with no value
// is left out: the next call would be refused for it (D100), and an agent
// follows next_args to the letter.
func nextStep(answer map[string]any, tool string, args map[string]any) {
	answer["next_tool"] = tool
	answer["next_args"] = stepArgs(args)
}

func stepArgs(args map[string]any) map[string]any {
	next := make(map[string]any, len(args))
	for k, v := range args {
		if s, ok := v.(string); ok && strings.TrimSpace(s) == "" && slices.Contains(scopeArgs, k) {
			continue
		}
		next[k] = v
	}
	return next
}

// waitReads is what a wait knows of its reads of the resource: when one
// last saw it, and how many after that did not (a fault of the network, a
// 5xx, a list that does not show it). A wait that ends at its limit names
// the state it last read; this says how old that reading is (CLAUDE.md §6,
// axis 2; plan 1.9, the line of #2216, cloud-e2e 228).
type waitReads struct {
	lastSeen time.Time // the last read that saw the resource; zero for none
	failed   int       // the reads after it that did not
}

// put names in answer, the answer of a wait ended at its limit, the time of
// the last read that saw the resource (last_read_at, none when no read
// did) and the reads that failed after it (failed_reads).
func (w waitReads) put(answer map[string]any) {
	answer["failed_reads"] = w.failed
	if !w.lastSeen.IsZero() {
		answer["last_read_at"] = w.lastSeen.UTC().Format(time.RFC3339)
	}
}

// readsPut is fields with w put (waitReads.put): the fields of an error at
// the limit of a wait.
func readsPut(w waitReads, fields map[string]any) map[string]any {
	w.put(fields)
	return fields
}

// waitState polls the state of a resource until done says the state ends
// the wait, at the VM poll interval (Engine.Timings.VMPollInterval, 5 s by
// default), for at most limit (or Timings.VMPollTimeout when shorter). read
// gives the state and whether the read saw the resource; a read that did
// not (a fault of the network, a 5xx) is tried again, and read's error
// ends the wait at once — the resource is not there any more, and a wait
// that went on would answer «still on its way» for what is gone. waiting words each state that does not end the wait,
// and the wait says it when the state changes: a wait is not silent, in the CLI and over MCP alike
// (CLAUDE.md §6, axis 2); while the state stays, a line with the state and
// the time waited goes out every Engine.ProgressInterval, so a resource that
// stands in one state for the whole wait does not leave it silent. It
// returns the last state read and how the wait ended: by done (err is done's), by its own limit (timedOut is how long it
// waited) or by the budget of an MCP call (atLimit, D69) — the resource
// goes on in the cloud, and the caller answers its state and the next
// step, not an error — and what it knows of its reads (reads): the last
// state may be old, and an answer at the limit says so (waitReads.put).
// One loop for disk and VM state changes (D99, items 4 and 5).
func waitState(ctx context.Context, eng *engine.Engine, limit time.Duration,
	read func(context.Context) (state string, seen bool, err error), waiting func(state string) string,
	done func(state string) (bool, error)) (last string, timedOut time.Duration, atLimit bool, reads waitReads, err error) {
	pp, _ := progressOf(ctx)
	every := 5 * time.Second
	if eng.Timings.VMPollInterval > 0 {
		every = eng.Timings.VMPollInterval
	}
	timeout := limit
	if t := eng.Timings.VMPollTimeout; t > 0 && t < timeout {
		timeout = t
	}
	// Within an MCP call the call's budget ends the wait too (D69).
	timeout, capped := callBound(ctx, timeout)
	deadline := time.Now().Add(timeout)
	last = "unknown"
	// The time waited goes into a progress line: a reading of internal/clock.
	start := clock.Now()
	shown := start
	for {
		st, seen, err := read(ctx)
		if err != nil {
			// The resource is gone: nothing to wait for.
			return last, 0, false, reads, err
		}
		if !seen {
			reads.failed++
		}
		if seen {
			// The time of the read goes into the answer (last_read_at): a
			// reading of internal/clock.
			reads.lastSeen, reads.failed = clock.Now(), 0
			ok, err := done(st)
			switch {
			case ok:
			case st != last:
				pp.Step(0, 0, waiting(st))
				shown = clock.Now()
			case clock.Since(shown) >= eng.ProgressInterval():
				pp.Step(0, 0, waiting(st)+i18n.Tf(" (%s so far)", " (прошло %s)", engine.ElapsedText(clock.Since(start))))
				shown = clock.Now()
			}
			last = st
			if ok {
				return st, 0, false, reads, err
			}
		}
		if !time.Now().Before(deadline) {
			if capped {
				return last, 0, true, reads, nil
			}
			return last, timeout, false, reads, nil
		}
		select {
		case <-ctx.Done():
			return last, 0, false, reads, ctx.Err()
		case <-time.After(min(every, time.Until(deadline))):
		}
	}
}

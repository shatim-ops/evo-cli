// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/pricing"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/s3"
	"github.com/shatim-ops/evo-cli/internal/stack"
)

// --- stack orchestrator: crank-driven, disk-persisted multi-resource deploys ---
//
// The heavy execution loop lives HERE (server-side), not in the agent's context.
// The agent calls stack_apply once, then polls stack_status; each poll is one
// "crank" that advances the persisted state machine as far as it can and returns
// a COMPACT status. Agent context stays O(1) regardless of stack size — no
// trajectory/context overflow, LLM-agnostic, resumable after context loss.

// callTool invokes an existing MCP tool handler in-process and parses its JSON.
// This reuses every typed operation (pg_create, provision, tg_create, …) with
// zero duplication — the orchestrator drives the same tools the agent would.
func (s *Registry) callTool(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
	h, ok := s.handlers[name]
	if !ok {
		return nil, fmt.Errorf(i18n.T("unknown tool %q", "неизвестный инструмент %q"), name)
	}
	text, isErr := h(stepOf(ctx), args)
	var out map[string]any
	if e := json.Unmarshal([]byte(text), &out); e != nil {
		return nil, fmt.Errorf(i18n.T("%s: unparseable result: %s", "%s: не удалось разобрать ответ: %s"), name, text)
	}
	if isErr {
		msg, _ := out["error"].(string)
		if msg == "" {
			msg = text
		}
		return out, fmt.Errorf("%s: %s", name, msg)
	}
	return out, nil
}

// substituteRefs replaces "$stepkey" string arg values with the produced output.
func substituteRefs(args map[string]any, outputs map[string]string) map[string]any {
	res := make(map[string]any, len(args))
	for k, v := range args {
		if sv, ok := v.(string); ok && len(sv) > 1 && sv[0] == '$' {
			if id, ok := outputs[sv[1:]]; ok {
				res[k] = id
				continue
			}
		}
		res[k] = v
	}
	return res
}

func depsDone(step *stack.Step, job *stack.Job) bool {
	for _, d := range step.DependsOn {
		found := false
		for _, s := range job.Steps {
			if s.Key == d {
				found = s.Status == "done"
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// stepFind is how to find what a step makes by its name: the list tool of
// its create and the array of the answer (Decl.Created), the name the step
// gives it (Decl.CreateName) and the create's arguments the list takes too.
type stepFind struct {
	list, field, name string
	args              map[string]any
}

// stepFinder is the stepFind of st; ok is false for a create not found by
// name (its Decl.Created declare no list).
func stepFinder(st *stack.Step) (f stepFind, ok bool) {
	c := decls[st.Tool].Created
	n := decls[st.Tool].CreateName
	if c.list == "" || len(n.args) == 0 {
		return stepFind{}, false
	}
	f = stepFind{list: c.list, field: c.field, name: stringArg(st.Args, n.args[0]), args: map[string]any{}}
	for _, a := range c.listArgs {
		f.args[a] = st.Args[a]
	}
	return f, f.name != ""
}

// ambiguousStepDetail is the localized message persisted on a step once
// reconciliation has observed multiple live candidates with the target name.
func ambiguousStepDetail() string {
	return i18n.T(
		"multiple live resources with this name were observed; automatic identification and deletion are disabled — inspect the cloud and reconcile manually",
		"обнаружено несколько действующих ресурсов с этим именем; автоматическое определение и удаление отключены — проверьте облако и выполните сверку вручную",
	)
}

func (s *Registry) stackStepProject(ctx context.Context, job *stack.Job, st *stack.Step) string {
	project := projectscope.Canonical(job.ProjectID)
	if project == "" {
		if eng, err := s.engineOfProjectCall(ctx, st.Args); err == nil && eng != nil {
			project = projectscope.Canonical(eng.Config.ProjectID)
		}
	}
	return project
}

// pendingNetworkIntents returns open local intent records matching network step
// st in job's project. blocked is true when the resource or intent directory
// cannot be inspected reliably (fail closed).
func (s *Registry) pendingNetworkIntents(ctx context.Context, job *stack.Job, st *stack.Step) (matched []intent.Intent, blocked bool) {
	if !networkCreate(st.Tool) || s.newEngine == nil {
		return nil, false
	}
	root, ok := s.stateDir()
	if !ok {
		return nil, false
	}
	project := s.stackStepProject(ctx, job, st)
	name, target, err := s.resourceOf(ctx, st.Tool, st.Args)
	if err != nil {
		return nil, true
	}
	for _, dir := range intent.Dirs(root) {
		records, err := intent.ReadRecords(dir, func(p string) bool {
			return projectscope.Canonical(p) == project || (p == "" && !s.projectBound)
		})
		if err != nil {
			return nil, true
		}
		for _, in := range records {
			if in.Tool != st.Tool {
				continue
			}
			if in.Counts && !in.Sent && !in.Held && !in.InFlight() && !in.Ended {
				continue
			}
			if st.IntentID != "" {
				if in.ID != st.IntentID {
					continue
				}
			} else if !networkTargetsOverlap(st.Tool, name, target, in.Name, in.Target) {
				continue
			}
			matched = append(matched, in)
		}
	}
	return matched, false
}

// hasOpenSentStackApply reports whether local intent storage still holds an
// open sent stack_apply receipt for job (for example after a crash right after
// a child step's POST completed, before job.json was updated).
func (s *Registry) hasOpenSentStackApply(ctx context.Context, job *stack.Job) (hasOpen, blocked bool) {
	if job == nil || s.newEngine == nil {
		return false, false
	}
	root, ok := s.stateDir()
	if !ok {
		return false, false
	}
	project := projectscope.Canonical(job.ProjectID)
	wantTarget := parentRef("job_id", job.ID)
	for _, dir := range intent.Dirs(root) {
		records, err := intent.ReadRecords(dir, func(p string) bool {
			return projectscope.Canonical(p) == project || (p == "" && !s.projectBound)
		})
		if err != nil {
			return false, true
		}
		for _, in := range records {
			if in.Tool != "stack_apply" {
				continue
			}
			if in.Counts && !in.Sent && !in.Held && !in.InFlight() && !in.Ended {
				continue
			}
			if !sameCanonicalIntentTarget(in.Target, wantTarget) {
				continue
			}
			return true, false
		}
	}
	return false, false
}

// hasOpenSentStepIntent reports whether local intent storage holds an open
// sent/ended create receipt matching step st (even when job.json has not yet
// recorded Attempts, StartedAt, or Outputs for st).
func (s *Registry) hasOpenSentStepIntent(ctx context.Context, job *stack.Job, st *stack.Step) (hasOpen, blocked bool) {
	if st == nil || s.newEngine == nil {
		return false, false
	}
	if networkCreate(st.Tool) {
		pending, blk := s.pendingNetworkIntents(ctx, job, st)
		return len(pending) > 0, blk
	}
	if _, isCreate := createdOf(st.Tool); !isCreate {
		return false, false
	}
	root, ok := s.stateDir()
	if !ok {
		return false, false
	}
	project := s.stackStepProject(ctx, job, st)
	name, target, err := s.resourceOf(ctx, st.Tool, st.Args)
	if err != nil {
		return false, true
	}
	if name == "" && target == "" {
		return false, false
	}
	for _, dir := range intent.Dirs(root) {
		records, err := intent.ReadRecords(dir, func(p string) bool {
			return projectscope.Canonical(p) == project || (p == "" && !s.projectBound)
		})
		if err != nil {
			return false, true
		}
		for _, in := range records {
			if in.Tool != st.Tool {
				continue
			}
			if in.Counts && !in.Sent && !in.Held && !in.InFlight() && !in.Ended {
				continue
			}
			if in.Name == name && sameOptionalIntentTarget(in.Target, target) {
				return true, false
			}
		}
	}
	return false, false
}

func (s *Registry) historyMakerMatches(l history.Line, eng *engine.Engine) bool {
	if eng == nil {
		return l.Key == nil && !s.projectBound
	}
	if l.Key == nil {
		return !s.projectBound
	}
	if l.Key.Other(eng.Maker()) {
		return false
	}
	fp := makerFingerprint(eng)
	if l.KeyFingerprint != "" && fp != "" && l.KeyFingerprint != fp {
		return false
	}
	if s.projectBound {
		cur := eng.Maker()
		if cur == nil {
			return false
		}
		if l.Key.ServiceAccountID != "" && cur.ServiceAccountID != "" {
			return strings.EqualFold(strings.TrimSpace(l.Key.ServiceAccountID), strings.TrimSpace(cur.ServiceAccountID))
		}
		return fp != "" && l.KeyFingerprint == fp
	}
	return true
}

type networkStepResolution uint8

const (
	networkStepNoMatch networkStepResolution = iota
	// networkStepUnresolved means local history/intents still record an
	// unresolved create or heuristic Found observation without a confirmed delete.
	networkStepUnresolved
	// networkStepCreated means history recorded an authoritative Created outcome
	// (the cloud POST itself returned this ID, e.g. process stopped before save).
	networkStepCreated
	// networkStepConfirmedDeleted means the resource associated with this step's
	// intent was explicitly confirmed deleted (history.Deleted, never bare Found,
	// AlreadyDeleted, or NOT_FOUND).
	networkStepConfirmedDeleted
)

// reconcileNetworkStepOutcome separates heuristic resource discovery
// (history.Found, e.g. from doctorRecords) from authoritative creation
// (history.Created returned by POST) and confirmed deletion (history.Deleted
// on the step's intent or by a subsequent delete tool call for that ID).
// A bare history.Found or an empty list never authorizes automatic DELETE or
// already_deleted -> destroyed.
func (s *Registry) reconcileNetworkStepOutcome(ctx context.Context, job *stack.Job, st *stack.Step) (string, networkStepResolution) {
	if !networkCreate(st.Tool) || s.newEngine == nil || st.AmbiguousOutcome {
		return "", networkStepNoMatch
	}
	root, ok := s.stateDir()
	if !ok {
		return "", networkStepNoMatch
	}
	if pending, blocked := s.pendingNetworkIntents(ctx, job, st); blocked || len(pending) > 0 {
		return "", networkStepUnresolved
	}
	project := s.stackStepProject(ctx, job, st)
	eng, _ := s.engineOfProjectCall(ctx, st.Args)
	deleteTool := decls[st.Tool].Created.delete

	var lines []history.Line
	for _, dir := range intent.Dirs(root) {
		j, err := history.ReadSelected(history.DirOf(dir), s.historyCheck, func(p string) bool {
			return projectscope.Canonical(p) == project || (p == "" && !s.projectBound)
		})
		if err != nil {
			return "", networkStepUnresolved
		}
		lines = append(lines, j.Lines...)
	}
	if len(lines) == 0 {
		return "", networkStepNoMatch
	}

	// Order lines stably by timestamp so append order within the same second
	// is preserved (same ordering rule as history.liveMask).
	order := make([]int, len(lines))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return strings.Compare(lines[a].Time, lines[b].Time)
	})

	projectMatches := func(l history.Line) bool {
		return projectscope.Canonical(l.ProjectID) == project || (l.ProjectID == "" && !s.projectBound)
	}

	// confirmedDeleteAfter reports whether a confirmed delete tool call
	// (Outcome == history.Deleted, never AlreadyDeleted/NotFound/Error)
	// removed resourceID strictly after afterRank in the same project/maker.
	confirmedDeleteAfter := func(resourceID string, afterRank int) bool {
		if deleteTool == "" || resourceID == "" {
			return false
		}
		for rank := afterRank + 1; rank < len(order); rank++ {
			l := lines[order[rank]]
			if l.Format != history.Format || l.Tool != deleteTool || l.Outcome != history.Deleted {
				continue
			}
			if strings.TrimSpace(l.ResourceID) != resourceID {
				continue
			}
			if !projectMatches(l) || !s.historyMakerMatches(l, eng) {
				continue
			}
			return true
		}
		return false
	}

	type intentEvidence struct {
		sawAny          bool
		sawUnknown      bool
		ambiguous       bool
		earliest        time.Time
		resourceID      string
		createdID       string
		createdRank     int
		directDeletedID string
		foundID         string
		foundRank       int
	}
	addLine := func(ev *intentEvidence, l history.Line, rank int) {
		ev.sawAny = true
		if t, err := time.Parse(time.RFC3339, l.Time); err == nil && (ev.earliest.IsZero() || t.Before(ev.earliest)) {
			ev.earliest = t
		}
		if l.Outcome == history.Unknown {
			ev.sawUnknown = true
		}
		if l.Outcome != history.Created && l.Outcome != history.Deleted && l.Outcome != history.Found {
			return
		}
		id := strings.TrimSpace(l.ResourceID)
		if id == "" {
			return
		}
		if ev.resourceID != "" && ev.resourceID != id {
			ev.ambiguous = true
			return
		}
		ev.resourceID = id
		switch l.Outcome {
		case history.Created:
			ev.createdID = id
			ev.createdRank = rank
		case history.Deleted:
			ev.directDeletedID = id
		case history.Found:
			ev.foundID = id
			ev.foundRank = rank
		}
	}
	resolveEvidence := func(ev *intentEvidence) (string, networkStepResolution) {
		if !ev.sawAny {
			return "", networkStepNoMatch
		}
		if ev.ambiguous {
			return "", networkStepUnresolved
		}
		if ev.directDeletedID != "" {
			return ev.directDeletedID, networkStepConfirmedDeleted
		}
		if ev.createdID != "" {
			if confirmedDeleteAfter(ev.createdID, ev.createdRank) {
				return ev.createdID, networkStepConfirmedDeleted
			}
			return ev.createdID, networkStepCreated
		}
		if ev.foundID != "" {
			if confirmedDeleteAfter(ev.foundID, ev.foundRank) {
				return ev.foundID, networkStepConfirmedDeleted
			}
			return "", networkStepUnresolved
		}
		if ev.sawUnknown {
			return "", networkStepUnresolved
		}
		return "", networkStepNoMatch
	}

	if st.IntentID != "" {
		ev := &intentEvidence{createdRank: -1, foundRank: -1}
		for rank, idx := range order {
			l := lines[idx]
			if l.Format != history.Format || l.IntentID != st.IntentID || l.Tool != st.Tool {
				continue
			}
			if !projectMatches(l) || !s.historyMakerMatches(l, eng) {
				continue
			}
			addLine(ev, l, rank)
		}
		return resolveEvidence(ev)
	}

	name, target, err := s.resourceOf(ctx, st.Tool, st.Args)
	if err != nil || name == "" || target == "" {
		return "", networkStepUnresolved
	}
	target = canonicalNetworkTarget(target)

	groups := map[string]*intentEvidence{}
	for rank, idx := range order {
		l := lines[idx]
		if l.Format != history.Format || l.IntentID == "" || l.Tool != st.Tool {
			continue
		}
		if !projectMatches(l) || !s.historyMakerMatches(l, eng) {
			continue
		}
		if l.Name != name || canonicalNetworkTarget(l.Target) != target {
			continue
		}
		g := groups[l.IntentID]
		if g == nil {
			g = &intentEvidence{createdRank: -1, foundRank: -1}
			groups[l.IntentID] = g
		}
		addLine(g, l, rank)
	}
	var floor time.Time
	if !st.StartedAt.IsZero() {
		floor = st.StartedAt.UTC().Truncate(time.Second).Add(-2 * time.Second)
	}
	matchedID := ""
	matchedIntentID := ""
	matchedRes := networkStepNoMatch
	sawUnresolved := false
	for intentID, g := range groups {
		if !floor.IsZero() && (g.earliest.IsZero() || g.earliest.Before(floor)) {
			continue
		}
		if !g.sawUnknown && g.createdID == "" {
			continue
		}
		id, res := resolveEvidence(g)
		if res == networkStepUnresolved {
			sawUnresolved = true
			continue
		}
		if res == networkStepNoMatch || id == "" {
			continue
		}
		if matchedRes != networkStepNoMatch && (matchedID != id || matchedRes != res) {
			return "", networkStepUnresolved
		}
		matchedID = id
		matchedIntentID = intentID
		matchedRes = res
	}
	if sawUnresolved {
		return "", networkStepUnresolved
	}
	if matchedRes != networkStepNoMatch && matchedIntentID != "" {
		st.IntentID = matchedIntentID
		return matchedID, matchedRes
	}
	return "", networkStepNoMatch
}

// closeIntent closes a local intent and returns any removal error; tests may
// swap it to inject cross-platform filesystem failures without OS skips.
var closeIntent = intent.CloseErr

// settleNetworkStepIntent closes the open local create intent associated with
// network step st after stack_destroy has confirmed removal of resourceID and
// persisted the job. Unrelated open intents are left untouched.
func (s *Registry) settleNetworkStepIntent(ctx context.Context, job *stack.Job, st *stack.Step, resourceID string) error {
	if !networkCreate(st.Tool) || resourceID == "" || s.newEngine == nil {
		return nil
	}
	root, ok := s.stateDir()
	if !ok {
		return nil
	}
	project := s.stackStepProject(ctx, job, st)
	eng, _ := s.engineOfProjectCall(ctx, st.Args)
	var name, target string
	if st.IntentID == "" {
		var resErr error
		name, target, resErr = s.resourceOf(ctx, st.Tool, st.Args)
		if resErr != nil || name == "" || target == "" {
			return nil
		}
		target = canonicalNetworkTarget(target)
	}
	var matched []intent.Intent
	for _, dir := range intent.Dirs(root) {
		records, err := intent.ReadRecords(dir, func(p string) bool {
			return projectscope.Canonical(p) == project || (p == "" && !s.projectBound)
		})
		if err != nil {
			return err
		}
		for _, in := range records {
			if in.Tool != st.Tool || in.InFlight() || in.Held {
				continue
			}
			if in.Counts && !in.Sent && !in.Ended {
				continue
			}
			if eng != nil && in.Key != nil {
				if in.Key.Other(eng.Maker()) {
					continue
				}
				if (s.projectBound || in.KeyFingerprint != "") && !in.SameMaker(eng.Maker(), makerFingerprint(eng)) {
					continue
				}
			} else if s.projectBound {
				continue
			}
			if in.AcceptedID != "" && in.AcceptedID != resourceID {
				continue
			}
			if st.IntentID != "" {
				if in.ID != st.IntentID {
					continue
				}
			} else if in.Name != name || canonicalNetworkTarget(in.Target) != target {
				continue
			}
			matched = append(matched, in)
		}
	}
	if st.IntentID == "" && len(matched) > 1 {
		return nil
	}
	var firstErr error
	for _, in := range matched {
		out := settledOutcome(in, resourceID)
		out.Result = history.Deleted
		if err := closeIntent(in, out); err != nil && firstErr == nil {
			firstErr = err
		}
		forgetPending(ctx)
	}
	return firstErr
}

func warnIntentCloseFailure(stepKey string, err error) {
	config.Warn(i18n.Tf("could not close local intent for %q (%v); check state directory access and retry cleanup",
		"не удалось закрыть локальное намерение для %q (%v); проверьте доступ к каталогу состояния и повторите очистку", stepKey, err))
}

// settleDestroyedNetworkIntents idempotently finishes closing any linked local
// network create intents that survived a temporary filesystem failure when a
// job transitioned to destroyed. Only steps with an explicit IntentID binding
// are settled here so an older destroyed job without IntentID cannot match and
// close a newer operation's open intent by resource attributes. No cloud DELETE
// is ever sent.
// settleDestroyedStackIntents closes all open stack_destroy receipts for this
// specific job within the same project and owner once full destruction is
// confirmed (both on reaching "destroyed" and consistently on
// "already_destroyed" in CLI and MCP). Never touches in-flight calls, other
// jobs, other projects, or other owners, and is a no-op during --dry-run.
func (s *Registry) settleDestroyedStackIntents(ctx context.Context, job *stack.Job) error {
	if job == nil || !job.Destroyed() || isDryRun(ctx) {
		return nil
	}
	root, ok := s.stateDir()
	if !ok {
		return nil
	}
	jobProj := projectscope.Canonical(job.ProjectID)
	if jobProj == "" {
		return nil
	}
	var eng *engine.Engine
	if s.projectBound {
		eng, _ = s.engineForRecord(jobProj)
	} else {
		eng, _ = s.engineOfProjectCall(ctx, map[string]any{"project_id": jobProj})
	}
	if eng == nil {
		return nil
	}
	if !s.admitRecordProject(jobProj) {
		return nil
	}
	cur := pinnedMaker(ctx, eng)
	fp := makerFingerprint(eng)
	dir := intent.Dir(root)
	sameProject := s.sameRecordProject(jobProj)
	records, err := intent.ReadRecords(dir, sameProject)
	if err != nil {
		return err
	}
	own, _ := ctx.Value(callRecordsKey{}).(*callRecords)
	wantTarget := parentRef("job_id", job.ID)
	out := history.Outcome{Kind: "stack", ResourceID: job.ID, JobID: job.ID, Result: history.Deleted}
	closedAny := false
	var firstErr error
	for _, in := range records {
		if in.Tool != "stack_destroy" {
			continue
		}
		if own != nil && slices.Contains(own.ids, in.ID) {
			continue
		}
		if in.InFlight() {
			continue
		}
		if !sameCanonicalIntentTarget(in.Target, wantTarget) {
			continue
		}
		inProj := projectscope.Canonical(in.ProjectID)
		if inProj == "" || inProj != jobProj {
			continue
		}
		if !in.SameMaker(cur, fp) || in.DifferentMaker(cur, fp) || in.Key.Other(cur) {
			continue
		}
		var closeErr error
		_, termIDs, ambig, complete := s.recordedOwnOutcomesChecked(ctx, in.Dir, []intent.Intent{in})
		if complete && !ambig[in.ID] && termIDs[in.ID] == job.ID {
			closeErr = intent.RemoveSettled(in)
		} else {
			closeErr = intent.CloseWithDurableJournal(in, out)
		}
		if closeErr == nil {
			closedAny = true
		} else if firstErr == nil {
			firstErr = closeErr
		}
	}
	if closedAny {
		forgetPending(ctx)
	}
	return firstErr
}

func (s *Registry) settleDestroyedNetworkIntents(ctx context.Context, job *stack.Job) {
	if job == nil || !job.Destroyed() {
		return
	}
	if s.projectBound && job.ProjectID != "" {
		ctx = withCallProject(ctx, job.ProjectID)
	}
	for _, st := range job.Steps {
		if !networkCreate(st.Tool) || st.IntentID == "" {
			continue
		}
		ref := firstNonEmptyStr(job.Outputs[st.Key], st.ResourceID)
		if ref == "" {
			continue
		}
		if err := s.settleNetworkStepIntent(ctx, job, st, ref); err != nil {
			warnIntentCloseFailure(st.Key, err)
		}
	}
}

type stepLookupOutcome int

const (
	stepLookupFound stepLookupOutcome = iota
	stepLookupAbsent
	stepLookupUnknown
)

// lookupStepID distinguishes a unique found resource ID from confirmed absence
// and an unknown/ambiguous lookup so callers never turn errors, malformed
// neighbor rows, or incomplete lists into "already gone".
func (s *Registry) lookupStepID(ctx context.Context, st *stack.Step) (string, stepLookupOutcome, bool) {
	if st.VMRequest != "" {
		st.UnknownOutcome = false
		st.AmbiguousOutcome = false
		id, _ := s.findStepResource(ctx, st)
		if id != "" {
			return id, stepLookupFound, false
		}
		if st.AmbiguousOutcome {
			return "", stepLookupUnknown, true
		}
		if st.UnknownOutcome {
			return "", stepLookupUnknown, false
		}
		return "", stepLookupAbsent, false
	}
	if st.AmbiguousOutcome && st.ResourceID == "" {
		return "", stepLookupUnknown, true
	}
	if _, ok := stepFinder(st); !ok {
		return "", stepLookupUnknown, false
	}
	id, err := s.stackNamedResource(ctx, st, false)
	if err != nil {
		if isAmbiguousMatch(err) {
			if st.ResourceID == "" {
				st.AmbiguousOutcome = true
			}
			return "", stepLookupUnknown, true
		}
		if st.ResourceID == "" {
			st.UnknownOutcome = true
		}
		return "", stepLookupUnknown, false
	}
	if id != "" {
		return id, stepLookupFound, false
	}
	return "", stepLookupAbsent, false
}

// findStepID finds only a listed resource with a usable ID.
func (s *Registry) findStepID(ctx context.Context, st *stack.Step) string {
	id, outcome, _ := s.lookupStepID(ctx, st)
	if outcome != stepLookupFound {
		return ""
	}
	return id
}

func (s *Registry) takenByName(ctx context.Context, st *stack.Step) (string, error) {
	return s.stackNamedResource(ctx, st, true)
}

func (s *Registry) stackNamedResource(ctx context.Context, st *stack.Step, checkingName bool) (string, error) {
	f, ok := stepFinder(st)
	if !ok {
		return "", nil
	}
	res, err := s.callTool(provision.WithCompleteList(ctx), f.list, f.args)
	if err != nil {
		return "", err
	}
	arr, ok := res[f.field].([]any)
	if !ok {
		return "", fmt.Errorf(i18n.T("%s answered without %q", "в ответе %s нет поля %q"), f.list, f.field)
	}
	if st.Tool == "dns_record_create" {
		return s.stackDNSRecord(ctx, st.Args, arr)
	}
	if st.Tool == "snat_create" && !checkingName {
		zone, _, err := s.resolveZone(ctx, st.Args)
		if err != nil {
			return "", err
		}
		id := ""
		seenIDs := make(map[string]bool, len(arr))
		for _, it := range arr {
			row, ok := it.(map[string]any)
			if !ok || row == nil {
				return "", pager.Incomplete(i18n.Tf("%s returned a malformed row", "%s вернул некорректную строку", f.list))
			}
			stVal, stOK := requiredRowStatus(row)
			if !stOK {
				return "", pager.Incomplete(unconfirmedStatusDetail())
			}
			if statusGone(stVal) {
				continue
			}
			if !intentRowHasValidName(st.Tool, row) {
				return "", pager.Incomplete(i18n.Tf("%s returned a row without a valid name", "%s вернул строку без корректного имени", f.list))
			}
			cur, hasID := intentRowID(row)
			if !hasID {
				return "", pager.Incomplete(i18n.Tf("%s returned a row without a valid id", "%s вернул строку без корректного id", f.list))
			}
			idKey := canonicalResourceIDKey(cur)
			if seenIDs[idKey] {
				return "", ambiguousMatchError{errors.New(i18n.T("snat_list returned duplicate live gateway IDs", "snat_list вернул дублирующиеся ID действующих шлюзов"))}
			}
			seenIDs[idKey] = true
			if stringArg(row, "name") != f.name {
				continue
			}
			rowZone, err := checkedGatewayZone(row)
			if err != nil {
				if check := stackDeleteCheckOf(ctx); check != nil {
					check.err = err
				}
				return "", err
			}
			if rowZone != zone {
				continue
			}
			if id != "" {
				return "", ambiguousMatchError{errors.New(i18n.T("snat_list returned multiple gateways with this name and zone", "snat_list вернул несколько шлюзов с таким именем в этой зоне"))}
			}
			id = cur
		}
		return id, nil
	}
	if checkingName {
		for _, it := range arr {
			m, ok := it.(map[string]any)
			if !ok || m == nil {
				return "", fmt.Errorf(i18n.T("%s returned a malformed row", "%s вернул некорректную строку"), f.list)
			}
			stVal, stOK := intentRowStatus(m)
			if !stOK {
				return "", fmt.Errorf(i18n.T("%s returned a row with invalid status", "%s вернул строку с некорректным статусом"), f.list)
			}
			if statusGone(stVal) {
				continue
			}
			if !intentRowHasValidName(st.Tool, m) {
				return "", fmt.Errorf(i18n.T("%s returned a row without a valid name", "%s вернул строку без корректного имени"), f.list)
			}
			if stringArg(m, "name") != f.name {
				continue
			}
			if cur, hasID := intentRowID(m); hasID {
				return cur, nil
			}
			if decls[st.Tool].Created.arg == "" {
				return "", fmt.Errorf(i18n.T("%s returned a row without a valid id", "%s вернул строку без корректного id"), f.list)
			}
			return f.name, nil
		}
		return "", nil
	}
	rows := make([]map[string]any, 0, len(arr))
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok || m == nil {
			return "", pager.Incomplete(i18n.Tf("%s returned a malformed row", "%s вернул некорректную строку", f.list))
		}
		rows = append(rows, m)
	}
	c := decls[st.Tool].Created
	statusOf := intentRowStatus
	if c.requireStatus {
		statusOf = requiredRowStatus
	}
	match, err := uniqueLiveMatchMode(rows, f.name, c.arg == "", statusOf)
	if err != nil {
		if check := stackDeleteCheckOf(ctx); check != nil && !isAmbiguousMatch(err) {
			check.err = err
		}
		return "", err
	}
	id := strings.TrimSpace(stringArg(match, "id"))
	// During teardown the delete planner checks the card immediately
	// before DELETE. During apply/status verify it before adopting the ID.
	verifyInterrupted := st.Interrupted && st.UnknownOutcome && (st.ReadyKind == "status" || st.PollTool == "lb_operation")
	if id != "" && (c.requireStatus || verifyInterrupted) && !checkingName && st.ResourceID == "" && stackDeleteCheckOf(ctx) == nil {
		candidate := *st
		candidate.ResourceID = id
		candidate.PollTool = stepOperation(st)
		card, found, _, _, _, _ := s.stepRead(ctx, &candidate)
		if !found {
			return "", pager.Incomplete(unconfirmedStatusDetail())
		}
		check := stackDeleteCheck{candidateName: f.name}
		if err := check.verifyCandidateCard(card, id, c.delete); err != nil {
			return "", err
		}
	}
	return id, nil
}

// The list is scoped by zone_id. A dotted name or the apex on either side
// needs the zone's domain to match its equivalent spelling.
func (s *Registry) stackDNSRecord(ctx context.Context, args map[string]any, records []any) (string, error) {
	if len(records) == 0 {
		return "", nil
	}
	name, typ := stringArg(args, "name"), asciiLower(stringArg(args, "record_type"))
	rows := make([]map[string]any, 0, len(records))
	domain := ""
	for _, it := range records {
		row, _ := it.(map[string]any)
		listed := stringArg(row, "name")
		if domain == "" && (name == "@" || listed == "@" || strings.Contains(name, ".") || strings.Contains(listed, ".")) {
			z, err := s.dnsRecordZone(ctx, stringArg(args, "zone_id"), stringArg(args, "type"))
			if err != nil {
				return "", err
			}
			domain = z.domain
		}
		rows = append(rows, row)
	}
	name, err := relativeDNSName(name, domain)
	if err != nil {
		return "", err
	}
	rows, err = keyedDNSRecords(rows, domain)
	if err != nil {
		return "", err
	}
	match, err := uniqueLiveName(rows, name+"\x00"+typ)
	return stringArg(match, "id"), err
}

// vmClockSkew is how much earlier than the step's start a VM's creation time
// may read and still be the step's own (cloud and local clocks differ).
const vmClockSkew = 2 * time.Minute

// findStepResource looks up what a step may have created when its create
// answer is unknown. A VM (provision) is the step's own only when its name
// matches AND it was created after the step started: the name alone could
// be a user's VM, which stack_destroy would then delete (QA R3/R8 class).
// state is the VM's state ("" for other kinds). Steps that never started,
// or VMs without a creation time, are not adopted. A step that holds the
// id of its resource finds that one or nothing: another of the same name
// is not the step's (Астра, #1766).
func (s *Registry) findStepResource(ctx context.Context, st *stack.Step) (id, state string) {
	f, ok := stepFinder(st)
	if !ok {
		return "", ""
	}
	if st.Tool != "provision" {
		if st.Tool == "snat_create" && st.ResourceID == "" {
			return "", ""
		}
		if st.AmbiguousOutcome && st.ResourceID == "" {
			return "", ""
		}
		id, err := s.stackNamedResource(ctx, st, false)
		if err != nil {
			if st.ResourceID == "" {
				if isAmbiguousMatch(err) {
					st.AmbiguousOutcome = true
				} else {
					st.UnknownOutcome = true
				}
			}
			return "", ""
		}
		if st.ResourceID != "" && !sameResourceID(id, st.ResourceID) {
			return "", ""
		}
		return id, ""
	}
	if st.StartedAt.IsZero() {
		return "", ""
	}
	if st.VMRequest != "" {
		eng, err := s.authedEngine(ctx, nil)
		if err != nil {
			if st.ResourceID == "" {
				st.UnknownOutcome = true
			}
			return "", ""
		}
		vm, err := provision.FindCreatedVMChecked(ctx, eng.Cloud, eng.Config.ProjectID, f.name, st.StartedAt, st.VMRequest)
		if err != nil {
			if st.ResourceID == "" {
				st.UnknownOutcome = true
			}
			return "", ""
		}
		if vm == nil {
			return "", ""
		}
		if !projectscope.IsNonZeroUUID(vm.ID) {
			if st.ResourceID == "" {
				st.AmbiguousOutcome = true
			}
			return "", ""
		}
		if _, stOK := validCloudStatus(vm.Status); !stOK {
			if st.ResourceID == "" {
				st.AmbiguousOutcome = true
			}
			return "", ""
		}
		if st.ResourceID != "" && !sameResourceID(vm.ID, st.ResourceID) {
			return "", ""
		}
		return vm.ID, provisionStatus(vm.Status)
	}
	if st.AmbiguousOutcome && st.ResourceID == "" {
		return "", ""
	}
	res, err := s.callTool(provision.WithCompleteList(ctx), f.list, f.args)
	if err != nil {
		if st.ResourceID == "" {
			st.UnknownOutcome = true
		}
		return "", ""
	}
	arr, ok := res[f.field].([]any)
	if !ok {
		if st.ResourceID == "" {
			st.UnknownOutcome = true
		}
		return "", ""
	}
	var matchID, matchState string
	seenIDs := make(map[string]bool, len(arr))
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok || m == nil {
			if st.ResourceID == "" {
				st.AmbiguousOutcome = true
			}
			return "", ""
		}
		var (
			rowSt string
			stOK  bool
		)
		if st.ResourceID == "" {
			rowSt, stOK = intentRowStatusStrict(m)
		} else {
			rowSt, stOK = intentRowStatus(m)
		}
		if !stOK {
			if st.ResourceID == "" {
				st.AmbiguousOutcome = true
			}
			return "", ""
		}
		if statusGone(rowSt) {
			continue
		}
		vid, hasID := intentRowID(m)
		if !hasID {
			if st.ResourceID == "" {
				st.AmbiguousOutcome = true
			}
			return "", ""
		}
		if st.ResourceID == "" {
			idKey := canonicalResourceIDKey(vid)
			if seenIDs[idKey] {
				st.AmbiguousOutcome = true
				return "", ""
			}
			seenIDs[idKey] = true
		}
		if st.ResourceID != "" {
			if !sameResourceID(vid, st.ResourceID) {
				continue
			}
			created, _ := m["created_time"].(string)
			t, err := time.Parse(time.RFC3339, strings.TrimSpace(created))
			if err != nil || t.Before(st.StartedAt.Add(-vmClockSkew)) {
				continue
			}
		} else {
			if !intentRowHasValidName(st.Tool, m) {
				st.AmbiguousOutcome = true
				return "", ""
			}
			if n, _ := m["name"].(string); n != f.name {
				continue
			}
			if strings.TrimSpace(rowSt) == "" {
				st.AmbiguousOutcome = true
				return "", ""
			}
			createdRaw, hasCreated := m["created_time"]
			created, ok := createdRaw.(string)
			if !hasCreated || createdRaw == nil || !ok || strings.TrimSpace(created) == "" {
				st.AmbiguousOutcome = true
				return "", ""
			}
			t, err := time.Parse(time.RFC3339, strings.TrimSpace(created))
			if err != nil {
				st.AmbiguousOutcome = true
				return "", ""
			}
			if t.Before(st.StartedAt.Add(-vmClockSkew)) {
				continue
			}
		}
		if matchID != "" {
			if st.ResourceID == "" {
				st.AmbiguousOutcome = true
			}
			return "", ""
		}
		matchID = vid
		matchState = rowSt
	}
	return matchID, matchState
}

// adoptVM finishes a provision step with a VM found by findStepResource: an
// active VM completes the step; any other state (creating, error_creating)
// is recorded for stack_destroy and stops the job — it is billed, and
// marking it done would hand a broken VM to the steps after it.
func (s *Registry) adoptVM(ctx context.Context, job *stack.Job, st *stack.Step, id, state string) {
	switch strings.ToLower(state) {
	case "running", "active":
		s.finalizeStep(ctx, job, st, id)
	default:
		st.ResourceID = id
		failStep(job, st, clierrors.CodeVMProvisionFailed, fmt.Sprintf("%s: VM %s found in state %q (kept for stack_destroy)", st.Key, id, state))
	}
}

type stackAccessKey struct{}

type stackAccessSource struct {
	project    string
	ref        stack.VMAccess
	job        *stack.Job
	step       *stack.Step
	bound      bool
	unknown    bool
	restricted bool
}

// Persist the identity of this request before a crash can lose its response.
func bindStackVMRequest(ctx context.Context, marker string) error {
	src, _ := ctx.Value(stackAccessKey{}).(*stackAccessSource)
	if src == nil || src.job == nil || marker == "" {
		return nil
	}
	src.job.Status = "running"
	src.step.Interrupted, src.step.VMRequest = true, marker
	src.bound = true
	src.record(src.job, src.step.Key, config.VMAccessPath(src.ref.ID))
	return stackStorageError(src.job.Save(), src.restricted)
}

func noteUnknownStackVM(ctx context.Context) {
	if src, _ := ctx.Value(stackAccessKey{}).(*stackAccessSource); src != nil {
		src.unknown = true
	}
}

// Capture the identity of the engine that supplied the file, even if a later
// poll loads a different profile. Tool arguments cannot supply this binding.
func noteStackVMAccess(ctx context.Context, eng *engine.Engine, id string) {
	if src, _ := ctx.Value(stackAccessKey{}).(*stackAccessSource); src != nil && id != "" {
		src.project = eng.Config.ProjectID
		src.ref = stack.VMAccess{ID: id, Owner: eng.Maker().VMAccessOwner()}
	}
}

func (src stackAccessSource) record(job *stack.Job, step, path string) {
	if src.project == "" || src.ref.Owner == "" || config.VMAccessPath(src.ref.ID) != path || path == "" {
		return
	}
	if job.ProjectID == "" {
		job.ProjectID = src.project
	}
	if job.ProjectID != src.project {
		return
	}
	if job.VMAccess == nil {
		job.VMAccess = map[string]stack.VMAccess{}
	}
	job.VMAccess[step] = src.ref
}

func (s *Registry) compactJob(ctx context.Context, job *stack.Job) map[string]any {
	var owner string
	if len(job.VMAccess) != 0 && job.ProjectID != "" {
		if eng, err := s.engineFor(ctx, nil); err == nil && eng != nil && eng.Config.ProjectID == job.ProjectID {
			owner = eng.Maker().VMAccessOwner()
		}
	}
	return job.Compact(vmAccessModeOf(ctx) == VMAccessPersonal, owner)
}

// Keep access already issued by a VM step if saving or polling the job fails.
func stackAccessError(err error, compact map[string]any) string {
	fields := map[string]any{}
	for _, k := range []string{"access_files", "access_files_note", "passwords"} {
		if v, ok := compact[k]; ok {
			fields[k] = v
			fields["job_id"] = compact["job_id"]
		}
	}
	return errAnswer(err, fields)
}

// failStep ends a step and its job in error: msg is the job's error, reason
// the class of what ended it (a code of internal/errors; "" — the tool
// answered none — is API_ERROR), which stack_status names in error_reasons
// (G140-5). Every step that ends in error ends here.
func failStep(job *stack.Job, st *stack.Step, reason, msg string) {
	if reason == "" {
		reason = clierrors.CodeAPIError
	}
	st.Status, st.Reason = "error", reason
	job.Error, job.Status = msg, "error"
}

// maxStepAttempts bounds create retries per step (transient-error tolerance).
const maxStepAttempts = 4

// maxStepMissing and stepMissingFor bound how long a waiting step may not
// find its resource by its id before the step ends: so many misses, and so
// long since the first. A read right after a create may lag behind it,
// and a client that polls stack_status often would spend a count alone in
// seconds («Риск», 230, У2). stepMissingFor is a hypothesis until a probe
// measures the lag of the platform's reads after a create.
const (
	maxStepMissing = 4
	stepMissingFor = 10 * time.Minute
)

// stepMissing counts a crank that did not find the resource of waiting
// step st by its id (why says how; check is the read that would tell),
// and ends the step once the misses reach maxStepMissing and stepMissingFor
// has passed since the first: the step does not wait on the resource
// forever, nor end done with an output that is not there. The answer says
// what is known — not found by its id — not that the resource is gone: it
// may be there and billed, and stack_destroy of the job removes it by its
// id («Риск», 230, У1). It reports whether the step ended.
func stepMissing(job *stack.Job, st *stack.Step, why, check, reason string) bool {
	// The first miss is a value of the answer (the detail, the text the
	// step ends with): internal/clock. The limit is counted from it on the
	// same clock, as restoreHeldLimit is.
	if st.Missing == 0 {
		st.MissingSince = clock.Now()
	}
	st.Missing++
	st.Detail = fmt.Sprintf("%s (%d since %s)", why, st.Missing, st.MissingSince.UTC().Format(time.RFC3339))
	if st.Missing < maxStepMissing || clock.Since(st.MissingSince) < stepMissingFor {
		return false
	}
	what := "not found by its id"
	if reason != clierrors.CodeNotFound {
		what = "not read by its id (" + reason + ")"
	}
	target := "resource of the step"
	if st.ResourceID != "" {
		target = "resource " + quoteCloud(st.ResourceID) + " of the step"
	}
	failStep(job, st, reason, fmt.Sprintf(
		"%s: %s %s: %s, %d times since %s; no new one was made. "+
			"Whether it is there, %s tells; stack_destroy of this job removes what the job made by id, and one that is not there any more is not an error to it — whether to remove it, ask the person; "+
			"a new plan with the same names is refused while that resource is there",
		st.Key, target, what, why, st.Missing, st.MissingSince.UTC().Format(time.RFC3339), check))
	return true
}

// foundAgain resets the misses of step st: its resource is read by its id.
func foundAgain(st *stack.Step) {
	st.Missing, st.MissingSince = 0, time.Time{}
}

// stepRead reads the resource of step st by its id, with the read of its
// own kind among the reads of its operation's resource (operationReads of
// its PollTool: tg_create — tg_get), else with those reads in order: found
// when one reads it; ok false when no read can tell — the operation has no
// read, or a read failed otherwise than NOT_FOUND, whose reason says why
// (then the id is not checked, and the step does not end done on it:
// Астра, #1830, #1866; «Риск», 239). check is the addressed read the
// answer names.
func (s *Registry) stepRead(ctx context.Context, st *stack.Step) (card map[string]any, found, ok bool, reason, check string, noState bool) {
	reads := operationReads[st.PollTool]
	own := strings.TrimSuffix(st.Tool, "_create") + "_get"
	for _, r := range reads {
		if r.tool == own {
			// Another kind's read of the same operation says nothing of
			// this step's resource («Риск», 239, У2).
			reads = []resourceRead{r}
			break
		}
	}
	if len(reads) == 0 {
		return nil, false, false, "", "", false
	}
	check = reads[0].tool + " " + reads[0].arg + "=" + quoteCloud(st.ResourceID)
	for _, r := range reads {
		res, err := s.callTool(ctx, r.tool, map[string]any{r.arg: st.ResourceID})
		if err == nil {
			return res, true, true, "", check, r.noState != ""
		}
		if reason, _ = res["reason"].(string); reason != clierrors.CodeNotFound {
			if reason == "" {
				reason = clierrors.CodeAPIError
			}
			return nil, false, false, reason, check, r.noState != ""
		}
	}
	return nil, false, true, clierrors.CodeNotFound, check, reads[0].noState != ""
}

// isPendingResourceStatus reports a resource status that means creation or
// update is still in progress (not yet ready and not failed).
func isPendingResourceStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "CREATING", "UPDATING", "PENDING", "PROVISIONING", "STARTING", "IN_PROGRESS", "INITIALIZING", "BUILDING":
		return true
	}
	return false
}

// stackCrankInterval is the pause between cranks inside one stack_status
// call. A variable only so that tests can shorten it.
var stackCrankInterval = 8 * time.Second

// isTerminalFail reports whether a resource status means it will never become
// ready (a failed create) — so the orchestrator stops waiting and fails the job
// instead of polling forever. Covers pg/kafka/redis (FAILED/ERASED) and k8s.
func isTerminalFail(status string) bool {
	u := strings.ToUpper(status)
	return strings.Contains(u, "FAIL") || strings.Contains(u, "ERROR") || strings.Contains(u, "ERASED")
}

// isDeletingOrGoneStatus reports a resource status that means the resource is
// being deleted or already removed and therefore cannot become ready.
func isDeletingOrGoneStatus(status string) bool {
	u := strings.ToUpper(strings.TrimSpace(status))
	return u == "DELETING" || strings.HasSuffix(u, "_DELETING") || statusGone(u)
}

// opStepReady reports whether a recovered ReadyKind="op" resource card has a
// confirmed ready status. Artifact Registry requires strictly ACTIVE.
func opStepReady(tool, status string) bool {
	u := strings.ToUpper(strings.TrimSpace(status))
	if u == "" {
		return false
	}
	switch tool {
	case "ar_create":
		return u == "ACTIVE"
	default:
		switch u {
		case "ACTIVE", "READY", "RUNNING", "CREATED", "AVAILABLE", "ENABLED", "ONLINE":
			return true
		}
		return false
	}
}

// A status step normally follows the resource itself. If the service
// returned only an operation ID, use the operation declared by its create.
func stepOperation(st *stack.Step) string {
	if st.ReadyKind == "status" {
		return decls[st.Tool].Created.op
	}
	return st.PollTool
}

// pollStepOperation reports a successful completion. A live operation is
// positive progress, even after a long wait. An unreadable operation uses
// the same count and elapsed-time limits as an unreadable resource.
func (s *Registry) pollStepOperation(ctx context.Context, job *stack.Job, st *stack.Step) bool {
	tool := stepOperation(st)
	op, err := s.callTool(ctx, tool, map[string]any{"operation_id": st.OpID})
	if ctx.Err() != nil {
		return false
	}
	done, known := op["done"].(bool)
	opID := stringArg(op, "id")
	if err != nil || !known || opID != "" && !sameResourceID(opID, st.OpID) {
		reason := clierrors.CodeAPIError
		if err != nil {
			reason = firstNonEmptyStr(stringArg(op, "reason"), reason)
		}
		stepMissing(job, st, i18n.Tf("%s could not confirm the operation (%s)", "%s не подтвердил операцию (%s)", tool, reason), tool, reason)
		return false
	}
	if !done {
		foundAgain(st)
		st.Detail = i18n.T("operation in progress", "операция выполняется")
		return false
	}
	if msg, _, failed := opFailure(op["error"]); failed || !isOpOKError(op["error"]) {
		detail := i18n.T("operation failed", "операция завершилась ошибкой")
		if message, _ := msg.(string); message != "" {
			detail += ": " + quoteCloud(message)
		}
		failStep(job, st, clierrors.CodeAPIError, st.Key+": "+detail)
		return false
	}
	if st.ResourceID == "" && (st.ReadyKind == "status" || tool == "lb_operation") {
		if id, ok := validCloudID(firstStr(op, "resource_id", "resourceId")); ok {
			st.ResourceID = id
		}
	}
	return true
}

// Kubernetes also returns the fully qualified object status. Other
// prefixes, including negative statuses such as NOT_READY, are not ready.
func clusterStepReady(st *stack.Step, status string) bool {
	status = strings.ToUpper(strings.TrimSpace(status))
	if st.Tool == "k8s_create" {
		status = strings.TrimPrefix(status, "OBJECT_STATUS_")
	}
	return st.ReadyValue != "" && status == st.ReadyValue
}

// finalizeStep transitions a step to its resolved state given a resource id that
// was either just created or ADOPTED during reconcile (create response failed but
// the resource exists). ReadyKind decides whether it's done or still needs a wait.
func (s *Registry) finalizeStep(ctx context.Context, job *stack.Job, st *stack.Step, id string) {
	st.ResourceID = id
	switch st.ReadyKind {
	case "status":
		st.Status = "waiting" // resource exists; poll its status on later cranks
	case "op":
		// Verify recovered op-based resources through the unified waiting/stepRead
		// readiness path (GET by ID) instead of marking done directly.
		st.OpID = ""
		st.Status = "waiting"
	default:
		job.Outputs[st.Key] = id
		st.Status = "done"
	}
}

// advance is ONE crank: poll in-flight async steps and start ready pending steps,
// looping until no further progress is possible this turn. Persists nothing (the
// caller saves). Returns quickly — long async waits (PG READY) span cranks.
func (s *Registry) advance(ctx context.Context, job *stack.Job) {
	for progress := true; progress; {
		progress = false
		for _, st := range job.Steps {
			if ctx.Err() != nil {
				// The call was cancelled: every further tool call would fail
				// on the context, burn an attempt and be reported as a cloud
				// error. The job is saved as it is; the next crank goes on.
				return
			}
			switch st.Status {
			case "done", "error":
				continue

			case "waiting":
				if st.ReadyKind == "op" {
					if st.OpID == "" {
						if st.ResourceID == "" {
							failStep(job, st, clierrors.CodeAPIError, st.Key+": missing operation id")
							return
						}
						card, found, _, reason, check, noState := s.stepRead(ctx, st)
						if check == "" {
							failStep(job, st, clierrors.CodeAPIError, st.Key+": missing operation id")
							return
						}
						if !found {
							if stepMissing(job, st, check+" answers "+reason, check, reason) {
								return
							}
							continue
						}
						status := firstNonEmptyStr(stringArg(card, "status"), stringArg(card, "state"))
						switch {
						case isTerminalFail(status) || isDeletingOrGoneStatus(status):
							failStep(job, st, clierrors.CodeAPIError, fmt.Sprintf("%s: resource reached terminal status %s", st.Key, quoteCloud(status)))
							return
						case noState || opStepReady(st.Tool, status):
							foundAgain(st)
							job.Outputs[st.Key] = st.ResourceID
							if st.Key == "lb" {
								if ext, ok := card["external_address"].(map[string]any); ok {
									if ip, _ := ext["ipv4"].(string); ip != "" {
										job.Outputs["lb_external_ip"] = ip
									}
								}
							}
							st.Status = "done"
							progress = true
							continue
						case isPendingResourceStatus(status):
							foundAgain(st)
							st.Detail = "status=" + status
							continue
						default:
							why := "unexpected resource status " + quoteCloud(status)
							if strings.TrimSpace(status) == "" {
								why = "resource status is not ready"
							}
							if stepMissing(job, st, why, check, clierrors.CodeAPIError) {
								return
							}
							continue
						}
					}
					if !s.pollStepOperation(ctx, job, st) {
						if st.Status == "error" {
							return
						}
						continue
					}
					// Only look up the name when neither the create nor
					// the operation identified the resource.
					if st.ResourceID == "" {
						st.ResourceID = s.findStepID(ctx, st)
						if st.ResourceID == "" {
							st.UnknownOutcome = true
							if stepMissing(job, st, i18n.T("the operation is done but the resource ID is not confirmed", "операция завершена, но ID ресурса не подтверждён"), st.PollTool, clierrors.CodeAPIError) {
								return
							}
							continue
						}
					} else if _, found, _, reason, check, _ := s.stepRead(ctx, st); check != "" && !found {
						// A completed operation cannot publish an ID that
						// its own resource read could not verify.
						if stepMissing(job, st, "the operation is done, "+check+" answers "+reason, check, reason) {
							return
						}
						continue
					}
					foundAgain(st)
					st.UnknownOutcome = false
					id := st.ResourceID
					job.Outputs[st.Key] = id
					if st.Key == "lb" {
						if lb, e := s.callTool(ctx, "lb_get", map[string]any{"id": id}); e == nil {
							if ext, ok := lb["external_address"].(map[string]any); ok {
								if ip, _ := ext["ipv4"].(string); ip != "" {
									job.Outputs["lb_external_ip"] = ip
								}
							}
						}
					}
					st.Status = "done"
					progress = true
				} else if st.ReadyKind == "status" {
					if st.ResourceID == "" && st.OpID != "" && !s.pollStepOperation(ctx, job, st) {
						if st.Status == "error" {
							return
						}
						continue
					}
					if st.ResourceID == "" {
						st.ResourceID = s.findStepID(ctx, st)
						if st.ResourceID == "" {
							st.UnknownOutcome = true
							if stepMissing(job, st, i18n.T("cluster ID not confirmed", "ID кластера не подтверждён"), decls[st.Tool].Created.list, clierrors.CodeAPIError) {
								return
							}
							continue
						}
					}
					st.UnknownOutcome = false
					cl, err := s.callTool(ctx, st.StatusTool, map[string]any{st.StatusArg: st.ResourceID})
					if err != nil {
						// A persistent miss ends the step with the read's reason.
						reason, _ := cl["reason"].(string)
						if reason == "" {
							reason = clierrors.CodeAPIError
						}
						check := fmt.Sprintf("%s %s=%s", st.StatusTool, st.StatusArg, quoteCloud(st.ResourceID))
						if stepMissing(job, st, st.StatusTool+" answers "+reason, check, reason) {
							return
						}
					}
					if err == nil {
						foundAgain(st)
						status, _ := cl[st.StatusField].(string)
						if status == "" {
							status, _ = cl["status"].(string)
						}
						switch {
						case clusterStepReady(st, status):
							job.Outputs[st.Key] = st.ResourceID
							st.Status = "done"
							progress = true
						case isTerminalFail(status) || isDeletingOrGoneStatus(status):
							// FAILED/ERROR/ERASED — never reaches READY; fail the
							// job instead of polling forever.
							failStep(job, st, clierrors.CodeAPIError, fmt.Sprintf("%s: cluster reached terminal status %s", st.Key, quoteCloud(status)))
							return
						default:
							st.Detail = "status=" + quoteCloud(status)
						}
					}
				}

			case "pending":
				if !depsDone(st, job) {
					continue
				}
				if st.UnknownOutcome || st.AmbiguousOutcome {
					// A previous write left the client with an unknown or ambiguous
					// outcome (408, 5xx, dropped connection). Subsequent polls only
					// read/reconcile; never send a second POST automatically.
					id, state := st.ResourceID, ""
					if id == "" {
						id, state = s.findStepResource(ctx, st)
					}
					if ctx.Err() != nil {
						return
					}
					if id != "" {
						st.UnknownOutcome = false
						st.AmbiguousOutcome = false
						st.Interrupted = false
						foundAgain(st)
						if st.Tool == "provision" && state != "" {
							s.adoptVM(ctx, job, st, id, state)
							if job.Failed() {
								return
							}
						} else {
							s.finalizeStep(ctx, job, st, id)
						}
						st.Detail = "adopted after an unknown create outcome"
						progress = true
						continue
					}
					check := st.Tool
					if f, ok := stepFinder(st); ok {
						check = f.list
					}
					if st.AmbiguousOutcome {
						st.UnknownOutcome = true
						if stepMissing(job, st, ambiguousStepDetail(), check, clierrors.CodeAPIError) {
							return
						}
						continue
					}
					if networkCreate(st.Tool) {
						read := everySendIsAChange[st.Tool].read
						st.Detail = i18n.Tf("An earlier request may still take effect. Check %s. If another send is needed, use %s directly and ask the person for fresh approval.",
							"Предыдущий запрос ещё может вступить в силу. Проверьте %s. Если нужна повторная отправка, вызовите %s напрямую и запросите новое согласие человека.", read, st.Tool)
						failStep(job, st, clierrors.ReasonInterrupted, st.Detail)
						return
					}
					if stepMissing(job, st, i18n.T("creation not yet confirmed", "создание ещё не подтверждено"), check, clierrors.CodeNotFound) {
						return
					}
					continue
				}
				resumed := st.Interrupted
				if st.Interrupted {
					// The previous create was cut off and may have reached the
					// cloud: adopt what it made instead of creating it twice.
					id, state := st.ResourceID, ""
					if id == "" {
						id, state = s.findStepResource(ctx, st)
					}
					if ctx.Err() != nil {
						return
					}
					if id == "" && st.VMRequest != "" {
						stepMissing(job, st, i18n.T("VM creation not yet confirmed", "создание ВМ ещё не подтверждено"), "vm_list", clierrors.CodeNotFound)
						return
					}
					st.Interrupted = false
					if id != "" {
						st.AmbiguousOutcome = false
						if st.Tool == "provision" && state != "" {
							s.adoptVM(ctx, job, st, id, state)
							if job.Failed() {
								return
							}
						} else {
							s.finalizeStep(ctx, job, st, id)
						}
						st.Detail = "adopted after an interrupted create"
						progress = true
						continue
					}
					if st.AmbiguousOutcome {
						st.UnknownOutcome = true
						st.Detail = ambiguousStepDetail()
						continue
					}
				}
				if _, findable := stepFinder(st); st.StartedAt.IsZero() && !resumed && st.Tool != "provision" && findable {
					// Before the step's first create: a resource with its
					// name now is not the job's. Without this, a retry after
					// an attempt that failed before its create found it by
					// name below and adopted it — stack_destroy would delete
					// a user's cluster (final audit, stage 1). Whatever the
					// name finds after this point the step made itself. A
					// VM is matched by its creation time instead.
					id, err := s.takenByName(ctx, st)
					if err != nil {
						st.Detail = "check the name is free: " + err.Error()
						continue // pending: the next pass checks again
					}
					if id != "" {
						f, _ := stepFinder(st)
						// A taken name, as a create refuses one (D28).
						failStep(job, st, clierrors.CodeUsage, fmt.Sprintf("%s: %q is already taken by an existing resource (%s) — rename it in the manifest, or remove the existing one", st.Key, f.name, quoteCloud(id)))
						return
					}
				}
				if st.StartedAt.IsZero() {
					st.StartedAt = clock.Now()
				}
				args := substituteRefs(st.Args, job.Outputs)
				// stack_apply was confirmed for the whole stack. Jobs planned
				// before provision and s3_put got their gates lack the flag.
				args["confirmed"] = true
				if st.Tool == "provision" && st.ResourceID != "" {
					// The repeat goes on with the step's VM and no other: a VM
					// gone since is refused, not made again (D102; «Риск»,
					// conclusion 216, У2).
					args["vm_id"] = st.ResourceID
				}
				hadPossibleCreate := st.MayHaveCreated()
				tracker := &stepExecTracker{}
				stepCtx := context.WithValue(ctx, stepExecKey{}, tracker)
				stepCtx = httpretry.CountWrites(stepCtx, func() (bool, error) {
					if err := httpretry.NoteWrite(ctx); err != nil {
						return false, err
					}
					st.WriteSent = true
					return true, nil
				})
				source := stackAccessSource{job: job, step: st, restricted: s.projectBound}
				if st.Tool == "provision" {
					stepCtx = context.WithValue(stepCtx, stackAccessKey{}, &source)
				}
				res, err := s.callTool(stepCtx, st.Tool, args)
				if tracker.intentID != "" && networkCreate(st.Tool) {
					st.IntentID = tracker.intentID
				}
				writes, _ := httpretry.Writes(stepCtx)
				preWriteFail := tracker.usedGate && !tracker.executed && writes == 0
				noVM := source.bound && !source.unknown && createdID(st.Tool, res) == ""
				if st.Tool == "provision" {
					path := firstStr(res, "access_file")
					source.record(job, st.Key, path)
					if source.ref.ID != "" && path == "" && job.VMAccess[st.Key] == source.ref {
						delete(job.VMAccess, st.Key)
					}
					if source.unknown && st.VMRequest != "" {
						if writes > 0 {
							st.UnknownOutcome = true
						}
						st.Detail = i18n.T("VM creation not yet confirmed", "создание ВМ ещё не подтверждено")
						return
					}
					st.Interrupted = false
					if noVM {
						st.VMRequest, st.StartedAt = "", time.Time{}
					}
					if pw := firstStr(res, "password"); pw != "" && vmAccessModeOf(ctx) == VMAccessPersonal {
						job.ShowPassword(st.Key, pw)
					}
				}
				if networkCreate(st.Tool) && stringArg(res, "status") == "confirmation_required" && (res["interrupted"] != nil || res["going_on"] != nil) {
					read := everySendIsAChange[st.Tool].read
					st.Detail = i18n.Tf("An earlier request may still take effect. Check %s. If another send is needed, use %s directly and ask the person for fresh approval.",
						"Предыдущий запрос ещё может вступить в силу. Проверьте %s. Если нужна повторная отправка, вызовите %s напрямую и запросите новое согласие человека.", read, st.Tool)
					failStep(job, st, clierrors.ReasonInterrupted, st.Detail)
					return
				}
				if st.Tool == "snat_create" && stringArg(res, "existing_id") != "" {
					if writes > 0 {
						st.WriteSent = true
						st.UnknownOutcome = true
						st.Attempts++
					}
					failStep(job, st, clierrors.CodeUsage, i18n.T("A gateway already exists. Check snat_list before changing it.", "Шлюз уже существует. Проверьте snat_list перед изменением."))
					return
				}
				if done, _ := res["done"].(bool); err != nil && done && st.PollTool == "lb_operation" {
					st.OpID = stringArg(res, "operation_id")
					st.ResourceID = createdID(st.Tool, res)
					failStep(job, st, clierrors.CodeAPIError, st.Key+": "+err.Error())
					return
				}
				if err != nil && ctx.Err() != nil {
					// Preserve an accepted identity even if the caller cancelled
					// before the nested tool could finish. Otherwise only an
					// unsent or definitively refused request can be tried again.
					if id, ok := validCloudID(createdID(st.Tool, res)); ok {
						st.ResourceID = id
					}
					if id, ok := validCloudID(firstStr(res, "operation_id")); ok {
						st.OpID = id
					}
					switch {
					case st.ReadyKind != "" && (st.OpID != "" || st.ResourceID != ""):
						st.Status = "waiting"
					case st.ResourceID != "":
						st.Interrupted = true
					case writes > 0 && !noVM && !createRefused(res, err) && apiStatus(err) != http.StatusTooManyRequests:
						st.Interrupted, st.UnknownOutcome = true, true
						st.AmbiguousOutcome = tracker.ambiguous
					case !hadPossibleCreate:
						st.StartedAt = time.Time{}
					}
					st.Detail = "interrupted: " + err.Error()
					return
				}
				if err != nil {
					st.Detail = err.Error()
					// The class of the refusal, as its tool answered it, for
					// the branches below that end the step on it (G140-5).
					reason, _ := res["reason"].(string)
					if preWriteFail {
						// Failed inside the tool's read-only planner before any
						// write left the client (e.g. 408 on pg ListVersions):
						// nothing was created, so never adopt a same-named
						// resource and keep MayHaveCreated false.
						st.ReadAttempts++
						if !st.WriteSent && !st.Interrupted && st.ResourceID == "" {
							st.StartedAt = time.Time{}
						}
						if ex := firstStr(res, "existing_id"); ex != "" && !resumed {
							failStep(job, st, reason, fmt.Sprintf("%s: %s — rename it in the manifest, or remove the existing one (%s); "+
								"if an earlier attempt of this step created it, delete it or keep it: the stack does not adopt it by name", st.Key, err.Error(), ex))
							return
						}
						if !resumed && st.ReadAttempts == 1 && createRefused(res, err) {
							failStep(job, st, reason, fmt.Sprintf("%s: %s", st.Key, err.Error()))
							return
						}
						if st.ReadAttempts >= maxStepAttempts {
							failStep(job, st, reason, fmt.Sprintf("%s: %s (after %d attempts)", st.Key, err.Error(), st.ReadAttempts))
							return
						}
						continue
					}
					// The tool named what it made although the call failed
					// (provision: a VM in error_creating or not active in
					// time). It exists and is billed: record it for
					// stack_destroy and stop — a retry would create another.
					if id := createdID(st.Tool, res); id != "" {
						st.Attempts++
						st.ResourceID = id
						failStep(job, st, reason, fmt.Sprintf("%s: %s (resource %s kept for stack_destroy)", st.Key, err.Error(), quoteCloud(id)))
						return
					}
					// The tool refused a name a resource already has
					// (existing_id; release audit, L-32). Unless the step
					// resumes after a cut-off create, that resource is not
					// known to be the job's: adopting it by name below would
					// hand it to stack_destroy. Only on the first try it was
					// refused; a retry after an attempt that failed before
					// its create adopted a user's cluster the same way
					// (final audit, stage 1). An attempt whose create did go
					// through with its answer lost leaves its resource
					// named here, for the user to keep or delete.
					// The step's own resource (the VM a repeat of provision
					// goes on with, D102) is gone: final at once. Neither a
					// resource found by name nor another create is the
					// step's (Астра, #1766; «Риск», 216).
					// VM_NOT_FOUND says the step's VM is gone; NOT_FOUND may
					// be about another thing (an image), the resource still
					// there: kept for stack_destroy («Риск», 222, У1).
					switch {
					case st.ResourceID == "":
					case reason == clierrors.CodeVMNotFound:
						st.Attempts++
						failStep(job, st, reason, fmt.Sprintf("%s: %s (resource %s of the step is gone; no new one was made)", st.Key, err.Error(), quoteCloud(st.ResourceID)))
						return
					case reason == clierrors.CodeNotFound:
						st.Attempts++
						failStep(job, st, reason, fmt.Sprintf("%s: %s (resource %s of the step kept for stack_destroy; no new one was made)", st.Key, err.Error(), quoteCloud(st.ResourceID)))
						return
					}
					if ex := firstStr(res, "existing_id"); ex != "" && !resumed && !hadPossibleCreate {
						st.RefusedAttempts++
						failStep(job, st, reason, fmt.Sprintf("%s: %s — rename it in the manifest, or remove the existing one (%s); "+
							"if an earlier attempt of this step created it, delete it or keep it: the stack does not adopt it by name", st.Key, err.Error(), quoteCloud(ex)))
						return
					}
					// The cloud refused the create on purpose — the call is
					// wrong (USAGE), names what is not there (NOT_FOUND), or
					// got a 4xx — and nothing was made: a retry meets the same
					// refusal, and a resource of the step's name is not the
					// step's (G130-04, G130-24; D41). RefusedAttempts stays
					// separate from Attempts so MayHaveCreated remains false.
					if !resumed && !hadPossibleCreate && createRefused(res, err) {
						st.RefusedAttempts++
						failStep(job, st, reason, fmt.Sprintf("%s: %s", st.Key, err.Error()))
						return
					}
					// 429 Too Many Requests is a definite server refusal (nothing
					// created) that remains retryable on later cranks without
					// adopting any unrelated resource by name or marking
					// MayHaveCreated true.
					if apiStatus(err) == http.StatusTooManyRequests || reason == clierrors.CodeAPIRateLimited || (tracker.usedGate && writes == 0) {
						st.RefusedAttempts++
						if st.RefusedAttempts >= maxStepAttempts {
							failStep(job, st, reason, fmt.Sprintf("%s: %s (after %d attempts)", st.Key, err.Error(), st.RefusedAttempts))
							return
						}
						continue
					}
					st.Attempts++
					if tracker.ambiguous && st.ResourceID == "" {
						st.AmbiguousOutcome = true
					}
					// Reconcile before holding: a create can fail the RESPONSE yet
					// succeed server-side (e.g. 408 or 504 after the backend
					// applied it). If the resource now exists uniquely by name,
					// ADOPT it — never blindly retry a create (that would
					// double-provision).
					if id, state := s.findStepResource(ctx, st); id != "" {
						st.UnknownOutcome = false
						st.AmbiguousOutcome = false
						if st.Tool == "provision" {
							s.adoptVM(ctx, job, st, id, state)
							if job.Failed() {
								return
							}
						} else {
							s.finalizeStep(ctx, job, st, id)
						}
						progress = true
						continue
					}
					// The write may have been accepted while the list lags.
					// Record UnknownOutcome for both regular and network steps so
					// later cranks only reconcile (never re-POST) and stack_destroy
					// never prematurely marks the job destroyed.
					st.WriteSent = true
					st.UnknownOutcome = true
					if st.AmbiguousOutcome {
						st.Detail = ambiguousStepDetail()
					}
					if _, findable := stepFinder(st); !findable && st.Tool != "provision" {
						failStep(job, st, reason, fmt.Sprintf("%s: %s (create request was sent with unknown outcome; check the cloud before retrying)", st.Key, err.Error()))
						return
					}
					continue
				}
				if st.Tool == "provision" && firstStr(res, "status") == "creating" {
					// The VM is made and still coming up when the call's
					// budget ended (D69): neither made nor failed. The step
					// stays pending with its VM, for stack_destroy; the next
					// crank repeats provision, which adopts the VM and
					// finishes it. No attempt is used.
					st.ResourceID = firstStr(res, "vm_id")
					st.Detail = fmt.Sprintf("VM %s is %s; the next stack_status finishes it", quoteCloud(st.ResourceID), quoteCloud(firstStr(res, "vm_status")))
					continue
				}
				if st.ReadyKind == "" {
					// synchronous — capture what it made (Decl.Created) and
					// finish. An answer that names nothing is not success:
					// the step made something billed or nothing, and only
					// its name can tell (G13-14: it was "ok", and
					// stack_destroy kept the SNAT gateway).
					id := createdRef(st.Tool, args, res)
					if id == "" {
						id, _ = s.findStepResource(ctx, st)
					}
					if id == "" {
						failStep(job, st, clierrors.CodeAPIError, fmt.Sprintf("%s: %s answered no id of what it made, and its name finds nothing", st.Key, st.Tool))
						return
					}
					job.Outputs[st.Key] = id
					st.ResourceID = id
					st.Status = "done"
				} else {
					// async — remember the op and wait on subsequent cranks;
					// the id, when the answer gives it (k8s: cluster_id),
					// lets stack_destroy delete what is still being made.
					st.OpID = firstStr(res, "operation_id")
					st.ResourceID = createdID(st.Tool, res)
					st.Status = "waiting"
				}
				progress = true
			}
		}
	}

	// terminal check
	if job.Failed() {
		return
	}
	allDone := true
	for _, st := range job.Steps {
		if st.Status != "done" {
			allDone = false
			break
		}
	}
	if allDone {
		job.Status = "done"
	} else {
		job.Status = "running"
	}
}

// createRefused reports a step create the cloud refused on purpose: its
// answer's reason is USAGE, NOT_FOUND or CONFIG_INVALID, or the error
// carries a 4xx status other than 408 and 429. Unlike lostCreate (which
// via intent.DefiniteRefusal treats 429 as a definite refusal and 408 as
// an unknown outcome, D42), a stack step excludes 429 as well so
// rate-limited creates can be retried. No status, 408, 429, or 5xx is
// not a refusal here.
func createRefused(res map[string]any, err error) bool {
	switch reason, _ := res["reason"].(string); reason {
	case clierrors.CodeUsage, clierrors.CodeNotFound, clierrors.CodeConfigInvalid,
		clierrors.CodeAuthFailed, clierrors.CodeAuthExpired:
		return true
	}
	st := apiStatus(err)
	return definiteRefusal(err) && st != http.StatusTooManyRequests
}

func firstStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// --- handlers ---

// unknownPathsNamed is how many unknown paths a refusal of a manifest
// names: all at once, so a caller fixes them in one round, but not an
// answer without bound (D108; «Риск», 186, У9).
const unknownPathsNamed = 20

// unknownManifestFields is the refusal of a manifest with fields its type
// does not have: each path with the nearest name, then the fields of each
// level once, in the error and in unknown_fields and known_fields (D108;
// «Риск», 186, У1, У9). The names are the caller's text: quoted
// (fieldSegment) and marked untrusted (Decl.Untrusted).
func unknownManifestFields(unknown []unknownField) string {
	more := 0
	if len(unknown) > unknownPathsNamed {
		more, unknown = len(unknown)-unknownPathsNamed, unknown[:unknownPathsNamed]
	}
	var paths, levels []string
	known := map[string][]string{}
	for _, u := range unknown {
		p := u.Path
		if u.Nearest != "" {
			p += i18n.Tf(" (nearest: %s)", " (ближайшее: %s)", u.Nearest)
		}
		paths = append(paths, p)
		if _, seen := known[u.level]; !seen {
			known[u.level] = u.known
			levels = append(levels, i18n.Tf("fields of %s: %s", "поля %s: %s", u.level, strings.Join(u.known, ", ")))
		}
	}
	if more > 0 {
		paths = append(paths, i18n.Tf("and %d more", "и ещё %d", more))
	}
	fields := map[string]any{"unknown_fields": unknown, "known_fields": known}
	if more > 0 {
		fields["unknown_fields_more"] = more
	}
	return errAnswer(clierrors.New(clierrors.CodeUsage,
		i18n.Tf("the manifest has fields evo does not know: %s; %s; nothing was planned", "в манифесте поля, которых evo не знает: %s; %s; план не создан",
			strings.Join(paths, ", "), strings.Join(levels, "; ")),
		i18n.T("Fix each name or drop the field: evo does not skip a field it does not know, since a typo would plan another stack. Note fields (_comment, x-…) are not taken either.",
			"Исправьте каждое имя или уберите поле: незнакомое поле evo не пропускает — опечатка спланировала бы другой стек. Поля-заметки (_comment, x-…) тоже не принимаются.")),
		fields)
}

// manifestDecodeError turns a JSON decoding error on a stack manifest into a
// localized USAGE error naming only the field path and expected type, without
// echoing caller numbers or raw English decoder text.
func manifestDecodeError(err error) error {
	hint := i18n.T("Fix the field type in the manifest and try again.", "Исправьте тип поля в манифесте и повторите попытку.")
	var ute *json.UnmarshalTypeError
	if errors.As(err, &ute) {
		path := "manifest"
		if ute.Field != "" {
			path += "." + ute.Field
		}
		var msg string
		if ute.Type != nil {
			switch ute.Type.Kind() {
			case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
				reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
				msg = i18n.Tf("invalid manifest: %s must be an integer", "неверный манифест: %s должно быть целым числом", path)
			case reflect.Float32, reflect.Float64:
				msg = i18n.Tf("invalid manifest: %s must be a number", "неверный манифест: %s должно быть числом", path)
			case reflect.Bool:
				msg = i18n.Tf("invalid manifest: %s must be a boolean", "неверный манифест: %s должно быть логическим значением", path)
			case reflect.String:
				msg = i18n.Tf("invalid manifest: %s must be a string", "неверный манифест: %s должно быть строкой", path)
			case reflect.Slice, reflect.Array:
				msg = i18n.Tf("invalid manifest: %s must be a list", "неверный манифест: %s должно быть списком", path)
			case reflect.Struct, reflect.Pointer, reflect.Map:
				msg = i18n.Tf("invalid manifest: %s must be an object", "неверный манифест: %s должно быть объектом", path)
			default:
				msg = i18n.Tf("invalid manifest: %s has an invalid value type", "неверный манифест: у %s неверный тип значения", path)
			}
		} else {
			msg = i18n.Tf("invalid manifest: %s has an invalid value type", "неверный манифест: у %s неверный тип значения", path)
		}
		return clierrors.New(clierrors.CodeUsage, msg, hint)
	}
	return clierrors.New(clierrors.CodeUsage, i18n.T("invalid manifest", "неверный манифест"), hint)
}

func (s *Registry) handleStackPlan(ctx context.Context, args map[string]any) (string, bool) {
	raw, ok := args["manifest"]
	if !ok {
		return usageT("'manifest' is required (object describing the stack)", "нужен 'manifest' — объект с описанием стека"), true
	}
	// A field the manifest's type does not have would be dropped by the
	// decoding: refused here, every one at once, before any request (D108).
	if unknown := unknownFields(raw, reflect.TypeOf(stack.Manifest{}), "manifest"); len(unknown) > 0 {
		return unknownManifestFields(unknown), true
	}
	// Reject conflicting case-variants of the same logical field (e.g. "kafka"
	// and "Kafka") before decoding and normalize keys to their canonical JSON
	// names so presence checks, decoding and value validation share one input.
	canon, err := canonicalizeManifest(raw, reflect.TypeOf(stack.Manifest{}), "manifest")
	if err != nil {
		return errResult(err), true
	}
	// A scope field of the manifest given empty is refused here, at the
	// plan: decoded, it reads as «not set» and the step would work in the
	// zone or the project of the profile (D100) — or stop a stack half
	// made.
	if path := emptyScopeField(canon, "manifest"); path != "" {
		return errResult(clierrors.New(clierrors.CodeUsage,
			i18n.Tf("%s is empty; nothing was planned", "%s пустой; план не создан", path),
			i18n.Tf("Give %s a value or drop the field: an empty value is not read as «not set».",
				"Задайте %s значение или уберите поле: пустое значение не читается как «не задано».", path))), true
	}
	b, _ := json.Marshal(canon)
	var m stack.Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return errResult(manifestDecodeError(err)), true
	}
	if m.Name == "" {
		return usageT("manifest.name is required", "нужен manifest.name"), true
	}
	// A public record on a balancer without an external address points at
	// an address the internet does not reach: the stack would look done
	// and serve nothing (D64, FB15-47). The default of nlb.external stays.
	// Read nothing: refused before the cloud is asked.
	if d := m.DNS; d != nil && (d.Target == "" || d.Target == "lb") && m.NLB != nil && !m.NLB.External {
		return errResult(clierrors.New(clierrors.CodeUsage,
			i18n.T("manifest.dns.target=lb points the record at the balancer, but manifest.nlb.external is not set: the balancer gets no external address and the record would point at an address the internet does not reach; nothing was planned",
				"manifest.dns.target=lb направляет запись на балансировщик, но manifest.nlb.external не задан: у балансировщика не будет внешнего адреса, и запись укажет на адрес, недоступный из интернета; план не создан"),
			i18n.T("Set manifest.nlb.external: true, or give manifest.dns.target an address.",
				"Задайте manifest.nlb.external: true или укажите адрес в manifest.dns.target."))), true
	}
	if canonMap, _ := canon.(map[string]any); canonMap != nil {
		if err := validateStackManifest(canonMap); err != nil {
			return errResult(err), true
		}
	}
	// Normalization fills step arguments, never dependencies. Check the
	// graph before even the first flavor, image, bucket or secret lookup.
	if err := stack.Plan(m).CheckDeps(); err != nil {
		return errResult(fmt.Errorf(i18n.T("invalid manifest: %w", "неверный манифест: %w"), err)), true
	}
	if m.VM != nil {
		if err := s.checkStackVMKeys(ctx, nil); err != nil {
			return errResult(err), true
		}
	}
	// Validate + normalize the manifest BEFORE planning, so a malformed field
	// fails fast at plan time (nothing created) instead of wedging the stack in
	// "error" mid-deploy after other resources are already live.
	s3Notes, flavor, err := s.normalizeManifest(ctx, &m)
	if err != nil {
		return errResult(err), true
	}
	if err := s.checkStackSecrets(ctx, &m); err != nil {
		return errResult(err), true
	}
	var vmNote map[string]any
	if m.VM != nil {
		if vmNote, err = s.normalizeStackVM(ctx, m.VM, flavor); err != nil {
			return errResult(err), true
		}
	}
	job := stack.Plan(m)
	if s.projectBound {
		job.ProjectID = callProject(ctx)
		if !s.admitStoredProject(job.ProjectID) {
			return errResult(clierrors.ProjectRequired()), true
		}
	} else if eng, e := s.newEngine(nil); e == nil && eng != nil {
		job.ProjectID = eng.Config.ProjectID
	}
	if err := stackStorageError(job.Save(), s.projectBound); err != nil {
		return errResult(fmt.Errorf(i18n.T("persist plan: %w", "сохранение плана: %w"), err)), true
	}
	steps := make([]string, 0, len(job.Steps))
	for _, st := range job.Steps {
		steps = append(steps, st.Key)
	}
	out := map[string]any{
		"status":     "planned",
		"job_id":     job.ID,
		"project_id": job.ProjectID,
		"steps":      steps,
		"cost":       s.stackCost(ctx, job),
		// The instruction about consent, in next as deploy_plan has it
		// (A9, decision 21.10).
		"next": i18n.T("The stack is BILLABLE: show the user the steps and the cost, and on explicit approval call stack_apply with this job_id.",
			fmt.Sprintf("Стек ПЛАТНЫЙ: покажите пользователю шаги и стоимость и только после явного согласия выполните evo stack apply %s.", job.ID)),
	}
	if s.readOnly {
		out["next"] = i18n.T("Show the user the steps and the cost; creating the stack (stack_apply) needs a server without --read-only.",
			"Покажите пользователю шаги и стоимость; создать стек (stack_apply) может только сервер без --read-only.")
	}
	accessWarning := stackVMAccessWarning(ctx, job)
	if accessWarning != "" && !s.readOnly {
		out["next"] = accessWarning
	}
	// message, the field of 1.2, says the same until 2.0 (--json is kept
	// within a major, RELEASING).
	out["message"] = out["next"]
	if len(s3Notes) > 0 {
		out["s3"] = s3Notes
	}
	if vmNote != nil {
		out["vm"] = vmNote
	}
	// Warn if a prior job for this stack name still holds resources — applying now
	// would create duplicates (double billing). Point the user at stack_destroy.
	if orphans := stack.FindResourcefulJobs(m.Name, job.ID, s.admitStoredProject); len(orphans) > 0 {
		out["warning"] = i18n.Tf("%d earlier job(s) for stack %q still hold resources — applying THIS plan will create DUPLICATES. Whether to destroy them first (stack_destroy) — ask the person.",
			"прежних заданий стека %[2]q с ресурсами: %[1]d — выполнение ЭТОГО плана создаст ДУБЛИ. Удалять ли их сначала (evo stack destroy) — спросите человека.", len(orphans), m.Name)
		out["existing_jobs"] = orphans
	}
	if accessWarning != "" {
		out["warning"] = strings.TrimSpace(accessWarning + " " + stringArg(out, "warning"))
	}
	return toJSON(out), false
}

// validateStackManifest checks numeric minimums and shape rules on the
// canonicalized manifest map before normalization, cloud reads or job
// persistence, reusing the shared tool validators so explicitly passed
// non-positive or invalid values (including 0) are rejected with USAGE while
// omitted fields keep their defaults.
func validateStackManifest(canon map[string]any) error {
	section := func(name string) map[string]any {
		s, _ := canon[name].(map[string]any)
		return s
	}
	if sec := section("postgres"); sec != nil {
		if err := checkPositiveIntArgsAt("manifest.postgres", sec, "cpu", "ram", "storage_gb"); err != nil {
			return err
		}
	}
	if sec := section("kafka"); sec != nil {
		if err := checkPositiveIntArgsAt("manifest.kafka", sec, "cpu", "ram", "storage_gib", "brokers"); err != nil {
			return err
		}
	}
	if sec := section("redis"); sec != nil {
		if err := checkPositiveIntArgsAt("manifest.redis", sec, "cpu", "ram", "storage_gb", "shards"); err != nil {
			return err
		}
		if _, _, _, err := redisShape(sec); err != nil {
			return clierrors.New(clierrors.CodeUsage, fmt.Sprintf("manifest.redis: %s", err.Error()), "")
		}
	}
	for _, key := range []string{"postgres", "kafka", "redis"} {
		if sec := section(key); sec != nil {
			path := "manifest." + key + ".name"
			name := stringArg(sec, "name")
			if strings.TrimSpace(name) == "" {
				return usageErr("%s is required", "нужно указать %s", path)
			}
			if err := plainName(i18n.T("cluster", "кластер"), path, name); err != nil {
				return err
			}
		}
	}
	if sec := section("k8s"); sec != nil {
		if err := checkPositiveIntArgsAt("manifest.k8s", sec, "cpu", "ram_gb"); err != nil {
			return err
		}
		if err := checkK8sMasterCount(sec); err != nil {
			return err
		}
	}
	return nil
}

// stackKinds are the kinds of the resources the steps of a stack create,
// by the step's tool: the class of each one's price is its kind's
// (engine price classes). A step tool without a line here fails
// TestStackPlan_EveryStepHasAKind.
var stackKinds = map[string]string{
	"vpc_create":        engine.ResourceVPC,
	"pg_create":         engine.ResourcePGCluster,
	"kafka_create":      engine.ResourceKafka,
	"redis_create":      engine.ResourceRedis,
	"k8s_create":        engine.ResourceK8sCluster,
	"ar_create":         engine.ResourceARRegistry,
	"snat_create":       engine.ResourceSNAT,
	"secret_create":     engine.ResourceSecret,
	"s3_put":            engine.ResourceS3Object,
	"provision":         engine.ResourceVM,
	"tg_create":         engine.ResourceTargetGroup,
	"lb_create":         engine.ResourceLB,
	"dns_record_create": engine.ResourceDNSRecord,
}

// stackCost is the price of the resources of stack job j, as their own
// create tools name it (owner's decision 04.11): the VM and the
// PostgreSQL cluster by the preview of provision and of pg_create — the
// price-calculation API, else the rate card, and the tariff of
// PostgreSQL — and every other resource by the class of its kind. A
// resource without a price has no sum, only why; the total adds the
// priced ones and the note says what it leaves out. The planners only
// read; a planner that refuses (the VM's name taken, no subnet) leaves
// its resource without a price here, and the step refuses at apply as it
// would.
func (s *Registry) stackCost(ctx context.Context, j *stack.Job) map[string]any {
	planners := map[string]Planner{"provision": s.planProvision, "pg_create": s.planPgCreate}
	lines := []map[string]any{}
	var total float64
	unpriced := 0
	for _, st := range j.Steps {
		kind, ok := stackKinds[st.Tool]
		if !ok {
			continue
		}
		p := engine.CreatePreview{Resource: kind, Name: st.Key}
		if plan := planners[st.Tool]; plan != nil {
			// A planner reads, it never executes: the step's confirmed is
			// the gate's, not the planner's.
			if pl, err := plan(ctx, maps.Clone(st.Args)); err == nil && pl.Execute != nil {
				if pv, ok := pl.Preview["preview"].(engine.CreatePreview); ok {
					p = pv
				}
			}
		}
		if p.PriceClasses == nil {
			switch kind {
			case engine.ResourceVM:
				noPublicIP, _ := st.Args["no_public_ip"].(bool)
				public := !noPublicIP
				p.PublicIP = &public
			case engine.ResourcePGCluster:
				// The size the manifest names, priced by the same tariff as
				// pg_create's preview; without all of it, no price.
				if cpu, ram, gb := pgInt(st.Args, "cpu", 0), pgInt(st.Args, "ram", 0), pgInt(st.Args, "storage_gb", 0); cpu > 0 && ram > 0 && gb > 0 {
					p.PG = &pricing.PGSize{CPU: cpu, RAMGB: ram, StorageGB: gb, Instances: 1}
				}
			}
			p.Price()
		}
		for _, c := range p.PriceClasses {
			line := map[string]any{"component": st.Key, "resource": c.Resource, "class": c.Class}
			if c.Note != "" {
				line["note"] = c.Note
			}
			switch c.Class {
			case engine.PricePriced:
				rub := p.MonthlyRub(c.Resource)
				line["monthly_rub"], line["source"] = rub, p.Cost.Source
				total += rub
			case engine.PricePaidUnpriced:
				unpriced++
				fallthrough
			default:
				if p.TariffURL != "" {
					line["tariff_url"] = p.TariffURL
				}
			}
			lines = append(lines, line)
		}
	}
	note := i18n.T("the price-calculation API, the rate card and the tariffs; not a bill (billing_finops after apply)",
		"API расчёта цены, тарифная карта и тарифы; не счёт (billing_finops после apply)")
	if unpriced > 0 {
		note = i18n.Tf("total of the priced resources only: %d billable resource(s) have no price (class paid_unpriced; the line says why); ",
			"итог — только ресурсы с ценой: у %d платных ресурсов цены нет (класс paid_unpriced; почему — в строке); ", unpriced) + note
	}
	return map[string]any{
		"currency":          "RUB",
		"total_monthly_rub": math.Round(total*100) / 100,
		"by_component":      lines,
		"note":              note,
	}
}

// checkStackSecrets refuses a secret path that is not free: one the Secret
// Manager has, or one another stack's job may have made. The stack would
// take that secret over, and its destroy would delete it (G130-24, D41).
func (s *Registry) checkStackSecrets(ctx context.Context, m *stack.Manifest) error {
	if len(m.Secrets) == 0 {
		return nil
	}
	cli, err := s.secretClient(ctx)
	if err != nil {
		return err
	}
	for i, sc := range m.Secrets {
		var holders []string
		if s.projectBound {
			holders = stack.SecretHoldersFor(sc.Path, "", s.admitStoredProject)
		} else {
			holders = stack.SecretHolders(sc.Path, "")
		}
		if len(holders) > 0 {
			return clierrors.New(clierrors.CodeUsage,
				i18n.Tf("secrets[%d]: the path %q belongs to stack job %s", "secrets[%d]: путь %q принадлежит заданию стека %s", i, sc.Path, strings.Join(holders, ", ")),
				i18n.T("Pick another secret path in the manifest; whether to destroy that job first (stack_destroy) — ask the person.",
					"Укажите в манифесте другой путь секрета; удалять ли сначала это задание (stack_destroy) — спросите человека."))
		}
		_, err := cli.Get(ctx, sc.Path)
		if err == nil {
			return clierrors.New(clierrors.CodeUsage,
				i18n.Tf("secrets[%d]: the secret %q already exists; the stack would take it over, and stack_destroy would delete it — ask the person whether it may", "secrets[%d]: секрет %q уже есть; стек присвоил бы его, а stack_destroy удалил бы — спросите человека, можно ли", i, sc.Path),
				i18n.T("Pick another secret path in the manifest.", "Укажите в манифесте другой путь секрета."))
		}
		if !isGone(err) {
			return fmt.Errorf(i18n.T("secrets[%d]: check the path: %w", "secrets[%d]: проверка пути: %w"), i, err)
		}
	}
	return nil
}

// normalizeStackVM resolves the image and the zone of the stack's VM at
// plan time and writes their UUIDs into the manifest: vm.image (name or
// UUID, as provision's image), else the server's CLOUDRU_IMAGE_ID; vm.zone
// (name or UUID), else CLOUDRU_REGION. A missing, unknown or closed one is
// refused here, before anything is created: the vm step used to fail
// after the earlier steps were live (release audit, L-36). Returns what
// the plan shows for the VM.
func (s *Registry) normalizeStackVM(ctx context.Context, vm *stack.VMSpec, flavor *provision.Flavor) (map[string]any, error) {
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("validate vm: %w", "проверка vm: %w"), err)
	}
	imageRef := firstNonEmptyStr(vm.Image, eng.Config.ImageID, eng.Config.Image)
	if imageRef == "" {
		return nil, clierrors.New(clierrors.CodeUsage,
			i18n.T("manifest vm.image is required: the image of the VM, by name or UUID", "в манифесте нужен vm.image — образ ВМ, имя или UUID"),
			i18n.T("Set vm.image, e.g. \"Ubuntu-24.04\" (image_list); the server has no CLOUDRU_IMAGE_ID (an image UUID) to default to.", "Задайте vm.image, например \"Ubuntu-24.04\" (image_list): у сервера не задан CLOUDRU_IMAGE_ID (UUID образа по умолчанию)."))
	}
	cat := images.Catalog{Cloud: eng.Cloud, ProjectID: eng.Config.ProjectID}
	img, err := cat.Get(ctx, imageRef)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("vm.image %q: %w", "vm.image %q: %w"), imageRef, err)
	}
	if img.NotInProject {
		return nil, images.NotInProjectError(img.Name)
	}

	zoneRef := firstNonEmptyStr(vm.Zone, eng.Config.Region)
	if zoneRef == "" {
		return nil, clierrors.New(clierrors.CodeUsage,
			i18n.T("manifest vm.zone is required: the availability zone of the VM, by name or UUID", "в манифесте нужен vm.zone — зона доступности ВМ, имя или UUID"),
			i18n.T("Set vm.zone, e.g. \"ru.AZ-1\" (list_zones); the server has no CLOUDRU_REGION (a zone UUID) to default to.", "Задайте vm.zone, например \"ru.AZ-1\" (list_zones): у сервера не задан CLOUDRU_REGION (UUID зоны по умолчанию)."))
	}
	zones, err := eng.Cloud.ListAvailabilityZones(ctx)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("validate vm.zone: list availability zones: %w", "проверка vm.zone: список зон доступности: %w"), err)
	}
	zone, err := provision.ResolveZone(zones, zoneRef)
	if err != nil {
		return nil, clierrors.Prefix("vm.zone: ", err)
	}
	if err := provision.ClosedZoneError(zones, zone.ID); err != nil {
		return nil, err
	}
	// A flavor named by the manifest not in the VM's zone: refused here, as
	// provision refuses it (D67). The flavor is the one normalizeManifest
	// found in its read of the catalogue (FB160-19): no second read, and so
	// no read that fails into a skipped check.
	if flavor != nil {
		if err := engine.FlavorOutOfZone(flavor, &deployplan.RefSpec{ID: zone.ID, Name: zone.Name}); err != nil {
			return nil, clierrors.Prefix("vm.flavor: ", err)
		}
	}
	vm.Image, vm.Zone = img.ID, zone.ID
	return map[string]any{"image": firstNonEmptyStr(img.Name, img.ID), "image_id": img.ID,
		"zone": firstNonEmptyStr(zone.Name, zone.ID)}, nil
}

// normalizeManifest validates a stack manifest and fills in safe defaults BEFORE
// planning, so a malformed field fails fast at plan time (nothing is created)
// instead of wedging the whole stack in "error" mid-deploy — the failure mode
// that an empty s3 bucket produced (s3_put needs bucket+key → 4 retries → the
// job goes "error" though snat/secret/vm already deployed).
//
// It returns per-object s3 notes (the resolved bucket/key) for transparency,
// and the catalogue's entry of the flavor the manifest names (nil for auto
// or none), for the zone check of normalizeStackVM.
// The project's buckets are listed once: an object without a bucket takes
// the only one, and a bucket the manifest names must be among them — the
// stack does not create buckets, and its s3 step failed after the steps
// before it were created (G13-13, W7).
func (s *Registry) normalizeManifest(ctx context.Context, m *stack.Manifest) ([]string, *provision.Flavor, error) {
	var flavor *provision.Flavor
	// --- VM flavor: validate at plan time so a bad name fails fast here rather
	// than mid-apply. A non-existent flavor (e.g. "performance-2-4") otherwise
	// passes planning, then the VM step 500s during apply — and by then earlier
	// steps (a Postgres cluster) are already live, leaving a billable orphan that
	// a re-plan duplicates. Catching it here prevents that whole chain.
	if m.VM != nil && m.VM.Flavor != "" && m.VM.Flavor != "auto" {
		eng, err := s.authedEngine(ctx, nil)
		if err != nil {
			return nil, nil, fmt.Errorf(i18n.T("validate vm.flavor: %w", "проверка vm.flavor: %w"), err)
		}
		flavors, err := eng.Cloud.ListFlavors(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf(i18n.T("validate vm.flavor: %w", "проверка vm.flavor: %w"), err)
		}
		names := make([]string, 0, len(flavors))
		for _, f := range flavors {
			if f.Name == m.VM.Flavor || f.ID == m.VM.Flavor {
				flavor = f
				break
			}
			names = append(names, f.Name)
		}
		if flavor == nil {
			return nil, nil, fmt.Errorf(i18n.T("vm.flavor %q does not exist in this project. Pick a real one (see list_flavors) — available: %s", "vm.flavor %q в проекте нет. Выберите существующую конфигурацию (см. list_flavors) — доступны: %s"), m.VM.Flavor, strings.Join(names[:min(len(names), 14)], ", "))
		}
	}

	if len(m.S3) == 0 {
		return nil, flavor, nil
	}

	// The project's buckets, listed once.
	var buckets []string
	var cli *s3.Client
	fetched := false
	fetch := func() error {
		if fetched {
			return nil
		}
		var err error
		if cli, err = s.s3Client(ctx); err != nil {
			return fmt.Errorf(i18n.T("list S3 buckets: %w", "список бакетов S3: %w"), err)
		}
		bs, err := cli.ListBuckets(ctx)
		if err != nil {
			return fmt.Errorf(i18n.T("list S3 buckets: %w", "список бакетов S3: %w"), err)
		}
		for _, b := range bs {
			buckets = append(buckets, b.Name)
		}
		fetched = true
		return nil
	}

	notes := make([]string, 0, len(m.S3))
	for i := range m.S3 {
		if m.S3[i].Key == "" {
			return nil, nil, fmt.Errorf(i18n.T("s3[%d].key is required (the object path inside the bucket, e.g. \"config/app.yaml\")", "нужен s3[%d].key — путь объекта в бакете, например \"config/app.yaml\""), i)
		}
		if m.S3[i].Bucket == "" {
			if err := fetch(); err != nil {
				return nil, nil, err
			}
			switch len(buckets) {
			case 0:
				return nil, nil, fmt.Errorf(i18n.T("s3[%d].bucket is empty and this project has no S3 bucket — create one (s3_buckets to check) or set s3[%d].bucket", "s3[%d].bucket пуст, а в проекте нет бакета S3 — создайте бакет (проверка — s3_buckets) или задайте s3[%d].bucket"), i, i)
			case 1:
				m.S3[i].Bucket = buckets[0]
			default:
				return nil, nil, fmt.Errorf(i18n.T("s3[%d].bucket is empty and this project has %d buckets %v — set s3[%d].bucket explicitly", "s3[%d].bucket пуст, а в проекте %d бакетов %v — задайте s3[%d].bucket"), i, len(buckets), buckets, i)
			}
		}
		// A name S3 cannot take fails the s3 step after the steps before it
		// were created: refused here, before the consent (D19).
		if err := s3.CheckBucketName(m.S3[i].Bucket); err != nil {
			return nil, nil, clierrors.Prefix(fmt.Sprintf("s3[%d].bucket: ", i), err)
		}
		if err := fetch(); err != nil {
			return nil, nil, err
		}
		if !slices.Contains(buckets, m.S3[i].Bucket) {
			return nil, nil, clierrors.New(clierrors.CodeNotFound,
				i18n.Tf("s3[%d].bucket %q is not in this project, and a stack does not create buckets", "бакета s3[%d].bucket %q в проекте нет, а стек бакеты не создаёт", i, m.S3[i].Bucket),
				i18n.T("Create it with s3_bucket_create (evo s3 bucket-create) or name one of s3_buckets, then plan again.",
					"Создайте его через s3_bucket_create (evo s3 bucket-create) или укажите бакет из s3_buckets и спланируйте снова."))
		}
		// An object already at the key is not the stack's: its s3 step
		// would overwrite it and stack_destroy delete it (G130-03, D41).
		objs, err := cli.ListAllObjects(ctx, m.S3[i].Bucket, m.S3[i].Key)
		if err != nil {
			return nil, nil, fmt.Errorf(i18n.T("s3[%d]: list objects: %w", "s3[%d]: список объектов: %w"), i, err)
		}
		for _, o := range objs {
			if o.Key == m.S3[i].Key {
				return nil, nil, clierrors.New(clierrors.CodeUsage,
					i18n.Tf("s3[%d]: the object s3://%s/%s already exists; the stack would overwrite it, and stack_destroy would delete it", "s3[%d]: объект s3://%s/%s уже есть; стек перезаписал бы его, а stack_destroy удалил бы", i, m.S3[i].Bucket, m.S3[i].Key),
					i18n.T("Pick another s3 key in the manifest; whether to remove the object (s3_rm) so the stack owns it — ask the person.",
						"Укажите в манифесте другой ключ s3; удалять ли объект (s3_rm), чтобы он принадлежал стеку, — спросите человека."))
			}
		}
		notes = append(notes, fmt.Sprintf("%s/%s", m.S3[i].Bucket, m.S3[i].Key))
	}
	return notes, flavor, nil
}

// The stack manifest cannot supply the owner's login credentials. HTTP
// cannot deliver a server-local key or password to the VM owner, even
// with secret export enabled. Reconciliation and an accepted VM need
// no new login method.
func stackVMAccessWarning(ctx context.Context, job *stack.Job) string {
	if vmAccessModeOf(ctx) == VMAccessHTTP {
		for _, st := range job.Steps {
			if st.Tool == "provision" && st.Status == "pending" && !stepMade(st) && !st.UnknownOutcome && !st.AmbiguousOutcome {
				return i18n.T("This stack needs a new VM. The manifest cannot supply the owner's login method over HTTP. Review the cost and apply or resume the job locally after approval.",
					"Стеку нужна новая ВМ. Манифест не позволяет передать способ входа владельца через HTTP. Проверьте стоимость и после согласования запустите или продолжите задание локально.")
			}
		}
	}
	return ""
}

func (s *Registry) planStackApply(ctx context.Context, args map[string]any) (*Plan, error) {
	id := stringArg(args, "job_id")
	if id == "" {
		return answered(usageT("'job_id' is required (from stack_plan)", "нужен 'job_id' (из stack_plan)"), true), nil
	}
	// What refuses the call refuses it before the question (axis 1 of
	// CLAUDE.md §6, D35): a job not there, of another project, or
	// destroyed. The execution checks again under the job's lock: another
	// process may have changed the job since.
	job, err := s.appliableJob(id)
	if err != nil {
		return nil, err
	}
	if admitted, ok := ctx.Value(admittedJobKey{}).(*stack.Job); ok && !reflect.DeepEqual(admitted, job) {
		return nil, unavailableJob()
	}
	if err := s.checkStackJobVMKeys(ctx, job); err != nil {
		return nil, err
	}
	accessWarning := stackVMAccessWarning(ctx, job)
	if confirmAttempted(ctx) && accessWarning != "" {
		return nil, clierrors.New(clierrors.CodeConfigInvalid, accessWarning, "")
	}
	// The preview is built for the question only: its price reads what a
	// consented call does not need.
	previewOf := func(ctx context.Context) (map[string]any, error) {
		if s.projectBound {
			ctx = withCallProject(ctx, job.ProjectID)
		}
		create, finish, reconcile, failed, steps := s.stackSteps(job)
		will := map[string]any{"will_create": create}
		keys := []string{"will_create"}
		var warnings []string
		if accessWarning != "" {
			warnings = append(warnings, accessWarning)
		}
		if len(finish) > 0 {
			will["will_finish"] = finish
			keys = append(keys, "will_finish")
			warnings = append(warnings, i18n.Tf("%d step(s) of will_finish are made already: the consent waits for them or finishes them and creates nothing there; steps_cost prices will_create only",
				"уже сделано шагов will_finish: %d — согласие их дожидается или довершает и ничего там не создаёт; steps_cost — цена только will_create", len(finish)))
		}
		if len(reconcile) > 0 {
			will["will_reconcile"] = reconcile
			keys = append(keys, "will_reconcile")
			warnings = append(warnings, i18n.Tf("%d step(s) of will_reconcile already sent a create with an unknown outcome: the consent only reconciles them by reading the cloud and sends no new create; steps_cost prices will_create only",
				"шагов will_reconcile с уже отправленным созданием и неизвестным исходом: %d — согласие только сверит их чтением облака без повторного создания; steps_cost — цена только will_create", len(reconcile)))
		}
		if len(failed) > 0 {
			will["failed_steps"] = failed
			keys = append(keys, "failed_steps")
			warnings = append(warnings, i18n.Tf("the job is stopped by %d step(s) in error (failed_steps): the consent runs the steps that do not wait on them, and the job does not end done; whether to remove what it made (stack_destroy) — ask the person",
				"задание остановлено шагами с ошибкой (failed_steps): %d — согласие выполнит шаги, которые от них не зависят, но задание не завершится; удалять ли созданное (stack_destroy) — спросите человека", len(failed)))
		}
		// The price of what the consent makes: the steps it creates, as
		// stack_plan prices the job (CLAUDE.md §6, axes 1 and 4).
		if !job.Done() {
			pending := *job
			pending.Steps = steps
			will["steps_cost"] = s.stackCost(ctx, &pending)
			keys = append(keys, "steps_cost")
		}
		change := willPreview(engine.ResourceStack, id, "", will, keys, warnings...)
		if s.projectBound {
			change.ProjectID = job.ProjectID
		}
		preview := map[string]any{"message": i18n.T("stack_apply provisions BILLABLE resources.",
			"stack_apply создаёт ПЛАТНЫЕ ресурсы."), "preview": change}
		// A job done: the question is asked as before — answering without
		// it would change an exit code, which waits for the major — and
		// says that the consent creates nothing, as deploy's does of an
		// unchanged compose file (unchanged: true).
		if job.Done() {
			preview["unchanged"] = true
			preview["message"] = i18n.Tf("Stack job %s is done already: every step is made. stack_apply has nothing to do and applying it creates nothing; stack_status shows the stack.",
				"Задание стека %s уже выполнено: все шаги сделаны. stack_apply делать нечего, повторное применение ничего не создаст; стек показывает stack_status.", id)
		}
		return preview, nil
	}
	return &Plan{PreviewOf: previewOf, Execute: func(ctx context.Context) (string, bool) {
		if s.projectBound {
			ctx = withCallProject(ctx, job.ProjectID)
		}
		unlock, err := s.lockJob(id)
		if err != nil {
			return errResult(err), true
		}
		defer unlock()
		job, err := s.reloadJob(job, true)
		if err != nil {
			return errResult(err), true
		}
		if err := s.checkStackJobVMKeys(ctx, job); err != nil {
			return errResult(err), true
		}
		if warning := stackVMAccessWarning(ctx, job); warning != "" {
			return errResult(clierrors.New(clierrors.CodeConfigInvalid, warning, "")), true
		}
		// Done before this call: the call creates nothing, and its answer
		// says so, as the question does — a call sent with confirmed at
		// once never sees the question («Риск», conclusion 139).
		unchanged := job.Done()
		s.advance(ctx, job)
		if e := job.Save(); e != nil {
			e = stackStorageError(e, s.projectBound)
			return stackAccessError(fmt.Errorf(i18n.T("persist job: %w", "сохранение задания: %w"), e), s.compactJob(ctx, job)), true
		}
		out := s.compactJob(ctx, job)
		if unchanged {
			out["unchanged"] = true
		}
		out["note"] = i18n.T("Async — poll stack_status(job_id) until status=done. Each poll advances the deploy.",
			fmt.Sprintf("Асинхронно — следите через evo stack status %q, пока не будет status=done. Каждый опрос продвигает развёртывание.", job.ID))
		return toJSON(out), job.Failed()
	}}, nil
}

// checkStackVMKeys validates local user SSH keys (and any explicit VM
// image_metadata keys carried on a saved provision step) before stack_plan
// makes cloud/IAM requests or persists a job, and before stack_apply asks for
// consent or starts executing steps (D15, D134).
func (s *Registry) checkStackVMKeys(ctx context.Context, stepArgs map[string]any) error {
	if err := engine.CheckUserAuthorizedKeys(s.stackVMStateDir(ctx)); err != nil {
		return err
	}
	if len(stepArgs) > 0 {
		if _, hasMeta := stepArgs["image_metadata"]; hasMeta {
			metaValues, err := metadataArg(stepArgs, "image_metadata")
			if err != nil {
				return clierrors.Wrap(clierrors.CodeUsage, err.Error(), "", err)
			}
			if err := images.RejectUnsupportedDSAValues(metaValues); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkStackJobVMKeys checks SSH keys for any pending VM step of job before
// stack_apply asks for consent or advances the job (D15, D134).
func (s *Registry) checkStackJobVMKeys(ctx context.Context, job *stack.Job) error {
	if job == nil {
		return nil
	}
	if s.projectBound && job.ProjectID != "" {
		ctx = withCallProject(ctx, job.ProjectID)
	}
	for _, st := range job.Steps {
		if st == nil || st.Tool != "provision" || st.Status == "done" || st.Status == "error" {
			continue
		}
		if err := s.checkStackVMKeys(ctx, st.Args); err != nil {
			return err
		}
	}
	return nil
}

func (s *Registry) stackVMStateDir(ctx context.Context) string {
	if s.newEngine != nil {
		if eng, err := s.engineFor(ctx, nil); err == nil && eng != nil && eng.StateDir != "" {
			return eng.StateDir
		}
	}
	dir, _ := s.stateDir()
	return dir
}

// secretNotShown stands for the value of a secret in the question.
const secretNotShown = "(secret: not shown)"

// notShown stands for a value of stack.HiddenArgs that is not a secret
// (an object's body) in the question: its size.
func notShown(v any) string {
	s, _ := v.(string)
	return fmt.Sprintf("(not shown: %d bytes)", len(s))
}

// stepMade reports whether the resource of step st is made already, as
// advance takes it: the step waits for it to be ready; a create was cut
// off and its resource found (advance adopts it); or the VM of a
// provision step is coming up (D69), which the next crank repeats with
// the step's VM (vm_id) — a VM gone since is refused, not made again
// (D102). Any other pending step is created, whatever id it holds
// («Риск», conclusion 216, У1, У2).
func stepMade(st *stack.Step) bool {
	switch {
	case st.Interrupted && st.VMRequest != "":
		return true
	case st.Status == "waiting":
		return true
	case st.Status != "pending" || st.ResourceID == "":
		return false
	case st.Interrupted:
		return true
	default:
		return st.Tool == "provision"
	}
}

// stackSteps sorts the steps of job not done yet for the question of
// stack_apply (CLAUDE.md §6, axis 4). create is what the consent makes:
// each step, its tool and the arguments it is called with, but confirmed
// — a reference to the resource of another step is "$" and its key; steps
// are those steps, for their price. finish is what is made already
// (stepMade): the step, its tool, the resource's id and the step's state
// — the consent waits for it or finishes it, and pays for no new one
// (Астра, #1748). failed is the steps in error, which stop the job: the
// step, its tool, the class of its failure, its words and the resource it
// left for stack_destroy («Риск», conclusion 216, У3).
//
// An argument that holds a secret (CLISpec.SecretFiles of the step's
// tool) is named, its value is not (CLAUDE.md §4); nor is the value of
// stack.HiddenArgs, which the job file does not keep either: the question
// gives its size.
func (s *Registry) stackSteps(job *stack.Job) (create, finish, reconcile, failed []map[string]any, steps []*stack.Step) {
	create, finish = []map[string]any{}, []map[string]any{}
	for _, st := range job.Steps {
		switch {
		case st.Status == "done":
			continue
		case st.Status == "error":
			row := map[string]any{"step": st.Key, "tool": st.Tool, "reason": st.Reason, "detail": st.Detail}
			if st.ResourceID != "" {
				row["resource_id"] = st.ResourceID
			}
			if st.UnknownOutcome {
				row["unknown_outcome"] = true
			}
			if st.AmbiguousOutcome {
				row["ambiguous_outcome"] = true
			}
			failed = append(failed, row)
			continue
		case st.AmbiguousOutcome || st.UnknownOutcome:
			state := "unknown_outcome"
			if st.AmbiguousOutcome {
				state = "ambiguous_outcome"
			}
			row := map[string]any{"step": st.Key, "tool": st.Tool, "state": state}
			if st.ResourceID != "" {
				row["resource_id"] = st.ResourceID
			}
			if st.AmbiguousOutcome {
				row["ambiguous_outcome"] = true
			}
			if f, ok := stepFinder(st); ok {
				row["name"] = f.name
			}
			reconcile = append(reconcile, row)
			continue
		case stepMade(st):
			finish = append(finish, map[string]any{"step": st.Key, "tool": st.Tool, "resource_id": st.ResourceID, "state": st.Status})
			continue
		}
		t, _ := s.Lookup(st.Tool)
		row := map[string]any{"step": st.Key, "tool": st.Tool}
		for k, v := range st.Args {
			switch {
			case k == "confirmed":
			case t.CLI.SecretFiles[k]:
				row[k] = secretNotShown
			case stack.HiddenArgs[st.Tool] == k:
				row[k] = notShown(v)
			default:
				row[k] = v
			}
		}
		if st.Interrupted {
			// advance looks for what the cut-off create made first.
			row["after_cut_off_create"] = true
		}
		create = append(create, row)
		steps = append(steps, st)
	}
	return create, finish, reconcile, failed, steps
}

// A missing or unreadable job and a job outside the allowed projects have
// the same public error, including when the file changes between reads.
func unavailableJob() error {
	return clierrors.New(clierrors.CodeNotFound,
		i18n.T("Stack job unavailable.", "Задание стека недоступно."),
		i18n.T("Check the job ID or ask the server operator.", "Проверьте ID задания или обратитесь к оператору сервера."))
}

func stackStorageError(err error, restricted bool) error {
	if !restricted || err == nil {
		return err
	}
	return clierrors.New(clierrors.CodeAPIError,
		i18n.T("Could not lock or save the stack job.", "Не удалось заблокировать или сохранить задание стека."),
		i18n.T("Ask the server operator to check the job storage and retry.", "Попросите оператора сервера проверить хранилище заданий и повторите вызов."))
}

type admittedJobKey struct{}

// jobOfCall returns the version admitted before the intent was opened.
// The executor reloads it under the job lock.
func (s *Registry) jobOfCall(ctx context.Context, id string) (*stack.Job, error) {
	if job, ok := ctx.Value(admittedJobKey{}).(*stack.Job); ok && job.ID == id {
		return job, nil
	}
	return s.loadJob(id)
}

func (s *Registry) loadJob(id string) (*stack.Job, error) {
	job, err := stack.LoadJob(id)
	if s.projectBound && (err != nil || job.ID != id) {
		return nil, unavailableJob()
	}
	if err != nil {
		return nil, err
	}
	if err := s.checkJobProject(job); err != nil {
		return nil, err
	}
	if s.projectBound {
		job.ProjectID = projectscope.Canonical(job.ProjectID)
	}
	return job, nil
}

// A bound execution under the file lock must act on the job the call
// admitted. Another process can replace the file between the two reads.
func (s *Registry) reloadJob(expected *stack.Job, apply bool) (*stack.Job, error) {
	if !s.projectBound && apply {
		return s.appliableJob(expected.ID)
	}
	job, err := s.loadJob(expected.ID)
	if err == nil && s.projectBound && !reflect.DeepEqual(expected, job) {
		return nil, unavailableJob()
	}
	return job, err
}

// appliableJob is the job stack_apply may advance: there, of this server's
// project, and not torn down — its steps are all "done" from the first
// apply, so advancing would report status=done for resources that no
// longer exist.
func (s *Registry) appliableJob(id string) (*stack.Job, error) {
	job, err := s.loadJob(id)
	if err != nil {
		return nil, err
	}
	if job.TornDown() {
		return nil, fmt.Errorf(i18n.T("job %s is %s: its resources were torn down; run stack_plan again for a new deploy", "задание %s в состоянии %s: его ресурсы удалены; для нового развёртывания снова выполните stack_plan"), id, job.Status)
	}
	return job, nil
}

// lockJob serializes the stack tools on one job and returns the unlock.
// Each crank loads the job, starts the pending steps and saves it; two
// concurrent cranks (two HTTP clients, a poll retried while the first one
// still runs, a stdio and an HTTP server on one stack-jobs directory) would
// both see a step pending and create it twice. The mutex orders the calls
// of this process; the file lock, other processes.
func (s *Registry) lockJob(id string) (unlock func(), err error) {
	s.jobMu.Lock()
	if s.jobLocks == nil {
		s.jobLocks = map[string]*sync.Mutex{}
	}
	mu := s.jobLocks[id]
	if mu == nil {
		mu = &sync.Mutex{}
		s.jobLocks[id] = mu
	}
	s.jobMu.Unlock()
	mu.Lock()
	fileUnlock, err := stack.LockJob(id, jobLockWait)
	if err != nil {
		mu.Unlock()
		return nil, stackStorageError(err, s.projectBound)
	}
	return func() {
		fileUnlock()
		mu.Unlock()
	}, nil
}

// checkJobProject refuses a job planned in another project than the one
// this server works in: every step tool (pg_create, k8s_delete, destroy…)
// runs in the server's project, where the job's resources are not.
func (s *Registry) checkJobProject(job *stack.Job) error {
	if s.projectBound {
		if !s.admitStoredProject(job.ProjectID) {
			return unavailableJob()
		}
		for _, step := range job.Steps {
			if step == nil {
				return unavailableJob()
			}
			if id := stringArg(step.Args, "project_id"); id != "" && projectscope.Canonical(id) != projectscope.Canonical(job.ProjectID) {
				return unavailableJob()
			}
		}
		return nil
	}
	if job.ProjectID == "" {
		return nil // planned by an older version
	}
	eng, err := s.newEngine(nil)
	if err != nil {
		return err
	}
	if eng == nil || eng.Config.ProjectID == job.ProjectID {
		return nil
	}
	return fmt.Errorf(i18n.T("job %s was planned in project %s, but this server works in project %s: its tools would act on the wrong project. Restart the MCP server with --project-id %s (or CLOUDRU_PROJECT_ID)", "задание %s запланировано в проекте %s, а сервер работает в проекте %s: его инструменты действовали бы не в том проекте. Перезапустите MCP-сервер с --project-id %s (или CLOUDRU_PROJECT_ID)"),
		job.ID, job.ProjectID, eng.Config.ProjectID, job.ProjectID)
}

// jobLockWait bounds the wait for another process's crank of the same job:
// one crank is a few API calls, not minutes.
const jobLockWait = time.Minute

// crankJob loads the job and, while it is in progress, advances and saves
// it, all under the job's lock. Only a "running" job moves: stack_apply with
// confirmed=true sets it, and a read-only registry (SetReadOnly) advances
// none. A "planned" job is shown, never advanced —
// stack_status is a read-only poll, and advancing a planned job would create
// every billable step without the user's approval (QA 15.10.2026, C1).
func (s *Registry) crankJob(ctx context.Context, id string) (*stack.Job, error) {
	dryRun := isDryRun(ctx)
	if !dryRun {
		unlock, err := s.lockJob(id)
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	var job *stack.Job
	var err error
	if s.projectBound || dryRun {
		job, err = s.loadJob(id)
	} else {
		job, err = stack.LoadJob(id)
	}
	if err != nil {
		return nil, err
	}
	if s.projectBound {
		if p := callProject(ctx); p != "" && !sameCallProject(ctx, p, job.ProjectID) {
			return nil, unavailableJob()
		}
		ctx = withCallProject(ctx, job.ProjectID)
	}
	if job.Running() && !s.readOnly && !dryRun {
		if !s.projectBound {
			if err := s.checkJobProject(job); err != nil {
				return nil, err
			}
		}
		if stackVMAccessWarning(ctx, job) != "" {
			return job, nil
		}
		// The operations of a job of the server's project (checkJobProject)
		// were started by evo's own create calls there, maybe before this
		// server did: a bound registry polls them as its own
		// (kindOperation). A job without a project proves nothing.
		if s.projectBound {
			for _, st := range job.Steps {
				if tool := stepOperation(st); st.OpID != "" && tool != "" {
					s.ops.remember(groupOf(tool), st.OpID)
				}
			}
		}
		s.advance(ctx, job)
		if e := stackStorageError(job.Save(), s.projectBound); e != nil {
			return job, fmt.Errorf(i18n.T("persist job: %w", "сохранение задания: %w"), e)
		}
	}
	return job, nil
}

func (s *Registry) handleStackStatus(ctx context.Context, args map[string]any) (string, bool) {
	id := stringArg(args, "job_id")
	if id == "" {
		return usageT("'job_id' is required", "нужен 'job_id'"), true
	}
	// Absorb SOME waiting inside the call (crank every few seconds up to a small
	// budget) so the agent doesn't poll in a tight loop — but keep the budget SHORT.
	// A long internal block is uninterruptible from the gateway's side: an MCP call
	// runs in a separate persistent process, so when the gateway aborts a run
	// (timeout / new input) it just stops awaiting the response — it cannot cancel
	// the in-flight tool. A multi-minute wait then makes the gateway's abort-settle
	// time out → "This operation was aborted" → surface_error → the agent goes
	// silent mid-deploy. Capping at 20s keeps every poll quick and abortable; the
	// agent simply re-polls (cheap: compact O(1) status; empty inter-poll turns are
	// handled by the reasoning-only retry). wait_seconds is clamped, not honored.
	waitBudget := pgInt(args, "wait_seconds", stackStatusMaxWait)
	if waitBudget > stackStatusMaxWait {
		waitBudget = stackStatusMaxWait
	}
	if waitBudget < 1 {
		waitBudget = 1
	}
	deadline := time.Now().Add(time.Duration(waitBudget) * time.Second)
	// The VM passwords of every crank of this call: each crank reloads the
	// job, and the answer of the call shows them once (FB121-7).
	shown := map[string]string{}
	compact := func(job *stack.Job) map[string]any {
		for step, pw := range shown {
			job.ShowPassword(step, pw)
		}
		out := s.compactJob(ctx, job)
		// A job the cloud is still deleting moves only by stack_destroy:
		// polling stack_status would never see done or error (FB180-15).
		if job.DeletionsPending() {
			stackDestroyNext(out, job.ID)
		}
		return out
	}
	for {
		// Reloaded on every crank: another call may have advanced it.
		job, err := s.crankJob(ctx, id)
		if err != nil {
			if job != nil {
				return stackAccessError(err, compact(job)), true
			}
			return errResult(err), true
		}
		maps.Copy(shown, job.Passwords())
		if isDryRun(ctx) {
			out := compact(job)
			out["note"] = i18n.T("Snapshot only (--dry-run). This call did not advance or save the job.",
				"Только просмотр (--dry-run). Этот вызов не продвинул и не сохранил задание.")
			return toJSON(out), false
		}
		if job.Planned() {
			out := compact(job)
			out["note"] = i18n.T("Not started: call stack_apply with this job_id after the user approved the plan. stack_status only reports progress.",
				fmt.Sprintf("Не начато: выполните evo stack apply %s после того, как пользователь одобрил план. evo stack status только сообщает ход.", job.ID))
			return toJSON(out), false
		}
		if !job.Running() {
			return toJSON(compact(job)), false // terminal (done/error)
		}
		if s.readOnly {
			out := compact(job)
			out["note"] = i18n.T("Not advanced: this server runs with --read-only and acts on no consent, the one stack_apply was given included. "+
				"The cloud goes on with the steps already started; a server without --read-only advances the job when it polls it.",
				"Не продвинуто: этот сервер работает с --read-only и не исполняет согласий, включая данное stack_apply. "+
					"Начатые шаги облако продолжает; сервер без --read-only продвинет задание при опросе.")
			return toJSON(out), false
		}
		if warning := stackVMAccessWarning(ctx, job); warning != "" {
			out := compact(job)
			out["warning"] = warning
			return toJSON(out), false
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return toJSON(compact(job)), false // budget exhausted — agent polls again
		}
		select {
		case <-ctx.Done():
			return stackAccessError(ctx.Err(), compact(job)), true
		case <-time.After(min(stackCrankInterval, rem)):
		}
	}
}

// stackTeardown are the creates of stack steps in the order stack_destroy
// deletes what they made (Decl.Created names the delete): what uses a
// resource before it, the VPC last — its subnets must be empty.
var stackTeardown = []string{
	"dns_record_create", "lb_create", "tg_create", "k8s_create", "kafka_create", "redis_create",
	"snat_create", "ar_create", "pg_create", "provision", "secret_create", "s3_put", "vpc_create",
}

// stepMayHaveCreated reports whether a step may have reached the cloud: it
// ran (running, waiting, error after a try) or its create was cut off. Only
// such a step is looked up by name at destroy: a step that never ran owns
// nothing, and a resource with its name belongs to someone else — deleting
// it destroyed a foreign cluster (QA r3 R3).
// stackDestroyNext is the next step of a job the cloud is still deleting, the
// same in the answers of stack_destroy and stack_status: the same call
// re-checks them and finishes what waits for them — a VM's floating IP and
// record (D69); stack_status does not move it (D96, FB180-15).
func stackDestroyNext(out map[string]any, id string) {
	out["next"] = i18n.Tf("Call stack_destroy with job_id %s and confirmed=true again until 'deleting' is empty.",
		"Повторяйте evo stack destroy %s, пока список deleting не опустеет.", id)
	nextStep(out, "stack_destroy", map[string]any{"job_id": id, "confirmed": true})
}

func appendDeleteMarkerInfo(out map[string]any, job *stack.Job) {
	dmSteps, dmWarnings := job.DeleteMarkerSteps()
	if len(dmSteps) == 0 {
		return
	}
	out["delete_marker"] = true
	out["delete_marker_steps"] = dmSteps
	out["warnings"] = dmWarnings
	warnNote := i18n.Tf(
		"S3 steps (%s) placed delete markers in a versioned bucket: earlier object versions remain stored and continue to be billed until removed manually.",
		"Для шагов S3 (%s) в версионируемом бакете установлены delete marker: прежние версии объектов сохранены и продолжают тарифицироваться до ручного удаления.",
		strings.Join(dmSteps, ", "),
	)
	if prev, _ := out["note"].(string); prev != "" {
		out["note"] = prev + " " + warnNote
	} else {
		out["note"] = warnNote
	}
}

// alreadyDestroyed is the answer of stack_destroy for a job Destroyed.
func alreadyDestroyed(job *stack.Job) string {
	out := map[string]any{
		"status": "already_destroyed",
		"job_id": job.ID,
		"note": i18n.T("The stack was destroyed earlier; its deletions were all finished.",
			"Стек удалён раньше; все его удаления завершены."),
	}
	appendDeleteMarkerInfo(out, job)
	return toJSON(out)
}

// A bounded destroy can also answer NOT_FOUND when a local receipt changed.
// Only absence from the job project's VM list confirms that the VM is gone.
func (s *Registry) stackVMGone(ctx context.Context, project, id string) bool {
	if !projectscope.IsUUID(id) {
		return false
	}
	project = projectscope.Canonical(project)
	eng, err := s.engineForRecord(project)
	if err != nil || authorize(ctx, eng) != nil {
		return false
	}
	vms, err := eng.Cloud.ListVMsInProject(provision.WithCompleteList(ctx), project)
	if err != nil {
		return false
	}
	for _, vm := range vms {
		if vm == nil || !projectscope.IsUUID(vm.ID) {
			return false
		}
		if !vm.MatchesProject(project) {
			continue
		}
		if strings.EqualFold(vm.ID, id) {
			return false
		}
	}
	return true
}

// A by-name candidate stays provisional until the delete planner has
// checked the actual target. An incomplete read must leave it retryable.
type stackDeleteKey struct{}

type stackDeleteCheck struct {
	candidateName string
	verified      bool
	err           error
}

func stackDeleteCheckOf(ctx context.Context) *stackDeleteCheck {
	check, _ := ctx.Value(stackDeleteKey{}).(*stackDeleteCheck)
	return check
}

func (check *stackDeleteCheck) incomplete(detail string) error {
	check.err = pager.Incomplete(detail)
	return check.err
}

func (check *stackDeleteCheck) verifyGateway(row map[string]any, duplicate bool) error {
	if check == nil {
		return nil
	}
	if _, valid := intentRowID(row); !valid {
		return check.incomplete(i18n.T("invalid gateway ID in snat_list", "в snat_list некорректный ID шлюза"))
	}
	if duplicate {
		return check.incomplete(i18n.T("duplicate gateway ID in snat_list", "в snat_list повторяется ID шлюза"))
	}
	_, check.err = checkedGatewayZone(row)
	return check.err
}

func (check *stackDeleteCheck) verifyCandidateCard(row map[string]any, id, deleteTool string) error {
	if check == nil || check.candidateName == "" {
		return nil
	}
	if _, ok := requiredRowStatus(row); !ok {
		return check.incomplete(unconfirmedStatusDetail())
	}
	got, valid := intentRowID(row)
	if !valid || !sameResourceID(got, id) || stringArg(row, "name") != check.candidateName {
		target := decls[deleteTool].Delete
		return check.incomplete(i18n.Tf("the %s does not match the listed candidate", "%s не совпадает с кандидатом из списка",
			i18n.T(target.what, target.whRU)))
	}
	check.verified = true
	return nil
}

func (s *Registry) planStackDestroy(ctx context.Context, args map[string]any) (*Plan, error) {
	id := stringArg(args, "job_id")
	if id == "" {
		return answered(usageT("'job_id' is required", "нужен 'job_id'"), true), nil
	}
	job, err := s.jobOfCall(ctx, id)
	if err != nil {
		return nil, err
	}
	execute := func(ctx context.Context) (string, bool) {
		unlock, err := s.lockJob(id)
		if err != nil {
			return errResult(err), true
		}
		defer unlock()
		job, err := s.reloadJob(job, false)
		if err != nil {
			return errResult(err), true
		}
		// A 404 from another project would read as "already gone" and the job
		// would be marked destroyed with its resources still billed (QA P2).
		if s.projectBound {
			ctx = withCallProject(ctx, job.ProjectID)
		}
		if job.ProjectID != "" {
			noteIntentProject(ctx, job.ProjectID)
		}
		// confirmed=true answers as the preview: the CLI's --yes stops at the
		// preview's already_destroyed, MCP gets here (TestParity_YesEqualsConfirmed).
		if job.Destroyed() {
			if e := stackStorageError(job.SyncDurable(), s.projectBound); e != nil {
				return errResult(e), true
			}
			s.settleDestroyedNetworkIntents(ctx, job)
			if e := stackStorageError(s.settleDestroyedStackIntents(ctx, job), s.projectBound); e != nil {
				return errResult(e), true
			}
			return alreadyDestroyed(job), false
		}
		// Reconcile ids from the STEPS before teardown: a resource created but not yet
		// "done" (e.g. a k8s cluster still PROVISIONING) has its id on the step, not in
		// Outputs — without this, destroying mid-deploy would ORPHAN it. Also resolve
		// by-name for async resources whose op hadn't completed.
		var unresolved []string
		unresolvedAmbiguous := map[string]bool{}
		unresolvedDetail := map[string]string{}
		candidates := map[string]string{}
		alreadyConfirmedDeleted := map[string]string{}
		hasOpenApply, applyBlocked := s.hasOpenSentStackApply(ctx, job)
		for _, st := range job.Steps {
			if job.Outputs[st.Key] != "" {
				continue
			}
			if st.ResourceID != "" {
				validRID := true
				if st.Tool == "provision" {
					_, validRID = validCloudUUID(st.ResourceID)
				} else if c, isCreate := createdOf(st.Tool); isCreate && c.arg == "" {
					_, validRID = validCloudID(st.ResourceID)
				}
				if !validRID {
					st.ResourceID = ""
					st.UnknownOutcome = true
					st.AmbiguousOutcome = true
					st.Detail = ambiguousStepDetail()
					unresolved = append(unresolved, st.Key)
					unresolvedAmbiguous[st.Key] = true
					continue
				}
				job.Outputs[st.Key] = st.ResourceID
				st.UnknownOutcome = false
				st.AmbiguousOutcome = false
			} else {
				hasStepIntent, stepBlocked := s.hasOpenSentStepIntent(ctx, job, st)
				pendingApplyStep := (hasOpenApply || applyBlocked) && st.Status == "pending"
				if !st.MayHaveCreated() && !hasStepIntent && !stepBlocked && !pendingApplyStep {
					continue
				}
				// A cancelled create with no identity may still take effect.
				// A matching name alone must never authorize its deletion.
				if st.Interrupted && st.UnknownOutcome && st.VMRequest == "" && !networkCreate(st.Tool) {
					unresolved = append(unresolved, st.Key)
					unresolvedAmbiguous[st.Key] = st.AmbiguousOutcome
					continue
				}
				lookup := &stackDeleteCheck{}
				lookupCtx := context.WithValue(ctx, stackDeleteKey{}, lookup)
				if id, _ := s.findStepResource(lookupCtx, st); id != "" {
					if decls[st.Tool].Created.requireStatus {
						candidates[st.Key] = id
						continue
					}
					job.Outputs[st.Key] = id
					st.ResourceID = id
					st.UnknownOutcome = false
					st.AmbiguousOutcome = false
				} else if id, res := s.reconcileNetworkStepOutcome(ctx, job, st); res == networkStepCreated && id != "" {
					job.Outputs[st.Key] = id
					st.ResourceID = id
					st.UnknownOutcome = false
					st.AmbiguousOutcome = false
				} else if res == networkStepConfirmedDeleted && id != "" {
					job.Outputs[st.Key] = id
					st.ResourceID = id
					st.UnknownOutcome = false
					st.AmbiguousOutcome = false
					alreadyConfirmedDeleted[st.Key] = id
				} else if st.VMRequest != "" && st.Interrupted {
					err := clierrors.New(clierrors.CodeAPIError, i18n.T("cannot verify the VM of the interrupted request", "не удалось установить ВМ прерванного запроса"), i18n.T("Check the VM in the project and repeat stack_destroy.", "Проверьте ВМ в проекте и повторите удаление стека."))
					return stackAccessError(err, s.compactJob(ctx, job)), true
				} else if st.AmbiguousOutcome {
					st.UnknownOutcome = true
					st.Detail = ambiguousStepDetail()
					unresolved = append(unresolved, st.Key)
					unresolvedAmbiguous[st.Key] = true
				} else {
					pending, pendingBlocked := s.pendingNetworkIntents(ctx, job, st)
					if st.UnknownOutcome || st.Interrupted && networkCreate(st.Tool) || res == networkStepUnresolved || pendingBlocked || len(pending) > 0 || hasStepIntent || stepBlocked || pendingApplyStep {
						st.UnknownOutcome = true
						if lookup.err != nil {
							st.Detail = lookup.err.Error()
							unresolvedDetail[st.Key] = st.Detail
						}
						if st.IntentID == "" && !pendingBlocked && len(pending) == 1 {
							st.IntentID = pending[0].ID
						}
						unresolved = append(unresolved, st.Key)
					}
				}
			}
		}
		// Reverse teardown of what was created. A resource already gone is
		// success: the delete tools answer already_deleted (D26), and on a
		// server bound to its projects (H9) they keep NOT_FOUND, which reads
		// the same here. The code (VM_NOT_FOUND, NOT_FOUND) is checked too: in the CLI the
		// message is in the language of the CLI, and destroy of a VM already
		// gone says "no VM … in project …; nothing was deleted" (live run 18.10:
		// a second stack_destroy turned a destroyed job into destroy_failed).
		// deleting: async deletions the cloud accepted but has not finished
		// (status "deleting" with an operation): Postgres takes ~5 min, so the
		// answer must not read as if it were gone already (release audit, L-37).
		var deleted, deleting, failed []string
		// Preserve previously recorded residual cleanup state across retries:
		// a step is removed from CleanupPending / CleanupState only after it
		// succeeds and explicitly confirms cleanup_pending == false, so a
		// transient failure (e.g. destroy_failed on a VM list outage) never
		// wipes retained FIP IDs before they can be re-checked.
		cloneCleanupState := func(src map[string]stack.StepCleanupState) map[string]stack.StepCleanupState {
			if len(src) == 0 {
				return nil
			}
			dst := make(map[string]stack.StepCleanupState, len(src))
			for k, st := range src {
				dst[k] = stack.StepCleanupState{
					RetainedFIPIDs:     slices.Clone(st.RetainedFIPIDs),
					RetainedFIPUnknown: st.RetainedFIPUnknown,
					DeleteMarker:       st.DeleteMarker,
					Warning:            st.Warning,
				}
			}
			return dst
		}
		cleanupPending := slices.Clone(job.CleanupPending)
		nextCleanupState := cloneCleanupState(job.CleanupState)
		if nextCleanupState == nil {
			nextCleanupState = map[string]stack.StepCleanupState{}
		}
		clearCleanup := func(label string) {
			cleanupPending = slices.DeleteFunc(cleanupPending, func(k string) bool { return k == label })
			if st, ok := nextCleanupState[label]; ok && st.DeleteMarker {
				nextCleanupState[label] = stack.StepCleanupState{
					DeleteMarker: true,
					Warning:      st.Warning,
				}
			} else {
				delete(nextCleanupState, label)
			}
		}
		confirmedDeleted := map[string]string{}
		var vmDeletionUnverified bool
		del := func(step *stack.Step, tool string, dargs map[string]any, ref string) {
			label := step.Key
			dargs["confirmed"] = true
			callCtx := ctx
			var cleanupCapture *stackDestroyCleanup
			if tool == "destroy" {
				var prior engine.PriorRetainedFIP
				if st, ok := nextCleanupState[label]; ok && (len(st.RetainedFIPIDs) > 0 || st.RetainedFIPUnknown) {
					prior = engine.PriorRetainedFIP{
						Retained: true,
						IDs:      slices.Clone(st.RetainedFIPIDs),
						Unknown:  st.RetainedFIPUnknown || len(st.RetainedFIPIDs) == 0,
					}
				}
				persistStepCleanup := func(retained engine.PriorRetainedFIP) error {
					if !retained.Retained {
						return nil
					}
					merged := retained
					if st, ok := nextCleanupState[label]; ok && (len(st.RetainedFIPIDs) > 0 || st.RetainedFIPUnknown) {
						merged = engine.PriorRetainedFIP{
							Retained: true,
							IDs:      slices.Clone(st.RetainedFIPIDs),
							Unknown:  st.RetainedFIPUnknown || len(st.RetainedFIPIDs) == 0,
						}.Merge(retained)
					}
					candPending := slices.Clone(cleanupPending)
					if !slices.Contains(candPending, label) {
						candPending = append(candPending, label)
					}
					candState := cloneCleanupState(nextCleanupState)
					if candState == nil {
						candState = map[string]stack.StepCleanupState{}
					}
					candState[label] = stack.StepCleanupState{
						RetainedFIPIDs:     slices.Clone(merged.IDs),
						RetainedFIPUnknown: merged.Unknown || len(merged.IDs) == 0,
					}
					prevPending := job.CleanupPending
					prevState := job.CleanupState
					job.CleanupPending = candPending
					job.CleanupState = candState
					if err := stackStorageError(job.SaveDurable(), s.projectBound); err != nil {
						job.CleanupPending = prevPending
						job.CleanupState = prevState
						return err
					}
					cleanupPending = candPending
					nextCleanupState = candState
					return nil
				}
				callCtx, cleanupCapture = withStackDestroyCleanup(ctx, prior, persistStepCleanup)
			}
			captureRetained := func() {
				if cleanupCapture == nil || !cleanupCapture.hasFinal || !cleanupCapture.final.Retained {
					return
				}
				if !slices.Contains(cleanupPending, label) {
					cleanupPending = append(cleanupPending, label)
				}
				nextCleanupState[label] = stack.StepCleanupState{
					RetainedFIPIDs:     slices.Clone(cleanupCapture.final.IDs),
					RetainedFIPUnknown: cleanupCapture.final.Unknown || len(cleanupCapture.final.IDs) == 0,
				}
			}
			check := &stackDeleteCheck{}
			if candidates[label] != "" {
				f, _ := stepFinder(step)
				check.candidateName = f.name
			}
			res, e := s.callTool(context.WithValue(callCtx, stackDeleteKey{}, check), tool, dargs)
			if check.err != nil || candidates[label] != "" && !check.verified {
				if step.ResourceID == "" {
					step.UnknownOutcome = true
				}
				unresolved = append(unresolved, label)
				if check.err != nil {
					unresolvedDetail[label] = check.err.Error()
				}
				return
			}
			if candidates[label] != "" {
				job.Outputs[label] = ref
				step.ResourceID, step.UnknownOutcome, step.Detail = ref, false, ""
			}
			status, _ := res["status"].(string)
			if e != nil {
				captureRetained()
				msg := e.Error()
				reason, _ := res["reason"].(string)
				// The code decides; the text only for an answer without one: a
				// 404 the service did not write is API_ERROR and names the 404
				// in its message (D63).
				gone := reason == clierrors.CodeVMNotFound || reason == clierrors.CodeNotFound
				if reason == "" {
					gone = strings.Contains(msg, "404") || strings.Contains(msg, "NOT_FOUND") ||
						strings.Contains(strings.ToLower(msg), "not found") || strings.Contains(msg, "не найден")
				}
				if !gone {
					if s.projectBound && tool == "destroy" {
						vmDeletionUnverified = true
						failed = append(failed, label+": "+i18n.T("VM deletion could not be verified. Ask the operator to check the deployment and repeat stack_destroy.",
							"Не удалось подтвердить удаление ВМ. Попросите оператора проверить развёртывание и повторите stack_destroy."))
						return
					}
					failed = append(failed, label+": "+msg)
					return
				}
				if s.projectBound && tool == "destroy" && !s.stackVMGone(ctx, job.ProjectID, stringArg(dargs, "vm_id")) {
					vmDeletionUnverified = true
					failed = append(failed, label+": "+i18n.T("VM deletion could not be verified. Ask the operator to check the deployment and repeat stack_destroy.",
						"Не удалось подтвердить удаление ВМ. Попросите оператора проверить развёртывание и повторите stack_destroy."))
					return
				}
				if slices.Contains(cleanupPending, label) {
					return
				}
				if st, hasState := nextCleanupState[label]; hasState && (len(st.RetainedFIPIDs) > 0 || st.RetainedFIPUnknown) {
					cleanupPending = append(cleanupPending, label)
					return
				}
				status = "already_deleted"
			}
			if status == "deleting" {
				captureRetained()
				deleting = append(deleting, label)
				return
			}
			if boolArg(res, "cleanup_pending", false) {
				if !slices.Contains(cleanupPending, label) {
					cleanupPending = append(cleanupPending, label)
				}
				if cleanupCapture != nil && cleanupCapture.hasFinal {
					if cleanupCapture.final.Retained {
						nextCleanupState[label] = stack.StepCleanupState{
							RetainedFIPIDs:     slices.Clone(cleanupCapture.final.IDs),
							RetainedFIPUnknown: cleanupCapture.final.Unknown || len(cleanupCapture.final.IDs) == 0,
						}
					} else {
						delete(nextCleanupState, label)
					}
				}
				return
			}
			if boolArg(res, "delete_marker", false) {
				st := nextCleanupState[label]
				st.DeleteMarker = true
				st.Warning = firstNonEmptyStr(stringArg(res, "message"), i18n.Tf(
					"object removal placed a delete marker for %s in a versioned bucket; earlier object versions remain stored and billed.",
					"удаление объекта установило delete marker для %s в версионируемом бакете; прежние версии объекта сохранены и продолжают тарифицироваться.", label))
				nextCleanupState[label] = st
			}
			switch status {
			case "already_deleted":
				clearCleanup(label)
				deleted = append(deleted, label+" (already gone)")
				confirmedDeleted[label] = ref
			default:
				clearCleanup(label)
				deleted = append(deleted, label)
				confirmedDeleted[label] = ref
			}
		}
		for _, tool := range stackTeardown {
			for _, st := range job.Steps {
				ref := firstNonEmptyStr(job.Outputs[st.Key], candidates[st.Key])
				if st.Tool != tool || ref == "" {
					continue
				}
				if confirmedID := alreadyConfirmedDeleted[st.Key]; confirmedID != "" {
					deleted = append(deleted, st.Key+" (already gone)")
					confirmedDeleted[st.Key] = confirmedID
					continue
				}
				c := decls[tool].Created
				dt := decls[c.delete].Delete
				if ref == "ok" && c.arg == "" && st.ResourceID != "" {
					// A persisted ID takes precedence over a legacy success marker.
					if s.argRefused(c.delete, dt.arg, st.ResourceID) {
						unresolved = append(unresolved, st.Key)
						continue
					}
					ref = st.ResourceID
				}
				if c.arg != "" {
					// Deleted by the argument that named it (a secret by its
					// path): its output only says it was made.
					ref = stringArg(st.Args, c.arg)
				} else if s.argRefused(c.delete, dt.arg, ref) {
					// Not of the form the delete takes (its schema, D36): a job
					// saved before G13-14 holds "ok" for its SNAT gateway. Its
					// name finds it; only confirmed absence counts as already gone.
					lookup := &stackDeleteCheck{}
					foundID, outcome, ambiguous := s.lookupStepID(context.WithValue(ctx, stackDeleteKey{}, lookup), st)
					switch outcome {
					case stepLookupFound:
						ref = foundID
						if c.requireStatus {
							candidates[st.Key] = ref
						}
					case stepLookupAbsent:
						deleted = append(deleted, st.Key+" (already gone)")
						continue
					default:
						st.UnknownOutcome = true
						if ambiguous {
							st.AmbiguousOutcome = true
							st.Detail = ambiguousStepDetail()
							unresolvedAmbiguous[st.Key] = true
						} else if lookup.err != nil {
							st.Detail = lookup.err.Error()
							unresolvedDetail[st.Key] = st.Detail
						}
						unresolved = append(unresolved, st.Key)
						continue
					}
				}
				dargs := map[string]any{dt.arg: ref}
				if dt.parent != "" {
					dargs[dt.parent] = st.Args[dt.parent]
				}
				del(st, c.delete, dargs, ref)
			}
		}
		for _, key := range unresolved {
			if detail := unresolvedDetail[key]; detail != "" {
				failed = append(failed, key+": "+detail)
				continue
			}
			if unresolvedAmbiguous[key] {
				failed = append(failed, key+": "+i18n.T(
					"multiple live resources with the same name were observed (ambiguous ownership); automatic DELETE is disabled — inspect the cloud and reconcile manually",
					"обнаружено несколько действующих ресурсов с этим именем (неоднозначная принадлежность); автоматическое удаление отключено — проверьте облако и выполните сверку вручную"))
				continue
			}
			failed = append(failed, key+": "+i18n.T(
				"create outcome is still unknown (the resource may appear later or cannot be uniquely identified); check the cloud and repeat stack_destroy",
				"исход создания всё ещё неизвестен (ресурс может появиться позднее или не определяется однозначно); проверьте облако и повторите stack_destroy"))
		}
		// A job with a failed deletion, unresolved unknown-outcome create, or
		// one the cloud is still deleting, still holds or may hold resources:
		// "destroyed" would hide it from the duplicate warning of stack_plan
		// and read as gone (axis 3 of CLAUDE.md §6, D96). Calling stack_destroy
		// again retries; what is gone already counts as deleted.
		job.Status = stack.TeardownStatus(deleting, cleanupPending)
		job.Deleting = deleting
		job.CleanupPending = cleanupPending
		if len(nextCleanupState) > 0 {
			job.CleanupState = nextCleanupState
		} else {
			job.CleanupState = nil
		}
		if len(failed) > 0 {
			job.Status = "destroy_failed"
		}
		if e := stackStorageError(job.SaveDurable(), s.projectBound); e != nil {
			job.Status = "destroy_failed"
			failed = append(failed, "persist job: "+e.Error())
		} else {
			for _, st := range job.Steps {
				if ref := confirmedDeleted[st.Key]; ref != "" && networkCreate(st.Tool) {
					if err := s.settleNetworkStepIntent(ctx, job, st, ref); err != nil {
						warnIntentCloseFailure(st.Key, err)
					}
				}
			}
			if job.Destroyed() {
				_ = s.settleDestroyedStackIntents(ctx, job)
			}
		}
		out := map[string]any{"status": job.Status, "deleted": deleted, "failed": failed}
		if len(unresolved) > 0 {
			out["unresolved"] = unresolved
		}
		if len(cleanupPending) > 0 {
			out["cleanup_pending"] = true
			out["cleanup_pending_steps"] = cleanupPending
		}
		if len(deleting) > 0 {
			out["deleting"] = deleting
			out["note"] = i18n.T("Deletion accepted; the resources in 'deleting' are still being removed by the cloud (minutes; Postgres ~5 min). Check them with pg_list, k8s_list, lb_list and the like before reusing their names.",
				"Удаление принято; ресурсы из deleting облако ещё удаляет (минуты; Postgres — около 5 мин). Прежде чем занимать их имена, проверьте их через evo pg list, evo k8s list, evo lb list и подобные.")
			// The same call checks them again and finishes what waits for
			// them — a VM's floating IP and record (D69).
			stackDestroyNext(out, id)
		} else if len(cleanupPending) > 0 {
			out["note"] = i18n.T("Cleanup is still pending for the resources in 'cleanup_pending_steps' (such as retained or unverified floating IPs). Inspect the cloud and repeat stack_destroy to re-check.",
				"Уборка не завершена для ресурсов из cleanup_pending_steps (например, остались удержанные или непроверенные floating IP). Проверьте облако и повторите stack_destroy для перепроверки.")
			stackDestroyNext(out, id)
		} else if len(unresolved) > 0 {
			out["note"] = i18n.T("Some steps have an unknown create outcome and were kept unresolved so billable resources that appear later can still be deleted. Check the cloud and repeat stack_destroy.",
				"У части шагов исход создания остаётся неизвестным; они сохранены незавершёнными, чтобы при появлении платного ресурса его можно было удалить. Проверьте облако и повторите stack_destroy.")
			stackDestroyNext(out, id)
		}
		appendDeleteMarkerInfo(out, job)
		if len(failed) > 0 {
			// Every error answer has a reason (docs/mcp.md «Ошибки»). This one
			// is the reason the CLI has given the answer since it had none
			// (toolError in internal/cli): NOT_FOUND when it says something
			// was not found, else API_ERROR — the same code and exit code
			// (spec.md REQ-8, TestParity_ErrorReasonEqualsTool).
			out["reason"] = clierrors.CodeAPIError
			if low := strings.ToLower(toJSON(out)); !vmDeletionUnverified && len(unresolved) == 0 && (strings.Contains(low, "not found") || strings.Contains(low, "не найден")) {
				out["reason"] = clierrors.CodeNotFound
			}
		}
		return toJSON(out), len(failed) > 0
	}
	// Its resources were deleted by an earlier stack_destroy and none
	// was still being deleted: nothing to ask about (D26, G130-31; D41).
	if job.Destroyed() {
		if !isDryRun(ctx) {
			if e := stackStorageError(job.SyncDurable(), s.projectBound); e != nil {
				return nil, e
			}
			s.settleDestroyedNetworkIntents(ctx, job)
			if e := stackStorageError(s.settleDestroyedStackIntents(ctx, job), s.projectBound); e != nil {
				return nil, e
			}
		}
		return answered(alreadyDestroyed(job), false), nil
	}
	// Deletions the cloud was still finishing: the question again, so
	// that the CLI's --yes, which calls this preview first, gets to the
	// confirmed call that re-checks them, as MCP does (cloud-e2e 1.3.1).
	if job.DeletionsPending() {
		res := make([]map[string]any, 0, len(job.Deleting)+len(job.CleanupPending))
		for _, st := range job.Steps {
			switch {
			case slices.Contains(job.Deleting, st.Key):
				res = append(res, map[string]any{"step": st.Key, "status": "deleting", "id": job.Outputs[st.Key]})
			case slices.Contains(job.CleanupPending, st.Key):
				res = append(res, map[string]any{"step": st.Key, "status": "cleanup_pending", "id": job.Outputs[st.Key]})
			}
		}
		msg := i18n.Tf("stack %s is being deleted: the cloud is still deleting %d resource(s) listed in resources; stack_destroy checks them again and deletes what is left.",
			"стек %s удаляется: облако ещё удаляет ресурсы (%d), перечисленные в resources; stack_destroy проверит их снова и удалит, что осталось.", id, len(res))
		if job.CleanupStillPending() && len(job.Deleting) == 0 {
			msg = i18n.Tf("stack %s still has pending cleanup for %d resource(s) listed in resources; stack_destroy re-checks what is left without deleting user-owned resources.",
				"у стека %s остаётся незавершённая уборка для ресурсов (%d), перечисленных в resources; stack_destroy перепроверит остаток без удаления пользовательских ресурсов.", id, len(res))
		}
		out := map[string]any{"resources": res, "message": msg}
		if s.projectBound {
			out["project_id"] = job.ProjectID
		}
		return &Plan{Execute: execute, Preview: out}, nil
	}
	var res []map[string]any
	hasOpenApply, applyBlocked := s.hasOpenSentStackApply(ctx, job)
	for _, st := range job.Steps {
		rid := firstNonEmptyStr(job.Outputs[st.Key], st.ResourceID)
		hasStepIntent, stepBlocked := s.hasOpenSentStepIntent(ctx, job, st)
		pendingApplyStep := (hasOpenApply || applyBlocked) && st.Status == "pending"
		if rid == "" && !st.MayHaveCreated() && !hasStepIntent && !stepBlocked && !pendingApplyStep {
			continue
		}
		row := map[string]any{"step": st.Key, "status": st.Status}
		if rid != "" {
			row["id"] = rid
		}
		if st.UnknownOutcome || (rid == "" && (hasStepIntent || stepBlocked || pendingApplyStep)) {
			row["unknown_outcome"] = true
		}
		if st.AmbiguousOutcome {
			row["ambiguous_outcome"] = true
		}
		if f, ok := stepFinder(st); ok {
			row["name"] = f.name
		}
		res = append(res, row)
	}
	out := map[string]any{
		"message": i18n.Tf("stack_destroy PERMANENTLY deletes the %d resource(s) of stack %s listed in resources.",
			"stack_destroy БЕЗВОЗВРАТНО удаляет ресурсы стека (%d) %s, перечисленные в resources.", len(res), id),
		"resources": res}
	if len(res) == 0 {
		out["message"] = i18n.Tf("stack %s has created nothing yet; stack_destroy only marks it destroyed.",
			"стек %s ещё ничего не создал; stack_destroy только отметит его удалённым.", id)
	}
	if s.projectBound {
		out["project_id"] = job.ProjectID
	}
	return &Plan{Execute: execute, Preview: out}, nil
}

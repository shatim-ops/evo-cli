// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	stderrors "errors"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/dbaas"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// The bounds of an answer of history (the ТЗ of the journal, §0, 6): the
// lines of the last historyDays days, and of them the last historyMax.
const (
	historyDays = 30
	historyMax  = 500
)

// historyLine is a line of the journal as history answers it: no folder
// of state — a local path with the user's name, not given over MCP (У6)
// and so not in the JSON of the CLI either; check names the read that
// tells an outcome not known.
type historyLine struct {
	Time        string `json:"time"`
	Tool        string `json:"tool"`
	Surface     string `json:"surface,omitempty"`
	ProjectID   string `json:"project_id,omitempty"`
	Zone        string `json:"zone,omitempty"`
	Name        string `json:"name,omitempty"`
	Target      string `json:"target,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Parent      string `json:"parent,omitempty"`
	ResourceID  string `json:"resource_id,omitempty"`
	Outcome     string `json:"outcome"`
	Reason      string `json:"reason,omitempty"`
	OperationID string `json:"operation_id,omitempty"`
	IntentID    string `json:"intent_id"`
	JobID       string `json:"job_id,omitempty"`
	Check       string `json:"check,omitempty"`
	// CheckResult is what history with check found of a live line it did
	// not close (checkThere and the rest).
	CheckResult string `json:"check_result,omitempty"`
}

// handleHistory reads the journal of changes of the folder of state (D43):
// the lines of the window — since, or the last historyDays days, at most
// historyMax — and what is live: a resource made and not removed, and a
// call whose outcome is not known, with the read that tells it. The
// records of intents with no line (a process killed before it wrote one)
// are live too. A line the reader does not take is counted, not answered.
// On a server bound to projects (--allow-project) a line of another
// project is not answered, and a line with no project — a call on a
// resource by id, whose project the call did not know (R-82) — neither:
// the number of their calls is.
func (s *Registry) handleHistory(ctx context.Context, args map[string]any) (string, bool) {
	// The journal is read where the records of intents are written: the
	// declared directory of state (one point of decision).
	root, ok := s.stateDir()
	if !ok {
		return failed(ctx, clierrors.New(clierrors.CodeConfigInvalid,
			i18n.T("no directory of state is declared: there is no journal to read", "каталог состояния не задан: журнала для чтения нет"), ""), nil), true
	}
	since := clock.Now().AddDate(0, 0, -historyDays)
	var err error
	if v := stringArg(args, "since"); v != "" {
		if since, err = time.Parse(time.RFC3339, v); err != nil {
			if since, err = time.Parse(time.DateOnly, v); err != nil {
				return failed(ctx, clierrors.New(clierrors.CodeUsage,
					// The value is not repeated: it may be anything typed,
					// a secret included (#2353).
					i18n.T("since is not a time: give a date (2026-11-01) or a time (2026-11-01T10:00:00Z)",
						"since — не время: укажите дату (2026-11-01) или время (2026-11-01T10:00:00Z)"), ""), nil), true
			}
		}
	}
	project := stringArg(args, "project_id")
	if s.projectBound {
		project = projectscope.Canonical(project)
	}
	if project != "" {
		// An unbound local journal is readable without a cloud profile. On a
		// bound server the factory must finish the project check successfully.
		_, err := s.newEngine(map[string]any{"ProjectID": project})
		if err != nil && (s.projectBound || stderrors.Is(err, ErrProjectNotAllowed)) {
			return failed(ctx, err, nil), true
		}
	}

	var pending []intent.Intent
	if isDryRun(ctx) {
		pending = s.pendingIntentsReadOnly(root)
	} else {
		pending = s.pendingIntents(root)
	}
	check := boolArg(args, "check", false)
	var j, projectless history.Journal
	shown := func(p string) bool { return project == "" || p == project }
	for _, dir := range intent.Dirs(root) {
		part, err := history.ReadAll(history.DirOf(dir), s.historyCheck)
		if err != nil {
			if s.projectBound {
				err = clierrors.New(clierrors.CodeConfigInvalid, i18n.T("could not read the journal of changes", "не удалось прочитать журнал изменений"), i18n.T("Ask the operator to check the journal directory.", "Попросите оператора проверить каталог журнала."))
			}
			return failed(ctx, err, nil), true
		}
		if check {
			recoverDiskJournalKeys(part.Lines, pending, dir)
		}
		if !s.projectBound {
			j.Lines = append(j.Lines, part.Lines...)
			j.Skipped += part.Skipped
			continue
		}
		for _, l := range part.Lines {
			l.ProjectID = projectscope.Canonical(l.ProjectID)
			if l.ProjectID == "" && project == "" {
				projectless.Lines = append(projectless.Lines, l)
				continue
			}
			if shown(l.ProjectID) && s.admitRecordProject(l.ProjectID) {
				j.Lines = append(j.Lines, l)
			}
		}
	}
	sort.SliceStable(j.Lines, func(a, b int) bool { return j.Lines[a].Time < j.Lines[b].Time })
	lines := []historyLine{}
	for _, l := range j.Since(since) {
		if shown(l.ProjectID) {
			lines = append(lines, s.historyLineOf(l))
		}
	}
	truncated := len(lines) > historyMax
	if truncated {
		lines = lines[len(lines)-historyMax:]
	}

	type receipt struct{ id, project string }
	keyOf := func(id, p string) receipt {
		if !s.projectBound {
			p = ""
		}
		return receipt{id, p}
	}
	written := map[receipt]bool{}
	for _, l := range j.Lines {
		written[keyOf(l.IntentID, l.ProjectID)] = true
	}
	var live []history.Line
	if s.projectBound {
		live = history.LiveByProject(j.Lines)
	} else {
		live = history.Live(j.Lines)
	}
	// An external receipt without its declaration only has the module
	// name, so its kind alone cannot distinguish it from a built-in.
	unmounted := map[receipt]bool{}
	for _, in := range pending {
		if s.projectBound {
			if in.OpenedHere() {
				continue
			}
			in.ProjectID = projectscope.Canonical(in.ProjectID)
		}
		if !written[keyOf(in.ID, in.ProjectID)] && shown(in.ProjectID) {
			kind := resourceKind(in.Tool)
			if in.External {
				kind = in.Module
				if d := s.declOf(in.Tool); d.Op != nil {
					kind = d.Group + "/" + d.Op.ObjectKind
				} else {
					unmounted[keyOf(in.ID, in.ProjectID)] = true
				}
			}
			live = append(live, history.Line{Time: in.StartedAt.UTC().Format(time.RFC3339), Tool: in.Tool, Surface: in.Surface, Key: in.Key,
				ProjectID: in.ProjectID, Zone: in.Zone, Name: in.Name, Target: in.Target, Kind: kind, Outcome: history.Unknown, IntentID: in.ID})
			if s.projectBound {
				written[keyOf(in.ID, in.ProjectID)] = true
			}
		}
	}
	if s.projectBound {
		sort.SliceStable(live, func(a, b int) bool { return live[a].Time < live[b].Time })
	}
	var checked *historyChecked
	results := map[int]string{}
	if check {
		// An interrupted delete can keep the requested UUID only in its target.
		for i, l := range live {
			if l.Format != history.Format || l.ResourceID != "" || l.Outcome != history.Unknown {
				continue
			}
			d, disk := diskDeletion(l.Tool)
			var arg string
			switch {
			case l.Tool == "pg_delete":
				arg = "cluster_id="
			case disk:
				arg = d.arg + "="
			default:
				continue
			}
			if id, ok := strings.CutPrefix(l.Target, arg); ok && isUUID(id) {
				live[i].ResourceID = id
			}
		}
		var eng *engine.Engine
		if !s.projectBound {
			eng, err = s.engineOfCall(args)
			if err != nil {
				return failed(ctx, err, nil), true
			}
		}
		var visible []int
		for i, l := range live {
			if shown(l.ProjectID) {
				visible = append(visible, i)
			}
		}
		checked, results = s.checkLive(ctx, live, visible, eng)
	}
	liveLines := []historyLine{}
	for i, l := range live {
		if shown(l.ProjectID) && results[i] != checkGone {
			hl := s.historyLineOf(l)
			if unmounted[keyOf(l.IntentID, l.ProjectID)] {
				hl.Check = ""
			}
			hl.CheckResult = results[i]
			liveLines = append(liveLines, hl)
		}
	}
	liveTruncated := len(liveLines) > historyMax
	if liveTruncated {
		liveLines = liveLines[len(liveLines)-historyMax:]
	}

	journalOf := filepath.Base(root)
	if s.projectBound {
		journalOf = filepath.Base(strings.ReplaceAll(root, `\`, "/"))
		if journalOf == string(filepath.Separator) || strings.HasSuffix(journalOf, ":") {
			journalOf = "state"
		}
	}
	ans := map[string]any{
		"journal_of": journalOf,
		"since":      since.UTC().Format(time.RFC3339),
		"lines":      lines,
		"live":       liveLines,
		"note": i18n.T("lines: the changes evo made in this folder of state since «since»; live: what may still be in the cloud — made and not removed, or with an outcome not known (outcome unknown: read the tool of check by the name or the id). A line names the resource as the call did; it does not prove the resource is there or is evo's.",
			"lines — изменения, которые evo сделал в этой папке состояния с «since»; live — что может оставаться в облаке: создано и не удалено или с неизвестным итогом (outcome unknown — прочитайте инструментом из check по имени или id). Строка называет ресурс так, как его назвал вызов; что ресурс есть и что он evo, она не доказывает."),
	}
	if truncated {
		ans["truncated"] = true
	}
	if liveTruncated {
		ans["live_truncated"] = true
	}
	if j.Skipped > 0 {
		ans["skipped"] = j.Skipped
	}
	// The lines of that day and before were pruned by age or size: what
	// is live of them is kept, the rest is gone (history.Prune).
	if !s.projectBound {
		if day := history.RetiredThrough(history.DirOf(intent.Dir(root))); day != "" {
			ans["retired_through"] = day
		}
	} else if project == "" {
		hidden := map[string]bool{}
		for _, l := range projectless.Since(since) {
			hidden[l.IntentID] = true
		}
		for _, l := range history.Live(projectless.Lines) {
			hidden[l.IntentID] = true
		}
		recorded := map[string]bool{}
		for _, l := range projectless.Lines {
			recorded[l.IntentID] = true
		}
		for _, dir := range intent.Dirs(root) {
			for _, id := range intent.ProjectlessIDs(dir) {
				if !recorded[id] {
					hidden[id] = true
				}
			}
		}
		if len(hidden) > 0 {
			ans["hidden_without_project"] = len(hidden)
		}
	}
	if checked != nil {
		ans["checked"] = checked
		would := []historyLine{}
		for i, l := range live {
			if results[i] == checkNotSeen {
				would = append(would, s.historyLineOf(l))
			}
		}
		ans["would_close"] = would
		ans["check_note"] = i18n.T("would_close: a read by id, with the key that sent the call, answers «not found»: the resource was removed, or this key no longer sees it — the platform does not tell which. A matching PostgreSQL or Redis card in ERASED or DELETED is omitted from checked live. history writes nothing: the lines stay live in the journal until evo deletes the resource. check_result tells why a live line was not read.",
			"would_close — чтение по ID ключом, которым отправлен вызов, отвечает «не найдено»: ресурс удалён или этот ключ его больше не видит, — какое из двух, платформа не говорит. После проверки кластер PostgreSQL или Redis с совпадающим ID в ERASED или DELETED исключён из корневого массива live. `history` ничего не пишет: в журнале строки остаются живыми, пока ресурс не удалён через evo. check_result — почему живая строка не прочитана.")
	}
	return toJSON(ans), false
}

// External object kinds and operation suffixes use the manifest's field syntax.
var historyIdent = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z][a-z0-9]*)*$`)

func validOfflineExternalTool(group, tool string) bool {
	op, ok := strings.CutPrefix(tool, group+"_")
	return externalGroup.MatchString(group) && !reservedExternalGroups()[group] &&
		ok && len(tool) <= 64 && op != "help" && historyIdent.MatchString(op)
}

// historyCheck also runs without a module catalog. Keep external lines in
// their own namespace so they cannot settle a built-in resource.
func (s *Registry) historyCheck(l history.Line) bool {
	if l.Reason != "" && !clierrors.IsCode(l.Reason) && l.Reason != clierrors.ReasonInterrupted && l.Reason != clierrors.ReasonGeneral {
		return false
	}
	t, known := s.Lookup(l.Tool)
	if l.Tool == "login" || (known && !t.Decl.External) {
		return !strings.Contains(l.Kind, "/")
	}
	if known {
		return t.Decl.Op != nil && l.Kind == t.Decl.Group+"/"+t.Decl.Op.ObjectKind
	}

	group, kind, hasSlash := strings.Cut(l.Kind, "/")
	if !hasSlash || !validOfflineExternalTool(group, l.Tool) || len(kind) > 64 || !historyIdent.MatchString(kind) {
		return false
	}
	// A mounted group must declare the operation, even when a toolset
	// filter hides it from the current client.
	for i := range s.tools {
		if s.tools[i].Group == group {
			return false
		}
	}
	return true
}

// historyLineOf is l as history answers it, with the read that tells an
// outcome not known.
func (s *Registry) historyLineOf(l history.Line) historyLine {
	out := historyLine{Time: l.Time, Tool: l.Tool, Surface: l.Surface, ProjectID: l.ProjectID, Zone: l.Zone, Name: s.displayIntentName(l.Tool, l.Name),
		Target: l.Target, Kind: l.Kind, Parent: l.Parent, ResourceID: l.ResourceID, Outcome: l.Outcome, Reason: l.Reason, OperationID: l.OperationID,
		IntentID: l.IntentID, JobID: l.JobID}
	if l.Outcome == history.Unknown && l.Tool != "login" {
		// Preserve legacy built-in read hints. For an external operation
		// only the mounted declaration can name a safe read.
		if !strings.Contains(l.Kind, "/") || s.declOf(l.Tool).Op != nil {
			out.Check = s.listToolOf(l.Tool)
		}
	}
	return out
}

// historyCheckMax is the most reads one history with check sends: a
// journal of many live lines is checked over several calls, not in one
// burst of reads. Only a line that passed every local condition spends it,
// the oldest first («Риск», conclusion 315).
const historyCheckMax = 50

// What history with check found of a live line (check_result). check only
// says: history is a read and writes nothing, the journal included
// («Риск», conclusion 315, У4).
const (
	// checkNotSeen: the read by id, with the key that sent the call,
	// answers «not found» — the resource was removed, or this key no
	// longer sees it; which, the platform does not tell (У3). The line is
	// in would_close.
	checkNotSeen = "not_seen"
	// checkThere: the read by id finds the resource.
	checkThere = "there"
	checkGone  = "gone"
	// checkReadFailed: the read answered neither «there» nor «not found»
	// (403, 401, 429, 5xx, a cut): not checked.
	checkReadFailed = "read_failed"
	// checkOtherKey: the call was sent with another key, which may see
	// what this one does not (R-82).
	checkOtherKey = "other_key"
	// checkNoKey: the line or this run names no key.
	checkNoKey = "no_key"
	// checkNoRead: the kind has no read by id.
	checkNoRead = "no_read_by_id"
	// checkNotByID: the line has no id from the cloud — an outcome not
	// known, whose id may be the name of the call's argument (У2 of 311).
	checkNotByID = "not_by_id"
	// checkNoProject: the line names no project — a call by id (R-82).
	checkNoProject = "no_project"
	// checkInParent: the resource lives in a parent, which a read by its
	// id does not take (У5).
	checkInParent = "in_parent"
	// checkTooNew: the line is younger than madeListGrace: a read may not
	// show a resource just made yet (У1).
	checkTooNew = "too_new"
	// checkLater: a later live line names the same resource; that one is
	// read (У2).
	checkLater = "later_line"
	// checkOverBudget: not read in this call (historyCheckMax).
	checkOverBudget = "over_budget"
)

// historyChecked counts what history with check did: the reads sent, the
// lines it would close, and the lines not read, by why.
type historyChecked struct {
	Gone       int            `json:"gone,omitempty"`
	Read       int            `json:"read"`
	WouldClose int            `json:"would_close"`
	NotChecked map[string]int `json:"not_checked,omitempty"`
}

// checkLive reads by id each live line of the indexes visible (oldest
// first) that names a resource of a project by its id from the cloud
// (created, found), with the rule of doctor (readByID) and the key cur of
// this run, and tells what it found (the ТЗ of the journal, У7; «Риск»,
// conclusion 315). It writes nothing: a line the read does not see is
// would_close. The cloud is only read.
func (s *Registry) checkLive(ctx context.Context, live []history.Line, visible []int, defaultEngine *engine.Engine) (*historyChecked, map[int]string) {
	type redisScope struct{ project, account, key string }
	redisLists := map[redisScope]*redisHistoryRead{}
	engines := map[string]*engine.Engine{}
	out := &historyChecked{NotChecked: map[string]int{}}
	results := map[int]string{}
	type identity struct{ project, kind, parent, id, key, account, fingerprint string }
	resource := func(l history.Line) identity {
		k := identity{project: l.ProjectID, kind: l.Kind, parent: l.Parent, id: l.ResourceID, fingerprint: l.KeyFingerprint}
		if l.Key != nil {
			k.key, k.account = l.Key.KeyID, l.Key.ServiceAccountID
		}
		return k
	}
	latest := map[identity]int{}
	for _, i := range visible {
		if historyIDReadable(live[i]) {
			latest[resource(live[i])] = i
		}
	}
	fresh := clock.Now().Add(-madeListGrace)
	cardBudget := historyCheckMax
	for _, i := range visible {
		l := live[i]
		eng := defaultEngine
		if s.projectBound {
			var known bool
			if eng, known = engines[l.ProjectID]; !known {
				eng, _ = s.engineForRecord(l.ProjectID)
				engines[l.ProjectID] = eng
			}
			if eng == nil {
				results[i] = checkReadFailed
				out.NotChecked[checkReadFailed]++
				continue
			}
		}
		cur := eng.Maker()
		at, _ := time.Parse(time.RFC3339, l.Time)
		k := cardOf(l.Tool)
		_, diskDelete := diskDeletion(l.Tool)
		why := ""
		switch {
		case l.Tool == "destroy" && l.Outcome == history.Unknown && l.ResourceID != "":
			why = "cleanup_unconfirmed"
		case !historyIDReadable(l):
			why = checkNotByID
		case l.ProjectID == "" && !((l.Tool == "pg_delete" || l.Tool == "redis_delete" || diskDelete) && !s.projectBound):
			why = checkNoProject
		case l.Parent != "":
			why = checkInParent
		case l.Key == nil || cur == nil || l.Key.KeyID == "" || cur.KeyID == "":
			why = checkNoKey
		case l.Key.KeyID != cur.KeyID || l.Key.Other(cur):
			why = checkOtherKey
		case latest[resource(l)] != i:
			why = checkLater
		case at.After(fresh):
			why = checkTooNew
		case k != kindRedis:
			why = map[readSkip]string{readNoCard: checkNoRead, readOtherKey: checkOtherKey, readNoKey: checkNoKey, readNoKeyProof: checkNoKey}[readSkipOf(k, l.Key, l.KeyFingerprint, eng)]
		}
		remaining := cardBudget
		if why == "" && remaining <= 0 {
			why = checkOverBudget
		}
		if why != "" {
			results[i] = why
			out.NotChecked[why]++
			continue
		}
		terminalCluster := k == kindPG || k == kindRedis
		var m map[string]any
		var notSeen bool
		var err error
		var reads int
		switch k {
		case kindPG:
			m, reads, err = readPGHistoryCard(ctx, eng, l.ResourceID, remaining)
			notSeen = reads > 0 && err != nil && notThere(err)
		case kindRedis:
			scope := redisScope{eng.Config.ProjectID, cur.ServiceAccountID, cur.KeyID}
			redis := redisLists[scope]
			if redis == nil {
				redis = &redisHistoryRead{}
				redisLists[scope] = redis
			}
			before := redis.pages
			m, notSeen, reads, err = redis.card(ctx, eng, l, remaining)
			cardBudget -= redis.pages - before
		case kindDisk:
			// Membership pages and retries share the same request budget as cards.
			budgetCtx, attempts := httpretry.LimitReadAttempts(ctx, remaining)
			var skip readSkip
			m, notSeen, skip, err = s.readByID(budgetCtx, k, l.ResourceID, l.Key, l.KeyFingerprint, eng)
			spent := attempts()
			if skip != readSent {
				results[i] = checkReadFailed
				out.NotChecked[checkReadFailed]++
				cardBudget -= max(1, spent)
				continue
			}
			if spent == 0 {
				notSeen = false
			} else if !s.projectBound {
				reads = spent
			} else {
				reads = 1
				cardBudget -= max(0, spent-1)
			}
		default:
			// Retries and public/private API probes share the same request budget.
			budgetCtx, attempts := httpretry.LimitReadAttempts(ctx, remaining)
			m, notSeen, _, err = s.readByID(budgetCtx, k, l.ResourceID, l.Key, l.KeyFingerprint, eng)
			reads = attempts()
			if reads == 0 {
				notSeen = false
			}
		}
		out.Read += reads
		// A check that failed before its GET still used one of the slots
		// for checking cards, so a failed token exchange cannot run unbounded.
		cardBudget -= max(1, reads)
		switch {
		// A missing card cannot establish the project of a legacy delete.
		case notSeen && (!terminalCluster || l.ProjectID != ""):
			results[i] = checkNotSeen
			out.WouldClose++
		case err != nil || !historyCardMatches(k, l, m, eng.Config.ProjectID):
			results[i] = checkReadFailed
			out.NotChecked[checkReadFailed]++
		case terminalCluster && statusGone(firstNonEmptyStr(stringArg(m, "status"), stringArg(m, "state"))):
			results[i] = checkGone
			out.Gone++
		default:
			results[i] = checkThere
		}
	}
	for _, i := range visible {
		if results[i] == checkLater && results[latest[resource(live[i])]] == checkGone {
			results[i] = checkGone
			out.NotChecked[checkLater]--
			if out.NotChecked[checkLater] == 0 {
				delete(out.NotChecked, checkLater)
			}
		}
	}
	return out, results
}

// Read the card with the key checked against the journal line. Only GET
// attempts spend the budget, including retries after a transient error.
func readPGHistoryCard(ctx context.Context, eng *engine.Engine, id string, remaining int) (map[string]any, int, error) {
	cli, err := pgClientForEngine(ctx, eng)
	if err != nil {
		return nil, 0, err
	}
	ctx, attempts := httpretry.LimitReadAttempts(ctx, remaining)
	card, err := cli.GetCluster(ctx, id)
	return card, attempts(), err
}

// historyCardMatches verifies the identity used to interpret a journal read.
func historyCardMatches(k *ownerKind, l history.Line, m map[string]any, activeProject string) bool {
	if len(m) == 0 {
		return false
	}
	switch k {
	case kindPG, kindRedis:
		// For older deletes recorded by ID alone, the checking profile is
		// the only project available to compare with the returned card.
		expectedProject := firstNonEmptyStr(l.ProjectID, activeProject)
		return expectedProject != "" && projectscope.Canonical(projectField(m)) == projectscope.Canonical(expectedProject) && stringArg(m, "id") == l.ResourceID
	case kindDisk:
		return diskCardMatches(m, l.ResourceID, firstNonEmptyStr(l.ProjectID, activeProject))
	case historyVMCard, kindKafka, kindDNSZone, kindDNSRecord:
		return stringArg(m, "id") == l.ResourceID
	default:
		return true
	}
}

// A journal written before disk reads may lack the fingerprint its pending
// intent already stored. Match both records in the same local directory.
func recoverDiskJournalKeys(lines []history.Line, pending []intent.Intent, dir string) {
	byID := make(map[string]intent.Intent)
	for _, in := range pending {
		if in.Dir == dir && in.Ended && in.Key != nil && in.KeyFingerprint != "" {
			byID[in.ID] = in
		}
	}
	for i, l := range lines {
		if l.KeyFingerprint != "" || l.Outcome != history.Unknown || l.Key == nil {
			continue
		}
		in, ok := byID[l.IntentID]
		if !ok || in.Tool != l.Tool || in.ProjectID != l.ProjectID || in.Target != l.Target ||
			in.Key.KeyID != l.Key.KeyID || in.Key.ServiceAccountID != l.Key.ServiceAccountID {
			continue
		}
		if d, disk := diskDeletion(l.Tool); disk {
			if id, ok := strings.CutPrefix(in.Target, d.arg+"="); ok && isUUID(id) && (l.ResourceID == "" || l.ResourceID == id) {
				lines[i].KeyFingerprint = in.KeyFingerprint
			}
		}
	}
}

// Disk deletion receipts can name the target only in the argument recorded locally.
func diskDeletion(tool string) (deleteTarget, bool) {
	d, ok := deleteOf(tool)
	return d, ok && cardOf(tool) == kindDisk
}

// A partial VM create can still name the cloud ID. A partial destroy
// also covers addresses and rules that a read of the VM cannot settle.
func historyIDReadable(l history.Line) bool {
	if l.Format != history.Format || l.ResourceID == "" || l.Kind != resourceKind(l.Tool) {
		return false
	}
	switch l.Outcome {
	case history.Created, history.Found:
		return true
	case history.Unknown:
		if d, disk := diskDeletion(l.Tool); disk {
			if l.Target == "" {
				return isUUID(l.ResourceID)
			}
			id, ok := strings.CutPrefix(l.Target, d.arg+"=")
			return ok && isUUID(id) && id == l.ResourceID
		}
		switch l.Tool {
		case "deploy", "deploy_apply", "provision", "pg_delete", "redis_delete":
			return isUUID(l.ResourceID)
		}
	}
	return false
}

// Redis often omits project_id from GET by ID. Cache only the complete list
// of the selected project so a later card can retry within the remaining budget.
type redisHistoryRead struct {
	client  *dbaas.Client
	members map[string]bool
	pages   int // project-list GETs consume budget but are not reads by ID
}

func (r *redisHistoryRead) card(ctx context.Context, eng *engine.Engine, l history.Line, remaining int) (map[string]any, bool, int, error) {
	project := eng.Config.ProjectID
	if r.client == nil {
		token, err := eng.Auth.Token(ctx)
		if err != nil {
			return nil, false, 0, err
		}
		r.client = dbaas.New(token.Value, project, redisHost)
	}
	cardCtx, cardAttempts := httpretry.LimitReadAttempts(ctx, remaining)
	m, err := r.client.GetCluster(cardCtx, l.ResourceID)
	reads := cardAttempts()
	if err != nil {
		return nil, reads > 0 && notThere(err), reads, err
	}
	cardProject := projectField(m)
	if stringArg(m, "id") != l.ResourceID || cardProject != "" || project == "" || (l.ProjectID != "" && projectscope.Canonical(l.ProjectID) != projectscope.Canonical(project)) {
		return m, false, reads, nil
	}
	if r.members == nil {
		listBudget := remaining - reads
		listCtx, listAttempts := httpretry.LimitReadAttempts(ctx, listBudget)
		items, _, err := r.client.ListClustersWithin(listCtx, nil, listBudget)
		r.pages += listAttempts()
		ids, err := clusterIDs(items, err)
		if err != nil {
			return nil, false, reads, err
		}
		r.members = make(map[string]bool, len(ids))
		for _, id := range ids {
			r.members[id] = true
		}
	}
	if r.members[l.ResourceID] {
		m["project_id"] = project
	}
	return m, false, reads, nil
}

var historyVMCard = &ownerKind{card: func(ctx context.Context, c *ownerCall, id string) (map[string]any, error) {
	eng, err := c.engine(ctx)
	if err != nil {
		return nil, err
	}
	vm, err := eng.Cloud.GetVM(ctx, id)
	if err != nil {
		return nil, err
	}
	if vm == nil {
		return nil, nil
	}
	return map[string]any{"id": vm.ID, "state": vm.Status}, nil
}}

// cardOf is the kind of the resource tool makes or removes, as its delete
// addresses it by id: its read by id tells whether the resource is there
// (readByID). nil when the delete names none.
func cardOf(tool string) *ownerKind {
	del := tool
	if c, ok := createdOf(tool); ok && c.delete != "" {
		del = c.delete
	}
	if del == "redis_delete" {
		return kindRedis
	}
	if del == "destroy" {
		return historyVMCard
	}
	d, ok := deleteOf(del)
	if !ok {
		return nil
	}
	for _, a := range decls[del].IDArgs {
		if a.name == d.arg {
			return a.kind
		}
	}
	return nil
}

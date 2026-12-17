// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package history is the journal of changes of evo (D43): a line for each
// end of a call that changes the cloud — what the call made or removed,
// and what is not known of it — kept beside the records of intents
// (internal/intent) in the same data directory. It is how evo finds again
// what it made: a record of an intent says a call is under way or cut, a
// line here says how it ended, and a later line of the same intent says
// what was found of it after.
//
// A line holds no value of an argument: the names of the resource the
// record of the intent holds (a name, «argument=id»), the ids of the
// answer, the outcome and the code of an error. A secret is not in it by
// construction, not by a mask. The file is append-only; it is not sent
// anywhere.
//
// The journal of changes is not the session journal (internal/journal,
// D46, evo diag): that one is a dogfood's record of every call, off by
// default; this one is on always (the owner's decision of 17.11) and
// holds the changes only.
package history

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// The outcomes of a line: a closed list.
const (
	// Created: the call made a resource; ResourceID names it.
	Created = "created"
	// Deleted: the call removed the resource.
	Deleted = "deleted"
	// AlreadyDeleted: the resource was not there to remove (D26).
	AlreadyDeleted = "already_deleted"
	// Changed: the call changed a resource that was there and is there
	// after it — a reboot, a resize, a rule of a group.
	Changed = "changed"
	// Error: the cloud refused the call; nothing was changed. Reason is
	// its code.
	Error = "error"
	// Unknown: what the call did is not known — it was cut, the cloud's
	// answer named nothing, the operation goes on, or a person was asked
	// about it. The line is live until a later line of the same intent.
	Unknown = "unknown"
	// Found: a later call read what an earlier one of the same intent did
	// — its resource is listed, its repeat answered, its operation ended.
	Found = "found"
	// NotFound: a read of evo answered that the resource of the intent is
	// not there.
	NotFound = "not_found"
)

// outcomes is the closed list of the outcomes above.
var outcomes = map[string]bool{
	Created: true, Deleted: true, AlreadyDeleted: true, Changed: true,
	Error: true, Unknown: true, Found: true, NotFound: true,
}

// Known tells an outcome of the closed list.
func Known(outcome string) bool { return outcomes[outcome] }

// Outcome is what the end of a call says of it: the part of a line the
// caller knows and the record of the intent does not.
type Outcome struct {
	// CleanupPending means this result cannot settle an earlier interrupted
	// operation: its resource cleanup still awaits confirmation.
	CleanupPending bool
	// CreateReceipt distinguishes an ID returned by create from a match by name.
	CreateReceipt bool
	Result        string
	// Kind is the kind of the resource ("disk"): with ResourceID it tells
	// one resource from another of the same id or name.
	Kind string
	// Parent is the resource the resource lives in, as «argument=id»
	// ("cluster_id=…", "bucket=…"): a name is one in one parent only.
	Parent      string
	ResourceID  string
	Reason      string
	OperationID string
	JobID       string
}

// Format is the version of the form of a line: a reader skips a line of
// another form rather than reads it wrong (a newer evo wrote it).
const Format = 1

// Line is one line of the journal.
type Line struct {
	CreateReceipt bool `json:"create_receipt,omitempty"`
	// Format is the form of the line (Format); Append sets it.
	Format int `json:"format"`
	// Time is when the line was written, by internal/clock: a value
	// history gives in its answer (CLAUDE.md §5).
	Time      string `json:"time"`
	Tool      string `json:"tool"`
	Surface   string `json:"surface,omitempty"`
	ProjectID string `json:"project_id,omitempty"`
	Zone      string `json:"zone,omitempty"`
	// Name and Target are how the record of the intent names the
	// resource: a name, «argument=id». Not a value of a secret.
	Name        string `json:"name,omitempty"`
	Target      string `json:"target,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Parent      string `json:"parent,omitempty"`
	ResourceID  string `json:"resource_id,omitempty"`
	Outcome     string `json:"outcome"`
	Reason      string `json:"reason,omitempty"`
	OperationID string `json:"operation_id,omitempty"`
	// IntentID is the id of the record of the intent: the lines of one
	// call share it, and the last one says what is known of it.
	IntentID string `json:"intent_id"`
	JobID    string `json:"job_id,omitempty"`
	// StateDir is the folder of the state the call went with; "" for
	// the configuration's (evo login).
	StateDir string `json:"state_dir,omitempty"`
	// Key is the key the call was sent with, as the record of the intent
	// keeps it: a read by id that finds the resource gone closes the line
	// only with that key — another key may not see it (У7, R-82). Not in
	// the answer of history.
	Key *state.Maker `json:"key,omitempty"`
	// KeyFingerprint identifies the sending key locally when checking disk records.
	KeyFingerprint string `json:"key_fingerprint,omitempty"`
}

// DirName is the directory of the journal: beside intents/.
const DirName = "history"

// DirOf is the directory of the journal of the intents of intentsDir: the
// journal is of the same folder of state, or of the configuration (evo
// login), as the intents are.
func DirOf(intentsDir string) string {
	return filepath.Join(filepath.Dir(intentsDir), DirName)
}

// lockWait is how long a line waits for another process that writes one:
// a line is a write of a few hundred bytes.
const lockWait = 2 * time.Second

// DurableSyncFile and DurableSyncDir flush journal data and directory entries
// to durable storage in AppendDurable. Tests may replace them to inject sync
// faults.
var (
	DurableSyncFile = func(f *os.File) error { return f.Sync() }
	DurableSyncDir  = config.SyncDir
)

// Append writes l as one line of the file of its day (UTC) in dir, under
// the lock of the directory. A line whose outcome is not of the list, or
// whose time is not a time, is not written. The directory and the file
// are evo's own: a link in their place is refused, not followed.
func Append(dir string, l Line) error {
	if !Known(l.Outcome) {
		return fmt.Errorf("outcome %q is not of the journal", l.Outcome)
	}
	if fi, err := os.Lstat(dir); err == nil && !fi.IsDir() {
		return fmt.Errorf("%s is not a directory of evo", dir)
	}
	return writeLine(dir, l, false)
}

// AppendDurable writes l like Append and fsyncs both the journal file and its
// directory before returning so critical settlement records survive an OS
// crash or power loss.
func AppendDurable(dir string, l Line) error {
	if !Known(l.Outcome) {
		return errors.New(i18n.Tf("outcome %q is not of the journal", "исход %q не относится к журналу", l.Outcome))
	}
	if fi, err := os.Lstat(dir); err == nil && !fi.IsDir() {
		return errors.New(i18n.Tf("%s is not a directory of evo", "%s не является каталогом evo", dir))
	}
	return writeLine(dir, l, true)
}

func writeLine(dir string, l Line, durable bool) error {
	l.Format = Format
	// What evo writes evo reads: a text longer than a reader takes is cut,
	// with a mark, not dropped with its line (311, У1).
	for _, f := range []*string{&l.Tool, &l.Surface, &l.ProjectID, &l.Zone, &l.Name, &l.Target, &l.Kind, &l.Parent, &l.ResourceID, &l.Reason, &l.OperationID, &l.JobID, &l.StateDir, &l.KeyFingerprint} {
		*f = fit(*f)
	}
	if l.Key != nil {
		k := *l.Key
		k.ServiceAccountID, k.KeyID = fit(k.ServiceAccountID), fit(k.KeyID)
		l.Key = &k
	}
	at, err := time.Parse(time.RFC3339, l.Time)
	if err != nil {
		return err
	}
	// A reader takes evo's form of a time only — UTC, whole seconds, as
	// clock gives it: one width, so the order of the text is the order of
	// the times (Астра, #2229). Lines of one second keep the order they
	// are written in.
	l.Time = at.UTC().Format(time.RFC3339)
	if err := config.MkdirPrivate(dir); err != nil {
		return err
	}
	data, err := json.Marshal(l)
	if err != nil {
		return err
	}
	unlock, err := state.FileLock(filepath.Join(dir, DirName+".lock"), lockWait)
	if err != nil {
		return err
	}
	defer unlock()
	f, err := config.OpenNoFollow(FileOf(dir, at), os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	// A write cut short — a kill, a full disk — leaves a line with no
	// end: the new line starts on a line of its own, so it is read whole,
	// and the torn bytes stay a line a reader skips (Астра, #2167).
	line := append(data, '\n')
	if fi, err := f.Stat(); err == nil && fi.Size() > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, fi.Size()-1); err != nil {
			f.Close()
			return err
		}
		if last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	if _, err := f.Write(line); err != nil {
		f.Close()
		return err
	}
	if durable {
		syncFile := DurableSyncFile
		if syncFile == nil {
			syncFile = func(f *os.File) error { return f.Sync() }
		}
		if err := syncFile(f); err != nil {
			f.Close()
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if durable {
		syncDir := DurableSyncDir
		if syncDir == nil {
			syncDir = config.SyncDir
		}
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	return nil
}

// SyncJournalDurable re-confirms that all journal files in dir and the
// directory itself are durably flushed to storage using DurableSyncFile and
// DurableSyncDir before callers remove the last remaining local proof (such as
// an open intent receipt).
func SyncJournalDurable(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return &os.PathError{Op: "syncdir", Path: dir, Err: os.ErrInvalid}
	}
	unlock, err := state.FileLock(filepath.Join(dir, DirName+".lock"), lockWait)
	if err != nil {
		return err
	}
	defer unlock()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	syncFile := DurableSyncFile
	if syncFile == nil {
		syncFile = func(f *os.File) error { return f.Sync() }
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		if !e.Type().IsRegular() {
			return &os.PathError{Op: "open", Path: filepath.Join(dir, e.Name()), Err: os.ErrInvalid}
		}
		f, err := config.OpenNoFollow(filepath.Join(dir, e.Name()), os.O_RDWR, 0)
		if err != nil {
			return err
		}
		serr := syncFile(f)
		cerr := f.Close()
		if serr != nil {
			return serr
		}
		if cerr != nil {
			return cerr
		}
	}
	syncDir := DurableSyncDir
	if syncDir == nil {
		syncDir = config.SyncDir
	}
	return syncDir(dir)
}

// FileOf is the file of the day of at in dir.
func FileOf(dir string, at time.Time) string {
	return filepath.Join(dir, at.UTC().Format("2006-01-02")+".jsonl")
}

// Live are the lines of what may still be in the cloud, in the order of
// lines: the reading history and the cleanup share (the ТЗ of the
// journal, §0, 7 and 9). A line closes only on an outcome that is certain;
// in doubt it is live («Риск», conclusion 300). Two things are live:
//
//   - a call whose last line is unknown, or found with no id: what it did
//     is not known, or not where;
//   - a resource with a line created or found and no later line that says
//     it is gone (deleted, already_deleted, not_found) of the same kind,
//     parent and id in the same project — a database of one cluster is
//     not the database of the name in another (Астра, #2165). A line with no project — a call on a
//     resource by its id, whose project the call did not know (R-82) —
//     meets a line of any project of the same kind and id: an id names one
//     resource; a name in two projects names two (У4).
//
// A line changed, error or found with no id closes nothing: a VM rebooted
// or resized is the VM created, live until it is deleted. A line of a form
// or an outcome a reader does not know is live: a newer evo wrote it, and
// what it says is not this one's to drop.
func Live(lines []Line) []Line {
	return selectLive(lines, false)
}

// LiveByProject resolves each intent within its recorded project. The caller
// has already excluded records without an admitted project.
func LiveByProject(lines []Line) []Line {
	return selectLive(lines, true)
}

func selectLive(lines []Line, byProject bool) []Line {
	live := liveMask(lines, byProject)
	var out []Line
	for i, l := range lines {
		if live[i] {
			out = append(out, l)
		}
	}
	return out
}

// liveMask is Live by position: live[i] tells lines[i].
func liveMask(lines []Line, byProject bool) []bool {
	type receipt struct{ id, project string }
	last := map[receipt]int{}
	type mark struct {
		i        int
		project  string
		intentID string
		outcome  string
	}
	held := map[string][]mark{} // created or found, not gone yet
	gone := map[string][]mark{} // deleted, already_deleted, not_found
	key := func(l Line) string { return l.Kind + "\x00" + l.Parent + "\x00" + l.ResourceID }
	// The lines are taken in the order of their times, whatever the order
	// of the caller's: history and the pruning find the same live, a clock
	// turned back included — a delete written later with an earlier time
	// is earlier (Астра, #2296). Lines of one time keep their order.
	order := make([]int, len(lines))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return lines[order[a]].Time < lines[order[b]].Time })
	rank := make([]int, len(lines))
	for r, i := range order {
		rank[i] = r
	}
	for _, i := range order {
		l := lines[i]
		// A line of a form or an outcome this reader does not know is
		// kept, as data, and acts on no other: what it says is not
		// this reader's to trust (Астра, #2168).
		if l.Format != Format || !Known(l.Outcome) {
			continue
		}
		call := receipt{id: l.IntentID}
		if byProject {
			call.project = l.ProjectID
		}
		last[call] = i
		if l.ResourceID == "" {
			continue
		}
		k := key(l)
		switch l.Outcome {
		case Created, Found:
			replaced := false
			if l.IntentID != "" {
				for idx := range held[k] {
					h := held[k][idx]
					if h.intentID == l.IntentID && h.outcome == l.Outcome && h.project == l.ProjectID {
						held[k][idx].i = i
						replaced = true
						break
					}
				}
			}
			if !replaced {
				held[k] = append(held[k], mark{i: i, project: l.ProjectID, intentID: l.IntentID, outcome: l.Outcome})
			}
		case Deleted, AlreadyDeleted, NotFound:
			gone[k] = append(gone[k], mark{i: i, project: l.ProjectID})
			kept := held[k][:0]
			for _, h := range held[k] {
				if !sameProject(h.project, l.ProjectID) {
					kept = append(kept, h)
				}
			}
			held[k] = kept
		}
	}
	// goneAfter tells a resource a later line says is gone: an outcome
	// not known of a call on it is known now (311-3).
	goneAfter := func(l Line, at int) bool {
		for _, g := range gone[key(l)] {
			if rank[g.i] > rank[at] && sameProject(g.project, l.ProjectID) {
				return true
			}
		}
		return false
	}
	live := map[int]bool{}
	for _, i := range last {
		l := lines[i]
		switch {
		case l.Outcome == Unknown && l.ResourceID != "" && goneAfter(l, i):
		case l.Outcome == Unknown || (l.Outcome == Found && l.ResourceID == ""):
			live[i] = true
		}
	}
	for i, l := range lines {
		if l.Format != Format || !Known(l.Outcome) {
			live[i] = true
		}
	}
	for _, hs := range held {
		for _, h := range hs {
			live[h.i] = true
		}
	}
	mask := make([]bool, len(lines))
	for i := range lines {
		mask[i] = live[i]
	}
	return mask
}

// sameProject tells two lines of one project: the same one, or a line
// with none — a call on a resource by id, whose project the call did not
// know (R-82); an id names one resource, whatever the project («Риск»,
// conclusion 300, У4).
func sameProject(a, b string) bool { return a == "" || b == "" || a == b }

// cutMark ends a text cut to maxText.
const cutMark = "…[cut]"

// fit is s cut to maxText bytes, on a rune, with cutMark; s itself when it
// fits. A text that is not UTF-8 — an argument of the CLI may be one — is
// written quoted, its bytes escaped: the JSON encoder would make each such
// byte U+FFFD, and two names one («Риск», conclusion 331, 331-1).
func fit(s string) string {
	if !utf8.ValidString(s) {
		s = strconv.Quote(s)
	}
	if len(s) <= maxText {
		return s
	}
	n := maxText - len(cutMark)
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + cutMark
}

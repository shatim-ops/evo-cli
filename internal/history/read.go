// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package history

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/shatim-ops/evo-cli/internal/config"
)

// fileForm is the name of a file of a day: anything else in the directory
// is not read.
var fileForm = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}\.jsonl$`)

// intentForm is the form of the id of a record of an intent.
var intentForm = regexp.MustCompile(`^[0-9a-f]{16}$`)

// maxText is the longest text a field of a line carries: the writer cuts
// a longer one (Append), so what evo writes evo reads — an S3 key is up
// to 1024 bytes («Риск», conclusion 311, У1).
const maxText = 2048

// maxLine is the longest line read: every field at maxText still fits.
// A longer line is not of evo's; it is skipped by itself, and the lines
// after it are read.
const maxLine = 64 << 10

// Journal is what a read of the journal found: the lines in their order,
// and how many were not read — of another form, a reason or a tool a
// reader does not know, broken. A line not read does not fail the read:
// the file is the user's, and a line in it is untrusted input (the ТЗ of
// the journal, §0, 6, У5).
type Journal struct {
	Lines   []Line
	Skipped int
	// taken are the lines taken, as they are: one met twice is one.
	// skipped are the lines not taken, counted once each. A line not taken
	// where it stands — another day's in the file of a day — shadows no
	// copy of it that may be taken where that stands.
	taken, skipped map[string]bool
}

// Check is what a reader knows of a line beyond its form: the tool is of
// the registry, the reason is a code of evo. nil checks the form only.
type Check func(l Line) bool

// ReadAll reads every file of a day in dir, oldest first, then the live
// lines of the files pruned (LiveName) and the lines that stood in a file
// not their day's (StrayName), which it skips. A file that is not a regular one of
// evo's form — a link, a directory, another name — is not read. A line
// read twice — a pruning killed between keeping a live line and removing
// its file — is one line.
func ReadAll(dir string, check Check) (Journal, error) {
	return ReadSelected(dir, check, nil)
}

// ReadSelected silently omits records belonging to another project, including
// malformed records with an identifiable owner. Anything that cannot be
// attributed still counts as skipped, so a caller can decline to infer ownership.
func ReadSelected(dir string, check Check, project func(string) bool) (Journal, error) {
	return readSelected(dir, check, project, nil)
}

// ReadSelectedContext behaves like ReadSelected and stops early if ctx is
// cancelled or its deadline expires, returning the context error so callers do
// not mistake a partial scan for a complete journal.
func ReadSelectedContext(ctx context.Context, dir string, check Check, project func(string) bool) (Journal, error) {
	return readSelected(dir, check, project, ctx.Err)
}

func readSelected(dir string, check Check, project func(string) bool, aborted func() error) (Journal, error) {
	if aborted != nil {
		if err := aborted(); err != nil {
			return Journal{}, err
		}
	}
	info, err := os.Stat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return Journal{}, nil
		}
		return Journal{}, err
	}
	if !info.IsDir() {
		return Journal{}, &os.PathError{Op: "readdir", Path: dir, Err: syscall.ENOTDIR}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return Journal{}, err
	}
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() && fileForm.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	names = readOrder(names)
	j := Journal{taken: map[string]bool{}, skipped: map[string]bool{}}
	retired := RetiredThrough(dir)
	for _, name := range names {
		if aborted != nil {
			if err := aborted(); err != nil {
				return Journal{}, err
			}
		}
		data, err := config.ReadFileNoFollow(filepath.Join(dir, name))
		if err != nil {
			if !os.IsNotExist(err) {
				j.Skipped++
			}
			continue
		}
		if err := j.readLines(data, fileCheck(name, retired, check), project, aborted); err != nil {
			return Journal{}, err
		}
	}
	return j, nil
}

// readOrder is the order a reader and the pruning read the files of a
// journal in: the days, oldest first, then LiveName, then StrayName. A line
// is taken once, where it is first met and may be taken (taken, liveOfRaw):
// a copy where it may not — another day's in the file of a day — shadows
// none. A copy LiveName
// holds after a pruning killed before it removed the file of its day is met
// in that file first — lines of one second keep the order they were written
// in, whatever file holds them («Риск», conclusion 324 revised). LiveName
// holds lines of retired days only, older than every file kept.
func readOrder(days []string) []string {
	return append(append([]string(nil), days...), LiveName, StrayName)
}

// ofFile says whether the line l may stand in the file name of a journal
// whose files are retired through the day retired (RetiredThrough): a line
// of the file of a day is of that day — Append writes a line to the file of
// the day of its time — and a line of another day there is not evo's
// («Риск», conclusion 324, 324-3: a line of another day reordered what is
// live; Астра, #2346, #2347). LiveName holds the lines of the days retired
// — a pruning marks the day before it writes them — and a line of a day
// after is not evo's there either: it would close a line of a file kept.
// StrayName holds the lines that stood where they may not: none stands
// there.
func ofFile(name, retired string, l Line) bool {
	switch name {
	case LiveName:
		return retired != "" && l.Time[:len(time.DateOnly)] <= retired
	case StrayName:
		return false
	}
	return strings.HasPrefix(l.Time, strings.TrimSuffix(name, ".jsonl")+"T")
}

// fileCheck is check for the lines of the file name: a line not of its file
// (ofFile) is not taken, as a line check refuses. The reader and the pruning
// take the lines of a file by it alike.
func fileCheck(name, retired string, check Check) Check {
	return func(l Line) bool {
		return ofFile(name, retired, l) && (check == nil || check(l))
	}
}

// readLines adds the lines of the file data, stopping early if aborted returns a non-nil error.
func (j *Journal) readLines(data []byte, check Check, project func(string) bool, aborted func() error) error {
	for i, raw := range lines(data) {
		if aborted != nil && i&63 == 0 {
			if err := aborted(); err != nil {
				return err
			}
		}
		if j.taken[string(raw)] {
			continue
		}
		l, ok := parse(raw)
		if project != nil {
			if ok && !project(l.ProjectID) {
				continue
			}
			if !ok {
				var owner struct {
					Project *string `json:"project_id"`
				}
				if len(raw) <= maxLine && json.Unmarshal(raw, &owner) == nil && owner.Project != nil && !project(*owner.Project) {
					continue
				}
			}
		}
		if !ok || (check != nil && !check(l)) {
			if !j.skipped[string(raw)] {
				j.skipped[string(raw)] = true
				j.Skipped++
			}
			continue
		}
		j.taken[string(raw)] = true
		j.Lines = append(j.Lines, l)
	}
	if aborted != nil {
		return aborted()
	}
	return nil
}

// parse is the line raw as a reader takes it, and whether it is one of
// evo's form: not longer than a reader takes, valid UTF-8 — evo writes it
// by the JSON encoder, which never writes another; decoded, a byte that is
// not would become U+FFFD, and two resources of different ids one, a
// broken line closing another's live one (Астра, #2260) — and wellFormed.
func parse(raw []byte) (Line, bool) {
	var l Line
	if len(raw) > maxLine || !utf8.Valid(raw) || loneSurrogate(raw) || json.Unmarshal(raw, &l) != nil || !wellFormed(l) {
		return Line{}, false
	}
	return l, true
}

// loneSurrogate tells a line that escapes half of a surrogate pair alone
// (\ud800): ASCII on the line, but the decoder makes it U+FFFD, as it makes
// a byte that is not UTF-8 — two ids would become one («Риск», conclusion
// 331, У1). The JSON encoder of evo never writes one. A pair (\ud83d\ude00)
// is a character, and an escaped backslash is skipped whole.
func loneSurrogate(raw []byte) bool {
	surrogate := func(i int) (rune, bool) {
		if i+6 > len(raw) || raw[i] != '\\' || raw[i+1] != 'u' {
			return 0, false
		}
		var r rune
		for _, c := range raw[i+2 : i+6] {
			switch {
			case c >= '0' && c <= '9':
				r = r<<4 | rune(c-'0')
			case c >= 'a' && c <= 'f':
				r = r<<4 | rune(c-'a'+10)
			case c >= 'A' && c <= 'F':
				r = r<<4 | rune(c-'A'+10)
			default:
				return 0, false
			}
		}
		return r, true
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		r, ok := surrogate(i)
		switch {
		case !ok:
			i++ // \\, \", \n…: the next byte is the escape's own
		case r >= 0xD800 && r <= 0xDBFF:
			if low, ok := surrogate(i + 6); !ok || low < 0xDC00 || low > 0xDFFF {
				return true
			}
			i += 11
		case r >= 0xDC00 && r <= 0xDFFF:
			return true
		default:
			i += 5
		}
	}
	return false
}

// lines are the lines of data that are not blank, whatever their length:
// a line too long for a reader is skipped by itself, not the rest of its
// file with it («Риск», conclusion 311, У1).
func lines(data []byte) [][]byte {
	var out [][]byte
	for _, raw := range bytes.Split(data, []byte{'\n'}) {
		raw = bytes.TrimRight(raw, "\r")
		if len(bytes.TrimSpace(raw)) != 0 {
			out = append(out, raw)
		}
	}
	return out
}

// wellFormed tells a line of evo's form: this format, an outcome of the
// list, a time in UTC as evo writes it — the lines are ordered by it —
// the id of a record, texts of a bounded length. A text may hold a line
// break: it is a value in JSON, escaped, on the line of its record; the
// answer marks it untrusted and the table of the CLI cleans it.
func wellFormed(l Line) bool {
	if l.Format != Format || !Known(l.Outcome) || !intentForm.MatchString(l.IntentID) || l.Tool == "" {
		return false
	}
	// evo's form of a time only — UTC, whole seconds, as Append writes it:
	// the lines are ordered by its text, and a time with an offset or a
	// fraction of a second would order them wrong — an earlier delete
	// would close a later create (311-1; Астра, #2229).
	if at, err := time.Parse(time.RFC3339, l.Time); err != nil || at.UTC().Format(time.RFC3339) != l.Time {
		return false
	}
	texts := []string{l.Tool, l.Surface, l.ProjectID, l.Zone, l.Name, l.Target, l.Kind, l.Parent, l.ResourceID, l.Reason, l.OperationID, l.JobID, l.StateDir, l.KeyFingerprint}
	if l.Key != nil {
		texts = append(texts, l.Key.ServiceAccountID, l.Key.KeyID)
	}
	for _, s := range texts {
		if len(s) > maxText {
			return false
		}
	}
	return true
}

// Since are the lines of j written at since or after.
func (j Journal) Since(since time.Time) []Line {
	var out []Line
	for _, l := range j.Lines {
		if at, _ := time.Parse(time.RFC3339, l.Time); !at.Before(since) {
			out = append(out, l)
		}
	}
	return out
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package history

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func line(outcome string) Line {
	return Line{Time: "2026-11-17T12:00:00Z", Tool: "pg_create", Name: "db", ResourceID: "c-1", Outcome: outcome, IntentID: "0123456789abcdef"}
}

func readLines(t *testing.T, path string) []Line {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []Line
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var l Line
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			t.Fatalf("not a line of JSON: %q", sc.Text())
		}
		out = append(out, l)
	}
	return out
}

// A line goes to the file of its day, appended, private to the user.
func TestAppend_OneLineToTheFileOfItsDay(t *testing.T) {
	dir := filepath.Join(t.TempDir(), DirName)
	if err := Append(dir, line(Unknown)); err != nil {
		t.Fatal(err)
	}
	if err := Append(dir, line(Found)); err != nil {
		t.Fatal(err)
	}
	path := FileOf(dir, time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC))
	got := readLines(t, path)
	if len(got) != 2 || got[0].Outcome != Unknown || got[1].Outcome != Found || got[1].IntentID != "0123456789abcdef" || got[0].Format != Format {
		t.Fatalf("lines %+v; want unknown, then found, of the same intent", got)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
			t.Errorf("file mode %v, want 0600", fi.Mode().Perm())
		}
		if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
			t.Errorf("directory mode %v, want 0700", fi.Mode().Perm())
		}
	}
}

// An outcome outside the list, or a line with no time, is not written: a
// reader takes the outcome from a closed list.
func TestAppend_OutcomeOfTheListOnly(t *testing.T) {
	dir := filepath.Join(t.TempDir(), DirName)
	if err := Append(dir, line("made")); err == nil {
		t.Error("an outcome outside the list was written")
	}
	l := line(Created)
	l.Time = ""
	if err := Append(dir, l); err == nil {
		t.Error("a line with no time was written")
	}
}

// The directory and the file are evo's own: a link in the place of
// either — committed to a repository, it comes with git clone — is
// refused, and nothing is written where it points.
func TestAppend_ALinkIsRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need a privilege on Windows")
	}
	root := t.TempDir()
	elsewhere := filepath.Join(root, "elsewhere")
	if err := os.Mkdir(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}
	linkedDir := filepath.Join(root, "a", DirName)
	_ = os.MkdirAll(filepath.Dir(linkedDir), 0o700)
	if err := os.Symlink(elsewhere, linkedDir); err != nil {
		t.Fatal(err)
	}
	if err := Append(linkedDir, line(Created)); err == nil {
		t.Error("a line was written through a link in the place of the directory")
	}
	dir := filepath.Join(root, "b", DirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(elsewhere, "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, FileOf(dir, time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC))); err != nil {
		t.Fatal(err)
	}
	if err := Append(dir, line(Created)); err == nil {
		t.Error("a line was written through a link in the place of the file")
	}
	if b, _ := os.ReadFile(target); len(b) != 0 {
		t.Errorf("the target of the link got %q", b)
	}
}

// What is live: a resource created and not removed — a change of it does
// not close it («Риск», the condition on the code of D43) — and a call
// whose last line is unknown; a line of another form is kept.
func TestLive_AChangeDoesNotCloseACreate(t *testing.T) {
	l := func(intent, outcome, resource string) Line {
		return Line{Format: Format, Time: "2026-11-17T12:00:00Z", Tool: "x", IntentID: intent, Outcome: outcome, ResourceID: resource}
	}
	ids := func(lines []Line) (out []string) {
		for _, x := range lines {
			out = append(out, x.IntentID+":"+x.Outcome+":"+x.ResourceID)
		}
		return out
	}
	lines := []Line{
		l("a", Created, "vm-1"),
		l("b", Changed, "vm-1"),                      // a reboot of it
		l("c", Changed, ""),                          // a resize, no id
		l("d", Created, "vm-2"),                      //
		l("e", Deleted, "vm-2"),                      // removed
		l("f", Unknown, ""),                          // cut, named by name only
		l("g", Unknown, ""),                          // cut ...
		l("g", Found, "disk-1"),                      // ... and found later
		l("h", Error, ""),                            // refused
		l("i", Created, "vm-3"),                      //
		l("j", AlreadyDeleted, "vm-3"),               // gone before its delete
		l("k", Created, "vm-4"),                      //
		l("l", NotFound, "vm-4"),                     // a read found it gone
		{Format: 2, IntentID: "m", Outcome: "moved"}, // a newer evo
	}
	got := ids(Live(lines))
	want := []string{"a:created:vm-1", "f:unknown:", "g:found:disk-1", "m:moved:"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("live %v, want %v", got, want)
	}
}

// Liveness is by the kind and the id in a project (У4): a secret app/db
// created in A and one deleted in B are two resources — the first stays
// live; a delete with no project — a call by id, whose project it did not
// know — closes the resource of that kind and id in any project; a disk
// and a VM of the same id are two resources too. A call whose last line is
// found with no id stays live: where its resource is, is not known (У1).
func TestLive_ByKindAndIDInAProject(t *testing.T) {
	l := func(intent, project, kind, outcome, resource string) Line {
		return Line{Format: Format, IntentID: intent, ProjectID: project, Kind: kind, Outcome: outcome, ResourceID: resource}
	}
	ids := func(lines []Line) (out []string) {
		for _, x := range lines {
			out = append(out, x.IntentID)
		}
		return out
	}
	lines := []Line{
		l("a", "A", "secret", Created, "app/db"),
		l("b", "B", "secret", Deleted, "app/db"), // another project: a remains
		l("c", "A", "disk", Created, "id-1"),
		l("d", "", "disk", Deleted, "id-1"),  // by id, no project: closes c
		l("e", "A", "VM", Created, "id-2"),   //
		l("f", "A", "disk", Deleted, "id-2"), // another kind: e remains
		l("g", "A", "disk", Found, ""),       // found, nowhere: live
	}
	got := strings.Join(ids(Live(lines)), " ")
	if got != "a e g" {
		t.Errorf("live %q, want \"a e g\"", got)
	}
}

// A line of a form this reader does not know is kept and acts on no other
// (Астра, #2168): its deleted, already_deleted or not_found closes no
// resource, and its line of an intent does not end that intent.
func TestLive_AnUnknownFormClosesNothing(t *testing.T) {
	for _, outcome := range []string{Deleted, AlreadyDeleted, NotFound} {
		created := Line{Format: Format, IntentID: "a", Kind: "disk", ResourceID: "d-1", Outcome: Created}
		foreign := Line{Format: Format + 1, IntentID: "b", Kind: "disk", ResourceID: "d-1", Outcome: outcome}
		if got := Live([]Line{created, foreign}); len(got) != 2 {
			t.Errorf("%s of another form: live %d, want 2 — it closed the resource it does not own", outcome, len(got))
		}
	}
	// The same intent: an unknown line does not end it.
	cut := Line{Format: Format, IntentID: "c", Outcome: Unknown}
	later := Line{Format: Format + 1, IntentID: "c", Outcome: Deleted}
	if got := Live([]Line{cut, later}); len(got) != 2 {
		t.Errorf("an unknown line of the same intent: live %d, want 2", len(got))
	}
}

// A write cut short leaves a line with no end (Астра, #2167): the next
// line goes after a line break of its own, so it is read whole, and the
// torn bytes stay as they are — a line a reader skips, not one that eats
// the next.
func TestAppend_AfterATornTailTheLineIsWhole(t *testing.T) {
	dir := filepath.Join(t.TempDir(), DirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := FileOf(dir, time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC))
	if err := os.WriteFile(path, []byte(`{"format":1`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Append(dir, line(Created)); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	var l Line
	if len(lines) != 2 || lines[0] != `{"format":1` || json.Unmarshal([]byte(lines[1]), &l) != nil || l.Outcome != Created {
		t.Errorf("after a torn tail: %q; want the torn bytes on their line, then the new line whole", data)
	}
}

// An outcome not known of a call on a resource is known once a later line
// says the resource is gone (311-3): the unknown line is no longer live.
func TestLive_AnUnknownIsClosedByALaterGone(t *testing.T) {
	cut := Line{Format: Format, IntentID: "a", Kind: "disk", ResourceID: "d-1", Outcome: Unknown, ProjectID: "p"}
	gone := Line{Format: Format, IntentID: "b", Kind: "disk", ResourceID: "d-1", Outcome: Deleted}
	if got := Live([]Line{cut, gone}); len(got) != 0 {
		t.Errorf("an unknown cut call on d-1, then d-1 deleted: live %+v, want none", got)
	}
	// Gone before the cut call: the call's outcome is still not known.
	if got := Live([]Line{gone, cut}); len(got) != 1 {
		t.Errorf("d-1 deleted, then a cut call on d-1: live %d, want the cut call", len(got))
	}
}

// not_found is not final: a later line that makes or finds the same
// resource — kind, parent, id — makes it live again («Риск», conclusion
// 315, У2). The order of the lines decides.
func TestLive_ALaterLineOpensWhatNotFoundClosed(t *testing.T) {
	mk := func(intent, outcome string) Line {
		return Line{Format: Format, Time: "2026-11-17T12:00:00Z", Tool: "pg_create", ProjectID: "p", Kind: "PostgreSQL cluster",
			ResourceID: "c-1", Outcome: outcome, IntentID: intent}
	}
	closed := []Line{mk("1000000000000001", Created), mk("1000000000000001", NotFound)}
	if live := Live(closed); len(live) != 0 {
		t.Errorf("made, then not found: live %+v; want none", live)
	}
	again := append(closed, mk("1000000000000002", Found))
	if live := Live(again); len(live) != 1 || live[0].IntentID != "1000000000000002" {
		t.Errorf("found again after not_found: live %+v; want the later line", live)
	}
}

func TestLive_DeduplicatesRepeatedTerminalLinesForSameIntent(t *testing.T) {
	lines := []Line{
		{Format: Format, Time: "2026-11-17T12:00:01Z", Tool: "snat_create", ProjectID: "p1", Kind: "nat_gateway", ResourceID: "gw-1", Outcome: Found, IntentID: "1000000000000001"},
		{Format: Format, Time: "2026-11-17T12:00:02Z", Tool: "snat_create", ProjectID: "p1", Kind: "nat_gateway", ResourceID: "gw-1", Outcome: Found, IntentID: "1000000000000001"},
		{Format: Format, Time: "2026-11-17T12:00:03Z", Tool: "snat_create", ProjectID: "p1", Kind: "nat_gateway", ResourceID: "gw-1", Outcome: Found, IntentID: "1000000000000001"},
	}
	for _, tc := range []struct {
		name string
		fn   func([]Line) []Line
	}{
		{"Live", Live},
		{"LiveByProject", LiveByProject},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.fn(lines)
			if len(got) != 1 {
				t.Fatalf("%s returned %d live entries, want 1: %+v", tc.name, len(got), got)
			}
			if got[0].Time != "2026-11-17T12:00:03Z" || got[0].IntentID != "1000000000000001" || got[0].ResourceID != "gw-1" {
				t.Fatalf("%s returned unexpected live line: %+v", tc.name, got[0])
			}
		})
	}
	// A subsequent delete must still close the deduplicated entry cleanly.
	withDelete := append(append([]Line(nil), lines...), Line{
		Format: Format, Time: "2026-11-17T12:00:04Z", Tool: "snat_delete", ProjectID: "p1", Kind: "nat_gateway", ResourceID: "gw-1", Outcome: Deleted, IntentID: "1000000000000002",
	})
	if got := Live(withDelete); len(got) != 0 {
		t.Fatalf("Live after delete returned %d entries, want 0: %+v", len(got), got)
	}
	// A distinct intent finding the same resource stays a distinct live line.
	withOtherIntent := append(append([]Line(nil), lines...), Line{
		Format: Format, Time: "2026-11-17T12:00:04Z", Tool: "snat_create", ProjectID: "p1", Kind: "nat_gateway", ResourceID: "gw-1", Outcome: Found, IntentID: "1000000000000003",
	})
	if got := Live(withOtherIntent); len(got) != 2 {
		t.Fatalf("Live with distinct intents returned %d entries, want 2: %+v", len(got), got)
	}
}

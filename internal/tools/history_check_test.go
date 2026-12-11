// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// checkAt fixes the clock of history with check at noon of 17.11.
func checkAt(t *testing.T) {
	t.Helper()
	old := clock.Now
	clock.Now = func() time.Time { return time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { clock.Now = old })
}

// history with check reads by id each live line it can (readByID, the rule
// of doctor) and says what it found; it writes nothing, the journal
// included («Риск», conclusion 315, У4). Only «not found», answered to
// the key that sent the call, puts a line in would_close — said as «this
// key does not see it now», not «gone» (У3); any other answer, and a line
// it does not read — no id from the cloud, no project, in a parent, too
// new, superseded by a later line, another key or none, a kind with no
// read by id — keeps check_result with why (У1, У2, У5). The cloud is only
// read.
func TestHistory_CheckSaysWhatAReadByIDDoesNotSee(t *testing.T) {
	checkAt(t)
	this := &state.Maker{KeyID: config.MaskKeyID("k")} // the key of the fake's engine
	other := &state.Maker{ServiceAccountID: "sa-other", KeyID: "ot…er"}
	old := "2026-11-17T10:00:00Z"
	for _, c := range []struct {
		name, tool, id, outcome, project, parent, at string
		key                                          *state.Maker
		status                                       int
		says                                         string
		reads                                        int
	}{
		{name: "not seen, the same key", tool: "pg_create", id: resGone, outcome: history.Created, key: this, says: checkNotSeen, reads: 1},
		{name: "found by a repeat, not seen", tool: "lb_create", id: resGone, outcome: history.Found, key: this, says: checkNotSeen, reads: 1},
		{name: "partial destroy may still own addresses and rules", tool: "destroy", id: resGone, outcome: history.Unknown, key: this, says: "cleanup_unconfirmed"},
		{name: "missing VM from provision", tool: "provision", id: resGone, outcome: history.Unknown, key: this, says: checkNotSeen, reads: 1},
		{name: "same account different key", tool: "pg_create", id: resGone, outcome: history.Created, key: &state.Maker{KeyID: "different"}, says: checkOtherKey},
		{name: "still there", tool: "pg_create", id: resMine, outcome: history.Created, key: this, says: checkThere, reads: 1},
		{name: "the read is refused", tool: "lb_create", id: resGone, outcome: history.Created, key: this, status: http.StatusForbidden, says: checkReadFailed, reads: 1},
		{name: "the read is throttled", tool: "vpc_create", id: resGone, outcome: history.Created, key: this, status: http.StatusTooManyRequests, says: checkReadFailed, reads: httpretry.MaxRetries + 1},
		{name: "the API fails", tool: "k8s_create", id: resGone, outcome: history.Created, key: this, status: http.StatusBadGateway, says: checkReadFailed, reads: httpretry.MaxRetries + 1},
		{name: "another key", tool: "cert_import", id: resGone, outcome: history.Created, key: other, says: checkOtherKey},
		{name: "card of another project", tool: "pg_create", id: resForeign, outcome: history.Created, key: this, says: checkReadFailed, reads: 1},
		{name: "a line with no key", tool: "pg_create", id: resGone, outcome: history.Created, says: checkNoKey},
		{name: "disk gone by id", tool: "disk_create", id: resGone, outcome: history.Created, key: this, says: checkNotSeen, reads: 1},
		{name: "a kind with no read by id", tool: "snat_create", id: resGone, outcome: history.Created, key: this, says: checkNoRead},
		{name: "an outcome not known: the id may be a name", tool: "pg_create", id: resGone, outcome: history.Unknown, key: this, says: checkNotByID},
		{name: "a line with no project", tool: "pg_create", id: resGone, outcome: history.Created, project: "-", key: this, says: checkNoProject},
		{name: "a resource in a parent", tool: "k8s_add_nodepool", id: resGone, outcome: history.Created, parent: "cluster_id=" + resForeign, key: this, says: checkInParent},
		{name: "made just now", tool: "pg_create", id: resGone, outcome: history.Created, at: "2026-11-17T11:55:00Z", key: this, says: checkTooNew},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &ownerFake{goneStatus: c.status}
			r := ownerRegistry(t, f, false, ownProject)
			eng, _ := r.newEngine(nil)
			hdir := history.DirOf(intent.Dir(eng.StateDir))
			project, at := ownProject, old
			if c.project == "-" {
				project = ""
			}
			if c.at != "" {
				at = c.at
			}
			line := history.Line{Time: at, Tool: c.tool, ProjectID: project, Kind: resourceKind(c.tool), Parent: c.parent,
				ResourceID: c.id, Outcome: c.outcome, IntentID: "a000000000000001", Key: c.key}
			if c.tool == "disk_create" {
				line.KeyFingerprint = makerFingerprint(eng)
			}
			if err := history.Append(hdir, line); err != nil {
				t.Fatal(err)
			}
			before, _ := history.ReadAll(hdir, nil)
			text, isErr := r.handlers["history"](context.Background(), map[string]any{"check": true, "since": "2026-11-01"})
			if isErr {
				t.Fatal(text)
			}
			var a struct {
				Live       []historyLine `json:"live"`
				WouldClose []historyLine `json:"would_close"`
				Checked    struct {
					Read       int `json:"read"`
					WouldClose int `json:"would_close"`
				} `json:"checked"`
			}
			if err := json.Unmarshal([]byte(text), &a); err != nil {
				t.Fatal(err)
			}
			if len(a.Live) != 1 || a.Live[0].CheckResult != c.says || a.Checked.Read != c.reads {
				t.Errorf("live %+v, %d reads; want the line live with check_result %q, %d reads\n%s", a.Live, a.Checked.Read, c.says, c.reads, text)
			}
			if wants := c.says == checkNotSeen; (len(a.WouldClose) == 1) != wants || (a.Checked.WouldClose == 1) != wants {
				t.Errorf("would_close %+v; want it %v\n%s", a.WouldClose, wants, text)
			}
			if after, _ := history.ReadAll(hdir, nil); len(after.Lines) != len(before.Lines) {
				t.Errorf("history with check wrote to the journal: %d lines, were %d", len(after.Lines), len(before.Lines))
			}
			for _, q := range f.log() {
				if !strings.HasPrefix(q, "GET ") {
					t.Errorf("history with check sent %s", q)
				}
			}
		})
	}
}

// A resource of two live lines — made, then found by a repeat — is read
// once, by its later line; the earlier says later_line (У2). The reads stop
// at historyCheckMax; only lines that passed every local condition count,
// and the rest are over_budget.
func TestHistory_CheckReadsTheLaterLineAndKeepsItsBudget(t *testing.T) {
	checkAt(t)
	f := &ownerFake{}
	r := ownerRegistry(t, f, false, ownProject)
	eng, _ := r.newEngine(nil)
	hdir := history.DirOf(intent.Dir(eng.StateDir))
	key := &state.Maker{KeyID: config.MaskKeyID("k")}
	add := func(intentID, tool, outcome, id string) {
		t.Helper()
		l := history.Line{Time: "2026-11-17T09:00:00Z", Tool: tool, ProjectID: ownProject, Kind: resourceKind(tool),
			ResourceID: id, Outcome: outcome, IntentID: intentID, Key: key}
		if err := history.Append(hdir, l); err != nil {
			t.Fatal(err)
		}
	}
	add("c000000000000001", "pg_create", history.Created, resMine)
	add("c000000000000002", "pg_create", history.Found, resMine)
	// Lines it does not read spend no budget: a kind with no read by id.
	for i := 0; i < 3; i++ {
		add(fmt.Sprintf("d00000000000000%d", i), "snat_create", history.Created, fmt.Sprintf("00000000-0000-4000-8000-0000000d000%d", i))
	}
	for i := 0; i < historyCheckMax+2; i++ {
		add(fmt.Sprintf("e0000000000000%02x", i), "pg_create", history.Created, fmt.Sprintf("00000000-0000-4000-8000-0000000e00%02x", i))
	}
	text, _ := r.handlers["history"](context.Background(), map[string]any{"check": true, "since": "2026-11-01"})
	var a struct {
		Live    []historyLine `json:"live"`
		Checked struct {
			Read       int            `json:"read"`
			NotChecked map[string]int `json:"not_checked"`
		} `json:"checked"`
	}
	if err := json.Unmarshal([]byte(text), &a); err != nil {
		t.Fatal(err)
	}
	if a.Live[0].CheckResult != checkLater || a.Live[1].CheckResult != checkThere {
		t.Errorf("the two lines of one resource: %q, %q; want later_line, then there", a.Live[0].CheckResult, a.Live[1].CheckResult)
	}
	if a.Checked.Read != historyCheckMax || a.Checked.NotChecked[checkOverBudget] != 3 || a.Checked.NotChecked[checkNoRead] != 3 {
		t.Errorf("checked %+v; want %d reads, 3 over the budget, 3 with no read by id", a.Checked, historyCheckMax)
	}
}

type historyCheckAnswer struct {
	Live       []historyLine
	WouldClose []historyLine `json:"would_close"`
	Checked    historyChecked
}

func checkHistoryLines(t *testing.T, r *Registry, project string, lines ...history.Line) historyCheckAnswer {
	t.Helper()
	args := map[string]any{"check": true}
	if project != "" {
		args["project_id"] = project
	}
	eng, err := r.engineOfCall(args)
	if err != nil {
		t.Fatal(err)
	}
	dir := history.DirOf(intent.Dir(eng.StateDir))
	start := clock.Now().Add(-2 * time.Hour)
	for i, line := range lines {
		line.Time = start.Add(time.Duration(i) * time.Second).Format(time.RFC3339)
		line.IntentID = fmt.Sprintf("%016x", i+1)
		line.Kind = resourceKind(line.Tool)
		line.Key = eng.Maker()
		if line.Kind == "disk" {
			line.KeyFingerprint = makerFingerprint(eng)
		}
		if err := history.Append(dir, line); err != nil {
			t.Fatal(err)
		}
	}
	text, failed := r.handlers["history"](context.Background(), args)
	if failed {
		t.Fatal(text)
	}
	var got historyCheckAnswer
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestHistory_PostgreSQLReadsAndRepeatedLines(t *testing.T) {
	const getCard = "GET postgresql.api.cloud.ru/v1/clusters/"
	for _, tc := range []struct {
		name, project, filter string
		bound                 bool
		reads                 []string
		gone                  int
	}{
		{"local", ownProject, "", false, []string{getCard + resMine, getCard + resForeign, getCard + resGone, getCard + resMine}, 1},
		{"bound", ownProject, "", true, []string{getCard + resForeign, getCard + resGone}, 0},
		{"only selected project allowed", ownOther, ownOther, true, []string{getCard + resForeign, getCard + resGone}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkAt(t)
			f := &ownerFake{clusterStatus: "DELETED", goneStatus: http.StatusForbidden}
			r := ownerRegistry(t, f, tc.bound, tc.project)
			got := checkHistoryLines(t, r, tc.filter,
				history.Line{Tool: "pg_delete", Target: "cluster_id=" + resMine, Outcome: history.Unknown},
				history.Line{Tool: "pg_delete", ResourceID: resMine, Outcome: history.Unknown},
				history.Line{Tool: "pg_create", ProjectID: tc.project, ResourceID: resForeign, Outcome: history.Created},
				history.Line{Tool: "pg_create", ProjectID: tc.project, ResourceID: resForeign, Outcome: history.Found},
				history.Line{Tool: "pg_create", ProjectID: tc.project, ResourceID: resGone, Outcome: history.Created},
				history.Line{Tool: "pg_create", ProjectID: tc.project, ResourceID: resGone, Outcome: history.Found},
				// The same ID as the legacy deletes, recorded in a different project.
				history.Line{Tool: "pg_create", ProjectID: ownForeign, ResourceID: resMine, Outcome: history.Created},
			)
			requests := f.log()
			if !slices.Equal(requests, tc.reads) || got.Checked.Read != len(requests) {
				t.Errorf("requests = %v, checked.read = %d, want %v", requests, got.Checked.Read, tc.reads)
			}
			wantReasons := map[string]int{"later_line": 2, "read_failed": 2}
			if !tc.bound {
				wantReasons["read_failed"]++
			}
			if !maps.Equal(got.Checked.NotChecked, wantReasons) || got.Checked.Gone != tc.gone ||
				got.Checked.WouldClose != 0 || len(got.WouldClose) != 0 {
				t.Errorf("checked = %+v, would_close = %+v, want reasons %v and gone %d", got.Checked, got.WouldClose, wantReasons, tc.gone)
			}
			live := make(map[string]string)
			for _, line := range got.Live {
				live[line.IntentID] = line.CheckResult
			}
			wantLive := map[string]string{
				"0000000000000003": "later_line", "0000000000000004": "read_failed",
				"0000000000000005": "later_line", "0000000000000006": "read_failed",
			}
			if !tc.bound {
				wantLive["0000000000000007"] = "read_failed"
			}
			if len(got.Live) != len(wantLive) || !maps.Equal(live, wantLive) {
				t.Errorf("live = %+v, want %v", got.Live, wantLive)
			}
		})
	}
}

func pgHistoryCreates(n int) []history.Line {
	lines := make([]history.Line, n)
	for i := range lines {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)
		lines[i] = history.Line{Tool: "pg_create", ProjectID: ownProject, ResourceID: id, Outcome: history.Created}
	}
	return lines
}

func TestHistory_PostgreSQLTokenRefusalBeforeRead(t *testing.T) {
	checkAt(t)
	f := &ownerFake{}
	r := ownerRegistry(t, f, false, ownProject)
	factory := r.newEngine
	r.newEngine = func(over map[string]any) (*engine.Engine, error) {
		eng, err := factory(over)
		if err == nil {
			eng.Auth = refusingToken{}
		}
		return eng, err
	}
	lines := pgHistoryCreates(historyCheckMax + 1)
	got := checkHistoryLines(t, r, "", lines...)
	if requests := f.log(); len(requests) != 0 || got.Checked.Read != len(requests) {
		t.Errorf("requests = %v, checked.read = %d, want zero", requests, got.Checked.Read)
	}
	wantReasons := map[string]int{checkReadFailed: historyCheckMax, checkOverBudget: 1}
	if !maps.Equal(got.Checked.NotChecked, wantReasons) || got.Checked.Gone != 0 ||
		got.Checked.WouldClose != 0 || len(got.WouldClose) != 0 || len(got.Live) != len(lines) {
		t.Fatalf("checked = %+v, would_close = %+v, live lines = %d, want %v", got.Checked, got.WouldClose, len(got.Live), wantReasons)
	}
	for i, line := range got.Live {
		want := checkReadFailed
		if i == historyCheckMax {
			want = checkOverBudget
		}
		if line.ResourceID != lines[i].ResourceID || line.CheckResult != want {
			t.Errorf("line %d = %+v, want %s with %s", i, line, lines[i].ResourceID, want)
		}
	}
}

func assertTokenRefusalBeforeRead(t *testing.T, tool, outcome string) {
	t.Helper()
	checkAt(t)
	f := &ownerFake{}
	r := ownerRegistry(t, f, false, ownProject)
	factory := r.newEngine
	r.newEngine = func(over map[string]any) (*engine.Engine, error) {
		eng, err := factory(over)
		if err == nil {
			eng.Auth = refusingToken{}
		}
		return eng, err
	}
	lines := make([]history.Line, historyCheckMax+1)
	for i := range lines {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)
		lines[i] = history.Line{Tool: tool, ProjectID: ownProject, ResourceID: id, Outcome: outcome}
	}
	got := checkHistoryLines(t, r, "", lines...)
	if requests := f.log(); len(requests) != 0 || got.Checked.Read != 0 {
		t.Errorf("requests = %v, checked.read = %d, want zero", requests, got.Checked.Read)
	}
	wantReasons := map[string]int{checkReadFailed: historyCheckMax, checkOverBudget: 1}
	if !maps.Equal(got.Checked.NotChecked, wantReasons) || got.Checked.Gone != 0 ||
		got.Checked.WouldClose != 0 || len(got.WouldClose) != 0 || len(got.Live) != len(lines) {
		t.Fatalf("checked = %+v, would_close = %+v, live lines = %d, want %v", got.Checked, got.WouldClose, len(got.Live), wantReasons)
	}
	for i, line := range got.Live {
		want := checkReadFailed
		if i == historyCheckMax {
			want = checkOverBudget
		}
		if line.ResourceID != lines[i].ResourceID || line.CheckResult != want {
			t.Errorf("line %d = %+v, want %s with %s", i, line, lines[i].ResourceID, want)
		}
	}
}

func TestHistory_VPCTokenRefusalBeforeRead(t *testing.T) {
	assertTokenRefusalBeforeRead(t, "vpc_create", history.Created)
}

func TestHistory_TokenRefusalBeforeReadAcrossBranches(t *testing.T) {
	for _, tc := range []struct {
		tool    string
		outcome string
	}{
		{"redis_create", history.Created},
		{"disk_create", history.Created},
		{"kafka_create", history.Created},
		{"dns_zone_create", history.Created},
		{"dns_record_create", history.Created},
		{"lb_create", history.Created},
		{"k8s_create", history.Created},
		{"provision", history.Unknown},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			assertTokenRefusalBeforeRead(t, tc.tool, tc.outcome)
		})
	}
}

func TestHistory_PostgreSQLRetriesSpendReadBudget(t *testing.T) {
	checkAt(t)
	r := ownerRegistry(t, &ownerFake{}, false, ownProject)
	lines := pgHistoryCreates(historyCheckMax)
	var wantReads []string
	for i, line := range lines[:len(lines)-1] {
		wantReads = append(wantReads, line.ResourceID)
		if i == len(lines)-3 {
			wantReads = append(wantReads, line.ResourceID)
		}
	}
	recovered := lines[len(lines)-3].ResourceID
	refused := lines[len(lines)-2].ResourceID
	var reads []string
	httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		id, ok := strings.CutPrefix(req.URL.Path, "/v1/clusters/")
		if !ok || req.Method != http.MethodGet || req.URL.Host != "postgresql.api.cloud.ru" {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		}
		first := !slices.Contains(reads, id)
		reads = append(reads, id)
		if id == refused || (id == recovered && first) {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		fmt.Fprintf(w, `{"id":%q,"project_id":%q,"status":"RUNNING"}`, id, ownProject)
		return true
	}}
	got := checkHistoryLines(t, r, "", lines...)
	if !slices.Equal(reads, wantReads) || got.Checked.Read != len(reads) {
		t.Errorf("GETs = %v, checked.read = %d, want %v", reads, got.Checked.Read, wantReads)
	}
	wantReasons := map[string]int{checkReadFailed: 1, checkOverBudget: 1}
	if !maps.Equal(got.Checked.NotChecked, wantReasons) || len(got.Live) != len(lines) {
		t.Fatalf("checked = %+v, live lines = %d, want %v and %d lines", got.Checked, len(got.Live), wantReasons, len(lines))
	}
	for i, line := range got.Live {
		want := checkThere
		switch i {
		case len(lines) - 2:
			want = checkReadFailed
		case len(lines) - 1:
			want = checkOverBudget
		}
		if line.ResourceID != lines[i].ResourceID || line.CheckResult != want {
			t.Errorf("line %d = %+v, want %s with %s", i, line, lines[i].ResourceID, want)
		}
	}
}

// Without check history reads no cloud: the journal only.
func TestHistory_WithoutCheckReadsNoCloud(t *testing.T) {
	f := &ownerFake{}
	r := ownerRegistry(t, f, false, ownProject)
	eng, _ := r.newEngine(nil)
	line := history.Line{Time: "2026-11-17T10:00:00Z", Tool: "pg_create", ProjectID: ownProject, Kind: resourceKind("pg_create"),
		ResourceID: resGone, Outcome: history.Created, IntentID: "a000000000000001", Key: &state.Maker{KeyID: config.MaskKeyID("k")}}
	if err := history.Append(history.DirOf(intent.Dir(eng.StateDir)), line); err != nil {
		t.Fatal(err)
	}
	if text, isErr := r.handlers["history"](context.Background(), map[string]any{"since": "2026-11-01"}); isErr || strings.Contains(text, "check_result") {
		t.Errorf("history without check: %s", text)
	}
	if q := f.log(); len(q) != 0 {
		t.Errorf("history without check read the cloud: %v", q)
	}
}

// On a server bound to projects (--allow-project) check reads only the
// lines it shows: a line of another project, or with no project, is not
// read and not closed.
func TestHistory_CheckOnABoundServerReadsOnlyWhatItShows(t *testing.T) {
	checkAt(t)
	f := &ownerFake{}
	r := ownerRegistry(t, f, true, ownProject)
	eng, err := r.newEngine(map[string]any{"ProjectID": ownProject})
	if err != nil {
		t.Fatal(err)
	}
	hdir := history.DirOf(intent.Dir(eng.StateDir))
	key := &state.Maker{KeyID: config.MaskKeyID("k")}
	const unresolved = "00000000-0000-4000-8000-0000000000cc"
	factory := r.newEngine
	r.newEngine = func(over map[string]any) (*engine.Engine, error) {
		if over["ProjectID"] == unresolved {
			return nil, errors.New("profile unavailable")
		}
		return factory(over)
	}
	for i, project := range []string{"00000000-0000-4000-8000-0000000000bb", unresolved, ""} {
		l := history.Line{Time: "2026-11-17T10:00:00Z", Tool: "pg_create", ProjectID: project, Kind: resourceKind("pg_create"),
			ResourceID: resGone, Outcome: history.Created, IntentID: "b00000000000000" + string(rune('1'+i)), Key: key}
		if err := history.Append(hdir, l); err != nil {
			t.Fatal(err)
		}
	}
	text, isErr := r.handlers["history"](context.Background(), map[string]any{"check": true, "since": "2026-11-01"})
	if isErr || !strings.Contains(text, `"checked"`) {
		t.Fatalf("history with check on a bound server: %s", text)
	}
	if q := f.log(); len(q) != 0 {
		t.Errorf("check on a bound server read lines it does not show: %v\n%s", q, text)
	}
}

func TestHistory_ErasedClusterIsAbsentFromCheckedInventory(t *testing.T) {
	for _, svc := range []string{"pg", "redis"} {
		t.Run(svc, func(t *testing.T) {
			checkAt(t)
			r := ownerRegistry(t, &ownerFake{clusterStatus: "ERASED"}, false, ownProject)
			eng, _ := r.newEngine(nil)
			dir := history.DirOf(intent.Dir(eng.StateDir))
			for i, tool := range []string{svc + "_create", svc + "_delete"} {
				line := history.Line{Time: "2026-11-17T10:00:00Z", Tool: tool, ProjectID: ownProject, Kind: resourceKind(tool), ResourceID: resMine, Outcome: history.Created, IntentID: fmt.Sprintf("a%015d", i), Key: eng.Maker()}
				if i == 1 {
					line.ProjectID = ""
					line.Outcome = history.Unknown
					line.Target = "cluster_id=" + resMine
					if svc == "pg" { // old pg_delete stored the ID only in target
						line.ResourceID = ""
					}
				}
				if err := history.Append(dir, line); err != nil {
					t.Fatal(err)
				}
			}
			for _, check := range []bool{true, false} {
				ans, failed := r.handleHistory(context.Background(), map[string]any{"check": check})
				var out struct {
					Live       []historyLine
					WouldClose []historyLine `json:"would_close"`
				}
				if failed || json.Unmarshal([]byte(ans), &out) != nil || (check && (len(out.Live) != 0 || len(out.WouldClose) != 0)) || (!check && len(out.Live) != 2) {
					t.Fatalf("check=%v: %s", check, ans)
				}
			}
		})
	}
}

func TestHistoryCardRequiresMatchingIdentity(t *testing.T) {
	line := history.Line{ResourceID: resMine, ProjectID: ownProject}
	for _, k := range []*ownerKind{kindPG, historyVMCard} {
		for _, id := range []string{"", resOther} {
			if historyCardMatches(k, line, map[string]any{"id": id, "project_id": ownProject}, ownProject) {
				t.Fatalf("accepted id %q for %s", id, line.ResourceID)
			}
		}
	}
	for _, project := range []string{"", ownOther} {
		if historyCardMatches(kindPG, line, map[string]any{"id": resMine, "project_id": project}, ownProject) {
			t.Fatalf("accepted project %q for %s", project, line.ProjectID)
		}
	}
	line.ProjectID = ""
	for _, k := range []*ownerKind{kindPG, kindRedis} {
		card := map[string]any{"id": resMine, "project_id": ownProject}
		for _, active := range []string{"", ownOther} {
			if historyCardMatches(k, line, card, active) {
				t.Errorf("projectless line matched card of %q when active project was %q", ownProject, active)
			}
		}
	}
}

func TestHistoryRedisProjectMembership(t *testing.T) {
	for _, tc := range []struct {
		name     string
		lastPage string
		status   int
		pages    int
		gone     bool
	}{
		{"found", "{}", 200, 2, true},
		{"missing", "{}", 200, 2, false},
		{"late-null", "null", 200, 2, false},
		{"unidentified member", `{"clusters":[{"name":"unidentified"}]}`, 200, 2, false},
		{"forbidden", "{}", 403, 2, false},
		{"list-404", "{}", 404, 2, false},
		{"budget", "{}", 200, historyCheckMax - 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkAt(t)
			r := ownerRegistry(t, &ownerFake{}, false, ownProject)
			eng, err := r.newEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			l := history.Line{Format: history.Format, Time: "2026-11-17T10:00:00Z", Tool: "redis_create", Kind: resourceKind("redis_create"), ResourceID: resMine, ProjectID: ownProject, Key: eng.Maker(), Outcome: history.Created}
			pages := 0
			httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				if req.Method != "GET" {
					t.Fatalf("unexpected %s", req.Method)
				}
				switch req.URL.Path {
				case "/v1/clusters/" + resMine:
					fmt.Fprintf(w, `{"id":%q,"status":"ERASED"}`, resMine)
				case "/v1/clusters":
					if req.URL.Query().Get("project_id") != ownProject {
						t.Fatal(req.URL)
					}
					pages++
					if pages == 1 || tc.name == "budget" {
						id := resMine
						if tc.name == "missing" {
							id = resOther
						} else if pages > 1 {
							id = fmt.Sprintf("00000000-0000-4000-8000-%012d", pages)
						}
						fmt.Fprintf(w, `{"clusters":[{"id":%q}],"next_page_token":"%d"}`, id, pages)
					} else {
						w.WriteHeader(tc.status)
						fmt.Fprint(w, tc.lastPage)
					}
				default:
					t.Fatalf("unexpected path %s", req.URL)
				}
				return true
			}}
			out, results := r.checkLive(context.Background(), []history.Line{l}, []int{0}, eng)
			want := checkReadFailed
			if tc.gone {
				want = checkGone
			}
			if pages != tc.pages || out.Read != 1 || results[0] != want || out.WouldClose != 0 {
				t.Fatalf("pages=%d checked=%+v results=%v", pages, out, results)
			}
		})
	}
}

func TestHistoryRedisMembershipAcrossCards(t *testing.T) {
	const clusters = "/v1/clusters"
	type read struct {
		path, token string
		status      int
		body        string
	}
	card := func(id string) read {
		return read{clusters + "/" + id, "", http.StatusOK, fmt.Sprintf(`{"id":%q,"status":"ERASED"}`, id)}
	}
	first, second := card(resMine), card(resOther)
	members := fmt.Sprintf(`{"id":%q},{"id":%q}`, resMine, resOther)
	partial := read{clusters, "", http.StatusOK, `{"clusters":[` + members + `],"next_page_token":"more"}`}
	denied := read{clusters, "more", http.StatusForbidden, `{}`}
	complete := read{clusters, "", http.StatusOK, `{"clusters":[` + members + `]}`}
	invalid := read{clusters, "", http.StatusOK, `{"clusters":[` + members + `,{"name":"unidentified"}]}`}

	// The second scan keeps offering another page, even on the last allowed GET.
	budget := []read{first, partial, denied, second}
	token := ""
	for len(budget) < historyCheckMax {
		next := fmt.Sprint(len(budget))
		body := fmt.Sprintf(`{"clusters":[{"id":%q}],"next_page_token":%q}`, "cluster-"+next, next)
		budget = append(budget, read{clusters, token, http.StatusOK, body})
		token = next
	}
	for _, tc := range []struct {
		name  string
		reads []read
		live  []string
	}{
		{"retry confirms second card", []read{first, partial, denied, second, complete}, []string{resMine}},
		{"retry is denied", []read{first, partial, denied, second, partial, denied}, []string{resMine, resOther}},
		{"retry exhausts budget", budget, []string{resMine, resOther}},
		{"unidentified member in both lists", []read{first, invalid, second, invalid}, []string{resMine, resOther}},
		{"complete list is reused", []read{first, complete, second}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkAt(t)
			r := ownerRegistry(t, &ownerFake{}, false, ownProject)
			eng, err := r.newEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			for i, id := range []string{resMine, resOther} {
				line := history.Line{Time: fmt.Sprintf("2026-11-17T10:0%d:00Z", i), Tool: "redis_create", Kind: resourceKind("redis_create"),
					ResourceID: id, ProjectID: ownProject, Key: eng.Maker(), Outcome: history.Created, IntentID: fmt.Sprintf("%016x", i+1)}
				if err := journalLine(eng.StateDir, line); err != nil {
					t.Fatal(err)
				}
			}
			var reads []string
			httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				reads = append(reads, req.Method+" "+req.URL.RequestURI())
				if len(reads) > len(tc.reads) {
					t.Fatalf("extra read: %s", reads[len(reads)-1])
				}
				want := tc.reads[len(reads)-1]
				q := req.URL.Query()
				if req.Method != http.MethodGet || req.URL.Path != want.path || q.Get("page_token") != want.token ||
					(want.path == clusters && q.Get("project_id") != ownProject) {
					t.Fatalf("read %d: %s; want GET %s, page token %q", len(reads), req.URL, want.path, want.token)
				}
				w.WriteHeader(want.status)
				fmt.Fprint(w, want.body)
				return true
			}}
			raw, failed := r.handlers["history"](context.Background(), map[string]any{"check": true})
			if failed {
				t.Fatal(raw)
			}
			var out struct {
				Checked    historyChecked
				Live       []historyLine
				WouldClose []historyLine `json:"would_close"`
			}
			if err := json.Unmarshal([]byte(raw), &out); err != nil {
				t.Fatal(err)
			}
			t.Logf("reads (%d): %v\nchecked=%+v live=%+v", len(reads), reads, out.Checked, out.Live)
			failures := map[string]int{}
			if len(tc.live) > 0 {
				failures[checkReadFailed] = len(tc.live)
			}
			if len(reads) != len(tc.reads) || out.Checked.Read != 2 || out.Checked.Gone != 2-len(tc.live) ||
				!maps.Equal(out.Checked.NotChecked, failures) || out.Checked.WouldClose != 0 || len(out.WouldClose) != 0 {
				t.Fatalf("got %d reads, checked=%+v, would_close=%v; want %d reads and failures %v", len(reads), out.Checked, out.WouldClose, len(tc.reads), failures)
			}
			if len(out.Live) != len(tc.live) {
				t.Fatalf("live=%+v, want %v", out.Live, tc.live)
			}
			for i, id := range tc.live {
				if line := out.Live[i]; line.ResourceID != id || line.CheckResult != checkReadFailed {
					t.Errorf("live[%d]=%+v, want %s with read_failed", i, line, id)
				}
			}
		})
	}
}

// The terminal card must belong to the same project even when an old
// deletion entry has no project of its own. An earlier entry for that
// resource inherits only a terminal result whose scope was verified.
func TestHistory_LegacyClusterDeletionScope(t *testing.T) {
	for _, tool := range []string{"pg_delete", "redis_delete"} {
		for _, tc := range []struct {
			name, recorded, card                   string
			bound                                  bool
			entries, wantLive, wantGone, wantReads int
			cardStatus                             int
			wantResult                             string
		}{
			{"legacy-own", "", ownProject, false, 1, 0, 1, 1, http.StatusOK, ""},
			{"legacy-other", "", ownOther, false, 1, 1, 0, 1, http.StatusOK, "read_failed"},
			{"legacy-unknown", "", "", false, 1, 1, 0, 1, http.StatusOK, "read_failed"},
			{"legacy-other-supersedes", "", ownOther, false, 2, 2, 0, 1, http.StatusOK, "read_failed"},
			{"recorded-own", ownProject, ownProject, false, 1, 0, 1, 1, http.StatusOK, ""},
			{"recorded-other", ownProject, ownOther, false, 1, 1, 0, 1, http.StatusOK, "read_failed"},
			{"bounded-legacy", "", ownOther, true, 1, 0, 0, 0, http.StatusOK, ""},
			// A service 404 from the same key cannot establish the project
			// of a legacy receipt. A refusal cannot establish absence either.
			{"legacy-404", "", "", false, 1, 1, 0, 1, http.StatusNotFound, "read_failed"},
			{"recorded-404", ownProject, "", false, 1, 1, 0, 1, http.StatusNotFound, "not_seen"},
			{"recorded-forbidden", ownProject, "", false, 1, 1, 0, 1, http.StatusForbidden, "read_failed"},
		} {
			t.Run(tool+"/"+tc.name, func(t *testing.T) {
				checkAt(t)
				r := ownerRegistry(t, &ownerFake{}, tc.bound, ownProject)
				eng, err := r.newEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				hdir := history.DirOf(intent.Dir(eng.StateDir))
				for i := 0; i < tc.entries; i++ {
					line := history.Line{
						Time: fmt.Sprintf("2026-11-17T10:0%d:00Z", i), Tool: tool, Kind: resourceKind(tool),
						ResourceID: resMine, ProjectID: tc.recorded, Outcome: history.Unknown,
						Key: eng.Maker(), IntentID: fmt.Sprintf("%016x", i+1),
					}
					// Older PostgreSQL entries stored the ID in the target only.
					if tool == "pg_delete" && tc.recorded == "" && i == 0 {
						line.Target = "cluster_id=" + resMine
						line.ResourceID = ""
					}
					if err := history.Append(hdir, line); err != nil {
						t.Fatal(err)
					}
				}
				file := filepath.Join(hdir, "2026-11-17.jsonl")
				before, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				reads := 0
				httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					if req.Method != http.MethodGet {
						t.Fatalf("unexpected %s", req.Method)
					}
					switch req.URL.Path {
					case "/v1/clusters/" + resMine:
						reads++
						if tc.cardStatus != http.StatusOK {
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(tc.cardStatus)
							if tc.cardStatus == http.StatusNotFound {
								fmt.Fprint(w, `{"code":5,"message":"cluster not found"}`)
							} else {
								fmt.Fprint(w, `{"code":7,"message":"permission denied"}`)
							}
							return true
						}
						fmt.Fprintf(w, `{"id":%q,"project_id":%q,"status":"DELETED"}`, resMine, tc.card)
					case "/v1/clusters":
						// The fallback project list for a legacy Redis card
						// contains no matching resource.
						if tool != "redis_delete" || req.URL.Query().Get("project_id") != ownProject {
							t.Fatalf("unexpected scoped list %v", req.URL)
						}
						fmt.Fprint(w, `{"clusters":[]}`)
					default:
						t.Fatalf("unexpected read %s", req.URL)
					}
					return true
				}}
				text, failed := r.handlers["history"](context.Background(), map[string]any{"check": true, "since": "2026-11-01"})
				if failed {
					t.Fatal(text)
				}
				var got struct {
					Live       []historyLine
					WouldClose []historyLine `json:"would_close"`
					Checked    historyChecked
				}
				if err := json.Unmarshal([]byte(text), &got); err != nil {
					t.Fatal(err)
				}
				wantClose := 0
				if tc.wantResult == "not_seen" {
					wantClose = 1
				}
				if reads != tc.wantReads || got.Checked.Read != tc.wantReads || got.Checked.Gone != tc.wantGone ||
					got.Checked.WouldClose != wantClose || len(got.WouldClose) != wantClose || len(got.Live) != tc.wantLive {
					t.Fatalf("GETs=%d checked=%+v would_close=%+v live=%+v", reads, got.Checked, got.WouldClose, got.Live)
				}
				if len(got.Live) > 0 {
					line := got.Live[len(got.Live)-1]
					if line.CheckResult != tc.wantResult || line.IntentID != fmt.Sprintf("%016x", tc.entries) {
						t.Errorf("live: got intent %s with %q, want original with %q", line.IntentID, line.CheckResult, tc.wantResult)
					}
					if wantClose == 1 && got.WouldClose[0].IntentID != line.IntentID {
						t.Errorf("would_close names another intent: %+v", got.WouldClose)
					}
				}
				if tc.cardStatus != http.StatusOK && got.Checked.NotChecked["read_failed"] != 1-wantClose {
					t.Errorf("not_checked reasons: %v", got.Checked.NotChecked)
				}
				after, err := os.ReadFile(file)
				if err != nil || !bytes.Equal(before, after) {
					t.Fatalf("history check changed journal bytes: %v", err)
				}
				if len(got.Live) == 2 && got.Live[0].CheckResult != checkLater {
					t.Fatalf("earlier live result=%q; want %q", got.Live[0].CheckResult, checkLater)
				}
			})
		}
	}
}

// GD-02: an earlier live line for the same PostgreSQL or Redis cluster inherits
// a confirmed terminal status (DELETED or ERASED) from the later line
// (checkLater -> checkGone): checked.gone is exact, the cluster is omitted from
// root live, own object is read once, and a foreign-project line is never read.
func TestHistory_GD02_EarlierLineInheritsTerminalClusterState(t *testing.T) {
	for _, svc := range []struct {
		name, host, createTool, deleteTool string
		omitCardProject                    bool
	}{
		{"postgresql", "postgresql.api.cloud.ru", "pg_create", "pg_delete", false},
		{"redis/card-project", "redis.api.cloud.ru", "redis_create", "redis_delete", false},
		{"redis/list-project", "redis.api.cloud.ru", "redis_create", "redis_delete", true},
	} {
		for _, status := range []string{"DELETED", "ERASED"} {
			for _, pair := range []struct {
				name       string
				secondTool string
				secondOut  string
			}{
				{"create+found", svc.createTool, history.Found},
				{"create+delete-unknown", svc.deleteTool, history.Unknown},
			} {
				t.Run(svc.name+"/"+status+"/"+pair.name, func(t *testing.T) {
					checkAt(t)
					r := ownerRegistry(t, &ownerFake{}, true, ownProject)
					eng, err := r.newEngine(map[string]any{"ProjectID": ownProject})
					if err != nil {
						t.Fatal(err)
					}
					hdir := history.DirOf(intent.Dir(eng.StateDir))
					lines := []history.Line{
						{
							Time: "2026-11-17T10:00:00Z", Tool: svc.createTool, Kind: resourceKind(svc.createTool),
							ResourceID: resMine, ProjectID: ownProject, Outcome: history.Created,
							Key: eng.Maker(), IntentID: "0000000000000001",
						},
						{
							Time: "2026-11-17T10:01:00Z", Tool: pair.secondTool, Kind: resourceKind(pair.secondTool),
							ResourceID: resMine, ProjectID: ownProject, Outcome: pair.secondOut,
							Key: eng.Maker(), IntentID: "0000000000000002",
						},
						// Foreign project line must stay completely unread on --allow-project.
						{
							Time: "2026-11-17T10:02:00Z", Tool: svc.createTool, Kind: resourceKind(svc.createTool),
							ResourceID: resForeign, ProjectID: ownForeign, Outcome: history.Created,
							Key: eng.Maker(), IntentID: "0000000000000003",
						},
					}
					for _, l := range lines {
						if err := history.Append(hdir, l); err != nil {
							t.Fatal(err)
						}
					}
					file := filepath.Join(hdir, "2026-11-17.jsonl")
					before, err := os.ReadFile(file)
					if err != nil {
						t.Fatal(err)
					}
					ownCardReads, foreignReads := 0, 0
					httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
						if req.Method != http.MethodGet || req.URL.Host != svc.host {
							t.Fatalf("unexpected request %s %s", req.Method, req.URL)
						}
						switch req.URL.Path {
						case "/v1/clusters/" + resMine:
							ownCardReads++
							if svc.omitCardProject {
								fmt.Fprintf(w, `{"id":%q,"status":%q}`, resMine, status)
							} else {
								fmt.Fprintf(w, `{"id":%q,"project_id":%q,"status":%q}`, resMine, ownProject, status)
							}
						case "/v1/clusters/" + resForeign:
							foreignReads++
							w.WriteHeader(http.StatusForbidden)
						case "/v1/clusters":
							if req.URL.Query().Get("project_id") == ownForeign {
								foreignReads++
								w.WriteHeader(http.StatusForbidden)
								return true
							}
							if !svc.omitCardProject || req.URL.Query().Get("project_id") != ownProject {
								t.Fatalf("unexpected scoped list %s", req.URL)
							}
							fmt.Fprintf(w, `{"clusters":[{"id":%q}]}`, resMine)
						default:
							t.Fatalf("unexpected read %s", req.URL)
						}
						return true
					}}
					raw, failed := r.handlers["history"](context.Background(), map[string]any{"check": true, "since": "2026-11-01"})
					if failed {
						t.Fatal(raw)
					}
					var got historyCheckAnswer
					if err := json.Unmarshal([]byte(raw), &got); err != nil {
						t.Fatal(err)
					}
					if ownCardReads != 1 || foreignReads != 0 {
						t.Fatalf("ownCardReads=%d foreignReads=%d; want 1 and 0", ownCardReads, foreignReads)
					}
					if got.Checked.Read != 1 || got.Checked.Gone != 1 || got.Checked.WouldClose != 0 ||
						len(got.Checked.NotChecked) != 0 || len(got.WouldClose) != 0 || len(got.Live) != 0 {
						t.Fatalf("checked=%+v would_close=%+v live=%+v; want read=1 gone=1 empty not_checked/live", got.Checked, got.WouldClose, got.Live)
					}
					after, err := os.ReadFile(file)
					if err != nil || !bytes.Equal(before, after) {
						t.Fatalf("history check modified journal bytes: %v", err)
					}
				})
			}
		}
	}
}

func TestHistory_CheckBoundMultiProjectWithoutDefaultReadsKafkaAndDNS(t *testing.T) {
	checkAt(t)
	// Two allowed projects; default project (ownProject) is NOT allowed.
	projA, projB := ownOther, ownForeign
	r := ownerRegistry(t, &ownerFake{}, true, projA, projB)
	if _, err := r.newEngine(nil); !errors.Is(err, ErrProjectNotAllowed) {
		t.Fatalf("default engine unexpectedly allowed: %v", err)
	}
	engA, err := r.newEngine(map[string]any{"ProjectID": projA})
	if err != nil {
		t.Fatal(err)
	}
	hdir := history.DirOf(intent.Dir(engA.StateDir))
	key := engA.Maker()
	const (
		kafkaA  = "00000000-0000-4000-8000-0000000000a1"
		kafkaB  = "00000000-0000-4000-8000-0000000000b1"
		zoneA   = "00000000-0000-4000-8000-0000000000a2"
		recordB = "00000000-0000-4000-8000-0000000000b2"
	)
	for i, l := range []history.Line{
		{Time: "2026-11-17T10:00:00Z", Tool: "kafka_create", ProjectID: projA, Kind: resourceKind("kafka_create"), ResourceID: kafkaA, Outcome: history.Created, Key: key},
		{Time: "2026-11-17T10:01:00Z", Tool: "kafka_create", ProjectID: projB, Kind: resourceKind("kafka_create"), ResourceID: kafkaB, Outcome: history.Created, Key: key},
		{Time: "2026-11-17T10:02:00Z", Tool: "dns_zone_create", ProjectID: projA, Kind: resourceKind("dns_zone_create"), ResourceID: zoneA, Outcome: history.Created, Key: key},
		{Time: "2026-11-17T10:03:00Z", Tool: "dns_record_create", ProjectID: projB, Kind: resourceKind("dns_record_create"), ResourceID: recordB, Outcome: history.Created, Key: key},
	} {
		l.IntentID = fmt.Sprintf("f00000000000000%d", i+1)
		if err := history.Append(hdir, l); err != nil {
			t.Fatal(err)
		}
	}
	var gotReads []string
	httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method != http.MethodGet {
			t.Fatalf("unexpected method %s %s", req.Method, req.URL)
		}
		gotReads = append(gotReads, req.URL.Host+req.URL.Path)
		switch {
		case req.URL.Host == "kafka.api.cloud.ru" && req.URL.Path == "/v1/clusters/"+kafkaA:
			fmt.Fprintf(w, `{"id":%q,"status":"RUNNING"}`, kafkaA)
		case req.URL.Host == "kafka.api.cloud.ru" && req.URL.Path == "/v1/clusters/"+kafkaB:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"not found"}`)
		case req.URL.Host == "dns.api.cloud.ru" && req.URL.Path == "/v1/publicZones/"+zoneA:
			fmt.Fprintf(w, `{"id":%q,"name":"example","state":"ok"}`, zoneA)
		case req.URL.Host == "dns.api.cloud.ru" && req.URL.Path == "/v1/publicRecordsSole/"+recordB:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"not found"}`)
		case req.URL.Host == "dns.api.cloud.ru" && req.URL.Path == "/v1/privateRecordsSole/"+recordB:
			fmt.Fprintf(w, `{"id":%q,"name":"api","type":"A","values":["10.0.0.5"]}`, recordB)
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		}
		return true
	}}
	raw, failed := r.handlers["history"](context.Background(), map[string]any{"check": true, "since": "2026-11-01"})
	if failed {
		t.Fatal(raw)
	}
	var ans historyCheckAnswer
	if err := json.Unmarshal([]byte(raw), &ans); err != nil {
		t.Fatal(err)
	}
	if len(gotReads) != 5 {
		t.Fatalf("expected 5 GETs across Kafka and DNS, got %d: %v", len(gotReads), gotReads)
	}
	if ans.Checked.NotChecked[checkReadFailed] != 0 || ans.Checked.WouldClose != 1 {
		t.Fatalf("unexpected checked summary: %+v\n%s", ans.Checked, raw)
	}
	byID := map[string]string{}
	for _, l := range ans.Live {
		byID[l.ResourceID] = l.CheckResult
	}
	want := map[string]string{
		kafkaA:  checkThere,
		kafkaB:  checkNotSeen,
		zoneA:   checkThere,
		recordB: checkThere,
	}
	if !maps.Equal(byID, want) {
		t.Fatalf("results = %v, want %v", byID, want)
	}
}

func TestHistory_CheckDNSReadBudget(t *testing.T) {
	t.Run("50 missing zones spend at most historyCheckMax GETs", func(t *testing.T) {
		checkAt(t)
		r := ownerRegistry(t, &ownerFake{}, false, ownProject)
		lines := make([]history.Line, historyCheckMax)
		for i := range lines {
			id := fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)
			lines[i] = history.Line{Tool: "dns_zone_create", ProjectID: ownProject, ResourceID: id, Outcome: history.Created}
		}
		gets := 0
		httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			if req.Method != http.MethodGet || req.URL.Host != "dns.api.cloud.ru" {
				t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			}
			gets++
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"not found"}`)
			return true
		}}
		got := checkHistoryLines(t, r, "", lines...)
		if gets != historyCheckMax {
			t.Fatalf("DNS GETs = %d, want %d (must not exceed historyCheckMax)", gets, historyCheckMax)
		}
		if got.Checked.Read != historyCheckMax || got.Checked.WouldClose != historyCheckMax/2 ||
			got.Checked.NotChecked[checkOverBudget] != historyCheckMax/2 {
			t.Fatalf("checked = %+v, want read=%d would_close=%d over_budget=%d",
				got.Checked, historyCheckMax, historyCheckMax/2, historyCheckMax/2)
		}
	})

	t.Run("odd remaining budget stops before private probe without false not_seen", func(t *testing.T) {
		checkAt(t)
		r := ownerRegistry(t, &ownerFake{}, false, ownProject)
		lines := make([]history.Line, 0, historyCheckMax/2+1)
		lines = append(lines, history.Line{Tool: "pg_create", ProjectID: ownProject, ResourceID: resMine, Outcome: history.Created})
		for i := 0; i < historyCheckMax/2; i++ {
			id := fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)
			lines = append(lines, history.Line{Tool: "dns_zone_create", ProjectID: ownProject, ResourceID: id, Outcome: history.Created})
		}
		gets := 0
		httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			gets++
			if req.URL.Host == "postgresql.api.cloud.ru" {
				fmt.Fprintf(w, `{"id":%q,"project_id":%q,"status":"RUNNING"}`, resMine, ownProject)
				return true
			}
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"not found"}`)
			return true
		}}
		got := checkHistoryLines(t, r, "", lines...)
		if gets != historyCheckMax {
			t.Fatalf("total GETs = %d, want %d", gets, historyCheckMax)
		}
		if got.Checked.Read != historyCheckMax || got.Checked.WouldClose != historyCheckMax/2-1 ||
			got.Checked.NotChecked[checkReadFailed] != 1 {
			t.Fatalf("checked = %+v, want read=%d would_close=%d read_failed=1",
				got.Checked, historyCheckMax, historyCheckMax/2-1)
		}
		last := got.Live[len(got.Live)-1]
		if last.CheckResult != checkReadFailed {
			t.Fatalf("last DNS line check_result = %q, want %q (not false not_seen)", last.CheckResult, checkReadFailed)
		}
	})
}

func TestDNSCardNotFoundQuotesID(t *testing.T) {
	r := ownerRegistry(t, &ownerFake{}, false, ownProject)
	eng, err := r.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"not found"}`)
		return true
	}}
	hostile := "bad\nid\r\ninjected"
	oldLang := i18n.Lang()
	defer i18n.SetLang(oldLang)
	for _, lang := range []string{i18n.EN, i18n.RU} {
		i18n.SetLang(lang)
		for _, tc := range []struct {
			name string
			kind *ownerKind
		}{
			{"zone", kindDNSZone},
			{"record", kindDNSRecord},
		} {
			_, err := tc.kind.card(context.Background(), &ownerCall{r: r, eng: eng}, hostile)
			if err == nil {
				t.Fatalf("%s (%s): expected not-found error", tc.name, lang)
			}
			msg := err.Error()
			if strings.ContainsAny(msg, "\r\n") {
				t.Errorf("%s (%s): unescaped newline in error %q", tc.name, lang, msg)
			}
			if !strings.Contains(msg, quoteCloud(hostile)) {
				t.Errorf("%s (%s): missing quoteCloud(%q) in %q", tc.name, lang, hostile, msg)
			}
		}
	}
}

func TestHistory_CheckKafkaRetrySpendsSharedBudget(t *testing.T) {
	t.Run("Kafka 503 retry plus 49 DNS zones stays within historyCheckMax GETs", func(t *testing.T) {
		checkAt(t)
		r := ownerRegistry(t, &ownerFake{}, false, ownProject)
		const kafkaID = "00000000-0000-4000-8000-0000000000f1"
		lines := make([]history.Line, 0, historyCheckMax)
		lines = append(lines, history.Line{Tool: "kafka_create", ProjectID: ownProject, ResourceID: kafkaID, Outcome: history.Created})
		for i := 0; i < historyCheckMax-1; i++ {
			id := fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)
			lines = append(lines, history.Line{Tool: "dns_zone_create", ProjectID: ownProject, ResourceID: id, Outcome: history.Created})
		}
		gets := 0
		kafkaGets := 0
		httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			if req.Method != http.MethodGet {
				t.Fatalf("unexpected method %s %s", req.Method, req.URL)
			}
			gets++
			switch req.URL.Host {
			case "kafka.api.cloud.ru":
				kafkaGets++
				if kafkaGets == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusServiceUnavailable)
					return true
				}
				fmt.Fprintf(w, `{"id":%q,"status":"RUNNING"}`, kafkaID)
				return true
			case "dns.api.cloud.ru":
				id := strings.TrimPrefix(req.URL.Path, "/v1/publicZones/")
				fmt.Fprintf(w, `{"id":%q,"name":"example","state":"ok"}`, id)
				return true
			default:
				t.Fatalf("unexpected request %s %s", req.Method, req.URL)
				return true
			}
		}}
		got := checkHistoryLines(t, r, "", lines...)
		if gets != historyCheckMax {
			t.Fatalf("total GETs = %d (kafka=%d), want %d", gets, kafkaGets, historyCheckMax)
		}
		if got.Checked.Read != historyCheckMax || got.Checked.NotChecked[checkOverBudget] != 1 {
			t.Fatalf("checked = %+v, want read=%d over_budget=1", got.Checked, historyCheckMax)
		}
		if got.Live[0].CheckResult != checkThere {
			t.Fatalf("kafka line check_result = %q, want %q", got.Live[0].CheckResult, checkThere)
		}
		if last := got.Live[len(got.Live)-1]; last.CheckResult != checkOverBudget {
			t.Fatalf("last DNS line check_result = %q, want %q", last.CheckResult, checkOverBudget)
		}
	})

	t.Run("Kafka retry blocked when only 1 GET remains in budget", func(t *testing.T) {
		checkAt(t)
		r := ownerRegistry(t, &ownerFake{}, false, ownProject)
		const kafkaID = "00000000-0000-4000-8000-0000000000f2"
		lines := make([]history.Line, 0, historyCheckMax)
		for i := 0; i < historyCheckMax-1; i++ {
			id := fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)
			lines = append(lines, history.Line{Tool: "dns_zone_create", ProjectID: ownProject, ResourceID: id, Outcome: history.Created})
		}
		lines = append(lines, history.Line{Tool: "kafka_create", ProjectID: ownProject, ResourceID: kafkaID, Outcome: history.Created})
		gets := 0
		httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			gets++
			if req.URL.Host == "kafka.api.cloud.ru" {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusServiceUnavailable)
				return true
			}
			id := strings.TrimPrefix(req.URL.Path, "/v1/publicZones/")
			fmt.Fprintf(w, `{"id":%q,"name":"example","state":"ok"}`, id)
			return true
		}}
		got := checkHistoryLines(t, r, "", lines...)
		if gets != historyCheckMax {
			t.Fatalf("total GETs = %d, want %d (must not retry past budget)", gets, historyCheckMax)
		}
		if got.Checked.Read != historyCheckMax || got.Checked.NotChecked[checkReadFailed] != 1 {
			t.Fatalf("checked = %+v, want read=%d read_failed=1", got.Checked, historyCheckMax)
		}
		if last := got.Live[len(got.Live)-1]; last.CheckResult != checkReadFailed {
			t.Fatalf("kafka line check_result = %q, want %q", last.CheckResult, checkReadFailed)
		}
	})
}

func TestHistory_CheckUnknownDeletesNotByIDForKafkaAndDNS(t *testing.T) {
	for _, tool := range []string{"kafka_delete", "dns_zone_delete", "dns_record_delete"} {
		t.Run(tool, func(t *testing.T) {
			checkAt(t)
			r := ownerRegistry(t, &ownerFake{}, false, ownProject)
			gets := 0
			httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				gets++
				t.Fatalf("unexpected request %s %s", req.Method, req.URL)
				return true
			}}
			got := checkHistoryLines(t, r, "", history.Line{
				Tool:       tool,
				ProjectID:  ownProject,
				ResourceID: resGone,
				Outcome:    history.Unknown,
			})
			if gets != 0 || got.Checked.Read != 0 || got.Checked.NotChecked[checkNotByID] != 1 {
				t.Fatalf("%s: gets=%d checked=%+v, want 0 GETs and not_by_id=1", tool, gets, got.Checked)
			}
			if len(got.Live) != 1 || got.Live[0].CheckResult != checkNotByID {
				t.Fatalf("%s: live=%+v, want check_result=%q", tool, got.Live, checkNotByID)
			}
		})
	}
}

func TestHistory_CheckRedisRetrySpendsSharedBudget(t *testing.T) {
	t.Run("49 DNS zones plus Redis 503->200 stays within historyCheckMax GETs", func(t *testing.T) {
		checkAt(t)
		r := ownerRegistry(t, &ownerFake{}, false, ownProject)
		const redisID = "00000000-0000-4000-8000-0000000000e1"
		lines := make([]history.Line, 0, historyCheckMax)
		for i := 0; i < historyCheckMax-1; i++ {
			id := fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)
			lines = append(lines, history.Line{Tool: "dns_zone_create", ProjectID: ownProject, ResourceID: id, Outcome: history.Created})
		}
		lines = append(lines, history.Line{Tool: "redis_create", ProjectID: ownProject, ResourceID: redisID, Outcome: history.Created})
		gets := 0
		redisGets := 0
		httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			if req.Method != http.MethodGet {
				t.Fatalf("unexpected method %s %s", req.Method, req.URL)
			}
			gets++
			switch req.URL.Host {
			case "redis.api.cloud.ru":
				redisGets++
				if redisGets == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusServiceUnavailable)
					return true
				}
				fmt.Fprintf(w, `{"id":%q,"project_id":%q,"status":"RUNNING"}`, redisID, ownProject)
				return true
			case "dns.api.cloud.ru":
				id := strings.TrimPrefix(req.URL.Path, "/v1/publicZones/")
				fmt.Fprintf(w, `{"id":%q,"name":"example","state":"ok"}`, id)
				return true
			default:
				t.Fatalf("unexpected request %s %s", req.Method, req.URL)
				return true
			}
		}}
		got := checkHistoryLines(t, r, "", lines...)
		if gets != historyCheckMax {
			t.Fatalf("total GETs = %d (redis=%d), want %d (must not retry past budget)", gets, redisGets, historyCheckMax)
		}
		if got.Checked.Read != historyCheckMax || got.Checked.NotChecked[checkReadFailed] != 1 {
			t.Fatalf("checked = %+v, want read=%d read_failed=1", got.Checked, historyCheckMax)
		}
		if last := got.Live[len(got.Live)-1]; last.CheckResult != checkReadFailed {
			t.Fatalf("redis line check_result = %q, want %q", last.CheckResult, checkReadFailed)
		}
	})

	t.Run("Redis card 503->200 plus 49 DNS zones spends shared budget", func(t *testing.T) {
		checkAt(t)
		r := ownerRegistry(t, &ownerFake{}, false, ownProject)
		const redisID = "00000000-0000-4000-8000-0000000000e2"
		lines := make([]history.Line, 0, historyCheckMax)
		lines = append(lines, history.Line{Tool: "redis_create", ProjectID: ownProject, ResourceID: redisID, Outcome: history.Created})
		for i := 0; i < historyCheckMax-1; i++ {
			id := fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)
			lines = append(lines, history.Line{Tool: "dns_zone_create", ProjectID: ownProject, ResourceID: id, Outcome: history.Created})
		}
		gets := 0
		redisGets := 0
		httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			if req.Method != http.MethodGet {
				t.Fatalf("unexpected method %s %s", req.Method, req.URL)
			}
			gets++
			switch req.URL.Host {
			case "redis.api.cloud.ru":
				redisGets++
				if redisGets == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusServiceUnavailable)
					return true
				}
				fmt.Fprintf(w, `{"id":%q,"project_id":%q,"status":"RUNNING"}`, redisID, ownProject)
				return true
			case "dns.api.cloud.ru":
				id := strings.TrimPrefix(req.URL.Path, "/v1/publicZones/")
				fmt.Fprintf(w, `{"id":%q,"name":"example","state":"ok"}`, id)
				return true
			default:
				t.Fatalf("unexpected request %s %s", req.Method, req.URL)
				return true
			}
		}}
		got := checkHistoryLines(t, r, "", lines...)
		if gets != historyCheckMax {
			t.Fatalf("total GETs = %d (redis=%d), want %d", gets, redisGets, historyCheckMax)
		}
		if got.Checked.Read != historyCheckMax || got.Checked.NotChecked[checkOverBudget] != 1 {
			t.Fatalf("checked = %+v, want read=%d over_budget=1", got.Checked, historyCheckMax)
		}
		if got.Live[0].CheckResult != checkThere {
			t.Fatalf("redis line check_result = %q, want %q", got.Live[0].CheckResult, checkThere)
		}
		if last := got.Live[len(got.Live)-1]; last.CheckResult != checkOverBudget {
			t.Fatalf("last DNS line check_result = %q, want %q", last.CheckResult, checkOverBudget)
		}
	})

	t.Run("Redis membership list 503->200 retry spends shared budget without inflating card reads", func(t *testing.T) {
		checkAt(t)
		r := ownerRegistry(t, &ownerFake{}, false, ownProject)
		const redisID = "00000000-0000-4000-8000-0000000000e3"
		lines := make([]history.Line, 0, historyCheckMax-1)
		lines = append(lines, history.Line{Tool: "redis_create", ProjectID: ownProject, ResourceID: redisID, Outcome: history.Created})
		for i := 0; i < historyCheckMax-2; i++ {
			id := fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)
			lines = append(lines, history.Line{Tool: "dns_zone_create", ProjectID: ownProject, ResourceID: id, Outcome: history.Created})
		}
		gets := 0
		listGets := 0
		httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			if req.Method != http.MethodGet {
				t.Fatalf("unexpected method %s %s", req.Method, req.URL)
			}
			gets++
			switch {
			case req.URL.Host == "redis.api.cloud.ru" && req.URL.Path == "/v1/clusters/"+redisID:
				fmt.Fprintf(w, `{"id":%q,"status":"RUNNING"}`, redisID)
				return true
			case req.URL.Host == "redis.api.cloud.ru" && req.URL.Path == "/v1/clusters":
				listGets++
				if listGets == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusServiceUnavailable)
					return true
				}
				fmt.Fprintf(w, `{"clusters":[{"id":%q}]}`, redisID)
				return true
			case req.URL.Host == "dns.api.cloud.ru":
				id := strings.TrimPrefix(req.URL.Path, "/v1/publicZones/")
				fmt.Fprintf(w, `{"id":%q,"name":"example","state":"ok"}`, id)
				return true
			default:
				t.Fatalf("unexpected request %s %s", req.Method, req.URL)
				return true
			}
		}}
		got := checkHistoryLines(t, r, "", lines...)
		if gets != historyCheckMax || listGets != 2 {
			t.Fatalf("total GETs = %d (list=%d), want %d (list=2)", gets, listGets, historyCheckMax)
		}
		// 1 Redis card + 47 DNS zones = 48 reads by ID; the 2 Redis list GETs
		// consume shared budget without being counted as reads by ID.
		if got.Checked.Read != historyCheckMax-2 || got.Checked.NotChecked[checkOverBudget] != 1 {
			t.Fatalf("checked = %+v, want read=%d over_budget=1", got.Checked, historyCheckMax-2)
		}
		if got.Live[0].CheckResult != checkThere {
			t.Fatalf("redis line check_result = %q, want %q", got.Live[0].CheckResult, checkThere)
		}
		if last := got.Live[len(got.Live)-1]; last.CheckResult != checkOverBudget {
			t.Fatalf("last DNS line check_result = %q, want %q", last.CheckResult, checkOverBudget)
		}
	})

	t.Run("Redis membership list 503 retry blocked at budget limit", func(t *testing.T) {
		checkAt(t)
		r := ownerRegistry(t, &ownerFake{}, false, ownProject)
		const redisID = "00000000-0000-4000-8000-0000000000e4"
		lines := make([]history.Line, 0, historyCheckMax-1)
		for i := 0; i < historyCheckMax-2; i++ {
			id := fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)
			lines = append(lines, history.Line{Tool: "dns_zone_create", ProjectID: ownProject, ResourceID: id, Outcome: history.Created})
		}
		lines = append(lines, history.Line{Tool: "redis_create", ProjectID: ownProject, ResourceID: redisID, Outcome: history.Created})
		gets := 0
		listGets := 0
		httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			if req.Method != http.MethodGet {
				t.Fatalf("unexpected method %s %s", req.Method, req.URL)
			}
			gets++
			switch {
			case req.URL.Host == "redis.api.cloud.ru" && req.URL.Path == "/v1/clusters/"+redisID:
				fmt.Fprintf(w, `{"id":%q,"status":"RUNNING"}`, redisID)
				return true
			case req.URL.Host == "redis.api.cloud.ru" && req.URL.Path == "/v1/clusters":
				listGets++
				if listGets == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusServiceUnavailable)
					return true
				}
				fmt.Fprintf(w, `{"clusters":[{"id":%q}]}`, redisID)
				return true
			case req.URL.Host == "dns.api.cloud.ru":
				id := strings.TrimPrefix(req.URL.Path, "/v1/publicZones/")
				fmt.Fprintf(w, `{"id":%q,"name":"example","state":"ok"}`, id)
				return true
			default:
				t.Fatalf("unexpected request %s %s", req.Method, req.URL)
				return true
			}
		}}
		got := checkHistoryLines(t, r, "", lines...)
		if gets != historyCheckMax || listGets != 1 {
			t.Fatalf("total GETs = %d (list=%d), want %d (list=1)", gets, listGets, historyCheckMax)
		}
		if got.Checked.Read != historyCheckMax-1 || got.Checked.NotChecked[checkReadFailed] != 1 {
			t.Fatalf("checked = %+v, want read=%d read_failed=1", got.Checked, historyCheckMax-1)
		}
		if last := got.Live[len(got.Live)-1]; last.CheckResult != checkReadFailed {
			t.Fatalf("redis line check_result = %q, want %q", last.CheckResult, checkReadFailed)
		}
	})
}

func TestHistory_CheckVPCRetrySpendsSharedBudget(t *testing.T) {
	checkAt(t)
	r := ownerRegistry(t, &ownerFake{}, false, ownProject)
	const vpcID = "00000000-0000-4000-8000-0000000000d1"
	lines := make([]history.Line, 0, historyCheckMax)
	lines = append(lines, history.Line{Tool: "vpc_create", ProjectID: ownProject, ResourceID: vpcID, Outcome: history.Created})
	for i := 0; i < historyCheckMax-1; i++ {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)
		lines = append(lines, history.Line{Tool: "dns_zone_create", ProjectID: ownProject, ResourceID: id, Outcome: history.Created})
	}
	gets := 0
	vpcGets := 0
	httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method != http.MethodGet {
			t.Fatalf("unexpected method %s %s", req.Method, req.URL)
		}
		gets++
		switch req.URL.Host {
		case "vpc.api.cloud.ru":
			vpcGets++
			if vpcGets == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusServiceUnavailable)
				return true
			}
			fmt.Fprintf(w, `{"id":%q,"project_id":%q,"name":"main"}`, vpcID, ownProject)
			return true
		case "dns.api.cloud.ru":
			id := strings.TrimPrefix(req.URL.Path, "/v1/publicZones/")
			fmt.Fprintf(w, `{"id":%q,"name":"example","state":"ok"}`, id)
			return true
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			return true
		}
	}}
	got := checkHistoryLines(t, r, "", lines...)
	if gets != historyCheckMax || vpcGets != 2 {
		t.Fatalf("total GETs = %d (vpc=%d), want %d (vpc=2)", gets, vpcGets, historyCheckMax)
	}
	if got.Checked.Read != historyCheckMax || got.Checked.NotChecked[checkOverBudget] != 1 {
		t.Fatalf("checked = %+v, want read=%d over_budget=1", got.Checked, historyCheckMax)
	}
	if got.Live[0].CheckResult != checkThere {
		t.Fatalf("vpc line check_result = %q, want %q", got.Live[0].CheckResult, checkThere)
	}
	if last := got.Live[len(got.Live)-1]; last.CheckResult != checkOverBudget {
		t.Fatalf("last DNS line check_result = %q, want %q", last.CheckResult, checkOverBudget)
	}
}

func TestHistory_CheckNullCardIsReadFailed(t *testing.T) {
	for _, tool := range []string{"kafka_create", "dns_zone_create", "dns_record_create"} {
		for _, body := range []string{"null", "{}"} {
			t.Run(tool+"/"+body, func(t *testing.T) {
				checkAt(t)
				r := ownerRegistry(t, &ownerFake{}, false, ownProject)
				gets := 0
				httpretry.DefaultBase = &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					if req.Method != http.MethodGet {
						t.Fatalf("unexpected method %s %s", req.Method, req.URL)
					}
					gets++
					w.WriteHeader(http.StatusOK)
					fmt.Fprint(w, body)
					return true
				}}
				got := checkHistoryLines(t, r, "", history.Line{
					Tool:       tool,
					ProjectID:  ownProject,
					ResourceID: resMine,
					Outcome:    history.Created,
				})
				if gets != 1 || got.Checked.Read != 1 || got.Checked.NotChecked[checkReadFailed] != 1 || got.Checked.WouldClose != 0 {
					t.Fatalf("%s (%s): gets=%d checked=%+v, want 1 GET, read=1, read_failed=1", tool, body, gets, got.Checked)
				}
				if len(got.Live) != 1 || got.Live[0].CheckResult != checkReadFailed {
					t.Fatalf("%s (%s): live=%+v, want check_result=%q", tool, body, got.Live, checkReadFailed)
				}
			})
		}
	}
}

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
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// A recorded target is local input. Both diagnostics must verify membership
// with the engine of the admitted record before they read a disk by ID.
func TestDiskRecordChecks(t *testing.T) {
	const list = "/api/v1/disks"
	card := list + "/" + resOther
	full := fmt.Sprintf(`{"id":%q,"project":{"id":%q},"state":"deleting"}`, resOther, ownOther)
	for _, tc := range []struct {
		name, mode, target, key string
		listStatus, cardStatus  int
		body, result, detail    string
		calls                   []string
	}{
		{"unrestricted", "local", resOther, "same", 0, 200, full, checkThere, "is still there", []string{card}},
		{"unrestricted gone", "local", resOther, "same", 0, 404, "{}", checkNotSeen, "delete took effect", []string{card}},
		{"present", "restricted", resOther, "same", 200, 200, full, checkThere, "is still there", []string{list, card}},
		{"no default", "no default", resOther, "same", 200, 200, full, checkThere, "is still there", []string{list, card}},
		{"disappeared after membership", "no default", resOther, "same", 200, 404, "{}", checkNotSeen, "delete took effect", []string{list, card}},
		{"absent from admitted list", "restricted", resForeign, "same", 200, 200, full, checkReadFailed, "not checked", []string{list}},
		{"missing list", "restricted", resOther, "same", 404, 404, "{}", checkReadFailed, "not checked", []string{list}},
		{"wrong id", "restricted", resOther, "same", 200, 200, fmt.Sprintf(`{"id":%q,"state":"private-marker"}`, resForeign), checkReadFailed, "not checked", []string{list, card}},
		{"wrong project", "local", resOther, "same", 0, 200, fmt.Sprintf(`{"id":%q,"project":{"id":%q},"state":"private-marker"}`, resOther, ownForeign), checkReadFailed, "not checked", []string{card}},
		{"forbidden", "restricted", resOther, "same", 200, 403, "{}", checkReadFailed, "not checked", []string{list, card}},
		{"connection canceled", "restricted", resOther, "same", 200, 0, "", checkReadFailed, "not checked", []string{list, card}},
		{"gateway timeout", "restricted", resOther, "same", 200, 504, "{}", checkReadFailed, "not checked", []string{list, card}},
		{"invalid JSON", "local", resOther, "same", 0, 200, "{", checkReadFailed, "not checked", []string{card}},
		{"no key", "local", resOther, "", 0, 404, "{}", checkNoKey, "not checked", nil},
		{"changed key", "local", resOther, "different", 0, 404, "{}", checkOtherKey, "another key", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkAt(t)
			t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
			setDiagnosticProbe(t, reachableProbe())
			bound := tc.mode != "local"
			r := ownerRegistry(t, &ownerFake{}, false, ownProject, ownOther)
			if bound {
				r.SetProjectPolicy(projectscope.New([]string{ownProject, ownOther}))
			}
			root, _ := r.stateDir()
			factory := r.newEngine
			var calls []string
			r.newEngine = func(o map[string]any) (*engine.Engine, error) {
				if tc.mode == "no default" && o["ProjectID"] == nil {
					return nil, ErrProjectNotAllowed
				}
				e, err := factory(o)
				if err != nil {
					return nil, err
				}
				p := e.Config.ProjectID
				e.Config.KeyID = "fake-access-" + p
				e.Auth = subToken{sub: p}
				token, _ := e.Auth.Token(t.Context())
				api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					if req.Method != http.MethodGet || bound && p != ownOther {
						t.Fatalf("unexpected %s with project %s: %v", req.Method, p, req.URL)
					}
					calls = append(calls, req.URL.Path)
					switch req.URL.Path {
					case list:
						if req.URL.Query().Get("project_id") != ownOther {
							t.Fatal(req.URL)
						}
						w.WriteHeader(tc.listStatus)
						fmt.Fprintf(w, `{"items":[{"id":%q}],"total":1}`, resOther)
					case card:
						w.WriteHeader(tc.cardStatus)
						fmt.Fprint(w, tc.body)
					default:
						t.Fatalf("unexpected disk record read: %s", req.URL)
					}
					return true
				}}
				rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.Header.Get("Authorization") != "Bearer "+token.Value {
						t.Fatalf("disk read did not use the key of the selected project: %s", req.URL.Path)
					}
					if req.URL.Path == card && tc.cardStatus == 0 {
						if req.Method != http.MethodGet || p != ownOther {
							t.Fatalf("unexpected %s with project %s: %v", req.Method, p, req.URL)
						}
						calls = append(calls, card)
						return nil, context.Canceled
					}
					return api.RoundTrip(req)
				})
				adapter := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "")
				adapter.Backoff = time.Microsecond
				e.Cloud = adapter
				return e, nil
			}
			engineProject := ownOther
			if !bound {
				engineProject = ownProject
			}
			e, err := r.newEngine(map[string]any{"ProjectID": engineProject})
			if err != nil {
				t.Fatal(err)
			}
			key := e.Maker()
			switch tc.key {
			case "":
				key = nil
			case "different":
				key = &state.Maker{KeyID: "different-key"}
			}
			in := intent.Intent{ID: "a000000000000001", Tool: "disk_delete", ProjectID: ownOther, Target: "disk_id=" + tc.target, Sent: true, Ended: true, Key: key, KeyFingerprint: makerFingerprint(e)}
			dirs := intent.Dirs(root)
			path := writeDiagnosticIntent(t, dirs[0], in)
			hdir := history.DirOf(dirs[1])
			line := history.Line{Time: "2026-11-17T09:00:00Z", IntentID: in.ID, Tool: in.Tool, Kind: "disk", Target: in.Target, Outcome: history.Unknown, Key: key, KeyFingerprint: in.KeyFingerprint, ProjectID: in.ProjectID}
			if err := history.Append(hdir, line); err != nil {
				t.Fatal(err)
			}
			if bound {
				for i, p := range []string{"", ownForeign} {
					hidden := in
					hidden.ID = fmt.Sprintf("%016x", i+2)
					hidden.ProjectID = p
					hidden.Target = "disk_id=" + resGone
					writeDiagnosticIntent(t, dirs[1], hidden)
					h := line
					h.IntentID, h.ProjectID, h.Target = hidden.ID, p, hidden.Target
					if err := history.Append(hdir, h); err != nil {
						t.Fatal(err)
					}
				}
			}
			readFile := func(path string) []byte {
				t.Helper()
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			journal := filepath.Join(hdir, "2026-11-17.jsonl")
			receiptBefore, journalBefore := readFile(path), readFile(journal)
			checkCalls := func(raw string) {
				t.Helper()
				// Transient gateway or transport failures can retry the same GET.
				got := calls
				if tc.cardStatus == 504 || tc.cardStatus == 0 {
					got = slices.Compact(slices.Clone(got))
				}
				if !slices.Equal(got, tc.calls) {
					t.Errorf("requests %v, want %v", calls, tc.calls)
				}
				if strings.Contains(raw, "private-marker") || bound && (strings.Contains(raw, ownForeign) || strings.Contains(raw, resGone)) {
					t.Errorf("unexpected fields in diagnostics: %s", raw)
				}
				calls = nil
			}
			out, raw := callHistory(t, r, map[string]any{"check": true})
			checkCalls(raw)
			if len(out.Live) != 1 || out.Live[0].CheckResult != tc.result {
				t.Errorf("history.live=%+v, want %s", out.Live, tc.result)
			}
			var summary struct {
				WouldClose []historyLine `json:"would_close"`
			}
			if err := json.Unmarshal([]byte(raw), &summary); err != nil {
				t.Fatal(err)
			}
			gone := tc.result == checkNotSeen
			if (len(summary.WouldClose) == 1) != gone || !bytes.Equal(journalBefore, readFile(journal)) {
				t.Errorf("history changed journal or would_close=%v", summary.WouldClose)
			}
			raw, _ = r.handlers["doctor"](context.Background(), nil)
			checkCalls(raw)
			if !strings.Contains(raw, tc.detail) {
				t.Errorf("doctor: want %q in %s", tc.detail, raw)
			}
			if gone {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected receipt closed: %v", err)
				}
			} else if !bytes.Equal(receiptBefore, readFile(path)) || !bytes.Equal(journalBefore, readFile(journal)) {
				t.Fatal("unconfirmed disk delete changed its receipt or journal")
			}
		})
	}
}

// A list may need more than one page. The second page belongs to the same
// request budget as a card even when it fails after the ID was already seen.
func TestDiskHistoryListPages(t *testing.T) {
	for _, lateFailure := range []bool{false, true} {
		t.Run(fmt.Sprint("late_failure=", lateFailure), func(t *testing.T) {
			checkAt(t)
			t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
			r := ownerRegistry(t, &ownerFake{}, true, ownProject)
			var requests []string
			api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				requests = append(requests, req.Method+" "+req.URL.Path)
				if req.Method != http.MethodGet {
					t.Fatal(req.Method)
				}
				if req.URL.Path == "/api/v1/disks" {
					q := req.URL.Query()
					if q.Get("project_id") != ownProject {
						t.Fatal(req.URL)
					}
					if q.Get("offset") == "" {
						fmt.Fprintf(w, `{"total":2,"items":[{"id":%q}]}`, resMine)
					} else if q.Get("offset") == "1" && lateFailure {
						w.WriteHeader(403)
						fmt.Fprint(w, `{"message":"list denied"}`)
					} else if q.Get("offset") == "1" {
						fmt.Fprintf(w, `{"total":2,"items":[{"id":%q}]}`, resOther)
					} else {
						t.Fatal(req.URL)
					}
				} else {
					t.Fatalf("read a card without membership: %s", req.URL)
				}
				return true
			}}
			factory := r.newEngine
			r.newEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := factory(o)
				if err == nil {
					e.Cloud = provision.NewCloudRuAdapter(&http.Client{Transport: api}, "")
				}
				return e, err
			}
			lines := make([]history.Line, 0, historyCheckMax)
			for i := range historyCheckMax {
				id := fmt.Sprintf("00000000-0000-4000-8000-%012x", 3000+i)
				if lateFailure && i == 0 {
					id = resMine
				}
				lines = append(lines, history.Line{Tool: "disk_create", ProjectID: ownProject, ResourceID: id, Outcome: history.Created})
			}
			result := checkHistoryLines(t, r, ownProject, lines...)
			if len(requests) != historyCheckMax || result.Checked.Read != 0 || result.Checked.WouldClose != 0 || result.Checked.NotChecked[checkReadFailed] != historyCheckMax/2 || result.Checked.NotChecked[checkOverBudget] != historyCheckMax/2 {
				t.Fatalf("requests=%d checked=%+v", len(requests), result.Checked)
			}
		})
	}
}

func TestDiskRecordAmbiguousIdentity(t *testing.T) {
	checkAt(t)
	t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
	f := &ownerFake{}
	r := ownerRegistry(t, f, false, ownProject)
	e, _ := r.newEngine(nil)
	got := checkHistoryLines(t, r, ownProject, history.Line{
		Tool: "disk_delete", ProjectID: ownProject, Target: "disk_id=" + resOther, ResourceID: resMine, Outcome: history.Unknown,
	})
	if len(got.Live) != 1 || got.Live[0].CheckResult != checkNotByID || len(got.WouldClose) != 0 {
		t.Fatal(got)
	}
	in := intent.Intent{Tool: "disk_delete", Target: "disk_id=" + resMine, ProjectID: ownProject, Key: e.Maker(), KeyFingerprint: "different-fingerprint"}
	detail, closed, _, _ := r.checkPending(t.Context(), in, e, "")
	if closed || !strings.Contains(detail, "not checked") || len(f.log()) != 0 {
		t.Fatalf("reads=%v closed=%v detail=%q", f.log(), closed, detail)
	}
}

// A display mask is not proof that the key which sent a delete still sees
// the same disks. Exercise the actual receipt and journal writers together.
func TestDiskRecordOriginalKey(t *testing.T) {
	const original = "abcd-original-wxyz"
	const collision = "abcd-rotated-wxyz"
	if config.MaskKeyID(original) != config.MaskKeyID(collision) {
		t.Fatal("fixture requires colliding display masks")
	}
	for _, tc := range []struct {
		name, current, account, result string
		legacy                         bool
	}{
		{"original", original, "", checkNotSeen, false},
		{"older journal with original receipt", original, "", checkNotSeen, false},
		{"same mask", collision, "", checkOtherKey, false},
		{"rotated within same account", collision, "disk-account", checkOtherKey, false},
		{"legacy mask", original, "", checkNoKey, true},
		{"legacy account", original, "disk-account", checkNoKey, true},
		{"legacy account with colliding rotated key", collision, "disk-account", checkNoKey, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkAt(t)
			t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
			setDiagnosticProbe(t, reachableProbe())
			f := &ownerFake{}
			r := ownerRegistry(t, f, false, ownProject)
			build := r.newEngine
			active := original
			r.newEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := build(o)
				if err == nil {
					e.Config.KeyID, e.Config.ServiceAccountID = active, tc.account
				}
				return e, err
			}
			e, _ := r.newEngine(nil)
			fp := makerFingerprint(e)
			if _, err := r.beginIntent(t.Context(), "disk_delete", map[string]any{"disk_id": resGone, "confirmed": true}); err != nil {
				t.Fatal(err)
			}
			idir := intent.Dir(e.StateDir)
			pending := intent.Pending(idir)
			if len(pending) != 1 {
				t.Fatal(pending)
			}
			in := pending[0]
			if !tc.legacy && in.KeyFingerprint != fp {
				t.Errorf("disk delete omitted the sending key fingerprint")
			}
			if tc.legacy {
				in.KeyFingerprint = ""
			}
			intent.End(in, history.Outcome{Kind: "disk", Result: history.Unknown})
			journal := filepath.Join(history.DirOf(idir), "2026-11-17.jsonl")
			receipt := filepath.Join(idir, in.ID+".json")
			read := func(path string) []byte {
				t.Helper()
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			before, record := read(journal), read(receipt)
			if tc.name == "older journal with original receipt" {
				var old history.Line
				if err := json.Unmarshal(before, &old); err != nil {
					t.Fatal(err)
				}
				old.KeyFingerprint = ""
				b, err := json.Marshal(old)
				if err != nil {
					t.Fatal(err)
				}
				before = append(b, '\n')
				if err := os.WriteFile(journal, before, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if strings.Contains(string(before), original) || strings.Contains(string(record), original) {
				t.Fatal("raw key in local record")
			}
			if !tc.legacy && tc.name != "older journal with original receipt" && !strings.Contains(string(before), fp) {
				t.Errorf("disk journal omitted the sending key fingerprint")
			}
			now := clock.Now()
			clock.Now = func() time.Time { return now.Add(2 * time.Hour) }
			active = tc.current
			h, raw := callHistory(t, r, map[string]any{"check": true})
			if len(h.Live) != 1 || h.Live[0].CheckResult != tc.result || strings.Contains(raw, fp) || strings.Contains(raw, "key_fingerprint") {
				t.Errorf("history with %s: %s", tc.name, raw)
			}
			if !bytes.Equal(before, read(journal)) {
				t.Fatal("history changed journal")
			}
			raw, _ = r.handlers["doctor"](t.Context(), nil)
			if strings.Contains(raw, fp) || strings.Contains(raw, "key_fingerprint") {
				t.Fatal("doctor disclosed key fingerprint")
			}
			gone := tc.result == checkNotSeen
			var reads int
			for _, q := range f.log() {
				if strings.Contains(q, "/api/v1/disks") {
					reads++
					if !strings.HasSuffix(q, "/"+resGone) {
						t.Fatalf("unexpected disk read %s", q)
					}
				}
			}
			wantReads := 0
			if gone {
				wantReads = 2
			}
			if reads != wantReads {
				t.Errorf("%d disk reads, want %d", reads, wantReads)
			}
			if gone {
				if _, err := os.Stat(receipt); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("original key did not settle delete")
				}
			} else if !bytes.Equal(before, read(journal)) || !bytes.Equal(record, read(receipt)) {
				t.Fatal("unverified key changed a record")
			}
		})
	}
}

func TestDiskJournalKeyEvidenceMatchesTheReceipt(t *testing.T) {
	const dir = "record-directory"
	in := intent.Intent{Dir: dir, ID: "a000000000000001", ProjectID: ownProject, Tool: "disk_delete", Target: "disk_id=" + resMine, Ended: true, Key: &state.Maker{KeyID: "****"}, KeyFingerprint: "local-fingerprint"}
	line := history.Line{IntentID: in.ID, Tool: in.Tool, Kind: "disk", Target: in.Target, ProjectID: in.ProjectID, Outcome: history.Unknown, Key: in.Key}
	withFingerprint := line
	withFingerprint.KeyFingerprint = "fingerprint-already-in-journal"
	lines := []history.Line{withFingerprint}
	recoverDiskJournalKeys(lines, []intent.Intent{in}, dir)
	if lines[0].KeyFingerprint != withFingerprint.KeyFingerprint {
		t.Fatal("pending intent replaced the fingerprint already in the journal")
	}
	for _, mutate := range []func(*intent.Intent){
		func(in *intent.Intent) { in.Dir = "other-directory" },
		func(in *intent.Intent) { in.ID = "b000000000000002" },
		func(in *intent.Intent) { in.ProjectID = ownOther },
		func(in *intent.Intent) { in.Target = "disk_id=" + resForeign },
		func(in *intent.Intent) { in.Key = &state.Maker{KeyID: "another-mask"} },
		func(in *intent.Intent) { in.Ended = false },
	} {
		mismatch := in
		mutate(&mismatch)
		lines := []history.Line{line}
		recoverDiskJournalKeys(lines, []intent.Intent{mismatch}, dir)
		if lines[0].KeyFingerprint != "" {
			t.Fatalf("borrowed evidence from mismatched receipt: %+v", mismatch)
		}
	}
}

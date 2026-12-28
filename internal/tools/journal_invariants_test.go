// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/journal"
)

// journalMode is the state of the session journal a call runs in.
type journalMode string

const (
	journalOff    journalMode = "off"
	journalOnMode journalMode = "on"
	// journalBroken: on, and its file cannot be written — a directory
	// stands where the file goes.
	journalBroken journalMode = "broken"
)

// setJournal puts the journal of a fresh configuration directory into mode
// and begins a session.
func setJournal(t *testing.T, mode journalMode) {
	t.Helper()
	t.Setenv(config.EnvConfigDir, filepath.Join(t.TempDir(), "evo"))
	if err := config.SetJournal(mode != journalOff); err != nil {
		t.Fatal(err)
	}
	if mode == journalBroken {
		if err := os.MkdirAll(journal.Path(), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	journal.Begin(journal.SurfaceCLI, "test")
}

// Use distinctive values in the byte-level leak check. The ordinary
// embedded examples also occur inside argument names such as domain,
// project_id and private_key that the journal is required to record.
func journalArgs(tl Tool) map[string]any {
	args := contractArgs(tl)
	if tl.Decl.Embedded {
		for key, value := range map[string]string{"branch": "audit-ref", "name": "audit-sample", "visibility": "shadow"} {
			if _, ok := args[key]; ok {
				args[key] = value
			}
		}
	}
	return args
}

// answersIn calls every tool of the contract world once with its contract
// arguments: "tool" → the answer and whether it is an error.
func answersIn(t *testing.T, mode journalMode) map[string]string {
	t.Helper()
	setJournal(t, mode)
	rt := &contractRT{kind: "200"}
	reg := contractReg(t, rt)
	out := map[string]string{}
	for _, tl := range reg.Tools() {
		if contractHTTPSkip[tl.Name] {
			continue
		}
		text, isErr, pan := contractCall(tl, journalArgs(tl), contractCallLimit)
		rt.take()
		if pan != "" {
			// A panic is an answer too: one in a mode of the journal and not
			// in another is a difference.
			out[tl.Name] = "panic"
			continue
		}
		if isErr {
			text = "isError " + text
		}
		out[tl.Name] = text
	}
	return out
}

var journalPreviewID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// Each embedded write must issue a fresh approval in every mode. Compare
// all other bytes, including every resource ID and the entire preview.
func journalAnswers(t *testing.T, mode journalMode, issued map[string]bool) map[string]string {
	t.Helper()
	out := answersIn(t, mode)
	for _, tl := range New(nil).Tools() {
		if !tl.Decl.Embedded || !takesConsent(tl) {
			continue
		}
		text := out[tl.Name]
		raw, failed := strings.CutPrefix(text, "isError ")
		var answer struct {
			Status    string `json:"status"`
			PreviewID string `json:"preview_id"`
		}
		if !failed || json.Unmarshal([]byte(raw), &answer) != nil || answer.Status != "confirmation_required" ||
			!journalPreviewID.MatchString(answer.PreviewID) || issued[answer.PreviewID] || strings.Count(raw, answer.PreviewID) != 1 {
			t.Fatalf("%s: missing or reused preview_id with journal %s", tl.Name, mode)
		}
		issued[answer.PreviewID] = true
		out[tl.Name] = strings.Replace(text, answer.PreviewID, "<fresh approval>", 1)
	}
	return out
}

// D46: the journal records the call and never changes it. Every tool
// answers the same, byte for byte, with the journal off, on, and on with a
// file that cannot be written — a lost record is the journal's loss, not
// the call's.
func TestJournal_AnswerSameOnOffAndBroken(t *testing.T) {
	// The values of the time an answer carries (the token's TTL, default
	// names) are read on internal/clock: a stopped clock gives every mode
	// the same.
	stopped := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	old := clock.Now
	clock.Now = func() time.Time { return stopped }
	t.Cleanup(func() { clock.Now = old })
	issued := map[string]bool{}
	off := journalAnswers(t, journalOff, issued)
	if len(off) == 0 {
		t.Fatal("no tool answered")
	}
	for _, mode := range []journalMode{journalOnMode, journalBroken} {
		got := journalAnswers(t, mode, issued)
		names := make([]string, 0, len(off))
		for n := range off {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			if journalVolatile(got[n]) != journalVolatile(off[n]) {
				t.Errorf("%s: the answer with the journal %s is not the answer with it off:\n  off: %s\n  %s: %s", n, mode, clip(off[n]), mode, clip(got[n]))
			}
		}
	}
}

// A journal that is off leaves nothing: after a call of every tool in a
// session that began, the configuration directory holds only what turning
// the journal off wrote — config.yaml and its lock.
func TestJournal_OffLeavesNoTrace(t *testing.T) {
	answersIn(t, journalOff)
	entries, err := os.ReadDir(filepath.Dir(journal.Path()))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if n := e.Name(); n != "config.yaml" && n != ".lock" {
			t.Errorf("the journal is off, yet %s is in the configuration directory", n)
		}
	}
}

// D46: a record is metadata. With the journal on, every tool is called
// with its contract arguments: no value of an argument and nothing of the
// cloud's answer (the id and the name it gives) is in the file, and every
// record names the version of evo and its session (owner's decision
// 27.10: one file for the whole dogfood, each record with both).
func TestJournal_NoValueOfAnyTool(t *testing.T) {
	issued := map[string]bool{}
	journalAnswers(t, journalOnMode, issued)
	data, err := os.ReadFile(journal.Path())
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	reg := New(nil)
	names := map[string]bool{}
	// What the cloud of the contract world answers (contractRT, kind 200):
	// its id and its status — nothing of an answer goes in either.
	values := map[string]string{contractID: "the cloud's id", "ACTIVE": "the cloud's status"}
	for id := range issued {
		values[id] = "one-use preview_id"
	}
	for _, tl := range reg.Tools() {
		names[tl.Name] = true
		props, _ := tl.InputSchema["properties"].(map[string]any)
		for k := range props {
			names[k] = true
		}
		for k, v := range journalArgs(tl) {
			if s, ok := v.(string); ok && len(s) >= 4 {
				values[s] = tl.Name + "." + k
			}
		}
	}
	for v, from := range values {
		if names[v] {
			continue // a name of a tool or an argument, which the journal may hold
		}
		if strings.Contains(text, v) {
			t.Errorf("a value (%s) is in the journal", from)
		}
	}
	rs := journalRecords(t)
	if len(rs) == 0 {
		t.Fatal("no record")
	}
	for _, r := range rs {
		if r.Evo == "" || r.Session == "" || r.Surface == "" {
			t.Errorf("a record without the version, the session or the surface: %+v", r)
			break
		}
	}
}

// journalVolatileRE: what each call makes anew — the id of a stack job or
// a plan, a time.
var journalVolatileRE = regexp.MustCompile(`stk-[0-9a-f]{10}|plan-[0-9a-f]{12}|\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)`)

func journalVolatile(s string) string { return journalVolatileRE.ReplaceAllString(s, "<new>") }

func clip(s string) string {
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

// The same session issues and consumes a preview. A replacement secret,
// another session's approval and an already used approval must all fail.
func TestLedgerConsent(t *testing.T) {
	h := newHarness(t, "")
	s := h.session()
	args := doc{"project_id": gatewayworld.A, "name": "one", "access_code": privateValue}
	preview := s.call("create", args, true, nil)
	id := checkPreview(t, preview, "create", args)
	confirm := maps.Clone(args)
	confirm["confirmed"], confirm["preview_id"] = true, id
	other := h.session()
	checkPreview(t, other.call("create", confirm, true, nil), "create", args)
	changed := maps.Clone(args)
	changed["access_code"] = otherValue
	attempt := maps.Clone(changed)
	attempt["confirmed"], attempt["preview_id"] = true, id
	checkPreview(t, s.call("create", attempt, true, nil), "create", changed)
	if h.Snapshot().AuthChecks != 0 {
		t.Fatal("invalid consent contacted provider")
	}
	if _, err := os.Stat(filepath.Join(h.dir, "receipt-synced")); !os.IsNotExist(err) {
		t.Fatal("invalid consent opened intent")
	}
	confirm["preview_id"] = checkPreview(t, s.call("create", args, true, nil), "create", args)
	s.call("create", confirm, false, nil)
	before := h.Snapshot()
	fresh := checkPreview(t, s.call("create", confirm, true, nil), "create", args)
	if fresh == confirm["preview_id"] || h.Snapshot() != before || before.Writes != 1 {
		t.Fatal("approval reused")
	}
	h.scan()
}

type step struct {
	verb               string
	args               doc
	status, id, follow string
}

func ledgerSteps() []step {
	return []step{
		{"list", doc{}, "", "", ""},
		{"list", doc{"state": "open", "limit": float64(1)}, "", "", ""},
		{"create", doc{"name": "one", "access_code": privateValue, "tags": []any{"red,blue", "green"}}, "created", "e-1", "get"},
		{"get", doc{"id": "e-1"}, "", "e-1", ""},
		{"list", doc{"limit": float64(1)}, "", "", ""},
		{"list", doc{"limit": float64(1), "page_token": "X"}, "", "", ""},
		{"update", doc{"id": "e-1", "active": false, "amount": float64(47)}, "updated", "e-1", "get"},
		{"run", doc{"id": "e-1"}, "accepted", "r-2", "list"},
		{"create", doc{"name": "two", "settings": doc{"nested": doc{"enabled": true}}}, "created", "e-3", "get"},
		{"delete", doc{"id": "e-1"}, "deletion_requested", "e-1", "get"},
	}
}

func TestLedgerRegistryParity(t *testing.T) {
	var baseline []doc
	for _, surface := range []string{"stdio", "tree", "call"} {
		t.Run(surface, func(t *testing.T) {
			h := newHarness(t, "")
			var s *stdio
			if surface == "stdio" {
				s = h.session()
			}
			var replies []doc
			attempts := map[string]bool{}
			for _, step := range ledgerSteps() {
				step.args["project_id"] = gatewayworld.A
				answer := step.run(h, surface, s)
				replies = append(replies, answer)
				if step.status != "" {
					id := h.Snapshot().LastAttempt
					if id == "" || attempts[id] {
						t.Fatal("attempt ID reused")
					}
					attempts[id] = true
				}
			}
			if baseline == nil {
				baseline = replies
			} else if !reflect.DeepEqual(baseline, replies) {
				t.Fatal("projection differs from stdio")
			}
			// Both the unconfirmed deletion and the lost update must survive offline inspection.
			h.Configure(variant{Ledger: true, AfterStatus: 503, ProviderText: privateText})
			args := doc{"project_id": gatewayworld.A, "id": "e-3", "amount": float64(31)}
			if s != nil {
				id := checkPreview(t, s.call("update", args, true, nil), "update", args)
				args["confirmed"], args["preview_id"] = true, id
				if s.call("update", args, true, nil)["reason"] != "API_ERROR" {
					t.Fatal("expected unknown outcome")
				}
			} else {
				argv, input := h.arguments(surface, "update", args)
				if code, _, _ := h.run(append(argv, "--yes", "--json"), input, nil); code != 5 {
					t.Fatalf("unknown exit %d", code)
				}
			}
			h.offline()
			h.scan()
		})
	}
}

func (step step) run(h *harness, surface string, s *stdio) doc {
	t := h.t
	verb, args := step.verb, step.args
	write := step.status != ""
	before := h.Snapshot()
	var calls []string
	var mu sync.Mutex
	var receipt string
	v := variant{Ledger: true, ProviderText: privateText}
	v.ObserveLedger = func(name string, raw json.RawMessage) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, name)
		var input doc
		if json.Unmarshal(raw, &input) != nil {
			t.Error("malformed input")
			return
		}
		if name == "entry."+verb {
			if !reflect.DeepEqual(input, args) {
				t.Errorf("wire arguments differ from preview for %s", name)
			}
			if write {
				records, err := intent.ReadRecords(intent.Dir(h.dir), nil)
				if err != nil || len(records) != 1 || !records[0].Sent || records[0].Operation != "ledger_entry_"+verb {
					t.Error("wrong receipt")
				} else {
					receipt = records[0].ID
				}
			}
		} else {
			expected := doc{"project_id": gatewayworld.A}
			if name == "entry.get" {
				expected["id"] = step.id
				if verb == "run" {
					expected["id"] = args["id"]
				}
			}
			if !reflect.DeepEqual(input, expected) {
				t.Errorf("wrong read arguments for %s", verb)
			}
		}
	}
	h.Configure(v)
	var answer, preview doc
	if s != nil {
		a := maps.Clone(args)
		if write {
			preview = s.call(verb, a, true, nil)
			a["confirmed"], a["preview_id"] = true, checkPreview(t, preview, verb, args)
		}
		answer = s.call(verb, a, false, nil)
		if write && !slices.Equal(s.progress, []string{"==> Calling ledger_entry_" + verb}) {
			t.Fatalf("progress %v", s.progress)
		}
	} else {
		argv, input := h.arguments(surface, verb, args)
		if write {
			code, out, diag := h.run(append(slices.Clone(argv), "--dry-run"), input, nil)
			if code != 0 || diag != "" {
				t.Fatalf("%s dry run %d: %s", verb, code, diag)
			}
			var human doc
			for _, line := range strings.Split(out, "\n") {
				if raw, ok := strings.CutPrefix(strings.TrimSpace(line), "preview: "); ok {
					human = parseDoc(t, raw)
				}
			}
			code, out, diag = h.run(append(slices.Clone(argv), "--dry-run", "--json"), input, nil)
			if code != 0 || diag != "" || h.Snapshot().Mutations != before.Mutations {
				t.Fatal("unsafe dry run")
			}
			d := parseDoc(t, out)
			preview = d["preview"].(doc)["details"].(doc)
			checkPreview(t, preview, verb, args)
			if d["status"] != "dry_run" || !reflect.DeepEqual(human, preview["preview"]) {
				t.Fatalf("human preview mismatch for %s", verb)
			}
			argv = append(argv, "--yes")
		}
		code, out, diag := h.run(append(argv, "--json"), input, nil)
		if code != 0 {
			t.Fatalf("%s exit=%d stderr=%s", verb, code, diag)
		}
		if write {
			event := parseDoc(t, diag)
			approved := event["preview"].(doc)["details"].(doc)
			if event["status"] != "confirmed" || !reflect.DeepEqual(approved["preview"], preview["preview"]) {
				t.Fatal("changed preview")
			}
		} else if diag != "" {
			t.Fatalf("read diagnostics %s", diag)
		}
		answer = parseDoc(t, out)
	}
	mu.Lock()
	defer mu.Unlock()
	after := h.Snapshot()
	object := answer["module_answer"].(doc)
	if answer["reason"] != nil || object["project_id"] != nil {
		t.Fatal("invalid projection")
	}
	if !write {
		if len(calls) != 1 || after.Writes != before.Writes {
			t.Fatal("unexpected read effects")
		}
		if verb == "get" {
			if object["id"] != step.id || object["name"] != "one" || object["active"] != true || object["amount"] != float64(0) {
				t.Fatal("read after creation")
			}
		} else if args["limit"] == nil {
			if len(object["items"].([]any)) != 2 || object["next_page_token"] != nil {
				t.Fatal("wrong default page")
			}
		} else {
			want := "X"
			if args["page_token"] != nil {
				want = "Y"
			}
			rows := object["items"].([]any)
			if len(rows) != 1 || rows[0].(doc)["id"] != want || rows[0].(doc)["project_id"] != nil || args["state"] == nil && object["next_page_token"] != want {
				t.Fatal("wrong list page")
			}
		}
		return answer
	}
	if verb != "create" {
		current := preview["preview"].(doc)["current"].(doc)
		if current["id"] != "e-1" || current["name"] != "one" || current["active"] != (verb == "update") {
			t.Fatal("stale preflight")
		}
	}
	var expected []string
	if verb != "create" {
		expected = []string{"entry.get", "entry.get"}
		if s == nil {
			expected = append(expected, "entry.get", "entry.get")
		}
	}
	expected = append(expected, "entry."+verb, "entry."+step.follow)
	if !slices.Equal(calls, expected) || after.Mutations-before.Mutations != 1 || after.Writes-before.Writes != 1 {
		t.Fatalf("%s calls %v", verb, calls)
	}
	if answer["status"] != step.status || answer["id"] != step.id {
		t.Fatalf("%s response %v", verb, answer)
	}
	if verb == "delete" {
		if h.Entry(gatewayworld.A, step.id) != nil || answer["next_tool"] != "ledger_entry_get" || !reflect.DeepEqual(answer["next_args"], args) || len(object) != 0 {
			t.Fatal("unverified deletion")
		}
	} else if object["id"] != step.id || answer["next_tool"] != "ledger_entry_"+step.follow {
		t.Fatal("wrong follow-up")
	}
	if verb == "update" && (object["amount"] != float64(47) || object["active"] != false || object["name"] != "one") {
		t.Fatal("partial update")
	}
	dir := intent.Dir(h.dir)
	j, err := history.ReadAll(history.DirOf(dir), nil)
	pending := intent.Pending(dir)
	if err != nil || len(j.Lines) != after.Writes {
		t.Fatal("wrong history count")
	}
	if verb == "delete" {
		if len(pending) != 1 || pending[0].ID != receipt || !pending[0].Ended {
			t.Fatal("missing delete receipt")
		}
	} else if len(pending) != 0 {
		t.Fatal("wrong settlement count")
	}
	l := j.Lines[len(j.Lines)-1]
	want := map[string]string{"create": history.Created, "update": history.Changed, "run": history.Changed, "delete": history.Unknown}
	if l.IntentID != receipt || l.ResourceID != step.id || l.Tool != "ledger_entry_"+verb || l.Outcome != want[verb] {
		t.Fatalf("wrong history %v", l)
	}
	return answer
}

func (h *harness) offline() {
	t := h.t
	before := h.Snapshot()
	h.mode = "offline"
	dir := intent.Dir(h.dir)
	pending := intent.Pending(dir)
	receipts := map[string]string{}
	for _, in := range pending {
		receipts[in.TargetID] = in.ID
	}
	if len(pending) != 2 || receipts["e-1"] == "" || receipts["e-3"] == "" {
		t.Fatal("wrong pending ID")
	}
	for _, pruned := range []bool{false, true} {
		if pruned {
			if c, _, e := h.run([]string{"prune"}, "", nil); c != 0 {
				t.Fatalf("prune %d %s", c, e)
			}
			if _, err := os.Stat(filepath.Join(history.DirOf(dir), history.LiveName)); err != nil {
				t.Fatal(err)
			}
		}
		code, out, diag := h.run([]string{"history", "--json"}, "", nil)
		warnings := strings.Split(strings.TrimSpace(diag), "\n")
		if code != 0 || len(warnings) != 2 {
			t.Fatalf("history exit=%d %s", code, diag)
		}
		// Both calls have the same timestamp on the fixture clock.
		for i, line := range warnings {
			warnings[i] = parseDoc(t, line)["warning"].(string)
		}
		slices.Sort(warnings)
		for i, tool := range []string{"ledger_entry_delete", "ledger_entry_update"} {
			if !strings.Contains(warnings[i], tool) {
				t.Fatalf("missing warning for %s", tool)
			}
		}
		d := parseDoc(t, out)
		lines := d["lines"].([]any)
		if !pruned && len(lines) != 6 {
			t.Fatalf("missing history: %d", len(lines))
		}
		live := d["live"].([]any)
		want := map[string]map[string]string{
			"e-1": {history.Created: "ledger_entry_create", history.Unknown: "ledger_entry_delete"},
			"e-3": {history.Created: "ledger_entry_create", history.Unknown: "ledger_entry_update"},
		}
		if len(live) != 4 {
			t.Fatalf("wrong live rows %v", live)
		}
		for _, entry := range live {
			row := entry.(doc)
			id, outcome := row["resource_id"].(string), row["outcome"].(string)
			if row["kind"] != "ledger/entry" || row["tool"] != want[id][outcome] || outcome == history.Unknown && row["intent_id"] != receipts[id] {
				t.Fatalf("wrong live row %v", row)
			}
			delete(want[id], outcome)
		}
		code, out, diag = h.run([]string{"doctor", "--json"}, "", nil)
		if code != 2 || diag == "" {
			t.Fatalf("offline doctor exit=%d", code)
		}
		journal, deletion, update := false, false, false
		for _, c := range parseDoc(t, out)["checks"].([]any) {
			check := c.(doc)
			if check["name"] == "journal of changes" && check["status"] == "ok" {
				journal = true
			}
			if check["name"] == "pending operation" {
				detail := check["detail"].(string)
				deletion = deletion || strings.Contains(detail, "ledger_entry_delete")
				update = update || strings.Contains(detail, "ledger_entry_update")
			}
		}
		if !journal || !deletion || !update {
			t.Fatalf("missing journal or pending operations: %s", out)
		}
	}
	if h.Snapshot() != before || !reflect.DeepEqual(intent.Pending(dir), pending) {
		t.Fatal("offline inspection changed state")
	}
}

func TestLedgerReadOnlyControl(t *testing.T) {
	h := newHarness(t, "")
	ro := h.session("--read-only")
	rw := h.session()
	for _, step := range ledgerSteps() {
		if step.status == "" {
			continue
		}
		step.args["project_id"] = gatewayworld.A
		before := h.Snapshot()
		if ro.call(step.verb, step.args, true, nil)["reason"] != "USAGE" || h.Snapshot() != before {
			t.Fatalf("%s reached provider", step.verb)
		}
		step.run(h, "stdio", rw)
	}
}

func TestLedgerHumanProgress(t *testing.T) {
	for _, surface := range []string{"tree", "call"} {
		h := newHarness(t, "")
		for _, step := range ledgerSteps() {
			if step.status == "" {
				continue
			}
			argv, input := h.arguments(surface, step.verb, step.args)
			code, out, diag := h.run(append(argv, "--yes"), input, nil)
			if code != 0 || !strings.Contains(out, step.status) || !strings.Contains(diag, "==> Calling ledger_entry_"+step.verb) {
				t.Fatalf("%s %d stdout=%s stderr=%s", step.verb, code, out, diag)
			}
		}
		h.scan()
	}
}

// A successful write may settle only the intent it owns. Use an actual
// lost response to leave another target pending in the same directory.
func TestLedgerSettlement(t *testing.T) {
	for _, surface := range []string{"tree", "call", "stdio"} {
		t.Run(surface, func(t *testing.T) {
			h := newHarness(t, "")
			var s *stdio
			if surface == "stdio" {
				s = h.session()
			}
			dir := intent.Dir(h.dir)
			var first string
			for _, id := range []string{"X", "Y"} {
				args := doc{"project_id": gatewayworld.A, "id": id, "amount": float64(7)}
				v := variant{Ledger: true}
				if id == "X" {
					v.AfterWrite = gatewayworld.Drop
				}
				h.Configure(v)
				if s != nil {
					preview := s.call("update", args, true, nil)
					args["confirmed"], args["preview_id"] = true, checkPreview(t, preview, "update", args)
					got := s.call("update", args, id == "X", nil)
					if id == "X" && got["reason"] != "API_UNREACHABLE" || id == "Y" && got["status"] != "updated" {
						t.Fatal("wrong status")
					}
				} else {
					argv, input := h.arguments(surface, "update", args)
					code, _, _ := h.run(append(argv, "--yes", "--json"), input, nil)
					if id == "X" && code != 1 || id == "Y" && code != 0 {
						t.Fatalf("wrong exit %d", code)
					}
				}
				records := intent.Pending(dir)
				if len(records) != 1 || records[0].TargetID != "X" || !records[0].Sent || first != "" && first != records[0].ID {
					t.Fatal("unrelated intent lost")
				}
				first = records[0].ID
			}
			if got := h.Snapshot(); got.Mutations != 2 || got.Writes != 2 {
				t.Fatal("unexpected retry")
			}
		})
	}
}

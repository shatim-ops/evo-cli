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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func noticeRegistry(t *testing.T) (*Registry, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
	r := New(func(over map[string]any) (*engine.Engine, error) {
		p, _ := over["ProjectID"].(string)
		if p != "a1" && p != "a2" {
			return nil, errors.New("no allowed default project")
		}
		return &engine.Engine{Config: config.Config{ProjectID: p, KeyID: "current-key", ServiceAccountID: "current-account"}, StateDir: root}, nil
	})
	r.SetStateDir(root)
	r.SetProjectPolicy(projectscope.New([]string{"a1", "a2"}))
	return r, root
}

func openNotice(t *testing.T, dir string, in intent.Intent) intent.Intent {
	t.Helper()
	out, err := intent.Open(dir, in)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func noticeFields(t *testing.T, text string) (lines, labels []string, exists bool) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &fields); err != nil {
		t.Fatal(err)
	}
	raw, exists := fields["pending_operations"]
	if exists {
		if string(raw) == "null" {
			t.Fatalf("null pending_operations: %s", text)
		}
		if err := json.Unmarshal(raw, &lines); err != nil {
			t.Fatal(err)
		}
	}
	if raw := fields["_untrusted"]; raw != nil {
		if err := json.Unmarshal(raw, &labels); err != nil {
			t.Fatal(err)
		}
	}
	return lines, labels, exists
}

const labeledAnswer = `{"ok":true,"message":"ok","_untrusted":["message"]}`

func TestProjectNotice_MembershipAndFold(t *testing.T) {
	for _, n := range []int{0, 1, 5, 6, 8} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			r, root := noticeRegistry(t)
			dirs := intent.Dirs(root)
			put := func(p, name, target string, tick int, dir int) {
				openNotice(t, dirs[dir], intent.Intent{ProjectID: p, Name: name, Target: target, Tool: "disk_create", StartedAt: time.Unix(int64(tick), 0), Ended: true})
			}
			for i, p := range []string{"foreign", "", "foreign", "", "foreign", "foreign", "unknown", "foreign", "foreign"} {
				put(p, "matching-name", fmt.Sprintf("hidden-%d", i), 100+i, i%2)
			}
			for i := range n {
				put([]string{"a1", "a2"}[i%2], fmt.Sprintf("visible-%d", i), "", i+3, i%2)
			}
			call := callResource{name: "matching-name", target: "vm_id=chosen"}
			if n > 0 {
				put("a1", "matching-name", "", 1, 1)
				put("a2", "", "vm_id=chosen", 2, 0)
			}
			text := r.notePending(context.Background(), labeledAnswer, nil, call)
			lines, labels, exists := noticeFields(t, text)
			wantLabels := []string{"message"}
			if n > 0 {
				wantLabels = append(wantLabels, "pending_operations")
			}
			if exists != (n > 0) || !slices.Equal(labels, wantLabels) {
				t.Fatalf("field/labels for %d allowed: %v %v, lines %v", n, exists, labels, lines)
			}
			var markers []string
			if n > 0 {
				markers = []string{"matching-name", "vm_id=chosen"}
			}
			for i := max(n-5, 0); i < n; i++ {
				markers = append(markers, fmt.Sprintf("visible-%d", i))
			}
			if n > 5 {
				markers = append(markers, fmt.Sprintf("and %d more", n-5))
			}
			if len(lines) != len(markers) {
				t.Fatalf("fold or matching records changed: got %d lines, want %d: %v", len(lines), len(markers), lines)
			}
			for i, mark := range markers {
				if !strings.Contains(lines[i], mark) || strings.Contains(lines[i], "foreign") || strings.Contains(lines[i], "unknown\"") {
					t.Fatalf("line %d should name %s: %v", i, mark, lines)
				}
			}
		})
	}
}

func TestProjectNotice_AnotherKeyAndLocalNotes(t *testing.T) {
	r, root := noticeRegistry(t)
	dirs := intent.Dirs(root)
	put := func(p, mark string, dir int) intent.Intent {
		return openNotice(t, dirs[dir], intent.Intent{ProjectID: p, Tool: "disk_create", Name: "data", Surface: mark, Key: &state.Maker{ServiceAccountID: "other-account", KeyID: "earlier-key"}, Held: true})
	}
	held := put("a1", "allowed-key-marker", 0)
	put("foreign", "forbidden-key-marker", 0)
	put("", "legacy-key-marker", 0)
	for i, mark := range []string{`C:\local\note-canary`, "/private/note-canary"} {
		openNotice(t, dirs[i], intent.Intent{ProjectID: "a2", Note: mark, Tool: "note", Ended: true})
	}
	args := map[string]any{"project_id": "a1", "name": "data"}
	ctx := withCallProject(context.Background(), "a1")
	path := filepath.Join(held.Dir, held.ID+".json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ongoing := r.goesOn(ctx, "disk_create", args); ongoing {
		t.Fatal("another key took over the held operation")
	}
	r.settleHeld(ctx, "disk_create", args, `{"status":"created"}`)
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("another key changed the held operation: %v", err)
	}
	for i := range 2 {
		text := r.namedKept(ctx, "disk_create", args, labeledAnswer)
		text = r.notePending(ctx, text, nil, r.callOn("disk_create", args))
		lines, labels, _ := noticeFields(t, text)
		keyCount := 0
		for _, line := range lines {
			if strings.Contains(line, "allowed-key-marker") && strings.Contains(line, "sent with another key") {
				keyCount++
			}
		}
		wantLines := []int{3, 1}[i]
		if keyCount != 1 || len(lines) != wantLines || !slices.Equal(labels, []string{"message", "pending_operations"}) {
			t.Fatalf("delivery %d lost or duplicated another-key record: %v %v", i, lines, labels)
		}
		if strings.Contains(text, "forbidden-key-marker") || strings.Contains(text, "legacy-key-marker") {
			t.Fatalf("another-key delivery included a disallowed record: %v", lines)
		}
		if strings.Contains(text, "note-canary") || strings.Contains(text, root) || strings.Contains(text, dirs[1]) {
			t.Fatalf("local note disclosed a path: %v", lines)
		}
	}
}

func TestProjectNotice_ActiveCallDefersOnlyItsOwnDelivery(t *testing.T) {
	r, root := noticeRegistry(t)
	ctx := WithPendingNotice(context.Background(), new(PendingNotice))
	dir := intent.Dir(root)
	openNotice(t, dir, intent.Intent{Tool: "disk_create", ProjectID: "a1", Name: "old-record", Ended: true})
	opened := make(chan intent.Intent, 1)
	finish := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		in, err := intent.Open(dir, intent.Intent{Tool: "disk_create", ProjectID: "a1", Name: "active-record", Counts: true, PID: os.Getpid()})
		if err != nil {
			t.Error(err)
		}
		opened <- in
		<-finish
		intent.End(in, history.Outcome{Result: history.Unknown})
	}()
	in := <-opened
	// Finish the writer even if the reader fails an assertion.
	t.Cleanup(func() {
		select {
		case <-done:
		default:
			close(finish)
			<-done
		}
	})
	text := r.notePending(ctx, labeledAnswer, nil, callResource{})
	lines, _, _ := noticeFields(t, text)
	if len(lines) != 1 || !strings.Contains(lines[0], "old-record") {
		t.Fatalf("reader exposed an active call or lost the prior record: %v", lines)
	}
	if _, err := os.Stat(filepath.Join(dir, in.ID+".json")); err != nil {
		t.Fatalf("active unsent file was removed: %v", err)
	}
	close(finish)
	<-done
	if text := r.notePending(ctx, labeledAnswer, []string{in.ID}, callResource{}); strings.Contains(text, "pending_operations") {
		t.Fatalf("writer saw itself or repeated an earlier delivery: %s", text)
	}
	text = r.notePending(ctx, labeledAnswer, nil, callResource{})
	lines, _, _ = noticeFields(t, text)
	if len(lines) != 1 || !strings.Contains(lines[0], "active-record") {
		t.Fatalf("deferred call missing or redelivered prior record: %v", lines)
	}
	if text := r.notePending(ctx, labeledAnswer, nil, callResource{}); strings.Contains(text, "pending_operations") {
		t.Fatalf("notice repeated after delivery: %s", text)
	}
}

func TestProjectNotice_StateDirectoryStatus(t *testing.T) {
	r, root := noticeRegistry(t)
	r.SetStateDir("")
	answer := r.notePending(context.Background(), labeledAnswer, nil, callResource{})
	if strings.Contains(answer, "pending_operations") || !strings.Contains(answer, "pending_warning") || strings.Contains(answer, root) {
		t.Fatalf("undeclared directory status: %s", answer)
	}
	r.SetStateDir(root)
	ctx := WithPendingNotice(context.Background(), new(PendingNotice))
	if answer := r.notePending(ctx, labeledAnswer, nil, callResource{}); answer != labeledAnswer {
		t.Fatalf("declared empty directory: %s", answer)
	}
}

func TestProjectRecords_PreserveOtherMadeFiles(t *testing.T) {
	r, root := noticeRegistry(t)
	dir := MadeDir(root)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	rec := intent.Intent{Tool: "disk_create", Name: "data", ProjectID: "a1", Canon: []byte("{}"), Key: &state.Maker{ServiceAccountID: "current-account"}}
	key := madeKey(rec.Tool, rec.Canon, rec.Name, rec.Target)
	held := map[string][]byte{}
	for i, p := range []string{"foreign", "", "a2"} {
		file := filepath.Join(dir, madeKey("disk_create", nil, fmt.Sprint(i), ""))
		if i == 0 {
			file = filepath.Join(dir, key)
		}
		b, _ := json.Marshal(madeCall{Tool: rec.Tool, ID: "disk-1", ProjectID: p, Key: rec.Key, StartedAt: time.Unix(1, 0)})
		if err := os.WriteFile(file, b, 0600); err != nil {
			t.Fatal(err)
		}
		held[file] = b
	}
	r.rememberMade(t.Context(), rec, nil, `{"disk_id":"disk-1","next_tool":"disk_list"}`, nil)
	scoped := filepath.Join(dir, projectMadeKey(key, rec.ProjectID))
	if _, err := os.Stat(scoped); err != nil {
		t.Fatalf("allowed create lost its repeat record: %v", err)
	}
	forgetDeletedMadeFor(root, intent.Intent{Tool: "disk_delete"}, map[string]any{"disk_id": "disk-1"}, `{"status":"deleted"}`, r.sameRecordProject(rec.ProjectID), nil)
	if _, err := os.Stat(scoped); !os.IsNotExist(err) {
		t.Fatalf("allowed record left after delete: %v", err)
	}
	for path, b := range held {
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(after, b) {
			t.Fatalf("another project's made file changed: %s %v", path, err)
		}
	}
}

func TestProjectRecords_IntentWriteError(t *testing.T) {
	r, root := noticeRegistry(t)
	path := filepath.Join(root, "blocked-record-canary")
	if err := os.WriteFile(path, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	r.SetStateDir(path)
	_, err := r.beginIntent(context.Background(), "disk_create", map[string]any{"project_id": "a1", "name": "data"})
	var fsErr *os.PathError
	if !errors.As(err, &fsErr) {
		t.Fatalf("expected a local file failure: %v", err)
	}
	text := errResult(err)
	if answerReason(text) != "CONFIG_INVALID" || strings.Contains(text, root) || !strings.Contains(text, "operator") {
		t.Fatalf("local intent write error disclosed a path or lost the operator action: %s", text)
	}
}

func TestProjectRecords_MutationPreservesUnrelatedFiles(t *testing.T) {
	r, root := noticeRegistry(t)
	dirs := intent.Dirs(root)
	preserved := map[string][]byte{}
	snapshot := func(path string) {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		preserved[path] = b
	}
	oldDay := time.Unix(1, 0).UTC()
	for _, dir := range dirs {
		for _, p := range []string{"foreign", ""} {
			in := openNotice(t, dir, intent.Intent{Tool: "disk_create", Name: "data", ProjectID: p, Counts: true})
			snapshot(filepath.Join(dir, in.ID+".json"))
			line := history.Line{Time: oldDay.Format(time.RFC3339), Tool: in.Tool, IntentID: in.ID, ProjectID: p, Outcome: history.Error}
			if err := history.Append(history.DirOf(dir), line); err != nil {
				t.Fatal(err)
			}
		}
		snapshot(history.FileOf(history.DirOf(dir), oldDay))
	}
	allowed := openNotice(t, dirs[0], intent.Intent{Tool: "disk_create", Name: "data", ProjectID: "a1", Key: &state.Maker{ServiceAccountID: "current-account"}, Sent: true, Ended: true})
	r.Wrap("disk_list", func(Handler) Handler {
		return func(ctx context.Context, args map[string]any) (string, bool) {
			if got := firstNonEmptyStr(callProject(ctx), stringArg(args, "project_id")); got != "a1" {
				t.Fatalf("checked another project: %q", got)
			}
			return `{"disks":[],"total":0}`, false
		}
	})
	tool, _ := r.Lookup("disk_create")
	calls := 0
	next := r.budgeted(tool.Name, r.intended(tool, func(ctx context.Context, args map[string]any) (string, bool) {
		if args["confirmed"] != true {
			return `{"status":"confirmation_required"}`, true
		}
		calls++
		_ = httpretry.NoteWrite(ctx)
		return `{"disk":{"id":"allowed-disk"}}`, false
	}))
	ctx := withCallProject(context.Background(), "a1")
	args := map[string]any{"project_id": "a1", "confirmed": true, "name": "data"}
	approveDiskRetry(t, func(_ context.Context, args map[string]any) (string, bool) { return next(ctx, args) }, args)
	if calls != 0 {
		t.Fatal("sent a write before the new decision")
	}
	text, bad := next(ctx, args)
	if bad || calls != 1 {
		t.Fatalf("allowed mutation did not complete: %d %s", calls, text)
	}
	for path, b := range preserved {
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(b, after) {
			t.Fatalf("mutation changed an excluded record: %s %v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dirs[0], allowed.ID+".json")); !os.IsNotExist(err) {
		t.Fatalf("allowed matching intent was not settled: %v", err)
	}
	for i, dir := range dirs {
		j, err := history.ReadAll(history.DirOf(dir), nil)
		if err != nil {
			t.Fatal(err)
		}
		wantNew := 0
		if i == 0 {
			wantNew = 2
		}
		var added int
		for _, l := range j.Lines {
			if l.Time == oldDay.Format(time.RFC3339) {
				continue
			}
			if l.ProjectID != "a1" {
				t.Fatalf("mutation journaled an excluded project: %+v", l)
			}
			added++
		}
		if added != wantNew {
			t.Fatalf("journal added %d allowed lines, want %d", added, wantNew)
		}
	}
}

func TestProjectRecords_CreateRepeatAcrossRegistryModes(t *testing.T) {
	api := newSubnetAPI()
	api.unlisted = true
	bound := subnetRegistryWaiting(t, api)
	bound.SetProjectPolicy(projectscope.New([]string{raProject}))
	args := map[string]any{"name": "web", "cidr": "10.10.0.0/24", "zone": "ru.AZ-1", "confirmed": true}
	first, text, bad := callNamed(t, bound, "subnet_create", args)
	if bad || first["subnet_id"] != subnetNew || len(api.writes) != 1 {
		t.Fatalf("first create did not enter waiting: %v %s", api.writes, text)
	}
	root, _ := bound.stateDir()
	plain := subnetRegistryWaiting(t, api)
	plain.SetStateDir(root)
	repeat, text, bad := callNamed(t, plain, "subnet_create", args)
	if bad || repeat["repeat_of"] == nil || len(api.writes) != 1 {
		t.Fatalf("unrestricted retry lost the scoped create: %v %s", api.writes, text)
	}

	// An older record in the allowed project has only a display mask. It
	// cannot establish the key well enough to dispatch its next step.
	files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("made files %v: %v", files, err)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var saved madeCall
	if err := json.Unmarshal(b, &saved); err != nil {
		t.Fatal(err)
	}
	saved.KeyFingerprint = ""
	b, err = json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(files[0], b, 0600); err != nil {
		t.Fatal(err)
	}
	stop, text, bad := callNamed(t, bound, "subnet_create", args)
	if !bad || stop["status"] != "confirmation_required" || len(api.writes) != 1 {
		t.Fatalf("unverified key allowed a second create: %v %s", api.writes, text)
	}
}

func TestProjectNotice_ParallelAnswersDeliverOnce(t *testing.T) {
	r, root := noticeRegistry(t)
	openNotice(t, intent.Dir(root), intent.Intent{ProjectID: "a2", Tool: "vm_reboot", Target: "vm_id=previous", Ended: true})
	ctx := WithPendingNotice(context.Background(), new(PendingNotice))
	if got := r.notePending(ctx, `["unrelated","array"]`, nil, callResource{}); got != `["unrelated","array"]` {
		t.Fatalf("non-object response changed: %s", got)
	}
	gate := make(chan struct{})
	ready := make(chan struct{}, 2)
	answers := make(chan string, 2)
	call := r.budgeted("agent_skill", func(context.Context, map[string]any) (string, bool) {
		ready <- struct{}{}
		<-gate
		return labeledAnswer, false
	})
	for range 2 {
		go func() { answer, _ := call(ctx, nil); answers <- answer }()
	}
	<-ready
	<-ready
	close(gate)
	delivered := 0
	for range 2 {
		lines, _, _ := noticeFields(t, <-answers)
		if len(lines) == 1 && strings.Contains(lines[0], "vm_id=previous") {
			delivered++
		}
	}
	if delivered != 1 {
		t.Fatalf("parallel answers delivered %d initial notices, want one", delivered)
	}
}

func TestProjectRecords_RepeatKeepsAnotherAccountsCreate(t *testing.T) {
	api := newSubnetAPI()
	api.unlisted = true
	root := t.TempDir()
	registry := func(bound bool, account string) *Registry {
		r := subnetRegistryWaiting(t, api)
		build := r.newEngine
		r.newEngine = func(over map[string]any) (*engine.Engine, error) {
			eng, err := build(over)
			if eng != nil {
				eng.Config.ServiceAccountID = account
				eng.Config.KeyID = account + "-key"
			}
			return eng, err
		}
		r.SetStateDir(root)
		if bound {
			r.SetProjectPolicy(projectscope.New([]string{raProject}))
		}
		return r
	}
	a := map[string]any{"name": "web", "cidr": "10.10.0.0/24", "zone": "ru.AZ-1", "confirmed": true}
	first := registry(true, "creator")
	m, text, bad := callNamed(t, first, "subnet_create", a)
	if bad || m["subnet_id"] != subnetNew || len(api.writes) != 1 {
		t.Fatalf("first create was not accepted: %s", text)
	}
	files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("create receipts %v: %v", files, err)
	}
	before, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	second := registry(true, "other-account")
	for range 2 {
		m, text, bad = callNamed(t, second, "subnet_create", a)
		if !bad || m["status"] != "confirmation_required" || len(api.writes) != 1 {
			t.Fatalf("repeat from another account sent a duplicate create: %d writes, %s", len(api.writes), text)
		}
	}
	after, err := os.ReadFile(files[0])
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("other account modified the create receipt: %v", err)
	}
	if m, text, bad = callNamed(t, first, "subnet_create", a); bad || m["repeat_of"] == nil || len(api.writes) != 1 {
		t.Fatalf("creator could not resume after the other account's retry: %s", text)
	}
	plain := registry(false, "other-account")
	if m, text, bad = callNamed(t, plain, "subnet_create", a); bad || m["subnet_id"] != subnetNew || len(api.writes) != 2 {
		t.Fatalf("unrestricted caller lost its independent create: %s", text)
	}
	if m, text, bad = callNamed(t, plain, "subnet_create", a); bad || m["repeat_of"] == nil || len(api.writes) != 2 {
		t.Fatalf("unrestricted caller could not resume its own create: %s", text)
	}
}

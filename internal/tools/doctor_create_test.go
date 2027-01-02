// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestDoctorRequiresUniqueCreateName(t *testing.T) {
	const pgID = "00000000-0000-4000-8000-000000000091"
	for _, tc := range []struct{ tool, list, field, target string }{
		{"disk_create", "disk_list", "disks", ""},
		{"subnet_create", "list_subnets", "subnets", "vpc_id=vpc-1"},
		{"k8s_create", "k8s_list", "clusters", "subnet_id=net-1"},
		{"pg_db_create", "pg_databases", "databases", "cluster_id=" + pgID},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			r := New(nil)
			if !r.Wrap(tc.list, func(Handler) Handler {
				return func(_ context.Context, args map[string]any) (string, bool) {
					if tc.tool == "pg_db_create" && args["cluster_id"] != pgID {
						t.Fatalf("list arguments: %v", args)
					}
					return toJSON(map[string]any{tc.field: []map[string]string{
						{"name": "same", "id": "one"}, {"name": "other", "id": "two"}, {"name": "same", "id": "three"},
					}}), false
				}
			}) {
				t.Fatalf("missing list tool %s", tc.list)
			}
			in := intent.Intent{Tool: tc.tool, Target: tc.target, Name: "same"}
			message, settled, id := r.checkByList(context.Background(), in, "")
			if settled || id != "" || message == "" {
				t.Errorf("duplicate names: settled=%v, ID=%q, detail=%q", settled, id, message)
			}
		})
	}
}

// Run the record checks against the supplied list, with one pending intent.
func (r *Registry) checkByList(ctx context.Context, in intent.Intent, active string) (found string, settled bool, listedID string) {
	found, settled, listedID, _, _, _ = r.checkListedResourceDetail(ctx, in, active, "")
	return found, settled, listedID
}

func doctorCheckWithList(t *testing.T, r *Registry, list, reply string) DoctorCheck {
	t.Helper()
	t.Setenv(config.EnvConfigDir, t.TempDir())
	if !r.Wrap(list, func(Handler) Handler {
		return func(context.Context, map[string]any) (string, bool) { return reply, false }
	}) {
		t.Fatalf("missing list tool %s", list)
	}
	eng, err := r.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	checks, _ := r.doctorRecords(t.Context(), eng.StateDir, eng, eng.Config.ProjectID)
	for _, check := range checks {
		if check.Name == "pending operation" {
			return check
		}
	}
	t.Fatalf("no pending operation check: %+v", checks)
	return DoctorCheck{}
}

func TestDoctorRecoversBackupByNameWithSourceVMID(t *testing.T) {
	const bkID = "22222222-2222-4333-8444-555555555599"
	r, root := historyRegistry(t, false)
	dir := intent.Dir(root)
	in, err := intent.Open(dir, intent.Intent{Tool: "backup_create", Name: "daily", Target: "vm_id=source-vm"})
	if err != nil {
		t.Fatal(err)
	}
	check := doctorCheckWithList(t, r, "backup_list", `{"backups":[{"id":"`+bkID+`","name":"daily","resource_id":"source-vm","resource_type":"virtual_machine","state":"created"}]}`)
	if check.Status != CheckOK || len(intent.Pending(dir)) != 0 {
		t.Fatalf("expected the backup create record to close, got %+v", check)
	}
	j, err := history.ReadAll(history.DirOf(dir), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(j.Lines) != 1 || j.Lines[0].IntentID != in.ID || j.Lines[0].Outcome != history.Found || j.Lines[0].ResourceID != bkID {
		t.Errorf("expected the created backup ID in the journal, got %+v", j.Lines)
	}
}

func TestDoctorKeepsVMIntentWhenJournalCannotEstablishID(t *testing.T) {
	for _, tc := range []struct {
		name        string
		journalFile bool
	}{
		{name: "conflicting IDs"},
		{name: "journal is a regular file", journalFile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, root := historyRegistry(t, false)
			dir := intent.Dir(root)
			in, err := intent.Open(dir, intent.Intent{Tool: "provision", Name: "shared"})
			if err != nil {
				t.Fatal(err)
			}
			journal := history.DirOf(dir)
			const contents = "regular file"
			if tc.journalFile {
				if err := os.WriteFile(journal, []byte(contents), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				for _, id := range []string{"first-id", "second-id"} {
					if err := history.Append(journal, history.Line{Time: time.Now().UTC().Format(time.RFC3339),
						Tool: in.Tool, Name: in.Name, Kind: "VM", IntentID: in.ID, ResourceID: id, Outcome: history.Unknown}); err != nil {
						t.Fatal(err)
					}
				}
			}

			check := doctorCheckWithList(t, r, "vm_list", `{"vms":[{"name":"shared","id":"first-id"}]}`)
			if check.Status != CheckWarn {
				t.Errorf("expected a warning for the VM create, got %+v", check)
			}
			if left := intent.Pending(dir); len(left) != 1 || left[0].ID != in.ID {
				t.Errorf("expected intent %s to remain open, got %+v", in.ID, left)
			}
			if tc.journalFile {
				b, err := os.ReadFile(journal)
				if err != nil || string(b) != contents {
					t.Errorf("journal file after doctor: %q, %v", b, err)
				}
				return
			}
			j, err := history.ReadAll(journal, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(j.Lines) != 2 || j.Lines[0].Outcome != history.Unknown || j.Lines[1].Outcome != history.Unknown {
				t.Errorf("doctor changed the journal despite conflicting VM IDs: %+v", j.Lines)
			}
		})
	}
}

func TestDoctorUsesOnlyTheOriginalVMCallInTheJournal(t *testing.T) {
	r := New(nil)
	dir := intent.Dir(t.TempDir())
	in, err := intent.Open(dir, intent.Intent{Tool: "provision", Name: "shared", ProjectID: "mine", Key: &state.Maker{KeyID: "original-key"}})
	if err != nil {
		t.Fatal(err)
	}
	line := history.Line{
		Time: time.Now().UTC().Format(time.RFC3339), Outcome: history.Unknown, IntentID: in.ID,
		Tool: in.Tool, Name: in.Name, ProjectID: in.ProjectID, Key: in.Key, ResourceID: "my-id",
	}
	appendLine := func(l history.Line) {
		t.Helper()
		if err := history.Append(history.DirOf(dir), l); err != nil {
			t.Fatal(err)
		}
	}
	for _, change := range []func(*history.Line){
		func(l *history.Line) { l.ProjectID = "elsewhere" },
		func(l *history.Line) { l.IntentID = "0123456789abcdef" },
		func(l *history.Line) { l.Tool = "disk_create" },
		func(l *history.Line) { l.Outcome = history.Found },
		func(l *history.Line) { l.Key = &state.Maker{KeyID: "different-key"} },
	} {
		other := line
		change(&other)
		appendLine(other)
	}
	pending := intent.Pending(dir)
	if ids := r.doctorVMIDs(pending); len(ids) != 0 {
		t.Fatalf("unrelated journal lines selected a VM: %v", ids)
	}
	appendLine(line)
	key := pendingRecordID{in.Dir, in.ID}
	if id := r.doctorVMIDs(pending)[key]; id != line.ResourceID {
		t.Fatalf("journal ID = %q, want %q", id, line.ResourceID)
	}
	line.ResourceID = "conflicting-id"
	appendLine(line)
	if id, ok := r.doctorVMIDs(pending)[key]; !ok || id != "" {
		t.Fatalf("conflicting IDs should keep the call open: ID %q, present %v", id, ok)
	}
}

type doctorProvisionCloud struct {
	progressCloud
	api *provision.CloudRuAdapter
}

func TestAcceptedVMKeepsItsIDWhenTheJournalIsUnavailable(t *testing.T) {
	r, root := historyRegistry(t, false)
	dir := intent.Dir(root)
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), callRecordsKey{}, &callRecords{}))
	defer cancel()
	end, err := r.beginIntent(ctx, "provision", map[string]any{"name": "shared", "image_id": "boot"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(history.DirOf(dir), []byte("unavailable"), 0o600); err != nil {
		t.Fatal(err)
	}
	const id = "cccccccc-3333-4333-8333-333333333333"
	if err := New(nil).recordAcceptedVM(ctx, id); err != nil {
		t.Fatal(err)
	}
	checkTarget := func() {
		t.Helper()
		if pending := intent.Pending(dir); len(pending) != 1 || pending[0].Target != "vm_id="+id {
			t.Fatalf("expected the accepted VM ID on disk, got %+v", pending)
		}
	}
	checkTarget()
	cancel()
	end(`{"status":"error","reason":"INTERRUPTED"}`)
	checkTarget()
}

func (c *doctorProvisionCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	return c.api.CreateVM(ctx, req)
}

func TestDoctorKeepsTheVMIDReceivedBeforeProvisionWasInterrupted(t *testing.T) {
	const created = "cccccccc-3333-4333-8333-333333333333"
	const foreign = "dddddddd-4444-4444-8444-444444444444"
	api := &contractRT{kind: "200", writeBody: `[{"name":"qa-known","id":"` + created + `","state":"creating"}]`}
	cloud := &doctorProvisionCloud{
		progressCloud: progressCloud{id: created, states: []string{"creating"}},
		api:           provision.NewCloudRuAdapter(&http.Client{Transport: api}, "https://compute.example"),
	}
	cfg := provisionCfg
	cfg.ProjectID = ownProject
	r, root := fastRegistry(t, cloud, cfg)
	r.SetProjectPolicy(projectscope.New([]string{cfg.ProjectID}))
	r.SetCallBudget(MCPCallBudget)
	dir := intent.Dir(root)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var intentID string
	cloud.onPoll = func(n int) {
		switch n {
		case 1:
			// A process killed here never reaches the handler's final journal write.
			pending := intent.Pending(dir)
			if len(pending) != 1 || pending[0].Name != "qa-known" || pending[0].Surface != "mcp" {
				t.Fatalf("expected a pending MCP create during the first poll, got %+v", pending)
			}
			in := pending[0]
			intentID = in.ID
			j, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatal(err)
			}
			if in.Target != "vm_id="+created && !slices.ContainsFunc(j.Lines, func(l history.Line) bool {
				return l.IntentID == in.ID && l.ResourceID == created
			}) {
				t.Errorf("VM ID %s missing from intent %s and its journal at first poll", created, in.ID)
			}
		case 2:
			cancel()
		}
	}
	create, ok := r.Lookup("provision")
	if !ok {
		t.Fatal("missing provision tool")
	}
	text, failed := withTestApproval(create.Handler)(ctx, map[string]any{
		"name": "qa-known", "no_public_ip": true, "confirmed": true,
		"image_metadata": map[string]any{"public_key": provisionOwnerKey},
	})
	if !failed || answerReason(text) != "INTERRUPTED" || intentID == "" {
		t.Fatalf("expected provision to be interrupted while polling, got %s", text)
	}
	if reqs := api.take(); !slices.Equal(reqs, []string{"POST compute.example/api/v1.1/vms"}) {
		t.Fatalf("unexpected create requests: %v", reqs)
	}

	check := doctorCheckWithList(t, r, "vm_list", `{"vms":[{"name":"qa-known","id":"`+foreign+`"}]}`)
	if check.Status != CheckWarn || !strings.Contains(check.Detail, "no VM in the list has the recorded ID "+quoteCloud(created)) ||
		strings.Contains(check.Detail, foreign) || !slices.Contains(check.Untrusted, "detail") {
		t.Errorf("expected a warning naming the recorded ID, got %+v", check)
	}
	if pending := intent.Pending(dir); len(pending) != 1 || pending[0].ID != intentID {
		t.Errorf("expected intent %s to stay open, got %+v", intentID, pending)
	}
	j, err := history.ReadAll(history.DirOf(dir), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range j.Lines {
		if line.IntentID == intentID && line.Outcome == history.Found {
			t.Errorf("doctor closed the interrupted create: %+v", line)
		}
	}
}

func newDoctorTestRegistry(t *testing.T, root string, cfg config.Config, listTool, reply string) (*Registry, *engine.Engine) {
	t.Helper()
	var buf bytes.Buffer
	eng := &engine.Engine{
		Config:   cfg,
		Printer:  output.NewWithWriter(&buf, output.ModeText, false),
		StateDir: root,
	}
	r := New(func(map[string]any) (*engine.Engine, error) {
		return eng, nil
	})
	r.SetStateDir(root)
	if !r.Wrap(listTool, func(Handler) Handler {
		return func(context.Context, map[string]any) (string, bool) {
			return reply, false
		}
	}) {
		t.Fatalf("missing list tool %s", listTool)
	}
	return r, eng
}

func TestDoctorDiskCreateCanonicalUUIDMatching(t *testing.T) {
	const (
		projA     = "11111111-1111-4111-8111-111111111111"
		diskLower = "00000000-0000-4000-8000-0000000000ab"
		diskUpper = "00000000-0000-4000-8000-0000000000AB"
		diskOther = "00000000-0000-4000-8000-0000000000cd"
	)

	t.Run("exact and ID-less receipts with same name match UUID across case directions", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			acceptedID    string
			listedID      string
			namelessFirst bool
		}{
			{name: "exact upper listed lower", acceptedID: diskUpper, listedID: diskLower},
			{name: "exact upper listed lower nameless first", acceptedID: diskUpper, listedID: diskLower, namelessFirst: true},
			{name: "exact lower listed upper", acceptedID: diskLower, listedID: diskUpper},
			{name: "exact lower listed upper nameless first", acceptedID: diskLower, listedID: diskUpper, namelessFirst: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(config.EnvConfigDir, t.TempDir())
				root := t.TempDir()
				dir := intent.Dir(root)
				cfg := config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"}
				reply := `{"disks":[{"id":"` + tc.listedID + `","name":"alpha","state":"available"}]}`
				r, eng := newDoctorTestRegistry(t, root, cfg, "disk_list", reply)

				t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
				oldClock := clock.Now
				clock.Now = func() time.Time { return t0 }
				t.Cleanup(func() { clock.Now = oldClock })

				openExact := func(at time.Time) intent.Intent {
					rec, err := intent.Open(dir, intent.Intent{
						Tool: "disk_create", Name: "alpha", AcceptedID: tc.acceptedID, ProjectID: projA,
						Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
						PID: exitedPID(t), StartedAt: at, Sent: true, Ended: true, Counts: true,
					})
					if err != nil {
						t.Fatal(err)
					}
					return rec
				}
				openNameless := func(at time.Time) intent.Intent {
					rec, err := intent.Open(dir, intent.Intent{
						Tool: "disk_create", Name: "alpha", ProjectID: projA,
						Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
						PID: exitedPID(t), StartedAt: at, Sent: true, Ended: true, Counts: true,
					})
					if err != nil {
						t.Fatal(err)
					}
					return rec
				}

				var recExact, recNameless intent.Intent
				if tc.namelessFirst {
					recNameless = openNameless(t0)
					recExact = openExact(t0.Add(time.Second))
				} else {
					recExact = openExact(t0)
					recNameless = openNameless(t0.Add(time.Second))
				}

				checks, _ := r.doctorRecords(t.Context(), root, eng, projA)
				var okCount, warnCount int
				for _, chk := range checks {
					if chk.Name != "pending operation" {
						continue
					}
					switch chk.Status {
					case CheckOK:
						okCount++
					case CheckWarn:
						warnCount++
					}
				}
				if okCount != 1 || warnCount != 1 {
					t.Fatalf("doctor pending checks: ok=%d warn=%d, want ok=1 warn=1; checks=%+v", okCount, warnCount, checks)
				}

				left := intent.Pending(dir)
				if len(left) != 1 || left[0].ID != recNameless.ID {
					t.Fatalf("pending after doctor = %+v, want only ID-less receipt %s (closed exact %s)", left, recNameless.ID, recExact.ID)
				}

				j, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil {
					t.Fatalf("history.ReadAll: %v", err)
				}
				var foundLines []history.Line
				for _, l := range j.Lines {
					if l.Outcome == history.Found {
						foundLines = append(foundLines, l)
					}
				}
				if len(foundLines) != 1 {
					t.Fatalf("expected exactly 1 history.Found line, got %d: %+v", len(foundLines), foundLines)
				}
				if foundLines[0].IntentID != recExact.ID {
					t.Fatalf("history.Found IntentID = %s, want exact receipt %s (ID-less was %s)", foundLines[0].IntentID, recExact.ID, recNameless.ID)
				}
				if !sameResourceID(foundLines[0].ResourceID, diskLower) {
					t.Fatalf("history.Found ResourceID = %q, want canonical match for %q", foundLines[0].ResourceID, diskLower)
				}
			})
		}
	})

	t.Run("control differing UUID keeps exact receipt open without history.Found", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		root := t.TempDir()
		dir := intent.Dir(root)
		cfg := config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"}
		reply := `{"disks":[{"id":"` + diskLower + `","name":"alpha","state":"available"}]}`
		r, eng := newDoctorTestRegistry(t, root, cfg, "disk_list", reply)

		t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
		oldClock := clock.Now
		clock.Now = func() time.Time { return t0 }
		t.Cleanup(func() { clock.Now = oldClock })

		recExact, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", AcceptedID: diskOther, ProjectID: projA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		checks, _ := r.doctorRecords(t.Context(), root, eng, projA)
		for _, chk := range checks {
			if chk.Name == "pending operation" && chk.Status == CheckOK {
				t.Fatalf("differing UUID receipt must not close as OK: %+v", chk)
			}
		}
		left := intent.Pending(dir)
		if len(left) != 1 || left[0].ID != recExact.ID {
			t.Fatalf("pending = %+v, want differing-UUID receipt %s open", left, recExact.ID)
		}
		j, err := history.ReadAll(history.DirOf(dir), nil)
		if err != nil {
			t.Fatalf("history.ReadAll: %v", err)
		}
		for _, l := range j.Lines {
			if l.IntentID == recExact.ID && l.Outcome == history.Found {
				t.Fatalf("unexpected history.Found for differing UUID receipt: %+v", l)
			}
		}
	})

	t.Run("opaque non-UUID ID preserves case sensitivity", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		root := t.TempDir()
		dir := intent.Dir(root)
		cfg := config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"}
		reply := `{"disks":[{"id":"disk-alpha","name":"alpha","state":"available"}]}`
		r, eng := newDoctorTestRegistry(t, root, cfg, "disk_list", reply)

		t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
		oldClock := clock.Now
		clock.Now = func() time.Time { return t0 }
		t.Cleanup(func() { clock.Now = oldClock })

		recExact, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", AcceptedID: "Disk-Alpha", ProjectID: projA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		checks, _ := r.doctorRecords(t.Context(), root, eng, projA)
		for _, chk := range checks {
			if chk.Name == "pending operation" && chk.Status == CheckOK {
				t.Fatalf("case-differing non-UUID receipt must not close as OK: %+v", chk)
			}
		}
		left := intent.Pending(dir)
		if len(left) != 1 || left[0].ID != recExact.ID {
			t.Fatalf("pending = %+v, want non-UUID receipt %s open", left, recExact.ID)
		}
	})
}

func TestDoctorRepeatedRunsRespectPriorJournalFound(t *testing.T) {
	const (
		projA     = "11111111-1111-4111-8111-111111111111"
		projB     = "22222222-2222-4222-8222-222222222222"
		diskLower = "00000000-0000-4000-8000-0000000000ef"
		diskUpper = "00000000-0000-4000-8000-0000000000EF"
		clusterA  = "33333333-3333-4333-8333-333333333333"
		clusterB  = "44444444-4444-4444-8444-444444444444"
		npID      = "55555555-5555-4555-8555-5555555555ab"
	)

	for _, tc := range []struct {
		name       string
		acceptedID string
		listedIDs  []string // listed disk ID across consecutive doctor runs
	}{
		{
			name:       "same-case UUID across three fresh-registry doctor runs",
			acceptedID: diskLower,
			listedIDs:  []string{diskLower, diskLower, diskLower},
		},
		{
			name:       "mixed-case UUID across three fresh-registry doctor runs",
			acceptedID: diskUpper,
			listedIDs:  []string{diskLower, diskUpper, diskLower},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.EnvConfigDir, t.TempDir())
			root := t.TempDir()
			dir := intent.Dir(root)
			cfg := config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"}

			t0 := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)
			now := t0
			oldClock := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = oldClock })

			seedEng := &engine.Engine{Config: cfg}
			recExact, err := intent.Open(dir, intent.Intent{
				Tool: "disk_create", Name: "alpha", AcceptedID: tc.acceptedID, ProjectID: projA,
				Key: seedEng.Maker(), KeyFingerprint: makerFingerprint(seedEng),
				PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true, Counts: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			recNameless, err := intent.Open(dir, intent.Intent{
				Tool: "disk_create", Name: "alpha", ProjectID: projA,
				Key: seedEng.Maker(), KeyFingerprint: makerFingerprint(seedEng),
				PID: exitedPID(t), StartedAt: t0.Add(time.Second), Sent: true, Ended: true, Counts: true,
			})
			if err != nil {
				t.Fatal(err)
			}

			for runIdx, listedID := range tc.listedIDs {
				now = t0.Add(time.Duration(runIdx+1) * time.Minute)
				reply := `{"disks":[{"id":"` + listedID + `","name":"alpha","state":"available"}]}`
				r, eng := newDoctorTestRegistry(t, root, cfg, "disk_list", reply)

				checks, _ := r.doctorRecords(t.Context(), root, eng, projA)
				var okCount, warnCount int
				for _, chk := range checks {
					if chk.Name != "pending operation" {
						continue
					}
					switch chk.Status {
					case CheckOK:
						okCount++
					case CheckWarn:
						warnCount++
					}
				}
				wantOK := 0
				if runIdx == 0 {
					wantOK = 1
				}
				if okCount != wantOK || warnCount != 1 {
					t.Fatalf("run %d: pending checks ok=%d warn=%d, want ok=%d warn=1; checks=%+v", runIdx+1, okCount, warnCount, wantOK, checks)
				}

				left := intent.Pending(dir)
				if len(left) != 1 || left[0].ID != recNameless.ID {
					t.Fatalf("run %d: pending = %+v, want only ID-less receipt %s", runIdx+1, left, recNameless.ID)
				}

				j, err := history.ReadAll(history.DirOf(dir), nil)
				if err != nil {
					t.Fatalf("run %d: history.ReadAll: %v", runIdx+1, err)
				}
				var foundForA []history.Line
				for _, l := range j.Lines {
					if l.Outcome == history.Found && sameResourceID(l.ResourceID, diskLower) {
						foundForA = append(foundForA, l)
					}
				}
				if len(foundForA) != 1 || foundForA[0].IntentID != recExact.ID {
					t.Fatalf("run %d: expected exactly 1 history.Found for resource A (intent %s), got %+v", runIdx+1, recExact.ID, foundForA)
				}
			}
		})
	}

	t.Run("explicit exact-ID receipt is not restricted by prior journal Found", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		root := t.TempDir()
		dir := intent.Dir(root)
		cfg := config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"}

		t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		oldClock := clock.Now
		clock.Now = func() time.Time { return t0 }
		t.Cleanup(func() { clock.Now = oldClock })

		seedEng := &engine.Engine{Config: cfg}
		if err := history.Append(history.DirOf(dir), history.Line{
			Time: t0.Format(time.RFC3339), Tool: "disk_create", Name: "alpha",
			ProjectID: projA, Kind: "disk", ResourceID: diskLower, Outcome: history.Found,
			IntentID: "1111111111111111", Key: seedEng.Maker(), KeyFingerprint: makerFingerprint(seedEng),
		}); err != nil {
			t.Fatal(err)
		}

		recExact, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", AcceptedID: diskUpper, ProjectID: projA,
			Key: seedEng.Maker(), KeyFingerprint: makerFingerprint(seedEng),
			PID: exitedPID(t), StartedAt: t0.Add(time.Second), Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		reply := `{"disks":[{"id":"` + diskLower + `","name":"alpha","state":"available"}]}`
		r, eng := newDoctorTestRegistry(t, root, cfg, "disk_list", reply)
		checks, _ := r.doctorRecords(t.Context(), root, eng, projA)
		var okCount int
		for _, chk := range checks {
			if chk.Name == "pending operation" && chk.Status == CheckOK {
				okCount++
			}
		}
		if okCount != 1 {
			t.Fatalf("expected explicit exact-ID receipt %s to settle as OK despite prior journal Found, checks=%+v", recExact.ID, checks)
		}
		if left := intent.Pending(dir); len(left) != 0 {
			t.Fatalf("expected 0 pending receipts after settling exact-ID receipt, got %+v", left)
		}
	})

	t.Run("prior journal Found in different owner, project, parent, or resource type does not block ID-less receipt", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			priorLine func(t0 time.Time, eng *engine.Engine) history.Line
			openIn    func(t0 time.Time, eng *engine.Engine) intent.Intent
			listTool  string
			listReply string
		}{
			{
				name: "different owner",
				priorLine: func(t0 time.Time, _ *engine.Engine) history.Line {
					otherEng := &engine.Engine{Config: config.Config{ProjectID: projA, KeyID: "k-other", Secret: "s"}}
					return history.Line{
						Time: t0.Format(time.RFC3339), Tool: "disk_create", Name: "alpha",
						ProjectID: projA, Kind: "disk", ResourceID: diskLower, Outcome: history.Found,
						IntentID: "2222222222222222", Key: otherEng.Maker(), KeyFingerprint: makerFingerprint(otherEng),
					}
				},
				openIn: func(t0 time.Time, eng *engine.Engine) intent.Intent {
					return intent.Intent{
						Tool: "disk_create", Name: "alpha", ProjectID: projA,
						Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
						PID: exitedPID(t), StartedAt: t0.Add(time.Second), Sent: true, Ended: true, Counts: true,
					}
				},
				listTool:  "disk_list",
				listReply: `{"disks":[{"id":"` + diskLower + `","name":"alpha","state":"available"}]}`,
			},
			{
				name: "different project",
				priorLine: func(t0 time.Time, eng *engine.Engine) history.Line {
					return history.Line{
						Time: t0.Format(time.RFC3339), Tool: "disk_create", Name: "alpha",
						ProjectID: projB, Kind: "disk", ResourceID: diskLower, Outcome: history.Found,
						IntentID: "3333333333333333", Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
					}
				},
				openIn: func(t0 time.Time, eng *engine.Engine) intent.Intent {
					return intent.Intent{
						Tool: "disk_create", Name: "alpha", ProjectID: projA,
						Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
						PID: exitedPID(t), StartedAt: t0.Add(time.Second), Sent: true, Ended: true, Counts: true,
					}
				},
				listTool:  "disk_list",
				listReply: `{"disks":[{"id":"` + diskLower + `","name":"alpha","state":"available"}]}`,
			},
			{
				name: "different parent",
				priorLine: func(t0 time.Time, eng *engine.Engine) history.Line {
					return history.Line{
						Time: t0.Format(time.RFC3339), Tool: "k8s_add_nodepool", Name: "workers",
						Target: "cluster_id=" + clusterB, ProjectID: projA, Kind: resourceKind("k8s_add_nodepool"),
						ResourceID: npID, Outcome: history.Found,
						IntentID: "4444444444444444", Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
					}
				},
				openIn: func(t0 time.Time, eng *engine.Engine) intent.Intent {
					return intent.Intent{
						Tool: "k8s_add_nodepool", Name: "workers", Target: "cluster_id=" + clusterA, ProjectID: projA,
						Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
						PID: exitedPID(t), StartedAt: t0.Add(time.Second), Sent: true, Ended: true, Counts: true,
					}
				},
				listTool:  "k8s_nodepools",
				listReply: `{"node_pools":[{"id":"` + npID + `","name":"workers","state":"active"}]}`,
			},
			{
				name: "different resource type",
				priorLine: func(t0 time.Time, eng *engine.Engine) history.Line {
					return history.Line{
						Time: t0.Format(time.RFC3339), Tool: "subnet_create", Name: "alpha",
						ProjectID: projA, Kind: "subnet", ResourceID: "shared-opaque-id", Outcome: history.Found,
						IntentID: "5555555555555555", Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
					}
				},
				openIn: func(t0 time.Time, eng *engine.Engine) intent.Intent {
					return intent.Intent{
						Tool: "disk_create", Name: "alpha", ProjectID: projA,
						Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
						PID: exitedPID(t), StartedAt: t0.Add(time.Second), Sent: true, Ended: true, Counts: true,
					}
				},
				listTool:  "disk_list",
				listReply: `{"disks":[{"id":"shared-opaque-id","name":"alpha","state":"available"}]}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(config.EnvConfigDir, t.TempDir())
				root := t.TempDir()
				dir := intent.Dir(root)
				cfg := config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"}

				t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
				oldClock := clock.Now
				clock.Now = func() time.Time { return t0 }
				t.Cleanup(func() { clock.Now = oldClock })

				r, eng := newDoctorTestRegistry(t, root, cfg, tc.listTool, tc.listReply)
				if err := history.Append(history.DirOf(dir), tc.priorLine(t0, eng)); err != nil {
					t.Fatal(err)
				}
				if _, err := intent.Open(dir, tc.openIn(t0, eng)); err != nil {
					t.Fatal(err)
				}

				checks, _ := r.doctorRecords(t.Context(), root, eng, projA)
				var okCount int
				for _, chk := range checks {
					if chk.Name == "pending operation" && chk.Status == CheckOK {
						okCount++
					}
				}
				if okCount != 1 || len(intent.Pending(dir)) != 0 {
					t.Fatalf("expected unrelated prior Found not to block ID-less receipt: ok=%d pending=%+v checks=%+v", okCount, intent.Pending(dir), checks)
				}
			})
		}
	})

	t.Run("unreadable journal fails closed for ID-less receipt while exact-ID receipt still settles", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		root := t.TempDir()
		dir := intent.Dir(root)
		cfg := config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"}

		t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		oldClock := clock.Now
		clock.Now = func() time.Time { return t0 }
		t.Cleanup(func() { clock.Now = oldClock })

		seedEng := &engine.Engine{Config: cfg}
		recNameless, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", ProjectID: projA,
			Key: seedEng.Maker(), KeyFingerprint: makerFingerprint(seedEng),
			PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		recExact, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "beta", AcceptedID: diskUpper, ProjectID: projA,
			Key: seedEng.Maker(), KeyFingerprint: makerFingerprint(seedEng),
			PID: exitedPID(t), StartedAt: t0.Add(time.Second), Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Corrupt journal file with a broken line in the same project so history.ReadSelected reports Skipped > 0.
		if err := os.MkdirAll(history.DirOf(dir), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(history.FileOf(history.DirOf(dir), t0), []byte(`{"project_id":"`+projA+`","bad":`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		reply := `{"disks":[{"id":"00000000-0000-4000-8000-000000000099","name":"alpha","state":"available"},{"id":"` + diskLower + `","name":"beta","state":"available"}]}`
		r, eng := newDoctorTestRegistry(t, root, cfg, "disk_list", reply)
		checks, _ := r.doctorRecords(t.Context(), root, eng, projA)
		var okCount, warnCount int
		for _, chk := range checks {
			if chk.Name != "pending operation" {
				continue
			}
			switch chk.Status {
			case CheckOK:
				okCount++
			case CheckWarn:
				warnCount++
			}
		}
		if okCount != 1 || warnCount != 1 {
			t.Fatalf("corrupt journal: ok=%d warn=%d, want ok=1 (exact %s) warn=1 (ID-less %s); checks=%+v", okCount, warnCount, recExact.ID, recNameless.ID, checks)
		}
		left := intent.Pending(dir)
		if len(left) != 1 || left[0].ID != recNameless.ID {
			t.Fatalf("pending = %+v, want only ID-less %s open", left, recNameless.ID)
		}
	})

	t.Run("multi-dir corrupt config journal fails closed for workspace ID-less receipt", func(t *testing.T) {
		cfgDir := t.TempDir()
		t.Setenv(config.EnvConfigDir, cfgDir)
		root := t.TempDir()
		dir := intent.Dir(root)
		cfg := config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"}

		t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		oldClock := clock.Now
		clock.Now = func() time.Time { return t0 }
		t.Cleanup(func() { clock.Now = oldClock })

		seedEng := &engine.Engine{Config: cfg}
		recNameless, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", ProjectID: projA,
			Key: seedEng.Maker(), KeyFingerprint: makerFingerprint(seedEng),
			PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Corrupt the config dir's journal while the workspace journal is clean.
		cfgHistoryDir := history.DirOf(intent.ConfigDir())
		if err := os.MkdirAll(cfgHistoryDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(history.FileOf(cfgHistoryDir, t0), []byte(`{"project_id":"`+projA+`","bad":`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		reply := `{"disks":[{"id":"` + diskLower + `","name":"alpha","state":"available"}]}`
		r, eng := newDoctorTestRegistry(t, root, cfg, "disk_list", reply)
		checks, _ := r.doctorRecords(t.Context(), root, eng, projA)
		left := intent.Pending(dir)
		if len(left) != 1 || left[0].ID != recNameless.ID {
			t.Fatalf("expected workspace ID-less receipt %s to stay open when config journal is corrupt: pending=%+v checks=%+v", recNameless.ID, left, checks)
		}
	})

	t.Run("durable Found write failure keeps receipt open until recovery then preserves ID-less separation", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0400 is writable by root")
		}
		t.Setenv(config.EnvConfigDir, t.TempDir())
		root := t.TempDir()
		dir := intent.Dir(root)
		cfg := config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"}

		t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		oldClock := clock.Now
		clock.Now = func() time.Time { return t0 }
		t.Cleanup(func() { clock.Now = oldClock })

		seedEng := &engine.Engine{Config: cfg}
		recExact, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", AcceptedID: diskLower, ProjectID: projA,
			Key: seedEng.Maker(), KeyFingerprint: makerFingerprint(seedEng),
			PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		recNameless, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", ProjectID: projA,
			Key: seedEng.Maker(), KeyFingerprint: makerFingerprint(seedEng),
			PID: exitedPID(t), StartedAt: t0.Add(time.Second), Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Create a readable but read-only journal file so ReadSelected succeeds while Append fails.
		hDir := history.DirOf(dir)
		if err := os.MkdirAll(hDir, 0o700); err != nil {
			t.Fatal(err)
		}
		hFile := history.FileOf(hDir, t0)
		if err := os.WriteFile(hFile, nil, 0o400); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(hFile, 0o600) })

		reply := `{"disks":[{"id":"` + diskLower + `","name":"alpha","state":"available"}]}`
		r1, eng1 := newDoctorTestRegistry(t, root, cfg, "disk_list", reply)
		checks1, _ := r1.doctorRecords(t.Context(), root, eng1, projA)
		left1 := intent.Pending(dir)
		if len(left1) != 2 {
			t.Fatalf("both receipts must remain open when appending Found fails: pending=%+v checks=%+v", left1, checks1)
		}

		// Restore write permission: next doctor closes recExact into Found and keeps recNameless open.
		if err := os.Chmod(hFile, 0o600); err != nil {
			t.Fatal(err)
		}
		r2, eng2 := newDoctorTestRegistry(t, root, cfg, "disk_list", reply)
		checks2, _ := r2.doctorRecords(t.Context(), root, eng2, projA)
		left2 := intent.Pending(dir)
		if len(left2) != 1 || left2[0].ID != recNameless.ID {
			t.Fatalf("after recovery: expected only ID-less %s open (closed exact %s), got pending=%+v checks=%+v", recNameless.ID, recExact.ID, left2, checks2)
		}
	})

	t.Run("prior Found with same IntentID after failed unlink allows retry close while blocking second ID-less receipt", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		root := t.TempDir()
		dir := intent.Dir(root)
		cfg := config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"}

		t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		oldClock := clock.Now
		clock.Now = func() time.Time { return t0 }
		t.Cleanup(func() { clock.Now = oldClock })

		seedEng := &engine.Engine{Config: cfg}
		recFirst, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", ProjectID: projA,
			Key: seedEng.Maker(), KeyFingerprint: makerFingerprint(seedEng),
			PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Simulate previous doctor run that wrote Found for recFirst.ID before unlink failed.
		if err := history.Append(history.DirOf(dir), history.Line{
			Time: t0.Format(time.RFC3339), Tool: "disk_create", Name: "alpha",
			ProjectID: projA, Kind: "disk", ResourceID: diskUpper, Outcome: history.Found,
			IntentID: recFirst.ID, Key: seedEng.Maker(), KeyFingerprint: makerFingerprint(seedEng),
		}); err != nil {
			t.Fatal(err)
		}

		reply := `{"disks":[{"id":"` + diskLower + `","name":"alpha","state":"available"}]}`
		r1, eng1 := newDoctorTestRegistry(t, root, cfg, "disk_list", reply)
		checks1, _ := r1.doctorRecords(t.Context(), root, eng1, projA)
		if left := intent.Pending(dir); len(left) != 0 {
			t.Fatalf("own IntentID must not block closing %s on retry: pending=%+v checks=%+v", recFirst.ID, left, checks1)
		}

		// Now open a second ID-less receipt with the same name: it has a different IntentID,
		// so the journal Found line for recFirst.ID MUST keep it open.
		recSecond, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", ProjectID: projA,
			Key: seedEng.Maker(), KeyFingerprint: makerFingerprint(seedEng),
			PID: exitedPID(t), StartedAt: t0.Add(time.Minute), Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		r2, eng2 := newDoctorTestRegistry(t, root, cfg, "disk_list", reply)
		checks2, _ := r2.doctorRecords(t.Context(), root, eng2, projA)
		if left := intent.Pending(dir); len(left) != 1 || left[0].ID != recSecond.ID {
			t.Fatalf("second ID-less receipt %s must remain open: pending=%+v checks=%+v", recSecond.ID, left, checks2)
		}
	})

	t.Run("incomplete disk_list matrix keeps ID-less receipt open in doctor while complete list settles it", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			page1       string
			page2       string
			page2Code   int
			wantSettled bool
		}{
			{
				name:        "missing_total",
				page1:       `{"items":[{"id":"` + diskLower + `","name":"alpha","state":"available"}]}`,
				wantSettled: false,
			},
			{
				name:        "null_items",
				page1:       `{"items":null,"total":0}`,
				wantSettled: false,
			},
			{
				name:        "corrupt_row",
				page1:       `{"items":[{"id":"` + diskLower + `","name":"alpha","state":"available"},null],"total":2}`,
				wantSettled: false,
			},
			{
				name:        "second_same_name_on_unavailable_page",
				page1:       `{"items":[{"id":"` + diskLower + `","name":"alpha","state":"available"}],"total":2}`,
				page2:       `{"message":"unavailable"}`,
				page2Code:   http.StatusServiceUnavailable,
				wantSettled: false,
			},
			{
				name:        "complete_list_settles",
				page1:       `{"items":[{"id":"` + diskLower + `","name":"alpha","state":"available"}],"total":1}`,
				wantSettled: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(config.EnvConfigDir, t.TempDir())
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if r.Method == http.MethodGet && r.URL.Path == "/api/v1/disks" {
						if r.URL.Query().Get("offset") != "" && tc.page2 != "" {
							w.WriteHeader(tc.page2Code)
							_, _ = w.Write([]byte(tc.page2))
							return
						}
						_, _ = w.Write([]byte(tc.page1))
						return
					}
					http.NotFound(w, r)
				}))
				defer srv.Close()

				root := t.TempDir()
				dir := intent.Dir(root)
				cfg := config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"}
				adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
				eng := &engine.Engine{
					Config:   cfg,
					Auth:     staticToken{},
					Cloud:    adapter,
					Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
					StateDir: root,
				}
				r := New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
				r.SetStateDir(root)

				t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
				rec, err := intent.Open(dir, intent.Intent{
					Tool: "disk_create", Name: "alpha", ProjectID: projA,
					Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
					PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true, Counts: true,
				})
				if err != nil {
					t.Fatal(err)
				}

				checks, _ := r.doctorRecords(t.Context(), root, eng, projA)
				left := intent.Pending(dir)
				if tc.wantSettled {
					if len(left) != 0 {
						t.Fatalf("complete list should settle receipt %s: pending=%+v checks=%+v", rec.ID, left, checks)
					}
				} else if len(left) != 1 || left[0].ID != rec.ID {
					t.Fatalf("incomplete list (%s) must keep receipt %s open: pending=%+v checks=%+v", tc.name, rec.ID, left, checks)
				}
			})
		}
	})
}

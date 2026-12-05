// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestDoctorRequiresUniqueCreateName(t *testing.T) {
	for _, tc := range []struct{ tool, list, field, target string }{
		{"disk_create", "disk_list", "disks", ""},
		{"subnet_create", "list_subnets", "subnets", "vpc_id=vpc-1"},
		{"k8s_create", "k8s_list", "clusters", "subnet_id=net-1"},
		{"pg_db_create", "pg_databases", "databases", "cluster_id=pg-1"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			r := New(nil)
			if !r.Wrap(tc.list, func(Handler) Handler {
				return func(_ context.Context, args map[string]any) (string, bool) {
					if tc.tool == "pg_db_create" && args["cluster_id"] != "pg-1" {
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
	checks := r.doctorRecords(t.Context(), eng.StateDir, eng, eng.Config.ProjectID)
	for _, check := range checks {
		if check.Name == "pending operation" {
			return check
		}
	}
	t.Fatalf("no pending operation check: %+v", checks)
	return DoctorCheck{}
}

func TestDoctorRecoversBackupByNameWithSourceVMID(t *testing.T) {
	r, root := historyRegistry(t, false)
	dir := intent.Dir(root)
	in, err := intent.Open(dir, intent.Intent{Tool: "backup_create", Name: "daily", Target: "vm_id=source-vm"})
	if err != nil {
		t.Fatal(err)
	}
	check := doctorCheckWithList(t, r, "backup_list", `{"backups":[{"id":"backup-id","name":"daily"}]}`)
	if check.Status != CheckOK || len(intent.Pending(dir)) != 0 {
		t.Fatalf("expected the backup create record to close, got %+v", check)
	}
	j, err := history.ReadAll(history.DirOf(dir), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(j.Lines) != 1 || j.Lines[0].IntentID != in.ID || j.Lines[0].Outcome != history.Found || j.Lines[0].ResourceID != "backup-id" {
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

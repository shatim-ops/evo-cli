// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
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
	found, settled, listedID, _, _ = r.checkListedResourceDetail(ctx, in, active, "")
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
	if err := recordAcceptedVM(ctx, id); err != nil {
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
	text, failed := create.Handler(ctx, map[string]any{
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

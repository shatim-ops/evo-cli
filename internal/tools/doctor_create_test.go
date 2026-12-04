// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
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

func TestDoctorUsesOnlyTheOriginalVMCallInTheJournal(t *testing.T) {
	r := New(nil)
	dir := intent.Dir(t.TempDir())
	in, err := intent.Open(dir, intent.Intent{Tool: "provision", Name: "shared", ProjectID: "mine"})
	if err != nil {
		t.Fatal(err)
	}
	line := history.Line{
		Time: time.Now().UTC().Format(time.RFC3339), Outcome: history.Unknown, IntentID: in.ID,
		Tool: in.Tool, Name: in.Name, ProjectID: in.ProjectID, ResourceID: "my-id",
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

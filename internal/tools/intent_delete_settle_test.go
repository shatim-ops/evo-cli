// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func exitedPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

// A successful delete settles an earlier cut create of the same target via
// Decl.Created.delete and leaves open records of other targets untouched.
func TestSettleCreatedByDelete_SameAndOtherTarget(t *testing.T) {
	const (
		vmMine   = "00000000-0000-4000-8000-000000000101"
		vmOther  = "00000000-0000-4000-8000-000000000102"
		diskMine = "00000000-0000-4000-8000-000000000201"
		diskOth  = "00000000-0000-4000-8000-000000000202"
	)
	for _, tc := range []struct {
		name       string
		createTool string
		deleteTool string
		createArgs map[string]any
		createCut  string
		otherArgs  map[string]any
		otherCut   string
		deleteArgs map[string]any
		deleteOut  string
		wantID     string
	}{
		{
			name:       "deploy settled by destroy",
			createTool: "deploy",
			deleteTool: "destroy",
			createArgs: map[string]any{"confirmed": true},
			createCut:  `{"status":"error","reason":"INTERRUPTED","vm_id":"` + vmMine + `"}`,
			otherArgs:  map[string]any{"confirmed": true},
			otherCut:   `{"status":"error","reason":"INTERRUPTED","vm_id":"` + vmOther + `"}`,
			deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
			deleteOut:  `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			wantID:     vmMine,
		},
		{
			name:       "disk_create settled by disk_delete",
			createTool: "disk_create",
			deleteTool: "disk_delete",
			createArgs: map[string]any{"name": "data-1", "size_gb": 10, "confirmed": true},
			createCut:  `{"status":"error","reason":"API_UNREACHABLE","disk":{"id":"` + diskMine + `"}}`,
			otherArgs:  map[string]any{"name": "data-2", "size_gb": 10, "confirmed": true},
			otherCut:   `{"status":"error","reason":"API_UNREACHABLE","disk":{"id":"` + diskOth + `"}}`,
			deleteArgs: map[string]any{"disk_id": diskMine, "confirmed": true},
			deleteOut:  `{"status":"deleted","disk_id":"` + diskMine + `"}`,
			wantID:     diskMine,
		},
		{
			name:       "ca_deploy settled by ca_delete",
			createTool: "ca_deploy",
			deleteTool: "ca_delete",
			createArgs: map[string]any{"name": "app-1", "image": "nginx:1", "confirmed": true},
			createCut:  `{"status":"error","reason":"API_UNREACHABLE"}`,
			otherArgs:  map[string]any{"name": "app-2", "image": "nginx:1", "confirmed": true},
			otherCut:   `{"status":"error","reason":"API_UNREACHABLE"}`,
			deleteArgs: map[string]any{"name": "app-1", "confirmed": true},
			deleteOut:  `{"status":"deleted","name":"app-1"}`,
			wantID:     "app-1",
		},
		{
			name:       "pg_db_create settled by pg_db_delete only in same cluster",
			createTool: "pg_db_create",
			deleteTool: "pg_db_delete",
			createArgs: map[string]any{"cluster_id": "pg-1", "name": "appdb", "confirmed": true},
			createCut:  `{"status":"error","reason":"API_UNREACHABLE"}`,
			otherArgs:  map[string]any{"cluster_id": "pg-2", "name": "appdb", "confirmed": true},
			otherCut:   `{"status":"error","reason":"API_UNREACHABLE"}`,
			deleteArgs: map[string]any{"cluster_id": "pg-1", "name": "appdb", "confirmed": true},
			deleteOut:  `{"status":"deleted","database":"appdb"}`,
			wantID:     "appdb",
		},
		{
			name:       "s3_put settled by s3_rm only in same bucket",
			createTool: "s3_put",
			deleteTool: "s3_rm",
			createArgs: map[string]any{"bucket": "bucket-a", "key": "sample.txt", "content": "hello", "confirmed": true},
			createCut:  `{"status":"error","reason":"API_UNREACHABLE"}`,
			otherArgs:  map[string]any{"bucket": "bucket-b", "key": "sample.txt", "content": "world", "confirmed": true},
			otherCut:   `{"status":"error","reason":"API_UNREACHABLE"}`,
			deleteArgs: map[string]any{"bucket": "bucket-a", "key": "sample.txt", "confirmed": true},
			deleteOut:  `{"status":"deleted","bucket":"bucket-a","key":"sample.txt"}`,
			wantID:     "sample.txt",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{
				ProjectID: "p", KeyID: "k-1", Secret: "s",
				S3: config.S3Config{Endpoint: "https://s3.cloud.ru", AccessKey: "s3-ak-1", SecretKey: "s3-sk-1"},
			}
			r, root := targetRegistryWith(t, &goneCloud{}, cfg)
			dir := intent.Dir(root)

			t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
			now := t0
			oldClock := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = oldClock })

			createTool, _ := r.Lookup(tc.createTool)
			deleteTool, _ := r.Lookup(tc.deleteTool)

			runCut := func(args map[string]any, reply string) string {
				t.Helper()
				before := make(map[string]bool)
				for _, in := range intent.Pending(dir) {
					before[in.ID] = true
				}
				h := r.intended(createTool, func(ctx context.Context, _ map[string]any) (string, bool) {
					_ = httpretry.NoteWrite(ctx)
					return reply, true
				})
				h(context.Background(), args)
				for _, in := range intent.Pending(dir) {
					if !before[in.ID] {
						return in.ID
					}
				}
				t.Fatalf("cut %s left no pending intent", tc.createTool)
				return ""
			}

			mineID := runCut(tc.createArgs, tc.createCut)
			now = now.Add(time.Second)
			otherID := runCut(tc.otherArgs, tc.otherCut)
			if len(intent.Pending(dir)) != 2 {
				t.Fatalf("expected 2 open intents before delete, got %+v", intent.Pending(dir))
			}

			now = now.Add(time.Minute)
			del := r.intended(deleteTool, func(ctx context.Context, _ map[string]any) (string, bool) {
				_ = httpretry.NoteWrite(ctx)
				return tc.deleteOut, false
			})
			if text, failed := del(context.Background(), tc.deleteArgs); failed {
				t.Fatalf("delete failed: %s", text)
			}

			left := intent.Pending(dir)
			if len(left) != 1 || left[0].ID != otherID {
				t.Fatalf("pending after delete = %+v, want only other target %s (closed %s)", left, otherID, mineID)
			}
			lines, _ := historyOf(t, root)
			closedInJournal := slices.ContainsFunc(lines, func(l history.Line) bool {
				return l.IntentID == mineID && l.Outcome == history.Deleted && l.ResourceID == tc.wantID
			})
			if !closedInJournal {
				t.Errorf("journal has no deleted line for closed intent %s (resource %s): %+v", mineID, tc.wantID, lines)
			}
		})
	}
}

// A cut provision whose VM ID was recorded only in the journal (or in Target
// via recordAcceptedVM fallback) is also closed when destroy deletes that VM.
func TestSettleCreatedByDelete_ProvisionRecordedVMID(t *testing.T) {
	const (
		vmMine  = "00000000-0000-4000-8000-000000000301"
		vmOther = "00000000-0000-4000-8000-000000000302"
	)
	for _, viaJournal := range []bool{true, false} {
		name := "via_target"
		if viaJournal {
			name = "via_journal"
		}
		t.Run(name, func(t *testing.T) {
			cfg := config.Config{
				ProjectID: "p", KeyID: "k-1", Secret: "s",
				S3: config.S3Config{Endpoint: "https://s3.cloud.ru", AccessKey: "s3-ak-1", SecretKey: "s3-sk-1"},
			}
			r, root := targetRegistryWith(t, &goneCloud{}, cfg)
			dir := intent.Dir(root)
			t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
			now := t0
			oldClock := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = oldClock })

			eng, _ := r.newEngine(nil)
			inMine := intent.Intent{
				Tool: "provision", Name: "web-1", ProjectID: "p", Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
				PID: exitedPID(t), StartedAt: t0, Ended: true, Sent: true,
			}
			if !viaJournal {
				inMine.Target = "vm_id=" + vmMine
			}
			recMine, err := intent.Open(dir, inMine)
			if err != nil {
				t.Fatal(err)
			}
			if viaJournal {
				if err := history.Append(history.DirOf(dir), history.Line{
					Time: t0.Format(time.RFC3339), Tool: "provision", Name: "web-1",
					ProjectID: "p", Key: eng.Maker(), IntentID: recMine.ID,
					Kind: "VM", Outcome: history.Unknown, ResourceID: vmMine,
				}); err != nil {
					t.Fatal(err)
				}
			}
			recOther, err := intent.Open(dir, intent.Intent{
				Tool: "provision", Name: "web-2", Target: "vm_id=" + vmOther,
				ProjectID: "p", Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng), PID: exitedPID(t), StartedAt: t0, Ended: true, Sent: true,
			})
			if err != nil {
				t.Fatal(err)
			}

			now = now.Add(time.Minute)
			destroyTool, _ := r.Lookup("destroy")
			del := r.intended(destroyTool, func(ctx context.Context, _ map[string]any) (string, bool) {
				_ = httpretry.NoteWrite(ctx)
				return `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`, false
			})
			if text, failed := del(context.Background(), map[string]any{"vm_id": vmMine, "confirmed": true}); failed {
				t.Fatalf("destroy failed: %s", text)
			}
			left := intent.Pending(dir)
			if len(left) != 1 || left[0].ID != recOther.ID {
				t.Fatalf("pending = %+v, want only %s", left, recOther.ID)
			}
		})
	}
}

// Verify every safety condition for closing cut creates on delete:
// already_deleted, partial/pending cleanup, release_ip=false, deleting,
// different key or project, later start, in-flight, held, missing target ID,
// and project-bound isolation.
func TestSettleCreatedByDelete_SafetyConditions(t *testing.T) {
	const vmMine = "00000000-0000-4000-8000-000000000401"
	t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	dead := exitedPID(t)

	for _, tc := range []struct {
		name         string
		projectBound bool
		cfgProject   string
		deleteKeyID  string
		mutateCreate func(*intent.Intent)
		deleteArgs   map[string]any
		deleteOut    string
		wantClosed   bool
	}{
		{
			name:       "confirmed delete closes matching create",
			deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
			deleteOut:  `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			wantClosed: true,
		},
		{
			name:       "already_deleted keeps open create",
			deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
			deleteOut:  `{"status":"already_deleted","deleted_vm":"` + vmMine + `"}`,
			wantClosed: false,
		},
		{
			name:       "cleanup_pending keeps open create",
			deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
			deleteOut:  `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":true}`,
			wantClosed: false,
		},
		{
			name:       "partial destroy keeps open create",
			deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
			deleteOut:  `{"status":"partial","vm_id":"` + vmMine + `","reason":"API_ERROR"}`,
			wantClosed: false,
		},
		{
			name:       "release_ip false keeps open create",
			deleteArgs: map[string]any{"vm_id": vmMine, "release_ip": false, "confirmed": true},
			deleteOut:  `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			wantClosed: false,
		},
		{
			name:       "deleting in progress keeps open create",
			deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
			deleteOut:  `{"status":"deleting","vm_id":"` + vmMine + `"}`,
			wantClosed: false,
		},
		{
			name: "different key keeps open create",
			mutateCreate: func(in *intent.Intent) {
				in.Key = &state.Maker{ServiceAccountID: "sa-other", KeyID: "ot****99"}
			},
			deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
			deleteOut:  `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			wantClosed: false,
		},
		{
			name:        "normal CLI different key with same display mask keeps open create",
			deleteKeyID: "same-OTHER-aaaa",
			deleteArgs:  map[string]any{"vm_id": vmMine, "confirmed": true},
			deleteOut:   `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			wantClosed:  false,
		},
		{
			name: "normal CLI unproven maker without fingerprint or SA keeps open create",
			mutateCreate: func(in *intent.Intent) {
				in.KeyFingerprint = ""
			},
			deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
			deleteOut:  `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			wantClosed: false,
		},
		{
			name: "different project keeps open create",
			mutateCreate: func(in *intent.Intent) {
				in.ProjectID = "other-project"
			},
			deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
			deleteOut:  `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			wantClosed: false,
		},
		{
			name: "empty project on create keeps open create",
			mutateCreate: func(in *intent.Intent) {
				in.ProjectID = ""
			},
			deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
			deleteOut:  `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			wantClosed: false,
		},
		{
			name:       "empty project on both create and delete keeps open create",
			cfgProject: "-",
			mutateCreate: func(in *intent.Intent) {
				in.ProjectID = ""
			},
			deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
			deleteOut:  `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			wantClosed: false,
		},
		{
			name: "later create keeps open create",
			mutateCreate: func(in *intent.Intent) {
				in.StartedAt = t0.Add(5 * time.Minute)
			},
			deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
			deleteOut:  `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			wantClosed: false,
		},
		{
			name: "in-flight create keeps open create",
			mutateCreate: func(in *intent.Intent) {
				in.PID = os.Getpid()
				in.Ended = false
			},
			deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
			deleteOut:  `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			wantClosed: false,
		},
		{
			name: "held create keeps open create",
			mutateCreate: func(in *intent.Intent) {
				in.Held = true
			},
			deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
			deleteOut:  `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			wantClosed: false,
		},
		{
			name: "nameless create with no recorded ID keeps open create",
			mutateCreate: func(in *intent.Intent) {
				in.AcceptedID = ""
				in.Target = ""
			},
			deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
			deleteOut:  `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			wantClosed: false,
		},
		{
			name:         "projectBound same key and project closes create",
			projectBound: true,
			deleteArgs:   map[string]any{"vm_id": vmMine, "confirmed": true},
			deleteOut:    `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			wantClosed:   true,
		},
		{
			name:         "projectBound different key fingerprint with same display mask keeps create",
			projectBound: true,
			mutateCreate: func(in *intent.Intent) {
				in.KeyFingerprint = "other-fingerprint"
			},
			deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
			deleteOut:  `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			wantClosed: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := ownProject
			if tc.cfgProject == "-" {
				project = ""
			}
			createCfg := config.Config{ProjectID: project, KeyID: "same-display-aaaa", Secret: "s"}
			deleteCfg := createCfg
			if tc.deleteKeyID != "" {
				deleteCfg.KeyID = tc.deleteKeyID
			}
			r, root := targetRegistryWith(t, &goneCloud{}, deleteCfg)
			if tc.projectBound {
				r.SetProjectPolicy(projectscope.New([]string{ownProject}))
			}
			dir := intent.Dir(root)

			now := t0
			oldClock := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = oldClock })

			createEng := &engine.Engine{Config: createCfg}
			in := intent.Intent{
				Tool:           "deploy",
				ProjectID:      project,
				Key:            createEng.Maker(),
				KeyFingerprint: makerFingerprint(createEng),
				AcceptedID:     vmMine,
				PID:            dead,
				StartedAt:      t0,
				Ended:          true,
				Sent:           true,
			}
			if tc.mutateCreate != nil {
				tc.mutateCreate(&in)
			}
			opened, err := intent.Open(dir, in)
			if err != nil {
				t.Fatal(err)
			}
			if opened.OpenedHere() {
				t.Cleanup(func() { intent.Close(opened, history.Outcome{Result: history.Unknown}) })
			}

			now = t0.Add(time.Minute)
			destroyTool, _ := r.Lookup("destroy")
			ctx := context.Background()
			if tc.projectBound {
				ctx = withCallProject(ctx, ownProject)
			}
			del := r.intended(destroyTool, func(ctx context.Context, _ map[string]any) (string, bool) {
				_ = httpretry.NoteWrite(ctx)
				return tc.deleteOut, false
			})
			del(ctx, tc.deleteArgs)

			closed := !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == opened.ID })
			if closed != tc.wantClosed {
				t.Errorf("closed = %v, want %v; pending = %+v", closed, tc.wantClosed, intent.Pending(dir))
			}
		})
	}
}

// Simulate an interrupted deploy, a successful retry, and destroy: verify that
// the warning for the closed call disappears on both CLI PendingNotes and MCP
// pending_operations, while an open record for another target stays visible.
func TestDeploy_InterruptedRetryAndDestroyClearsWarning(t *testing.T) {
	const (
		vmMine  = "00000000-0000-4000-8000-000000000501"
		vmOther = "00000000-0000-4000-8000-000000000502"
	)
	for _, tc := range []struct {
		name      string
		retryArgs map[string]any
		closedAt  string // "retry" or "destroy"
	}{
		{
			name:      "same-args retry settles then destroy keeps clean",
			retryArgs: map[string]any{"confirmed": true},
			closedAt:  "retry",
		},
		{
			name:      "different-args retry keeps intent until destroy settles it",
			retryArgs: map[string]any{"force": true, "confirmed": true},
			closedAt:  "destroy",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.EnvConfigDir, t.TempDir())
			cfg := config.Config{
				ProjectID: "p", KeyID: "k-1", Secret: "s",
				S3: config.S3Config{Endpoint: "https://s3.cloud.ru", AccessKey: "s3-ak-1", SecretKey: "s3-sk-1"},
			}
			r, root := targetRegistryWith(t, &goneCloud{}, cfg)
			dir := intent.Dir(root)

			t0 := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
			now := t0
			oldClock := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = oldClock })

			eng, _ := r.newEngine(nil)
			// Pre-existing open record for another target that must not be closed.
			otherDeploy, err := intent.Open(dir, intent.Intent{
				Tool: "deploy", ProjectID: "p", Key: eng.Maker(), AcceptedID: vmOther,
				PID: exitedPID(t), StartedAt: t0, Ended: true, Sent: true, Canon: r.canonArgs("deploy", map[string]any{}),
			})
			if err != nil {
				t.Fatal(err)
			}
			otherDisk, err := intent.Open(dir, intent.Intent{
				Tool: "disk_create", Name: "keep-disk", ProjectID: "p", Key: eng.Maker(),
				PID: exitedPID(t), StartedAt: t0, Ended: true, Sent: true, Canon: r.canonArgs("disk_create", map[string]any{"name": "keep-disk"}),
			})
			if err != nil {
				t.Fatal(err)
			}

			// Step 1: interrupted deploy leaves an open intent for vmMine.
			now = now.Add(time.Minute)
			deployTool, _ := r.Lookup("deploy")
			ctxCut, cancel := context.WithCancel(context.Background())
			r.intended(deployTool, func(ctx context.Context, _ map[string]any) (string, bool) {
				_ = httpretry.NoteWrite(ctx)
				cancel()
				return `{"status":"error","reason":"INTERRUPTED","vm_id":"` + vmMine + `"}`, true
			})(ctxCut, map[string]any{"confirmed": true})

			notesBefore := strings.Join(r.PendingNotes(root), "\n")
			if !strings.Contains(notesBefore, vmMine) || !strings.Contains(notesBefore, vmOther) || !strings.Contains(notesBefore, "keep-disk") {
				t.Fatalf("warnings after interrupted deploy missing expected records:\n%s", notesBefore)
			}

			// Step 2: successful retry of deploy for vmMine.
			now = now.Add(time.Minute)
			text, failed := r.intended(deployTool, func(ctx context.Context, _ map[string]any) (string, bool) {
				_ = httpretry.NoteWrite(ctx)
				return `{"status":"ok","deploy_action":"updated","vm_id":"` + vmMine + `"}`, false
			})(context.Background(), tc.retryArgs)
			if failed {
				t.Fatalf("deploy retry failed: %s", text)
			}
			notesAfterRetry := strings.Join(r.PendingNotes(root), "\n")
			if tc.closedAt == "retry" && strings.Contains(notesAfterRetry, vmMine) {
				t.Fatalf("same-args deploy retry did not clear warning for %s:\n%s", vmMine, notesAfterRetry)
			}
			if tc.closedAt == "destroy" && !strings.Contains(notesAfterRetry, vmMine) {
				t.Fatalf("different-args deploy retry closed %s before destroy:\n%s", vmMine, notesAfterRetry)
			}

			// Step 3: destroy deletes vmMine.
			now = now.Add(time.Minute)
			destroyTool, _ := r.Lookup("destroy")
			text, failed = r.intended(destroyTool, func(ctx context.Context, _ map[string]any) (string, bool) {
				_ = httpretry.NoteWrite(ctx)
				return `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`, false
			})(context.Background(), map[string]any{"vm_id": vmMine, "confirmed": true})
			if failed {
				t.Fatalf("destroy failed: %s", text)
			}

			// Step 4: verify the warning for vmMine disappeared while other targets remain.
			left := intent.Pending(dir)
			if len(left) != 2 {
				t.Fatalf("pending after destroy = %+v, want 2 records for other targets", left)
			}
			leftIDs := []string{left[0].ID, left[1].ID}
			if !slices.Contains(leftIDs, otherDeploy.ID) || !slices.Contains(leftIDs, otherDisk.ID) {
				t.Fatalf("wrong records remained open: %v, want %s and %s", leftIDs, otherDeploy.ID, otherDisk.ID)
			}

			// CLI surface: PendingNotes.
			notesAfter := r.PendingNotes(root)
			joined := strings.Join(notesAfter, "\n")
			if strings.Contains(joined, vmMine) {
				t.Errorf("CLI PendingNotes still warns about closed %s:\n%s", vmMine, joined)
			}
			if !strings.Contains(joined, vmOther) || !strings.Contains(joined, "keep-disk") {
				t.Errorf("CLI PendingNotes lost open records of other targets:\n%s", joined)
			}

			// MCP surface: fresh session first response carries pending_operations.
			fresh := New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
			fresh.SetStateDir(root)
			answer, _ := fresh.handlers["vm_list"](context.Background(), map[string]any{})
			var payload struct {
				Pending []string `json:"pending_operations"`
			}
			if err := json.Unmarshal([]byte(answer), &payload); err != nil {
				t.Fatalf("decode MCP answer: %v\n%s", err, answer)
			}
			mcpNotes := strings.Join(payload.Pending, "\n")
			if strings.Contains(mcpNotes, vmMine) {
				t.Errorf("MCP pending_operations still warns about closed %s:\n%s", vmMine, mcpNotes)
			}
			if !strings.Contains(mcpNotes, vmOther) || !strings.Contains(mcpNotes, "keep-disk") {
				t.Errorf("MCP pending_operations lost open records of other targets:\n%s", mcpNotes)
			}
		})
	}
}

// Regression tests for nameless deploy settling:
//   - a legacy deploy record with empty AcceptedID whose VM A ID is only in
//     the journal (or completely unknown) must stay open when a later deploy
//     succeeds for VM B;
//   - a legacy deploy record whose journal uniquely proves VM A may settle on
//     a successful deploy of VM A;
//   - a failed deploy (e.g. COMPOSE_FAILED with vm_id, classified as Unknown)
//     must NOT settle an earlier open deploy of the same VM.
func TestDeploy_LegacyAndFailedSettleSafety(t *testing.T) {
	const (
		vmA = "00000000-0000-4000-8000-000000000601"
		vmB = "00000000-0000-4000-8000-000000000602"
	)
	for _, tc := range []struct {
		name        string
		recordID    string   // AcceptedID on intent file
		journalID   string   // single ResourceID in journal only
		journalIDs  []string // multiple Unknown ResourceIDs in journal order (M10)
		retryAnswer string
		retryErr    bool
		wantClosed  bool
	}{
		{
			name:        "legacy VM A in journal stays open on deploy of VM B",
			journalID:   vmA,
			retryAnswer: `{"status":"ok","deploy_action":"created","vm_id":"` + vmB + `"}`,
			wantClosed:  false,
		},
		{
			name:        "legacy unknown VM stays open on deploy of VM B",
			retryAnswer: `{"status":"ok","deploy_action":"created","vm_id":"` + vmB + `"}`,
			wantClosed:  false,
		},
		{
			name:        "legacy VM A in journal closes on successful deploy of VM A",
			journalID:   vmA,
			retryAnswer: `{"status":"ok","deploy_action":"updated","vm_id":"` + vmA + `"}`,
			wantClosed:  true,
		},
		{
			name:        "conflicting journal Unknown lines B then A keep open deploy on retry of A",
			journalIDs:  []string{vmB, vmA},
			retryAnswer: `{"status":"ok","deploy_action":"updated","vm_id":"` + vmA + `"}`,
			wantClosed:  false,
		},
		{
			name:        "COMPOSE_FAILED with vm_id keeps open deploy of same VM",
			recordID:    vmA,
			retryAnswer: `{"status":"error","reason":"COMPOSE_FAILED","error":"compose failed","vm_id":"` + vmA + `"}`,
			retryErr:    true,
			wantClosed:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{
				ProjectID: "p", KeyID: "k-1", Secret: "s",
				S3: config.S3Config{Endpoint: "https://s3.cloud.ru", AccessKey: "s3-ak-1", SecretKey: "s3-sk-1"},
			}
			r, root := targetRegistryWith(t, &goneCloud{}, cfg)
			dir := intent.Dir(root)

			t0 := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
			now := t0
			oldClock := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = oldClock })

			eng, _ := r.newEngine(nil)
			opened, err := intent.Open(dir, intent.Intent{
				Tool:           "deploy",
				ProjectID:      "p",
				Key:            eng.Maker(),
				KeyFingerprint: makerFingerprint(eng),
				AcceptedID:     tc.recordID,
				PID:            exitedPID(t),
				StartedAt:      t0,
				Ended:          true,
				Sent:           true,
				Canon:          r.canonArgs("deploy", map[string]any{"confirmed": true}),
			})
			if err != nil {
				t.Fatal(err)
			}
			jIDs := tc.journalIDs
			if tc.journalID != "" {
				jIDs = append([]string{tc.journalID}, jIDs...)
			}
			for i, jid := range jIDs {
				if err := history.Append(history.DirOf(dir), history.Line{
					Time: t0.Add(time.Duration(i) * time.Second).Format(time.RFC3339), Tool: "deploy", ProjectID: "p",
					Key: eng.Maker(), IntentID: opened.ID, Kind: "VM",
					Outcome: history.Unknown, ResourceID: jid,
				}); err != nil {
					t.Fatal(err)
				}
			}

			now = t0.Add(time.Minute)
			deployTool, _ := r.Lookup("deploy")
			r.intended(deployTool, func(ctx context.Context, _ map[string]any) (string, bool) {
				_ = httpretry.NoteWrite(ctx)
				return tc.retryAnswer, tc.retryErr
			})(context.Background(), map[string]any{"confirmed": true})

			closed := !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == opened.ID })
			if closed != tc.wantClosed {
				t.Fatalf("closed = %v, want %v; pending = %+v", closed, tc.wantClosed, intent.Pending(dir))
			}
		})
	}
}

// Regression test for held destroy continuation:
// deploy interrupted -> destroy returns deleting (Held with next_tool=destroy)
// -> continuation destroy finishes with confirmed ok -> both the held destroy
// and the open deploy record are closed, while another VM's deploy stays open.
func TestSettleCreatedByDelete_HeldDestroyContinuation(t *testing.T) {
	const (
		vmMine  = "00000000-0000-4000-8000-000000000701"
		vmOther = "00000000-0000-4000-8000-000000000702"
	)
	for _, tc := range []struct {
		name           string
		finalAnswer    string
		wantDeployLeft bool
	}{
		{
			name:           "confirmed continuation closes open deploy",
			finalAnswer:    `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			wantDeployLeft: false,
		},
		{
			name:           "already_deleted continuation keeps open deploy",
			finalAnswer:    `{"status":"already_deleted","deleted_vm":"` + vmMine + `"}`,
			wantDeployLeft: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{
				ProjectID: "p", KeyID: "k-1", Secret: "s",
				S3: config.S3Config{Endpoint: "https://s3.cloud.ru", AccessKey: "s3-ak-1", SecretKey: "s3-sk-1"},
			}
			r, root := targetRegistryWith(t, &goneCloud{}, cfg)
			dir := intent.Dir(root)

			t0 := time.Date(2026, 11, 20, 15, 0, 0, 0, time.UTC)
			now := t0
			oldClock := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = oldClock })

			deployTool, _ := r.Lookup("deploy")
			destroyTool, _ := r.Lookup("destroy")

			// Cut deploy of vmMine and vmOther.
			r.intended(deployTool, func(ctx context.Context, _ map[string]any) (string, bool) {
				_ = httpretry.NoteWrite(ctx)
				return `{"status":"error","reason":"INTERRUPTED","vm_id":"` + vmMine + `"}`, true
			})(context.Background(), map[string]any{"confirmed": true})
			now = now.Add(time.Second)
			r.intended(deployTool, func(ctx context.Context, _ map[string]any) (string, bool) {
				_ = httpretry.NoteWrite(ctx)
				return `{"status":"error","reason":"INTERRUPTED","vm_id":"` + vmOther + `"}`, true
			})(context.Background(), map[string]any{"confirmed": true})
			if len(intent.Pending(dir)) != 2 {
				t.Fatalf("expected 2 open deploys, got %+v", intent.Pending(dir))
			}

			// First destroy returns deleting with next_tool=destroy -> Held.
			now = now.Add(time.Minute)
			firstAns := `{"status":"deleting","vm_id":"` + vmMine + `","cleanup_pending":true,"next_tool":"destroy","next_args":{"vm_id":"` + vmMine + `","confirmed":true}}`
			if text, failed := r.intended(destroyTool, func(ctx context.Context, _ map[string]any) (string, bool) {
				_ = httpretry.NoteWrite(ctx)
				return firstAns, false
			})(context.Background(), map[string]any{"vm_id": vmMine, "confirmed": true}); failed {
				t.Fatalf("first destroy failed: %s", text)
			}
			if pending := intent.Pending(dir); len(pending) != 3 {
				t.Fatalf("expected 2 deploys + 1 held destroy, got %+v", pending)
			}

			// Continuation destroy runs under the held record (goesOn -> cutSendOf -> settleHeld).
			now = now.Add(time.Minute)
			if text, failed := r.intended(destroyTool, func(ctx context.Context, _ map[string]any) (string, bool) {
				_ = httpretry.NoteWrite(ctx)
				return tc.finalAnswer, false
			})(context.Background(), map[string]any{"vm_id": vmMine, "confirmed": true}); failed {
				t.Fatalf("continuation destroy failed: %s", text)
			}

			left := intent.Pending(dir)
			hasMine := slices.ContainsFunc(left, func(p intent.Intent) bool { return p.Tool == "deploy" && p.AcceptedID == vmMine })
			hasOther := slices.ContainsFunc(left, func(p intent.Intent) bool { return p.Tool == "deploy" && p.AcceptedID == vmOther })
			hasHeld := slices.ContainsFunc(left, func(p intent.Intent) bool { return p.Held })
			if hasHeld {
				t.Fatalf("held destroy record remained open: %+v", left)
			}
			if hasMine != tc.wantDeployLeft {
				t.Fatalf("hasMine = %v, want %v; pending = %+v", hasMine, tc.wantDeployLeft, left)
			}
			if !hasOther {
				t.Fatalf("other VM deploy record was closed: %+v", left)
			}
		})
	}
}

type destroyLiveTestCloud struct {
	goneCloud
	deleteErr    error
	deletedRules []string
}

func (c *destroyLiveTestCloud) DeleteVMInProject(context.Context, string, string) error {
	return c.deleteErr
}

func (c *destroyLiveTestCloud) DeleteSecurityGroupRule(_ context.Context, _, ruleID string) error {
	c.deletedRules = append(c.deletedRules, ruleID)
	return nil
}

func (*destroyLiveTestCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return nil, nil
}

func (*destroyLiveTestCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return nil, nil
}

// Regression test for CLI 'evo destroy' (destroyLive):
//   - when the cloud returns VM_NOT_FOUND, evo destroy reports already_deleted
//     and does NOT close an open deploy intent;
//   - when evo destroy only cleans up leftover security group rules
//     (finishPendingRules), it reports status "ok" and preserves deleted_vm in
//     the public response, does NOT close an open deploy intent, and strips the
//     internal rules-only marker so it does not leak into the response;
//   - when evo destroy confirms deleting the VM, the open deploy intent closes.
func TestDestroyLive_AlreadyGoneAndRulesOnlyKeepOpenCreate(t *testing.T) {
	const vmMine = "00000000-0000-4000-8000-000000000801"
	for _, tc := range []struct {
		name           string
		deleteErr      error
		deployment     state.DeploymentRecord
		wantStatus     string
		wantDeletedKey bool
		wantClosed     bool
	}{
		{
			name:      "VM_NOT_FOUND in evo destroy keeps open create",
			deleteErr: clerrors.New(clerrors.CodeVMNotFound, "vm not found", ""),
			deployment: state.DeploymentRecord{
				ID:        "dep-1",
				ProjectID: "p",
				VMID:      vmMine,
				VMName:    "evo-app",
				Status:    "running",
			},
			wantStatus:     "already_deleted",
			wantDeletedKey: true,
			wantClosed:     false,
		},
		{
			name: "rules-only evo destroy keeps open create",
			deployment: state.DeploymentRecord{
				ID:        "dep-1",
				ProjectID: "p",
				VMID:      vmMine,
				VMName:    "evo-app",
				Status:    "destroyed",
				OpenedRules: []state.SGRule{
					{SecurityGroupID: "sg-1", ID: "rule-1", Port: "80/tcp"},
				},
			},
			wantStatus:     "ok",
			wantDeletedKey: true,
			wantClosed:     false,
		},
		{
			name: "confirmed VM deletion in evo destroy closes open create",
			deployment: state.DeploymentRecord{
				ID:        "dep-1",
				ProjectID: "p",
				VMID:      vmMine,
				VMName:    "evo-app",
				Status:    "running",
			},
			wantStatus:     "ok",
			wantDeletedKey: true,
			wantClosed:     true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := &destroyLiveTestCloud{deleteErr: tc.deleteErr}
			cfg := config.Config{
				ProjectID: "p", KeyID: "k-1", Secret: "s",
				S3: config.S3Config{Endpoint: "https://s3.cloud.ru", AccessKey: "s3-ak-1", SecretKey: "s3-sk-1"},
			}
			r, root := targetRegistryWith(t, cloud, cfg)
			dir := intent.Dir(root)

			sf := &state.File{Version: 1, Deployments: []state.DeploymentRecord{tc.deployment}}
			if err := state.Write(state.DefaultPath(root), sf); err != nil {
				t.Fatal(err)
			}

			t0 := time.Date(2026, 11, 20, 16, 0, 0, 0, time.UTC)
			now := t0
			oldClock := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = oldClock })

			eng, _ := r.newEngine(nil)
			opened, err := intent.Open(dir, intent.Intent{
				Tool:           "deploy",
				ProjectID:      "p",
				Key:            eng.Maker(),
				KeyFingerprint: makerFingerprint(eng),
				AcceptedID:     vmMine,
				PID:            exitedPID(t),
				StartedAt:      t0,
				Ended:          true,
				Sent:           true,
			})
			if err != nil {
				t.Fatal(err)
			}

			now = t0.Add(time.Minute)
			var out bytes.Buffer
			ctx := WithCaller(context.Background(), &Caller{
				Printer: output.NewWithWriter(&out, output.ModePlain, false),
				Gate:    func(context.Context, string, *confirm.Preview) (bool, error) { return true, nil },
			})
			text, failed := r.handlers["destroy"](ctx, map[string]any{})
			if failed {
				t.Fatalf("evo destroy failed: %s", text)
			}
			var ans map[string]any
			if err := json.Unmarshal([]byte(text), &ans); err != nil {
				t.Fatalf("decode destroy answer: %v\n%s", err, text)
			}
			if ans["status"] != tc.wantStatus {
				t.Errorf("status = %v, want %q; answer = %s", ans["status"], tc.wantStatus, text)
			}
			_, hasDeleted := ans["deleted_vm"]
			if hasDeleted != tc.wantDeletedKey {
				t.Errorf("has deleted_vm = %v, want %v; answer = %s", hasDeleted, tc.wantDeletedKey, text)
			}
			if _, leaked := ans[rulesOnlyDestroyField]; leaked {
				t.Errorf("internal field %s leaked in answer: %s", rulesOnlyDestroyField, text)
			}
			closed := !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == opened.ID })
			if closed != tc.wantClosed {
				t.Fatalf("closed = %v, want %v; answer = %s; pending = %+v", closed, tc.wantClosed, text, intent.Pending(dir))
			}
		})
	}
}

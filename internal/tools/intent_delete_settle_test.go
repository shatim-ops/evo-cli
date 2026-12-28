// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	var cmd *exec.Cmd
	if runtime.GOOS == "darwin" {
		// Avoid starting another race-instrumented test binary just to get a PID.
		if _, err := os.Stat("/usr/bin/true"); err == nil {
			cmd = exec.CommandContext(t.Context(), "/usr/bin/true")
		}
	}
	if cmd == nil {
		cmd = exec.Command(os.Args[0], "-test.run=^$")
	}
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func TestExitedPID_ReturnsDistinctDeadPIDs(t *testing.T) {
	first, second := exitedPID(t), exitedPID(t)
	if first <= 0 || second <= 0 || first == second {
		t.Fatalf("want distinct positive PIDs, got %d and %d", first, second)
	}
	for _, pid := range []int{first, second} {
		owner := intent.Intent{PID: pid, StartedAt: clock.Now()}
		if pid == os.Getpid() || owner.InFlight() {
			t.Errorf("PID %d is still alive", pid)
		}
	}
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
// already_deleted, partial/pending cleanup, deleting,
// different key or project, later start, in-flight, held, missing target ID,
// and project-bound isolation, plus confirmed delete with release_ip=false.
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
			name:       "release_ip false closes matching create when cleanup_pending is false",
			deleteArgs: map[string]any{"vm_id": vmMine, "release_ip": false, "confirmed": true},
			deleteOut:  `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			wantClosed: true,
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
		journalIDs  []string // multiple Unknown ResourceIDs in journal order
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
	deleteErr     error
	deletedRules  []string
	deleteVMCalls int
	deletedFIPs   []string
	vm            *provision.VM
	vmDeleted     bool
	fips          []*provision.FloatingIP
	interfaces    []*provision.Interface
	onDeleteVM    func()
}

func (c *destroyLiveTestCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	if c.vm != nil && c.vm.ID == id && !c.vmDeleted {
		cp := *c.vm
		return &cp, nil
	}
	return nil, clerrors.New(clerrors.CodeVMNotFound, "vm not found", "")
}

func (c *destroyLiveTestCloud) DeleteVMInProject(context.Context, string, string) error {
	c.deleteVMCalls++
	if c.onDeleteVM != nil {
		c.onDeleteVM()
	}
	if c.deleteErr == nil {
		c.vmDeleted = true
	}
	return c.deleteErr
}

func (c *destroyLiveTestCloud) DeleteSecurityGroupRule(_ context.Context, _, ruleID string) error {
	c.deletedRules = append(c.deletedRules, ruleID)
	return nil
}

func (*destroyLiveTestCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return nil, nil
}

func (c *destroyLiveTestCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return c.fips, nil
}

func (c *destroyLiveTestCloud) ListInterfaces(context.Context, string) ([]*provision.Interface, error) {
	return c.interfaces, nil
}

func (c *destroyLiveTestCloud) DeleteFloatingIP(_ context.Context, id, _ string) error {
	c.deletedFIPs = append(c.deletedFIPs, id)
	return nil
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

// Regression test for local CLI 'evo destroy' (destroyLive): when state.json
// has no FloatingIPID (and empty or private VMIP) while a user-owned floating
// IP is attached to the VM only via interface.id, local destroy must warn
// before consent, persist FloatingIPRetained before DeleteVMInProject, send
// 1 VM DELETE and 0 FIP DELETEs, report incomplete cleanup, keep the open
// create receipt, and emit no closing create->deleted history line.
func TestDestroyLive_RetainedUserFloatingIPViaInterface(t *testing.T) {
	const (
		vmMine  = "00000000-0000-4000-8000-000000000802"
		fipID   = "00000020-0000-4000-8000-000000000802"
		ifaceID = "00000030-0000-4000-8000-000000000802"
		pubIP   = "198.51.100.82"
	)

	for _, tc := range []struct {
		name      string
		stateVMIP string
	}{
		{name: "empty state VMIP", stateVMIP: ""},
		{name: "private state VMIP", stateVMIP: "10.0.0.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t0 := time.Date(2026, 11, 20, 16, 0, 0, 0, time.UTC)
			now := t0
			oldClock := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = oldClock })

			cloud := &destroyLiveTestCloud{
				vm: &provision.VM{
					ID:           vmMine,
					Name:         "evo-app",
					Status:       "active",
					InterfaceIDs: []string{ifaceID},
					CreatedAt:    t0,
				},
				fips: []*provision.FloatingIP{{
					ID:        fipID,
					Name:      "user-reserved-fip",
					IPAddress: pubIP,
					State:     "in_use",
					Interface: json.RawMessage(`{"id":"` + ifaceID + `","name":"eth0"}`),
				}},
				interfaces: []*provision.Interface{{
					ID: ifaceID,
					VM: &provision.InterfaceVM{ID: vmMine, Name: "evo-app"},
				}},
			}
			cfg := config.Config{
				ProjectID: "p", KeyID: "k-1", Secret: "s",
				S3: config.S3Config{Endpoint: "https://s3.cloud.ru", AccessKey: "s3-ak-1", SecretKey: "s3-sk-1"},
			}
			r, root := targetRegistryWith(t, cloud, cfg)
			dir := intent.Dir(root)

			sf := &state.File{
				Version: 1,
				Deployments: []state.DeploymentRecord{{
					ID:        "dep-1",
					ProjectID: "p",
					VMID:      vmMine,
					VMName:    "evo-app",
					VMIP:      tc.stateVMIP,
					Status:    "running",
					CreatedAt: t0,
				}},
			}
			if err := state.Write(state.DefaultPath(root), sf); err != nil {
				t.Fatal(err)
			}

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

			var persistedBeforeDelete bool
			cloud.onDeleteVM = func() {
				recs, rerr := intent.ReadRecords(dir, nil)
				if rerr != nil {
					return
				}
				for _, in := range recs {
					if in.Tool == "destroy" && in.FloatingIPRetained {
						persistedBeforeDelete = true
					}
				}
			}

			now = t0.Add(time.Minute)
			var out bytes.Buffer
			var previewText string
			var previewLines []string
			ctx := WithCaller(context.Background(), &Caller{
				Printer: output.NewWithWriter(&out, output.ModePlain, false),
				Gate: func(_ context.Context, detail string, p *confirm.Preview) (bool, error) {
					previewText = detail
					if p != nil {
						previewLines = slices.Clone(p.Lines)
					}
					return true, nil
				},
			})

			text, failed := r.handlers["destroy"](ctx, map[string]any{})
			if failed {
				t.Fatalf("evo destroy failed: %s", text)
			}

			joinedPreview := strings.Join(previewLines, "\n")
			if !strings.Contains(joinedPreview, pubIP) || !strings.Contains(joinedPreview, fipID) {
				t.Errorf("preview before consent must warn about retained user FIP %s (%s), got lines:\n%s\ndetail:\n%s", pubIP, fipID, joinedPreview, previewText)
			}
			if strings.Contains(joinedPreview, "release floating IP") || strings.Contains(joinedPreview, "освободить floating IP") {
				t.Errorf("preview must not promise releasing floating IP:\n%s", joinedPreview)
			}
			if !persistedBeforeDelete {
				t.Errorf("expected destroy intent to persist FloatingIPRetained=true before DeleteVMInProject")
			}
			if cloud.deleteVMCalls != 1 {
				t.Fatalf("expected 1 VM DELETE, got %d", cloud.deleteVMCalls)
			}
			if len(cloud.deletedFIPs) != 0 {
				t.Fatalf("expected 0 FIP DELETE calls for user FIP, got %v", cloud.deletedFIPs)
			}

			var ans map[string]any
			if err := json.Unmarshal([]byte(text), &ans); err != nil {
				t.Fatalf("decode destroy answer: %v\n%s", err, text)
			}
			if ans["status"] != "partial" || ans["cleanup_pending"] != true {
				t.Errorf("want status=partial and cleanup_pending=true, got %s", text)
			}
			if _, leaked := ans[floatingIPRetainedField]; leaked {
				t.Errorf("internal field %s leaked in answer: %s", floatingIPRetainedField, text)
			}

			sfAfter, err := state.Read(state.DefaultPath(root))
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range sfAfter.Deployments {
				if d.FloatingIPID != "" {
					t.Errorf("retained user FIP must never be saved as FloatingIPID: %+v", d)
				}
			}

			left := intent.Pending(dir)
			if !slices.ContainsFunc(left, func(p intent.Intent) bool { return p.ID == opened.ID }) {
				t.Fatalf("expected open deploy receipt %s to stay open, got %+v", opened.ID, left)
			}
			lines, _ := historyOf(t, root)
			if slices.ContainsFunc(lines, func(l history.Line) bool {
				return l.Tool == "deploy" && l.Outcome == history.Deleted
			}) {
				t.Errorf("unexpected closing deploy->deleted history line: %+v", lines)
			}
		})
	}
}

type namedDeleteCloud struct {
	goneCloud
	disks        map[string]map[string]any
	vms          []*provision.VM
	images       map[string]*provision.ImageDetail
	subnets      map[string]map[string]any
	deletedDisks []string
	deletedVMs   []string
}

func (c *namedDeleteCloud) ListDisks(_ context.Context, projectID string) ([]map[string]any, error) {
	var out []map[string]any
	for _, d := range c.disks {
		if projectID != "" && stringArg(d, "project_id") != "" && stringArg(d, "project_id") != projectID {
			continue
		}
		out = append(out, d)
	}
	return out, nil
}

func (c *namedDeleteCloud) GetDisk(_ context.Context, id string) (map[string]any, error) {
	if d, ok := c.disks[id]; ok {
		return d, nil
	}
	return nil, clerrors.New(clerrors.CodeNotFound, "disk not found", "")
}

func (c *namedDeleteCloud) DeleteDisk(_ context.Context, id, _ string) error {
	if _, ok := c.disks[id]; !ok {
		return clerrors.New(clerrors.CodeNotFound, "disk not found", "")
	}
	delete(c.disks, id)
	c.deletedDisks = append(c.deletedDisks, id)
	return nil
}

func (c *namedDeleteCloud) ListVMsInProject(_ context.Context, _ string) ([]*provision.VM, error) {
	return c.vms, nil
}

func (c *namedDeleteCloud) DeleteVMInProject(_ context.Context, id, _ string) error {
	for i, v := range c.vms {
		if v.ID == id {
			c.vms = append(c.vms[:i], c.vms[i+1:]...)
			c.deletedVMs = append(c.deletedVMs, id)
			return nil
		}
	}
	return clerrors.New(clerrors.CodeVMNotFound, "vm not found", "")
}

func (c *namedDeleteCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	for _, v := range c.vms {
		if v.ID == id {
			return v, nil
		}
	}
	return nil, clerrors.New(clerrors.CodeVMNotFound, "vm not found", "")
}

func (c *namedDeleteCloud) ListImages(_ context.Context, _ ...provision.ImageFilter) ([]*provision.Image, error) {
	return nil, nil
}

func (c *namedDeleteCloud) ListImagesInProject(_ context.Context, projectID string) ([]*provision.Image, error) {
	var out []*provision.Image
	for _, img := range c.images {
		if projectID != "" && img.ProjectID != "" && img.ProjectID != projectID {
			continue
		}
		out = append(out, &provision.Image{ID: img.ID, Name: img.Name, Status: img.Status})
	}
	return out, nil
}

func (c *namedDeleteCloud) ListAvailabilityZones(_ context.Context) ([]*provision.AvailabilityZone, error) {
	return nil, nil
}

func (c *namedDeleteCloud) GetImage(_ context.Context, id string) (*provision.ImageDetail, error) {
	if img, ok := c.images[id]; ok {
		return img, nil
	}
	return nil, clerrors.New(clerrors.CodeNotFound, "image not found", "")
}

func (c *namedDeleteCloud) DeleteImage(_ context.Context, id, _ string) error {
	delete(c.images, id)
	return nil
}

func (c *namedDeleteCloud) ListSubnets(_ context.Context, projectID string) ([]*provision.Subnet, error) {
	var out []*provision.Subnet
	for _, s := range c.subnets {
		if projectID != "" && stringArg(s, "project_id") != "" && stringArg(s, "project_id") != projectID {
			continue
		}
		out = append(out, &provision.Subnet{ID: stringArg(s, "id"), Name: stringArg(s, "name"), State: stringArg(s, "state")})
	}
	return out, nil
}

func (c *namedDeleteCloud) GetSubnet(_ context.Context, id string) (map[string]any, error) {
	if s, ok := c.subnets[id]; ok {
		return s, nil
	}
	return nil, clerrors.New(clerrors.CodeNotFound, "subnet not found", "")
}

func (c *namedDeleteCloud) DeleteSubnet(_ context.Context, id, _ string) error {
	delete(c.subnets, id)
	return nil
}

func (c *namedDeleteCloud) ListFloatingIPs(_ context.Context, _ string) ([]*provision.FloatingIP, error) {
	return nil, nil
}

func (c *namedDeleteCloud) ListSecurityGroups(_ context.Context, _ string) ([]*provision.SecurityGroup, error) {
	return nil, nil
}

func (c *namedDeleteCloud) ListInterfaces(_ context.Context, _ string) ([]*provision.Interface, error) {
	return nil, nil
}

// Regression test: a named create interrupted mid-POST (SIGKILL / transport
// drop before any cloud resource ID is returned: AcceptedID == "", no journal
// ResourceID) must be closed when the real delete planner deletes that
// resource by UUID, while another target's receipt stays open.
func TestSettleCreatedByDelete_CutCreateWithoutAcceptedID_RealPlanners(t *testing.T) {
	const (
		projA   = "11111111-1111-4111-8111-111111111111"
		diskID  = "77777777-7777-4777-8777-777777777701"
		vmID    = "dddddddd-dddd-4ddd-8ddd-ddddddddd009"
		imageID = "88888888-8888-4888-8888-888888888801"
		subID   = "99999999-9999-4999-8999-999999999901"
	)

	for _, tc := range []struct {
		name         string
		createTool   string
		createName   string
		createTarget string
		otherName    string
		deleteTool   string
		deleteArgs   map[string]any
		wantID       string
		setupCloud   func() *namedDeleteCloud
	}{
		{
			name:       "disk_create cut mid-POST settled by disk_delete by UUID",
			createTool: "disk_create",
			createName: "data-del",
			otherName:  "data-keep",
			deleteTool: "disk_delete",
			deleteArgs: map[string]any{"disk_id": diskID, "confirmed": true},
			wantID:     diskID,
			setupCloud: func() *namedDeleteCloud {
				return &namedDeleteCloud{
					disks: map[string]map[string]any{
						diskID: {"id": diskID, "name": "data-del", "project_id": projA, "state": "available", "vms": []any{}},
					},
				}
			},
		},
		{
			name:         "backup_restore cut mid-POST settled by disk_delete by UUID",
			createTool:   "backup_restore",
			createName:   "restored-disk",
			createTarget: "backup_id=aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			otherName:    "other-restored",
			deleteTool:   "disk_delete",
			deleteArgs:   map[string]any{"disk_id": diskID, "confirmed": true},
			wantID:       diskID,
			setupCloud: func() *namedDeleteCloud {
				return &namedDeleteCloud{
					disks: map[string]map[string]any{
						diskID: {"id": diskID, "name": "restored-disk", "project_id": projA, "state": "available", "vms": []any{}},
					},
				}
			},
		},
		{
			name:         "provision cut mid-POST settled by destroy by UUID",
			createTool:   "provision",
			createName:   "vm-clean",
			createTarget: "image=ubuntu-2404",
			otherName:    "vm-keep",
			deleteTool:   "destroy",
			deleteArgs:   map[string]any{"vm_id": vmID, "confirmed": true},
			wantID:       vmID,
			setupCloud: func() *namedDeleteCloud {
				return &namedDeleteCloud{
					vms: []*provision.VM{{ID: vmID, Name: "vm-clean", Status: "active"}},
				}
			},
		},
		{
			name:         "image_create cut mid-POST settled by image_delete by UUID",
			createTool:   "image_create",
			createName:   "img-cut",
			createTarget: "disk_id=" + diskID,
			otherName:    "img-keep",
			deleteTool:   "image_delete",
			deleteArgs:   map[string]any{"image_id": imageID, "confirmed": true},
			wantID:       imageID,
			setupCloud: func() *namedDeleteCloud {
				return &namedDeleteCloud{
					images: map[string]*provision.ImageDetail{
						imageID: {ID: imageID, Name: "img-cut", ProjectID: projA, Status: "active"},
					},
				}
			},
		},
		{
			name:         "subnet_create cut mid-POST settled by subnet_delete by UUID",
			createTool:   "subnet_create",
			createName:   "sub-cut",
			createTarget: "vpc_id=bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
			otherName:    "sub-keep",
			deleteTool:   "subnet_delete",
			deleteArgs:   map[string]any{"subnet_id": subID, "confirmed": true},
			wantID:       subID,
			setupCloud: func() *namedDeleteCloud {
				return &namedDeleteCloud{
					subnets: map[string]map[string]any{
						subID: {"id": subID, "name": "sub-cut", "project_id": projA, "state": "created", "can_delete": true},
					},
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := tc.setupCloud()
			cfg := config.Config{ProjectID: projA, KeyID: "key-owner-1111", Secret: "secret-1"}
			r, root := targetRegistryWith(t, cloud, cfg)
			dir := intent.Dir(root)

			t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
			now := t0
			oldClock := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = oldClock })

			eng, _ := r.newEngine(nil)
			dead := exitedPID(t)
			recMine, err := intent.Open(dir, intent.Intent{
				Tool: tc.createTool, Name: tc.createName, Target: tc.createTarget,
				ProjectID: projA, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
				PID: dead, StartedAt: t0, Sent: true, Counts: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			// Simulate SIGKILL leaving both .json and .lock on disk.
			if err := os.WriteFile(filepath.Join(dir, recMine.ID+".lock"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			recOther, err := intent.Open(dir, intent.Intent{
				Tool: tc.createTool, Name: tc.otherName, Target: tc.createTarget,
				ProjectID: projA, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
				PID: dead, StartedAt: t0.Add(time.Second), Sent: true, Counts: true,
			})
			if err != nil {
				t.Fatal(err)
			}

			now = t0.Add(time.Minute)
			text, failed := r.handlers[tc.deleteTool](context.Background(), tc.deleteArgs)
			if failed {
				t.Fatalf("%s failed: %s", tc.deleteTool, text)
			}

			// Verify both .json and .lock of the matching create receipt are gone.
			for _, suffix := range []string{".json", ".lock"} {
				if _, err := os.Stat(filepath.Join(dir, recMine.ID+suffix)); !os.IsNotExist(err) {
					t.Errorf("expected %s%s to be removed, stat err = %v", recMine.ID, suffix, err)
				}
			}
			left := intent.Pending(dir)
			if len(left) != 1 || left[0].ID != recOther.ID {
				t.Fatalf("pending = %+v, want only other receipt %s", left, recOther.ID)
			}
			lines, _ := historyOf(t, root)
			closedInJournal := slices.ContainsFunc(lines, func(l history.Line) bool {
				return l.IntentID == recMine.ID && l.Tool == tc.createTool && l.Outcome == history.Deleted && l.ResourceID == tc.wantID
			})
			if !closedInJournal {
				t.Errorf("journal missing deleted line for %s (resource %s): %+v", recMine.ID, tc.wantID, lines)
			}
			for _, l := range lines {
				if l.Tool == tc.deleteTool && tc.deleteTool != "destroy" && l.ProjectID != "" {
					t.Errorf("by-ID %s unexpectedly stamped ProjectID=%q on its own journal line: %+v", tc.deleteTool, l.ProjectID, l)
				}
			}
		})
	}
}

// Verify safety invariants for name-based settlement when deleting by UUID:
//   - a create receipt with a known different AcceptedID / Target ID / journal ID
//     is never closed by deleting another resource that shares the same name;
//   - a corrupted journal (Skipped > 0) refuses to fall back to name matching;
//   - duplicate VM names in the project refuse to close an ID-less provision;
//   - cross-project disk cards (project_id=projB) never close projA receipts;
//   - parent-scoped creates (k8s_add_nodepool) require a matching parent cluster.
func TestSettleCreatedByDelete_NameFallbackSafetyInvariants(t *testing.T) {
	const (
		projA    = "11111111-1111-4111-8111-111111111111"
		projB    = "22222222-2222-4222-8222-222222222222"
		diskA    = "77777777-7777-4777-8777-777777777701"
		diskB    = "77777777-7777-4777-8777-777777777702"
		vmA      = "dddddddd-dddd-4ddd-8ddd-ddddddddd001"
		vmB      = "dddddddd-dddd-4ddd-8ddd-ddddddddd002"
		clusterA = "cccccccc-cccc-4ccc-8ccc-ccccccccc001"
		clusterB = "cccccccc-cccc-4ccc-8ccc-ccccccccc002"
		poolID   = "eeeeeeee-eeee-4eee-8eee-eeeeeeeee001"
	)

	t.Run("disk_create with different AcceptedID stays open even when deleted disk has same name", func(t *testing.T) {
		cloud := &namedDeleteCloud{
			disks: map[string]map[string]any{
				diskB: {"id": diskB, "name": "data-del", "project_id": projA, "state": "available", "vms": []any{}},
			},
		}
		r, root := targetRegistryWith(t, cloud, config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"})
		dir := intent.Dir(root)
		eng, _ := r.newEngine(nil)
		t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
		now := t0
		oldClock := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldClock })

		rec, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "data-del", AcceptedID: diskA,
			ProjectID: projA, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		now = t0.Add(time.Minute)
		if text, failed := r.handlers["disk_delete"](context.Background(), map[string]any{"disk_id": diskB, "confirmed": true}); failed {
			t.Fatalf("disk_delete failed: %s", text)
		}
		if !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == rec.ID }) {
			t.Fatalf("disk_create with AcceptedID %s was closed by deleting different disk %s", diskA, diskB)
		}
	})

	t.Run("provision with different vm_id in Target or journal stays open even when deleted VM has same name", func(t *testing.T) {
		for _, mode := range []string{"target_id", "journal_id", "corrupt_journal"} {
			t.Run(mode, func(t *testing.T) {
				cloud := &namedDeleteCloud{
					vms: []*provision.VM{{ID: vmB, Name: "vm-same", Status: "active"}},
				}
				r, root := targetRegistryWith(t, cloud, config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"})
				dir := intent.Dir(root)
				eng, _ := r.newEngine(nil)
				t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
				now := t0
				oldClock := clock.Now
				clock.Now = func() time.Time { return now }
				t.Cleanup(func() { clock.Now = oldClock })

				in := intent.Intent{
					Tool: "provision", Name: "vm-same",
					ProjectID: projA, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
					PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true,
				}
				if mode == "target_id" {
					in.Target = "vm_id=" + vmA
				}
				rec, err := intent.Open(dir, in)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "journal_id" || mode == "corrupt_journal" {
					if err := history.Append(history.DirOf(dir), history.Line{
						Time: t0.Format(time.RFC3339), Tool: "provision", Name: "vm-same",
						ProjectID: projA, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
						IntentID: rec.ID, Kind: "VM", Outcome: history.Unknown, ResourceID: vmA,
					}); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "corrupt_journal" {
					dayFile := filepath.Join(history.DirOf(dir), t0.Format(time.DateOnly)+".jsonl")
					f, err := os.OpenFile(dayFile, os.O_APPEND|os.O_WRONLY, 0o600)
					if err != nil {
						t.Fatal(err)
					}
					_, _ = f.WriteString("{corrupt\n")
					_ = f.Close()
				}

				now = t0.Add(time.Minute)
				if text, failed := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmB, "confirmed": true}); failed {
					t.Fatalf("destroy failed: %s", text)
				}
				if !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == rec.ID }) {
					t.Fatalf("mode %s: provision receipt was closed by deleting different VM %s", mode, vmB)
				}
			})
		}
	})

	t.Run("duplicate VM names in project keep ID-less provision open when deleting one", func(t *testing.T) {
		cloud := &namedDeleteCloud{
			vms: []*provision.VM{
				{ID: vmA, Name: "vm-dup", Status: "active"},
				{ID: vmB, Name: "vm-dup", Status: "active"},
			},
		}
		r, root := targetRegistryWith(t, cloud, config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"})
		dir := intent.Dir(root)
		eng, _ := r.newEngine(nil)
		t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
		now := t0
		oldClock := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldClock })

		rec, err := intent.Open(dir, intent.Intent{
			Tool: "provision", Name: "vm-dup", Target: "image=ubuntu-2404",
			ProjectID: projA, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0, Sent: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		now = t0.Add(time.Minute)
		if text, failed := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmA, "confirmed": true}); failed {
			t.Fatalf("destroy failed: %s", text)
		}
		if !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == rec.ID }) {
			t.Fatalf("ID-less provision for duplicate VM name was closed while another VM with the same name remained")
		}
	})

	t.Run("cross-project disk card with same name keeps projA receipt open even under projA profile", func(t *testing.T) {
		cloud := &namedDeleteCloud{
			disks: map[string]map[string]any{
				diskB: {"id": diskB, "name": "data-del", "project_id": projB, "state": "available", "vms": []any{}},
			},
		}
		r, root := targetRegistryWith(t, cloud, config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"})
		dir := intent.Dir(root)
		eng, _ := r.newEngine(nil)
		t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
		now := t0
		oldClock := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldClock })

		rec, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "data-del",
			ProjectID: projA, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0, Sent: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		now = t0.Add(time.Minute)
		if text, failed := r.handlers["disk_delete"](context.Background(), map[string]any{"disk_id": diskB, "confirmed": true}); failed {
			t.Fatalf("disk_delete failed: %s", text)
		}
		if !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == rec.ID }) {
			t.Fatalf("projA disk_create receipt was closed by deleting a projB disk with the same name")
		}
	})

	t.Run("parent-scoped create requires matching parent on name fallback", func(t *testing.T) {
		r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"})
		r.Wrap("k8s_nodepools", func(Handler) Handler {
			return func(context.Context, map[string]any) (string, bool) {
				return `{"node_pools":[]}`, false
			}
		})
		dir := intent.Dir(root)
		eng, _ := r.newEngine(nil)
		t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
		now := t0
		oldClock := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldClock })

		recA, err := intent.Open(dir, intent.Intent{
			Tool: "k8s_add_nodepool", Name: "workers", Target: "cluster_id=" + clusterA,
			ProjectID: projA, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0, Sent: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		recB, err := intent.Open(dir, intent.Intent{
			Tool: "k8s_add_nodepool", Name: "workers", Target: "cluster_id=" + clusterB,
			ProjectID: projA, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0.Add(time.Second), Sent: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		now = t0.Add(time.Minute)
		delTool, _ := r.Lookup("k8s_nodepool_delete")
		del := r.intended(delTool, func(ctx context.Context, _ map[string]any) (string, bool) {
			noteDeletedTarget(ctx, "", []string{"workers"}, "cluster_id="+clusterA)
			_ = httpretry.NoteWrite(ctx)
			return `{"status":"deleted","nodepool_id":"` + poolID + `"}`, false
		})
		if text, failed := del(context.Background(), map[string]any{"nodepool_id": poolID, "confirmed": true}); failed {
			t.Fatalf("k8s_nodepool_delete failed: %s", text)
		}
		left := intent.Pending(dir)
		if len(left) != 1 || left[0].ID != recB.ID {
			t.Fatalf("pending = %+v, want only clusterB receipt %s (closed clusterA %s)", left, recB.ID, recA.ID)
		}
	})
}

// Regression tests: a confirmed delete executed in project B
// (--project-id projB) with the same key must NEVER close an open create
// receipt (or made-repeat receipt) belonging to project A — across disk_delete,
// destroy, s3_bucket_delete, and s3_rm.
func TestSettleCreatedByDelete_DifferentProjectIDFlagKeepsOriginalReceipt(t *testing.T) {
	const (
		projA  = "11111111-1111-4111-8111-111111111111"
		projB  = "22222222-2222-4222-8222-222222222222"
		diskID = "77777777-7777-4777-8777-777777777729"
		vmID   = "dddddddd-dddd-4ddd-8ddd-ddddddddd011"
	)

	t.Run("disk_delete in projB never closes projA disk_create (even when GetDisk card reports projA)", func(t *testing.T) {
		for _, withAcceptedID := range []bool{false, true} {
			name := "without_accepted_id"
			if withAcceptedID {
				name = "with_accepted_id"
			}
			t.Run(name, func(t *testing.T) {
				cloud := &namedDeleteCloud{
					disks: map[string]map[string]any{
						diskID: {"id": diskID, "name": "data-del", "project_id": projA, "state": "available", "vms": []any{}},
					},
				}
				// Registry configured with projB (simulating --project-id projB) and same key.
				cfg := config.Config{ProjectID: projB, KeyID: "key-owner-1111", Secret: "secret-1"}
				r, root := targetRegistryWith(t, cloud, cfg)
				dir := intent.Dir(root)
				eng, _ := r.newEngine(nil)

				t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
				now := t0
				oldClock := clock.Now
				clock.Now = func() time.Time { return now }
				t.Cleanup(func() { clock.Now = oldClock })

				in := intent.Intent{
					Tool: "disk_create", Name: "data-del", ProjectID: projA,
					Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
					PID: exitedPID(t), StartedAt: t0, Sent: true, Counts: true,
				}
				if withAcceptedID {
					in.AcceptedID = diskID
				}
				rec, err := intent.Open(dir, in)
				if err != nil {
					t.Fatal(err)
				}

				now = t0.Add(time.Minute)
				text, failed := r.handlers["disk_delete"](context.Background(), map[string]any{"disk_id": diskID, "confirmed": true})
				if failed || !strings.Contains(text, `"deleted"`) {
					t.Fatalf("disk_delete failed: %s", text)
				}
				if !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == rec.ID }) {
					t.Fatalf("disk_delete executed in projB closed projA disk_create receipt %s", rec.ID)
				}
			})
		}
	})

	t.Run("destroy in projB never closes projA provision receipt", func(t *testing.T) {
		cloud := &namedDeleteCloud{
			vms: []*provision.VM{{ID: vmID, Name: "vm-clean", Status: "active"}},
		}
		cfg := config.Config{ProjectID: projB, KeyID: "key-owner-1111", Secret: "secret-1"}
		r, root := targetRegistryWith(t, cloud, cfg)
		dir := intent.Dir(root)
		eng, _ := r.newEngine(nil)

		t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
		now := t0
		oldClock := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldClock })

		rec, err := intent.Open(dir, intent.Intent{
			Tool: "provision", Name: "vm-clean", ProjectID: projA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0, Sent: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		now = t0.Add(time.Minute)
		text, failed := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
		if failed {
			t.Fatalf("destroy failed: %s", text)
		}
		if !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == rec.ID }) {
			t.Fatalf("destroy executed in projB closed projA provision receipt %s", rec.ID)
		}
	})

	t.Run("s3_bucket_delete and s3_rm in projB never close projA S3 receipts", func(t *testing.T) {
		cfg := config.Config{
			ProjectID: projB, KeyID: "key-owner-1111", Secret: "secret-1",
			S3: config.S3Config{Endpoint: "https://s3.cloud.ru", AccessKey: "s3-ak-1", SecretKey: "s3-sk-1"},
		}
		r, root := targetRegistryWith(t, &goneCloud{}, cfg)
		dir := intent.Dir(root)
		eng, _ := r.newEngine(nil)

		t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
		now := t0
		oldClock := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldClock })

		recBucket, err := intent.Open(dir, intent.Intent{
			Tool: "s3_bucket_create", Name: "qa-bucket", ProjectID: projA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			S3Endpoint: "https://s3.cloud.ru", S3Principal: s3PrincipalFingerprint("s3-ak-1"),
			PID: exitedPID(t), StartedAt: t0, Sent: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		recObj, err := intent.Open(dir, intent.Intent{
			Tool: "s3_put", Name: "sample.txt", Target: "bucket=qa-bucket", ProjectID: projA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			S3Endpoint: "https://s3.cloud.ru", S3Principal: s3PrincipalFingerprint("s3-ak-1"),
			PID: exitedPID(t), StartedAt: t0.Add(time.Second), Sent: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		now = t0.Add(time.Minute)
		bDelTool, _ := r.Lookup("s3_bucket_delete")
		r.intended(bDelTool, func(ctx context.Context, _ map[string]any) (string, bool) {
			_ = httpretry.NoteWrite(ctx)
			return `{"status":"deleted","bucket":"qa-bucket"}`, false
		})(context.Background(), map[string]any{"bucket": "qa-bucket", "confirmed": true})

		rmTool, _ := r.Lookup("s3_rm")
		r.intended(rmTool, func(ctx context.Context, _ map[string]any) (string, bool) {
			_ = httpretry.NoteWrite(ctx)
			return `{"status":"deleted","bucket":"qa-bucket","key":"sample.txt"}`, false
		})(context.Background(), map[string]any{"bucket": "qa-bucket", "key": "sample.txt", "confirmed": true})

		left := intent.Pending(dir)
		if !slices.ContainsFunc(left, func(p intent.Intent) bool { return p.ID == recBucket.ID }) {
			t.Fatalf("s3_bucket_delete in projB closed projA s3_bucket_create receipt")
		}
		if !slices.ContainsFunc(left, func(p intent.Intent) bool { return p.ID == recObj.ID }) {
			t.Fatalf("s3_rm in projB closed projA s3_put receipt")
		}
	})
}

// Regression tests for create retry warnings and deploy receipts:
//   - pendingNote for list-checkable creates points to evo doctor (not falsely
//     claiming that repeating create closes the record when the resource already
//     exists), and never advises searching vm_list for input targets like
//     "image=Ubuntu-24.04";
//   - deploy records its actual VM name on the receipt so doctor checks vm_list
//     by that VM name and closes it when uniquely listed (while respecting
//     AcceptedID when known).
func TestPendingNote_CreateWarningAndDeployTargetConsistency(t *testing.T) {
	const (
		projA = "11111111-1111-4111-8111-111111111111"
		vmA   = "dddddddd-dddd-4ddd-8ddd-ddddddddd021"
		vmB   = "dddddddd-dddd-4ddd-8ddd-ddddddddd022"
	)

	t.Run("pendingNote wording matches create retry contract and avoids input targets", func(t *testing.T) {
		r, _ := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"})
		eng, _ := r.newEngine(nil)

		cases := []struct {
			name        string
			in          intent.Intent
			wantContain []string
			wantAbsent  []string
		}{
			{
				name: "disk_create points to doctor and qualifies repeat",
				in: intent.Intent{
					Tool: "disk_create", Name: "data-del", ProjectID: projA,
					Key: eng.Maker(), PID: exitedPID(t), Ended: true, Sent: true,
				},
				wantContain: []string{`"disk_list"`, `"data-del"`, "evo doctor", "if it is not there", "requires a fresh confirmation"},
				wantAbsent:  []string{"delete"},
			},
			{
				name: "provision with image target uses VM name not image target",
				in: intent.Intent{
					Tool: "provision", Name: "vm-clean", Target: "image=Ubuntu-24.04", ProjectID: projA,
					Key: eng.Maker(), PID: exitedPID(t), Ended: true, Sent: true,
				},
				wantContain: []string{`"vm_list"`, `"vm-clean"`, "evo doctor", "if it is not there"},
				wantAbsent:  []string{"image=Ubuntu-24.04", "delete"},
			},
			{
				name: "deploy with VM name never suggests image target or repeat settlement",
				in: intent.Intent{
					Tool: "deploy", Name: "evo-repeat-deploy", Target: "image=Ubuntu-24.04", ProjectID: projA,
					Key: eng.Maker(), PID: exitedPID(t), Ended: true, Sent: true,
				},
				wantContain: []string{`"vm_list"`, `"evo-repeat-deploy"`, "evo doctor"},
				wantAbsent:  []string{"image=Ubuntu-24.04", "settles it", "delete"},
			},
			{
				name: "legacy nameless deploy with image target never suggests searching vm_list for image=",
				in: intent.Intent{
					Tool: "deploy", Target: "image=Ubuntu-24.04", ProjectID: projA,
					Key: eng.Maker(), PID: exitedPID(t), Ended: true, Sent: true,
				},
				wantContain: []string{`"vm_list"`, "evo doctor"},
				wantAbsent:  []string{"image=Ubuntu-24.04", "settles it", "delete"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				note, _ := r.pendingNote(tc.in, eng)
				for _, want := range tc.wantContain {
					if !strings.Contains(note, want) {
						t.Errorf("pendingNote missing %q:\n%s", want, note)
					}
				}
				for _, bad := range tc.wantAbsent {
					if strings.Contains(strings.ToLower(note), strings.ToLower(bad)) {
						t.Errorf("pendingNote unexpectedly contains %q:\n%s", bad, note)
					}
				}
			})
		}
	})

	t.Run("doctor checks deploy by VM name and respects AcceptedID", func(t *testing.T) {
		r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"})
		dir := intent.Dir(root)
		eng, _ := r.newEngine(nil)

		// Cut deploy without AcceptedID, with VM name and image input target.
		rec, err := intent.Open(dir, intent.Intent{
			Tool: "deploy", Name: "evo-repeat-deploy", Target: "image=Ubuntu-24.04",
			ProjectID: projA, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), Ended: true, Sent: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		// When VM is not listed yet, doctor warns using VM name (never image=Ubuntu-24.04).
		check := doctorCheckWithList(t, r, "vm_list", `{"vms":[]}`)
		if check.Status != CheckWarn || !strings.Contains(check.Detail, "evo-repeat-deploy") || strings.Contains(check.Detail, "image=Ubuntu-24.04") {
			t.Fatalf("doctor before VM listed = %+v", check)
		}
		if len(intent.Pending(dir)) != 1 {
			t.Fatalf("expected receipt %s to stay open before VM is listed", rec.ID)
		}

		// When VM is uniquely listed in vm_list, doctor closes the receipt.
		check = doctorCheckWithList(t, r, "vm_list", `{"vms":[{"id":"`+vmA+`","name":"evo-repeat-deploy","status":"running"}]}`)
		if check.Status != CheckOK || !strings.Contains(check.Detail, "evo-repeat-deploy") || len(intent.Pending(dir)) != 0 {
			t.Fatalf("doctor with listed deploy VM = %+v, pending = %+v", check, intent.Pending(dir))
		}

		// A deploy receipt that already recorded AcceptedID=vmA must NOT close
		// when vm_list only lists a different VM vmB with the same name.
		recID, err := intent.Open(dir, intent.Intent{
			Tool: "deploy", Name: "evo-repeat-deploy", Target: "image=Ubuntu-24.04", AcceptedID: vmA,
			ProjectID: projA, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), Ended: true, Sent: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		check = doctorCheckWithList(t, r, "vm_list", `{"vms":[{"id":"`+vmB+`","name":"evo-repeat-deploy","status":"running"}]}`)
		if check.Status != CheckWarn || !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == recID.ID }) {
			t.Fatalf("doctor closed deploy receipt with AcceptedID=%s on different VM %s: %+v", vmA, vmB, check)
		}
	})
}

// Regression tests for ambiguous name-based create settlement on delete and in
// doctor:
//   - deleting one disk UUID when two open ID-less disk_create receipts share
//     the same name ("alpha") keeps BOTH receipts open and doctor warns about
//     the remaining active disk;
//   - deleting one disk UUID when another active disk with the same name
//     remains in the project keeps even a single ID-less receipt open;
//   - when both an exact-ID receipt and an ID-less receipt share a name,
//     deleting the exact ID closes only the exact-ID receipt;
//   - the same ambiguity guards hold for provision, dns_zone_create,
//     cross-tool disk_create+backup_restore, and list errors (fail closed).
func TestSettleCreatedByDelete_AmbiguousDuplicateNamesKeepReceiptsOpen(t *testing.T) {
	const (
		projA = "11111111-1111-4111-8111-111111111111"
		diskA = "00000000-0000-4000-8000-000000000004"
		diskB = "00000000-0000-4000-8000-000000000054"
		vmA   = "dddddddd-dddd-4ddd-8ddd-ddddddddd101"
		zoneA = "eeeeeeee-eeee-4eee-8eee-eeeeeeeee101"
		zoneB = "eeeeeeee-eeee-4eee-8eee-eeeeeeeee102"
	)

	t.Run("two ID-less disk_create receipts and two alpha disks keep both open through delete and doctor", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		cloud := &namedDeleteCloud{
			disks: map[string]map[string]any{
				diskA: {"id": diskA, "name": "alpha", "project_id": projA, "state": "available", "vms": []any{}},
				diskB: {"id": diskB, "name": "alpha", "project_id": projA, "state": "available", "vms": []any{}},
			},
		}
		r, root := targetRegistryWith(t, cloud, config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"})
		dir := intent.Dir(root)
		eng, _ := r.newEngine(nil)
		t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
		now := t0
		oldClock := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldClock })

		rec1, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", ProjectID: projA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		rec2, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", ProjectID: projA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0.Add(time.Second), Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		now = t0.Add(time.Minute)
		text, failed := r.handlers["disk_delete"](context.Background(), map[string]any{"disk_id": diskA, "confirmed": true})
		if failed || !strings.Contains(text, `"deleted"`) {
			t.Fatalf("disk_delete failed: %s", text)
		}
		if _, ok := cloud.disks[diskB]; !ok {
			t.Fatalf("expected second disk %s to stay active", diskB)
		}
		left := intent.Pending(dir)
		if len(left) != 2 {
			t.Fatalf("pending after deleting first alpha disk = %d (%+v), want 2", len(left), left)
		}
		if !slices.ContainsFunc(left, func(p intent.Intent) bool { return p.ID == rec1.ID }) ||
			!slices.ContainsFunc(left, func(p intent.Intent) bool { return p.ID == rec2.ID }) {
			t.Fatalf("expected both receipts %s and %s to remain open, got %+v", rec1.ID, rec2.ID, left)
		}

		// Running doctor while diskB is the only remaining disk named "alpha"
		// must NOT silently close both ambiguous receipts as OK.
		checks, _ := r.doctorRecords(context.Background(), root, eng, projA)
		warnCount := 0
		sawDiskB := false
		for _, chk := range checks {
			if chk.Name == "pending operation" {
				if chk.Status != CheckWarn {
					t.Errorf("expected doctor pending check to warn for ambiguous alpha receipts, got %+v", chk)
				} else {
					warnCount++
				}
				if strings.Contains(chk.Detail, diskB) {
					sawDiskB = true
				}
			}
		}
		if warnCount != 2 {
			t.Fatalf("expected 2 warning checks from doctor, got %d (%+v)", warnCount, checks)
		}
		if !sawDiskB {
			t.Errorf("expected doctor warning to name remaining active disk %s: %+v", diskB, checks)
		}
		if afterDoc := intent.Pending(dir); len(afterDoc) != 2 {
			t.Fatalf("doctor closed ambiguous receipts: %+v", afterDoc)
		}
	})

	t.Run("single ID-less disk_create stays open when second same-name disk remains active", func(t *testing.T) {
		cloud := &namedDeleteCloud{
			disks: map[string]map[string]any{
				diskA: {"id": diskA, "name": "alpha", "project_id": projA, "state": "available", "vms": []any{}},
				diskB: {"id": diskB, "name": "alpha", "project_id": projA, "state": "available", "vms": []any{}},
			},
		}
		r, root := targetRegistryWith(t, cloud, config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"})
		dir := intent.Dir(root)
		eng, _ := r.newEngine(nil)
		t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
		now := t0
		oldClock := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldClock })

		rec, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", ProjectID: projA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		now = t0.Add(time.Minute)
		text, failed := r.handlers["disk_delete"](context.Background(), map[string]any{"disk_id": diskA, "confirmed": true})
		if failed || !strings.Contains(text, `"deleted"`) {
			t.Fatalf("disk_delete failed: %s", text)
		}
		left := intent.Pending(dir)
		if len(left) != 1 || left[0].ID != rec.ID {
			t.Fatalf("pending = %+v, want receipt %s open while %s remains active", left, rec.ID, diskB)
		}
	})

	t.Run("exact-ID receipt and ID-less receipt sharing name close only exact-ID receipt", func(t *testing.T) {
		cloud := &namedDeleteCloud{
			disks: map[string]map[string]any{
				diskA: {"id": diskA, "name": "alpha", "project_id": projA, "state": "available", "vms": []any{}},
			},
		}
		r, root := targetRegistryWith(t, cloud, config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"})
		dir := intent.Dir(root)
		eng, _ := r.newEngine(nil)
		t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
		now := t0
		oldClock := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldClock })

		recExact, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", AcceptedID: diskA, ProjectID: projA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		recNameless, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", ProjectID: projA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0.Add(time.Second), Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		now = t0.Add(time.Minute)
		if text, failed := r.handlers["disk_delete"](context.Background(), map[string]any{"disk_id": diskA, "confirmed": true}); failed {
			t.Fatalf("disk_delete failed: %s", text)
		}
		left := intent.Pending(dir)
		if len(left) != 1 || left[0].ID != recNameless.ID {
			t.Fatalf("pending = %+v, want only ID-less %s open (closed exact %s)", left, recNameless.ID, recExact.ID)
		}
	})

	t.Run("doctor closes exact-ID receipt into history.Found then new Registry deletes disk keeping ID-less receipt open", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		diskUpper := strings.ToUpper(diskA)
		cloud := &namedDeleteCloud{
			disks: map[string]map[string]any{
				diskA: {"id": diskA, "name": "alpha", "project_id": projA, "state": "available", "vms": []any{}},
			},
		}
		cfg := config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"}
		r1, root := targetRegistryWith(t, cloud, cfg)
		dir := intent.Dir(root)
		eng1, _ := r1.newEngine(nil)
		t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
		now := t0
		oldClock := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldClock })

		recExact, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", AcceptedID: diskUpper, ProjectID: projA,
			Key: eng1.Maker(), KeyFingerprint: makerFingerprint(eng1),
			PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		recNameless, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", ProjectID: projA,
			Key: eng1.Maker(), KeyFingerprint: makerFingerprint(eng1),
			PID: exitedPID(t), StartedAt: t0.Add(time.Second), Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Step 1: doctor closes exact-ID receipt into history.Found, leaving ID-less receipt open.
		now = t0.Add(time.Minute)
		checks, _ := r1.doctorRecords(t.Context(), root, eng1, projA)
		leftAfterDoctor := intent.Pending(dir)
		if len(leftAfterDoctor) != 1 || leftAfterDoctor[0].ID != recNameless.ID {
			t.Fatalf("after doctor: pending = %+v, want only ID-less %s open (closed exact %s); checks=%+v",
				leftAfterDoctor, recNameless.ID, recExact.ID, checks)
		}

		// Step 2: fresh Registry deletes the first disk; ID-less receipt MUST stay open because
		// history.Found already recorded diskA for recExact.ID.
		r2 := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config:   cfg,
				Auth:     staticToken{},
				Cloud:    cloud,
				Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
				StateDir: root,
			}, nil
		})
		r2.SetStateDir(root)

		now = t0.Add(2 * time.Minute)
		if text, failed := r2.handlers["disk_delete"](context.Background(), map[string]any{"disk_id": diskA, "confirmed": true}); failed {
			t.Fatalf("disk_delete in fresh Registry failed: %s", text)
		}
		leftAfterDelete := intent.Pending(dir)
		if len(leftAfterDelete) != 1 || leftAfterDelete[0].ID != recNameless.ID {
			t.Fatalf("after delete in fresh Registry: pending = %+v, want ID-less receipt %s to remain open", leftAfterDelete, recNameless.ID)
		}
	})

	t.Run("incomplete disk_list matrix keeps ID-less receipt open on delete while complete list closes it", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			listStatus int
			page1      string
			page2      string
			page2Code  int
			wantClosed bool
		}{
			{
				name:       "missing_total",
				listStatus: http.StatusOK,
				page1:      `{"items":[]}`,
				wantClosed: false,
			},
			{
				name:       "null_items",
				listStatus: http.StatusOK,
				page1:      `{"items":null,"total":0}`,
				wantClosed: false,
			},
			{
				name:       "corrupt_row",
				listStatus: http.StatusOK,
				page1:      `{"items":[null],"total":1}`,
				wantClosed: false,
			},
			{
				name:       "second_same_name_on_unavailable_page",
				listStatus: http.StatusOK,
				page1:      `{"items":[{"id":"00000000-0000-4000-8000-0000000000d9","name":"other","state":"available"}],"total":2}`,
				page2:      `{"message":"unavailable"}`,
				page2Code:  http.StatusServiceUnavailable,
				wantClosed: false,
			},
			{
				name:       "complete_empty_list_closes",
				listStatus: http.StatusOK,
				page1:      `{"items":[],"total":0}`,
				wantClosed: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(config.EnvConfigDir, t.TempDir())
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disks/"+diskA:
						_, _ = w.Write([]byte(`{"id":"` + diskA + `","name":"alpha","project_id":"` + projA + `","state":"available","vms":[]}`))
					case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/disks/"+diskA:
						w.WriteHeader(http.StatusNoContent)
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disks":
						if r.URL.Query().Get("offset") != "" && tc.page2 != "" {
							w.WriteHeader(tc.page2Code)
							_, _ = w.Write([]byte(tc.page2))
							return
						}
						w.WriteHeader(tc.listStatus)
						_, _ = w.Write([]byte(tc.page1))
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
				cfg := config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"}
				r, root := targetRegistryWith(t, adapter, cfg)
				dir := intent.Dir(root)
				eng, _ := r.newEngine(nil)
				t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
				now := t0
				oldClock := clock.Now
				clock.Now = func() time.Time { return now }
				t.Cleanup(func() { clock.Now = oldClock })

				rec, err := intent.Open(dir, intent.Intent{
					Tool: "disk_create", Name: "alpha", ProjectID: projA,
					Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
					PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true, Counts: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				now = t0.Add(time.Minute)
				if text, failed := r.handlers["disk_delete"](context.Background(), map[string]any{"disk_id": diskA, "confirmed": true}); failed {
					t.Fatalf("disk_delete failed: %s", text)
				}
				left := intent.Pending(dir)
				if tc.wantClosed {
					if len(left) != 0 {
						t.Fatalf("expected receipt %s closed on complete list, got %+v", rec.ID, left)
					}
				} else if len(left) != 1 || left[0].ID != rec.ID {
					t.Fatalf("expected receipt %s to remain open on %s, got %+v", rec.ID, tc.name, left)
				}
			})
		}
	})

	t.Run("two ID-less provision receipts keep both open on single VM delete", func(t *testing.T) {
		cloud := &namedDeleteCloud{
			vms: []*provision.VM{{ID: vmA, Name: "alpha", Status: "active"}},
		}
		r, root := targetRegistryWith(t, cloud, config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"})
		dir := intent.Dir(root)
		eng, _ := r.newEngine(nil)
		t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
		now := t0
		oldClock := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldClock })

		for i := range 2 {
			if _, err := intent.Open(dir, intent.Intent{
				Tool: "provision", Name: "alpha", ProjectID: projA,
				Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
				PID: exitedPID(t), StartedAt: t0.Add(time.Duration(i) * time.Second), Sent: true, Ended: true, Counts: true,
			}); err != nil {
				t.Fatal(err)
			}
		}
		now = t0.Add(time.Minute)
		if text, failed := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmA, "confirmed": true}); failed {
			t.Fatalf("destroy failed: %s", text)
		}
		if left := intent.Pending(dir); len(left) != 2 {
			t.Fatalf("pending = %+v, want both ID-less provision receipts open", left)
		}
	})

	t.Run("dns_zone_create ambiguity and single-zone control", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			receipts    int
			zonesReply  string
			wantPending int
		}{
			{"two receipts stay open", 2, `{"zones":[]}`, 2},
			{"one receipt with remaining same-name zone stays open", 1, `{"zones":[{"id":"` + zoneB + `","name":"Friendly","domain":"other.example.","state":"active"}]}`, 1},
			{"one receipt with no remaining same-name zone closes", 1, `{"zones":[]}`, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"})
				r.Wrap("dns_zones", func(Handler) Handler {
					return func(context.Context, map[string]any) (string, bool) {
						return tc.zonesReply, false
					}
				})
				dir := intent.Dir(root)
				eng, _ := r.newEngine(nil)
				t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
				now := t0
				oldClock := clock.Now
				clock.Now = func() time.Time { return now }
				t.Cleanup(func() { clock.Now = oldClock })

				for i := range tc.receipts {
					if _, err := intent.Open(dir, intent.Intent{
						Tool: "dns_zone_create", Name: "Friendly", ProjectID: projA,
						Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
						PID: exitedPID(t), StartedAt: t0.Add(time.Duration(i) * time.Second), Sent: true, Ended: true, Counts: true,
					}); err != nil {
						t.Fatal(err)
					}
				}
				now = t0.Add(time.Minute)
				delTool, _ := r.Lookup("dns_zone_delete")
				del := r.intended(delTool, func(ctx context.Context, _ map[string]any) (string, bool) {
					noteDeletedTarget(ctx, projA, []string{"Friendly", "example.com."}, "")
					_ = httpretry.NoteWrite(ctx)
					return `{"status":"deleted","id":"` + zoneA + `"}`, false
				})
				if text, failed := del(context.Background(), map[string]any{"id": zoneA, "confirmed": true}); failed {
					t.Fatalf("dns_zone_delete failed: %s", text)
				}
				if left := intent.Pending(dir); len(left) != tc.wantPending {
					t.Fatalf("pending = %d (%+v), want %d", len(left), left, tc.wantPending)
				}
			})
		}
	})

	t.Run("disk_create and backup_restore sharing name alpha keep both open on single delete", func(t *testing.T) {
		cloud := &namedDeleteCloud{
			disks: map[string]map[string]any{
				diskA: {"id": diskA, "name": "alpha", "project_id": projA, "state": "available", "vms": []any{}},
			},
		}
		r, root := targetRegistryWith(t, cloud, config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"})
		dir := intent.Dir(root)
		eng, _ := r.newEngine(nil)
		t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
		now := t0
		oldClock := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldClock })

		if _, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", ProjectID: projA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true, Counts: true,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := intent.Open(dir, intent.Intent{
			Tool: "backup_restore", Name: "alpha", Target: "backup_id=aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", ProjectID: projA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0.Add(time.Second), Sent: true, Ended: true, Counts: true,
		}); err != nil {
			t.Fatal(err)
		}
		now = t0.Add(time.Minute)
		if text, failed := r.handlers["disk_delete"](context.Background(), map[string]any{"disk_id": diskA, "confirmed": true}); failed {
			t.Fatalf("disk_delete failed: %s", text)
		}
		if left := intent.Pending(dir); len(left) != 2 {
			t.Fatalf("pending = %+v, want both disk_create and backup_restore receipts open", left)
		}
	})

	t.Run("disk_list failure fails closed for ID-less name fallback", func(t *testing.T) {
		cloud := &namedDeleteCloud{
			disks: map[string]map[string]any{
				diskA: {"id": diskA, "name": "alpha", "project_id": projA, "state": "available", "vms": []any{}},
			},
		}
		r, root := targetRegistryWith(t, cloud, config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"})
		r.Wrap("disk_list", func(Handler) Handler {
			return func(context.Context, map[string]any) (string, bool) {
				return `{"status":"error","reason":"API_UNREACHABLE","error":"timeout"}`, true
			}
		})
		dir := intent.Dir(root)
		eng, _ := r.newEngine(nil)
		t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
		now := t0
		oldClock := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldClock })

		rec, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", ProjectID: projA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		now = t0.Add(time.Minute)
		if text, failed := r.handlers["disk_delete"](context.Background(), map[string]any{"disk_id": diskA, "confirmed": true}); failed {
			t.Fatalf("disk_delete failed: %s", text)
		}
		if left := intent.Pending(dir); len(left) != 1 || left[0].ID != rec.ID {
			t.Fatalf("expected receipt %s to remain open when disk_list fails, got %+v", rec.ID, left)
		}
	})
}

// Regression tests for settling a held provision receipt (wait=false,
// status=creating, target=vm_id=<uuid>) on confirmed full VM deletion (with
// default or release_ip=false when no cleanup remains), while preserving all
// negative controls (other UUID, already_deleted, cleanup_pending, other
// project, other key).
func TestSettleCreatedByDelete_HeldProvisionWithVMID(t *testing.T) {
	const (
		projA   = "11111111-1111-4111-8111-111111111111"
		projB   = "22222222-2222-4222-8222-222222222222"
		vmMine  = "dddddddd-dddd-4ddd-8ddd-ddddddddd201"
		vmOther = "dddddddd-dddd-4ddd-8ddd-ddddddddd202"
	)

	t.Run("confirmed destroy closes held provision even when VM was renamed", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		cloud := &namedDeleteCloud{
			vms: []*provision.VM{{ID: vmMine, Name: "renamed-alpha", Status: "active"}},
		}
		r, root := targetRegistryWith(t, cloud, config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"})
		dir := intent.Dir(root)
		t0 := time.Date(2026, 12, 12, 11, 0, 0, 0, time.UTC)
		now := t0
		oldClock := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldClock })

		// Simulate provision --wait=false returning status=creating with next_tool=provision.
		provTool, _ := r.Lookup("provision")
		creatingAns := `{"status":"creating","vm_id":"` + vmMine + `","vm_status":"creating","name":"alpha","next_tool":"provision","next_args":{"name":"alpha","vm_id":"` + vmMine + `","confirmed":true}}`
		if text, failed := r.intended(provTool, func(ctx context.Context, _ map[string]any) (string, bool) {
			_ = httpretry.NoteWrite(ctx)
			return creatingAns, false
		})(context.Background(), map[string]any{"name": "alpha", "wait": false, "confirmed": true}); failed {
			t.Fatalf("provision failed: %s", text)
		}
		pending := intent.Pending(dir)
		if len(pending) != 1 || !pending[0].Held || pending[0].Target != "vm_id="+vmMine || pending[0].AcceptedID != vmMine {
			t.Fatalf("expected 1 held provision receipt with target=vm_id=%s, got %+v", vmMine, pending)
		}
		recID := pending[0].ID

		now = t0.Add(time.Minute)
		if text, failed := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmMine, "confirmed": true}); failed || !strings.Contains(text, `"ok"`) {
			t.Fatalf("destroy failed: %s", text)
		}
		if left := intent.Pending(dir); len(left) != 0 {
			t.Fatalf("held provision receipt remained open after confirmed destroy: %+v", left)
		}
		lines, _ := historyOf(t, root)
		if !slices.ContainsFunc(lines, func(l history.Line) bool {
			return l.IntentID == recID && l.Tool == "provision" && l.Outcome == history.Deleted && l.ResourceID == vmMine
		}) {
			t.Errorf("journal missing deleted line for held provision %s (vm %s): %+v", recID, vmMine, lines)
		}
	})

	t.Run("held destroy continuation closes held provision", func(t *testing.T) {
		r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"})
		dir := intent.Dir(root)
		t0 := time.Date(2026, 12, 12, 11, 30, 0, 0, time.UTC)
		now := t0
		oldClock := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = oldClock })

		eng, _ := r.newEngine(nil)
		if _, err := intent.Open(dir, intent.Intent{
			Tool: "provision", Name: "alpha", Target: "vm_id=" + vmMine, AcceptedID: vmMine,
			ProjectID: projA, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0, Held: true, Sent: true,
		}); err != nil {
			t.Fatal(err)
		}

		destroyTool, _ := r.Lookup("destroy")
		now = t0.Add(time.Minute)
		firstAns := `{"status":"deleting","vm_id":"` + vmMine + `","cleanup_pending":true,"next_tool":"destroy","next_args":{"vm_id":"` + vmMine + `","confirmed":true}}`
		if text, failed := r.intended(destroyTool, func(ctx context.Context, _ map[string]any) (string, bool) {
			_ = httpretry.NoteWrite(ctx)
			return firstAns, false
		})(context.Background(), map[string]any{"vm_id": vmMine, "confirmed": true}); failed {
			t.Fatalf("first destroy failed: %s", text)
		}
		if len(intent.Pending(dir)) != 2 {
			t.Fatalf("expected held provision + held destroy, got %+v", intent.Pending(dir))
		}

		now = now.Add(time.Minute)
		if text, failed := r.intended(destroyTool, func(ctx context.Context, _ map[string]any) (string, bool) {
			_ = httpretry.NoteWrite(ctx)
			return `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`, false
		})(context.Background(), map[string]any{"vm_id": vmMine, "confirmed": true}); failed {
			t.Fatalf("continuation destroy failed: %s", text)
		}
		if left := intent.Pending(dir); len(left) != 0 {
			t.Fatalf("expected both held destroy and held provision to close, got %+v", left)
		}
	})

	t.Run("negative controls keep held provision open", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			deleteProj  string
			deleteKeyID string
			deleteArgs  map[string]any
			deleteOut   string
		}{
			{
				name:       "other VM UUID",
				deleteProj: projA,
				deleteArgs: map[string]any{"vm_id": vmOther, "confirmed": true},
				deleteOut:  `{"status":"ok","deleted_vm":"` + vmOther + `","cleanup_pending":false}`,
			},
			{
				name:       "already_deleted",
				deleteProj: projA,
				deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
				deleteOut:  `{"status":"already_deleted","deleted_vm":"` + vmMine + `"}`,
			},
			{
				name:       "cleanup_pending true",
				deleteProj: projA,
				deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
				deleteOut:  `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":true}`,
			},
			{
				name:       "different project",
				deleteProj: projB,
				deleteArgs: map[string]any{"vm_id": vmMine, "confirmed": true},
				deleteOut:  `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			},
			{
				name:        "different key",
				deleteProj:  projA,
				deleteKeyID: "k-other-9999",
				deleteArgs:  map[string]any{"vm_id": vmMine, "confirmed": true},
				deleteOut:   `{"status":"ok","deleted_vm":"` + vmMine + `","cleanup_pending":false}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				createCfg := config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"}
				deleteCfg := config.Config{ProjectID: tc.deleteProj, KeyID: firstNonEmptyStr(tc.deleteKeyID, "k-1"), Secret: "s"}
				r, root := targetRegistryWith(t, &goneCloud{}, deleteCfg)
				dir := intent.Dir(root)
				t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
				now := t0
				oldClock := clock.Now
				clock.Now = func() time.Time { return now }
				t.Cleanup(func() { clock.Now = oldClock })

				createEng := &engine.Engine{Config: createCfg}
				rec, err := intent.Open(dir, intent.Intent{
					Tool: "provision", Name: "alpha", Target: "vm_id=" + vmMine, AcceptedID: vmMine,
					ProjectID: projA, Key: createEng.Maker(), KeyFingerprint: makerFingerprint(createEng),
					PID: exitedPID(t), StartedAt: t0, Held: true, Sent: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				now = t0.Add(time.Minute)
				destroyTool, _ := r.Lookup("destroy")
				r.intended(destroyTool, func(ctx context.Context, _ map[string]any) (string, bool) {
					_ = httpretry.NoteWrite(ctx)
					return tc.deleteOut, false
				})(context.Background(), tc.deleteArgs)

				left := intent.Pending(dir)
				if len(left) != 1 || left[0].ID != rec.ID {
					t.Fatalf("negative control %q closed held provision %s: %+v", tc.name, rec.ID, left)
				}
			})
		}
	})
}

// Creates with specialized identity matchers (observe / checkList) must never
// fall back to name-only settlement in settleCreatedByDelete: deleting a
// same-named foreign resource leaves an ID-less receipt open, whereas deleting
// a confirmed matching ID still settles an exact-ID receipt.
func TestSettleCreatedByDelete_SpecializedMatchersSkipNameFallback(t *testing.T) {
	const (
		projA     = "11111111-1111-4111-8111-111111111111"
		azA       = "22222222-2222-4222-8222-222222222201"
		vmA       = "33333333-3333-4333-8333-333333333301"
		ownID     = "44444444-4444-4444-8444-444444444401"
		foreignID = "44444444-4444-4444-8444-444444444402"
	)

	for _, tc := range []struct {
		name       string
		createTool string
		deleteTool string
		deleteArg  string
		target     string
		resName    string
		listTool   string
		listResp   string
	}{
		{
			name:       "snat_create keeps ID-less receipt open on same-named foreign delete",
			createTool: "snat_create",
			deleteTool: "snat_delete",
			deleteArg:  "id",
			target:     "availability_zone_id=" + azA,
			resName:    "gw-shared",
			listTool:   "snat_list",
			listResp:   `{"nat_gateways":[]}`,
		},
		{
			name:       "backup_create keeps ID-less receipt open on same-named foreign delete",
			createTool: "backup_create",
			deleteTool: "backup_delete",
			deleteArg:  "backup_id",
			target:     "vm_id=" + vmA,
			resName:    "bkp-shared",
			listTool:   "backup_list",
			listResp:   `{"backups":[]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: projA, KeyID: "k-1", Secret: "s"})
			r.Wrap(tc.listTool, func(Handler) Handler {
				return func(context.Context, map[string]any) (string, bool) {
					return tc.listResp, false
				}
			})
			dir := intent.Dir(root)
			eng, _ := r.newEngine(nil)
			t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
			now := t0
			oldClock := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = oldClock })

			idLess, err := intent.Open(dir, intent.Intent{
				Tool: tc.createTool, Name: tc.resName, Target: tc.target,
				ProjectID: projA, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
				PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			withID, err := intent.Open(dir, intent.Intent{
				Tool: tc.createTool, Name: tc.resName, Target: tc.target, AcceptedID: ownID,
				ProjectID: projA, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
				PID: exitedPID(t), StartedAt: t0.Add(time.Second), Sent: true, Ended: true,
			})
			if err != nil {
				t.Fatal(err)
			}

			delTool, _ := r.Lookup(tc.deleteTool)

			// Deleting a same-named foreign ID must close neither receipt.
			now = t0.Add(time.Minute)
			r.intended(delTool, func(ctx context.Context, _ map[string]any) (string, bool) {
				noteDeletedTarget(ctx, projA, []string{tc.resName}, "")
				_ = httpretry.NoteWrite(ctx)
				return `{"status":"deleted","` + tc.deleteArg + `":"` + foreignID + `"}`, false
			})(context.Background(), map[string]any{tc.deleteArg: foreignID, "confirmed": true})

			left := intent.Pending(dir)
			if len(left) != 2 {
				t.Fatalf("same-named foreign delete must keep both receipts open, got %+v", left)
			}

			// Deleting the exact confirmed ownID closes only the exact-ID receipt;
			// the ID-less receipt stays open for the tool's specialized path.
			now = t0.Add(2 * time.Minute)
			r.intended(delTool, func(ctx context.Context, _ map[string]any) (string, bool) {
				noteDeletedTarget(ctx, projA, []string{tc.resName}, "")
				_ = httpretry.NoteWrite(ctx)
				return `{"status":"deleted","` + tc.deleteArg + `":"` + ownID + `"}`, false
			})(context.Background(), map[string]any{tc.deleteArg: ownID, "confirmed": true})

			left = intent.Pending(dir)
			if len(left) != 1 || left[0].ID != idLess.ID {
				t.Fatalf("pending after exact-ID delete = %+v, want only ID-less %s (closed %s)", left, idLess.ID, withID.ID)
			}
		})
	}
}

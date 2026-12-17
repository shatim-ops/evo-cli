// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/stack"
)

// Malformed rows (missing name, empty name, missing ID, wrong field
// type) and unavailable next pages must fail closed for name-based matching in
// doctor, settleCreatedByDelete, reviewProvisionRetry, and stack_destroy while
// preserving exact-ID matching.
func TestRowValidityAndListCompletenessMatrix(t *testing.T) {
	const (
		proj  = "00000019-2001-4001-8001-000000000001"
		idA   = "00000019-2001-4001-8001-00000000000a"
		idB   = "00000019-2001-4001-8001-00000000000b"
		idDel = "00000019-2001-4001-8001-00000000000d"
	)

	malformedPayloads := []struct {
		name      string
		disksJSON string
		vmsJSON   string
	}{
		{
			name:      "second_row_missing_name",
			disksJSON: `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"id":"` + idB + `","state":"available"}]}`,
			vmsJSON:   `{"vms":[{"id":"` + idA + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"` + idB + `","state":"running","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:      "second_row_empty_name",
			disksJSON: `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"id":"` + idB + `","name":"","state":"available"}]}`,
			vmsJSON:   `{"vms":[{"id":"` + idA + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"` + idB + `","name":"","state":"running","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:      "second_row_missing_id",
			disksJSON: `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"name":"other","state":"available"}]}`,
			vmsJSON:   `{"vms":[{"id":"` + idA + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"name":"other","state":"running","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:      "second_row_bad_name_type",
			disksJSON: `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"id":"` + idB + `","name":123,"state":"available"}]}`,
			vmsJSON:   `{"vms":[{"id":"` + idA + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"` + idB + `","name":123,"state":"running","created_time":"2026-12-16T12:01:00Z"}]}`,
		},
		{
			name:      "second_row_bad_status_type",
			disksJSON: `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"id":"` + idB + `","name":"other","state":456}]}`,
			vmsJSON:   `{"vms":[{"id":"` + idA + `","name":"alpha","state":"running","created_time":"2026-12-16T12:01:00Z"},{"id":"` + idB + `","name":"other","state":456,"created_time":"2026-12-16T12:01:00Z"}]}`,
		},
	}

	for i, tc := range malformedPayloads {
		t.Run("doctor_name_only_stays_open/"+tc.name, func(t *testing.T) {
			r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
			r.Wrap("disk_list", func(Handler) Handler {
				return func(context.Context, map[string]any) (string, bool) { return tc.disksJSON, false }
			})
			eng, _ := r.newEngine(nil)
			dir := intent.Dir(root)
			if _, err := intent.Open(dir, intent.Intent{
				Tool: "disk_create", Name: "alpha", ProjectID: proj,
				Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
				PID: exitedPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
				Sent: true, Ended: true, Counts: true,
			}); err != nil {
				t.Fatal(err)
			}
			_, _ = r.doctorRecords(context.Background(), root, eng, proj)
			if left := intent.Pending(dir); len(left) != 1 {
				t.Fatalf("doctor closed ID-less receipt despite %s: left=%d", tc.name, len(left))
			}
		})

		t.Run("settleCreatedByDelete_stays_open/"+tc.name, func(t *testing.T) {
			r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
			// Replace alpha with idDel (already deleted) so only the malformed second row remains.
			remaining := strings.ReplaceAll(tc.disksJSON, idA, idDel)
			r.Wrap("disk_list", func(Handler) Handler {
				return func(context.Context, map[string]any) (string, bool) { return remaining, false }
			})
			eng, _ := r.newEngine(nil)
			dir := intent.Dir(root)
			t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
			now := t0
			prevClock := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = prevClock })

			if _, err := intent.Open(dir, intent.Intent{
				Tool: "disk_create", Name: "alpha", ProjectID: proj,
				Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
				PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true, Counts: true,
			}); err != nil {
				t.Fatal(err)
			}
			now = t0.Add(time.Minute)
			delTool, _ := r.Lookup("disk_delete")
			del := r.intended(delTool, func(ctx context.Context, _ map[string]any) (string, bool) {
				noteDeletedTarget(ctx, proj, []string{"alpha"}, "")
				_ = httpretry.NoteWrite(ctx)
				return `{"status":"deleted","disk_id":"` + idDel + `"}`, false
			})
			if text, isErr := del(context.Background(), map[string]any{"disk_id": idDel, "confirmed": true}); isErr {
				t.Fatalf("disk_delete failed: %s", text)
			}
			if left := intent.Pending(dir); len(left) != 1 {
				t.Fatalf("settleCreatedByDelete closed ID-less receipt despite %s: left=%d", tc.name, len(left))
			}
		})

		t.Run("reviewProvisionRetry_stays_open/"+tc.name, func(t *testing.T) {
			r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
			r.Wrap("vm_list", func(Handler) Handler {
				return func(context.Context, map[string]any) (string, bool) { return tc.vmsJSON, false }
			})
			eng, _ := r.newEngine(nil)
			dir := intent.Dir(root)
			if _, err := intent.Open(dir, intent.Intent{
				Tool: "provision", Name: "alpha", ProjectID: proj,
				Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
				PID: exitedPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
				Sent: true, Ended: true, Counts: true,
			}); err != nil {
				t.Fatal(err)
			}
			provTool, _ := r.Lookup("provision")
			decision := reviewProvisionRetry(context.Background(), r, provTool, map[string]any{"name": "alpha", "confirmed": true}, "", true,
				func(context.Context, map[string]any) (string, bool) {
					return `{"status":"confirmation_required","message":"preview"}`, false
				})
			if decision == "" {
				t.Fatalf("reviewProvisionRetry allowed retry despite %s", tc.name)
			}
			if left := intent.Pending(dir); len(left) != 1 {
				t.Fatalf("reviewProvisionRetry closed ID-less receipt despite %s: left=%d", tc.name, len(left))
			}
		})

		t.Run("stack_destroy_forbids_auto_delete/"+tc.name, func(t *testing.T) {
			stackHome(t)
			r, _ := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
			r.Wrap("vm_list", func(Handler) Handler {
				return func(context.Context, map[string]any) (string, bool) { return tc.vmsJSON, false }
			})
			var deletes atomic.Int32
			r.Wrap("destroy", func(Handler) Handler {
				return func(context.Context, map[string]any) (string, bool) {
					deletes.Add(1)
					return `{"status":"deleted"}`, false
				}
			})
			job := &stack.Job{
				ID:        fmt.Sprintf("stk-00000002%02x", i),
				ProjectID: proj,
				Status:    "failed",
				Outputs:   map[string]string{},
				Steps: []*stack.Step{{
					Key:            "vm:0",
					Tool:           "provision",
					Args:           map[string]any{"name": "alpha"},
					Status:         "running",
					StartedAt:      time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
					UnknownOutcome: true,
				}},
			}
			if err := job.Save(); err != nil {
				t.Fatal(err)
			}
			out, text, isErr := callNamed(t, r, "stack_destroy", map[string]any{"job_id": job.ID, "confirmed": true})
			if !isErr || out["status"] != "destroy_failed" {
				t.Fatalf("stack_destroy expected destroy_failed for %s, got isErr=%v text=%s", tc.name, isErr, text)
			}
			if deletes.Load() != 0 {
				t.Fatalf("stack_destroy sent %d DELETE calls despite %s", deletes.Load(), tc.name)
			}
		})
	}

	t.Run("exact_id_match_preserved_when_other_row_has_empty_name", func(t *testing.T) {
		r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
		r.Wrap("disk_list", func(Handler) Handler {
			return func(context.Context, map[string]any) (string, bool) {
				return `{"disks":[{"id":"` + idA + `","name":"alpha","state":"available"},{"id":"` + idB + `","name":"","state":"available"}]}`, false
			}
		})
		eng, _ := r.newEngine(nil)
		dir := intent.Dir(root)
		if _, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "alpha", ProjectID: proj, AcceptedID: idA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
			Sent: true, Ended: true, Counts: true,
		}); err != nil {
			t.Fatal(err)
		}
		_, _ = r.doctorRecords(context.Background(), root, eng, proj)
		if left := intent.Pending(dir); len(left) != 0 {
			t.Fatalf("exact-ID doctor match should still close receipt, left=%d", len(left))
		}
	})

	t.Run("stack_destroy_unavailable_next_page_forbids_auto_delete", func(t *testing.T) {
		stackHome(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/v1/vms" {
				if r.URL.Query().Get("offset") == "100" {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, `{"message":"page 2 unavailable"}`)
					return
				}
				items := make([]map[string]any, 100)
				items[0] = map[string]any{"id": idA, "name": "alpha", "state": "running", "created_time": "2026-12-16T12:01:00Z"}
				for i := 1; i < 100; i++ {
					items[i] = map[string]any{
						"id":           fmt.Sprintf("00000019-2001-4001-8001-%012d", i+10),
						"name":         fmt.Sprintf("other-%d", i),
						"state":        "running",
						"created_time": "2026-12-16T12:01:00Z",
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "total": 101})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(srv.Close)

		cloud := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
		r, _ := targetRegistryWith(t, cloud, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
		var deletes atomic.Int32
		r.Wrap("destroy", func(Handler) Handler {
			return func(context.Context, map[string]any) (string, bool) {
				deletes.Add(1)
				return `{"status":"deleted"}`, false
			}
		})
		job := &stack.Job{
			ID:        "stk-0000000299",
			ProjectID: proj,
			Status:    "failed",
			Outputs:   map[string]string{},
			Steps: []*stack.Step{{
				Key:       "vm:0",
				Tool:      "provision",
				Args:      map[string]any{"name": "alpha"},
				Status:    "running",
				StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
			}},
		}
		if err := job.Save(); err != nil {
			t.Fatal(err)
		}
		out, text, isErr := callNamed(t, r, "stack_destroy", map[string]any{"job_id": job.ID, "confirmed": true})
		if !isErr || out["status"] != "destroy_failed" {
			t.Fatalf("stack_destroy expected destroy_failed when page 2 fails, got isErr=%v text=%s", isErr, text)
		}
		if deletes.Load() != 0 {
			t.Fatalf("stack_destroy sent %d DELETE calls when page 2 failed", deletes.Load())
		}
	})
}

// When a create receipt already has its own history.Found(A) written to the
// journal (e.g. because unlink failed after journal write), a subsequent
// doctor / settleCreatedByDelete / reviewProvisionRetry in a fresh Registry
// where resource A was replaced by namesake B must never bind the receipt to B
// or write Found(B) for that IntentID.
func TestOwnFoundAfterUnlinkFailureNeverRebindsToNamesakeB(t *testing.T) {
	const (
		proj = "00000019-3001-4001-8001-000000000001"
		resA = "00000019-3001-4001-8001-00000000000a"
		resB = "00000019-3001-4001-8001-00000000000b"
	)

	t.Run("doctor_disk_never_writes_Found_B", func(t *testing.T) {
		r1, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
		eng, _ := r1.newEngine(nil)
		dir := intent.Dir(root)
		rec, err := intent.Open(dir, intent.Intent{
			Tool: "disk_create", Name: "shared-disk", ProjectID: proj,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
			Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Simulate prior doctor writing Found(A) followed by unlink failure (receipt still on disk).
		if err := history.AppendDurable(history.DirOf(dir), history.Line{
			Time:           time.Date(2026, 12, 16, 12, 1, 0, 0, time.UTC).Format(time.RFC3339),
			Tool:           rec.Tool,
			Surface:        "cli",
			ProjectID:      proj,
			Name:           rec.Name,
			Kind:           "disk",
			ResourceID:     resA,
			Outcome:        history.Found,
			IntentID:       rec.ID,
			Key:            rec.Key,
			KeyFingerprint: rec.KeyFingerprint,
		}); err != nil {
			t.Fatal(err)
		}

		// Fresh Registry sees resource B (same name, different ID) instead of A.
		r2 := New(r1.newEngine)
		r2.SetStateDir(root)
		r2.Wrap("disk_list", func(Handler) Handler {
			return func(context.Context, map[string]any) (string, bool) {
				return `{"disks":[{"id":"` + resB + `","name":"shared-disk","state":"available"}]}`, false
			}
		})
		eng2, _ := r2.newEngine(nil)
		_, _ = r2.doctorRecords(context.Background(), root, eng2, proj)

		j, err := history.ReadSelected(history.DirOf(dir), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range j.Lines {
			if l.IntentID == rec.ID && l.Outcome == history.Found && sameResourceID(l.ResourceID, resB) {
				t.Fatalf("doctor wrote Found(%s) for original IntentID %s after unlink failure: %+v", resB, rec.ID, j.Lines)
			}
		}
		// Idempotent close should have removed the leftover file cleanly.
		if left := intent.Pending(dir); len(left) != 0 {
			t.Fatalf("expected idempotent unlink of already-Found receipt, left=%d", len(left))
		}
	})

	t.Run("settleCreatedByDelete_and_reviewProvisionRetry_never_bind_to_B", func(t *testing.T) {
		r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
		r.Wrap("vm_list", func(Handler) Handler {
			return func(context.Context, map[string]any) (string, bool) {
				return `{"vms":[{"id":"` + resB + `","name":"shared-vm","state":"running"}]}`, false
			}
		})
		eng, _ := r.newEngine(nil)
		dir := intent.Dir(root)
		rec, err := intent.Open(dir, intent.Intent{
			Tool: "provision", Name: "shared-vm", ProjectID: proj,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
			Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := history.AppendDurable(history.DirOf(dir), history.Line{
			Time:       time.Date(2026, 12, 16, 12, 1, 0, 0, time.UTC).Format(time.RFC3339),
			Tool:       rec.Tool,
			Surface:    "cli",
			ProjectID:  proj,
			Name:       rec.Name,
			Kind:       "vm",
			ResourceID: resA,
			Outcome:    history.Found,
			IntentID:   rec.ID,
			Key:        rec.Key,
		}); err != nil {
			t.Fatal(err)
		}

		// reviewProvisionRetry must NOT close rec against B or write Found(B).
		provTool, _ := r.Lookup("provision")
		_ = reviewProvisionRetry(context.Background(), r, provTool, map[string]any{"name": "shared-vm", "confirmed": true}, "", true,
			func(context.Context, map[string]any) (string, bool) {
				return `{"status":"confirmation_required","message":"preview"}`, false
			})
		if left := intent.Pending(dir); len(left) != 1 {
			t.Fatalf("reviewProvisionRetry should keep receipt open when only B is listed, left=%d", len(left))
		}

		// settleCreatedByDelete deleting B must NOT close rec (whose own Found ID is A).
		delTool, _ := r.Lookup("destroy")
		del := r.intended(delTool, func(ctx context.Context, _ map[string]any) (string, bool) {
			noteDeletedTarget(ctx, proj, []string{"shared-vm"}, "")
			_ = httpretry.NoteWrite(ctx)
			return `{"status":"deleted","vm_id":"` + resB + `"}`, false
		})
		if text, isErr := del(context.Background(), map[string]any{"vm_id": resB, "confirmed": true}); isErr {
			t.Fatalf("destroy failed: %s", text)
		}
		if left := intent.Pending(dir); len(left) != 1 {
			t.Fatalf("deleting B must not close receipt already Found(A), left=%d", len(left))
		}

		j, err := history.ReadSelected(history.DirOf(dir), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range j.Lines {
			if l.IntentID == rec.ID && l.Outcome == history.Found && sameResourceID(l.ResourceID, resB) {
				t.Fatalf("unexpected Found(%s) written for IntentID %s", resB, rec.ID)
			}
		}
	})
}

// intent.MarkFloatingIPRetainedInfo / SetFloatingIPRetainedInfo keep distinct
// opaque non-UUID FIP IDs differing only in case while folding UUIDs.
func TestIntentRetainedFIP_CaseSensitivity(t *testing.T) {
	dir := intent.Dir(t.TempDir())
	rec, err := intent.Open(dir, intent.Intent{
		Tool: "destroy", Target: "vm_id=00000019-5001-4001-8001-000000000001",
		PID: exitedPID(t), StartedAt: time.Now().UTC(), Sent: true, Ended: true, Counts: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := intent.MarkFloatingIPRetainedInfo(rec, []string{"fip-Opaque-1", "fip-opaque-1"}, false); err != nil {
		t.Fatal(err)
	}
	got := intent.Pending(dir)
	if len(got) != 1 || !slices.Equal(got[0].RetainedFloatingIPIDs, []string{"fip-Opaque-1", "fip-opaque-1"}) {
		t.Fatalf("MarkFloatingIPRetainedInfo merged distinct opaque IDs: %+v", got)
	}
	const (
		uUp  = "00000019-AAAA-4AAA-8AAA-000000000099"
		uLow = "00000019-aaaa-4aaa-8aaa-000000000099"
	)
	if err := intent.SetFloatingIPRetainedInfo(got[0], []string{uUp, uLow, "fip-Opaque-1", "fip-opaque-1"}, false); err != nil {
		t.Fatal(err)
	}
	got2 := intent.Pending(dir)
	if len(got2) != 1 || !slices.Equal(got2[0].RetainedFloatingIPIDs, []string{uUp, "fip-Opaque-1", "fip-opaque-1"}) {
		t.Fatalf("SetFloatingIPRetainedInfo = %+v", got2[0].RetainedFloatingIPIDs)
	}
}

// Durable sync errors (both file sync and dir sync) must block the next
// irreversible action: 0 DELETE VM when stack CleanupState checkpoint sync
// fails, 0 DELETE VM when intent sync fails, and receipt stays open when
// CloseWithDurableJournal Found sync fails.
func TestDurableSyncFailuresBlockIrreversibleActions(t *testing.T) {
	const (
		proj  = "00000019-6001-4001-8001-000000000001"
		vmID  = "00000019-6001-4001-8001-00000000000a"
		fipID = "00000019-6001-4001-8001-00000000000f"
		dskID = "00000019-6001-4001-8001-00000000000d"
	)

	for _, mode := range []string{"file_sync_err", "dir_sync_err"} {
		t.Run("doctor_found_journal_sync_failure_keeps_receipt/"+mode, func(t *testing.T) {
			r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
			r.Wrap("disk_list", func(Handler) Handler {
				return func(context.Context, map[string]any) (string, bool) {
					return `{"disks":[{"id":"` + dskID + `","name":"sync-disk","state":"available"}]}`, false
				}
			})
			eng, _ := r.newEngine(nil)
			dir := intent.Dir(root)
			if _, err := intent.Open(dir, intent.Intent{
				Tool: "disk_create", Name: "sync-disk", ProjectID: proj, AcceptedID: dskID,
				Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
				PID: exitedPID(t), StartedAt: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
				Sent: true, Ended: true, Counts: true,
			}); err != nil {
				t.Fatal(err)
			}

			if mode == "file_sync_err" {
				prev := history.DurableSyncFile
				history.DurableSyncFile = func(*os.File) error { return errors.New("injected file sync failure") }
				t.Cleanup(func() { history.DurableSyncFile = prev })
			} else {
				prev := history.DurableSyncDir
				history.DurableSyncDir = func(string) error { return errors.New("injected dir sync failure") }
				t.Cleanup(func() { history.DurableSyncDir = prev })
			}

			checks, _ := r.doctorRecords(context.Background(), root, eng, proj)
			if left := intent.Pending(dir); len(left) != 1 {
				t.Fatalf("receipt must remain open when journal %s fails, left=%d checks=%+v", mode, len(left), checks)
			}
		})

		t.Run("stack_cleanup_checkpoint_sync_failure_blocks_vm_delete/"+mode, func(t *testing.T) {
			stackHome(t)
			var vmDeletes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
					_, _ = io.WriteString(w, `{"items":[{"id":"`+vmID+`","name":"sync-vm","state":"running","floating_ip":"198.51.100.77"}],"total":1}`)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmID:
					_, _ = io.WriteString(w, `{"id":"`+vmID+`","name":"sync-vm","state":"running","floating_ip":"198.51.100.77"}`)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
					_, _ = io.WriteString(w, `{"items":[{"id":"`+fipID+`","name":"user-fip","ip_address":"198.51.100.77","vm":{"id":"`+vmID+`"}}],"total":1}`)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/interfaces":
					_, _ = io.WriteString(w, `{"items":[],"total":0}`)
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/vms/"+vmID:
					vmDeletes.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)

			cloud := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
			r, _ := targetRegistryWith(t, cloud, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
			jobID := "stk-0000000601"
			if mode == "dir_sync_err" {
				jobID = "stk-0000000602"
			}
			job := &stack.Job{
				ID:        jobID,
				ProjectID: proj,
				Status:    "done",
				Outputs:   map[string]string{"vm:0": vmID},
				Steps: []*stack.Step{{
					Key:        "vm:0",
					Tool:       "provision",
					Args:       map[string]any{"name": "sync-vm"},
					Status:     "done",
					ResourceID: vmID,
				}},
			}
			if err := job.Save(); err != nil {
				t.Fatal(err)
			}

			var syncCalled atomic.Bool
			if mode == "file_sync_err" {
				prev := stack.DurableSyncFile
				stack.DurableSyncFile = func(*os.File) error {
					syncCalled.Store(true)
					return errors.New("injected stack file sync error")
				}
				t.Cleanup(func() { stack.DurableSyncFile = prev })
			} else {
				prev := stack.DurableSyncDir
				stack.DurableSyncDir = func(string) error {
					syncCalled.Store(true)
					return errors.New("injected stack dir sync error")
				}
				t.Cleanup(func() { stack.DurableSyncDir = prev })
			}

			_, text, isErr := callNamed(t, r, "stack_destroy", map[string]any{"job_id": job.ID, "confirmed": true})
			if !isErr || !syncCalled.Load() {
				t.Fatalf("expected stack_destroy to fail on %s (syncCalled=%v), got isErr=%v text=%s", mode, syncCalled.Load(), isErr, text)
			}
			if vmDeletes.Load() != 0 {
				t.Fatalf("VM DELETE count = %d, want 0 when stack cleanup checkpoint %s fails", vmDeletes.Load(), mode)
			}
		})

		t.Run("destroy_retained_fip_intent_sync_failure_blocks_vm_delete/"+mode, func(t *testing.T) {
			var vmDeletes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
					_, _ = io.WriteString(w, `{"items":[{"id":"`+vmID+`","name":"sync-vm","state":"running","floating_ip":"198.51.100.77"}],"total":1}`)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmID:
					_, _ = io.WriteString(w, `{"id":"`+vmID+`","name":"sync-vm","state":"running","floating_ip":"198.51.100.77"}`)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
					_, _ = io.WriteString(w, `{"items":[{"id":"`+fipID+`","name":"user-fip","ip_address":"198.51.100.77","vm":{"id":"`+vmID+`"}}],"total":1}`)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/interfaces":
					_, _ = io.WriteString(w, `{"items":[],"total":0}`)
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/vms/"+vmID:
					vmDeletes.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)

			cloud := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
			r, _ := targetRegistryWith(t, cloud, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})

			var syncCalled atomic.Bool
			if mode == "file_sync_err" {
				prev := intent.DurableSyncFile
				intent.DurableSyncFile = func(*os.File) error {
					syncCalled.Store(true)
					return errors.New("injected intent file sync error")
				}
				t.Cleanup(func() { intent.DurableSyncFile = prev })
			} else {
				prev := intent.DurableSyncDir
				intent.DurableSyncDir = func(string) error {
					syncCalled.Store(true)
					return errors.New("injected intent dir sync error")
				}
				t.Cleanup(func() { intent.DurableSyncDir = prev })
			}

			_, text, isErr := callNamed(t, r, "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
			if !isErr || !syncCalled.Load() {
				t.Fatalf("expected destroy to fail on %s (syncCalled=%v), got isErr=%v text=%s", mode, syncCalled.Load(), isErr, text)
			}
			if vmDeletes.Load() != 0 {
				t.Fatalf("VM DELETE count = %d, want 0 when retained-FIP intent checkpoint %s fails", vmDeletes.Load(), mode)
			}
		})
	}
}

// An active in-flight intent (held by a live subprocess holding its owner lock)
// must remain open in both normal CLI doctor and project-bound doctor even when
// the resource is already visible in the cloud list.
func TestDoctorInFlightSubprocessLock_NormalAndProjectBound(t *testing.T) {
	const (
		proj  = "00000019-7001-4001-8001-000000000001"
		dskID = "00000019-7001-4001-8001-00000000000a"
	)

	if helperDir := os.Getenv("EVO_TEST_INFLIGHT_DIR"); helperDir != "" {
		rec, err := intent.Open(helperDir, intent.Intent{
			Tool:      "disk_create",
			Name:      "live-disk",
			ProjectID: proj,
			Surface:   "cli",
			PID:       os.Getpid(),
			StartedAt: time.Now().UTC(),
			Sent:      true,
			Counts:    true,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "helper open: %v\n", err)
			os.Exit(2)
		}
		fmt.Printf("READY %s\n", rec.ID)
		// Block until parent closes stdin.
		_, _ = io.ReadAll(os.Stdin)
		os.Exit(0)
	}

	for _, bound := range []bool{false, true} {
		name := "normal_cli"
		if bound {
			name = "project_bound"
		}
		t.Run(name, func(t *testing.T) {
			r, root := targetRegistryWith(t, &goneCloud{}, config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"})
			if bound {
				r.projectBound = true
				r.projects = projectscope.New([]string{proj})
			}
			r.Wrap("disk_list", func(Handler) Handler {
				return func(context.Context, map[string]any) (string, bool) {
					return `{"disks":[{"id":"` + dskID + `","name":"live-disk","state":"available"}]}`, false
				}
			})
			dir := intent.Dir(root)

			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDoctorInFlightSubprocessLock_NormalAndProjectBound$")
			cmd.Env = append(os.Environ(), "EVO_TEST_INFLIGHT_DIR="+dir)
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = stdin.Close()
				_ = cmd.Wait()
			})

			line, err := bufio.NewReader(stdout).ReadString('\n')
			if err != nil || !strings.HasPrefix(line, "READY ") {
				t.Fatalf("helper failed to signal READY: line=%q err=%v", line, err)
			}
			recID := strings.TrimSpace(strings.TrimPrefix(line, "READY "))

			eng, _ := r.newEngine(nil)
			checks, _ := r.doctorRecords(context.Background(), root, eng, proj)

			// Receipt file MUST still exist on disk.
			if _, statErr := os.Stat(filepath.Join(dir, recID+".json")); statErr != nil {
				t.Fatalf("doctor (%s) removed active in-flight receipt %s: %v", name, recID, statErr)
			}
			foundGoingOn := false
			for _, c := range checks {
				if c.Name == "pending operation" && c.Status == CheckWarn &&
					(strings.Contains(c.Detail, "going on") || strings.Contains(c.Detail, "он идёт")) {
					foundGoingOn = true
					break
				}
			}
			if !foundGoingOn {
				t.Fatalf("doctor (%s) missing in-flight diagnostic warning: %+v", name, checks)
			}
		})
	}
}

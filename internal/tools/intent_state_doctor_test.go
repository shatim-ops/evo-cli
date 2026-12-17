// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// #2517: doctor settles a cut backup_create only when backup_list shows a
// unique backup of the same name AND the same source resource (both
// resource_id and resource_type matching disk_id / vm_id) in state "created".
// A same-named backup of another resource, an incomplete/mismatched
// resource_type, or one still creating / in error leaves the intent open.
func TestIntentState_DoctorBackupByNameRequiresTargetAndCreatedState(t *testing.T) {
	const (
		diskA  = "00000000-0000-4000-8000-0000000000a1"
		diskB  = "00000000-0000-4000-8000-0000000000b2"
		bkMine = "00000000-0000-4000-8000-0000000000c1"
	)
	for _, tc := range []struct {
		name           string
		target         string
		listReply      string
		wantStatus     string
		wantPending    int
		wantFound      bool
		wantDetailSub  string
		forbidUsableID bool
	}{
		{
			name:           "other disk with same backup name stays open",
			target:         "disk_id=" + diskA,
			listReply:      `{"backups":[{"id":"33333333-3333-4333-8333-333333333301","name":"daily","resource_id":"` + diskB + `","resource_type":"disk","state":"created"}]}`,
			wantStatus:     CheckWarn,
			wantPending:    1,
			forbidUsableID: true,
		},
		{
			name:           "wrong resource_type with same id stays open",
			target:         "disk_id=" + diskA,
			listReply:      `{"backups":[{"id":"33333333-3333-4333-8333-333333333302","name":"daily","resource_id":"` + diskA + `","resource_type":"virtual_machine","state":"created"}]}`,
			wantStatus:     CheckWarn,
			wantPending:    1,
			forbidUsableID: true,
		},
		{
			name:           "missing resource_type with same id stays open",
			target:         "disk_id=" + diskA,
			listReply:      `{"backups":[{"id":"33333333-3333-4333-8333-333333333303","name":"daily","resource_id":"` + diskA + `","state":"created"}]}`,
			wantStatus:     CheckWarn,
			wantPending:    1,
			forbidUsableID: true,
		},
		{
			name:           "null resource_type with same id stays open",
			target:         "disk_id=" + diskA,
			listReply:      `{"backups":[{"id":"33333333-3333-4333-8333-333333333304","name":"daily","resource_id":"` + diskA + `","resource_type":null,"state":"created"}]}`,
			wantStatus:     CheckWarn,
			wantPending:    1,
			forbidUsableID: true,
		},
		{
			name:           "empty resource_type with same id stays open",
			target:         "disk_id=" + diskA,
			listReply:      `{"backups":[{"id":"33333333-3333-4333-8333-333333333305","name":"daily","resource_id":"` + diskA + `","resource_type":"","state":"created"}]}`,
			wantStatus:     CheckWarn,
			wantPending:    1,
			forbidUsableID: true,
		},
		{
			name:           "missing resource_id stays open",
			target:         "disk_id=" + diskA,
			listReply:      `{"backups":[{"id":"33333333-3333-4333-8333-333333333306","name":"daily","resource_type":"disk","state":"created"}]}`,
			wantStatus:     CheckWarn,
			wantPending:    1,
			forbidUsableID: true,
		},
		{
			name:           "same disk in creating state stays open",
			target:         "disk_id=" + diskA,
			listReply:      `{"backups":[{"id":"33333333-3333-4333-8333-333333333307","name":"daily","resource_id":"` + diskA + `","resource_type":"disk","state":"creating"}]}`,
			wantStatus:     CheckWarn,
			wantPending:    1,
			wantDetailSub:  "creating",
			forbidUsableID: true,
		},
		{
			name:           "same disk in updating state stays open",
			target:         "disk_id=" + diskA,
			listReply:      `{"backups":[{"id":"33333333-3333-4333-8333-333333333308","name":"daily","resource_id":"` + diskA + `","resource_type":"disk","state":"updating"}]}`,
			wantStatus:     CheckWarn,
			wantPending:    1,
			wantDetailSub:  "updating",
			forbidUsableID: true,
		},
		{
			name:           "same disk in error state stays open",
			target:         "disk_id=" + diskA,
			listReply:      `{"backups":[{"id":"33333333-3333-4333-8333-333333333309","name":"daily","resource_id":"` + diskA + `","resource_type":"disk","state":"error"}]}`,
			wantStatus:     CheckWarn,
			wantPending:    1,
			wantDetailSub:  "error",
			forbidUsableID: true,
		},
		{
			name:           "same disk in error_creating state stays open",
			target:         "disk_id=" + diskA,
			listReply:      `{"backups":[{"id":"33333333-3333-4333-8333-333333333310","name":"daily","resource_id":"` + diskA + `","resource_type":"disk","state":"error_creating"}]}`,
			wantStatus:     CheckWarn,
			wantPending:    1,
			wantDetailSub:  "error_creating",
			forbidUsableID: true,
		},
		{
			name:           "same disk deleted stays open",
			target:         "disk_id=" + diskA,
			listReply:      `{"backups":[{"id":"33333333-3333-4333-8333-333333333311","name":"daily","resource_id":"` + diskA + `","resource_type":"disk","state":"deleted"}]}`,
			wantStatus:     CheckWarn,
			wantPending:    1,
			forbidUsableID: true,
		},
		{
			name:        "same disk with resource_type disk created closes intent and logs backup id",
			target:      "disk_id=" + diskA,
			listReply:   `{"backups":[{"id":"33333333-3333-4333-8333-333333333312","name":"daily","resource_id":"` + diskB + `","resource_type":"disk","state":"created"},{"id":"` + bkMine + `","name":"daily","resource_id":"` + diskA + `","resource_type":"disk","state":"created"}]}`,
			wantStatus:  CheckOK,
			wantPending: 0,
			wantFound:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, root := historyRegistry(t, false)
			dir := intent.Dir(root)
			in, err := intent.Open(dir, intent.Intent{Tool: "backup_create", Name: "daily", Target: tc.target})
			if err != nil {
				t.Fatal(err)
			}
			check := doctorCheckWithList(t, r, "backup_list", tc.listReply)
			if check.Status != tc.wantStatus {
				t.Errorf("doctor status = %v, want %v (%+v)", check.Status, tc.wantStatus, check)
			}
			if tc.forbidUsableID && strings.Contains(strings.ToLower(check.Detail), "usable backup id") {
				t.Errorf("doctor failed on backup ID instead of state/source check: %+v", check)
			}
			if tc.wantDetailSub != "" && !strings.Contains(check.Detail, tc.wantDetailSub) {
				t.Errorf("doctor detail = %q, want substring %q", check.Detail, tc.wantDetailSub)
			}
			if got := len(intent.Pending(dir)); got != tc.wantPending {
				t.Errorf("pending intents = %d, want %d", got, tc.wantPending)
			}
			j, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantFound {
				if len(j.Lines) != 1 || j.Lines[0].IntentID != in.ID || j.Lines[0].Outcome != history.Found || j.Lines[0].ResourceID != bkMine {
					t.Errorf("journal lines = %+v, want Found %s", j.Lines, bkMine)
				}
			} else if len(j.Lines) != 0 {
				t.Errorf("open intent wrote unexpected journal lines: %+v", j.Lines)
			}
		})
	}
}

// #2517: intent.DefiniteRefusal, intent.OutcomeUnknown, definiteRefusal,
// backup_restore and lostCreate share one 4xx/5xx table: 400..499 except 408
// are definite refusals (0 pending records); 408 and 5xx leave the outcome
// unknown (1 pending record, reconciliation + warning, and retry asks for
// fresh consent instead of sending a second write).
func TestIntentState_HTTP4xxClassificationAgreesAcrossIntentAndTools(t *testing.T) {
	// Exhaustive agreement across 400..599.
	for st := 400; st <= 599; st++ {
		wantRefusal := st < 500 && st != http.StatusRequestTimeout
		if got := intent.DefiniteRefusal(st); got != wantRefusal {
			t.Fatalf("intent.DefiniteRefusal(%d) = %v, want %v", st, got, wantRefusal)
		}
		err := &provision.StatusError{Status: st, Body: `{"message":"err"}`}
		if got := definiteRefusal(err); got != wantRefusal {
			t.Fatalf("definiteRefusal(%d) = %v, want %v", st, got, wantRefusal)
		}
		if got := intent.OutcomeUnknown(clierrors.CodeAPIError, st); got != !wantRefusal {
			t.Fatalf("intent.OutcomeUnknown(API_ERROR, %d) = %v, want %v", st, got, !wantRefusal)
		}
	}

	// backup_restore on HTTP 400, 408, 409, 500.
	for _, tc := range []struct {
		status      int
		wantPending int
		wantPosts   int // after first call + retry with confirmed=true
	}{
		{status: http.StatusBadRequest, wantPending: 0, wantPosts: 2},
		{status: http.StatusConflict, wantPending: 0, wantPosts: 2},
		{status: http.StatusRequestTimeout, wantPending: 1, wantPosts: 1},
		{status: http.StatusInternalServerError, wantPending: 1, wantPosts: 1},
	} {
		t.Run(fmt.Sprintf("backup_restore_HTTP_%d", tc.status), func(t *testing.T) {
			t.Setenv(config.EnvConfigDir, t.TempDir())
			root := t.TempDir()
			posts := 0
			base := &restoreWorld{never: true, dir: root}
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost && req.URL.Path == "/api/v1/backups/"+brBackup+"/action" {
					posts++
					rec := httptest.NewRecorder()
					rec.WriteHeader(tc.status)
					_, _ = rec.WriteString(`{"message":"status"}`)
					return rec.Result(), nil
				}
				return base.RoundTrip(req)
			})
			cloud := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "")
			cloud.SetToken("fixture-test-token")
			old := httpretry.DefaultBase
			httpretry.DefaultBase = rt
			t.Cleanup(func() { httpretry.DefaultBase = old })
			wait := backupRestoreWait
			backupRestoreWait = 20 * time.Millisecond
			t.Cleanup(func() { backupRestoreWait = wait })

			r := New(func(map[string]any) (*engine.Engine, error) {
				return &engine.Engine{
					Config:   config.Config{ProjectID: raProject, KeyID: "k", Secret: "s"},
					Auth:     staticToken{},
					Cloud:    cloud,
					Printer:  output.NewWithWriter(ioDiscard{}, output.ModeText, false),
					Timings:  engine.Timings{VMPollInterval: time.Millisecond},
					StateDir: root,
				}, nil
			})
			r.SetStateDir(root)

			args := map[string]any{"backup_id": brBackup, "name": "restored-check", "confirmed": true, "wait": false}
			_, text, isErr := callNamed(t, r, "backup_restore", args)
			if !isErr {
				t.Fatalf("HTTP %d: expected error, got %s", tc.status, text)
			}
			if got := len(intent.Pending(intent.Dir(root))); got != tc.wantPending {
				t.Errorf("HTTP %d: pending records = %d, want %d (answer: %s)", tc.status, got, tc.wantPending, text)
			}
			if tc.wantPending == 1 && !strings.Contains(text, "disk_list") {
				t.Errorf("HTTP %d: unknown outcome should warn to check disk_list, got: %s", tc.status, text)
			}
			// Retry with confirmed=true: 408/500 must ask instead of sending a second POST.
			m2, text2, _ := callNamed(t, r, "backup_restore", args)
			if posts != tc.wantPosts {
				t.Errorf("HTTP %d: POST count after retry = %d, want %d (retry answer: %s)", tc.status, posts, tc.wantPosts, text2)
			}
			if tc.wantPending == 1 && m2["status"] != "confirmation_required" {
				t.Errorf("HTTP %d: retry should ask confirmation_required, got: %s", tc.status, text2)
			}
		})
	}

	// backup_create on HTTP 400, 408, 409, 500.
	for _, tc := range []struct {
		status      int
		wantPending int
		wantWarn    bool
	}{
		{status: http.StatusBadRequest, wantPending: 0, wantWarn: false},
		{status: http.StatusConflict, wantPending: 0, wantWarn: false},
		{status: http.StatusRequestTimeout, wantPending: 1, wantWarn: true},
		{status: http.StatusInternalServerError, wantPending: 1, wantWarn: true},
	} {
		t.Run(fmt.Sprintf("backup_create_HTTP_%d", tc.status), func(t *testing.T) {
			t.Setenv(config.EnvConfigDir, t.TempDir())
			root := t.TempDir()
			base := &createWorld{unlisted: true}
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost && req.URL.Path == "/api/v1/backups" {
					rec := httptest.NewRecorder()
					rec.WriteHeader(tc.status)
					_, _ = rec.WriteString(`{"message":"status"}`)
					return rec.Result(), nil
				}
				return base.RoundTrip(req)
			})
			cloud := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "")
			cloud.SetToken("fixture-test-token")
			old := httpretry.DefaultBase
			httpretry.DefaultBase = rt
			t.Cleanup(func() { httpretry.DefaultBase = old })

			r := New(func(map[string]any) (*engine.Engine, error) {
				return &engine.Engine{
					Config:   config.Config{ProjectID: raProject, KeyID: "k", Secret: "s"},
					Auth:     staticToken{},
					Cloud:    cloud,
					Printer:  output.NewWithWriter(ioDiscard{}, output.ModeText, false),
					StateDir: root,
				}, nil
			})
			r.SetStateDir(root)

			m, text, isErr := callNamed(t, r, "backup_create", map[string]any{"disk_id": bcDisk, "name": "copy-check", "confirmed": true, "wait": false})
			if !isErr {
				t.Fatalf("HTTP %d: expected error, got %s", tc.status, text)
			}
			if got := len(intent.Pending(intent.Dir(root))); got != tc.wantPending {
				t.Errorf("HTTP %d: pending records = %d, want %d (answer: %s)", tc.status, got, tc.wantPending, text)
			}
			_, hasWarn := m["warning"]
			if hasWarn != tc.wantWarn {
				t.Errorf("HTTP %d: warning present = %v, want %v (answer: %s)", tc.status, hasWarn, tc.wantWarn, text)
			}
		})
	}
}

// #2517: when the intent directory is not writable, a call without consent
// refuses CONFIG_INVALID before asking confirmation_required, leaves 0
// records and sends 0 writes. DryRun preview still works without writing.
func TestIntentState_UnwritableIntentDirRefusesBeforeConsent(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, root string)
	}{
		{
			name: "intents path is a regular file",
			setup: func(t *testing.T, root string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(intent.Dir(root)), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(intent.Dir(root), []byte("block"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "intents directory is read-only",
			setup: func(t *testing.T, root string) {
				t.Helper()
				if !config.PermissionsEnforced() || os.Geteuid() == 0 {
					t.Skip("POSIX read-only dir check")
				}
				dir := intent.Dir(root)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(dir, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.EnvConfigDir, t.TempDir())
			root := t.TempDir()
			tc.setup(t, root)

			w := &createWorld{}
			r := createRegistryIn(t, w, root)

			// Without consent (preview): must refuse CONFIG_INVALID before confirmation_required.
			m, text, isErr := callNamed(t, r, "backup_create", map[string]any{"disk_id": bcDisk, "name": "copy-ro"})
			if !isErr || m["status"] == "confirmation_required" {
				t.Fatalf("preview with unwritable intent dir must refuse, got: %s", text)
			}
			wantReason(t, "preview unwritable intent dir", m, text, clierrors.CodeConfigInvalid)
			if len(w.posts) != 0 {
				t.Errorf("preview sent %d POST, want 0", len(w.posts))
			}
			if got := len(intent.Pending(intent.Dir(root))); got != 0 {
				t.Errorf("pending records = %d, want 0", got)
			}

			// With consent: same CONFIG_INVALID refusal, 0 POST, 0 records.
			m, text, isErr = callNamed(t, r, "backup_create", map[string]any{"disk_id": bcDisk, "name": "copy-ro", "confirmed": true})
			if !isErr {
				t.Fatalf("confirmed call with unwritable intent dir must refuse, got: %s", text)
			}
			wantReason(t, "confirmed unwritable intent dir", m, text, clierrors.CodeConfigInvalid)
			if len(w.posts) != 0 {
				t.Errorf("confirmed call sent %d POST, want 0", len(w.posts))
			}

			// DryRun caller (CLI --dry-run) only views the preview and does not require a writable intent dir.
			tl, ok := r.Lookup("backup_create")
			if !ok {
				t.Fatal("backup_create missing")
			}
			dryCtx := WithCaller(context.Background(), &Caller{DryRun: true})
			dryText, _ := tl.Handler(dryCtx, map[string]any{"disk_id": bcDisk, "name": "copy-ro"})
			var dryMap map[string]any
			_ = json.Unmarshal([]byte(dryText), &dryMap)
			if dryMap["status"] != "confirmation_required" {
				t.Errorf("dry-run preview should still work, got text=%s", dryText)
			}
		})
	}
}

// #2517: when the intent directory becomes unwritable after an interrupted
// call (HTTP 408), repeating with confirmed=true must refuse CONFIG_INVALID
// instead of issuing a fresh retry consent question (both in askAgainAfterACut
// and in retryByID) and send 0 new writes. An in-flight operation still
// reports going_on rather than CONFIG_INVALID.
func TestIntentState_UnwritableIntentDirRefusesRetryConsent(t *testing.T) {
	makeUnwritable := func(t *testing.T, mode, root string, projectBound bool) {
		t.Helper()
		dir := intent.Dir(root)
		switch mode {
		case "readonly_dir":
			if !config.PermissionsEnforced() || os.Geteuid() == 0 {
				t.Skip("POSIX read-only dir check")
			}
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		case "regular_file":
			// Move existing pending receipts into ConfigDir (consulted by intent.Dirs)
			// and replace the folder's intent dir with a regular file (cross-platform).
			cfgDir := intent.ConfigDir()
			if err := os.MkdirAll(cfgDir, 0o700); err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				data, rerr := os.ReadFile(filepath.Join(dir, e.Name()))
				if rerr != nil {
					t.Fatal(rerr)
				}
				if projectBound && strings.HasSuffix(e.Name(), ".json") {
					var rec intent.Intent
					if err := json.Unmarshal(data, &rec); err != nil {
						t.Fatal(err)
					}
					rec.ProjectID = ""
					data, err = json.Marshal(rec)
					if err != nil {
						t.Fatal(err)
					}
				}
				if werr := os.WriteFile(filepath.Join(cfgDir, e.Name()), data, 0o600); werr != nil {
					t.Fatal(werr)
				}
			}
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dir, []byte("block"), 0o600); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatalf("unknown mode %q", mode)
		}
	}

	for _, mode := range []string{"readonly_dir", "regular_file"} {
		for _, projectBound := range []bool{false, true} {
			pathName := "askAgainAfterACut"
			if projectBound {
				pathName = "retryByID"
			}
			t.Run(pathName+"/"+mode, func(t *testing.T) {
				t.Setenv(config.EnvConfigDir, t.TempDir())
				root := t.TempDir()
				posts := 0
				base := &restoreWorld{never: true, dir: root}
				rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodPost && req.URL.Path == "/api/v1/backups/"+brBackup+"/action" {
						posts++
						rec := httptest.NewRecorder()
						rec.WriteHeader(http.StatusRequestTimeout)
						_, _ = rec.WriteString(`{"message":"timeout"}`)
						return rec.Result(), nil
					}
					return base.RoundTrip(req)
				})
				cloud := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "")
				cloud.SetToken("fixture-test-token")
				old := httpretry.DefaultBase
				httpretry.DefaultBase = rt
				t.Cleanup(func() { httpretry.DefaultBase = old })
				wait := backupRestoreWait
				backupRestoreWait = 20 * time.Millisecond
				t.Cleanup(func() { backupRestoreWait = wait })

				r := New(func(map[string]any) (*engine.Engine, error) {
					return &engine.Engine{
						Config:   config.Config{ProjectID: raProject, KeyID: "k", Secret: "s", ServiceAccountID: "restore-account"},
						Auth:     staticToken{},
						Cloud:    cloud,
						Printer:  output.NewWithWriter(ioDiscard{}, output.ModeText, false),
						Timings:  engine.Timings{VMPollInterval: time.Millisecond},
						StateDir: root,
					}, nil
				})
				r.SetStateDir(root)
				if projectBound {
					r.SetProjectBound()
				}

				args := map[string]any{"backup_id": brBackup, "name": "restored-retry", "confirmed": true, "wait": false}
				_, text1, isErr1 := callNamed(t, r, "backup_restore", args)
				if !isErr1 {
					t.Fatalf("HTTP 408: expected error, got %s", text1)
				}
				if posts != 1 {
					t.Fatalf("first call sent %d POST, want 1", posts)
				}
				if got := len(intent.Pending(intent.Dir(root))); got != 1 {
					t.Fatalf("pending records after 408 = %d, want 1", got)
				}

				makeUnwritable(t, mode, root, projectBound)

				m2, text2, isErr2 := callNamed(t, r, "backup_restore", args)
				if !isErr2 || m2["status"] == "confirmation_required" {
					t.Fatalf("retry with unwritable intent dir must refuse CONFIG_INVALID, got: %s", text2)
				}
				wantReason(t, "retry unwritable intent dir", m2, text2, clierrors.CodeConfigInvalid)
				if posts != 1 {
					t.Errorf("retry sent new POST: total posts = %d, want 1", posts)
				}
			})
		}
	}

	// Distinguish fresh retry consent from an already-running (going_on) operation:
	// an active in-flight intent still reports going_on even when the intent dir is unwritable.
	t.Run("going_on_askAgainAfterACut_readonly_dir", func(t *testing.T) {
		if !config.PermissionsEnforced() || os.Geteuid() == 0 {
			t.Skip("POSIX read-only dir check")
		}
		t.Setenv(config.EnvConfigDir, t.TempDir())
		root := t.TempDir()
		base := &restoreWorld{never: true, dir: root}
		posts := 0
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPost {
				posts++
			}
			return base.RoundTrip(req)
		})
		cloud := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "")
		cloud.SetToken("fixture-test-token")
		old := httpretry.DefaultBase
		httpretry.DefaultBase = rt
		t.Cleanup(func() { httpretry.DefaultBase = old })

		r := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config:   config.Config{ProjectID: raProject, KeyID: "k", Secret: "s", ServiceAccountID: "restore-account"},
				Auth:     staticToken{},
				Cloud:    cloud,
				Printer:  output.NewWithWriter(ioDiscard{}, output.ModeText, false),
				StateDir: root,
			}, nil
		})
		r.SetStateDir(root)

		dir := intent.Dir(root)
		in, err := intent.Open(dir, intent.Intent{
			Tool:      "backup_restore",
			Name:      "restored-inflight",
			Target:    "backup_id=" + brBackup,
			Key:       state.NewMaker("restore-account", "k"),
			PID:       os.Getpid(),
			Sent:      true,
			StartedAt: time.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(dir, 0o700)
			intent.Close(in, history.Outcome{Result: history.Unknown})
		})
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}

		m, text, _ := callNamed(t, r, "backup_restore", map[string]any{"backup_id": brBackup, "name": "restored-inflight", "confirmed": true, "wait": false})
		if m["going_on"] == nil {
			t.Fatalf("in-flight operation must still report going_on, got: %s", text)
		}
		if posts != 0 {
			t.Errorf("in-flight check sent %d POST, want 0", posts)
		}
	})

	t.Run("going_on_retryByID_regular_file", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		root := t.TempDir()
		base := &restoreWorld{never: true, dir: root}
		posts := 0
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPost {
				posts++
			}
			return base.RoundTrip(req)
		})
		cloud := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "")
		cloud.SetToken("fixture-test-token")
		old := httpretry.DefaultBase
		httpretry.DefaultBase = rt
		t.Cleanup(func() { httpretry.DefaultBase = old })

		r := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config:   config.Config{ProjectID: raProject, KeyID: "k", Secret: "s", ServiceAccountID: "restore-account"},
				Auth:     staticToken{},
				Cloud:    cloud,
				Printer:  output.NewWithWriter(ioDiscard{}, output.ModeText, false),
				StateDir: root,
			}, nil
		})
		r.SetStateDir(root)
		r.SetProjectBound()

		// Open an active (in-flight, projectless legacy) receipt in ConfigDir,
		// and replace the folder's intent dir with a regular file (cross-platform).
		in, err := intent.Open(intent.ConfigDir(), intent.Intent{
			Tool:      "backup_restore",
			Name:      "restored-inflight",
			Target:    "backup_id=" + brBackup,
			Key:       state.NewMaker("restore-account", "k"),
			PID:       os.Getpid(),
			Sent:      true,
			StartedAt: time.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { intent.Close(in, history.Outcome{Result: history.Unknown}) })

		if err := os.MkdirAll(filepath.Dir(intent.Dir(root)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(intent.Dir(root), []byte("block"), 0o600); err != nil {
			t.Fatal(err)
		}

		m, text, _ := callNamed(t, r, "backup_restore", map[string]any{"backup_id": brBackup, "name": "restored-inflight", "confirmed": true, "wait": false})
		if m["going_on"] == nil {
			t.Fatalf("in-flight operation must still report going_on, got: %s", text)
		}
		if posts != 0 {
			t.Errorf("in-flight check sent %d POST, want 0", posts)
		}
	})
}

// #2517: a killed process in a container may leave a receipt whose PID matches
// the restarted process's own os.Getpid() (e.g. PID 1). Neither a new
// OwnerLock receipt (kernel released the lock on exit) nor a legacy receipt
// without OwnerLock may read as InFlight; a retry of everySendIsAChange must
// ask confirmation_required instead of sticking in going_on, and send 0 writes.
func TestIntentState_ContainerSamePIDReceiptNotStuckInFlight(t *testing.T) {
	const vmID = "00000000-0000-4000-8000-0000000000f9"
	for _, tc := range []struct {
		name      string
		ownerLock bool
		sent      bool
		wantPend  int
	}{
		{name: "owner-lock receipt sent from dead same PID", ownerLock: true, sent: true, wantPend: 1},
		{name: "legacy receipt sent from dead same PID", ownerLock: false, sent: true, wantPend: 1},
		{name: "owner-lock unsent receipt from dead same PID", ownerLock: true, sent: false, wantPend: 0},
		{name: "legacy unsent receipt from dead same PID", ownerLock: false, sent: false, wantPend: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.EnvConfigDir, t.TempDir())
			root := t.TempDir()
			dir := intent.Dir(root)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			// Obtain this machine's receipt fingerprint from intent.Open without leaving a lock.
			probe, err := intent.Open(t.TempDir(), intent.Intent{Tool: "vm_reboot", PID: 1})
			if err != nil {
				t.Fatal(err)
			}
			const id = "0123456789abcdef"
			key := state.NewMaker("", "k")
			rec := intent.Intent{
				ID:        id,
				Tool:      "vm_reboot",
				Target:    "vm_id=" + vmID,
				Key:       key,
				Machine:   probe.Machine,
				PID:       os.Getpid(),
				OwnerLock: tc.ownerLock,
				Counts:    true,
				Sent:      tc.sent,
				StartedAt: time.Now().Add(-time.Minute),
			}
			data, err := json.Marshal(rec)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, id+".json"), data, 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.ownerLock {
				// Unlocked .lock file left behind after SIGKILL in container.
				if err := os.WriteFile(filepath.Join(dir, id+".lock"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			pending := intent.Pending(dir)
			if len(pending) != tc.wantPend {
				t.Fatalf("Pending(dir) = %d, want %d (%+v)", len(pending), tc.wantPend, pending)
			}
			for _, p := range pending {
				if p.InFlight() {
					t.Fatalf("killed container PID receipt reported InFlight=true: %+v", p)
				}
			}
			if !tc.sent {
				return
			}

			var mutating []string
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				if req.Method != http.MethodGet && req.Method != http.MethodHead && req.Method != http.MethodOptions {
					mutating = append(mutating, req.Method+" "+req.URL.Path)
				}
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/api/v1/vms/"+vmID:
					_, _ = rec.WriteString(`{"id":"` + vmID + `","name":"web","state":"running","project_id":"` + raProject + `"}`)
				case req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/vms/"+vmID):
					rec.WriteHeader(http.StatusOK)
					_, _ = rec.WriteString(`{}`)
				default:
					rec.WriteHeader(http.StatusNotFound)
				}
				return rec.Result(), nil
			})
			cloud := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "")
			cloud.SetToken("fixture-test-token")
			old := httpretry.DefaultBase
			httpretry.DefaultBase = rt
			t.Cleanup(func() { httpretry.DefaultBase = old })

			r := New(func(map[string]any) (*engine.Engine, error) {
				return &engine.Engine{
					Config:   config.Config{ProjectID: raProject, KeyID: "k", Secret: "s"},
					Auth:     staticToken{},
					Cloud:    cloud,
					Printer:  output.NewWithWriter(ioDiscard{}, output.ModeText, false),
					StateDir: root,
				}, nil
			})
			r.SetStateDir(root)

			m, text, _ := callNamed(t, r, "vm_reboot", map[string]any{"vm_id": vmID, "confirmed": true})
			if m["status"] != "confirmation_required" {
				t.Fatalf("want confirmation_required, got: %s", text)
			}
			if m["going_on"] != nil {
				t.Errorf("reused PID must NOT be treated as going_on, got: %s", text)
			}
			if m["interrupted"] == nil {
				t.Errorf("reused PID must report interrupted call details, got: %s", text)
			}
			if len(mutating) != 0 {
				t.Errorf("retry sent mutating writes %v, want 0", mutating)
			}
		})
	}
}

type ioDiscard struct{}

func (ioDiscard) Write(p []byte) (int, error) { return len(p), nil }

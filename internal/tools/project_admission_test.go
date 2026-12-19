// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestProjectAdmissionBeforeIntent(t *testing.T) {
	t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
	f := &ownerFake{}
	r := ownerRegistry(t, f, true, ownProject)
	root, _ := r.stateDir()
	// A resolved target is necessary even when the caller has confirmed
	// and saved recovery evidence names the very same ID.
	in, err := intent.Open(intent.Dir(root), intent.Intent{Tool: "backup_restore", Target: "backup_id=" + resForeign, Name: "restored", ProjectID: ownProject, Sent: true, Ended: true, StartedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(in.Dir, in.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	r.Wrap("backup_restore", func(next Handler) Handler {
		return func(ctx context.Context, args map[string]any) (string, bool) { return next(ctx, args) }
	})
	result, text, isErr := callOwned(t, r, "backup_restore", map[string]any{"backup_id": resForeign, "name": "restored"}, true)
	if !isErr || result["reason"] != "NOT_FOUND" || result["interrupted"] != nil || result["going_on"] != nil {
		t.Fatalf("expected owner refusal before recovery: %s", text)
	}
	for _, req := range f.log() {
		if !strings.HasPrefix(req, "GET ") || !strings.Contains(req, resForeign) {
			t.Fatalf("unexpected request before admission: %s", req)
		}
	}
	j, err := history.ReadAll(history.DirOf(intent.Dir(root)), r.historyCheck)
	if err != nil || len(j.Lines) != 0 {
		t.Fatalf("denied call changed history: %d lines, err=%v", len(j.Lines), err)
	}
	after, err := os.ReadFile(filepath.Join(in.Dir, in.ID+".json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("denied call changed a recovery record: %v", err)
	}
}

func boundRestore(t *testing.T, w *restoreWorld) *Registry {
	t.Helper()
	r := restoreRegistry(t, w)
	build := r.newEngine
	r.newEngine = func(over map[string]any) (*engine.Engine, error) {
		eng, err := build(over)
		if eng != nil {
			eng.Config.ServiceAccountID = "restore-account"
		}
		return eng, err
	}
	r.SetProjectBound()
	return r
}

func TestProjectRecoveryRequiresFreshDecision(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		label := "admitted"
		if legacy {
			label = "legacy"
		}
		t.Run(label, func(t *testing.T) {
			t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
			w := (&restoreWorld{never: true, lost: true}).stateIn(t)
			r := boundRestore(t, w)
			call := func(token string) (map[string]any, string) {
				t.Helper()
				args := map[string]any{"backup_id": brBackup, "name": "restored", "confirmed": true}
				if token != "" {
					args["retry_confirmation"] = token
				}
				out, text, _ := callNamed(t, r, "backup_restore", args)
				return out, text
			}
			var legacyPath string
			var orig []byte
			if legacy {
				in, err := intent.Open(intent.ConfigDir(), intent.Intent{Tool: "backup_restore", Name: "restored", Target: "backup_id=" + brBackup,
					Key: &state.Maker{ServiceAccountID: "restore-account"}, Surface: "previous-private-surface", Sent: true, Ended: true, StartedAt: time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)})
				if err != nil {
					t.Fatal(err)
				}
				legacyPath = filepath.Join(in.Dir, in.ID+".json")
				orig, err = os.ReadFile(legacyPath)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				if out, text := call(""); out["reason"] == nil || w.restores != 1 {
					t.Fatalf("first request was not interrupted after a write: %s", text)
				}
				records := intent.Pending(intent.Dir(w.dir))
				if len(records) != 1 || records[0].ProjectID != raProject || !records[0].Sent {
					t.Fatalf("interrupted restore lost its admitted project: %+v", records)
				}
			}
			firstCount := w.restores
			ask := func(previous string, wantWrites int) string {
				t.Helper()
				out, text := call(previous)
				recovery, _ := out["interrupted"].(map[string]any)
				next, _ := recovery["retry_confirmation"].(string)
				if out["status"] != "confirmation_required" || next == "" || w.restores != wantWrites {
					t.Fatalf("old confirmation sent a restore or omitted the new decision: writes=%d, want=%d, %s", w.restores, wantWrites, text)
				}
				if legacy && (strings.Contains(text, "previous-private-surface") || strings.Contains(text, "2001-02-03") || recovery["calls"] != nil || recovery["started_at"] != nil) {
					t.Fatalf("legacy record disclosed: %s", text)
				}
				return next
			}
			old := ask("", firstCount)
			ask("", firstCount)
			r = boundRestore(t, w)
			fresh := ask(old, firstCount)
			if fresh == old {
				t.Fatal("server restart retained previous decision")
			}
			if out, text := call(fresh); out["reason"] == nil || out["interrupted"] != nil || w.restores != firstCount+1 {
				t.Fatalf("fresh consent did not send exactly one restore: writes=%d, %s", w.restores, text)
			}
			ask(fresh, firstCount+1)
			ask("", firstCount+1)
			if legacy {
				after, err := os.ReadFile(legacyPath)
				if err != nil || !bytes.Equal(orig, after) {
					t.Fatalf("legacy record changed: %v", err)
				}
			}
		})
	}
}

func TestProjectRecoveryLegacyGoingOn(t *testing.T) {
	for _, held := range []bool{true, false} {
		label := "active"
		if held {
			label = "held"
		}
		t.Run(label, func(t *testing.T) {
			t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
			f := &ownerFake{}
			r := ownerRegistry(t, f, true, ownProject)
			build := r.newEngine
			r.newEngine = func(over map[string]any) (*engine.Engine, error) {
				eng, err := build(over)
				if eng != nil {
					eng.Config.ServiceAccountID = "vm-account"
				}
				return eng, err
			}
			root, _ := r.stateDir()
			in, err := intent.Open(intent.Dir(root), intent.Intent{Tool: "vm_reboot", Target: "vm_id=" + resMine, Key: &state.Maker{ServiceAccountID: "vm-account"}, Held: held, Sent: true, PID: os.Getpid(), StartedAt: time.Now()})
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(filepath.Join(in.Dir, in.ID+".json"))
			if err != nil {
				t.Fatal(err)
			}
			out, text, _ := callOwned(t, r, "vm_reboot", map[string]any{"vm_id": resMine}, true)
			if out["going_on"] != true || out["interrupted"] != nil || strings.Contains(text, in.ID) {
				t.Fatalf("expected a safe ongoing-operation answer: %s", text)
			}
			for _, req := range f.log() {
				if !strings.HasPrefix(req, "GET ") {
					t.Fatalf("reboot repeated: %s", req)
				}
			}
			after, err := os.ReadFile(filepath.Join(in.Dir, in.ID+".json"))
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("ongoing legacy record changed: %v", err)
			}
		})
	}
}

func TestProjectRecoveryDistinguishesOutputAndPrincipal(t *testing.T) {
	t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
	w := (&restoreWorld{}).stateIn(t)
	r := boundRestore(t, w)
	for _, prior := range []intent.Intent{
		{Name: "other-disk", Key: &state.Maker{ServiceAccountID: "restore-account"}},
		{Name: "restored", Key: &state.Maker{ServiceAccountID: "another-account"}},
	} {
		prior.Tool, prior.Target, prior.Ended, prior.Sent = "backup_restore", "backup_id="+brBackup, true, true
		if _, err := intent.Open(intent.ConfigDir(), prior); err != nil {
			t.Fatal(err)
		}
	}
	args := map[string]any{"backup_id": brBackup, "name": "restored", "confirmed": true}
	out, text, _ := callNamed(t, r, "backup_restore", args)
	if out["status"] != "created" || w.restores != 1 {
		t.Fatalf("unrelated legacy restore blocked the admitted action: %s", text)
	}

	// A display mask alone cannot prove which raw access key started another write.
	_, err := intent.Open(intent.ConfigDir(), intent.Intent{Tool: "backup_restore", Name: "uncertain", Target: "backup_id=" + brBackup,
		Key: &state.Maker{KeyID: "****"}, Ended: true, Sent: true, StartedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	args["name"] = "uncertain"
	out, text, _ = callNamed(t, r, "backup_restore", args)
	if out["status"] != "confirmation_required" || out["interrupted"] != true || w.restores != 1 {
		t.Fatalf("ambiguous principal sent another restore: %s", text)
	}
}

// The card and the client may use different UUID spellings. Both the
// admission check and the planner must agree on the same project.
func TestProjectAdmissionCanonicalOwner(t *testing.T) {
	t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
	w := (&restoreWorld{proj: " " + strings.ToUpper(raProject) + " "}).stateIn(t)
	r := boundRestore(t, w)
	out, text, _ := callNamed(t, r, "backup_restore", map[string]any{"backup_id": brBackup, "name": "restored"})
	project, note := previewProject(out)
	if out["status"] != "confirmation_required" || project != raProject || note != "" || w.restores != 0 {
		t.Fatalf("canonical owner did not reach its preview: %s", text)
	}
}

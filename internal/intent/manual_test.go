// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package intent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func manualFixture(t *testing.T) (string, Intent, func() (*ManualSnapshot, error)) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
	rec, err := Open(Dir(root), Intent{Tool: "redis_create", Name: "data", Surface: "cli", StartedAt: time.Now(), Ended: true, Counts: true, Sent: true, Key: &state.Maker{ServiceAccountID: "account", KeyID: "1234****5678"}, ProjectID: "project"})
	if err != nil {
		t.Fatal(err)
	}
	load := func() (*ManualSnapshot, error) { return PreviewManual(root, rec.ID, "default") }
	return root, rec, load
}

func TestManualExactVersion(t *testing.T) {
	root, rec, load := manualFixture(t)
	s, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.Eligible(ManualOwner{Key: rec.Key}, "project"); err != nil {
		t.Fatal(err)
	}
	path := s.source.Name()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = config.WriteFileAtomic(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(t.Context(), load); err == nil {
		t.Fatal("applied a stale preview to identical bytes in a new inode")
	}
	current, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer current.Close()
	if err = current.Apply(t.Context(), load); err != nil {
		t.Fatal(err)
	}
	if err = current.Apply(t.Context(), load); err != nil {
		t.Fatal(err)
	}
	match, err := current.Marked()
	if !match || err != nil {
		t.Fatal(match, err)
	}
	dirs, err := filepath.Glob(filepath.Join(current.audit, "decision-*"))
	if err != nil || len(dirs) != 1 {
		t.Fatal(dirs, err)
	}
	if p := Pending(Dir(root)); len(p) != 1 || p[0].ID != rec.ID {
		t.Fatal("old reader lost its receipt", p)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, b) {
		t.Fatal("original changed", err)
	}
	if err = config.WriteFileAtomic(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	fresh, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if yes, err := fresh.Marked(); err != nil || yes {
		t.Fatal("replacement was hidden", yes, err)
	}
	if err = fresh.Apply(t.Context(), load); err != nil {
		t.Fatal(err)
	}
	dirs, _ = filepath.Glob(filepath.Join(current.audit, "decision-*"))
	if len(dirs) != 2 {
		t.Fatal(dirs)
	}
}

func TestManualFailureKeepsReceipt(t *testing.T) {
	_, rec, load := manualFixture(t)
	s, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	stages := 0
	err = s.Apply(t.Context(), func() (*ManualSnapshot, error) {
		stages++
		if stages == 2 {
			return nil, errors.New("changed before publication")
		}
		return load()
	})
	if err == nil {
		t.Fatal("published despite failed recheck")
	}
	// An interrupted preparer leaves only a private staging directory.
	stage, err := os.MkdirTemp(s.audit, ".prepare-")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Link(s.source.Name(), filepath.Join(stage, "receipt")); err != nil {
		t.Fatal(err)
	}
	if yes, err := s.Marked(); err != nil || yes {
		t.Fatal(yes, err)
	}
	if err = s.Apply(t.Context(), load); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(s.audit, "decision-*", "decision.json"))
	if len(files) != 1 {
		t.Fatal(files)
	}
	if err = os.WriteFile(files[0], []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if yes, err := s.Marked(); err == nil || yes {
		t.Fatal("broken audit accepted")
	}
	if err = s.Apply(t.Context(), load); err == nil {
		t.Fatal("silently repaired broken evidence")
	}
	if _, err = os.Stat(recordPath(rec.Dir, rec.ID)); err != nil {
		t.Fatal(err)
	}
}

func TestManualConcurrentProcesses(t *testing.T) {
	if root := os.Getenv("EVO_TEST_MANUAL_CHILD_ROOT"); root != "" {
		load := func() (*ManualSnapshot, error) {
			return PreviewManual(root, os.Getenv("EVO_TEST_MANUAL_CHILD_ID"), "default")
		}
		s, err := load()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err = s.Apply(t.Context(), load); err != nil {
			t.Fatal(err)
		}
		return
	}
	root, rec, load := manualFixture(t)
	var cmds []*exec.Cmd
	for range 2 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestManualConcurrentProcesses$")
		cmd.Env = append(os.Environ(), "EVO_TEST_MANUAL_CHILD_ROOT="+root, "EVO_TEST_MANUAL_CHILD_ID="+rec.ID)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, cmd)
	}
	for _, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	s, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dirs, _ := filepath.Glob(filepath.Join(s.audit, "decision-*"))
	if len(dirs) != 1 {
		t.Fatal(dirs)
	}
}

func TestManualReplacementAfterPublication(t *testing.T) {
	_, _, load := manualFixture(t)
	s, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	path := s.source.Name()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	checks := 0
	err = s.Apply(t.Context(), func() (*ManualSnapshot, error) {
		checks++
		if checks == 3 {
			if e := config.WriteFileAtomic(path, data, 0600); e != nil {
				t.Fatalf("old writer could not replace the receipt after publication: %v", e)
			}
		}
		return load()
	})
	if err == nil || checks != 3 {
		t.Fatal("replacement accepted", checks, err)
	}
	fresh, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if v, e := fresh.Marked(); v || e != nil {
		t.Fatal(v, e)
	}
	marks, _ := filepath.Glob(filepath.Join(s.audit, "decision-*"))
	if len(marks) != 1 {
		t.Fatal("lost audit for former version", marks)
	}
}

func TestManualScopeAndUnreadableAnchor(t *testing.T) {
	root, rec, load := manualFixture(t)
	s, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.Apply(t.Context(), load); err != nil {
		t.Fatal(err)
	}
	otherProfile, err := PreviewManual(root, rec.ID, "another")
	if err != nil {
		t.Fatal(err)
	}
	defer otherProfile.Close()
	if closed, e := otherProfile.Marked(); closed || e != nil {
		t.Fatal("profile crossed", closed, e)
	}
	other := t.TempDir()
	if err = os.MkdirAll(Dir(other), 0700); err != nil {
		t.Fatal(err)
	}
	otherPath := recordPath(Dir(other), rec.ID)
	if err = os.Link(s.source.Name(), otherPath); err != nil {
		t.Fatal(err)
	}
	otherDir, err := PreviewManual(other, rec.ID, "default")
	if err != nil {
		t.Fatal(err)
	}
	defer otherDir.Close()
	if closed, e := otherDir.Marked(); closed || e != nil {
		t.Fatal("directory crossed", closed, e)
	}
	if err = os.MkdirAll(ConfigDir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.Link(s.source.Name(), recordPath(ConfigDir(), rec.ID)); err != nil {
		t.Fatal(err)
	}
	if x, e := load(); e == nil {
		x.Close()
		t.Fatal("duplicate id accepted")
	}
	anchors, _ := filepath.Glob(filepath.Join(s.audit, "decision-*", "receipt"))
	if len(anchors) != 1 {
		t.Fatal(anchors)
	}
	if err = os.Remove(anchors[0]); err != nil {
		t.Fatal(err)
	}
	if closed, e := s.Marked(); closed || e == nil {
		t.Fatal("lost anchor accepted", closed, e)
	}
}

func TestManualPublicationErrorKeepsOriginal(t *testing.T) {
	_, rec, load := manualFixture(t)
	s, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Make the intended staging parent a file. A write failure cannot dismiss the receipt.
	if err = os.WriteFile(filepath.Dir(s.audit), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(t.Context(), load); err == nil {
		t.Fatal("applied without a writable audit directory")
	}
	if p := Pending(rec.Dir); len(p) != 1 || p[0].ID != rec.ID {
		t.Fatal(p)
	}
}

func TestManualOwnerEvidence(t *testing.T) {
	_, _, load := manualFixture(t)
	s, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const (
		rawKeyA      = "1234aaaa5678"
		rawKeySameMs = "1234bbbb5678" // different key sharing the same display mask 1234****5678
		rawKeyOther  = "0000xxxx9999"
		secretA      = "secret-aaaa-1111"
		secretOther  = "secret-bbbb-2222"
	)
	maskA := config.MaskKeyID(rawKeyA)
	if maskA != config.MaskKeyID(rawKeySameMs) {
		t.Fatalf("expected colliding masks for test keys, got %q vs %q", maskA, config.MaskKeyID(rawKeySameMs))
	}
	fpA := KeyFingerprint(rawKeyA)
	fpSameMs := KeyFingerprint(rawKeySameMs)
	fpOther := KeyFingerprint(rawKeyOther)
	authA := KeyAuthDigest(rawKeyA, secretA)
	authWrongSecret := KeyAuthDigest(rawKeyA, secretOther)
	authSameMs := KeyAuthDigest(rawKeySameMs, secretA)
	authOther := KeyAuthDigest(rawKeyOther, secretOther)

	for _, tc := range []struct {
		name       string
		recSA      string
		recKeyMask string
		recFP      string
		recAuth    string
		curSA      string
		curKeyMask string
		curFP      string
		curAuth    string
		recProject string
		curProject string
		allowed    bool
	}{
		{"mask only without sa or fp refused", "", maskA, "", "", "", maskA, fpA, authA, "project", "project", false},
		{"sa on record only without fp refused", "account", maskA, "", "", "", maskA, fpA, authA, "project", "project", false},
		{"sa on current only without fp refused", "", maskA, "", "", "account", maskA, fpA, authA, "project", "project", false},
		{"different sa refused even with matching fp and auth", "account", maskA, fpA, authA, "other", maskA, fpA, authA, "project", "project", false},
		{"same sa allows rotated key", "account", maskA, fpA, authA, "account", config.MaskKeyID(rawKeyOther), fpOther, authOther, "project", "project", true},
		{"static key matching fp mask and auth allowed", "", maskA, fpA, authA, "", maskA, fpA, authA, "project", "project", true},
		{"static key different secret refused", "", maskA, fpA, authA, "", maskA, fpA, authWrongSecret, "project", "project", false},
		{"static key missing receipt auth digest refused", "", maskA, fpA, "", "", maskA, fpA, authA, "project", "project", false},
		{"static key missing caller auth digest refused", "", maskA, fpA, authA, "", maskA, fpA, "", "project", "project", false},
		{"static key different key same mask refused", "", maskA, fpA, authA, "", maskA, fpSameMs, authSameMs, "project", "project", false},
		{"static key empty caller fp refused", "", maskA, fpA, authA, "", maskA, "", authA, "project", "project", false},
		{"static key tampered receipt mask refused", "", config.MaskKeyID(rawKeyOther), fpA, authA, "", maskA, fpA, authA, "project", "project", false},
		{"cross-mode login receipt with exact same env key refused", "account", maskA, fpA, authA, "", maskA, fpA, authA, "project", "project", false},
		{"cross-mode login receipt with different env key refused", "account", maskA, fpA, authA, "", maskA, fpSameMs, authSameMs, "project", "project", false},
		{"uuid project case folded", "", maskA, fpA, authA, "", maskA, fpA, authA, "00000000-0000-4000-8000-00000000AABB", "00000000-0000-4000-8000-00000000aabb", true},
		{"different project refused", "", maskA, fpA, authA, "", maskA, fpA, authA, "00000000-0000-4000-8000-00000000aabb", "00000000-0000-4000-8000-00000000ccdd", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.Record.Key = &state.Maker{ServiceAccountID: tc.recSA, KeyID: tc.recKeyMask}
			s.Record.KeyFingerprint = tc.recFP
			s.Record.KeyAuthDigest = tc.recAuth
			s.Record.ProjectID = tc.recProject
			owner := ManualOwner{
				Key:         &state.Maker{ServiceAccountID: tc.curSA, KeyID: tc.curKeyMask},
				Fingerprint: tc.curFP,
				AuthDigest:  tc.curAuth,
			}
			err := s.Eligible(owner, tc.curProject)
			if (err == nil) != tc.allowed {
				t.Errorf("%s: Eligible = %v, want allowed=%v", tc.name, err, tc.allowed)
			}
		})
	}

	t.Run("ManualOwnerFromConfig requires complete key and secret pair", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cfg  config.Config
			want bool
		}{
			{"empty", config.Config{}, false},
			{"key only", config.Config{KeyID: rawKeyA, ServiceAccountID: "account"}, false},
			{"secret only", config.Config{Secret: secretA, ServiceAccountID: "account"}, false},
			{"complete static pair", config.Config{KeyID: rawKeyA, Secret: secretA}, true},
			{"complete login pair", config.Config{KeyID: rawKeyA, Secret: secretA, ServiceAccountID: "account"}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := ManualOwnerFromConfig(tc.cfg)
				if (got.Key != nil) != tc.want {
					t.Fatalf("ManualOwnerFromConfig(%+v) = %+v, want present=%v", tc.cfg, got, tc.want)
				}
				if tc.want {
					if got.Fingerprint != fpA || got.AuthDigest != authA || got.Key.KeyID != maskA {
						t.Fatalf("unexpected ManualOwner fields: %+v", got)
					}
					if strings.Contains(got.Fingerprint+got.AuthDigest+got.Key.KeyID, rawKeyA) || strings.Contains(got.Fingerprint+got.AuthDigest+got.Key.KeyID, secretA) {
						t.Fatalf("raw credentials leaked into ManualOwner: %+v", got)
					}
				} else if got.Fingerprint != "" || got.AuthDigest != "" {
					t.Fatalf("partial ManualOwner must be empty, got %+v", got)
				}
			})
		}
	})
}

func TestManualLegacyLivePIDRefused(t *testing.T) {
	key := &state.Maker{ServiceAccountID: "account", KeyID: "1234****5678"}
	for _, tc := range []struct {
		name  string
		pid   int
		start time.Time
	}{
		{"25h old live ppid", os.Getppid(), time.Now().Add(-25 * time.Hour)},
		{"25h old current pid", os.Getpid(), time.Now().Add(-25 * time.Hour)},
		{"future start live ppid", os.Getppid(), time.Now().Add(time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
			dir := Dir(root)
			if err := config.MkdirPrivate(dir); err != nil {
				t.Fatal(err)
			}
			rec := Intent{
				Dir:       dir,
				ID:        "0123456789abcdef",
				Tool:      "redis_create",
				Name:      "data",
				Surface:   "cli",
				StartedAt: tc.start,
				Machine:   thisMachine(),
				PID:       tc.pid,
				Counts:    true,
				Sent:      true,
				Key:       key,
				ProjectID: "project",
			}
			if err := write(rec); err != nil {
				t.Fatal(err)
			}
			load := func() (*ManualSnapshot, error) { return PreviewManual(root, rec.ID, "default") }
			s, err := load()
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if s.Record.OwnerLock || s.Record.Ended {
				t.Fatalf("expected unfinished legacy receipt: %+v", s.Record)
			}
			if err := s.Eligible(ManualOwner{Key: key}, "project"); err == nil {
				t.Fatalf("Eligible accepted unfinished legacy receipt with live PID %d", tc.pid)
			}
			if err := s.Apply(t.Context(), load); err == nil {
				t.Fatalf("Apply accepted unfinished legacy receipt with live PID %d", tc.pid)
			}
			if files, _ := filepath.Glob(filepath.Join(config.Dir(), "intent-decisions", "*", "decision-*", "decision.json")); len(files) != 0 {
				t.Fatalf("decision published for live legacy PID: %v", files)
			}
		})
	}

	t.Run("25h old dead pid allowed", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
		dir := Dir(root)
		if err := config.MkdirPrivate(dir); err != nil {
			t.Fatal(err)
		}
		rec := Intent{
			Dir:       dir,
			ID:        "fedcba9876543210",
			Tool:      "redis_create",
			Name:      "data",
			Surface:   "cli",
			StartedAt: time.Now().Add(-25 * time.Hour),
			Machine:   thisMachine(),
			PID:       deadPID(t),
			Counts:    true,
			Sent:      true,
			Key:       key,
			ProjectID: "project",
		}
		if err := write(rec); err != nil {
			t.Fatal(err)
		}
		load := func() (*ManualSnapshot, error) { return PreviewManual(root, rec.ID, "default") }
		s, err := load()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err := s.Eligible(ManualOwner{Key: key}, "project"); err != nil {
			t.Fatalf("Eligible refused dead legacy PID: %v", err)
		}
		if err := s.Apply(t.Context(), load); err != nil {
			t.Fatalf("Apply refused dead legacy PID: %v", err)
		}
	})
}

func TestManualUnsafeReceiptPermissions(t *testing.T) {
	for _, mode := range []os.FileMode{0o664, 0o666} {
		t.Run(mode.String(), func(t *testing.T) {
			root, rec, load := manualFixture(t)
			path := recordPath(rec.Dir, rec.ID)
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			if s, err := load(); err == nil {
				s.Close()
				t.Fatalf("PreviewManual accepted receipt with mode %04o", mode)
			}
			if files, _ := filepath.Glob(filepath.Join(config.Dir(), "intent-decisions", "*", "decision-*", "decision.json")); len(files) != 0 {
				t.Fatalf("decision published for unsafe receipt mode %04o: %v", mode, files)
			}
			if p := Pending(Dir(root)); len(p) != 1 || p[0].ID != rec.ID {
				t.Fatalf("original receipt affected: %+v", p)
			}
		})
	}

	t.Run("hardlink to world-writable receipt", func(t *testing.T) {
		root, rec, load := manualFixture(t)
		origPath := recordPath(rec.Dir, rec.ID)
		data, err := os.ReadFile(origPath)
		if err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "shared.json")
		if err := os.WriteFile(outside, data, 0o666); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(outside, 0o666); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(origPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(outside, origPath); err != nil {
			t.Fatal(err)
		}
		if s, err := load(); err == nil {
			s.Close()
			t.Fatalf("PreviewManual accepted hardlink to 0666 receipt in %s", root)
		}
		if files, _ := filepath.Glob(filepath.Join(config.Dir(), "intent-decisions", "*", "decision-*", "decision.json")); len(files) != 0 {
			t.Fatalf("decision published for hardlink to 0666 receipt: %v", files)
		}
	})

	t.Run("chmod after preview blocks apply", func(t *testing.T) {
		_, rec, load := manualFixture(t)
		s, err := load()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err := os.Chmod(recordPath(rec.Dir, rec.ID), 0o664); err != nil {
			t.Fatal(err)
		}
		if err := s.Apply(t.Context(), load); err == nil {
			t.Fatal("Apply published decision after receipt became group-writable")
		}
		if files, _ := filepath.Glob(filepath.Join(config.Dir(), "intent-decisions", "*", "decision-*", "decision.json")); len(files) != 0 {
			t.Fatalf("decision published after receipt chmod: %v", files)
		}
	})

	t.Run("group-writable intents directory", func(t *testing.T) {
		_, rec, load := manualFixture(t)
		if err := os.Chmod(rec.Dir, 0o775); err != nil {
			t.Fatal(err)
		}
		if s, err := load(); err == nil {
			s.Close()
			t.Fatal("PreviewManual accepted receipt in group-writable intents directory")
		}
	})
}

func TestManualActiveOwnerLockRefused(t *testing.T) {
	key := &state.Maker{ServiceAccountID: "account", KeyID: "1234****5678"}
	for _, tc := range []struct {
		name           string
		symlink        bool
		wantOpenedHere bool
	}{
		{"direct directory", false, true},
		{"symlinked directory", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			realRoot, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			root := realRoot
			if tc.symlink {
				linkParent, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				root = filepath.Join(linkParent, "workspace")
				if err := os.Symlink(realRoot, root); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())

			rec, err := Open(Dir(root), Intent{
				Tool:      "redis_create",
				Name:      "active-owner-target",
				Surface:   "cli",
				PID:       os.Getpid(),
				StartedAt: time.Now(),
				Counts:    true,
				Sent:      true,
				Key:       key,
				ProjectID: "project",
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { releaseOwner(rec) })
			if !rec.OwnerLock || rec.Ended {
				t.Fatalf("expected unfinished owner-locked receipt: %+v", rec)
			}

			previewOnly := func() (*ManualSnapshot, error) {
				return PreviewManual(root, rec.ID, "default")
			}
			load := func() (*ManualSnapshot, error) {
				snap, err := PreviewManual(root, rec.ID, "default")
				if err != nil {
					return nil, err
				}
				if err := snap.Eligible(ManualOwner{Key: key}, "project"); err != nil {
					snap.Close()
					return nil, err
				}
				return snap, nil
			}

			s, err := PreviewManual(root, rec.ID, "default")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()

			if got := s.Record.OpenedHere(); got != tc.wantOpenedHere {
				t.Fatalf("OpenedHere() = %v, want %v (open dir=%q, preview dir=%q)", got, tc.wantOpenedHere, rec.Dir, s.Record.Dir)
			}
			if !s.Record.InFlight() {
				t.Fatal("expected unfinished receipt with held owner lock to be InFlight")
			}
			if err := s.Eligible(ManualOwner{Key: key}, "project"); err == nil {
				t.Fatal("Eligible accepted unfinished receipt with held owner lock")
			}
			if snap, err := load(); err == nil {
				snap.Close()
				t.Fatal("CLI load/eligibility check accepted unfinished receipt with held owner lock")
			}
			// Apply must enforce the active owner lock invariant directly even when
			// recheck only reopens the snapshot without calling Eligible.
			if err := s.Apply(t.Context(), previewOnly); err == nil {
				t.Fatal("D121: Apply(previewOnly) published decision while owner lock was held")
			}
			if err := s.Apply(t.Context(), load); err == nil {
				t.Fatal("Apply accepted unfinished receipt with held owner lock")
			}
			if files, err := filepath.Glob(filepath.Join(config.Dir(), "intent-decisions", "*", "decision-*", "decision.json")); err != nil || len(files) != 0 {
				t.Fatalf("decision files published for active owner-locked receipt: %v (err=%v)", files, err)
			}
			if dirs, err := filepath.Glob(filepath.Join(config.Dir(), "intent-decisions", "*", "decision-*")); err != nil || len(dirs) != 0 {
				t.Fatalf("decision directories published for active owner-locked receipt: %v (err=%v)", dirs, err)
			}
			if marked, err := s.Marked(); err != nil || marked {
				t.Fatalf("Marked() = (%v, %v), want (false, nil)", marked, err)
			}

			// Once the owner lock is released, the abandoned receipt becomes eligible and closable.
			releaseOwner(rec)
			if s.Record.InFlight() {
				t.Fatal("expected receipt to stop being InFlight after owner lock release")
			}
			if err := s.Eligible(ManualOwner{Key: key}, "project"); err != nil {
				t.Fatalf("Eligible refused receipt after owner lock release: %v", err)
			}
			if err := s.Apply(t.Context(), previewOnly); err != nil {
				t.Fatalf("Apply(previewOnly) refused receipt after owner lock release: %v", err)
			}
			if files, err := filepath.Glob(filepath.Join(config.Dir(), "intent-decisions", "*", "decision-*", "decision.json")); err != nil || len(files) != 1 {
				t.Fatalf("expected 1 decision file after owner lock release, got %v (err=%v)", files, err)
			}
		})
	}
}

func TestD121_ManualDecisionJSONContract(t *testing.T) {
	_, rec, load := manualFixture(t)
	s, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Eligible(ManualOwner{Key: rec.Key}, "project"); err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(t.Context(), load); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(config.Dir(), "intent-decisions", "*", "decision-*", "decision.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("D121: expected 1 decision.json file, got %v (err=%v)", files, err)
	}
	rawBytes, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatalf("D121: read decision.json: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		t.Fatalf("D121: invalid decision.json: %v (%s)", err, rawBytes)
	}
	if got, ok := raw["cloud_outcome"].(string); !ok || got != "unknown" {
		t.Fatalf("D121: decision.json literal key \"cloud_outcome\" = %#v, want \"unknown\" (raw=%s)", raw["cloud_outcome"], rawBytes)
	}
	if got, ok := raw["decision"].(string); !ok || got != "closed_locally" {
		t.Fatalf("D121: decision.json literal key \"decision\" = %#v, want \"closed_locally\"", raw["decision"])
	}
	if got, ok := raw["confirmation"].(string); !ok || got != "terminal_full_id" {
		t.Fatalf("D121: decision.json literal key \"confirmation\" = %#v, want \"terminal_full_id\"", raw["confirmation"])
	}
	if got, ok := raw["intent_id"].(string); !ok || got != rec.ID {
		t.Fatalf("D121: decision.json literal key \"intent_id\" = %#v, want %q", raw["intent_id"], rec.ID)
	}
	if got, ok := raw["format"].(float64); !ok || got != 1 {
		t.Fatalf("D121: decision.json literal key \"format\" = %#v, want 1", raw["format"])
	}
}

func TestManualMissingReceiptLocalized(t *testing.T) {
	const missingID = "0123456789abcdef"
	for _, hasDir := range []bool{false, true} {
		dirLabel := "no-intents-dir"
		if hasDir {
			dirLabel = "empty-intents-dir"
		}
		for _, tc := range []struct {
			lang      string
			want      string
			forbidden []string
		}{
			{i18n.RU, "не найдена", []string{"open ", "no such file", "file does not exist", "was not found"}},
			{i18n.EN, "was not found", []string{"open ", "no such file", "file does not exist"}},
		} {
			t.Run(dirLabel+"/"+tc.lang, func(t *testing.T) {
				root := t.TempDir()
				t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
				if hasDir {
					if err := os.MkdirAll(Dir(root), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				orig := i18n.Lang()
				i18n.SetLang(tc.lang)
				defer i18n.SetLang(orig)
				s, err := PreviewManual(root, missingID, "default")
				if err == nil {
					s.Close()
					t.Fatalf("D121: PreviewManual succeeded for missing receipt %s", missingID)
				}
				if got := clerrors.ExitCode(err); got != clerrors.ExitGeneral {
					t.Fatalf("D121: ExitCode(%v) = %d, want %d", err, got, clerrors.ExitGeneral)
				}
				if got := clerrors.Reason(err); got != clerrors.ReasonGeneral {
					t.Fatalf("D121: Reason(%v) = %q, want %q", err, got, clerrors.ReasonGeneral)
				}
				msg := err.Error()
				if !strings.Contains(msg, tc.want) || !strings.Contains(msg, missingID) {
					t.Fatalf("D121: %s error = %q, want substring %q and ID %q", tc.lang, msg, tc.want, missingID)
				}
				for _, bad := range tc.forbidden {
					if strings.Contains(strings.ToLower(msg), bad) {
						t.Fatalf("D121: %s error %q leaked raw OS/other-language phrase %q", tc.lang, msg, bad)
					}
				}
			})
		}
	}
}

func TestManualCancellationAtPublication(t *testing.T) {
	_, _, load := manualFixture(t)
	s, err := load()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	checks := 0
	err = s.Apply(ctx, func() (*ManualSnapshot, error) {
		fresh, err := load()
		checks++
		if checks == 2 {
			cancel()
		}
		return fresh, err
	})
	if !errors.Is(err, context.Canceled) || checks != 2 {
		t.Fatalf("checks=%d err=%v", checks, err)
	}
	if marked, err := s.Marked(); marked || err != nil {
		t.Fatalf("marked=%t err=%v", marked, err)
	}
}

func TestManualAnchorCrossDeviceLocalized(t *testing.T) {
	orig := i18n.Lang()
	defer i18n.SetLang(orig)
	for _, tc := range []struct {
		lang string
		want []string
	}{
		{"en", []string{"working directory", "configuration directory", "same filesystem", "receipt is unchanged"}},
		{"ru", []string{"рабочий каталог", "каталог конфигурации", "одной файловой системе", "квитанция сохранена"}},
	} {
		i18n.SetLang(tc.lang)
		err := manualAnchorError(&os.LinkError{Op: "link", Old: "from", New: "to", Err: syscall.EXDEV})
		if !errors.Is(err, syscall.EXDEV) {
			t.Fatalf("missing EXDEV: %v", err)
		}
		for _, want := range tc.want {
			if !strings.Contains(strings.ToLower(err.Error()), want) {
				t.Errorf("missing %q in %v", want, err)
			}
		}
		if err := manualAnchorError(os.ErrPermission); !errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), tc.want[2]) {
			t.Errorf("unrelated error reported as cross-device failure: %v", err)
		}
	}
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package intent

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func addManualTestACL(t *testing.T, path, entry string) {
	t.Helper()
	if out, err := exec.Command("/bin/chmod", "+a", entry, path).CombinedOutput(); err != nil {
		t.Fatalf("add Darwin ACL %q on %s: %v: %s", entry, path, err, out)
	}
	t.Cleanup(func() {
		if out, err := exec.Command("/bin/chmod", "-N", path).CombinedOutput(); err != nil {
			t.Errorf("remove Darwin ACL on %s: %v: %s", path, err, out)
		}
	})
}

func assertSameUIDAndMode(t *testing.T, a, b string, wantMode os.FileMode) {
	t.Helper()
	sa, err := os.Lstat(a)
	if err != nil {
		t.Fatal(err)
	}
	sb, err := os.Lstat(b)
	if err != nil {
		t.Fatal(err)
	}
	ua, okA := sa.Sys().(*syscall.Stat_t)
	ub, okB := sb.Sys().(*syscall.Stat_t)
	if !okA || !okB || ua.Uid != ub.Uid {
		t.Fatalf("UID mismatch: %+v vs %+v", sa.Sys(), sb.Sys())
	}
	if sa.Mode().Perm() != wantMode || sb.Mode().Perm() != wantMode {
		t.Fatalf("mode mismatch: %04o vs %04o (want %04o)", sa.Mode().Perm(), sb.Mode().Perm(), wantMode)
	}
}

func TestManualDarwinExtendedACLRefused(t *testing.T) {
	key := &state.Maker{ServiceAccountID: "account", KeyID: "1234****5678"}

	t.Run("receipt file with identical UID and 0600 mode", func(t *testing.T) {
		cfgDir := t.TempDir()
		t.Setenv("CLOUDRU_CONFIG_DIR", cfgDir)
		root := t.TempDir()

		plainRec, err := Open(Dir(root), Intent{
			Tool: "redis_create", Name: "plain-receipt", Surface: "cli",
			StartedAt: time.Now(), Ended: true, Counts: true, Sent: true, Key: key, ProjectID: "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		aclRec, err := Open(Dir(root), Intent{
			Tool: "redis_create", Name: "acl-receipt", Surface: "cli",
			StartedAt: time.Now(), Ended: true, Counts: true, Sent: true, Key: key, ProjectID: "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		plainPath := recordPath(plainRec.Dir, plainRec.ID)
		aclPath := recordPath(aclRec.Dir, aclRec.ID)
		if err := os.Chmod(plainPath, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(aclPath, 0o600); err != nil {
			t.Fatal(err)
		}
		addManualTestACL(t, aclPath, "everyone allow read")
		assertSameUIDAndMode(t, plainPath, aclPath, 0o600)

		// Plain 0600 receipt succeeds.
		loadPlain := func() (*ManualSnapshot, error) { return PreviewManual(root, plainRec.ID, "default") }
		s, err := loadPlain()
		if err != nil {
			t.Fatalf("D121: plain 0600 receipt refused: %v", err)
		}
		defer s.Close()
		if err := s.Apply(t.Context(), loadPlain); err != nil {
			t.Fatalf("D121: Apply refused plain 0600 receipt: %v", err)
		}

		// Identical UID + 0600 receipt with granting Darwin ACL is refused before publication.
		if snap, err := PreviewManual(root, aclRec.ID, "default"); err == nil {
			snap.Close()
			t.Fatal("D121: PreviewManual accepted 0600 receipt carrying a Darwin extended ACL")
		}
		if files, _ := filepath.Glob(filepath.Join(cfgDir, "intent-decisions", "*", "decision-*", "decision.json")); len(files) != 1 {
			t.Fatalf("D121: expected only the plain receipt decision (1), got %v", files)
		}
	})

	t.Run("decision directory with identical UID and 0700 mode", func(t *testing.T) {
		root := t.TempDir()
		rec, err := Open(Dir(root), Intent{
			Tool: "redis_create", Name: "dir-acl-receipt", Surface: "cli",
			StartedAt: time.Now(), Ended: true, Counts: true, Sent: true, Key: key, ProjectID: "project",
		})
		if err != nil {
			t.Fatal(err)
		}

		plainCfg := t.TempDir()
		aclCfg := t.TempDir()
		plainDecisions := filepath.Join(plainCfg, "intent-decisions")
		aclDecisions := filepath.Join(aclCfg, "intent-decisions")
		if err := os.MkdirAll(plainDecisions, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(aclDecisions, 0o700); err != nil {
			t.Fatal(err)
		}
		addManualTestACL(t, aclDecisions, "everyone allow list,search")
		assertSameUIDAndMode(t, plainDecisions, aclDecisions, 0o700)

		// Plain 0700 intent-decisions directory succeeds.
		t.Setenv("CLOUDRU_CONFIG_DIR", plainCfg)
		load := func() (*ManualSnapshot, error) { return PreviewManual(root, rec.ID, "default") }
		sPlain, err := load()
		if err != nil {
			t.Fatalf("D121: PreviewManual failed with plain 0700 decision dir: %v", err)
		}
		defer sPlain.Close()
		if err := sPlain.Apply(t.Context(), load); err != nil {
			t.Fatalf("D121: Apply failed with plain 0700 decision dir: %v", err)
		}

		// Identical UID + 0700 intent-decisions directory with granting Darwin ACL fails closed before publication.
		t.Setenv("CLOUDRU_CONFIG_DIR", aclCfg)
		sACL, err := load()
		if err != nil {
			t.Fatalf("D121: PreviewManual failed before decision dir check: %v", err)
		}
		defer sACL.Close()
		if err := sACL.Apply(t.Context(), load); err == nil {
			t.Fatal("D121: Apply published decision into 0700 intent-decisions dir carrying a Darwin extended ACL")
		}
		if files, _ := filepath.Glob(filepath.Join(aclCfg, "intent-decisions", "*", "decision-*", "decision.json")); len(files) != 0 {
			t.Fatalf("D121: decision published under Darwin ACL directory: %v", files)
		}
		if HasManualDecisions() {
			t.Fatal("D121: HasManualDecisions trusted 0700 intent-decisions dir carrying a Darwin extended ACL")
		}
	})

	t.Run("config directory with identical UID and 0700 mode", func(t *testing.T) {
		root := t.TempDir()
		rec, err := Open(Dir(root), Intent{
			Tool: "redis_create", Name: "cfg-acl-receipt", Surface: "cli",
			StartedAt: time.Now(), Ended: true, Counts: true, Sent: true, Key: key, ProjectID: "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		plainCfg := t.TempDir()
		aclCfg := t.TempDir()
		if err := os.Chmod(plainCfg, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(aclCfg, 0o700); err != nil {
			t.Fatal(err)
		}
		addManualTestACL(t, aclCfg, "everyone allow add_file,delete_child")
		assertSameUIDAndMode(t, plainCfg, aclCfg, 0o700)

		t.Setenv("CLOUDRU_CONFIG_DIR", aclCfg)
		if snap, err := PreviewManual(root, rec.ID, "default"); err == nil {
			snap.Close()
			t.Fatal("D121: PreviewManual accepted 0700 config dir carrying a Darwin extended ACL")
		}
		if files, _ := filepath.Glob(filepath.Join(config.Dir(), "intent-decisions", "*", "decision-*", "decision.json")); len(files) != 0 {
			t.Fatalf("D121: decision published under ACL config dir: %v", files)
		}
	})
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRestrictDirFileToOwner_NarrowsPermissiveModeAndRejectsInvalid(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := RestrictDirFileToOwner(nil, dir); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("nil dirFile: err = %v, want os.ErrInvalid", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	dirFile, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer dirFile.Close()

	// Reject foreign owner without modifying permissions.
	origEUID := currentEUID
	origChmod := chmodOpenDirFD
	t.Cleanup(func() {
		currentEUID = origEUID
		chmodOpenDirFD = origChmod
	})
	chmodCalled := false
	currentEUID = func() int { return os.Geteuid() + 1 }
	chmodOpenDirFD = func(f *os.File, mode os.FileMode) error {
		chmodCalled = true
		return origChmod(f, mode)
	}
	if err := RestrictDirFileToOwner(dirFile, dir); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("foreign owner: err = %v, want os.ErrPermission", err)
	}
	if chmodCalled {
		t.Fatalf("foreign owner: chmod must not be attempted")
	}

	// Propagate fchmod error.
	wantErr := errors.New("fchmod failed")
	currentEUID = origEUID
	chmodOpenDirFD = func(*os.File, os.FileMode) error { return wantErr }
	if err := RestrictDirFileToOwner(dirFile, dir); !errors.Is(err, wantErr) {
		t.Fatalf("chmod error: err = %v, want %v", err, wantErr)
	}

	// Reject ineffective fchmod that leaves group/other bits set.
	chmodOpenDirFD = func(*os.File, os.FileMode) error { return nil }
	if err := RestrictDirFileToOwner(dirFile, dir); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("ineffective chmod: err = %v, want os.ErrPermission", err)
	}

	// Real fchmod narrows 0775 -> 0700 and re-check on 0700 succeeds.
	chmodOpenDirFD = origChmod
	if err := RestrictDirFileToOwner(dirFile, dir); err != nil {
		t.Fatalf("RestrictDirFileToOwner(0775): %v", err)
	}
	st, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Mode().Perm(); got != 0o700 {
		t.Fatalf("mode after RestrictDirFileToOwner = %04o, want 0700", got)
	}
	if err := RestrictDirFileToOwner(dirFile, dir); err != nil {
		t.Fatalf("RestrictDirFileToOwner(0700 repeat): %v", err)
	}
}

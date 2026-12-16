// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package intent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenPrivateSubdir_RejectsDevInoMismatchAfterOpenat(t *testing.T) {
	parentDir := t.TempDir()
	origDir := filepath.Join(parentDir, "visibility")
	targetDir := filepath.Join(parentDir, "target")
	for _, d := range []string{origDir, targetDir} {
		if err := os.Mkdir(d, 0o775); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o775); err != nil {
			t.Fatal(err)
		}
	}

	parentRoot, err := os.OpenRoot(parentDir)
	if err != nil {
		t.Fatal(err)
	}
	defer parentRoot.Close()

	origHook := beforeOpenSubdirRoot
	t.Cleanup(func() { beforeOpenSubdirRoot = origHook })
	var swapErr error
	beforeOpenSubdirRoot = func() {
		if err := os.Rename(origDir, filepath.Join(parentDir, "visibility.old")); err != nil {
			swapErr = err
			return
		}
		swapErr = os.Symlink("target", origDir)
	}

	sub, err := OpenPrivateSubdir(parentRoot, origDir, "visibility")
	if sub != nil {
		_ = sub.Close()
	}
	if swapErr != nil {
		t.Fatalf("swap hook failed: %v", swapErr)
	}
	if !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("OpenPrivateSubdir after swap err = %v, want os.ErrInvalid", err)
	}

	afterTarget, err := os.Lstat(targetDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := afterTarget.Mode().Perm(); got != 0o775 {
		t.Fatalf("swapped symlink target mode = %04o, want untouched 0775", got)
	}
}

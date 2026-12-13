// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package intent

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func verifyPrivateDirProtection(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat(%s): %v", path, err)
	}
	if !info.IsDir() {
		t.Fatalf("%s is not a directory: %v", path, info.Mode())
	}
	if perm := info.Mode().Perm(); perm&^0o700 != 0 {
		t.Fatalf("%s has non-owner permissions: %04o", path, perm)
	}
}

func countOpenFDs(t *testing.T) (int, bool) {
	t.Helper()
	fdDir := "/proc/self/fd"
	if runtime.GOOS == "darwin" || runtime.GOOS == "freebsd" || runtime.GOOS == "openbsd" || runtime.GOOS == "netbsd" || runtime.GOOS == "dragonfly" {
		fdDir = "/dev/fd"
	}
	f, err := os.Open(fdDir)
	if err != nil {
		return 0, false
	}
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		return 0, false
	}
	// Exclude the descriptor opened to enumerate fdDir itself.
	if len(names) > 0 {
		return len(names) - 1, true
	}
	return 0, true
}

func TestCountOpenFDs_TracksOpenDescriptor(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("descriptor tracking test targets darwin and linux")
	}
	before, ok := countOpenFDs(t)
	if !ok {
		t.Fatalf("countOpenFDs returned ok=false on %s", runtime.GOOS)
	}
	f, err := os.Create(filepath.Join(t.TempDir(), "probe"))
	if err != nil {
		t.Fatal(err)
	}
	during, ok := countOpenFDs(t)
	if !ok {
		_ = f.Close()
		t.Fatalf("countOpenFDs returned ok=false while file open on %s", runtime.GOOS)
	}
	if during <= before {
		_ = f.Close()
		t.Fatalf("countOpenFDs did not detect open file descriptor: before=%d during=%d", before, during)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	after, ok := countOpenFDs(t)
	if !ok || after > before {
		t.Fatalf("countOpenFDs did not return to baseline after close: ok=%v before=%d after=%d", ok, before, after)
	}
}

func TestOpenPrivateSubdir_NarrowsExistingPermissiveDirOnUnix(t *testing.T) {
	root := t.TempDir()
	intentsDir := Dir(root)
	visDir := filepath.Join(intentsDir, "visibility")
	if err := os.MkdirAll(visDir, 0o775); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{filepath.Dir(intentsDir), intentsDir, visDir} {
		if err := os.Chmod(d, 0o775); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(d)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o775 {
			t.Fatalf("%s mode before = %04o, want 0775", d, got)
		}
	}

	intentsRoot, err := OpenIntentsRoot(intentsDir)
	if err != nil {
		t.Fatalf("OpenIntentsRoot: %v", err)
	}
	defer intentsRoot.Close()

	visRoot, err := OpenPrivateSubdir(intentsRoot, visDir, "visibility")
	if err != nil {
		t.Fatalf("OpenPrivateSubdir(0775): %v", err)
	}
	_ = visRoot.Close()

	for _, d := range []string{filepath.Dir(intentsDir), intentsDir, visDir} {
		info, err := os.Lstat(d)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o700 {
			t.Fatalf("%s mode after = %04o, want 0700", d, got)
		}
		verifyPrivateDirProtection(t, d)
	}

	// Re-opening an already-0700 directory succeeds and keeps 0700.
	visRoot2, err := OpenPrivateSubdir(intentsRoot, visDir, "visibility")
	if err != nil {
		t.Fatalf("OpenPrivateSubdir(0700 repeat): %v", err)
	}
	_ = visRoot2.Close()
	info, err := os.Lstat(visDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("%s mode after repeat = %04o, want 0700", visDir, got)
	}
}

func TestOpenPrivateSubdir_RejectsRelativeSymlinkInsideParentWithoutChmod(t *testing.T) {
	parentDir := t.TempDir()
	targetDir := filepath.Join(parentDir, "target")
	if err := os.Mkdir(targetDir, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(targetDir, 0o775); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(targetDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o775 {
		t.Fatalf("target mode before = %04o, want 0775", got)
	}

	linkPath := filepath.Join(parentDir, "visibility")
	if err := os.Symlink("target", linkPath); err != nil {
		t.Fatalf("os.Symlink: %v", err)
	}

	parentRoot, err := os.OpenRoot(parentDir)
	if err != nil {
		t.Fatal(err)
	}
	defer parentRoot.Close()

	sub, err := OpenPrivateSubdir(parentRoot, linkPath, "visibility")
	if sub != nil {
		_ = sub.Close()
	}
	if err == nil {
		t.Fatalf("OpenPrivateSubdir followed relative symlink inside parent; want error")
	}

	afterTarget, err := os.Lstat(targetDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := afterTarget.Mode().Perm(); got != 0o775 {
		t.Fatalf("symlink target mode changed to %04o, want untouched 0775", got)
	}

	// Normal child directory inside the same parent still narrows 0775 -> 0700.
	plainDir := filepath.Join(parentDir, "plain")
	if err := os.Mkdir(plainDir, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(plainDir, 0o775); err != nil {
		t.Fatal(err)
	}
	plainRoot, err := OpenPrivateSubdir(parentRoot, plainDir, "plain")
	if err != nil {
		t.Fatalf("OpenPrivateSubdir(plain 0775): %v", err)
	}
	_ = plainRoot.Close()

	afterPlain, err := os.Lstat(plainDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := afterPlain.Mode().Perm(); got != 0o700 {
		t.Fatalf("plain dir mode after OpenPrivateSubdir = %04o, want 0700", got)
	}

	// Invalid multi-component or dot names are rejected without modifying target.
	for _, bad := range []string{"", ".", "..", "a/b"} {
		badRoot, err := OpenPrivateSubdir(parentRoot, filepath.Join(parentDir, bad), bad)
		if badRoot != nil {
			_ = badRoot.Close()
		}
		if !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("OpenPrivateSubdir(%q) err = %v, want os.ErrInvalid", bad, err)
		}
	}
}

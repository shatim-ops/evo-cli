// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package intent

import (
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

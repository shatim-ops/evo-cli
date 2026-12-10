// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package intent

import (
	"os"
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
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return 0, false
	}
	return len(entries), true
}

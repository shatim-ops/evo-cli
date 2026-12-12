// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSyncDir_ValidDirectoryAndRejectsNonDirectoryOrMissing(t *testing.T) {
	dir := t.TempDir()
	if err := SyncDir(dir); err != nil {
		t.Fatalf("SyncDir(%q): unexpected error: %v", dir, err)
	}

	file := filepath.Join(dir, "regular.txt")
	if err := os.WriteFile(file, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SyncDir(file); err == nil {
		t.Fatalf("SyncDir(%q): expected error for regular file, got nil", file)
	}

	missing := filepath.Join(dir, "does-not-exist")
	if err := SyncDir(missing); err == nil {
		t.Fatalf("SyncDir(%q): expected error for missing path, got nil", missing)
	}
}

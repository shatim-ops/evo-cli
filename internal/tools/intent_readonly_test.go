// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"errors"
	"os"
	"testing"
)

// readOnlyIntentDir makes a temporary directory readable but prevents the test
// process from adding entries. Check the effective permissions on every OS.
func readOnlyIntentDir(t *testing.T, dir string) {
	t.Helper()
	restrictIntentDir(t, dir)
	if _, err := os.ReadDir(dir); err != nil {
		t.Fatalf("read-only fixture cannot be read: %v", err)
	}
	f, err := os.CreateTemp(dir, ".write-check-")
	if err == nil {
		f.Close()
		t.Fatal("read-only fixture still permits writes")
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("read-only fixture: expected permission denied, got %v", err)
	}
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package tools

import (
	"os"
	"path/filepath"
	"testing"
)

func TestD119_StateBoundarySymlinkRejected(t *testing.T) {
	makeLink := func(t *testing.T, target, link string) {
		t.Helper()
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("os.Symlink(%s, %s): %v", target, link, err)
		}
	}
	verifyStateBoundaryLinkRejected(t, makeLink)
	verifyDoctorStateBoundaryLinkRejected(t, makeLink)
}

func TestD119_DoctorJSONRemoveFailureReturnsWarnAndRetries(t *testing.T) {
	verifyDoctorJSONRemoveFailureReturnsWarnAndRetries(t, func(t *testing.T, intentsDir, receiptID, _ string) func() {
		t.Helper()
		// Pre-create observed/ and <id>.meta.lock so saving observed/ and locking
		// <id>.meta.lock both succeed, while unlinking <id>.json fails with EACCES
		// on the read-only intents directory.
		if err := os.MkdirAll(filepath.Join(intentsDir, "observed"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(intentsDir, receiptID+".meta.lock"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(intentsDir, 0o500); err != nil {
			t.Fatal(err)
		}
		return func() {
			if err := os.Chmod(intentsDir, 0o700); err != nil {
				t.Errorf("restore chmod 0700 on %s: %v", intentsDir, err)
			}
		}
	})
}

func TestD119_DoctorAbandonedUnsentRemoveFailureReturnsWarnAndRetries(t *testing.T) {
	verifyDoctorAbandonedUnsentRemoveFailureReturnsWarnAndRetries(t, func(t *testing.T, intentsDir, receiptID, _ string) func() {
		t.Helper()
		if err := os.WriteFile(filepath.Join(intentsDir, receiptID+".meta.lock"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(intentsDir, 0o500); err != nil {
			t.Fatal(err)
		}
		return func() {
			if err := os.Chmod(intentsDir, 0o700); err != nil {
				t.Errorf("restore chmod 0700 on %s: %v", intentsDir, err)
			}
		}
	})
}

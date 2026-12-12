// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package tools

import (
	"os"
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"
)

func TestD119_StateBoundaryJunctionRejected(t *testing.T) {
	makeLink := func(t *testing.T, target, link string) {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
		if err != nil {
			t.Fatalf("mklink /J %s %s: %v (%s)", link, target, err, string(out))
		}
		t.Cleanup(func() { _ = os.Remove(link) })
	}
	verifyStateBoundaryLinkRejected(t, makeLink)
	verifyDoctorStateBoundaryLinkRejected(t, makeLink)
}

func TestD119_DoctorJSONRemoveFailureReturnsWarnAndRetries(t *testing.T) {
	verifyDoctorJSONRemoveFailureReturnsWarnAndRetries(t, func(t *testing.T, _, _, receiptPath string) func() {
		t.Helper()
		name, err := windows.UTF16PtrFromString(receiptPath)
		if err != nil {
			t.Fatal(err)
		}
		// Hold a read handle without FILE_SHARE_DELETE so doctor can read the
		// receipt while Close fails permanently when removing <id>.json.
		h, err := windows.CreateFile(name, windows.GENERIC_READ,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			t.Fatalf("CreateFile(%s): %v", receiptPath, err)
		}
		return func() {
			if err := windows.CloseHandle(h); err != nil {
				t.Errorf("CloseHandle(%s): %v", receiptPath, err)
			}
		}
	})
}

func TestD119_DoctorAbandonedUnsentRemoveFailureReturnsWarnAndRetries(t *testing.T) {
	verifyDoctorAbandonedUnsentRemoveFailureReturnsWarnAndRetries(t, func(t *testing.T, _, _, receiptPath string) func() {
		t.Helper()
		name, err := windows.UTF16PtrFromString(receiptPath)
		if err != nil {
			t.Fatal(err)
		}
		h, err := windows.CreateFile(name, windows.GENERIC_READ,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			t.Fatalf("CreateFile(%s): %v", receiptPath, err)
		}
		return func() {
			if err := windows.CloseHandle(h); err != nil {
				t.Errorf("CloseHandle(%s): %v", receiptPath, err)
			}
		}
	})
}

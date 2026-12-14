// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent

import (
	"errors"
	"os"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/history"
	"golang.org/x/sys/windows"
)

func TestReceiptPendingDeletionOnWindows(t *testing.T) {
	dir := Dir(t.TempDir())
	in, err := Open(dir, Intent{Tool: "vm_reboot", PID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { releaseOwner(in) })
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	// This reader permits deletion but keeps the file object alive after Close.
	reader, err := root.Open(in.ID + ".json")
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	Close(in, history.Outcome{Result: history.Found})
	if _, err := readReceipt(recordPath(dir, in.ID), in.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("opening a deleted receipt with an outstanding reader returned %v", err)
	}
	if got := Foreign(dir); len(got) != 0 {
		t.Fatalf("deleted receipt reported as foreign: %v", got)
	}
}

func TestForeignReportsUnshareableReceiptOnWindows(t *testing.T) {
	dir := Dir(t.TempDir())
	in, err := Open(dir, Intent{Tool: "vm_reboot", PID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	defer Close(in, history.Outcome{Result: history.Found})
	path := recordPath(dir, in.ID)
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := Foreign(dir)
	if err := windows.CloseHandle(handle); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != path {
		t.Errorf("unreadable receipt: got %v, want %s", got, path)
	}
	if got := Foreign(dir); len(got) != 0 {
		t.Errorf("readable receipt still reported as foreign: %v", got)
	}
}

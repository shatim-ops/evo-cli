// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package intent

import (
	"errors"
	"os"
	"testing"
	"unsafe"

	"github.com/shatim-ops/evo-cli/internal/config"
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
	if _, err := readReceiptInRoot(root, dir, in.ID+".json", in.ID); !errors.Is(err, os.ErrNotExist) {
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

func verifyPrivateFileProtection(t *testing.T, path string) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo(%s): %v", path, err)
	}
	control, _, err := sd.Control()
	if err != nil {
		t.Fatalf("sd.Control(%s): %v", path, err)
	}
	if control&windows.SE_DACL_PROTECTED == 0 {
		t.Fatalf("%s: DACL is not protected (SE_DACL_PROTECTED unset): %s", path, sd)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		t.Fatalf("%s: missing DACL: %v", path, err)
	}
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatalf("GetTokenUser: %v", err)
	}
	user := tu.User.Sid.String()
	sawUser := false
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			t.Fatalf("GetAce(%d): %v", i, err)
		}
		if ace.Header.AceFlags&windows.INHERITED_ACE != 0 {
			t.Fatalf("%s: unexpected inherited ACE in protected DACL: %s", path, sd)
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		switch {
		case sid.String() == user:
			sawUser = true
		case sid.IsWellKnown(windows.WinLocalSystemSid), sid.IsWellKnown(windows.WinBuiltinAdministratorsSid):
		default:
			t.Fatalf("%s: unexpected foreign principal %s in DACL: %s", path, sid, sd)
		}
	}
	if !sawUser {
		t.Fatalf("%s: current user missing from DACL: %s", path, sd)
	}
	if who := config.ForeignAccess(path, false); len(who) != 0 {
		t.Fatalf("%s: ForeignAccess = %v, want empty", path, who)
	}
	if warn := config.PrivateFileWarning(path); warn != "" {
		t.Fatalf("%s: PrivateFileWarning = %q, want empty", path, warn)
	}
}

func TestOpen_ReceiptHasProtectedOwnerDACLInPermissiveDirOnWindows(t *testing.T) {
	dir := Dir(t.TempDir())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Grant Everyone and Builtin\Users inheritable full control on the existing intents directory.
	sd, err := windows.SecurityDescriptorFromString("D:(A;OICI;FA;;;WD)(A;OICI;FA;;;BU)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	if len(config.ForeignAccess(dir, true)) == 0 {
		t.Fatalf("expected permissive inherited DACL on %s", dir)
	}

	rec, err := Open(dir, Intent{PID: os.Getpid(), Tool: "snat_create", Name: "nat-1"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = Close(rec, history.Outcome{Result: history.Found}) })

	receiptPath := recordPath(dir, rec.ID)
	verifyPrivateFileProtection(t, receiptPath)

	// Rewriting the receipt via MarkSent must preserve the protected owner-only DACL.
	if err := MarkSent(rec); err != nil {
		t.Fatalf("MarkSent: %v", err)
	}
	verifyPrivateFileProtection(t, receiptPath)
}

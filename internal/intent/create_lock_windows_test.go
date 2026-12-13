// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package intent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/shatim-ops/evo-cli/internal/config"
	"golang.org/x/sys/windows"
)

func verifyPrivateDirProtection(t *testing.T, path string) {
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
	if who := config.ForeignAccess(path, true); len(who) != 0 {
		t.Fatalf("%s: ForeignAccess = %v, want empty", path, who)
	}
	if warn := config.PrivateDirWarning(path); warn != "" {
		t.Fatalf("%s: PrivateDirWarning = %q, want empty", path, warn)
	}
}

func countOpenFDs(t *testing.T) (int, bool) {
	t.Helper()
	return 0, false
}

func TestOpenPrivateSubdir_RepairsPermissiveExistingDACLOnWindows(t *testing.T) {
	root := t.TempDir()
	intentsDir := Dir(root)
	visDir := filepath.Join(intentsDir, "visibility")
	if err := os.MkdirAll(visDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Grant Everyone and Users unprotected access to simulate inherited permissive DACL.
	sd, err := windows.SecurityDescriptorFromString("D:(A;OICI;FA;;;WD)(A;OICI;FA;;;BU)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(visDir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	if len(config.ForeignAccess(visDir, true)) == 0 {
		t.Fatalf("expected permissive DACL on %s before repair", visDir)
	}

	wantErr := errors.New("restrict ACL failed")
	origRestrict := restrictDirOnOpen
	restrictDirOnOpen = func(path string, restrict func() error) error {
		if filepath.Clean(path) == filepath.Clean(visDir) {
			return wantErr
		}
		return origRestrict(path, restrict)
	}
	t.Cleanup(func() { restrictDirOnOpen = origRestrict })

	intentsRoot, err := OpenIntentsRoot(intentsDir)
	if err != nil {
		t.Fatal(err)
	}
	defer intentsRoot.Close()
	for i := range 2 {
		sub, err := OpenPrivateSubdir(intentsRoot, visDir, "visibility")
		if sub != nil {
			_ = sub.Close()
		}
		if !errors.Is(err, wantErr) {
			t.Fatalf("attempt %d: OpenPrivateSubdir = %v, want %v", i+1, err, wantErr)
		}
	}

	restrictDirOnOpen = origRestrict
	sub, err := OpenPrivateSubdir(intentsRoot, visDir, "visibility")
	if err != nil {
		t.Fatalf("OpenPrivateSubdir after recovery: %v", err)
	}
	_ = sub.Close()
	verifyPrivateDirProtection(t, visDir)
}

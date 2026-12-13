// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package intent

import (
	"errors"
	"os"
	"os/exec"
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
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			t.Fatalf("%s: unexpected ACE type %d in protected DACL: %s", path, ace.Header.AceType, sd)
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

func setPermissiveUnprotectedDACL(t *testing.T, dir string) {
	t.Helper()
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
	if len(config.ForeignAccess(dir, true)) < 2 {
		t.Fatalf("expected permissive DACL on %s before test: %v", dir, config.ForeignAccess(dir, true))
	}
}

func assertPermissiveUnprotectedDACL(t *testing.T, dir string) {
	t.Helper()
	if who := config.ForeignAccess(dir, true); len(who) < 2 {
		t.Fatalf("%s DACL was unexpectedly narrowed: ForeignAccess = %v", dir, who)
	}
	sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo(%s): %v", dir, err)
	}
	control, _, err := sd.Control()
	if err != nil {
		t.Fatalf("sd.Control(%s): %v", dir, err)
	}
	if control&windows.SE_DACL_PROTECTED != 0 {
		t.Fatalf("%s unexpectedly gained SE_DACL_PROTECTED: %s", dir, sd)
	}
}

func TestOpenPrivateSubdir_RejectsReparseAndIdentityMismatchBeforeDACLChangeOnWindows(t *testing.T) {
	t.Run("direct_junction", func(t *testing.T) {
		parentDir := t.TempDir()
		targetDir := filepath.Join(parentDir, "target")
		if err := os.Mkdir(targetDir, 0o700); err != nil {
			t.Fatal(err)
		}
		setPermissiveUnprotectedDACL(t, targetDir)

		linkPath := filepath.Join(parentDir, "visibility")
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", linkPath, targetDir).CombinedOutput(); err != nil {
			t.Fatalf("mklink /J: %v: %s", err, out)
		}

		parentRoot, err := os.OpenRoot(parentDir)
		if err != nil {
			t.Fatal(err)
		}
		defer parentRoot.Close()

		restrictCalled := false
		origRestrict := restrictDirOnOpen
		restrictDirOnOpen = func(path string, restrict func() error) error {
			restrictCalled = true
			return origRestrict(path, restrict)
		}
		t.Cleanup(func() { restrictDirOnOpen = origRestrict })

		sub, err := OpenPrivateSubdir(parentRoot, linkPath, "visibility")
		if sub != nil {
			_ = sub.Close()
		}
		if !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("OpenPrivateSubdir on junction err = %v, want os.ErrInvalid", err)
		}
		if restrictCalled {
			t.Fatalf("restrictDirOnOpen must not be called for a junction")
		}
		assertPermissiveUnprotectedDACL(t, targetDir)
	})

	t.Run("direct_relative_symlink", func(t *testing.T) {
		parentDir := t.TempDir()
		targetDir := filepath.Join(parentDir, "target")
		if err := os.Mkdir(targetDir, 0o700); err != nil {
			t.Fatal(err)
		}
		setPermissiveUnprotectedDACL(t, targetDir)

		linkPath := filepath.Join(parentDir, "visibility")
		if err := os.Symlink("target", linkPath); err != nil {
			if errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
				t.Skipf("symlink privilege unavailable: %v", err)
			}
			t.Fatalf("os.Symlink: %v", err)
		}

		parentRoot, err := os.OpenRoot(parentDir)
		if err != nil {
			t.Fatal(err)
		}
		defer parentRoot.Close()

		restrictCalled := false
		origRestrict := restrictDirOnOpen
		restrictDirOnOpen = func(path string, restrict func() error) error {
			restrictCalled = true
			return origRestrict(path, restrict)
		}
		t.Cleanup(func() { restrictDirOnOpen = origRestrict })

		sub, err := OpenPrivateSubdir(parentRoot, linkPath, "visibility")
		if sub != nil {
			_ = sub.Close()
		}
		if !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("OpenPrivateSubdir on relative symlink err = %v, want os.ErrInvalid", err)
		}
		if restrictCalled {
			t.Fatalf("restrictDirOnOpen must not be called for a relative symlink")
		}
		assertPermissiveUnprotectedDACL(t, targetDir)
	})

	t.Run("swap_to_other_dir_before_open_root", func(t *testing.T) {
		parentDir := t.TempDir()
		origDir := filepath.Join(parentDir, "visibility")
		targetDir := filepath.Join(parentDir, "target")
		for _, d := range []string{origDir, targetDir} {
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
			setPermissiveUnprotectedDACL(t, d)
		}

		parentRoot, err := os.OpenRoot(parentDir)
		if err != nil {
			t.Fatal(err)
		}
		defer parentRoot.Close()

		restrictCalled := false
		origRestrict := restrictDirOnOpen
		restrictDirOnOpen = func(path string, restrict func() error) error {
			restrictCalled = true
			return origRestrict(path, restrict)
		}
		t.Cleanup(func() { restrictDirOnOpen = origRestrict })

		origHook := beforeOpenSubdirRoot
		t.Cleanup(func() { beforeOpenSubdirRoot = origHook })
		var swapErr error
		beforeOpenSubdirRoot = func() {
			if err := os.Rename(origDir, filepath.Join(parentDir, "visibility.old")); err != nil {
				swapErr = err
				return
			}
			swapErr = os.Rename(targetDir, origDir)
		}

		sub, err := OpenPrivateSubdir(parentRoot, origDir, "visibility")
		if sub != nil {
			_ = sub.Close()
		}
		if swapErr != nil {
			t.Fatalf("swap hook failed: %v", swapErr)
		}
		if !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("OpenPrivateSubdir after directory swap err = %v, want os.ErrInvalid", err)
		}
		if restrictCalled {
			t.Fatalf("restrictDirOnOpen must not be called after FileIndex mismatch")
		}
		// origDir now points to the swapped-in target directory whose wide DACL must remain untouched.
		assertPermissiveUnprotectedDACL(t, origDir)
	})

	t.Run("swap_to_relative_symlink_before_open_root", func(t *testing.T) {
		parentDir := t.TempDir()
		origDir := filepath.Join(parentDir, "visibility")
		targetDir := filepath.Join(parentDir, "target")
		for _, d := range []string{origDir, targetDir} {
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
			setPermissiveUnprotectedDACL(t, d)
		}
		// Probe symlink creation capability before running the hook.
		probe := filepath.Join(parentDir, "probe-link")
		if err := os.Symlink("target", probe); err != nil {
			if errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
				t.Skipf("symlink privilege unavailable: %v", err)
			}
			t.Fatalf("probe os.Symlink: %v", err)
		}
		_ = os.Remove(probe)

		parentRoot, err := os.OpenRoot(parentDir)
		if err != nil {
			t.Fatal(err)
		}
		defer parentRoot.Close()

		restrictCalled := false
		origRestrict := restrictDirOnOpen
		restrictDirOnOpen = func(path string, restrict func() error) error {
			restrictCalled = true
			return origRestrict(path, restrict)
		}
		t.Cleanup(func() { restrictDirOnOpen = origRestrict })

		origHook := beforeOpenSubdirRoot
		t.Cleanup(func() { beforeOpenSubdirRoot = origHook })
		var swapErr error
		beforeOpenSubdirRoot = func() {
			if err := os.Rename(origDir, filepath.Join(parentDir, "visibility.old")); err != nil {
				swapErr = err
				return
			}
			swapErr = os.Symlink("target", origDir)
		}

		sub, err := OpenPrivateSubdir(parentRoot, origDir, "visibility")
		if sub != nil {
			_ = sub.Close()
		}
		if swapErr != nil {
			t.Fatalf("swap hook failed: %v", swapErr)
		}
		if !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("OpenPrivateSubdir after symlink swap err = %v, want os.ErrInvalid", err)
		}
		if restrictCalled {
			t.Fatalf("restrictDirOnOpen must not be called after symlink swap")
		}
		assertPermissiveUnprotectedDACL(t, targetDir)
	})
}

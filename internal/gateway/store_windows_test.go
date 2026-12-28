// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package gateway

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestA03SystemStore(t *testing.T) {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(dir) || !strings.EqualFold(filepath.Base(dir), "System32") {
		t.Fatalf("unexpected system directory %q", dir)
	}
	fake := t.TempDir()
	t.Setenv("SystemRoot", fake)
	t.Setenv("WINDIR", fake)
	t.Setenv("EVO_GATEWAY_TRUST_ROOT", fake)
	t.Setenv("EVO_MODULES", fake)
	args := os.Args
	t.Cleanup(func() { os.Args = args })
	os.Args = []string{"evo", "--trust-root", fake, "--modules-dir", fake}

	want := filepath.Join(dir, "evo-gateway-trust.json")
	if got, err := systemPath(); err != nil || got != want {
		t.Fatalf("systemPath() = %q, %v, want %q", got, err, want)
	}
}

// Keep the handle open across ACL changes, even when the new DACL would
// prevent reopening or deleting the file as the test user.
func aclFile(t *testing.T, dir string) *os.File {
	t.Helper()
	path := filepath.Join(dir, "store")
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.READ_CONTROL|windows.WRITE_DAC|windows.WRITE_OWNER|windows.DELETE,
		0, nil, windows.CREATE_NEW, windows.FILE_FLAG_DELETE_ON_CLOSE, 0)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(h), path)
	t.Cleanup(func() { f.Close() })
	return f
}

func protectedDACL(t *testing.T, aces string) *windows.ACL {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString("D:P" + aces)
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	return acl
}

const (
	protectedACLInfo = windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION
	adminGrants      = "(A;;FA;;;SY)(A;;FA;;;BA)"
)

func setFileACL(t *testing.T, f *os.File, owner *windows.SID, aces string) {
	t.Helper()
	if err := windows.SetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|protectedACLInfo, owner, nil, protectedDACL(t, aces), nil); err != nil {
		t.Fatal(err)
	}
}

func TestTokenFileACL(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	private := "(A;;FA;;;" + user.User.Sid.String() + ")" + adminGrants
	for _, tc := range []struct {
		name, aces string
		want       error
	}{
		{"private", private, nil},
		{"others read", private + "(A;;FR;;;WD)", os.ErrPermission},
		{"others write", private + "(A;;FW;;;BU)", os.ErrPermission},
		{"unsupported deny ACE", "(D;;FW;;;SY)" + private, os.ErrPermission},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := aclFile(t, t.TempDir())
			setFileACL(t, f, user.User.Sid, tc.aces)
			if err := checkTokenFile(f); !errors.Is(err, tc.want) {
				t.Fatalf("checkTokenFile = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestStoreFileOwner(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	f := aclFile(t, t.TempDir())
	// This DACL is valid for both stores. Only the owner differs.
	setFileACL(t, f, user.User.Sid, adminGrants)
	if err := checkTokenFile(f); err != nil {
		t.Fatalf("user-owned token: %v", err)
	}
	if !user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		if err := checkRootFile(f); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("user-owned trust store: %v, want permission denied", err)
		}
	}
	t.Run("foreign token owner", func(t *testing.T) {
		if !windows.GetCurrentProcessToken().IsElevated() {
			t.Skip("assigning a foreign owner requires SeRestorePrivilege")
		}
		setForeignOwner(t, f)
		if err := checkTokenFile(f); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("foreign owner: %v, want permission denied", err)
		}
	})
}

// Assigning a SID outside the caller's token requires SeRestorePrivilege.
// Enable it only on a temporary thread token for this one handle operation.
func setForeignOwner(t *testing.T, f *os.File) {
	t.Helper()
	owner, err := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
	if err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString("SeRestorePrivilege")
	if err != nil {
		t.Fatal(err)
	}
	priv := windows.Tokenprivileges{PrivilegeCount: 1}
	priv.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
	if err := windows.LookupPrivilegeValue(nil, name, &priv.Privileges[0].Luid); err != nil {
		t.Fatal(err)
	}
	runtime.LockOSThread()
	if err := windows.ImpersonateSelf(windows.SecurityImpersonation); err != nil {
		runtime.UnlockOSThread()
		t.Fatal(err)
	}
	defer func() {
		if err := windows.RevertToSelf(); err != nil {
			t.Fatal(err)
		}
		runtime.UnlockOSThread()
	}()
	var token windows.Token
	if err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_ADJUST_PRIVILEGES, true, &token); err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	if err := windows.AdjustTokenPrivileges(token, false, &priv, 0, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := windows.SetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION, owner, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestA03RootFileACL(t *testing.T) {
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	member, err := windows.Token(0).IsMember(admins)
	if err != nil {
		t.Fatal(err)
	}
	if !member {
		t.Skip("Windows cannot assign Administrators as owner with this token")
	}
	dir := t.TempDir()
	// Only the child inherits the Users write grant. Keep control of the
	// directory itself restricted to Administrators and SYSTEM.
	parent := protectedDACL(t, "(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OIIO;FW;;;BU)")
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, protectedACLInfo, nil, nil, parent, nil); err != nil {
		t.Fatal(err)
	}
	f := aclFile(t, dir)
	h := windows.Handle(f.Fd())
	if err := windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, admins, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	requireInheritedWrite(t, h)
	if err := checkRootFile(f); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("inherited write: %v, want permission denied", err)
	}

	// Remove inheritance on the same file. A public read grant is safe,
	// but even a single explicit write grant must be rejected.
	setFileACL(t, f, admins, adminGrants+"(A;;FRFX;;;BU)")
	if err := checkRootFile(f); err != nil {
		t.Fatalf("public read and execute: %v", err)
	}
	setFileACL(t, f, admins, adminGrants+"(A;;FW;;;BU)")
	if err := checkRootFile(f); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("explicit write: %v, want permission denied", err)
	}
}

func requireInheritedWrite(t *testing.T, h windows.Handle) {
	t.Helper()
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	for i := range uint32(acl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil {
			t.Fatal(err)
		}
		if ace.Header.AceFlags&windows.INHERITED_ACE != 0 && ace.Mask == windows.FILE_GENERIC_WRITE {
			return
		}
	}
	t.Fatal("fixture did not inherit the Users write grant")
}

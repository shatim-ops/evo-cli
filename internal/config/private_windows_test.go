// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// checkPrivateDACL проверяет ACL созданного объекта: DACL защищён от
// наследования, и в нём только текущий пользователь, SYSTEM и
// Administrators — ни Everyone, ни Users, ни «Прошедшие проверку».
func checkPrivateDACL(t *testing.T, path string) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo(%s): %v", path, err)
	}
	control, _, err := sd.Control()
	if err != nil {
		t.Fatal(err)
	}
	if control&windows.SE_DACL_PROTECTED == 0 {
		t.Errorf("%s: DACL наследуется (SE_DACL_PROTECTED не выставлен): %s", path, sd)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		t.Fatalf("%s: нет DACL (%v)", path, err)
	}
	user, err := currentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	sawUser := false
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			t.Fatal(err)
		}
		if ace.Header.AceFlags&windows.INHERITED_ACE != 0 {
			t.Errorf("%s: унаследованная запись: %s", path, sd)
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			t.Errorf("%s: неподдерживаемый тип ACE %d: %s", path, ace.Header.AceType, sd)
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		switch {
		case sid.String() == user:
			sawUser = true
		case sid.IsWellKnown(windows.WinLocalSystemSid), sid.IsWellKnown(windows.WinBuiltinAdministratorsSid):
		default:
			// Everyone, Users, Authenticated Users и любые другие.
			t.Errorf("%s: доступ у постороннего %s: %s", path, sid, sd)
		}
	}
	if !sawUser {
		t.Errorf("%s: нет записи текущего пользователя: %s", path, sd)
	}
}

func TestWindowsPrivateFileAndDirHaveOwnDACL(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cfg", "nested")
	path := filepath.Join(dir, "credentials.yaml")
	if err := WriteFilePrivate(path, []byte("secret: x\n")); err != nil {
		t.Fatal(err)
	}
	checkPrivateDACL(t, path)
	checkPrivateDACL(t, dir)
	checkPrivateDACL(t, filepath.Dir(dir))
	if w := PrivateFileWarning(path); w != "" {
		t.Errorf("предупреждение о своём файле: %s", w)
	}
	if w := PrivateDirWarning(dir); w != "" {
		t.Errorf("предупреждение о своём каталоге: %s", w)
	}

	// Перезапись (configure второй раз) оставляет тот же ACL.
	if err := WriteFilePrivate(path, []byte("secret: y\n")); err != nil {
		t.Fatal(err)
	}
	checkPrivateDACL(t, path)
}

// Файл, открытый Everyone (так выглядит старый файл в C:\work), даёт
// предупреждение; RestrictToOwner его закрывает.
func TestWindowsForeignAccessWarnsAndRestrictFixes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(path, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:(A;;FA;;;WD)(A;;FA;;;BU)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	if len(ForeignAccess(path, false)) < 2 {
		t.Errorf("Everyone и Users не найдены: %v", ForeignAccess(path, false))
	}
	if PrivateFileWarning(path) == "" {
		t.Error("нет предупреждения о файле, открытом Everyone")
	}
	if err := RestrictToOwner(path, false); err != nil {
		t.Fatal(err)
	}
	checkPrivateDACL(t, path)
	if w := PrivateFileWarning(path); w != "" {
		t.Errorf("после RestrictToOwner: %s", w)
	}
}

// Каталог, созданный MkdirPrivate, передаёт свои записи новым файлам:
// state.json и замок пишутся обычным os.CreateTemp/OpenFile.
func TestWindowsMkdirPrivateChildrenInherit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".evo")
	if err := MkdirPrivate(dir); err != nil {
		t.Fatal(err)
	}
	if err := MkdirPrivate(dir); err != nil {
		t.Fatalf("повторный вызов: %v", err)
	}
	child := filepath.Join(dir, "state.json")
	if err := os.WriteFile(child, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if who := ForeignAccess(child, false); len(who) > 0 {
		t.Errorf("файл в закрытом каталоге доступен: %v", who)
	}
}

// credentials.yaml старой версии унаследовал ACL каталога, открытого
// «Прошедшим проверку»: команды предупреждают, как на Unix о chmod 644.
func TestWindowsReadCredentialsWarnsOnForeignACL(t *testing.T) {
	isolate(t)
	saveFakeProfile(t, "default", Profile{})
	if w := PrivateFileWarning(CredentialsPath()); w != "" {
		t.Fatalf("свежий файл с предупреждением: %s", w)
	}
	private, err := privateSDDL(false)
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString(private + "(A;;FR;;;AU)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(CredentialsPath(), windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	cfg, err := resolveConfig(Options{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, w := range cfg.Warnings {
		if strings.Contains(w, CredentialsPath()) && strings.Contains(w, "icacls") {
			found = true
		}
	}
	if !found {
		t.Fatalf("нет предупреждения об ACL credentials.yaml: %q", cfg.Warnings)
	}
}

func TestWindowsCreatePrivateFileInRootProtectsDACLInPermissiveDir(t *testing.T) {
	dir := t.TempDir()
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
	if len(ForeignAccess(dir, true)) == 0 {
		t.Fatalf("expected permissive DACL on %s", dir)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	f, err := CreatePrivateFileInRoot(root, "receipt.tmp")
	if err != nil {
		t.Fatalf("CreatePrivateFileInRoot: %v", err)
	}
	if _, err := f.Write([]byte(`{"ok":true}`)); err != nil {
		_ = f.Close()
		t.Fatalf("Write: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	filePath := filepath.Join(dir, "receipt.tmp")
	checkPrivateDACL(t, filePath)
	if who := ForeignAccess(filePath, false); len(who) != 0 {
		t.Errorf("ForeignAccess(%s) = %v, want empty", filePath, who)
	}
	if warn := PrivateFileWarning(filePath); warn != "" {
		t.Errorf("PrivateFileWarning(%s) = %q, want empty", filePath, warn)
	}

	if dup, err := CreatePrivateFileInRoot(root, "receipt.tmp"); !errors.Is(err, os.ErrExist) {
		if dup != nil {
			_ = dup.Close()
		}
		t.Errorf("duplicate CreatePrivateFileInRoot err = %v, want os.ErrExist", err)
	}
	for _, bad := range []string{"", ".", "..", `..\escape`, `sub\file`, "a/b", "file:ads"} {
		if f, err := CreatePrivateFileInRoot(root, bad); !errors.Is(err, os.ErrInvalid) {
			if f != nil {
				_ = f.Close()
			}
			t.Errorf("CreatePrivateFileInRoot(%q) err = %v, want os.ErrInvalid", bad, err)
		}
	}
}

func TestWindowsRestrictDirRootToOwner_TargetsOpenedHandleNotPath(t *testing.T) {
	base := t.TempDir()
	dirA := filepath.Join(base, "dirA")
	dirB := filepath.Join(base, "dirB")
	for _, d := range []string{dirA, dirB} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		sd, err := windows.SecurityDescriptorFromString("D:(A;OICI;FA;;;WD)(A;OICI;FA;;;BU)")
		if err != nil {
			t.Fatal(err)
		}
		dacl, _, err := sd.DACL()
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.SetNamedSecurityInfo(d, windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
			t.Fatal(err)
		}
		if len(ForeignAccess(d, true)) < 2 {
			t.Fatalf("expected permissive DACL on %s before RestrictDirRootToOwner: %v", d, ForeignAccess(d, true))
		}
	}

	if err := RestrictDirRootToOwner(nil, dirB); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("RestrictDirRootToOwner(nil) = %v, want os.ErrInvalid", err)
	}

	rootA, err := os.OpenRoot(dirA)
	if err != nil {
		t.Fatal(err)
	}
	defer rootA.Close()

	// Pass dirB as the diagnostic path while rootA points at dirA: only dirA's
	// handle must receive the protected owner-only DACL, leaving dirB untouched.
	if err := RestrictDirRootToOwner(rootA, dirB); err != nil {
		t.Fatalf("RestrictDirRootToOwner(rootA, dirB): %v", err)
	}

	checkPrivateDACL(t, dirA)
	if who := ForeignAccess(dirA, true); len(who) != 0 {
		t.Errorf("ForeignAccess(dirA) = %v, want empty", who)
	}

	if who := ForeignAccess(dirB, true); len(who) < 2 {
		t.Errorf("dirB DACL was unexpectedly modified: ForeignAccess(dirB) = %v", who)
	}
	sdB, err := windows.GetNamedSecurityInfo(dirB, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo(dirB): %v", err)
	}
	controlB, _, err := sdB.Control()
	if err != nil {
		t.Fatal(err)
	}
	if controlB&windows.SE_DACL_PROTECTED != 0 {
		t.Errorf("dirB unexpectedly gained SE_DACL_PROTECTED: %s", sdB)
	}
}

func TestWindowsMkdirPrivateInRootProtectsDACLInPermissiveDir(t *testing.T) {
	dir := t.TempDir()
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
	if len(ForeignAccess(dir, true)) == 0 {
		t.Fatalf("expected permissive DACL on %s", dir)
	}

	if err := MkdirPrivateInRoot(nil, "sub"); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("MkdirPrivateInRoot(nil) err = %v, want os.ErrInvalid", err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	if err := MkdirPrivateInRoot(root, "intents"); err != nil {
		t.Fatalf("MkdirPrivateInRoot: %v", err)
	}
	subPath := filepath.Join(dir, "intents")
	checkPrivateDACL(t, subPath)
	if who := ForeignAccess(subPath, true); len(who) != 0 {
		t.Errorf("ForeignAccess(%s) = %v, want empty", subPath, who)
	}
	if warn := PrivateDirWarning(subPath); warn != "" {
		t.Errorf("PrivateDirWarning(%s) = %q, want empty", subPath, warn)
	}

	if err := MkdirPrivateInRoot(root, "intents"); !errors.Is(err, os.ErrExist) {
		t.Errorf("duplicate MkdirPrivateInRoot err = %v, want os.ErrExist", err)
	}
	for _, bad := range []string{"", ".", "..", `..\escape`, `sub\dir`, "a/b", "dir:ads"} {
		if err := MkdirPrivateInRoot(root, bad); !errors.Is(err, os.ErrInvalid) {
			t.Errorf("MkdirPrivateInRoot(%q) err = %v, want os.ErrInvalid", bad, err)
		}
	}
}

func TestWindowsRestrictDirRootToOwner_ConcurrentNestedRepair(t *testing.T) {
	const rounds, workers = 8, 6
	for round := range rounds {
		parent := filepath.Join(t.TempDir(), ".evo")
		child := filepath.Join(parent, "intents")
		if err := os.MkdirAll(child, 0o700); err != nil {
			t.Fatal(err)
		}
		sd, err := windows.SecurityDescriptorFromString("D:(A;OICI;FA;;;WD)(A;OICI;FA;;;BU)")
		if err != nil {
			t.Fatal(err)
		}
		dacl, _, err := sd.DACL()
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range []string{parent, child} {
			if err := windows.SetNamedSecurityInfo(d, windows.SE_FILE_OBJECT,
				windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
				t.Fatal(err)
			}
		}

		parentRoot, err := os.OpenRoot(parent)
		if err != nil {
			t.Fatal(err)
		}
		childRoot, err := os.OpenRoot(child)
		if err != nil {
			_ = parentRoot.Close()
			t.Fatal(err)
		}

		start := make(chan struct{})
		errs := make(chan error, workers*2)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				if err := RestrictDirRootToOwner(parentRoot, parent); err != nil {
					errs <- err
				}
			}()
			go func() {
				defer wg.Done()
				<-start
				if err := RestrictDirRootToOwner(childRoot, child); err != nil {
					errs <- err
				}
			}()
		}
		close(start)
		wg.Wait()
		_ = childRoot.Close()
		_ = parentRoot.Close()
		close(errs)
		for err := range errs {
			t.Fatalf("round %d: RestrictDirRootToOwner failed: %v", round, err)
		}
		checkPrivateDACL(t, parent)
		checkPrivateDACL(t, child)
	}
}

func TestWindowsRestrictDirRootToOwner_RejectsUnsupportedACETypeAndRepairs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "callback-ace")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	user, err := currentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	// Protected DACL that keeps canonical entries plus an ACCESS_ALLOWED_CALLBACK_ACE_TYPE
	// (XA) granting full access to Everyone.
	sddl := fmt.Sprintf("D:P(A;OICI;FA;;;%[1]s)(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(XA;OICI;FA;;;WD;(Member_of {SID(WD)}))", user)
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatalf("SecurityDescriptorFromString(%q): %v", sddl, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatalf("SetNamedSecurityInfo(callback ACE): %v", err)
	}

	gotSD, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo: %v", err)
	}
	if err := verifyProtectedDirDACL(gotSD); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("verifyProtectedDirDACL(callback ACE) = %v, want os.ErrPermission", err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// When SetSecurityInfo is ineffective, RestrictDirRootToOwner must fail
	// rather than accepting the callback ACE.
	origSet := setDirProtectedDACL
	t.Cleanup(func() { setDirProtectedDACL = origSet })
	setDirProtectedDACL = func(windows.Handle, *windows.ACL) error { return nil }
	if err := RestrictDirRootToOwner(root, dir); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("RestrictDirRootToOwner with no-op SetSecurityInfo = %v, want os.ErrPermission", err)
	}

	// Real SetSecurityInfo must run (bypassing fast path) and overwrite the DACL
	// with the canonical owner-only protected DACL.
	setCalls := 0
	setDirProtectedDACL = func(h windows.Handle, newDACL *windows.ACL) error {
		setCalls++
		return origSet(h, newDACL)
	}
	if err := RestrictDirRootToOwner(root, dir); err != nil {
		t.Fatalf("RestrictDirRootToOwner(callback ACE repair): %v", err)
	}
	if setCalls == 0 {
		t.Fatalf("expected SetSecurityInfo to be called to strip callback ACE")
	}
	checkPrivateDACL(t, dir)

	// Once repaired, a subsequent call takes the fast path without SetSecurityInfo.
	setCalls = 0
	if err := RestrictDirRootToOwner(root, dir); err != nil {
		t.Fatalf("RestrictDirRootToOwner(repeat after repair): %v", err)
	}
	if setCalls != 0 {
		t.Fatalf("repeat call invoked SetSecurityInfo %d times, want 0", setCalls)
	}
}

func TestWindowsRestrictDirRootToOwner_RejectsUntrustedOwnerBeforeSetSecurityInfo(t *testing.T) {
	base := t.TempDir()
	dirPermissive := filepath.Join(base, "permissive")
	if err := os.MkdirAll(dirPermissive, 0o700); err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:(A;OICI;FA;;;WD)(A;OICI;FA;;;BU)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(dirPermissive, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}

	dirProtected := filepath.Join(base, "protected")
	if err := MkdirPrivate(dirProtected); err != nil {
		t.Fatal(err)
	}

	rootPermissive, err := os.OpenRoot(dirPermissive)
	if err != nil {
		t.Fatal(err)
	}
	defer rootPermissive.Close()
	rootProtected, err := os.OpenRoot(dirProtected)
	if err != nil {
		t.Fatal(err)
	}
	defer rootProtected.Close()

	foreignSID, err := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
	if err != nil {
		t.Fatalf("CreateWellKnownSid: %v", err)
	}

	origOwner := dirSecurityOwner
	origSet := setDirProtectedDACL
	t.Cleanup(func() {
		dirSecurityOwner = origOwner
		setDirProtectedDACL = origSet
	})

	setCalled := false
	setDirProtectedDACL = func(h windows.Handle, newDACL *windows.ACL) error {
		setCalled = true
		return origSet(h, newDACL)
	}

	// Untrusted owner must be rejected before SetSecurityInfo on both a permissive
	// directory and an already-protected directory.
	dirSecurityOwner = func(*windows.SECURITY_DESCRIPTOR) (*windows.SID, error) {
		return foreignSID, nil
	}
	if err := RestrictDirRootToOwner(rootPermissive, dirPermissive); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("untrusted owner (permissive): err = %v, want os.ErrPermission", err)
	}
	if setCalled {
		t.Fatalf("untrusted owner (permissive): SetSecurityInfo must not be called")
	}
	if who := ForeignAccess(dirPermissive, true); len(who) < 2 {
		t.Fatalf("untrusted owner (permissive): DACL unexpectedly changed: %v", who)
	}

	if err := RestrictDirRootToOwner(rootProtected, dirProtected); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("untrusted owner (protected): err = %v, want os.ErrPermission", err)
	}
	if setCalled {
		t.Fatalf("untrusted owner (protected): SetSecurityInfo must not be called")
	}

	// Nil owner SID must also be rejected before SetSecurityInfo.
	dirSecurityOwner = func(*windows.SECURITY_DESCRIPTOR) (*windows.SID, error) {
		return nil, nil
	}
	if err := RestrictDirRootToOwner(rootPermissive, dirPermissive); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("nil owner: err = %v, want os.ErrPermission", err)
	}
	if setCalled {
		t.Fatalf("nil owner: SetSecurityInfo must not be called")
	}
}

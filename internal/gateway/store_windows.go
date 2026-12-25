// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

func systemPath() (string, error) {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "evo-gateway-trust.json"), nil
}

const secureOpenFlags = 0

func checkCatalogFile(f *os.File) error { return checkAccess(f, false, true) }

func checkRootFile(f *os.File) error { return checkACL(f, true) }

func checkTokenFile(f *os.File) error { return checkACL(f, false) }

func admin(sid *windows.SID) bool {
	return sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid)
}

// Windows does not implement mode 0600. Inspect the handle's owner and
// every grant. Only the trust store and catalog may grant others read access.
func checkACL(f *os.File, root bool) error { return checkAccess(f, root, root) }

func checkAccess(f *os.File, root, publicRead bool) error {
	sd, err := windows.GetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return os.ErrPermission
	}
	defer runtime.KeepAlive(sd)
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return os.ErrPermission
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || (!admin(owner) && (root || !owner.Equals(user.User.Sid))) {
		return os.ErrPermission
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		return os.ErrPermission
	}
	for i := range uint32(acl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &ace) != nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return os.ErrPermission
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if admin(sid) || !root && sid.Equals(user.User.Sid) {
			continue
		}
		if !publicRead || ace.Mask&^(windows.FILE_GENERIC_READ|windows.FILE_GENERIC_EXECUTE) != 0 {
			return os.ErrPermission
		}
	}
	return nil
}

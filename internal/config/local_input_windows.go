// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

func checkDiskFile(f *os.File) error {
	kind, err := windows.GetFileType(windows.Handle(f.Fd()))
	if err != nil {
		return err
	}
	if kind != windows.FILE_TYPE_DISK {
		return ErrNotRegular
	}
	return nil
}

// Only a successful volume query can establish that ACLs are unavailable.
// An absent DACL on a volume with persistent ACLs grants full access.
func hasPersistentACLs(flags uint32) bool {
	return flags&windows.FILE_PERSISTENT_ACLS != 0
}

func inputAccess(f *os.File, _ os.FileInfo) (bool, error) {
	h := windows.Handle(f.Fd())
	var fsFlags uint32
	if err := windows.GetVolumeInformationByHandle(h, nil, 0, nil, nil, &fsFlags, nil, 0); err != nil {
		return false, err
	}
	if !hasPersistentACLs(fsFlags) {
		return false, nil
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	defer runtime.KeepAlive(sd)
	if errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) {
		return false, ErrUnsafeWrite
	}
	if err != nil {
		return false, err
	}
	acl, _, err := sd.DACL()
	if errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) {
		return false, ErrUnsafeWrite
	}
	if err != nil {
		return false, err
	}
	return inputACL(acl)
}

func inputACL(acl *windows.ACL) (bool, error) {
	if acl == nil {
		return false, ErrUnsafeWrite
	}
	const write = windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | windows.FILE_WRITE_EA | windows.FILE_WRITE_ATTRIBUTES | windows.WRITE_DAC | windows.WRITE_OWNER | accessDelete
	// Access checks consume rights in ACE order. A denial applies to later
	// grants for that trustee. Everyone denials apply to every trustee.
	denied := map[string]windows.ACCESS_MASK{}
	var all windows.ACCESS_MASK
	user, err := currentUserSID()
	if err != nil {
		return false, err
	}
	readable := false
	for i := range uint32(acl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil {
			return false, err
		}
		if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
			continue
		}
		switch ace.Header.AceType {
		case windows.ACCESS_ALLOWED_ACE_TYPE, windows.ACCESS_DENIED_ACE_TYPE:
		default:
			return false, ErrUnsafeWrite
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		key := sid.String()
		mask := ace.Mask
		if mask&windows.GENERIC_ALL != 0 {
			mask |= write | windows.FILE_READ_DATA
		}
		if mask&windows.GENERIC_READ != 0 {
			mask |= windows.FILE_READ_DATA
		}
		if mask&windows.GENERIC_WRITE != 0 {
			mask |= windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | windows.FILE_WRITE_EA | windows.FILE_WRITE_ATTRIBUTES
		}
		everyone := sid.IsWellKnown(windows.WinWorldSid)
		if ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			denied[key] |= mask
			if everyone {
				all |= mask
			}
			continue
		}
		mask &^= denied[key] | all
		if mask&write != 0 && (everyone ||
			sid.IsWellKnown(windows.WinAuthenticatedUserSid) ||
			sid.IsWellKnown(windows.WinBuiltinUsersSid) ||
			sid.IsWellKnown(windows.WinAnonymousSid) ||
			sid.IsWellKnown(windows.WinInteractiveSid) ||
			sid.IsWellKnown(windows.WinNetworkSid) ||
			sid.IsWellKnown(windows.WinBuiltinGuestsSid)) {
			return false, ErrUnsafeWrite
		}
		if mask&windows.FILE_READ_DATA != 0 && key != user && !sid.IsWellKnown(windows.WinLocalSystemSid) && !sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
			readable = true
		}
	}
	return readable, nil
}

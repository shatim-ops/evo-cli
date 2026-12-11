// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

//go:cgo_import_dynamic libc_fgetattrlist fgetattrlist "/usr/lib/libSystem.B.dylib"

var libcFgetattrlistAddr uintptr

// Use the runtime's Darwin libc bridge so standalone builds also read ACLs.
//
//go:linkname vmAccessLibcCall6 syscall.syscall6
//go:uintptrescapes
func vmAccessLibcCall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)

// CheckExtendedACL reports an error when the opened file or directory carries
// any Darwin extended ACL entry that could grant access outside POSIX mode bits,
// or when the extended security attribute cannot be verified (fail closed).
func CheckExtendedACL(fd int) error {
	return checkVMAccessACL(fd)
}

// Darwin extended ACLs can grant rights outside the POSIX mode. Query the
// opened object with fgetattrlist, including every ancestor used by openat.
// Deny entries are common (e.g. everyone deny delete on a user's home).
func checkVMAccessACL(fd int) error {
	attrs := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_EXTENDED_SECURITY}
	// The single variable-length attribute is an attrreference_t followed
	// by a kauth_filesec (sys/attr.h, sys/kauth.h). Darwin caps ACLs at 128
	// entries. FSOPT_REPORT_FULLSIZE lets a truncated result fail closed.
	var reply struct {
		length, offset, size uint32
		magic                uint32
		owner, group         [16]byte
		count, flags         uint32
		entries              [128]struct {
			principal     [16]byte
			flags, rights uint32
		}
	}
	_, _, errno := vmAccessLibcCall6(libcFgetattrlistAddr, uintptr(fd), uintptr(unsafe.Pointer(&attrs)),
		uintptr(unsafe.Pointer(&reply)), unsafe.Sizeof(reply), unix.FSOPT_REPORT_FULLSIZE, 0)
	if errno != 0 {
		return errno
	}
	const header = uint32(unsafe.Offsetof(reply.magic))
	if reply.offset != header-4 || reply.length < header || reply.size != reply.length-header {
		return os.ErrPermission
	}
	if reply.size == 0 { // The filesystem reports no ACL.
		return nil
	}
	const entries = uint32(unsafe.Offsetof(reply.entries))
	const fileSecurityMagic = 0x012cc16d
	if reply.magic != fileSecurityMagic || reply.length < entries {
		return os.ErrPermission
	}
	if reply.count == ^uint32(0) && reply.length == entries { // KAUTH_FILESEC_NOACL
		return nil
	}
	if reply.count > uint32(len(reply.entries)) || reply.length != entries+reply.count*uint32(unsafe.Sizeof(reply.entries[0])) {
		return os.ErrPermission
	}
	for _, ace := range reply.entries[:reply.count] {
		const kindMask, deny = 0xf, 2
		if ace.flags&kindMask != deny {
			return os.ErrPermission
		}
	}
	return nil
}

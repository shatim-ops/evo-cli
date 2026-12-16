// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package intent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// beforeOpenSubdirRoot is an optional test hook called after the direct child
// directory handle is opened without following reparse points and validated,
// right before parent.OpenRoot(name).
var beforeOpenSubdirRoot func()

func openChildDirNoFollow(parentDir *os.File, fullPath, name string) (windows.Handle, windows.ByHandleFileInformation, error) {
	ntName, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return windows.InvalidHandle, windows.ByHandleFileInformation{}, &os.PathError{Op: "open", Path: fullPath, Err: err}
	}
	raw, err := parentDir.SyscallConn()
	if err != nil {
		return windows.InvalidHandle, windows.ByHandleFileInformation{}, err
	}
	handle := windows.InvalidHandle
	var openErr error
	if err := raw.Control(func(fd uintptr) {
		attrs := windows.OBJECT_ATTRIBUTES{
			RootDirectory: windows.Handle(fd),
			ObjectName:    ntName,
			Attributes:    windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
		}
		attrs.Length = uint32(unsafe.Sizeof(attrs))
		openErr = windows.NtCreateFile(
			&handle,
			windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
			&attrs,
			&windows.IO_STATUS_BLOCK{},
			nil,
			0,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			windows.FILE_OPEN,
			windows.FILE_DIRECTORY_FILE|windows.FILE_OPEN_FOR_BACKUP_INTENT|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT,
			0,
			0,
		)
		runtime.KeepAlive(ntName)
	}); err != nil {
		if openErr == nil && handle != 0 && handle != windows.InvalidHandle {
			_ = windows.CloseHandle(handle)
		}
		return windows.InvalidHandle, windows.ByHandleFileInformation{}, err
	}
	if openErr != nil {
		if status, ok := openErr.(windows.NTStatus); ok {
			if status == windows.STATUS_REPARSE_POINT_ENCOUNTERED || status == windows.STATUS_STOPPED_ON_SYMLINK {
				return windows.InvalidHandle, windows.ByHandleFileInformation{}, &os.PathError{Op: "open", Path: fullPath, Err: os.ErrInvalid}
			}
			openErr = status.Errno()
		}
		return windows.InvalidHandle, windows.ByHandleFileInformation{}, &os.PathError{Op: "open", Path: fullPath, Err: openErr}
	}
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &fi); err != nil {
		_ = windows.CloseHandle(handle)
		return windows.InvalidHandle, windows.ByHandleFileInformation{}, &os.PathError{Op: "open", Path: fullPath, Err: err}
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		_ = windows.CloseHandle(handle)
		return windows.InvalidHandle, windows.ByHandleFileInformation{}, &os.PathError{Op: "open", Path: fullPath, Err: syscall.ENOTDIR}
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		_ = windows.CloseHandle(handle)
		return windows.InvalidHandle, windows.ByHandleFileInformation{}, &os.PathError{Op: "open", Path: fullPath, Err: os.ErrInvalid}
	}
	return handle, fi, nil
}

func dirRootFileInfo(root *os.Root, fullPath string) (windows.ByHandleFileInformation, error) {
	dirFile, err := root.Open(".")
	if err != nil {
		return windows.ByHandleFileInformation{}, err
	}
	defer dirFile.Close()
	raw, err := dirFile.SyscallConn()
	if err != nil {
		return windows.ByHandleFileInformation{}, err
	}
	var (
		fi      windows.ByHandleFileInformation
		infoErr error
	)
	if err := raw.Control(func(fd uintptr) {
		infoErr = windows.GetFileInformationByHandle(windows.Handle(fd), &fi)
	}); err != nil {
		return windows.ByHandleFileInformation{}, err
	}
	if infoErr != nil {
		return windows.ByHandleFileInformation{}, &os.PathError{Op: "open", Path: fullPath, Err: infoErr}
	}
	return fi, nil
}

func sameFileInformation(a, b windows.ByHandleFileInformation) bool {
	return a.VolumeSerialNumber == b.VolumeSerialNumber &&
		a.FileIndexHigh == b.FileIndexHigh &&
		a.FileIndexLow == b.FileIndexLow
}

func openPrivateSubdir(parent *os.Root, fullPath, name string) (*os.Root, error) {
	if parent == nil || name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\:?`) || !filepath.IsLocal(name) {
		return nil, &os.PathError{Op: "open", Path: fullPath, Err: os.ErrInvalid}
	}
	parentDir, err := parent.Open(".")
	if err != nil {
		return nil, err
	}
	defer parentDir.Close()

	childHandle, childInfo, err := openChildDirNoFollow(parentDir, fullPath, name)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := config.MkdirPrivateInRoot(parent, name); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return nil, mkErr
		}
		childHandle, childInfo, err = openChildDirNoFollow(parentDir, fullPath, name)
	}
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(childHandle)

	if beforeOpenSubdirRoot != nil {
		beforeOpenSubdirRoot()
	}

	sub, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	subInfo, err := dirRootFileInfo(sub, fullPath)
	if err != nil {
		_ = sub.Close()
		return nil, err
	}
	if subInfo.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 ||
		subInfo.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		!sameFileInformation(childInfo, subInfo) {
		_ = sub.Close()
		return nil, &os.PathError{Op: "open", Path: fullPath, Err: fmt.Errorf(
			i18n.T("directory changed during open (file identity mismatch): %w", "каталог изменился при открытии (несовпадение идентификатора файла): %w"),
			os.ErrInvalid,
		)}
	}
	if err := restrictDirOnOpen(fullPath, func() error {
		return config.RestrictDirRootToOwner(sub, fullPath)
	}); err != nil {
		_ = sub.Close()
		return nil, err
	}
	return sub, nil
}

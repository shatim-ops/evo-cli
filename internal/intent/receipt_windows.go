// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent

import (
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"github.com/shatim-ops/evo-cli/internal/config"
	"golang.org/x/sys/windows"
)

// Use one handle to inspect and read the file. A second open by name can
// race with deletion. The native status distinguishes a pending deletion
// from an access denial, which must still be reported.
func openReceiptAt(dirHandle windows.Handle, baseName, fullPath string) (*os.File, error) {
	if baseName == "" || baseName == "." || baseName == ".." || strings.ContainsAny(baseName, `/\`) {
		return nil, &os.PathError{Op: "open", Path: fullPath, Err: os.ErrInvalid}
	}
	name, err := windows.NewNTUnicodeString(baseName)
	if err != nil {
		return nil, err
	}
	attrs := windows.OBJECT_ATTRIBUTES{RootDirectory: dirHandle, ObjectName: name, Attributes: windows.OBJ_CASE_INSENSITIVE}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var handle windows.Handle
	err = config.YieldingToReaders(func() error {
		err := windows.NtCreateFile(&handle, windows.FILE_GENERIC_READ, &attrs, &windows.IO_STATUS_BLOCK{}, nil, 0,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
			windows.FILE_OPEN_REPARSE_POINT|windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
		switch err {
		case windows.STATUS_DELETE_PENDING, windows.STATUS_FILE_DELETED:
			return os.ErrNotExist
		case windows.STATUS_SHARING_VIOLATION:
			return windows.ERROR_SHARING_VIOLATION
		}
		return err
	})
	if err != nil {
		if status, ok := err.(windows.NTStatus); ok {
			err = status.Errno()
		}
		return nil, &os.PathError{Op: "open", Path: fullPath, Err: err}
	}
	f := os.NewFile(uintptr(handle), fullPath)
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, &os.PathError{Op: "open", Path: fullPath, Err: os.ErrInvalid}
	}
	return f, nil
}

func openReceiptFile(path string) (*os.File, error) {
	dirPath, err := windows.UTF16PtrFromString(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	dirHandle, err := windows.CreateFile(dirPath, windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: filepath.Dir(path), Err: err}
	}
	defer windows.CloseHandle(dirHandle)
	return openReceiptAt(dirHandle, filepath.Base(path), path)
}

func openReceiptInRoot(root *os.Root, dir, name string) (*os.File, error) {
	fullPath := filepath.Join(dir, name)
	if root == nil {
		return nil, &os.PathError{Op: "open", Path: fullPath, Err: os.ErrInvalid}
	}
	dirFile, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dirFile.Close()
	raw, err := dirFile.SyscallConn()
	if err != nil {
		return nil, err
	}
	var (
		f       *os.File
		openErr error
	)
	if err := raw.Control(func(fd uintptr) {
		f, openErr = openReceiptAt(windows.Handle(fd), name, fullPath)
	}); err != nil {
		return nil, err
	}
	return f, openErr
}

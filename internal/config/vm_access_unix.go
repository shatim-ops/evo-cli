// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package config

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

func openAccessDirAt(parent int, component string) (int, error) {
	return unix.Openat(parent, component, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
}

// openAccessDir walks from the filesystem root without following a link.
// Root-owned sticky directories can hold private temporary homes. A shared
// writable ancestor without the sticky bit could replace any child by rename.
func openAccessDir(root string, create bool) (int, error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
		return -1, os.ErrInvalid
	}
	if runtime.GOOS == "darwin" {
		// These two aliases live directly in the sealed system volume.
		for _, alias := range []string{"var", "tmp"} {
			if strings.HasPrefix(root, "/"+alias+"/") {
				if dst, err := os.Readlink("/" + alias); err == nil && dst == "private/"+alias {
					root = "/private" + root
				}
			}
		}
	}
	parts := strings.Split(strings.TrimPrefix(root, "/"), "/")
	parts = append(parts, "vm-access")
	fd, err := openAccessDirAt(unix.AT_FDCWD, "/")
	if err != nil {
		return -1, err
	}
	for i, part := range parts {
		next, err := openAccessDirAt(fd, part)
		if err == unix.ENOENT && create {
			if err = unix.Mkdirat(fd, part, 0700); err == nil || err == unix.EEXIST {
				if err = unix.Fsync(fd); err == nil {
					next, err = openAccessDirAt(fd, part)
				}
			}
		}
		if err == unix.ENOENT && !create {
			// A fresh configuration home can be made after consent.
			err = unix.Faccessat(fd, ".", unix.W_OK|unix.X_OK, 0)
			unix.Close(fd)
			return -1, err
		}
		unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			unix.Close(fd)
			return -1, err
		}
		if err := checkVMAccessACL(fd); err != nil {
			unix.Close(fd)
			return -1, err
		}
		ours := st.Uid == uint32(os.Geteuid())
		if i >= len(parts)-2 {
			if !ours || st.Mode&07777 != 0700 {
				unix.Close(fd)
				return -1, os.ErrPermission
			}
		} else if (!ours && st.Uid != 0) || (st.Mode&0022 != 0 && !(st.Uid == 0 && st.Mode&unix.S_ISVTX != 0)) {
			unix.Close(fd)
			return -1, os.ErrPermission
		}
	}
	return fd, nil
}

func vmAccessSupported() bool { return true }

func checkVMAccess(root string) error {
	dir, err := openAccessDir(root, false)
	if err == nil && dir >= 0 {
		defer unix.Close(dir)
		return unix.Faccessat(dir, ".", unix.W_OK|unix.X_OK, 0)
	}
	return err
}

func createVMAccess(root, id, password string) (*VMAccess, error) {
	if VMAccessPath(id) == "" || password == "" {
		return nil, os.ErrInvalid
	}
	dir, err := openAccessDir(root, true)
	if err != nil {
		return nil, err
	}
	name := id + ".txt"
	fd, err := unix.Openat(dir, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		unix.Close(dir)
		return nil, err
	}
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err == nil && (st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Uid != uint32(os.Geteuid()) || st.Mode&07777&^0600 != 0) {
		err = os.ErrPermission
	}
	if err == nil && st.Mode&07777 != 0600 {
		if err = unix.Fchmod(fd, 0600); err == nil {
			err = unix.Fstat(fd, &st)
		}
		if err == nil && st.Mode&07777 != 0600 {
			err = os.ErrPermission
		}
	}
	if err == nil {
		err = checkVMAccessACL(fd)
	}
	if err != nil {
		unix.Close(fd)
	} else {
		err = writeAccessContents(os.NewFile(uintptr(fd), name), password, func() error { return unix.Fsync(dir) })
	}
	finish := func(remove bool) error {
		defer unix.Close(dir)
		if remove {
			return removeVMAccess(dir, name, &st)
		}
		return nil
	}
	if err != nil {
		_ = finish(true)
		return nil, err
	}
	return &VMAccess{ID: id, finish: finish}, nil
}

type accessWriter interface {
	io.StringWriter
	Sync() error
	Close() error
}

// Complete both syncs before a receipt is allowed to reach a cloud request.
func writeAccessContents(f accessWriter, password string, syncDir func() error) error {
	n, err := f.WriteString(password)
	if err == nil && n != len(password) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return syncDir()
}

// removeVMAccess removes only the directory entry created by this invocation.
func removeVMAccess(dir int, name string, created *unix.Stat_t) error {
	var st unix.Stat_t
	if err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if st.Dev != created.Dev || st.Ino != created.Ino {
		return os.ErrPermission
	}
	if err := unix.Unlinkat(dir, name, 0); err != nil {
		return err
	}
	return unix.Fsync(dir)
}

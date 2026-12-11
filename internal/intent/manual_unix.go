// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package intent

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/shatim-ops/evo-cli/internal/config"
	"golang.org/x/sys/unix"
)

// ManualCloseSupported reports whether local manual receipt closure is
// supported on the current operating system.
func ManualCloseSupported() error { return nil }

func manualSafeOwnership(st os.FileInfo) bool {
	s, ok := st.Sys().(*syscall.Stat_t)
	return ok && s.Uid == uint32(os.Geteuid())
}

func manualCheckDir(path string, private bool) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if err == unix.ENOENT {
			return &os.PathError{Op: "open", Path: path, Err: err}
		}
		if err == unix.ENOTDIR || err == unix.ELOOP {
			return manualError("Unsafe directory for manual decisions.", "Небезопасный каталог для ручных решений.")
		}
		return err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Uid != uint32(os.Geteuid()) || st.Mode&0o022 != 0 {
		return manualError("Unsafe directory for manual decisions.", "Небезопасный каталог для ручных решений.")
	}
	if private && st.Mode&0o077 != 0 {
		return manualError("Unsafe directory for manual decisions.", "Небезопасный каталог для ручных решений.")
	}
	if err := config.CheckExtendedACL(fd); err != nil {
		return manualError("Unsafe directory for manual decisions.", "Небезопасный каталог для ручных решений.")
	}
	return nil
}

func manualOwnerBusy(dir, id string) bool {
	if dir == "" || !validID(id) {
		return false
	}
	f, err := config.OpenNoFollow(filepath.Join(dir, id+".lock"), os.O_RDONLY, 0)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	defer f.Close()
	return config.LockFileShared(f) != nil
}

func openManualReceipt(path string) (*os.File, error) {
	f, err := config.OpenNoFollow(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0o022 != 0 || !manualSafeOwnership(st) || config.CheckExtendedACL(int(f.Fd())) != nil {
		f.Close()
		return nil, manualError("Unsafe receipt permissions for manual decisions.", "Небезопасные права файла квитанции для ручных решений.")
	}
	return f, nil
}

func publishManualDirectory(stage, final string) error { return os.Rename(stage, final) }

func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

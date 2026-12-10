// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package config

import (
	"errors"
	"os"
	"syscall"
)

// SyncDir flushes directory metadata for dir to durable storage so a file
// creation, rename or removal in dir survives an OS crash.
//
// Unexpected errors (including EIO, ENOSPC, EROFS, EINVAL, EBADF, or a
// non-directory path) are always returned to the caller. Only ENOTSUP /
// EOPNOTSUPP on a verified directory descriptor is treated as an explicit
// unsupported-filesystem barrier.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	info, stErr := d.Stat()
	if stErr != nil {
		_ = d.Close()
		return stErr
	}
	if !info.IsDir() {
		_ = d.Close()
		return &os.PathError{Op: "syncdir", Path: dir, Err: syscall.ENOTDIR}
	}
	serr := d.Sync()
	cerr := d.Close()
	if serr != nil {
		if errors.Is(serr, syscall.ENOTSUP) || errors.Is(serr, syscall.EOPNOTSUPP) {
			return cerr
		}
		return serr
	}
	return cerr
}

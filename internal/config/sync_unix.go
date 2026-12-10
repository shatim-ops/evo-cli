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
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	serr := d.Sync()
	cerr := d.Close()
	if serr != nil {
		// Virtual filesystems that do not implement fsync on directories report
		// EINVAL or ENOTSUP; real I/O errors are returned to the caller.
		if errors.Is(serr, syscall.EINVAL) || errors.Is(serr, syscall.ENOTSUP) {
			return cerr
		}
		return serr
	}
	return cerr
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package config

import "os"

func inputAccess(_ *os.File, info os.FileInfo) (bool, error) {
	mode := info.Mode().Perm()
	if mode&0o002 != 0 {
		return false, ErrUnsafeWrite
	}
	return mode&0o044 != 0, nil
}

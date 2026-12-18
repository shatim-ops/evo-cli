// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !unix && !windows

package config

import "os"

// RestrictDirRootToOwner validates root on non-Unix, non-Windows platforms.
func RestrictDirRootToOwner(root *os.Root, fullPath string) error {
	if root == nil {
		return &os.PathError{Op: "chmod", Path: fullPath, Err: os.ErrInvalid}
	}
	return nil
}

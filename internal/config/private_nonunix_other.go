// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !unix && !windows

package config

import (
	"os"
	"path/filepath"
	"strings"
)

// MkdirPrivateInRoot creates child directory name directly inside root on
// non-Unix, non-Windows platforms.
func MkdirPrivateInRoot(root *os.Root, name string) error {
	if root == nil || name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) || !filepath.IsLocal(name) {
		return &os.PathError{Op: "mkdir", Path: name, Err: os.ErrInvalid}
	}
	return root.Mkdir(name, 0o700)
}

// RestrictDirRootToOwner validates root on non-Unix, non-Windows platforms.
func RestrictDirRootToOwner(root *os.Root, fullPath string) error {
	if root == nil {
		return &os.PathError{Op: "chmod", Path: fullPath, Err: os.ErrInvalid}
	}
	return nil
}

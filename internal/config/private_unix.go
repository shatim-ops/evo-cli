// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package config

import (
	"fmt"
	"os"
	"syscall"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

var (
	currentEUID    = os.Geteuid
	chmodOpenDirFD = func(f *os.File, mode os.FileMode) error { return f.Chmod(mode) }
)

// RestrictDirFileToOwner verifies through the already-open directory descriptor
// dirFile (avoiding path TOCTOU) that it refers to a directory owned by the
// current effective user and has no group/other permission bits, narrowing
// wider permissions to 0700 via fchmod. Returns a diagnostic error if the owner
// differs or if permissions cannot be narrowed.
func RestrictDirFileToOwner(dirFile *os.File, fullPath string) error {
	if dirFile == nil {
		return &os.PathError{Op: "chmod", Path: fullPath, Err: os.ErrInvalid}
	}
	info, err := dirFile.Stat()
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return &os.PathError{Op: "chmod", Path: fullPath, Err: syscall.ENOTDIR}
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return &os.PathError{Op: "chmod", Path: fullPath, Err: fmt.Errorf(
			i18n.T("cannot verify directory owner: %w", "не удалось проверить владельца каталога: %w"),
			os.ErrPermission,
		)}
	}
	euid := currentEUID()
	if euid < 0 || st.Uid != uint32(euid) {
		return &os.PathError{Op: "chmod", Path: fullPath, Err: fmt.Errorf(
			i18n.T("directory owned by uid %d, expected uid %d: %w", "каталог принадлежит uid %d, ожидался uid %d: %w"),
			st.Uid, euid, os.ErrPermission,
		)}
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		if err := chmodOpenDirFD(dirFile, 0o700); err != nil {
			return &os.PathError{Op: "chmod", Path: fullPath, Err: err}
		}
		after, err := dirFile.Stat()
		if err != nil {
			return err
		}
		if afterPerm := after.Mode().Perm(); afterPerm&0o077 != 0 {
			return &os.PathError{Op: "chmod", Path: fullPath, Err: fmt.Errorf(
				i18n.T("directory permissions remain %04o after chmod 0700: %w", "права каталога остались %04o после chmod 0700: %w"),
				afterPerm, os.ErrPermission,
			)}
		}
	}
	return nil
}

// RestrictDirRootToOwner verifies through the open directory descriptor of root
// (avoiding path TOCTOU) that the directory is owned by the current effective
// user and has no group/other permission bits, narrowing wider permissions to
// 0700 via fchmod. Returns a diagnostic error if the owner differs or if
// permissions cannot be narrowed.
func RestrictDirRootToOwner(root *os.Root, fullPath string) error {
	if root == nil {
		return &os.PathError{Op: "chmod", Path: fullPath, Err: os.ErrInvalid}
	}
	dirFile, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dirFile.Close()
	return RestrictDirFileToOwner(dirFile, fullPath)
}

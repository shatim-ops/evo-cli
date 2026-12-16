// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package intent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// beforeOpenSubdirRoot is an optional test hook called after the O_NOFOLLOW
// descriptor is validated and restricted, right before parent.OpenRoot(name).
var beforeOpenSubdirRoot func()

func openChildDirNoFollow(parentDir *os.File, fullPath, name string) (*os.File, error) {
	raw, err := parentDir.SyscallConn()
	if err != nil {
		return nil, err
	}
	childFD := -1
	var openErr error
	if err := raw.Control(func(fd uintptr) {
		for {
			childFD, openErr = unix.Openat(
				int(fd),
				name,
				unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC,
				0,
			)
			if openErr != unix.EINTR {
				break
			}
		}
	}); err != nil {
		if openErr == nil && childFD >= 0 {
			_ = unix.Close(childFD)
		}
		return nil, err
	}
	if openErr != nil {
		return nil, &os.PathError{Op: "open", Path: fullPath, Err: openErr}
	}
	return os.NewFile(uintptr(childFD), fullPath), nil
}

func openPrivateSubdir(parent *os.Root, fullPath, name string) (*os.Root, error) {
	if parent == nil || name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) || !filepath.IsLocal(name) {
		return nil, &os.PathError{Op: "open", Path: fullPath, Err: os.ErrInvalid}
	}
	parentDir, err := parent.Open(".")
	if err != nil {
		return nil, err
	}
	defer parentDir.Close()

	childFile, err := openChildDirNoFollow(parentDir, fullPath, name)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := parent.Mkdir(name, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return nil, mkErr
		}
		childFile, err = openChildDirNoFollow(parentDir, fullPath, name)
	}
	if err != nil {
		return nil, err
	}
	defer childFile.Close()

	if err := restrictDirOnOpen(fullPath, func() error {
		return config.RestrictDirFileToOwner(childFile, fullPath)
	}); err != nil {
		return nil, err
	}

	childInfo, err := childFile.Stat()
	if err != nil {
		return nil, err
	}
	childStat, ok := childInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, &os.PathError{Op: "open", Path: fullPath, Err: os.ErrInvalid}
	}

	if beforeOpenSubdirRoot != nil {
		beforeOpenSubdirRoot()
	}

	sub, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	subFile, err := sub.Open(".")
	if err != nil {
		_ = sub.Close()
		return nil, err
	}
	subInfo, statErr := subFile.Stat()
	_ = subFile.Close()
	if statErr != nil {
		_ = sub.Close()
		return nil, statErr
	}
	subStat, ok := subInfo.Sys().(*syscall.Stat_t)
	if !ok || subStat.Dev != childStat.Dev || subStat.Ino != childStat.Ino {
		_ = sub.Close()
		return nil, &os.PathError{Op: "open", Path: fullPath, Err: fmt.Errorf(
			i18n.T("directory changed during open (dev/ino mismatch): %w", "каталог изменился при открытии (несовпадение dev/ino): %w"),
			os.ErrInvalid,
		)}
	}
	return sub, nil
}

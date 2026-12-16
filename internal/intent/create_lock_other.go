// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !unix && !windows

package intent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/config"
)

func openPrivateSubdir(parent *os.Root, fullPath, name string) (*os.Root, error) {
	if parent == nil || name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) || !filepath.IsLocal(name) {
		return nil, &os.PathError{Op: "open", Path: fullPath, Err: os.ErrInvalid}
	}
	info, err := parent.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := config.MkdirPrivateInRoot(parent, name); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return nil, mkErr
		}
		info, err = parent.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if info.Mode().Type() != fs.ModeDir {
		return nil, &os.PathError{Op: "open", Path: fullPath, Err: os.ErrInvalid}
	}
	sub, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if err := restrictDirOnOpen(fullPath, func() error {
		return config.RestrictDirRootToOwner(sub, fullPath)
	}); err != nil {
		_ = sub.Close()
		return nil, err
	}
	return sub, nil
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package intent

import (
	"os"
	"path/filepath"

	"github.com/shatim-ops/evo-cli/internal/config"
)

func openReceiptFile(path string) (*os.File, error) {
	return config.OpenNoFollow(path, os.O_RDONLY, 0)
}

func openReceiptInRoot(root *os.Root, dir, name string) (*os.File, error) {
	path := filepath.Join(dir, name)
	f, err := openReceiptFile(path)
	if err != nil {
		return nil, err
	}
	openedInfo, statErr := f.Stat()
	rootInfo, lstatErr := root.Lstat(name)
	if statErr != nil || lstatErr != nil || !rootInfo.Mode().IsRegular() || !os.SameFile(openedInfo, rootInfo) {
		f.Close()
		if lstatErr != nil {
			return nil, lstatErr
		}
		if statErr != nil {
			return nil, statErr
		}
		return nil, &config.FileReplacedError{Path: path}
	}
	return f, nil
}

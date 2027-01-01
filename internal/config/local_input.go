// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"io"
	"math"
	"os"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// LocalInput reads either a user-supplied path (including a literal "-")
// or an already open stream. The caller owns and validates the stream.
// Paths always go through the input permission check, even with NoFollow.
type LocalInput struct {
	Path     string
	Stream   io.Reader
	NoFollow bool
}

var (
	ErrUnsafeWrite   = i18n.Err("unsafe file write permissions", "небезопасные права записи на файл")
	errReadLimit     = i18n.Err("read limit out of range", "недопустимый предел чтения")
	errMissingStream = i18n.Err("input stream is missing", "не задан входной поток")
)

// Read limits the actual stream, even for growing files or a misleading
// stat size. The second result means a secret needs a read-access warning.
func (src LocalInput) Read(maxBytes int64) ([]byte, bool, error) {
	if maxBytes <= 0 || maxBytes == math.MaxInt64 {
		return nil, false, errReadLimit
	}
	r := src.Stream
	var readable bool
	if src.Path != "" {
		var f *os.File
		var err error
		if src.NoFollow {
			f, err = OpenNoFollow(src.Path, os.O_RDONLY, 0)
		} else {
			f, err = os.OpenFile(src.Path, os.O_RDONLY|inputOpenFlags, 0)
		}
		if err != nil {
			return nil, false, err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return nil, false, err
		}
		if !info.Mode().IsRegular() {
			return nil, false, ErrNotRegular
		}
		if err := checkDiskFile(f); err != nil {
			return nil, false, err
		}
		readable, err = inputAccess(f, info)
		if err != nil {
			return nil, false, err
		}
		r = f
	}
	if r == nil {
		return nil, false, errMissingStream
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > maxBytes {
		return nil, false, &FileTooLargeError{MaxBytes: maxBytes}
	}
	return data, readable, nil
}

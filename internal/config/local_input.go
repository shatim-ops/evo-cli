// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"io"
	"math"
	"os"
)

// LocalInput describes one argument source. Only an explicit stdin spelling
// sets Stdin. A path of "-" alone (as in key=@-) is an ordinary file name.
type LocalInput struct {
	Path     string
	Stdin    io.Reader
	NoFollow bool
}

var ErrUnsafeWrite = errors.New("unsafe file write permissions")

// Read limits the actual stream, even for growing files or a misleading
// stat size. The second result means a secret needs a read-access warning.
func (src LocalInput) Read(maxBytes int64) ([]byte, bool, error) {
	if maxBytes <= 0 || maxBytes == math.MaxInt64 {
		return nil, false, os.ErrInvalid
	}
	r := src.Stdin
	var readable bool
	if src.Path != "" {
		var f *os.File
		var err error
		if src.NoFollow {
			f, readable, err = openNoFollow(src.Path, os.O_RDONLY, 0)
		} else {
			f, err = os.OpenFile(src.Path, os.O_RDONLY|inputOpenFlags, 0)
		}
		if err != nil {
			return nil, false, err
		}
		defer f.Close()
		if !src.NoFollow {
			info, err := f.Stat()
			if err != nil {
				return nil, false, err
			}
			if !info.Mode().IsRegular() {
				return nil, false, ErrNotRegular
			}
			readable, err = inputAccess(f, info)
			if err != nil {
				return nil, false, err
			}
		}
		r = f
	}
	if r == nil {
		return nil, false, os.ErrInvalid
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

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"io"
	"os"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// FileTooLargeError reports a local state or receipt file exceeding the caller's byte limit.
type FileTooLargeError struct {
	Path     string
	MaxBytes int64
}

func (e *FileTooLargeError) Error() string {
	if e.Path == "" {
		return i18n.Tf("Input exceeds the limit of %d bytes", "Размер ввода превышает %d байт", e.MaxBytes)
	}
	return i18n.Tf("%s exceeds maximum allowed size (%d bytes)", "Файл %s превышает допустимый размер (%d байт)", e.Path, e.MaxBytes)
}

func (e *FileTooLargeError) Is(target error) bool {
	_, ok := target.(*FileTooLargeError)
	return ok
}

// ErrFileTooLarge matches any *FileTooLargeError with errors.Is.
var ErrFileTooLarge error = &FileTooLargeError{}

// FileReplacedError reports two distinct regular files seen during one open.
type FileReplacedError struct{ Path string }

func (e *FileReplacedError) Error() string {
	return i18n.Tf("%s was replaced while being opened", "Файл %s заменён во время открытия", e.Path)
}

var lstatBeforeOpen = os.Lstat

// OpenNoFollow opens a file evo keeps in its configuration directory or a
// project's .evo/ only as itself: a symlink or another non-regular file put
// in its place — committed to a repository, it comes with git clone — is
// an error, not a way to write, create or read the file it points to
// (findings ledger 1.8, № 29; R-67, «Риск», conclusion 61). O_NOFOLLOW
// refuses a link at the open where there is one; the file opened is then
// checked to be the one Lstat saw. A file rewritten whole goes through
// WriteFileAtomic instead: its rename replaces a link.
func OpenNoFollow(path string, flag int, perm os.FileMode) (*os.File, error) {
	f, _, err := openNoFollow(path, flag, perm)
	return f, err
}

func openNoFollow(path string, flag int, perm os.FileMode) (*os.File, bool, error) {
	before, lerr := lstatBeforeOpen(path)
	if lerr == nil && !before.Mode().IsRegular() {
		return nil, false, notRegular(path)
	}
	// Delay truncation until the opened file and its permissions are verified.
	f, err := os.OpenFile(path, flag&^os.O_TRUNC|oNoFollow|inputOpenFlags, perm)
	if err != nil {
		if after, aerr := os.Lstat(path); aerr == nil && !after.Mode().IsRegular() {
			return nil, false, notRegular(path)
		}
		return nil, false, err
	}
	// The file opened is the one at path now, as itself: the one Lstat saw,
	// or — created by this open — no link put in place between the two
	// (where O_NOFOLLOW is no flag).
	got, err := f.Stat()
	if err == nil && lerr != nil {
		before, lerr = os.Lstat(path)
	}
	if err != nil || lerr != nil || !before.Mode().IsRegular() || !got.Mode().IsRegular() {
		f.Close()
		return nil, false, notRegular(path)
	}
	if !os.SameFile(before, got) {
		f.Close()
		return nil, false, &FileReplacedError{path}
	}
	readable, err := inputAccess(f, got)
	if err == nil && flag&os.O_TRUNC != 0 {
		err = f.Truncate(0)
	}
	if err != nil {
		f.Close()
		return nil, false, err
	}
	return f, readable, nil
}

// ReadFileNoFollow is os.ReadFile through OpenNoFollow: a file of evo that
// is read and rewritten, or whose lines leave the computer, is read only as
// itself — a link's target, a private key say, is never its content
// («Риск», conclusion 66). A missing file is os.ErrNotExist, as with
// os.ReadFile.
func ReadFileNoFollow(path string) ([]byte, error) {
	return ReadFileNoFollowLimit(path, 0)
}

// ReadFileNoFollowLimit reads a regular file without following symlinks and
// refuses files larger than maxBytes when maxBytes > 0.
func ReadFileNoFollowLimit(path string, maxBytes int64) ([]byte, error) {
	return ReadFileNoFollowLimitChecked(path, maxBytes, nil)
}

// ReadFileNoFollowLimitChecked applies check to the opened regular file
// before reading any bytes. Checking the path separately would race with
// atomic replacement of a credential or trust store.
func ReadFileNoFollowLimitChecked(path string, maxBytes int64, check func(*os.File) error) ([]byte, error) {
	f, err := OpenNoFollow(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if check != nil {
		if err := check(f); err != nil {
			return nil, err
		}
	}
	if maxBytes > 0 {
		if info, err := f.Stat(); err == nil && info.Size() > maxBytes {
			return nil, &FileTooLargeError{Path: path, MaxBytes: maxBytes}
		}
		data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > maxBytes {
			return nil, &FileTooLargeError{Path: path, MaxBytes: maxBytes}
		}
		return data, nil
	}
	return io.ReadAll(f)
}

var ErrNotRegular = errors.New("not a regular file")

type notRegular string

func (e notRegular) Unwrap() error { return ErrNotRegular }

func (e notRegular) Error() string {
	return i18n.Tf("%s is not a regular file (a symlink?): evo does not write or read through it; delete it",
		"%s — не обычный файл (символьная ссылка?): evo не пишет и не читает через него; удалите его", string(e))
}

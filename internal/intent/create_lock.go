// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
)

// restrictDirToOwner applies owner-only permissions on newly created state
// directories (notably protected DACLs on Windows); tests override it to verify
// that errors are never silently ignored.
var restrictDirToOwner = config.RestrictToOwner

// OpenPrivateSubdir opens or creates child directory name strictly inside
// parent without following symlinks or reparse points, enforcing owner-only
// permissions on every open before returning the directory handle.
func OpenPrivateSubdir(parent *os.Root, fullPath, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := parent.Mkdir(name, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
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
	if err := restrictDirToOwner(fullPath, true); err != nil {
		_ = sub.Close()
		return nil, err
	}
	if err := config.RestrictDirRootToOwner(sub, fullPath); err != nil {
		_ = sub.Close()
		return nil, err
	}
	return sub, nil
}

func openExistingSubdir(parent *os.Root, fullPath, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if info.Mode().Type() != fs.ModeDir {
		return nil, &os.PathError{Op: "open", Path: fullPath, Err: os.ErrInvalid}
	}
	return parent.OpenRoot(name)
}

// OpenExistingIntentsRoot verifies and opens an existing dataDir/intents
// directory chain through nested *os.Root handles without creating missing
// directories, rejecting symlinks and Windows reparse points on either
// component.
func OpenExistingIntentsRoot(intentsDir string) (*os.Root, error) {
	intentsDir = filepath.Clean(intentsDir)
	dataDir := filepath.Dir(intentsDir)
	intentsBase := filepath.Base(intentsDir)
	if intentsDir == "" || intentsDir == "." || dataDir == intentsDir || intentsBase == "." || intentsBase == ".." {
		return nil, os.ErrInvalid
	}
	parentDir := filepath.Dir(dataDir)
	dataBase := filepath.Base(dataDir)
	var dataRoot *os.Root
	var err error
	if parentDir != dataDir && dataBase != "." && dataBase != ".." {
		parentRoot, openErr := os.OpenRoot(parentDir)
		if openErr != nil {
			return nil, openErr
		}
		defer parentRoot.Close()
		dataRoot, err = openExistingSubdir(parentRoot, dataDir, dataBase)
	} else {
		dataRoot, err = os.OpenRoot(dataDir)
	}
	if err != nil {
		return nil, err
	}
	defer dataRoot.Close()
	return openExistingSubdir(dataRoot, intentsDir, intentsBase)
}

// OpenIntentsRoot verifies and opens the dataDir and intents directory
// components through nested *os.Root handles before any file creation or ACL
// change, rejecting symlinks and Windows reparse points on dataDir or intents.
func OpenIntentsRoot(intentsDir string) (*os.Root, error) {
	intentsDir = filepath.Clean(intentsDir)
	dataDir := filepath.Dir(intentsDir)
	intentsBase := filepath.Base(intentsDir)
	if intentsDir == "" || intentsDir == "." || dataDir == intentsDir || intentsBase == "." || intentsBase == ".." {
		return nil, os.ErrInvalid
	}
	parentDir := filepath.Dir(dataDir)
	dataBase := filepath.Base(dataDir)
	var dataRoot *os.Root
	var err error
	if parentDir != dataDir && dataBase != "." && dataBase != ".." {
		parentRoot, openErr := os.OpenRoot(parentDir)
		if errors.Is(openErr, os.ErrNotExist) {
			if mkErr := config.MkdirPrivate(parentDir); mkErr != nil {
				return nil, mkErr
			}
			parentRoot, openErr = os.OpenRoot(parentDir)
		}
		if openErr != nil {
			return nil, openErr
		}
		defer parentRoot.Close()
		dataRoot, err = OpenPrivateSubdir(parentRoot, dataDir, dataBase)
	} else {
		dataRoot, err = os.OpenRoot(dataDir)
	}
	if err != nil {
		return nil, err
	}
	defer dataRoot.Close()
	return OpenPrivateSubdir(dataRoot, intentsDir, intentsBase)
}

// openOrCreateLockFile opens or creates a lock file inside root without calling
// Root.OpenFile with O_CREATE and without O_EXCL. On Darwin (APFS/XNU),
// concurrent openat(..., O_CREAT|O_NOFOLLOW) calls for a not-yet-existing path
// can fail spuriously with ENOENT; opening existing files with O_RDWR and
// creating missing ones with O_CREATE|O_EXCL|O_RDWR avoids that kernel race and
// retries cleanly when another process creates or unlinks the lock file between
// attempts.
func openOrCreateLockFile(root *os.Root, name string) (*os.File, error) {
	const maxAttempts = 8
	for attempt := range maxAttempts {
		f, err := root.OpenFile(name, os.O_RDWR, 0o600)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		f, err = root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, os.ErrExist) || attempt == maxAttempts-1 {
			return nil, err
		}
	}
	return nil, os.ErrNotExist
}

// LockCreate serializes inspection and reservation of a create target across
// processes using this directory. Keep the inode after releasing it so that
// waiters and new callers always lock the same file. Both dataDir and intents
// are verified through *os.Root before creating or opening the lock file.
func LockCreate(ctx context.Context, dir, scope string) (*os.File, error) {
	intentsRoot, err := OpenIntentsRoot(dir)
	if err != nil {
		return nil, notWritten(dir, err)
	}
	defer intentsRoot.Close()
	name := fmt.Sprintf("create-%x.lock", sha256.Sum256([]byte(scope)))
	if info, lstatErr := intentsRoot.Lstat(name); lstatErr == nil && !info.Mode().IsRegular() {
		return nil, notWritten(dir, &os.PathError{Op: "open", Path: filepath.Join(filepath.Clean(dir), name), Err: os.ErrInvalid})
	} else if lstatErr != nil && !errors.Is(lstatErr, os.ErrNotExist) {
		return nil, notWritten(dir, lstatErr)
	}
	f, err := openOrCreateLockFile(intentsRoot, name)
	if err != nil {
		return nil, notWritten(dir, err)
	}
	info, statErr := f.Stat()
	pathInfo, lstatErr := intentsRoot.Lstat(name)
	if statErr != nil || lstatErr != nil || !info.Mode().IsRegular() || !pathInfo.Mode().IsRegular() || !os.SameFile(info, pathInfo) {
		f.Close()
		if statErr == nil {
			if lstatErr != nil {
				statErr = lstatErr
			} else {
				statErr = os.ErrInvalid
			}
		}
		return nil, notWritten(dir, statErr)
	}
	for {
		err = config.LockFile(f)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, config.ErrLocked) {
			f.Close()
			return nil, notWritten(dir, err)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// Pin the scope for the entire setup, including the confirmation prompt.
// Ancestors of the project and home (e.g. /var on macOS) may be links.
func (b baseDir) openAgentRoot() (*os.Root, error) {
	dir, err := b.dir()
	if err != nil {
		return nil, err
	}
	if b == inUserConfig || b == inXDGConfig {
		// Check ~/.config, ~/Library, etc. too. A separately configured
		// XDG_CONFIG_HOME or APPDATA can be outside the home directory.
		if home, err := os.UserHomeDir(); err == nil {
			if rel, err := filepath.Rel(home, dir); err == nil && filepath.IsLocal(rel) {
				dir = home
			}
		}
	}
	for {
		root, err := os.OpenRoot(dir)
		if err == nil {
			return root, nil
		}
		// A custom configuration directory may not exist yet. Anchor at
		// its nearest existing parent, creating nothing until consent.
		if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(dir) == dir {
			return nil, agentFileError(dir, err)
		}
		dir = filepath.Dir(dir)
	}
}

// openAgentDir walks from the scope down to the parent of path. Root alone
// permits relative links within the tree, so check each single component
// and verify its identity after opening. A nil directory on preview means
// the file and all its siblings are absent.
func openAgentDir(root *os.Root, path string, create bool) (*os.Root, error) {
	rel, err := filepath.Rel(root.Name(), filepath.Dir(path))
	if err != nil || !filepath.IsLocal(rel) {
		return nil, &os.PathError{Op: "open", Path: path, Err: fs.ErrInvalid}
	}
	dir, err := root.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(rel, string(filepath.Separator)) {
		if name == "." {
			continue
		}
		child, err := openAgentChild(dir, name, create)
		dir.Close()
		if err != nil || child == nil {
			return nil, err
		}
		dir = child
	}
	return dir, nil
}

func openAgentChild(dir *os.Root, name string, create bool) (*os.Root, error) {
	info, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		if !create {
			return nil, nil
		}
		if err := config.MkdirPrivateInRoot(dir, name); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		info, err = dir.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, agentSymlinkError(filepath.Join(dir.Name(), name))
	}
	if info.Mode().Type() != fs.ModeDir {
		return nil, &os.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	child, err := dir.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := child.Stat(".")
	if err != nil {
		child.Close()
		return nil, err
	}
	if !os.SameFile(info, opened) {
		child.Close()
		return nil, &os.PathError{Op: "open", Path: name, Err: &config.FileReplacedError{Path: name}}
	}
	return child, nil
}

func agentSymlinkError(path string) error {
	return clerrors.New(clerrors.CodeConfigInvalid,
		i18n.Tf("%s is a symbolic link. evo does not read or write through it", "%s — символическая ссылка. evo не читает и не пишет через неё", path),
		i18n.T("Use a regular file and directories, or add the entry by hand with --print.",
			"Используйте обычный файл и каталоги или добавьте запись вручную с помощью --print."))
}

func agentFileInfo(dir *os.Root, path string) (fs.FileInfo, error) {
	info, err := dir.Lstat(filepath.Base(path))
	if err != nil {
		return nil, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, agentSymlinkError(path)
	}
	if !info.Mode().IsRegular() {
		return nil, clerrors.New(clerrors.CodeConfigInvalid,
			i18n.Tf("%s is not a regular file", "%s — не обычный файл", path), "")
	}
	return info, nil
}

// Check the opened file against Lstat before reading even one byte.
func readUserFile(dir *os.Root, path string) ([]byte, fs.FileMode, bool, error) {
	if dir == nil {
		return nil, 0, false, nil
	}
	info, err := agentFileInfo(dir, path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	f, err := dir.Open(filepath.Base(path))
	if err != nil {
		return nil, 0, false, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, 0, false, err
	}
	if !os.SameFile(info, opened) {
		return nil, 0, false, &os.PathError{Op: "open", Path: path, Err: &config.FileReplacedError{Path: path}}
	}
	data, err := io.ReadAll(f)
	return data, opened.Mode().Perm(), true, err
}

// Keep creation, cleanup and rename on the same verified directory handle.
// Match WriteFileAtomic's file modes and protected Windows ACLs.
func writeAgentFile(dir *os.Root, path string, data []byte, perm fs.FileMode) error {
	name := filepath.Base(path)
	tmp := "." + name + "." + rand.Text()
	var f *os.File
	var err error
	if config.LooseMode(perm) {
		f, err = dir.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	} else {
		f, err = config.CreatePrivateFileInRoot(dir, tmp)
	}
	if err != nil {
		return err
	}
	defer dir.Remove(tmp)
	if err := f.Chmod(perm); err != nil && config.PermissionsEnforced() {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if _, err := agentFileInfo(dir, path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return config.YieldingToReaders(func() error { return dir.Rename(tmp, name) })
}

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

var (
	errDirectory = i18n.Err("unavailable or unsafe module directory", "каталог модулей недоступен или небезопасен")
	errRollback  = i18n.Err("admission sequence decreased", "номер допуска уменьшился")
)

// Keep the directory pinned while enumerating and opening its direct children.
// Recheck identity on the handle, including on platforms without O_NOFOLLOW.
func openDirectory(path string) (*os.Root, error) {
	if !filepath.IsAbs(path) {
		return nil, errDirectory
	}
	for p := filepath.Clean(path); ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, errDirectory
		}
		if p == filepath.Dir(p) {
			break
		}
	}
	before, err := os.Lstat(path)
	if err != nil || !before.IsDir() {
		return nil, errDirectory
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, errDirectory
	}
	f, err := root.Open(".")
	if err == nil {
		defer f.Close()
		if info, e := f.Stat(); e == nil && os.SameFile(before, info) && checkCatalogFile(f) == nil {
			return root, nil
		}
	}
	root.Close()
	return nil, errDirectory
}

func readChild(root *os.Root, name string, limit int64, check func(*os.File) error) ([]byte, error) {
	before, err := root.Lstat(name)
	if err != nil || !before.Mode().IsRegular() {
		return nil, errDirectory
	}
	f, err := root.OpenFile(name, os.O_RDONLY|secureOpenFlags, 0)
	if err != nil {
		return nil, errDirectory
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) || check(f) != nil {
		return nil, errDirectory
	}
	return readDocument(f, limit)
}

type catalog struct {
	dir, core string
	names     Namespace
	trust     func() (TrustRoot, error)
	mu        sync.Mutex
	current   Result
}

func (c *catalog) load() (Result, error) {
	dir, err := openDirectory(c.dir)
	if err != nil {
		return Result{}, err
	}
	defer dir.Close()
	f, err := dir.Open(".")
	if err != nil {
		return Result{}, errDirectory
	}
	defer f.Close()
	names, err := f.Readdirnames(maxModules + 3)
	if err != nil || len(names) > maxModules+2 || !slices.Contains(names, "index.json") || !slices.Contains(names, "index.sig") {
		return Result{}, errCatalog
	}
	root, err := c.trust()
	if err != nil {
		return Result{}, err
	}
	index, err := readChild(dir, "index.json", maxIndexBytes, checkCatalogFile)
	if err != nil {
		return Result{}, err
	}
	sig, err := readChild(dir, "index.sig", maxSignatureBytes, checkCatalogFile)
	if err != nil {
		return Result{}, err
	}
	slices.Sort(names)
	var files []io.Reader
	for _, name := range names {
		if name == "index.json" || name == "index.sig" {
			continue
		}
		if !strings.HasSuffix(name, ".json") {
			return Result{}, errCatalog
		}
		b, err := readChild(dir, name, maxManifestBytes, checkCatalogFile)
		if err != nil && err != errSize {
			return Result{}, err
		}
		files = append(files, bytes.NewReader(b))
	}
	return root.Verify(bytes.NewReader(index), bytes.NewReader(sig), files, c.core, clock.Now(), c.names)
}

// A failed refresh never resets the high-water mark or extends a lease.
func (c *catalog) snapshot() (Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !clock.Now().Before(c.current.ExpiresAt) {
		next, err := c.load()
		if err != nil {
			return Result{}, err
		}
		if next.Sequence < c.current.Sequence {
			return Result{}, errRollback
		}
		c.current = next
	}
	if !validUntil(c.current.ExpiresAt) {
		return Result{}, errTime
	}
	return c.current, nil
}

func validUntil(end time.Time) bool {
	left := end.Sub(clock.Now())
	return left > 0 && left <= maxLifetime
}

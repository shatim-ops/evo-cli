// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
)

// LockCreate serializes inspection and reservation of a create target across
// processes using this directory. Keep the inode after releasing it so that
// waiters and new callers always lock the same file. OpenNoFollow uses Go's
// close-on-exec file descriptors and checks the opened regular file.
func LockCreate(ctx context.Context, dir, scope string) (*os.File, error) {
	if err := config.MkdirPrivate(dir); err != nil {
		return nil, notWritten(dir, err)
	}
	file := filepath.Join(dir, fmt.Sprintf("create-%x.lock", sha256.Sum256([]byte(scope))))
	f, err := config.OpenNoFollow(file, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, notWritten(dir, err)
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

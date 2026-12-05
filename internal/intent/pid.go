// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
)

// A process created after a local receipt cannot have opened it. Older
// receipts lack an owner lock, so bound the wait when identity is ambiguous.
func (in Intent) legacyInFlight() bool {
	age := clock.Since(in.StartedAt)
	if age < 0 || age >= 24*time.Hour || !processAlive(in.PID) {
		return false
	}
	if in.Machine == "" || in.Machine != thisMachine() {
		return true
	}
	return !processStartedAt(in.PID).After(in.StartedAt)
}

// processAlive is the conservative PID check for older receipts.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return foundProcessAlive(os.FindProcess(pid))
}

func foundProcessAlive(p *os.Process, err error) bool {
	if err != nil {
		return errors.Is(err, os.ErrPermission)
	}
	defer p.Release()
	err = p.Signal(syscall.Signal(0))
	return !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH)
}

// The owner locks a separate file because MarkSent replaces the JSON
// atomically. Only the opener can hold this lock when the receipt appears.
// The kernel releases it when the process exits, including after a crash.
func (in Intent) lockOwner() (*os.File, error) {
	dir, err := os.OpenRoot(in.Dir)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	f, err := dir.OpenFile(in.ID+".lock", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := config.LockFile(f); err != nil {
		f.Close()
		remove(in.Dir, in.ID, ".lock")
		return nil, err
	}
	return f, nil
}

// A probe never creates a lock file. If it cannot inspect one, keep the
// receipt active. Closing the probe releases any lock it acquired.
func ownerBusy(dir, id string) bool {
	if dir == "" || !validID(id) {
		return false
	}
	f, err := config.OpenNoFollow(filepath.Join(dir, id+".lock"), os.O_RDONLY, 0)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	defer f.Close()
	return config.LockFileShared(f) != nil
}

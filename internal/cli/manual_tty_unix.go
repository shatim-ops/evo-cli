// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package cli

import (
	"os"

	"golang.org/x/sys/unix"
)

// prepareManualTerminalInput rejects pre-buffered input already waiting on the
// TTY before the prompt is shown, and flushes any partial canonical line so
// input queued ahead of the preview cannot satisfy confirmation.
func prepareManualTerminalInput(f *os.File) error {
	fd := int(f.Fd())
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		n, err := unix.Poll(fds, 0)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if n > 0 && fds[0].Revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0 {
			_ = flushTerminalInput(fd)
			return os.ErrPermission
		}
		break
	}
	return flushTerminalInput(fd)
}

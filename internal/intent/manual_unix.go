// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package intent

import (
	"os"
	"syscall"

	"github.com/shatim-ops/evo-cli/internal/config"
)

// ManualCloseSupported reports whether local manual receipt closure is
// supported on the current operating system.
func ManualCloseSupported() error { return nil }

func manualSafeOwnership(st os.FileInfo) bool {
	s, ok := st.Sys().(*syscall.Stat_t)
	return ok && s.Uid == uint32(os.Geteuid())
}

func openManualReceipt(path string) (*os.File, error) {
	f, err := config.OpenNoFollow(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0o022 != 0 || !manualSafeOwnership(st) {
		f.Close()
		return nil, manualError("Unsafe receipt permissions for manual decisions.", "Небезопасные права файла квитанции для ручных решений.")
	}
	return f, nil
}

func publishManualDirectory(stage, final string) error { return os.Rename(stage, final) }

func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

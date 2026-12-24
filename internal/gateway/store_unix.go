// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package gateway

import (
	"os"
	"syscall"
)

func systemPath() (string, error) { return "/etc/evo-gateway-trust.json", nil }

func checkRootFile(f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return errRoot
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != 0 || info.Mode().Perm()&0022 != 0 {
		return errRoot
	}
	return nil
}

func checkTokenFile(f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return errToken
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() || (info.Mode() != 0600 && info.Mode() != 0400) {
		return errToken
	}
	return nil
}

const secureOpenFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

func checkCatalogFile(f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return errDirectory
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() && st.Uid != 0 || info.Mode().Perm()&0022 != 0 {
		return errDirectory
	}
	return nil
}

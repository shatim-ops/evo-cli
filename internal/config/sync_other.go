// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package config

import "os"

// SyncDir verifies that dir exists as a directory on platforms where directory
// handles cannot be fsynced directly (for example Windows, where FlushFileBuffers
// requires backup privileges on directory handles and durability relies on
// flushing the file handle before atomic replacement). Missing or non-directory
// paths always return an error instead of being silently ignored.
func SyncDir(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return &os.PathError{Op: "syncdir", Path: dir, Err: os.ErrInvalid}
	}
	return nil
}

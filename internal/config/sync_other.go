// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package config

// SyncDir is a no-op on platforms where directory handles cannot be fsynced.
func SyncDir(string) error {
	return nil
}

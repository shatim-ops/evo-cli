// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import "github.com/shatim-ops/evo-cli/internal/config"

// SystemTrustRoot reads the OS administrator's store. No module directory,
// command line option, environment variable or fallback supplies keys.
func SystemTrustRoot() (TrustRoot, error) {
	path, err := systemPath()
	if err != nil {
		return TrustRoot{}, errRoot
	}
	b, err := config.ReadFileNoFollowLimitChecked(path, maxRootBytes, checkRootFile)
	if err != nil {
		return TrustRoot{}, errRoot
	}
	return parseRoot(b)
}

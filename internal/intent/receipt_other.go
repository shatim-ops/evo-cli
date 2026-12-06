// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package intent

import (
	"os"

	"github.com/shatim-ops/evo-cli/internal/config"
)

func openReceiptFile(path string) (*os.File, error) {
	return config.OpenNoFollow(path, os.O_RDONLY, 0)
}

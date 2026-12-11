// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package intent

import (
	"os"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// ManualCloseSupported returns an explicit refusal on Windows without touching
// the filesystem. Native Windows support is planned for 1.11.
func ManualCloseSupported() error {
	return clerrors.New(
		clerrors.CodeConfigInvalid,
		i18n.T(
			"Manual closing of intent receipts is not supported on Windows yet and is planned for 1.11.",
			"Ручное закрытие записей намерений на Windows пока не поддерживается и запланировано на 1.11.",
		),
		i18n.T(
			"Use 'evo doctor' or 'evo history --check' to inspect open receipts.",
			"Используйте 'evo doctor' или 'evo history --check' для проверки открытых квитанций.",
		),
	)
}

func manualCheckDir(string, bool) error          { return ManualCloseSupported() }
func manualOwnerBusy(string, string) bool        { return true }
func openManualReceipt(string) (*os.File, error) { return nil, ManualCloseSupported() }
func publishManualDirectory(string, string) error {
	return ManualCloseSupported()
}
func syncDirectory(string) error { return ManualCloseSupported() }

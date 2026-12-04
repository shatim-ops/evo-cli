// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package repolayout

import (
	"os/exec"
	"time"
)

func configureBoundedCommand(cmd *exec.Cmd) {
	cmd.WaitDelay = time.Second
}

func processGroupAlive(_ int) bool {
	return false
}

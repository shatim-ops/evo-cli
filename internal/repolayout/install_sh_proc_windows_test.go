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

func waitForProcessGroupDead(_, _ int, _ time.Duration) bool {
	return true
}

func forceKillPID(_ int) {}

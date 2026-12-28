// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package gateway

import (
	"os"
	"os/exec"
)

func prepareInterrupt(*exec.Cmd) {}

func interruptCommand(cmd *exec.Cmd) error { return cmd.Process.Signal(os.Interrupt) }

// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent

import (
	"math"
	"time"

	"golang.org/x/sys/unix"
)

func processStartedAt(pid int) time.Time {
	if pid <= 0 || pid > math.MaxInt32 {
		return time.Time{}
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(info.Proc.P_pid) != pid || info.Proc.P_starttime.Sec <= 0 {
		return time.Time{}
	}
	return time.Unix(info.Proc.P_starttime.Unix())
}

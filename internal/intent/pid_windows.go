// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent

import (
	"math"
	"time"

	"golang.org/x/sys/windows"
)

func processStartedAt(pid int) time.Time {
	if pid <= 0 || uint64(pid) > math.MaxUint32 {
		return time.Time{}
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return time.Time{}
	}
	defer windows.CloseHandle(handle)
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &created, &exited, &kernel, &user); err != nil || created == (windows.Filetime{}) {
		return time.Time{}
	}
	return time.Unix(0, created.Nanoseconds())
}

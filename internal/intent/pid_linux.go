// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent

import (
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func processStartedAt(pid int) time.Time {
	// A container can have a procfs mount from a different PID namespace.
	self, err := os.Readlink("/proc/self")
	if err != nil || self != strconv.Itoa(os.Getpid()) || pid <= 0 {
		return time.Time{}
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return time.Time{}
	}
	ticks, ok := startTicks(string(stat))
	if !ok {
		return time.Time{}
	}
	hz := clockTicksPerSecond()
	if hz == 0 {
		return time.Time{}
	}
	sinceBoot := time.Duration(ticks/hz)*time.Second + time.Duration(ticks%hz)*time.Second/time.Duration(hz)
	// Sample wall time first so time spent taking the samples can only
	// move the estimated start earlier.
	var wall, boot unix.Timespec
	if unix.ClockGettime(unix.CLOCK_REALTIME, &wall) != nil || unix.ClockGettime(unix.CLOCK_BOOTTIME, &boot) != nil {
		return time.Time{}
	}
	uptime := time.Duration(boot.Nano())
	if sinceBoot < 0 || sinceBoot > uptime {
		return time.Time{}
	}
	return time.Unix(wall.Unix()).Add(sinceBoot - uptime)
}

func clockTicksPerSecond() int64 {
	const atClktck = 17 // ELF AT_CLKTCK
	aux, _ := unix.Auxv()
	for _, entry := range aux {
		if entry[0] == atClktck {
			return int64(entry[1])
		}
	}
	return 0
}

func startTicks(stat string) (int64, bool) {
	// Field 2 (comm) can contain spaces and closing parentheses. Fields
	// after its final ')' begin at field 3. Start time is field 22.
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, false
	}
	fields := strings.Fields(stat[end+1:])
	if len(fields) <= 19 {
		return 0, false
	}
	ticks, err := strconv.ParseInt(fields[19], 10, 64)
	return ticks, err == nil && ticks >= 0
}

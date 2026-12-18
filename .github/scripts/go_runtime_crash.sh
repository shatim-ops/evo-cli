#!/usr/bin/env bash
# Печатает сигнатуру сбоя рантайма Go и пакеты для повтора.
# При признаках ошибки теста или приложения — код 1 без вывода.
#
#   go_runtime_crash.sh <лог go test>
set -uo pipefail

log=${1:?usage: go_runtime_crash.sh <go test log>}
# go test выводит журнал пакета перед его итоговой строкой. Кадр из
# другого пакета не подтверждает сбой, как и вторичная ошибка unsafe.Slice.
result=$(awk '
	function signature() {
		if (bottom || slice) return (bottom && frame && windows) ? bottom : ""
		return legacy
	}
	BEGIN { windows = ENVIRON["RUNNER_OS"] == "" || ENVIRON["RUNNER_OS"] == "Windows" }
	{ sub(/\r$/, "") }
	/--- FAIL:|DATA RACE|race detected during execution|Found [0-9]+ data race|ThreadSanitizer/ { exit 1 }
	/internal[\/\\](config|intent)[.\/\\]|private_windows\.go/ { exit 1 }
	/^fatal error: exception dispatched below goroutine stack bottom$/ { bottom = $0 }
	/^[[:space:]]*runtime\.(sigtrampgo|hexdumpWords)\(/ { frame = 1 }
	/unsafe\.Slice: len out of range/ { slice = 1 }
	/^fatal error: (found pointer to free object|unexpected signal during runtime execution|checkmark found unmarked object|fault)|^Exception 0xc0000005/ {
		if (!legacy) legacy = $0
	}
	/^(ok|FAIL|\?)[[:space:]]+/ {
		if ($1 == "FAIL") {
			# Пакеты попадут в аргументы go test при повторе.
			if ($2 !~ /^[[:alnum:]][[:alnum:]._\/-]*$/) exit 1
			if ($2 ~ /(^|\/)internal\/(config|intent)$/ || !signature()) exit 1
			if (!first) first = signature()
			if (!seen[$2]++) pkgs = pkgs (pkgs ? " " : "") $2
		}
		bottom = frame = slice = legacy = ""
	}
	END {
		if (!first) first = signature()
		if (!first) exit 1
		print first " | " pkgs
	}
' "$log") || exit 1
printf '%s\n' "$result"

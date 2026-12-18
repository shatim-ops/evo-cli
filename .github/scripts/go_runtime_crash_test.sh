#!/usr/bin/env bash
# По образцам вывода go test проверяем и сигнатуру, и решение о повторе.
set -euo pipefail
here=$(dirname "$0")
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
tools=github.com/shatim-ops/evo-cli/internal/tools
check() { # ИМЯ ждём(crash|none) ждём-подстроку; лог — на stdin
	local got rc=0
	cat >"$dir/$1.log"
	got=$(RUNNER_OS=Windows bash "$here/go_runtime_crash.sh" "$dir/$1.log") || rc=$?
	case "$2" in
	crash) [ "$rc" = 0 ] && [[ "$got" == *"$3"* ]] && [[ "$got" != *$'\r'* ]] && return ;;
	none) [ "$rc" = 1 ] && [ -z "$got" ] && return ;;
	esac
	printf 'FAIL %s: код %s, «%s»; ждём %s «%s»\n' "$1" "$rc" "$got" "$2" "$3"
	return 1
}
printf 'ok  \tgithub.com/x/agentconf\t0.1s\r\nruntime: marked free object in span\r\nfatal error: found pointer to free object\r\n\r\ngoroutine 5 gp=0x1 m=3 [running]:\r\nruntime.bgsweep(0x0)\r\nFAIL\t%s\t21.3s\r\nFAIL\r\n' "$tools" |
	check free-object crash "found pointer to free object | $tools"
printf 'Exception 0xc0000005 0x0 0x8 0x7ff\r\nPC=0x7ff\r\nfatal error: unexpected signal during runtime execution\r\nruntime.adjustdefers(...)\r\nruntime.copystack(...)\r\nruntime.shrinkstack(...)\r\nFAIL\t%s\t30.0s\r\n' "$tools" |
	check signal crash "Exception 0xc0000005"
printf 'fatal error: checkmark found unmarked object\r\nruntime.runCheckmark()\r\nFAIL\t%s\t20.0s\r\n' "$tools" |
	check checkmark crash "checkmark found unmarked object | $tools"
printf -- '--- FAIL: TestSomething (0.01s)\n    x_test.go:10: want 1, got 2\nFAIL\n%s\t1.0s\n' "FAIL	$tools" |
	check test-fail none ""
printf 'panic: runtime error: index out of range [3] with length 3\n\ngoroutine 7 [running]:\nFAIL\t%s\t1.0s\n' "$tools" |
	check test-panic none ""
printf 'fatal error: unexpected signal during runtime execution\ngithub.com/shatim-ops/evo-cli/internal/config.privateACL(...)\n\tD:/a/evo-cli/internal/config/private_windows.go:42\nFAIL\tgithub.com/shatim-ops/evo-cli/internal/config\t1.0s\n' |
	check config-stack none ""

bottom='fatal error: exception dispatched below goroutine stack bottom'
slice='fatal error: unsafe.Slice: len out of range'
printf '%s\r\nruntime.sigtrampgo(0x1, 0x0)\r\nFAIL\t%s\t1.0s\r\n' "$bottom" "$tools" |
	check sigtramp crash "$bottom | $tools"
printf '%s\n%s\nruntime.hexdumpWords(0x1, 0x2, 0x3)\nFAIL\t%s\t1.0s\n' "$bottom" "$slice" "$tools" |
	check hexdump crash "$bottom | $tools"
printf '%s\nFAIL\t%s\t1.0s\n' "$slice" "$tools" |
	check slice-only none ""
printf '%s\nruntime.sigtrampgo(...)\nFAIL\t%s\t1.0s\n' "$slice" "$tools" |
	check missing-primary none ""
printf '%s\n%s\nFAIL\t%s\t1.0s\n' "$bottom" "$slice" "$tools" |
	check missing-frame none ""
printf '%s\nFAIL\t%s\t1.0s\nruntime.sigtrampgo(...)\nFAIL\tother\t1.0s\n' "$bottom" "$tools" |
	check unrelated-frame none ""
printf '%s\nruntime.sigtrampgo(...)\nFAIL\t%s\t1.0s\nFAIL\tother\t[build failed]\n' "$bottom" "$tools" |
	check unrelated-failure none ""
printf 'fatal error: fault\nFAIL\t-run\t1.0s\n' |
	check flag-as-package none ""
for other in '    --- FAIL: TestSomething/sub (0.01s)' 'WARNING: DATA RACE' 'github.com/x/internal/intent.Read(...)'; do
	printf '%s\nruntime.sigtrampgo(...)\n%s\nFAIL\t%s\t1.0s\n' "$bottom" "$other" "$tools" |
		check mixed none ""
done
printf 'fatal error: fault\nWARNING: DATA RACE\nFAIL\t%s\t1.0s\n' "$tools" |
	check legacy-race none ""
echo "go_runtime_crash: ok"

#!/usr/bin/env bash
# Только известные классы ошибок допускаются в публичный отчёт.
# shellcheck disable=SC2329
safe_reason() {
	case "$1" in
	API_ERROR | API_UNREACHABLE | API_RATE_LIMITED | CONFIG_INVALID | AUTH_REQUIRED | AUTH_EXPIRED | AUTH_FAILED | VM_NOT_FOUND | NOT_FOUND | USAGE | CONFIRMATION_REQUIRED) printf '%s' "$1" ;;
	'') printf -- '-' ;;
	*) printf 'UNKNOWN' ;;
	esac
}

#!/usr/bin/env bash
# Достаём только класс ошибки из stderr CLI, в котором также бывает текст API.
set -euo pipefail
# shellcheck source-path=SCRIPTDIR source=public_reason.sh
. "$(dirname "${BASH_SOURCE[0]}")/public_reason.sh"
reason=$(jq -Rrs 'split("\n") | map(fromjson? | .error? | objects | .reason | strings) | first // empty' "$1" 2>/dev/null) || reason=
safe_reason "$reason"
printf '\n'

#!/usr/bin/env bash
# tools/list сервера evo mcp по stdio — массив инструментов, как его видит
# агент. Вызов: tools_list.sh <бинарь evo>. Ни конфигурации, ни ключей не
# нужно: initialize и tools/list в облако не ходят. Сервер, не ответивший
# за минуту, — ошибка шага, а не зависший job.
set -euo pipefail
# Сервер stdio всегда отвечает на английском. Для обеих локалей берём
# размеры json.Marshal(ListTools()) из вывода go test -json.
if [ "$1" = --sizes ]; then
	jq -c '
		select(.Action == "output" and (.Test // "" | startswith("TestToolsList_SizeBudget/"))) |
		(.Test | split("/")) as $path |
		.Output | capture("tools/list: (?<bytes>[0-9]+) bytes for [0-9]+ tools, budget (?<limit>[0-9]+)\\s*$") |
		{lang:$path[1], mode:$path[2], bytes:(.bytes | tonumber), limit:(.limit | tonumber)}'
	exit 0
fi
home=$(mktemp -d)
trap 'rm -rf "$home"' EXIT
printf '%s\n' \
	'{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}' \
	'{"jsonrpc":"2.0","method":"notifications/initialized"}' \
	'{"jsonrpc":"2.0","id":2,"method":"tools/list"}' |
	HOME=$home USERPROFILE=$home timeout 60 "$1" mcp | jq -ce 'select(.id == 2) | .result.tools'

#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
# SPDX-FileContributor: Тимур Шакирбеков
# SPDX-License-Identifier: Apache-2.0
#
# Клиент evo mcp по stdio для живых сценариев cloud-e2e (k8s_helm_mcp.sh,
# area_mcp в cloud-live.sh): каждый вызов — свой сеанс (initialize +
# tools/call), как у клиента после перезапуска.
#
#   . mcp_stdio.sh
#   mcp_call ИМЯ АРГУМЕНТЫ_JSON   — JSON в $MCP_WORK/r.json (файл пуст
#       для текстового журнала logs), isError в $MCP_ISERR («нет ответа»,
#       «тайм-аут сеанса»), секунды сеанса в $MCP_TOOK;
#   mcp_follow ИМЯ АРГУМЕНТЫ_JSON [ВЫЗОВОВ] — mcp_call и повторы по
#       следующему шагу (D69, H14): пока ответ — deploying или creating с
#       next_tool этого же инструмента, вызывается next_tool с next_args;
#       $MCP_CALLS — сколько вызовов, $MCP_MAXTOOK — самый долгий сеанс,
#       $MCP_FOLLOW — «done» (ответ не в работе), «tool» (следующий шаг —
#       другой инструмент или без next_args), «max» (ВЫЗОВОВ кончились).
#
# Настройки: MCP_WORK (каталог, обязателен), MCP_TOOLSETS (--toolsets;
# пусто — без флага), MCP_SESSION_LIMIT (секунды timeout на сеанс),
# MCP_FOLLOW_SLEEP (пауза между повторами, секунды).
# Функции вызываются из сценария-хозяина: shellcheck считает их
# неиспользуемыми (SC2329).
# MCP_FOLLOW и другие итоги читает сценарий-хозяин (SC2034).
# shellcheck disable=SC2329,SC2034

MCP_ISERR='' MCP_TOOK=0 MCP_CALLS=0 MCP_MAXTOOK=0 MCP_FOLLOW=''
mcp_id=10

# Один ответ на конкретный запрос в потоке stdio или HTTP.
mcp_result() {
	jq -ces --argjson id "$1" '
		map(select(.id == $id)) | select(length == 1) | .[0] |
		select(.jsonrpc == "2.0" and (has("error") | not)) |
		.result | objects' 2>/dev/null
}

# Строгий разбор одного текстового блока с документом JSON.
mcp_tool_result() {
	mcp_result "$1" | jq -ce '
		select((.isError | type) == "boolean" and (.content | type == "array" and length == 1)
			and .content[0].type == "text") |
		{isError, body: (.content[0].text | fromjson)} |
		select(.body | type == "object" or type == "array")' 2>/dev/null
}

# При успехе logs возвращает текст журнала или JSON ожидания. Ошибка — всегда JSON.
mcp_logs_result() {
	mcp_result "$1" | jq -ce '
		select((.isError | type) == "boolean" and (.content | type == "array" and length == 1)
			and .content[0].type == "text" and (.content[0].text | type) == "string") |
		{isError, body: (.content[0].text | try fromjson catch null)} |
		if (.body | type == "object" or type == "array") then .
		elif .isError == false then {isError}
		else empty end' 2>/dev/null
}

mcp_call() {
	local t0=$SECONDS rc=0 ts=() parser=mcp_tool_result
	[ "$1" != logs ] || parser=mcp_logs_result
	[ -z "${MCP_TOOLSETS:-}" ] || ts=(--toolsets "$MCP_TOOLSETS")
	mcp_id=$((mcp_id + 1))
	printf '%s\n' \
		'{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"cloud-e2e","version":"1"}}}' \
		'{"jsonrpc":"2.0","method":"notifications/initialized"}' \
		"$(jq -cn --arg n "$1" --argjson a "$2" --argjson i "$mcp_id" '{jsonrpc:"2.0", id:$i, method:"tools/call", params:{name:$n, arguments:$a}}')" |
		timeout "${MCP_SESSION_LIMIT:-105}" evo mcp "${ts[@]}" >"${MCP_WORK:?}/out" 2>/dev/null || rc=$?
	MCP_TOOK=$((SECONDS - t0))
	: >"$MCP_WORK/r.json"
	case "$rc" in
	124) MCP_ISERR="тайм-аут сеанса" ;;
	0)
		if mcp_result 1 <"$MCP_WORK/out" >/dev/null &&
			"$parser" "$mcp_id" <"$MCP_WORK/out" >"$MCP_WORK/res"; then
			MCP_ISERR=$(jq -r '.isError' "$MCP_WORK/res")
			jq -c '.body // empty' "$MCP_WORK/res" >"$MCP_WORK/r.json"
		else
			MCP_ISERR="нет ответа"
		fi ;;
	*) MCP_ISERR="нет ответа" ;;
	esac
}

mcp_follow() {
	local name=$1 args=$2 max=${3:-40} st nt
	MCP_CALLS=0 MCP_MAXTOOK=0 MCP_FOLLOW=''
	while :; do
		mcp_call "$name" "$args"
		MCP_CALLS=$((MCP_CALLS + 1))
		[ "$MCP_TOOK" -le "$MCP_MAXTOOK" ] || MCP_MAXTOOK=$MCP_TOOK
		st=$(jq -r '.status // empty' "$MCP_WORK/r.json" 2>/dev/null)
		case "$MCP_ISERR/$st" in
		false/deploying | false/creating) ;;
		*)
			MCP_FOLLOW="done"
			return 0
			;;
		esac
		nt=$(jq -r '.next_tool // empty' "$MCP_WORK/r.json" 2>/dev/null)
		args=$(jq -c '.next_args // empty' "$MCP_WORK/r.json" 2>/dev/null)
		if [ "$nt" != "$name" ] || [ -z "$args" ]; then
			MCP_FOLLOW=tool
			return 0
		fi
		if [ "$MCP_CALLS" -ge "$max" ]; then
			MCP_FOLLOW=max
			return 0
		fi
		sleep "${MCP_FOLLOW_SLEEP:-5}"
	done
}

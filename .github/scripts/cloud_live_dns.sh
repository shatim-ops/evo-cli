#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
# SPDX-FileContributor: Тимур Шакирбеков
# SPDX-License-Identifier: Apache-2.0

# stdout остаётся внутри сценария. Отсутствие linkedVpcIds не доказывает
# пустое множество. Совпадение ID, проекта и домена защищает от подмены зоны.
dns_links() {
	evo tools call dns_zone_get --arg type=private --arg id="$1" --json 2>/dev/null |
		jq -ces --arg z "$1" --arg d "$2" --arg p "$PROJECT" '
			select(length == 1) | .[0] |
			select(.id == $z and .domain == $d and .projectId == $p and
				((has("project_id") | not) or .project_id == $p)) |
			.linkedVpcIds | arrays |
			select(all(.[]; type == "string" and test("\\A[A-Za-z0-9][A-Za-z0-9-]{0,127}\\z")) and
				length == (unique | length)) | sort' 2>/dev/null
}

dns_default_vpc() {
	evo tools call vpc_list --json 2>/dev/null |
		jq -ers 'select(length == 1) | .[0].vpcs | arrays |
			map(select(.default == true)) | select(length == 1) | .[0].id | strings |
			select(test("\\A[A-Za-z0-9][A-Za-z0-9-]{0,127}\\z"))' 2>/dev/null
}

dns_links_match() {
	local actual
	actual=$(dns_links "$1" "$2") && [[ $actual == "$3" ]]
}

# Только первый подтверждённый вызов может менять зону. Повтор по stdio
# без confirmed различает already_unlinked и новое предложение снять связь.
dns_check_unlink() {
	local zone=$1 domain=$2 vpc=$3 before left operation args
	# mcp_call берёт рабочий каталог из переменной вызывающего сценария.
	local MCP_WORK=${tmp:?} MCP_ISERR
	safe_id "$zone" && safe_id "$vpc" || return 1
	before=$(dns_links "$zone" "$domain") || return 1
	left=$(jq -ce --arg v "$vpc" 'select(index($v) != null) | map(select(. != $v))' <<<"$before") || return 1
	if [[ ${4:-} == last && $left != '[]' ]]; then return 1; fi
	args=$(jq -nc --arg z "$zone" --arg v "$vpc" '{zone_id:$z,vpc_id:$v}')
	evo --dry-run --json dns zone-unlink "$zone" --vpc-id "$vpc" 2>/dev/null |
		jq -es --arg z "$zone" --arg v "$vpc" --arg p "$PROJECT" --argjson left "$left" 'length == 1 and
			(.[0] | .status == "dry_run" and (.preview.details | .project_id == $p and .status == "confirmation_required" and
			(.target | .zone_id == $z and .vpc_id == $v and (.remaining_vpc_ids | sort) == $left)))' >/dev/null 2>&1 || return 1
	operation=$(evo --yes --json dns zone-unlink "$zone" --vpc-id "$vpc" 2>/dev/null |
		jq -ers --arg z "$zone" --arg v "$vpc" 'select(length == 1) | .[0] |
			select(.zone_id == $z and .vpc_id == $v and (.status == "unlinked" or .status == "unlinking")) |
			.operation_id | strings' 2>/dev/null) || return 1
	safe_id "$operation" && opwait dns "$operation" 300 || return 1
	poll 300 10 dns_links_match "$zone" "$domain" "$left" || return 1
	mcp_call dns_zone_unlink "$args" || return 1
	[[ $MCP_ISERR == false ]] &&
		jq -es --arg z "$zone" --arg v "$vpc" 'length == 1 and
			(.[0] | .status == "already_unlinked" and .zone_id == $z and .vpc_id == $v)' "$MCP_WORK/r.json" >/dev/null 2>&1
}

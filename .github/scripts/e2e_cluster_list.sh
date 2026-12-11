#!/usr/bin/env bash
# Список читает профиль, установленный configure этой job. При известном ID
# создания имя и ID обязаны определять один и тот же кластер в этом проекте.
# Пустой вывод, вторая JSON-запись и неполная строка не доказывают отсутствие.
cluster_pattern() {
	local kind=$1 name=$2 family pattern
	case "$kind" in
	pg) family='pg(sch[12])?' ;;
	redis) family='redis(-sa)?' ;;
	k8s|kafka) family=$kind ;;
	*) return 1 ;;
	esac
	pattern="^evo-e2e-${family}-r[1-9][0-9]*a[1-9][0-9]*$"
	if [[ $name == *'*' ]]; then
		[[ $name =~ ^evo-e2e-[a-zA-Z0-9-]*\*$ ]] || return 1
	else
		if [[ ${GITHUB_ACTIONS:-} == true || -n ${GITHUB_RUN_NUMBER+x} || -n ${GITHUB_RUN_ATTEMPT+x} ]]; then
			[[ ${GITHUB_RUN_NUMBER:-} =~ ^[1-9][0-9]*$ && ${GITHUB_RUN_ATTEMPT:-} =~ ^[1-9][0-9]*$ &&
				$name =~ $pattern && $name == *"-r${GITHUB_RUN_NUMBER}a${GITHUB_RUN_ATTEMPT}" ]] || return 1
		elif [[ ! $name =~ $pattern ]]; then
			local legacy="^evo-e2e-${family}$"
			[[ $name =~ $legacy && -n ${CLUSTER_ID:-} ]] || return 1
		fi
	fi
	printf '%s\n' "$pattern"
}

cluster_list() {
	local kind=$1 name=$2 live=$3 pattern=$4 receipt=${CLUSTER_ID:-}
	evo tools call "${kind}_list" --json 2>/dev/null |
		jq -sce --arg pattern "$pattern" --arg n "$name" --arg live "$live" --arg id "$receipt" --arg p "${PROJECT:-}" '
			def safe_id: type == "string" and test("\\A[A-Za-z0-9][A-Za-z0-9_-]{0,127}\\z");
			if length != 1 then error("response") else .[0] end |
			if (has("partial") and .partial != false) or (has("total") and .total != (.clusters | length)) or
				((.next_page_token // .nextPageToken // "") != "")
			then error("partial") else .clusters end |
			if type != "array" or any(.[];
				(.id | safe_id | not) or (.name | type != "string" or length == 0) or
				(.status | type != "string" or (test("\\A[A-Za-z0-9_-]{1,64}\\z") | not)) or
				(has("project_id") and .project_id != $p) or
				(has("projectId") and .projectId != $p) or
				(has("project") and .project.id != $p)) or
				(length != (unique_by(.id) | length))
			then error("clusters") else . end |
			if ($n | endswith("*")) then
				[.[] | select(.name | startswith($n | rtrimstr("*")) and (test($live) | not))] |
				if all(.[]; .name | test($pattern) and (test("[\\r\\n]") | not))
				then . else error("ownership") end
			else
				if $id != "" and any(.[]; (.name == $n) != (.id == $id))
				then error("identity") else [.[] | select(.name == $n)] end |
				if length > 1 or (length > 0 and $id == "" and ($n | test($pattern) | not))
				then error("ownership") else . end
			end' 2>/dev/null
}

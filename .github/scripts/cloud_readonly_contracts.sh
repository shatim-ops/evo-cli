#!/usr/bin/env bash
# Локальные предикаты для cloud-readonly.sh. Диагностика jq может содержать
# фрагмент входа, поэтому наружу передаём только код и выбранные поля.
# shellcheck disable=SC2329

# shellcheck source-path=SCRIPTDIR source=public_reason.sh
. "$(dirname "${BASH_SOURCE[0]}")/public_reason.sh"

tool_names() {
	jq -ces 'select(length == 1) | .[0] | arrays | select(length > 0) |
		map(.name) | select(all(.[]; type == "string" and test("^[a-z][a-z0-9_]*$"))) |
		select(length == (unique | length)) | sort' 2>/dev/null
}

same_tools() {
	local dir=$1
	mcp_result 2 | j -ce '.tools' | tool_names >"$dir/actual" && cmp -s "$dir/actual" "$dir/names"
}
vm_list_ok() {
	mcp_tool_result "$1" | j -ce 'select(.isError == false) | .body' | answer_valid vm_list
}
# В режиме --read-only первые два инструмента скрыты. kubeconfig допускает
# только embed_token=false, stack_status остаётся в каталоге для чтения стека.
# У обеих операций эффект вне read-only, поэтому они не должны иметь readOnlyHint.
readonly_list_ok() {
	local dir=$1
	mcp_result 2 | j -ce '.tools' >"$dir/ro-tools" &&
		tool_names <"$dir/ro-tools" >/dev/null &&
		j -e 'map({key:.name,value:.annotations}) | from_entries |
			has("vm_list") and (has("secret_value") or has("cert_private_key") | not) and
			all([.k8s_kubeconfig,.stack_status][]; type == "object" and .readOnlyHint != true)' "$dir/ro-tools" >/dev/null
}

# Успешный ответ инструмента — один документ. Маркеры сверяются с полями
# фактического ответа, включая пустой список, который тоже пришёл из API.
answer_valid() {
	jq -es --arg name "$1" '
		length == 1 and (.[0] |
		if type == "array" then (["vm_list","vm_history","list_interfaces"] | index($name) == null)
		elif type != "object" then false
		else . as $body | (if has("_untrusted") then ._untrusted else [] end) as $marked |
			($marked | type == "array" and all(.[]; type == "string")) and
			all(["warning","warnings","error","hint","operation_id"][]; . as $key |
				($body | has($key) | not) or ($marked | index($key) != null)) and
			({"vm_list":"vms","list_interfaces":"interfaces","vm_history":"tasks"}[$name] as $rows |
				$rows == null or (($body[$rows] | type == "array") and ($marked | index($rows) != null))) and
			($name != "vm_history" or
				(.source == "Compute Tasks" and .count == (.tasks | length) and .partial == false))
		end)' >/dev/null 2>&1
}

# firstid КОЛЛЕКЦИЯ [ПОЛЕ] — пустой результат допустим только для пустого списка.
firstid() {
	jq -rs --arg rows "$1" --arg field "${2:-id}" '
		if length != 1 or (.[0][$rows] | type) != "array" then error("collection")
		else .[0][$rows] | if length == 0 then empty
		elif (.[0][$field] | type == "string" and length > 0) then .[0][$field]
		else error("field") end end' 2>/dev/null
}

# Только локальные файлы и синтетическая квитанция. До их разбора CLI
# обязан проверить терминал. В Windows ручное закрытие недоступно (код 2).
intent_smoke() (
	local dir=$1 id=00000000-0000-4000-8000-000000000001 code mode want=3
	mkdir -p "$dir"/{profile,.evo/intents}
	cd "$dir" || exit 1
	export CLOUDRU_CONFIG_DIR="$PWD/profile"
	# В Windows код неизвестной команды совпадает с ожидаемым отказом.
	evo intent close --help >help 2>/dev/null && grep -Fq 'intent close <id>' help || return 1
	case "$(uname -s)" in MINGW* | MSYS* | CYGWIN*) want=2 ;; esac
	printf '{"id":"%s","tool":"redis_create","surface":"cli","sent":true,"ended":true}\n' "$id" >receipt
	cp receipt ".evo/intents/$id.json"
	for mode in terminal yes pipe json; do
		code=0
		case "$mode" in
		terminal) evo intent close "$id" </dev/null >/dev/null 2>&1 || code=$? ;;
		yes) evo intent close "$id" --yes </dev/null >/dev/null 2>&1 || code=$? ;;
		json) evo intent close "$id" --json </dev/null >/dev/null 2>&1 || code=$? ;;
		pipe) printf '%s\n' "$id" | evo intent close "$id" >/dev/null 2>&1 || code=$? ;;
		esac
		[ "$code" = "$want" ] && cmp -s receipt ".evo/intents/$id.json" &&
			[ ! -e profile/intent-decisions ] || return 1
	done
)

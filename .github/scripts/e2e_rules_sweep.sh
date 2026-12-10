#!/usr/bin/env bash
# Правила общих групп: record сохраняет только созданные deploy правила
# этой попытки из state. own сверяет их после destroy на том же раннере.
# cleanup_only проверяет правила проекта; недоказанный остаток — unknown.
set -euo pipefail
: "${PROJECT:?}" "${RUNNER_TEMP:?}"
export CLOUDRU_PROJECT_ID=$PROJECT
compute=https://compute.api.cloud.ru/api/v1

here=$(cd "$(dirname "$0")" && pwd)
unknown() { echo "::error::правила cleanup=unknown: $1"; exit 2; }
mode=${1:-sweep}
run=${GITHUB_RUN_NUMBER:-}
attempt=${GITHUB_RUN_ATTEMPT:-}
[[ $run =~ ^[1-9][0-9]*$ && $attempt =~ ^[1-9][0-9]*$ ]] || unknown "нет номера попытки"
receipt="$RUNNER_TEMP/e2e-deploy-r${run}a${attempt}.rules.json"
if [ "$mode" = record ]; then
	umask 077
	file=$(mktemp "$RUNNER_TEMP/e2e-deploy-rules.XXXXXX")
	trap 'rm -f "$file"' EXIT
	jq -sce --arg p "$PROJECT" --arg run "$run" --arg a "$attempt" '
		def id: type == "string" and test("\\A[A-Za-z0-9][A-Za-z0-9_-]{0,127}\\z");
		if length == 1 and (.[0].deployments | type == "array" and length == 1)
		then .[0].deployments[0] else error("deployment") end |
		select(.project_id == $p and .vm_name == ("evo-e2e-app-r"+$run+"a"+$a) and (.vm_id | id)) |
		.vm_id as $vm | (if has("opened_rules") then .opened_rules else [] end) |
		select(type == "array" and all(.[];
			(.id | id) and (.security_group_id | id) and (.port | type == "string") and
			((.label_vm_id // $vm) == $vm))) |
		{project:$p, run:$run, attempt:$a, vm:$vm, rules:
			[.[] | select(.port | test("\\A(80|8080|8081|8082|8086|2[0-9]{4})/tcp\\z")) |
			{id, group:.security_group_id, port:(.port | split("/")[0])}]}' >"$file" 2>/dev/null || unknown "state не подтверждает правила"
	mv "$file" "$receipt"
	exit 0
fi
[[ $mode == own || $mode == sweep ]] || unknown "неизвестный режим"
: "${KEY_ID:?}" "${SECRET:?}"
# Перед каждым DELETE перечитывается квитанция конкретной попытки.
read_receipt() {
	[ -f "$receipt" ] && [ ! -L "$receipt" ] &&
		jq -sce --arg p "$PROJECT" --arg run "$run" --arg a "$attempt" '
		if length == 1 then .[0] else error("receipt") end |
		select(.project == $p and .run == $run and .attempt == $a and
			(.vm | type == "string" and length > 0) and (.rules | type == "array" and
			length == (unique_by(.id) | length) and all(.[];
				all(.id,.group,.port; type == "string" and length > 0))))' "$receipt" 2>/dev/null
}
# Список проекта читается целиком. Отсутствие массива у группы не значит,
# что у неё нет правил. Идентификаторы затем используются в сегментах URL.
read_groups() {
	evo tools call list_security_groups --arg rules=true --json 2>/dev/null |
		jq -sce 'def id: type == "string" and test("\\A[A-Za-z0-9][A-Za-z0-9_-]{0,127}\\z");
			if length == 1 and (.[0] | ((has("partial") | not) or .partial == false) and
				((has("total") | not) or .total == (.security_groups | length)) and
				((.next_page_token // .nextPageToken // "") == "")) and (.[0].security_groups | type == "array" and
				length == (unique_by(.id) | length) and all(.[];
					(.id | id) and (.rules | type == "array" and length == (unique_by(.id) | length) and
					all(.[]; .id | id)))) then .[0].security_groups else error("groups") end' 2>/dev/null
}
read_vms() {
	evo tools call vm_list --json 2>/dev/null |
		jq -sce 'if length == 1 and (.[0] | ((has("partial") | not) or .partial == false) and
				((has("total") | not) or .total == (.vms | length)) and
				((.next_page_token // .nextPageToken // "") == "")) and (.[0].vms | type == "array" and all(.[];
			(.id | type == "string" and length > 0) and (.name | type == "string" and length > 0)))
			then .[0].vms else error("vms") end' 2>/dev/null
}
check_runs() {
	local live
	[ "$mode" != own ] || return 0
	live=$(E2E_LIVE_TTL=0 "$here/e2e_live_runs.sh") || unknown "живые запуски не прочитаны"
	if jq -e --arg live "$live" 'any(.[]; .name | startswith("evo-e2e-") and (test($live) | not))' <<<"$vms" >/dev/null; then
		echo "::error::правила cleanup=remaining: в проекте осталась ВМ завершённого запуска"
		exit 1
	fi
	if jq -e 'any(.[]; .name | startswith("evo-e2e-"))' <<<"$vms" >/dev/null; then
		echo "::notice::правила живого запуска оставлены"
		exit "${result:-0}"
	fi
}

keep_busy_rule() {
	echo "правило $port: $1 — оставлено"
	if [ "$mode" = own ]; then
		echo "::error::правило cleanup=remaining: правило своей квитанции ещё используется"
		[ "$result" = 2 ] || result=1
	fi
}
vms=$(read_vms) || unknown "vm_list не прочитан"
check_runs
groups=$(read_groups) || unknown "группы и правила не прочитаны"
if [ "$mode" = own ]; then
	proof=$(read_receipt) || unknown "нет квитанции deploy"
else
	proof=null
fi
rules=$(jq -c --argjson proof "$proof" '
	def eligible: .direction == "ingress" and
		(.port_range | test("\\A(80|8080|8081|8082|8086|2[0-9]{4}):\\1\\z")) and
		((.description // "") | startswith("evo:"));
	.[] | .id as $g | .rules[] | . as $r |
	if $proof == null then select(eligible)
	else select(any($proof.rules[]; .id == $r.id)) |
		if eligible and any($proof.rules[]; .id == $r.id and .group == $g and (.port + ":" + .port) == $r.port_range) then .
		else error("identity") end end | {g:$g, rule:.}' <<<"$groups") || unknown "правила не разобраны"
[ -n "$rules" ] || { echo "правила cleanup=clean"; exit 0; }

TOKEN=$(jq -n --arg k "$KEY_ID" --arg s "$SECRET" '{keyId:$k, secret:$s}' |
	curl -fsS --connect-timeout 10 --max-time 30 -X POST https://iam.api.cloud.ru/api/v1/auth/token -H 'Content-Type: application/json' --data-binary @- |
	jq -ers 'select(length == 1) | .[0] | (.access_token // .accessToken) | strings |
		select(length > 0 and (test("[^!-~]") | not))') || unknown "нет токена"
if [ "${GITHUB_ACTIONS:-}" = true ]; then
	printf '::add-mask::%s\n' "${TOKEN//%/%25}"
fi
result=0
while IFS= read -r candidate; do
	g=$(jq -r '.g' <<<"$candidate")
	r=$(jq -r '.rule.id' <<<"$candidate")
	port=$(jq -r '.rule.port_range' <<<"$candidate")
	vm=$(jq -r '(.rule.description | capture("^evo: port [^ ]+ \\(vm (?<vm>[A-Za-z0-9_-]+)\\)$") | .vm) // "-"' <<<"$candidate")
	if [ "$vm" = - ] && jq -e '.rule.description | contains(" (vm ")' <<<"$candidate" >/dev/null; then
		unknown "некорректная метка ВМ"
	fi
	if [[ $mode == own && $vm != - ]] && ! jq -e --arg vm "$vm" '.vm == $vm' <<<"$proof" >/dev/null; then
		unknown "владелец метки отличается от квитанции"
	fi
	groups=$(read_groups) || unknown "группы перед удалением не прочитаны"
	jq -e --argjson c "$candidate" 'any(.[]; .id == $c.g and any(.rules[]; . == $c.rule))' <<<"$groups" >/dev/null ||
		unknown "владение правилом изменилось"
	vms=$(read_vms) || unknown "vm_list перед удалением не прочитан"
	check_runs
	# У общих правил имя не указывает попытку. Живой запуск мог открыть
	# порт непосредственно перед созданием своей ВМ.
	if [ "$mode" != own ]; then
		others=$(E2E_LIVE_TTL=0 "$here/e2e_live_runs.sh" others) || unknown "живые запуски не прочитаны"
		[ "$others" = 0 ] || unknown "правило может принадлежать живому запуску"
	fi
	if [ "$vm" != - ]; then
		if jq -e --arg id "$vm" 'any(.[]; .id == $id)' <<<"$vms" >/dev/null; then
			keep_busy_rule "ВМ метки есть"
			continue
		fi
	else
		code=$(curl -sS --connect-timeout 10 --max-time 30 -o "$RUNNER_TEMP/sg-one.json" -w '%{http_code}' \
			-H "Authorization: Bearer $TOKEN" "$compute/security-groups/$g") || code=000
		if [[ $code != 200 ]] || ! busy=$(jq -ser --arg g "$g" '
			if length == 1 and .[0].id == $g and (.[0].has_interfaces | type == "boolean")
			then .[0].has_interfaces | tostring else error("group") end' "$RUNNER_TEMP/sg-one.json" 2>/dev/null); then
			echo "::error::правило $port: cleanup=unknown, группа не подтверждена — оставлено"
			result=2
			continue
		fi
		if [ "$busy" = true ]; then keep_busy_rule "в группе есть интерфейсы"; continue; fi
	fi
	proof=$(read_receipt) || unknown "нет квитанции этого правила"
	if ! jq -e --arg g "$g" --arg r "$r" --arg port "${port%%:*}" --arg vm "$vm" '
		($vm == "-" or $vm == .vm) and any(.rules[]; .id == $r and .group == $g and .port == $port)' <<<"$proof" >/dev/null; then
		unknown "владение правилом не подтверждено"
	fi
	if jq -e --argjson receipt "$proof" 'any(.[]; .id == $receipt.vm)' <<<"$vms" >/dev/null; then
		echo "::error::правило cleanup=remaining: ВМ квитанции ещё существует"
		exit 1
	fi
	code=$(curl -sS --connect-timeout 10 --max-time 30 -o /dev/null -w '%{http_code}' -X DELETE \
		-H "Authorization: Bearer $TOKEN" "$compute/security-groups/$g/rules/$r") || code=000
	[ "$code" != 000 ] || unknown "ответ DELETE не получен"
	if [[ $code != 2[0-9][0-9] ]]; then
		echo "::error::правило cleanup=remaining: DELETE http=$code"
		[ "$result" = 2 ] || result=1
		continue
	fi
	after=$(read_groups) || unknown "список после DELETE не прочитан"
	jq -e --arg g "$g" 'any(.[]; .id == $g)' <<<"$after" >/dev/null || unknown "группа после DELETE не прочитана"
	if jq -e --arg g "$g" --arg r "$r" 'any(.[]; .id == $g and any(.rules[]; .id == $r))' <<<"$after" >/dev/null; then
		echo "::error::правило cleanup=remaining: правило всё ещё видно"
		[ "$result" = 2 ] || result=1
	elif [ "$vm" != - ]; then
		echo "снято правило-сирота порта ${port%%:*}: отсутствие подтверждено"
	else
		echo "правило $port: отсутствие подтверждено"
	fi
done <<<"$rules"
[ "$result" != 0 ] || echo "правила cleanup=clean"
exit "$result"

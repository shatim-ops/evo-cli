#!/usr/bin/env bash
# Проверки на настоящем Cloud.ru без платных ресурсов: только чтения API
# через CLI, все инструменты только для чтения без обязательных аргументов,
# MCP по stdio и по HTTP (--allow-project, отказ без токена; гейт
# подтверждения на настоящем ресурсе — cloud-live.sh). Запускается job'ом
# readonly в cloud-e2e.yml (Linux) и в
# cloud-readonly-os.yml (Windows, macOS) после evo configure.
#
# Репозиторий публичный, лог — тоже: печатаются только имена, коды выхода,
# reason и счётчики, ни одного ответа API целиком. PROJECT (секрет) GitHub
# маскирует сам, но и его скрипт не печатает.
#
# Код выхода: 0 — все обязательные проверки прошли; 1 — нет. Необязательные
# (сервисы, которых может не быть в проекте) только попадают в таблицу.
set -euo pipefail

: "${PROJECT:?нужен PROJECT — UUID тестового проекта}"
# На macOS нет timeout из coreutils; на Windows в PATH бывает timeout.exe
# системы с другим синтаксисом. Тогда — тот же предел через perl (он есть
# и на macOS, и в Git для Windows).
if ! timeout 5 true 2>/dev/null; then
	timeout() {
		local limit=$1
		shift
		perl -e 'alarm shift; exec @ARGV or die "exec: $!"' "$limit" "$@"
	}
fi
# jq для Windows пишет CRLF: \r в именах инструментов и в сравнениях.
case "$(uname -s)" in
MINGW* | MSYS* | CYGWIN*) jq() { command jq -b "$@"; } ;;
esac
here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'kill $(jobs -p) 2>/dev/null || true; rm -rf "$tmp"' EXIT
summary=${GITHUB_STEP_SUMMARY:-/dev/null}
failed=0

row() { # проверка | итог | подробности
	printf '%-45s %-5s %s\n' "$1" "$2" "$3"
	printf '| %s | %s | %s |\n' "$1" "$2" "$3" >>"$summary"
}
ok() { row "$1" ok "${2:-}"; }
bad() {
	row "$1" FAIL "${2:-}"
	failed=1
}
warn() { row "$1" warn "${2:-}"; }
skip() { row "$1" skip "${2:-}"; }
# shellcheck source-path=SCRIPTDIR source=cloud_readonly_contracts.sh
. "$here/cloud_readonly_contracts.sh"
# shellcheck source-path=SCRIPTDIR source=mcp_stdio.sh
. "$here/mcp_stdio.sh"
j() { jq "$@" 2>/dev/null; }

# run ИМЯ КОМАНДА... — stdout в $tmp/out, stderr в $tmp/err, код в $rc,
# reason ошибки (из JSON-ошибки CLI в stderr или ответа инструмента) в $reason.
run() {
	local label=$1 detail
	shift
	rc=0
	"$@" >"$tmp/out" 2>"$tmp/err" || rc=$?
	reason=-
	if [ "$rc" = 0 ]; then
		if [[ " $* " == *" --json "* ]] && ! j -es 'length == 1 and (.[0] | type == "object" or type == "array")' "$tmp/out" >/dev/null; then
			bad "$label" "некорректный ответ JSON"
			rc=1
		fi
		return
	fi
	detail=$(j -r '.error.reason? // empty' "$tmp/err") || detail=
	if [ -z "$detail" ]; then detail=$(j -r '.reason? // empty' "$tmp/out") || detail=; fi
	reason=$(safe_reason "$detail")
	# Только числовой статус из сообщения сервиса.
	httpst=$(j -r '.error.message? // .error? // empty' "$tmp/err" "$tmp/out" | grep -oE '(статус|status|API|\()[ ]?[45][0-9]{2}' | grep -oE '[45][0-9]{2}' | head -1 || true)
	[ -z "$httpst" ] || reason="$reason, HTTP $httpst"
}

{
	echo "### Чтения на живом API"
	echo
	echo "| Проверка | Итог | Подробности |"
	echo "|---|---|---|"
} >>"$summary"

echo "== CLI"
run whoami evo whoami --json
if [ "$rc" = 0 ] && j -e '.project_from == "profile" and (.token_ttl_seconds | numbers > 0)' "$tmp/out" >/dev/null; then
	ok "whoami --json" "проект из профиля, токен действует"
else
	bad "whoami --json" "код $rc, reason $reason"
fi

run en env EVO_LANG=en evo whoami
if [ "$rc" = 0 ] && grep -q '^Profile:' "$tmp/out"; then ok "EVO_LANG=en whoami" "вывод на английском"; else bad "EVO_LANG=en whoami" "код $rc"; fi

run doctor evo doctor --json
if [ "$rc" = 0 ] && j -e '.ok == true and (.checks | type == "array")' "$tmp/out" >/dev/null; then
	ok "doctor --json" "проверок: $(j -r '.checks | length' "$tmp/out")"
else
	# kubectl/helm и прочее окружение раннера doctor тоже проверяет.
	warn "doctor --json" "код $rc, причина $reason"
fi

# Ключ уровня проекта Organization API не отдаёт — это не ошибка.
run project evo project list --json
if [ "$rc" = 0 ] && j -e 'has("projects")' "$tmp/out" >/dev/null; then
	ok "project list --json" "$(j -r 'if .projects then "проектов: \(.projects|length)" else "список недоступен (note), активный проект задан: \(.active != "")" end' "$tmp/out")"
else
	bad "project list --json" "код $rc, reason $reason"
fi

run zones evo list-zones --json
if [ "$rc" = 0 ] && j -e 'any(.[]; .name == "ru.AZ-2")' "$tmp/out" >/dev/null; then
	ok "list-zones --json" "зон: $(j length "$tmp/out"), ru.AZ-2 есть"
else
	bad "list-zones --json" "код $rc, reason $reason"
fi

run images evo list-images --json
if [ "$rc" = 0 ] && j -e 'type == "array" and length > 0' "$tmp/out" >/dev/null; then
	ok "list-images --json" "образов: $(j length "$tmp/out")"
else
	bad "list-images --json" "код $rc, reason $reason"
fi

for c in "vm list" "vm flavors" "vm zones"; do
	# shellcheck disable=SC2086 # подкоманда — два слова
	run vm evo $c --json
	if [ "$rc" = 0 ]; then ok "$c --json" ""; else bad "$c --json" "код $rc, reason $reason"; fi
done

# Для несуществующей ВМ ожидается «не найдено» (код 4).
run vmget evo vm get 00000000-0000-4000-8000-000000000000 --json
if [ "$rc" = 4 ] && [[ $reason == VM_NOT_FOUND* || $reason == NOT_FOUND* ]]; then ok "vm get <нет такой> → 4" "reason $reason"; else warn "vm get <нет такой> → 4" "код $rc, reason $reason"; fi

# Для общего каталога плагинов mk8s печатаются только счётчики.
# Проверки версий cert-manager и ответа «не найдено» необязательны,
# поскольку Cloud.ru меняет состав каталога.
run addons evo k8s addons --json
if [ "$rc" = 0 ] && j -e '(.total | numbers > 0) and (.addons | type == "array") and (.addons | length) == .total' "$tmp/out" >/dev/null; then
	ok "k8s addons --json" "плагинов: $(j -r '.total' "$tmp/out"), категорий: $(j -r '.categories | length' "$tmp/out")"
else
	bad "k8s addons --json" "код $rc, reason $reason"
fi
run addonver evo k8s addon-versions cert-manager --json
if [ "$rc" = 0 ] && j -e '(.releases | length) > 0' "$tmp/out" >/dev/null; then
	ok "k8s addon-versions cert-manager --json" "версий: $(j -r '.releases | length' "$tmp/out"), со схемой: $(j -r '[.releases[] | select(.has_schema)] | length' "$tmp/out"), latest: $(j -r 'if .latest then "есть" else "нет" end' "$tmp/out")"
else
	warn "k8s addon-versions cert-manager --json" "код $rc, reason $reason"
fi
run addonnf evo k8s addon-versions no-such-addon-evo --json
if [ "$rc" = 4 ] && [[ $reason == NOT_FOUND* ]]; then ok "k8s addon-versions <нет такого> → 4" "reason $reason"; else warn "k8s addon-versions <нет такого> → 4" "код $rc, reason $reason"; fi

# Витрина: образы общего каталога и плагины mk8s одним списком. Печатаются
# только счётчики по видам; оба каталога должны прочитаться (warnings пуст).
run market evo marketplace list --json
if [ "$rc" = 0 ] && j -e '(.items | type == "array") and (.items | length) == .shown and (.counts["vm-os"] | numbers > 0) and (.counts["k8s-addon"] | numbers > 0) and ((.warnings // []) | length) == 0' "$tmp/out" >/dev/null; then
	ok "marketplace list --json" "элементов: $(j '.items | length' "$tmp/out")"
else
	bad "marketplace list --json" "код $rc, reason $reason, предупреждений: $(j -er '(.warnings // []) | length' "$tmp/out" || echo '?')"
fi

echo "== Инструменты только для чтения"
# Без аргументов вызываются все, кроме читающих локальный state/каталог
# (status, list, logs) и пишущих план на диск (deploy_plan, k8s_plan).
# Обязательные — то, без чего не работает deploy; остальные зависят от
# сервисов, подключённых в проекте.
required=" list_zones list_images list_flavors list_disk_types list_subnets list_security_groups list_floating_ips vm_list disk_list "
skip=" status list logs deploy_plan k8s_plan secret_value cert_private_key k8s_kubeconfig stack_status "
total=0
passed=0
called=" "
if ! evo tools list --json >"$tmp/cli" 2>/dev/null || ! tool_names <"$tmp/cli" >"$tmp/names" ||
	! j -e 'all(.[]; (.mutating | type == "boolean") and ((.side_effects // false) | type == "boolean"))' "$tmp/cli" >/dev/null; then
	bad "tools list" "некорректный реестр"
	exit 1
fi
j -r '.[] | select(.mutating == false and .side_effects != true) | .name' "$tmp/cli" >"$tmp/reads"
while IFS= read -r t; do
	case "$skip" in *" $t "*) continue ;; esac
	if ! evo tools describe "$t" --json >"$tmp/desc" 2>/dev/null ||
		! jq -es --arg t "$t" 'length == 1 and (.[0] | .name == $t and (.inputSchema | type == "object"))' "$tmp/desc" >/dev/null 2>&1; then
		bad "tools describe $t" "некорректная схема"
		continue
	fi
	if ! j -e '((.inputSchema.required // []) | length) == 0' "$tmp/desc" >/dev/null; then continue; fi
	total=$((total + 1))
	called="$called$t "
	run "$t" timeout 120 evo tools call "$t" --json
	if [ "$rc" = 0 ]; then
		if ! answer_valid "$t" <"$tmp/out"; then
			bad "tools call $t" "некорректный ответ или метки полей"
			continue
		fi
		passed=$((passed + 1))
		ok "tools call $t" ""
	elif [[ $required == *" $t "* ]]; then
		bad "tools call $t" "код $rc, reason $reason"
	else
		warn "tools call $t" "код $rc, reason $reason"
	fi
done <"$tmp/reads"
# Пустой или упавший tools list не должен молча пропустить обязательные.
for t in $required; do
	case "$called" in *" $t "*) ;; *) bad "tools call $t" "не вызван: нет в tools list" ;; esac
done
echo "прошли $passed из $total"
echo "| **инструменты только для чтения** | $passed / $total | |" >>"$summary"

echo "== Превью удаления несуществующего ресурса"
# Удаляющие инструменты без --yes (и никогда с ним: confirmed=true здесь не
# передаётся) по случайному UUID: превью сначала ищет ресурс (GET, у SNAT —
# список) и отвечает, что удалять нечего, до вопроса о подтверждении: код 0,
# status already_deleted, existed false. Повторное удаление даёт тот же итог. Код 3
# (confirmation_required) — гейт спросил бы согласие на удаление того, чего
# нет. NLB, VPC и compute на отсутствующий id отвечают 404; 403 вместо 404
# известен только у Artifact Registry и Certificate Manager. Здесь он лишь
# предупреждение, так как сервис может быть недоступен проекту.
h=$(openssl rand -hex 16)
nf="${h:0:8}-${h:8:4}-4${h:13:3}-8${h:17:3}-${h:20:12}"
for t in lb_delete tg_delete vpc_delete snat_delete; do
	run "$t" timeout 120 evo tools call "$t" --arg id="$nf" --json
	gone=$(j -r 'select(type == "object" and .status == "already_deleted" and .existed == false) | .status' "$tmp/out") || gone=
	# Итог — delete_absent_verdict.sh (проверен на образцах): FAIL — только
	# дефект evo; отказ платформы — warn «не покрыто», 5xx — и ::warning.
	v=$("$here/delete_absent_verdict.sh" "$rc" "$reason" "$gone")
	case $v in
	ok\ *) ok "$t <нет такого> → already_deleted" "${v#ok }" ;;
	warn\ *)
		warn "$t <нет такого> → already_deleted" "${v#warn }"
		echo "::warning title=readonly: не покрыто::$t <нет такого>: ${v#warn }" ;;
	*) bad "$t <нет такого> → already_deleted" "${v#FAIL }" ;;
	esac
done

echo "== MCP по stdio"
init='{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"cloud-e2e","version":"1"}}}'
notify_init='{"jsonrpc":"2.0","method":"notifications/initialized"}'
list_req='{"jsonrpc":"2.0","id":2,"method":"tools/list"}'
if ! printf '%s\n' "$init" "$notify_init" "$list_req" \
	'{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"vm_list","arguments":{}}}' \
	'{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"release_floating_ip","arguments":{"id":"00000000-0000-4000-8000-000000000000"}}}' |
	timeout 120 evo mcp >"$tmp/stdio" 2>/dev/null; then
	bad "stdio" "сеанс не завершён"
fi
initialize_ok() { mcp_result 1 | j -e '.serverInfo.name == "evo" and .protocolVersion == "2025-06-18"' >/dev/null; }
if initialize_ok <"$tmp/stdio"; then ok "stdio: initialize"; else bad "stdio: initialize"; fi
if same_tools "$tmp" <"$tmp/stdio"; then ok "stdio: tools/list"; else bad "stdio: tools/list" "расхождение с CLI"; fi
if vm_list_ok 3 <"$tmp/stdio"; then ok "stdio: vm_list"; else bad "stdio: vm_list"; fi
if mcp_tool_result 4 <"$tmp/stdio" | j -e '.isError == false and .body.existed == false and .body.status == "already_deleted"' >/dev/null; then
	ok "stdio: release_floating_ip <нет такого>" "already_deleted, existed false"
else
	bad "stdio: release_floating_ip <нет такого>"
fi

if printf '%s\n' "$init" "$notify_init" "$list_req" \
	'{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"k8s_kubeconfig","arguments":{"cluster_id":"00000000-0000-4000-8000-000000000000"}}}' |
	timeout 30 evo mcp --read-only >"$tmp/readonly" 2>/dev/null &&
	initialize_ok <"$tmp/readonly" && readonly_list_ok "$tmp" <"$tmp/readonly" &&
	mcp_tool_result 3 <"$tmp/readonly" | j -e '.isError and .body.reason == "USAGE" and (.body.error | contains("--read-only"))' >/dev/null; then
	ok "stdio: tools/list --read-only"
else
	bad "stdio: tools/list --read-only"
fi
if intent_smoke "$tmp/intent"; then
	ok "intent close" "отказ в неинтерактивном режиме"
else
	bad "intent close" "команда недоступна, код отказа или квитанция изменились"
fi

echo "== MCP по HTTP"
# С токеном короче 32 символов сервер не стартует на сетевом адресе
# (CONFIG_INVALID, код 2), а на loopback стартует с предупреждением.
# short — тестовая строка.
short='short-ci-token'
set +e
MCP_BEARER_TOKEN=$short timeout 10 evo mcp --http 0.0.0.0:18082 --allow-project "$PROJECT" >/dev/null 2>"$tmp/http-short.log"
rc=$?
set -e
if [ "$rc" = 2 ] && ! curl -fs --connect-timeout 2 --max-time 3 -o /dev/null http://127.0.0.1:18082/healthz; then
	ok "http: короткий токен на 0.0.0.0" "не стартует, код 2"
else
	bad "http: короткий токен на 0.0.0.0" "код $rc (ждём 2; 124 — сервер слушал до тайм-аута)"
fi
MCP_BEARER_TOKEN=$short evo mcp --http 127.0.0.1:18083 --allow-project "$PROJECT" 2>"$tmp/http-loop.log" &
loop_pid=$!
for _ in $(seq 1 20); do
	curl -fs --connect-timeout 2 --max-time 3 -o /dev/null http://127.0.0.1:18083/healthz && break
	sleep 0.5
done
if curl -fs --connect-timeout 2 --max-time 3 -o /dev/null http://127.0.0.1:18083/healthz && grep -q 'shorter than 32\|короче 32' "$tmp/http-loop.log"; then
	ok "http: короткий токен на loopback" "старт с предупреждением"
else
	bad "http: короткий токен на loopback" "сервер не поднялся или нет предупреждения"
fi
kill "$loop_pid" 2>/dev/null || true
wait "$loop_pid" 2>/dev/null || true

token=$(openssl rand -hex 32)
MCP_BEARER_TOKEN=$token evo mcp --http 127.0.0.1:18080 --allow-project "$PROJECT" 2>"$tmp/http-a.log" &
MCP_BEARER_TOKEN=$token evo mcp --read-only --http 127.0.0.1:18081 --allow-project 00000000-0000-4000-8000-000000000000 2>"$tmp/http-b.log" &
for _ in $(seq 1 20); do
	curl -fs --connect-timeout 2 --max-time 3 -o /dev/null http://127.0.0.1:18080/healthz && curl -fs --connect-timeout 2 --max-time 3 -o /dev/null http://127.0.0.1:18081/healthz && break
	sleep 0.5
done

# http PORT TOKEN BODY [SESSION] — тело ответа (JSON или SSE) → JSON в stdout,
# код HTTP в $tmp/code, Mcp-Session-Id в $tmp/session.
http() {
	local args=(-s --connect-timeout 5 --max-time 120 -D "$tmp/headers" -o "$tmp/body" -w '%{http_code}'
		-H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream')
	[ -z "$2" ] || args+=(-H "Authorization: Bearer $2")
	[ -z "${4:-}" ] || args+=(-H "Mcp-Session-Id: $4")
	if ! curl "${args[@]}" -d "$3" "http://127.0.0.1:$1/mcp" >"$tmp/code"; then
		echo 000 >"$tmp/code"
		return 1
	fi
	awk 'tolower($1)=="mcp-session-id:"{print $2}' "$tmp/headers" | tr -d '\r' >"$tmp/session"
	if grep -q '^data: ' "$tmp/body"; then sed -n 's/^data: //p' "$tmp/body"; else cat "$tmp/body"; fi
}
call() {
	local req
	req=$(jq -cn --arg name "$3" --argjson args "$4" '{jsonrpc:"2.0",id:9,method:"tools/call",params:{name:$name,arguments:$args}}') &&
		http "$1" "$token" "$req" "$2" >"$tmp/r" && [ "$(cat "$tmp/code")" = 200 ] &&
		mcp_tool_result 9 <"$tmp/r" >"$tmp/call" &&
		j -c '.body' "$tmp/call" >"$tmp/tool-body"
}

# Встроенные группы шлюза недоступны по HTTP, в том числе с --read-only.
# Оба признака берём из тех же манифестов, что и при сборке CLI.
# Перечисляем каталоги: шаблон */manifest.json скрыл бы пропажу одного файла.
manifests=()
for pack in "$here"/../../internal/gateway/packs/*/; do
	manifests+=("${pack}manifest.json")
done
if ! jq -ces --argjson count "${#manifests[@]}" '
	map({group, prefix}) | select(length == $count and length > 0 and
	all(.[]; (.group | type == "string" and length > 0) and (.prefix | type == "string" and length > 0)))' \
	"${manifests[@]}" >"$tmp/packs" 2>/dev/null; then
	bad "http: встроенные группы" "не удалось прочитать манифесты"
	exit 1
fi
http_list() {
	http "$1" "$token" "$list_req" "$2" >"$tmp/r" &&
		[ "$(cat "$tmp/code")" = 200 ] &&
		mcp_result 2 <"$tmp/r" | jq -ce --slurpfile packs "$tmp/packs" '.tools | arrays |
			select(all(.[].name; . as $name |
				all($packs[0][].prefix; . as $prefix | $name | startswith($prefix) | not)))' >"$tmp/http-tools" 2>/dev/null
}

http 18080 "" "$init" >/dev/null
if [ "$(cat "$tmp/code")" = 401 ]; then ok "http: без токена → 401" ""; else bad "http: без токена → 401" "код $(cat "$tmp/code")"; fi
http 18080 "wrong-$token" "$init" >/dev/null
if [ "$(cat "$tmp/code")" = 401 ]; then ok "http: чужой токен → 401" ""; else bad "http: чужой токен → 401" "код $(cat "$tmp/code")"; fi

http 18080 "$token" "$init" >"$tmp/r"
sa=$(cat "$tmp/session")
if [ "$(cat "$tmp/code")" = 200 ] && initialize_ok <"$tmp/r" && [ -n "$sa" ]; then ok "http: initialize" "сессия выдана"; else bad "http: initialize" "код $(cat "$tmp/code")"; fi
http 18080 "$token" "$notify_init" "$sa" >/dev/null
# Сверяем и число, и полный набор имён с доступной по HTTP частью реестра CLI.
if http_list 18080 "$sa" && tool_names <"$tmp/http-tools" |
	jq -e --slurpfile cli "$tmp/cli" --slurpfile packs "$tmp/packs" '
		($cli[0] | map(select(.group | IN($packs[0][].group) | not) | .name) | sort) as $expected |
		length == ($expected | length) and . == $expected' >/dev/null 2>&1; then
	ok "http: tools/list"
else
	bad "http: tools/list"
fi

if call 18080 "$sa" vm_list '{}' && j -e '.isError == false' "$tmp/call" >/dev/null &&
	answer_valid vm_list <"$tmp/tool-body"; then
	cp "$tmp/tool-body" "$tmp/vms"
	ok "http: vm_list в разрешённом проекте"
else
	bad "http: vm_list в разрешённом проекте"
fi

# Свой ресурс по id на сервере с --allow-project. Перед вызовом
# сервер читает ресурс и сравнивает его проект (поле project_id или
# projectId ответа API) со списком флага. Имена полей взяты из
# спецификаций; если живой ответ их не содержит, *_get своего ресурса
# получит отказ («names no project») — здесь, а не у пользователя. Берётся
# первый ресурс из *_list проекта; пустой список — skip: между прогонами
# тестовый проект пуст, и проект ресурса проверяют живые прогоны сразу
# после создания (bound-check.sh). Печатаются только
# имена инструментов и reason, ни одного id.
owned() {
	if call 18080 "$sa" "$1" "$2" && j -e '.isError == false' "$tmp/call" >/dev/null &&
		answer_valid "$1" <"$tmp/tool-body"; then
		ok "http: $1 своего ресурса" "проект ресурса разрешён"
	else
		bad "http: $1 своего ресурса"
	fi
}
listed() {
	rid=
	if ! call 18080 "$sa" "$1" "$2"; then
		bad "http: $1" "некорректный ответ MCP"
		return 1
	fi
	if j -e '.isError' "$tmp/call" >/dev/null; then
		warn "http: $1" "ошибка инструмента"
		return 1
	fi
	if ! answer_valid "$1" <"$tmp/tool-body" || ! rid=$(firstid "$3" <"$tmp/tool-body"); then
		bad "http: $1" "некорректный список"
		return 1
	fi
	if [ -z "$rid" ]; then
		skip "http: $1" "ресурсов нет"
		return 1
	fi
}
# История доступна в сборках с vm_history. Берём ВМ из уже проверенного
# ответа этого проекта, затем проверяем метку tasks в фактической истории.
if j -e 'index("vm_history") != null' "$tmp/names" >/dev/null && [ -f "$tmp/vms" ]; then
	if ! vm=$(firstid vms <"$tmp/vms"); then
		bad "http: vm_history" "некорректный список ВМ"
	elif [ -n "$vm" ]; then
		owned vm_history "$(jq -cn --arg id "$vm" '{vm_id:$id}')"
	else
		skip "http: vm_history" "в проекте нет ВМ"
	fi
fi
for pair in pg_list:clusters:pg_get:id k8s_list:clusters:k8s_get:cluster_id vpc_list:vpcs:vpc_get:id cert_list:certificates:cert_get:id lb_list:load_balancers:lb_get:id tg_list:target_groups:tg_get:id; do
	IFS=: read -r list rows get arg <<<"$pair"
	if listed "$list" '{}' "$rows"; then owned "$get" "$(jq -cn --arg arg "$arg" --arg id "$rid" '{($arg):$id}')"; fi
done
if listed image_list '{"type":"private"}' images || listed image_list '{}' images; then
	owned image_get "$(jq -cn --arg id "$rid" '{image_id:$id}')"
fi
if listed dns_zones '{}' zones; then
	zone=$rid
	vis=$(firstid zones visibility <"$tmp/tool-body") || vis=
	case $vis in
	public | private)
		owned dns_zone_get "$(jq -cn --arg id "$zone" --arg type "$vis" '{id:$id,type:$type}')"
		if listed dns_records "$(jq -cn --arg id "$zone" --arg type "$vis" '{zone_id:$id,type:$type}')" records; then
			owned dns_record_get "$(jq -cn --arg id "$rid" --arg type "$vis" '{record_id:$id,type:$type}')"
		fi ;;
	*) bad "http: dns_zones" "неизвестный тип зоны" ;;
	esac
fi

if call 18080 "$sa" k8s_kubeconfig '{"cluster_id":"00000000-0000-4000-8000-000000000000"}' &&
	j -e '.isError and (.body.error | contains("allow-secret-export"))' "$tmp/call" >/dev/null; then
	ok "http: k8s_kubeconfig отключён"
else
	bad "http: k8s_kubeconfig отключён" "ответ без отказа по --allow-secret-export"
fi
if call 18080 "$sa" k8s_kubectl '{"cluster_id":"00000000-0000-4000-8000-000000000000","args":"get secret x --template={{.data}}"}' &&
	j -e '.isError and (.body.error | contains("disabled over HTTP"))' "$tmp/call" >/dev/null; then
	ok "http: kubectl get secret --template отклонён" "политикой HTTP"
else
	bad "http: kubectl get secret --template отклонён" "нет отказа политики"
fi

http 18081 "$token" "$init" >"$tmp/r"
sb=$(cat "$tmp/session")
if ! initialize_ok <"$tmp/r" || [ -z "$sb" ]; then bad "http: initialize --read-only"; fi
http 18081 "$token" "$notify_init" "$sb" >/dev/null
if http_list 18081 "$sb" && readonly_list_ok "$tmp" <"$tmp/r"; then ok "http: tools/list --read-only"; else bad "http: tools/list --read-only"; fi
if call 18081 "$sb" vm_list '{}' && j -e '.isError and .body.reason == "CONFIG_INVALID"' "$tmp/call" >/dev/null; then
	ok "http: --allow-project чужого проекта" "vm_list отклонён"
else
	bad "http: --allow-project чужого проекта"
fi

# Журнал сервера: одна строка на вызов, аргументы — никогда.
if grep -q 'cluster_id\|{{.data}}' "$tmp/http-a.log"; then bad "http: журнал без аргументов" "аргументы в stderr сервера"; else ok "http: журнал без аргументов" "строк: $(wc -l <"$tmp/http-a.log" | tr -d ' ')"; fi

# Форма ответа monitoring и audit (response_shape.sh). Не FAIL:
# сменившаяся форма — поведение платформы, строка реестра расхождений, а
# не дефект evo. Нужны KEY_ID и SECRET шага.
# shellcheck source-path=SCRIPTDIR source=response_shape.sh
. "$(dirname "$0")/response_shape.sh"
iam=
if [ -n "${KEY_ID:-}" ] && [ -n "${SECRET:-}" ]; then
	iam=$(jq -n --arg k "$KEY_ID" --arg s "$SECRET" '{keyId:$k, secret:$s}' |
		curl -fsS --connect-timeout 10 --max-time 30 -X POST https://iam.api.cloud.ru/api/v1/auth/token -H 'Content-Type: application/json' --data-binary @- 2>/dev/null |
		j -ers 'select(length == 1) | .[0] | (.access_token // .accessToken) | strings |
			select(length > 0 and (test("[^!-~]") | not))') || iam=
fi
if [ -n "$iam" ]; then
	if [ "${GITHUB_ACTIONS:-}" = true ]; then
		# Токен однострочный. Экранируем % для команды раннера.
		printf '::add-mask::%s\n' "${iam//%/%25}"
	fi
	for svc in monitoring audit; do
		case "$svc" in
		monitoring) url="https://monitoring.api.cloud.ru/v1/$PROJECT/export_metrics" ;;
		audit) url="https://audit.api.cloud.ru/events/list/$PROJECT" ;;
		esac
		IFS=$'\t' read -r verdict details < <(response_shape "$url" "$iam")
		if [ "$verdict" = ok ]; then ok "форма ответа: $svc" "$details"; else warn "форма ответа: $svc" "$details"; fi
	done
else
	skip "форма ответа: monitoring, audit" "нет KEY_ID и SECRET шага или токена IAM"
fi

exit "$failed"

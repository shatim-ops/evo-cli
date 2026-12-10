#!/usr/bin/env bash
# Контракты живого шага на синтетических ответах CLI и MCP.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d /tmp/qa-readonly.XXXXXXXX)
trap 'rm -rf "$tmp"' EXIT
export TMPDIR="$tmp"
# shellcheck source-path=SCRIPTDIR source=cloud_readonly_contracts.sh
. "$here/cloud_readonly_contracts.sh"
# shellcheck source-path=SCRIPTDIR source=mcp_stdio.sh
. "$here/mcp_stdio.sh"
# shellcheck source-path=SCRIPTDIR source=fake_evo.sh
. "$here/fake_evo.sh"
j() { jq "$@" 2>/dev/null; }
fail() { echo "FAIL: $1"; exit 1; }
rpc() { jq -cn --argjson result "$1" '{jsonrpc:"2.0",id:2,result:$result}'; }

tool_names <<<'[{"name":"b"},{"name":"a"}]' >"$tmp/names"
rpc '{"tools":[{"name":"a"},{"name":"b"}]}' | same_tools "$tmp" || fail 'перестановка имён'
for invalid in '' '{}' '[]' '[{"name":"a"},{"name":"a"}]' '[] []'; do
	if tool_names <<<"$invalid" >/dev/null; then fail 'некорректный реестр CLI'; fi
done
for invalid in '' '{"jsonrpc":"2.0","id":2,"error":{}}' \
	"$(rpc '{"tools":[{"name":"a"},{"name":"c"}]}')" "$(rpc '{"tools":[{"name":"a"},{"name":"a"}]}')"; do
	if same_tools "$tmp" <<<"$invalid"; then fail 'ложный паритет MCP'; fi
done
collection='{"other":[{"id":"wrong"}],"records":[{"id":"right"}],"_untrusted":["other","records"]}'
[ "$(firstid records <<<"$collection")" = right ] || fail 'id из другого массива'
for invalid in '' '{}' '{"records":null}' '{"records":[{"name":"missing"}]}'; do
	if firstid records <<<"$invalid"; then fail 'некорректная коллекция'; fi
done
[ -z "$(firstid records <<<'{"records":[]}')" ] || fail 'пустая коллекция'
for invalid in '' '[]' '{}' '{"vms":[]}' '{"vms":[],"_untrusted":"vms"}' '{"vms":[],"warnings":[],"_untrusted":["vms"]}'; do
	if answer_valid vm_list <<<"$invalid"; then fail 'некорректный ответ vm_list'; fi
done
answer_valid vm_list <<<'{"vms":[],"warnings":[],"_untrusted":["vms","warnings"]}' || fail 'помеченные поля'
answer_valid list_interfaces <<<'{"interfaces":[],"_untrusted":["interfaces"]}' || fail 'интерфейсы'
answer_valid vm_history <<<'{"source":"Compute Tasks","partial":false,"count":0,"tasks":[],"_untrusted":["tasks"]}' || fail 'задачи'

ro='[{"name":"vm_list","annotations":{"readOnlyHint":true}},{"name":"stack_status","annotations":{}},{"name":"k8s_kubeconfig","annotations":{}}]'
rpc "$(jq -cn --argjson tools "$ro" '{tools:$tools}')" | readonly_list_ok "$tmp" || fail 'каталог --read-only'
for name in secret_value cert_private_key; do
	if rpc "$(jq -cn --argjson tools "$ro" --arg name "$name" '{tools: ($tools + [{name:$name}])}')" | readonly_list_ok "$tmp"; then fail 'секрет в каталоге --read-only'; fi
done

export PATH="$tmp/bin:$PATH" FAKE_DIR="$tmp/fake"
fake_evo_install "$tmp/bin"
fake_evo_run intent <<'SH'
#!/usr/bin/env bash
if [ "${3:-}" = --help ]; then echo 'evo intent close <id>'; exit 0; fi
printf '%s\n' "$*" >>"$FAKE_DIR/close-calls"
exit "${FAKE_CLOSE_RC:-3}"
SH
case "$(uname -s)" in MINGW* | MSYS* | CYGWIN*) export FAKE_CLOSE_RC=2 ;; esac
intent_smoke "$tmp/intent" || fail 'обязательный отказ intent close'
[ "$(wc -l <"$FAKE_DIR/close-calls" | tr -d ' ')" = 4 ] || fail 'не все режимы intent close'
if FAKE_CLOSE_RC=0 intent_smoke "$tmp/false-green"; then fail 'ложный успех intent close'; fi

# Пустой stdout при коде 0. Проба должна завершиться до любых сетевых
# вызовов и сохранить только класс ошибки в stdout, stderr и summary.
fake_evo_run whoami <<'SH'
#!/usr/bin/env bash
echo 'PRIVATE_MARKER' >&2
exit 0
SH
KEY_ID='' SECRET='' PROJECT=fixture GITHUB_STEP_SUMMARY="$tmp/summary" \
	bash "$here/cloud-readonly.sh" >"$tmp/log" 2>&1 && fail 'пустой реестр прошёл'
grep -q 'whoami.*FAIL.*некорректный ответ JSON' "$tmp/log" || fail 'пустой stdout принят'
grep -q 'tools list.*FAIL.*некорректный реестр' "$tmp/log" || fail 'пустой реестр пропущен'
if grep -q PRIVATE_MARKER "$tmp/log" "$tmp/summary"; then fail 'текст ошибки опубликован'; fi
# Даже ошибочная декларация всех четырёх как чтений без аргументов
# не должна отправить ни одного такого вызова в общем цикле.
fake_evo_answer '' 0 0 '[{"name":"secret_value","mutating":false},{"name":"cert_private_key","mutating":false},{"name":"k8s_kubeconfig","mutating":false},{"name":"stack_status","mutating":false}]'
n=1
for t in secret_value cert_private_key k8s_kubeconfig stack_status; do
	fake_evo_answer '' "$n" 0 "$(jq -cn --arg t "$t" '{name:$t,inputSchema:{}}')"
	n=$((n + 1))
done
printf '#!/bin/sh\nexit 1\n' >"$tmp/bin/curl"
printf '#!/bin/sh\nexit 0\n' >"$tmp/bin/sleep"
chmod +x "$tmp/bin/curl" "$tmp/bin/sleep"
KEY_ID='' SECRET='' PROJECT=fixture GITHUB_STEP_SUMMARY="$tmp/summary" \
	bash "$here/cloud-readonly.sh" >"$tmp/log" 2>&1 && fail 'неполный реестр прошёл'
grep -q 'tools call vm_list.*FAIL' "$tmp/log" || fail 'обход реестра пропущен'
if grep -Eq '^(secret_value|cert_private_key|k8s_kubeconfig|stack_status) yes=' "$FAKE_DIR/evo-calls"; then
	fail 'запрещённое чтение попало в общий цикл'
fi
echo 'cloud_readonly: ok'

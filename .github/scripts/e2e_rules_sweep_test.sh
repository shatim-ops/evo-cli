#!/usr/bin/env bash
# Проверка e2e_rules_sweep.sh (job ci) на фейках evo и curl: правило «evo:»
# порта e2e снимается, только если группа отвечает has_interfaces: false;
# true, ответ не 200, поля нет или оно не boolean — правило остаётся
# (отказ в безопасную сторону); идущий прогон e2e — ничего; правило с
# меткой evo снимается, только если ВМ метки нет в проекте.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
mkdir "$dir/bin"
# shellcheck source-path=SCRIPTDIR source=fake_evo.sh
. "$here/fake_evo.sh"
fake_evo_install "$dir/bin"
# Уборка по префиксу спрашивает живые запуски cloud-e2e (e2e_live_runs.sh):
# заглушка gh — их нет; своя проверка — e2e_live_runs_test.sh.
printf '#!/bin/sh\n' >"$dir/bin/gh"
chmod +x "$dir/bin/gh"
export GITHUB_REPOSITORY=o/r E2E_LIVE_TTL=0
cat > "$dir/bin/curl" <<'FAKE'
#!/usr/bin/env bash
# The https:// argument is the URL; -o FILE takes the body, -w the code.
out=/dev/stdout url= method=GET
# --data-binary @- reads the body from stdin, as curl does: otherwise the
# writer of the pipe (jq) meets a closed pipe under pipefail (CI of #260).
while [ $# -gt 0 ]; do case $1 in -o) out=$2; shift ;; -X) method=$2; shift ;; @-) cat >/dev/null ;; https://*) url=$1 ;; esac; shift; done
echo "$method $url" >> "$FAKE_DIR/calls"
case "$url" in
  */auth/token) printf '{"access_token":"tok"}' ;;
  */rules/*)
    printf '%s' "${DELETE_CODE:-204}"
    list="$FAKE_DIR/list_security_groups.0.json"
    if [ -n "${AFTER_DELETE_JSON:-}" ]; then
      printf '%s\n' "$AFTER_DELETE_JSON" >"$list"
    elif [[ ${DELETE_CODE:-204} == 2?? && ${KEEP_RULE:-} != true ]]; then
      jq --arg id "${url##*/}" '.security_groups[].rules |= map(select(.id != $id))' "$list" >"$list.new" && mv "$list.new" "$list"
    fi
    ;;
  */security-groups/sg-free) printf '{"id":"sg-free","has_interfaces":false}' > "$out"; printf 200 ;;
  */security-groups/sg-used) printf '{"id":"sg-used","has_interfaces":true}' > "$out"; printf 200 ;;
  */security-groups/sg-err) printf '{"message":"boom"}' > "$out"; printf 500 ;;
  */security-groups/sg-renamed) printf '{"id":"sg-renamed","interfaces_present":false}' > "$out"; printf 200 ;;
  */security-groups/sg-string) printf '{"id":"sg-string","has_interfaces":"false"}' > "$out"; printf 200 ;;
esac
FAKE
chmod +x "$dir/bin/curl"
export FAKE_DIR=$dir PATH="$dir/bin:$PATH" KEY_ID=k SECRET=s PROJECT=p RUNNER_TEMP=$dir
export GITHUB_RUN_NUMBER=7 GITHUB_RUN_ATTEMPT=1
# Локальная запись deploy для одной ВМ. Пара group/rule берётся из
# opened_rules состояния, до чтения списка групп для sweep.
record() {
	jq -n --argjson rules "$1" '{deployments:[{project_id:"p",vm_name:"evo-e2e-app-r7a1",
		vm_id:"vm-gone",opened_rules:[$rules[] | {security_group_id:.[0],id:.[1],port:(.[2]+"/tcp")}]}]}' |
		"$here/e2e_rules_sweep.sh" record
}
record '[["sg-free","r-free","80"],["sg-used","r-orphan","80"],["sg-err","r-app","21741"],["sg-free","r","80"]]'
# Ответ vm_list — в каждом случае ниже.
# Группы с правилом «evo:» порта e2e: sg-free (без интерфейсов), sg-used
# (с интерфейсами), sg-err (группа не читается), sg-renamed (ответ без
# has_interfaces), sg-string (has_interfaces строкой). У sg-free ещё правило
# пользователя без «evo:» — его не трогаем никогда.
fake_evo_answer list_security_groups 0 0 '{"security_groups":[
 {"id":"sg-free","rules":[{"id":"r-free","direction":"ingress","port_range":"80:80","description":"evo: deploy"},
                          {"id":"r-user","direction":"ingress","port_range":"8080:8080","description":"web"}]},
 {"id":"sg-used","rules":[{"id":"r-used","direction":"ingress","port_range":"80:80","description":"evo: deploy"}]},
 {"id":"sg-err","rules":[{"id":"r-err","direction":"ingress","port_range":"8080:8080","description":"evo: deploy"}]},
 {"id":"sg-renamed","rules":[{"id":"r-ren","direction":"ingress","port_range":"8081:8081","description":"evo: deploy"}]},
 {"id":"sg-string","rules":[{"id":"r-str","direction":"ingress","port_range":"8082:8082","description":"evo: deploy"}]}]}'
fail=0
want() { if [ "$2" != "$3" ]; then printf 'FAIL %s\n  got:  %s\n  want: %s\n' "$1" "$2" "$3"; fail=1; fi; }

fake_evo_answer vm_list 0 0 '{"vms":[{"name":"my-app","id":"my-vm"}]}'
: > "$dir/calls"
rc=0
"$here/e2e_rules_sweep.sh" > "$dir/out" || rc=$?
want "непроверенные группы" "$rc" 2
want "снято только правило группы без ВМ" "$(grep '^DELETE' "$dir/calls" | sed 's|.*/security-groups/||')" "sg-free/rules/r-free"
want "оставлено правил" "$(grep -c 'оставлено' "$dir/out")" 4

fake_evo_answer vm_list 0 0 '{"vms":[{"name":"evo-e2e-app","id":"my-vm"}]}'
: > "$dir/calls"
set +e
"$here/e2e_rules_sweep.sh" > "$dir/out" 2>&1; rc=$?
set -e
want "идущий прогон e2e — код 1" "$rc" 1
want "идущий прогон e2e — ни одного запроса" "$(cat "$dir/calls")" ""

# Правило-сирота (решение владельца 05.11, вариант А): метка evo с id ВМ
# («evo: port N (vm <id>)»), а такой ВМ в проекте нет, — снимается и в
# группе с интерфейсами (sg-used), строкой «снято правило-сирота порта N».
# ВМ метки есть — правило остаётся, даже в группе без интерфейсов: его
# закроет удаление той ВМ (P6). Правило без метки — прежнее правило.
fake_evo_answer list_security_groups 0 0 '{"security_groups":[
 {"id":"sg-used","rules":[{"id":"r-orphan","direction":"ingress","port_range":"80:80","description":"evo: port 80 (vm vm-gone)"},
                          {"id":"r-live","direction":"ingress","port_range":"8080:8080","description":"evo: port 8080 (vm vm-here)"},
                          {"id":"r-old","direction":"ingress","port_range":"8081:8081","description":"evo: deploy"}]},
 {"id":"sg-free","rules":[{"id":"r-live2","direction":"ingress","port_range":"8082:8082","description":"evo: port 8082 (vm vm-here)"}]},
 {"id":"sg-err","rules":[{"id":"r-app","direction":"ingress","port_range":"21741:21741","description":"evo: port 21741 (vm vm-gone)"},
                         {"id":"r-wide","direction":"ingress","port_range":"21741:21749","description":"evo: port 21741 (vm vm-gone)"},
                         {"id":"r-span","direction":"ingress","port_range":"20000:29999","description":"evo: port 20000 (vm vm-gone)"},
                         {"id":"r-high","direction":"ingress","port_range":"31741:31741","description":"evo: port 31741 (vm vm-gone)"}]}]}'
fake_evo_answer vm_list 0 0 '{"vms":[{"id":"vm-here","name":"my-app"}]}'
: > "$dir/calls"
"$here/e2e_rules_sweep.sh" > "$dir/out"
# Порт приложения deploy e2e (20000–29999) — тоже порт e2e: его сирота
# снимается; диапазон и порт вне 20000–29999 — не порты e2e, не трогаются.
want "снята только сирота" "$(grep '^DELETE' "$dir/calls" | sed 's|.*/security-groups/||')" "$(printf 'sg-used/rules/r-orphan\nsg-err/rules/r-app')"
want "строка о сироте" "$(grep -c 'снято правило-сирота порта 80' "$dir/out")" 1
want "правила ВМ, которая есть, и без метки — оставлены" "$(grep -c 'оставлено' "$dir/out")" 3
want "правило ВМ, которая есть, в группе без интерфейсов — оставлено" "$(grep -c '^правило 8082:8082: ВМ метки есть — оставлено' "$dir/out")" 1

# Список ВМ не прочитан или без поля vms — ни одно правило не снимается:
# ВМ метки могла быть в непрочитанной части (решение владельца — снимать
# сироту, только когда список ВМ прочитан).
for bad in 'vm_list 1 {"error":{"reason":"API_ERROR","message":"boom"}}' 'vm_list 0 {"items":[]}'; do
	read -r tool code body <<<"$bad"
	fake_evo_answer "$tool" 0 "$code" "$body"
	: > "$dir/calls"
	set +e
	"$here/e2e_rules_sweep.sh" > "$dir/out" 2>&1; rc=$?
	set -e
	want "список ВМ не прочитан ($code) — код не 0" "$([ "$rc" != 0 ] && echo yes)" yes
	want "список ВМ не прочитан ($code) — ни одного DELETE" "$(grep -c '^DELETE' "$dir/calls")" 0
done

fake_evo_answer vm_list 0 0 '{"vms":[]}'
one_rule='{"security_groups":[{"id":"sg-free","rules":[{"id":"r","direction":"ingress","port_range":"80:80","description":"evo: deploy"}]}]}'
fake_evo_answer list_security_groups 0 0 "$one_rule"
rc=0
GITHUB_RUN_ATTEMPT=2 "$here/e2e_rules_sweep.sh" >"$dir/out" || rc=$?
want "новый раннер без квитанции" "$rc" 2
want "новый раннер: удалений" "$(grep -c '^DELETE' "$dir/calls")" 0
rc=0
PROJECT=other "$here/e2e_rules_sweep.sh" >"$dir/out" || rc=$?
want "квитанция из другого проекта" "$rc" 2
want "чужой проект: удалений" "$(grep -c '^DELETE' "$dir/calls")" 0
for code in 403 409 500; do
	rc=0
	DELETE_CODE=$code "$here/e2e_rules_sweep.sh" > "$dir/out" || rc=$?
	want "отказ DELETE $code" "$rc" 1
	grep -q remaining "$dir/out" || { echo "FAIL: нет remaining при отказе"; fail=1; }
done
rc=0
KEEP_RULE=true "$here/e2e_rules_sweep.sh" > "$dir/out" || rc=$?
want "видимое правило после 204" "$rc" 1
# Правило исчезло из группы независимо от исхода нашего DELETE.
empty_group='{"security_groups":[{"id":"sg-free","rules":[]}]}'
for code in 403 409 500; do
	fake_evo_answer list_security_groups 0 0 "$one_rule"
	rc=0
	DELETE_CODE=$code AFTER_DELETE_JSON=$empty_group "$here/e2e_rules_sweep.sh" >"$dir/out" || rc=$?
	want "правило исчезло после HTTP $code" "$(cat "$dir/list_security_groups.0.json")" "$empty_group"
	want "код уборки при отказе HTTP $code и исчезнувшем правиле" "$rc" 1
	grep -Fq "cleanup=remaining: DELETE http=$code" "$dir/out" || { echo "FAIL: потерян отказ HTTP $code"; fail=1; }
	if grep -Fq 'cleanup=clean' "$dir/out"; then echo "FAIL: clean после HTTP $code"; fail=1; fi
done
for bad in '{}' 'null' '{"security_groups":[],"total":2}' '{"security_groups":[],"partial":true}' '{"security_groups":[{"id":"sg-free","rules":null}]}'; do
	rc=0
	fake_evo_answer list_security_groups 0 0 "$one_rule"
	AFTER_DELETE_JSON=$bad "$here/e2e_rules_sweep.sh" > "$dir/out" || rc=$?
	want "нет списка после DELETE" "$rc" 2
	grep -q unknown "$dir/out" || { echo "FAIL: нет unknown после DELETE"; fail=1; }
done

# У выбранного правила сменилось описание, пока перечитывали группу.
# Списки успешны, но право на снятие этого правила более не подтверждено.
: > "$dir/calls"
fake_evo_answer list_security_groups 0 0 "$one_rule"
fake_evo_answer list_security_groups 1 0 "$(jq '.security_groups[0].rules[0].description="web"' <<<"$one_rule")"
echo 0 > "$dir/.n.list_security_groups"
rc=0
"$here/e2e_rules_sweep.sh" >"$dir/out" || rc=$?
want "изменилась принадлежность" "$rc" 2
want "изменившееся правило" "$(grep -c '^DELETE' "$dir/calls")" 0

# Страховочный шаг своего deploy видит только точные ID квитанции.
echo 0 > "$dir/.n.list_security_groups"
: > "$dir/calls"
fake_evo_answer list_security_groups 0 0 "$one_rule"
fake_evo_answer list_security_groups 1 0 "$one_rule"
fake_evo_answer list_security_groups 2 0 '{"security_groups":[{"id":"sg-free","rules":[]}]}'
"$here/e2e_rules_sweep.sh" own >"$dir/out"
want "страховочная уборка deploy" "$(grep -c '^DELETE' "$dir/calls")" 1
grep -q 'cleanup=clean' "$dir/out" || { echo "FAIL: нет clean страховочной уборки"; fail=1; }
# Правила из своей квитанции остаются остатком, когда занята группа
# или живёт ВМ из метки. DELETE в обоих случаях не допускается.
record '[["sg-used","r","80"]]'
for label in 'evo: deploy' 'evo: port 80 (vm vm-gone)'; do
	fake_evo_answer vm_list 0 0 '{"vms":[{"id":"vm-gone","name":"test-vm"}]}'
	current=$(jq --arg label "$label" '.security_groups[0] |= (.id="sg-used" | .rules[0].description=$label)' <<<"$one_rule")
	fake_evo_answer list_security_groups 2 0 "$current"
	echo 2 >"$dir/.n.list_security_groups"
	: >"$dir/calls"
	rc=0
	"$here/e2e_rules_sweep.sh" own >"$dir/out" || rc=$?
	want "своё занятое правило" "$rc" 1
	want "занятое правило оставлено" "$(grep -c '^DELETE' "$dir/calls")" 0
	grep -q 'cleanup=remaining' "$dir/out" || { echo "FAIL: нет remaining для своего правила"; fail=1; }
done
[ "$fail" = 0 ] && echo "e2e_rules_sweep: ok"
exit "$fail"

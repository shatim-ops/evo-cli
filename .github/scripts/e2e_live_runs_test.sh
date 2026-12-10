#!/usr/bin/env bash
# Проверка e2e_live_runs.sh (job ci) на заглушке gh: выражение называет
# ресурсы незавершённых запусков cloud-e2e и только их; список запусков не
# прочитан — код 1 и пустой вывод (уборка ничего не удаляет). Затем скрипты
# уборки на поддельном evo: dbaas-delete.sh по префиксу и
# e2e_rules_sweep.sh не трогают ресурсы живого запуска.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin"
# Заглушка gh api: номера запусков состояния из $RUNS/<состояние>; файла
# FAIL — сбой чтения. Каждый вызов — строка в $RUNS/calls.
cat >"$tmp/bin/gh" <<'GH'
#!/usr/bin/env bash
for a in "$@"; do case $a in repos/*) url=$a ;; esac; done
echo "$url" >>"$RUNS/calls"
[ ! -e "$RUNS/FAIL" ] || { echo "HTTP 502" >&2; exit 1; }
case "$url" in repos/o/r/actions/workflows/cloud-e2e.yml/runs\?status=*) ;; *) echo "заглушка gh: $url" >&2; exit 1 ;; esac
s=${url#*status=}
cat "$RUNS/${s%%&*}" 2>/dev/null || true
GH
chmod +x "$tmp/bin/gh"
# shellcheck source-path=SCRIPTDIR source=fake_evo.sh
. "$here/fake_evo.sh"
fake_evo_install "$tmp/bin"
export PATH="$tmp/bin:$PATH" GITHUB_REPOSITORY=o/r GH_TOKEN=t E2E_LIVE_TTL=0 SWEEP_PAUSE=0 PROJECT=p GITHUB_RUN_NUMBER=7 GITHUB_RUN_ATTEMPT=1
fail=0
n=0
# world — новый мир: свой RUNNER_TEMP (кэш списка) и свои запуски.
world() {
	n=$((n + 1))
	export RUNS="$tmp/w$n" RUNNER_TEMP="$tmp/w$n" FAKE_DIR="$tmp/w$n"
	mkdir "$RUNS"
}
want() { if [ "$2" != "$3" ]; then printf 'FAIL %s\n  got:  %s\n  want: %s\n' "$1" "$2" "$3"; fail=1; fi; }

# Запуск 185 идёт, 186 ждёт одобрения, 12 — в очереди.
world
echo 185 >"$RUNS/in_progress"
echo 186 >"$RUNS/waiting"
echo 12 >"$RUNS/queued"
names=$(printf '%s\n' \
	"a	evo-e2e-pg-r185a1" \
	"b	evo-e2e-disk-r186a2-vm" \
	"c	fip-evo-e2e-r12a1" \
	"d	evo-e2e-secrets-r185a1/db" \
	"e	evo-e2e-dns-r185a1.test." \
	"f	evo-e2e-pg-r18a1" \
	"g	evo-e2e-pg-r1855a1" \
	"h	evo-e2e-kafka" \
	"i	evo-e2e-disk-r184a1-vm" \
	"j	evo-e2e-net-r1a1-b")
got=$(printf '%s\n' "$names" | "$here/e2e_live_runs.sh" drop | cut -f1 | tr '\n' ' ')
want "остаются только ресурсы завершённых запусков и имена без номера" "$got" "f g h i j "
want "каждое состояние, кроме completed, прочитано" "$(sed 's/.*status=//; s/&.*//' "$RUNS/calls" | sort | tr '\n' ' ')" "in_progress pending queued requested waiting "

# Незавершённых запусков нет: выражение не пусто и ничего не называет.
world
re=$("$here/e2e_live_runs.sh")
want "выражение без живых запусков" "$re" '(^|-)r(0)a[0-9]+([^0-9]|$)|(^|-)g20(-|$)'
got=$(printf 'a\tevo-e2e-pg-r185a1\n' | "$here/e2e_live_runs.sh" drop | cut -f1)
want "без живых запусков остаток виден" "$got" a

# Ресурсы пробы цены Г-20 (слово g20 в имени) переживают свой запуск: без
# слова g20 во входе probes уборка их не видит, со словом — это остатки.
# Похожее имя (g200, mg20x) — обычный остаток.
names='a\tevo-e2e-ops-r184a1-g20\nb\tfip-evo-e2e-ops-r184a1-g20\nc\tevo-e2e-ops-r184a1-g20-boot\nd\tevo-e2e-ops-r184a1-g200\ne\tevo-e2e-ops-r184a1-g10\n'
# shellcheck disable=SC2059 # строки с \t и \n — формат
got=$(printf "$names" | "$here/e2e_live_runs.sh" drop | cut -f1 | tr '\n' ' ')
want "проба цены без слова g20: её ресурсы не тронуты" "$got" "d e "
# shellcheck disable=SC2059
got=$(printf "$names" | PROBES="nodes g20" "$here/e2e_live_runs.sh" drop | cut -f1 | tr '\n' ' ')
want "проба цены со словом g20: её ресурсы — остатки" "$got" "a b c d e "
want "со словом g20 выражение — только запуски" "$(PROBES=g20 "$here/e2e_live_runs.sh")" '(^|-)r(0)a[0-9]+([^0-9]|$)'
# keep — уборка области в конце своего запуска: список запусков не нужен
# (gh не вызывается), ресурсы пробы цены не трогает и со словом g20.
calls=$(wc -l <"$RUNS/calls")
# shellcheck disable=SC2059
got=$(printf "$names" | PROBES=g20 "$here/e2e_live_runs.sh" keep | cut -f1 | tr '\n' ' ')
want "keep: ресурсы пробы цены не тронуты" "$got" "d e "
want "keep: список запусков не читается" "$(wc -l <"$RUNS/calls")" "$calls"

# overdue — срок исключения (заключение «Риска» 136, К1): ВМ пробы цены
# старше 72 часов или без времени создания — код 1 (уборка красная), моложе
# — код 0 и строка о ней; ВМ с другим именем срок не касается.
vm() { printf '{"name":"%s","state":"stopped","created_time":"%s"}' "$1" "$(date -u -d "$2" +%Y-%m-%dT%H:%M:%SZ)"; }
rc=0
out=$(printf '{"vms":[%s,%s]}' "$(vm evo-e2e-ops-r5a1-g20 '-30 hours')" "$(vm evo-e2e-ops-r5a1-g10 '-300 hours')" | "$here/e2e_live_runs.sh" overdue 2>&1) || rc=$?
want "overdue: ВМ пробы цены моложе срока — код" "$rc" 0
case "$out" in *"evo-e2e-ops-r5a1-g20"*"30 ч"*) ;; *) echo "FAIL: overdue не назвал ВМ и возраст: $out"; fail=1 ;; esac
case "$out" in *g10*) echo "FAIL: overdue назвал ВМ не пробы цены: $out"; fail=1 ;; esac
rc=0
out=$(printf '{"vms":[%s]}' "$(vm evo-e2e-ops-r5a1-g20 '-73 hours')" | "$here/e2e_live_runs.sh" overdue 2>&1) || rc=$?
want "overdue: ВМ пробы цены старше срока — код" "$rc" 1
case "$out" in *"::error::"*"cleanup_only"*"g20"*) ;; *) echo "FAIL: overdue не назвал путь: $out"; fail=1 ;; esac
rc=0
out=$(printf '{"vms":[{"name":"evo-e2e-ops-r5a1-g20","state":"stopped"}]}' | "$here/e2e_live_runs.sh" overdue 2>&1) || rc=$?
want "overdue: времени создания нет — код" "$rc" 1
rc=0
out=$(printf 'мусор' | "$here/e2e_live_runs.sh" overdue 2>&1) || rc=$?
want "overdue: список ВМ не прочитан — код" "$rc" 1
rc=0
out=$(: | "$here/e2e_live_runs.sh" overdue 2>&1) || rc=$?
want "overdue: пустой ввод — не «ВМ нет», код" "$rc" 1
rc=0
out=$(printf '{"error":{"reason":"API_ERROR"}}' | "$here/e2e_live_runs.sh" overdue 2>&1) || rc=$?
want "overdue: ответ без vms — код" "$rc" 1
rc=0
out=$(printf '{"vms":[]}' | "$here/e2e_live_runs.sh" overdue 2>&1) || rc=$?
want "overdue: ВМ пробы цены нет — код" "$rc" 0

# others — сколько незавершённых запусков, кроме своего (сама уборка тоже
# идёт): общие для всех прогонов правило и маршрут тестовой сети уборка
# снимает, только когда других нет.
world
echo 185 >"$RUNS/in_progress"
want "others: чужой живой запуск" "$("$here/e2e_live_runs.sh" others)" 1
want "others: жив только свой запуск" "$(GITHUB_RUN_NUMBER=185 "$here/e2e_live_runs.sh" others)" 0

# Список не прочитан: код 1, вывода нет — и у фильтра тоже.
world
touch "$RUNS/FAIL"
if out=$("$here/e2e_live_runs.sh" 2>/dev/null); then echo "FAIL: сбой gh — код 0"; fail=1; fi
want "сбой gh: вывода нет" "${out:-}" ""
if out=$(printf 'a\tevo-e2e-pg-r1a1\n' | "$here/e2e_live_runs.sh" drop 2>/dev/null); then echo "FAIL: сбой gh у фильтра — код 0"; fail=1; fi
want "сбой gh у фильтра: ни одной строки" "${out:-}" ""

if out=$("$here/e2e_live_runs.sh" others 2>/dev/null); then echo "FAIL: сбой gh у others — код 0"; fail=1; fi
want "сбой gh у others: вывода нет" "${out:-}" ""

# В списке не номер — тоже отказ.
world
echo "185 x" >"$RUNS/in_progress"
if "$here/e2e_live_runs.sh" >/dev/null 2>&1; then echo "FAIL: не номер в списке — код 0"; fail=1; fi

# Кэш: второй вызов в пределах E2E_LIVE_TTL не идёт в gh.
world
echo 185 >"$RUNS/in_progress"
E2E_LIVE_TTL=600 "$here/e2e_live_runs.sh" >/dev/null
calls=$(wc -l <"$RUNS/calls")
E2E_LIVE_TTL=600 "$here/e2e_live_runs.sh" >/dev/null
want "кэш списка" "$(wc -l <"$RUNS/calls")" "$calls"

printf 'damaged\n' >"$RUNNER_TEMP/e2e-live-runs"
if E2E_LIVE_TTL=600 "$here/e2e_live_runs.sh" >"$tmp/out" 2>/dev/null; then
	echo 'FAIL: принят повреждённый кэш живых запусков'; fail=1
fi
[ ! -s "$tmp/out" ] || { echo 'FAIL: повреждённый кэш попал в фильтр'; fail=1; }

# dbaas-delete.sh по префиксу: кластер живого запуска 185 не удаляется и не
# считается остатком, кластер завершённого 184 удаляется.
world
echo 185 >"$RUNS/in_progress"
fake_evo_answer kafka_list 0 0 '{"clusters":[{"id":"a","name":"evo-e2e-kafka-r185a1","status":"RUNNING"},{"id":"b","name":"evo-e2e-kafka-r184a1","status":"RUNNING"}]}'
fake_evo_answer kafka_list 1 0 '{"clusters":[{"id":"a","name":"evo-e2e-kafka-r185a1","status":"RUNNING"},{"id":"b","name":"evo-e2e-kafka-r184a1","status":"RUNNING"}]}'
fake_evo_answer kafka_list 2 0 '{"clusters":[{"id":"a","name":"evo-e2e-kafka-r185a1","status":"RUNNING"},{"id":"b","name":"evo-e2e-kafka-r184a1","status":"ERASED"}]}'
fake_evo_answer kafka_delete.yes 0 0 '{"status":"deleting","id":"b"}'
fake_evo_answer kafka_delete 0 0 '{"status":"already_deleted","existed":false,"cluster_id":"b"}'
rc=0
DBAAS_POLL=0 "$here/dbaas-delete.sh" kafka 'evo-e2e-*' >"$tmp/out" 2>&1 || rc=$?
want "dbaas-delete по префиксу рядом с живым запуском: код" "$rc" 0
want "dbaas-delete по префиксу: одно удаление" "$(grep -c 'kafka_delete yes=1' "$FAKE_DIR/evo-calls")" 1

# Список запусков не прочитан — по префиксу не удаляется ничего, код не 0.
world
touch "$RUNS/FAIL"
fake_evo_answer kafka_list 0 0 '{"clusters":[{"id":"b","name":"evo-e2e-kafka-r184a1","status":"RUNNING"}]}'
fake_evo_answer kafka_delete.yes 0 0 '{"status":"deleting","id":"b"}'
rc=0
DBAAS_POLL=0 "$here/dbaas-delete.sh" kafka 'evo-e2e-*' >"$tmp/out" 2>&1 || rc=$?
[ "$rc" != 0 ] || { echo "FAIL: живые запуски неизвестны, а dbaas-delete по префиксу — код 0"; fail=1; }
if grep -q 'kafka_delete' "$FAKE_DIR/evo-calls" 2>/dev/null; then echo "FAIL: живые запуски неизвестны, а удаление было"; fail=1; fi

# Свой кластер job удаляет по точному имени без списка запусков: gh не нужен.
world
touch "$RUNS/FAIL"
fake_evo_answer kafka_list 0 0 '{"clusters":[{"id":"a","name":"evo-e2e-kafka-r185a1","status":"RUNNING"}]}'
fake_evo_answer kafka_list 1 0 '{"clusters":[]}'
fake_evo_answer kafka_delete.yes 0 0 '{"status":"deleting","id":"a"}'
fake_evo_answer kafka_delete 0 0 '{"status":"already_deleted","existed":false,"cluster_id":"a"}'
rc=0
GITHUB_RUN_NUMBER=185 GITHUB_RUN_ATTEMPT=1 DBAAS_POLL=0 "$here/dbaas-delete.sh" kafka evo-e2e-kafka-r185a1 >"$tmp/out" 2>&1 || rc=$?
want "точное имя: код" "$rc" 0
[ ! -e "$RUNS/calls" ] || { echo "FAIL: точное имя, а список запусков читался"; fail=1; }

# cloud-live.sh sweep evo-e2e- (job cleanup): бакет живого запуска 185 не
# удаляется и не считается остатком, бакет завершённого 184 удаляется.
world
echo 185 >"$RUNS/in_progress"
fake_evo_answer s3_buckets 0 0 '{"buckets":[{"name":"evo-e2e-s3-r185a1-aa"},{"name":"evo-e2e-s3-r184a1-bb"}]}'
fake_evo_answer s3_buckets 1 0 '{"buckets":[{"name":"evo-e2e-s3-r185a1-aa"},{"name":"evo-e2e-s3-r184a1-bb"}]}'
fake_evo_answer s3_buckets 2 0 '{"buckets":[{"name":"evo-e2e-s3-r185a1-aa"}]}'
fake_evo_answer s3_ls 0 0 '{"objects":[]}'
fake_evo_answer s3_bucket_delete 0 0 '{"status":"deleted"}'
# При работающем net прогоне уборка бакетов не должна даже искать правила
# или маршруты. Записываем также прямые вызовы API, не пропуская их в сеть.
# shellcheck disable=SC2329 # вызывается из проверяемого скрипта через export -f
curl() { echo "$*" >>"$RUNS/http"; return 1; }
export -f curl
rc=0
PROJECT='test' KEY_ID=test SECRET=test "$here/cloud-live.sh" sweep evo-e2e- s3 >"$tmp/out" 2>&1 || rc=$?
unset -f curl
want "sweep evo-e2e- рядом с живым запуском: код" "$rc" 0
if [ -e "$RUNS/http" ] || grep -Eq '^(list_security_groups|vpc_list|vpc_routes|vpc_route_delete|sg_delete|sg_rule_delete|close_ports) ' "$FAKE_DIR/evo-calls"; then
	echo "FAIL: уборка бакета обратилась к сетевым ресурсам"; fail=1
fi
want "sweep evo-e2e-: одно удаление бакета" "$(grep -c 's3_bucket_delete yes=1' "$FAKE_DIR/evo-calls")" 1
if grep -q 'r185a1' "$tmp/out"; then echo "FAIL: бакет живого запуска назван в уборке"; sed 's/^/  | /' "$tmp/out"; fail=1; fi

# Пока список бакетов перечитывался, прежний прогон перезапустился.
# Даже свежий кэш начальной выборки не разрешает удаление.
world
cat >"$FAKE_DIR/s3_buckets.0.json" <<'JSON'
{"buckets":[{"name":"evo-e2e-s3-r184a1-bb"}]}
JSON
# shellcheck disable=SC2329 # экспортируется для вызова дочерним процессом
evo() {
	if [[ " $* " == *' s3_buckets '* && -e $FAKE_DIR/.n.s3_buckets ]]; then
		echo 184 >"$RUNS/in_progress"
	fi
	command evo "$@"
}
export -f evo
rc=0
E2E_LIVE_TTL=600 PROJECT='test' "$here/cloud-live.sh" sweep evo-e2e- s3 >"$tmp/out" 2>&1 || rc=$?
unset -f evo
want "повтор запущен между списком и удалением: код" "$rc" 0
if grep -q 's3_bucket_delete' "$FAKE_DIR/evo-calls"; then echo 'FAIL: живая попытка удалена'; fail=1; fi

# У вида два кандидата. Ошибка повторного чтения первого останавливает
# удаления этого вида, даже если следующий ответ снова выглядит исправным.
world
buckets='{"buckets":[{"name":"evo-e2e-s3-r184a1-aa"},{"name":"evo-e2e-s3-r184a1-bb"}]}'
fake_evo_answer s3_buckets 0 0 "$buckets"
fake_evo_answer s3_buckets 1 0 '{}'
fake_evo_answer s3_buckets 2 0 "$buckets"
fake_evo_answer s3_ls 0 0 '{"objects":[]}'
fake_evo_answer s3_bucket_delete 0 5 '{"error":{"reason":"API_ERROR"}}'
rc=0
SWEEP_WAIT=0 "$here/cloud-live.sh" sweep evo-e2e- s3 >"$tmp/out" 2>&1 || rc=$?
want 'утерян повторный список' "$rc" 1
grep -Fxq 's3: unknown' "$tmp/out" || { echo 'FAIL: потерян первый unknown'; fail=1; }
if grep -q '^s3_bucket_delete ' "$FAKE_DIR/evo-calls"; then echo 'FAIL: после неизвестного списка отправлен DELETE'; fail=1; fi

# Префикс сам по себе не доказывает попытку, совпадение имён в другом
# проекте исключает удаление. Ошибка схемы также не означает пустой список.
for payload in '{}' 'null' '{"buckets":[{}]}' '{"buckets":[{"name":"evo-e2e-unowned"}]}' \
	'{"buckets":[{"name":"evo-e2e-s3-r184a1-bb","project_id":"another"}]}'; do
	world
	fake_evo_answer s3_buckets 0 0 "$payload"
	rc=0
	PROJECT='test' "$here/cloud-live.sh" sweep evo-e2e- s3 >"$tmp/out" 2>&1 || rc=$?
	want 'неизвестный владелец или неполный список' "$rc" 1
	grep -q 's3: unknown' "$tmp/out" || { echo 'FAIL: нет unknown'; fail=1; }
	if grep -q 's3_bucket_delete' "$FAKE_DIR/evo-calls"; then echo 'FAIL: удалён неизвестный бакет'; fail=1; fi
done

# Известный переход остаётся видим в итоговом списке. Двусмысленные
# поля не дают отправить удаление ни при первом чтении, ни при проверке.
availability() {
	local kind=$1 expected=$2 fields=$3 name list field change rc=0
	world
	for pair in vm_list:vms list_floating_ips:floating_ips disk_list:disks image_list:images; do
		fake_evo_answer "${pair%:*}" 0 0 "$(jq -nc --arg k "${pair#*:}" '{($k):[]}')"
	done
	case $kind in
	fip) name=fip-evo-e2e-disk-r7a1-ip list=list_floating_ips field=floating_ips change=release_floating_ip ;;
	disk) name=evo-e2e-disk-r7a1-data list=disk_list field=disks change=disk_delete ;;
	esac
	fake_evo_answer "$list" 0 0 "$(jq -nc --arg k "$field" --arg n "$name" --argjson row "$fields" '{($k):[($row + {id:"resource",name:$n})]}')"
	if [[ $expected == clean ]]; then
		fake_evo_answer "$list" 1 0 "$(jq -nc --arg k "$field" '{($k):[]}')"
		fake_evo_answer "$change" 0 0 '{"status":"deleted"}'
	fi
	RUN=r7a1 SWEEP_WAIT=0 "$here/cloud-live.sh" sweep evo-e2e-disk-r7a1 disk >"$tmp/out" 2>&1 || rc=$?
	if [[ $expected == clean ]]; then
		want "удаление свободного ресурса $kind" "$rc" 0
		want "запрошено одно удаление $kind" "$(grep -c "^$change yes=1" "$FAKE_DIR/evo-calls" || true)" 1
	else
		want "неподтверждённое удаление $kind" "$rc" 1
		if grep -q "^$change " "$FAKE_DIR/evo-calls"; then echo "FAIL: отправлено удаление $kind"; fail=1; fi
	fi
	grep -Fxq "$kind: $expected" "$tmp/out" || { echo "FAIL: уборка $kind не дала $expected"; fail=1; }
}
availability fip unknown '{"available":true,"state":"error_deleting"}'
availability fip unknown '{"available":true,"state":"available","nat_gateway":true}'
availability fip unknown '{"available":false,"state":"?"}'
availability fip remaining '{"available":false,"state":"detaching"}'
# Старый API возвращает пустое состояние, свободный адрес уже определил evo.
availability fip clean '{"available":true,"state":"","nat_gateway":false}'
availability disk unknown '{"state":"available","attached_to":["vm"]}'
availability disk unknown '{"state":"available","attached_to":false}'
availability disk unknown '{"attached_to":[]}'
availability disk unknown '{"state":"unrecognized"}'
availability disk remaining '{"state":"detaching","attached_to":[]}'
availability disk remaining '{"state":"in_use","attached_to":["vm"]}'
# При пустом vms инструмент опускает attached_to.
availability disk clean '{"state":"available"}'

# Пропажа объекта после отказа DELETE не доказывает принятие нашего запроса.
world
fake_evo_answer s3_buckets 0 0 '{"buckets":[{"name":"evo-e2e-s3-r185a1-aa"}]}'
fake_evo_answer s3_buckets 1 0 '{"buckets":[]}'
fake_evo_answer s3_ls 0 0 '{"bucket":"evo-e2e-s3-r185a1-aa","count":0,"objects":null}'
fake_evo_answer s3_bucket_delete 0 5 '{"error":{"reason":"API_ERROR"}}'
rc=0
GITHUB_RUN_NUMBER=185 RUN=r185a1 "$here/cloud-live.sh" sweep evo-e2e-s3-r185a1 s3 >"$tmp/out" 2>&1 || rc=$?
want 'отказ удаления и последующее исчезновение: код' "$rc" 1
grep -q 's3: remaining' "$tmp/out" || { echo 'FAIL: отказ удаления не учтён'; fail=1; }
if grep -q 's3: clean' "$tmp/out"; then echo 'FAIL: отказ удаления записан как clean'; fail=1; fi

# Страховка области — sweep своего префикса с номером прогона: свой бакет
# удаляется, хотя запуск жив, и список запусков не читается.
world
touch "$RUNS/FAIL"
fake_evo_answer s3_buckets 0 0 '{"buckets":[{"name":"evo-e2e-s3-r185a1-aa"}]}'
fake_evo_answer s3_buckets 1 0 '{"buckets":[]}'
fake_evo_answer s3_ls 0 0 '{"objects":[]}'
fake_evo_answer s3_bucket_delete 0 0 '{"status":"deleted"}'
rc=0
PROJECT='test' GITHUB_RUN_NUMBER=185 RUN=r185a1 "$here/cloud-live.sh" sweep evo-e2e-s3-r185a1 s3 >"$tmp/out" 2>&1 || rc=$?
want "страховка области: код" "$rc" 0
want "страховка области: свой бакет удалён" "$(grep -c 's3_bucket_delete yes=1' "$FAKE_DIR/evo-calls")" 1
[ ! -e "$RUNS/calls" ] || { echo "FAIL: страховка области читала список запусков"; fail=1; }

# Список запусков не прочитан — sweep evo-e2e- ничего не удаляет, код не 0.
world
touch "$RUNS/FAIL"
fake_evo_answer s3_buckets 0 0 '{"buckets":[{"name":"evo-e2e-s3-r184a1-bb"}]}'
fake_evo_answer s3_bucket_delete 0 0 '{"status":"deleted"}'
rc=0
timeout 20 "$here/cloud-live.sh" sweep evo-e2e- s3 >"$tmp/out" 2>&1 || rc=$?
[ "$rc" != 0 ] || { echo "FAIL: живые запуски неизвестны, а sweep evo-e2e- — код 0"; fail=1; }
if grep -q 's3_bucket_delete' "$FAKE_DIR/evo-calls"; then echo "FAIL: живые запуски неизвестны, а бакет удалён"; fail=1; fi

# e2e_rules_sweep.sh: ВМ только живого запуска — правила не тронуты, код 0;
# ВМ завершённого запуска — как раньше, код 1.
world
echo 185 >"$RUNS/in_progress"
fake_evo_answer vm_list 0 0 '{"vms":[{"id":"v","name":"evo-e2e-r185a1"}]}'
rc=0
KEY_ID=k SECRET=s PROJECT=p "$here/e2e_rules_sweep.sh" >"$tmp/out" 2>&1 || rc=$?
want "правила рядом с живым запуском: код" "$rc" 0
if grep -q 'list_security_groups' "$FAKE_DIR/evo-calls"; then echo "FAIL: идёт запуск, а группы читались"; fail=1; fi
world
echo 185 >"$RUNS/in_progress"
fake_evo_answer vm_list 0 0 '{"vms":[{"id":"v","name":"evo-e2e-r184a1"}]}'
rc=0
KEY_ID=k SECRET=s PROJECT=p "$here/e2e_rules_sweep.sh" >"$tmp/out" 2>&1 || rc=$?
want "правила при ВМ завершённого запуска: код" "$rc" 1

[ "$fail" = 0 ] && echo "e2e_live_runs: ok"
exit "$fail"

#!/usr/bin/env bash
# Проверка e2e-preflight.sh (job ci) на поддельном evo: все причины провала —
# одним отчётом, а не первой; остатки прошлых прогонов и открытая зона без
# подсети, в которую прогон не идёт, — строками отчёта, не провалом; квота
# ресурса прогона исчерпана — провал, квота образов (CMP-16) — нет. Облака нет.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
# shellcheck source-path=SCRIPTDIR source=fake_evo.sh
. "$here/fake_evo.sh"
fake_evo_install "$work/bin"
fail=0

zones='{"zones":[{"id":"z1","name":"ru.AZ-1","enabled":true},{"id":"z2","name":"ru.AZ-2","enabled":true},{"id":"z3","name":"ru.AZ-3","enabled":false}]}'
subnets='{"subnets":[{"id":"s1","name":"Default_ru.AZ-1","availability_zone_id":"z1"},{"id":"s2","name":"Default_ru.AZ-2","availability_zone_id":"z2"}]}'
groups='{"security_groups":[{"id":"g1","name":"SSH-access_ru.AZ-1","availability_zone_id":"z1"},{"id":"g2","name":"SSH-access_ru.AZ-2","availability_zone_id":"z2"}]}'
none='{"clusters":[]}'
quotas='{"quota_usages":[{"resource":"compute.vm.count","limit":10,"usage":2},{"resource":"compute.image.custome","limit":2,"usage":2}]}'

# fresh ИМЯ — свой каталог ответов: всё в порядке, кроме того, что случай
# переложит после.
fresh() {
	export FAKE_DIR="$work/$1"
	mkdir -p "$FAKE_DIR"
	fake_evo_answer list_zones 0 0 "$zones"
	fake_evo_answer list_subnets 0 0 "$subnets"
	fake_evo_answer list_security_groups 0 0 "$groups"
	fake_evo_answer vm_list 0 0 '{"vms":[]}'
	for k in k8s pg kafka redis; do fake_evo_answer "${k}_list" 0 0 "$none"; done
	fake_evo_answer org_quotas 0 0 "$quotas"
}
# run ИМЯ КОД [ПЕРЕМЕННАЯ=ЗНАЧЕНИЕ …] — прогон с входами по умолчанию
# (зона ru.AZ-2, все дорогие джобы, основной e2e тоже, выключены) и заменами.
run() {
	local name=$1 want=$2 rc
	shift 2
	set +e
	env PATH="$work/bin:$PATH" RUN=r7a1 PROJECT=p ZONE=ru.AZ-2 K8S_ZONE= PG_ZONE= KAFKA_ZONE= REDIS_ZONE= \
		E2E_CORE=false OS_SMOKE=false K8S_SMOKE=false DBAAS_SMOKE=false DBAAS_SERVICES='pg kafka redis' REDIS_SA=false \
		GITHUB_STEP_SUMMARY="$FAKE_DIR/summary" RUNNER_TEMP="$FAKE_DIR" "$@" "$here/e2e-preflight.sh" >"$FAKE_DIR/out" 2>&1
	rc=$?
	set -e
	if [ "$rc" != "$want" ]; then
		printf 'FAIL %s: код %s, ждём %s\n' "$name" "$rc" "$want"
		sed 's/^/  | /' "$FAKE_DIR/out"
		fail=1
	fi
}
has() {
	grep -qF -- "$2" "$FAKE_DIR/out" || { printf 'FAIL %s: нет строки «%s»\n' "$1" "$2"; sed 's/^/  | /' "$FAKE_DIR/out"; fail=1; }
}
hasnt() {
	! grep -qF -- "$2" "$FAKE_DIR/out" || { printf 'FAIL %s: лишняя строка «%s»\n' "$1" "$2"; fail=1; }
}

# Всё в порядке: код 0, отчёт в summary; списки DBaaS не читаются, раз
# DBaaS не идёт; квота образов исчерпана — строка, не провал.
fresh ok
run ok 0
has ok "preflight: можно запускать"
has ok "квота другого ресурса исчерпана: 2 из 2"
grep -q 'pg_list' "$FAKE_DIR/evo-calls" && { echo "FAIL ok: прочитан pg_list без dbaas_smoke"; fail=1; }
[ -s "$FAKE_DIR/summary" ] || { echo "FAIL ok: отчёта в GITHUB_STEP_SUMMARY нет"; fail=1; }

# Три причины сразу: зона pg закрыта, в зоне kafka нет такой зоны, слово
# dbaas_services не из pg, kafka, redis. Код 1, все три в отчёте.
fresh many
run many 1 DBAAS_SMOKE=true PG_ZONE=ru.AZ-3 KAFKA_ZONE=ru.AZ-9 DBAAS_SERVICES='pg kafka postgres'
has many "dbaas_services: неизвестное значение"
has many "ru.AZ-3 (pg): зона закрыта"
has many "ru.AZ-9 (kafka): зоны нет"
has many "причин: 3"

# Пробы: неизвестное слово и проба dbaas-pg без него — провал, обе причины;
# p36, p41, p44 без DBaaS — не причина (причин ровно 2); известные слова
# при dbaas-pg — можно.
fresh probes
run probes 1 PROBES='p36 p41 p44 nodes p99'
has probes "probes: неизвестное значение — не access"
has probes "probes: «nodes» — проба джоба dbaas-pg"
has probes "причин: 2"
fresh probesok
run probesok 0 DBAAS_SMOKE=true DBAAS_SERVICES=pg DISK_SMOKE=true PROBES='access nodes p36 p41 p44 p45 dnslink shared cmp7 r3f1'
# shared — проба области disk: без disk_smoke отказ.
fresh shareddisk
run shareddisk 1 PROBES=shared
has shareddisk "probes: «shared» — проба области disk, а disk_smoke не включён"
# cmp7 — тоже проба области disk (CMP-7, 10.11).
fresh cmp7disk
run cmp7disk 1 PROBES=cmp7
has cmp7disk "probes: «cmp7» — проба области disk, а disk_smoke не включён"
# r3f1 — тоже проба области disk (R-59, 10.11).
fresh r3f1disk
run r3f1disk 1 PROBES=r3f1
has r3f1disk "probes: «r3f1» — проба области disk, а disk_smoke не включён"

# Пробы графика 1.9 (область ops): слова известны; g20 — только с g10 (ВМ
# пробы цены оставляет проба g10).
fresh opsprobes
run opsprobes 0 PROBES='g10 g11 g17 g17nonames g18 g20'
# g17nonames — только с g17: слово меняет ход её пробы.
fresh nonames
run nonames 1 PROBES='g11 g17nonames'
has nonames "probes: «g17nonames» — слово пробы g17"
# Г-16 с ожиданиями занимает почти весь предел job области: вместе с
# другой долгой пробой (g10, g18) в одном запуске не идёт.
fresh g16long
run g16long 1 PROBES='g16 g18'
has g16long "probes: «g16» идёт до 115 мин при пределе job 150 — запускайте её отдельно от g10 и g18"
# Живые запуски не складываются: пробы области ops — без основного e2e и
# без os_smoke (пик ВМ сверх расчёта квот); пробы других job — можно.
fresh stackcore
run stackcore 1 E2E_CORE=true PROBES='g10 console'
has stackcore "probes: «g10 console» — пробы области ops в одном запуске с основным e2e (e2e_core)"
fresh stackunset
run stackunset 1 E2E_CORE= PROBES=g11
has stackunset "в одном запуске с основным e2e (e2e_core)"
fresh stackos
run stackos 1 OS_SMOKE=true PROBES=g16
has stackos "probes: «g16» — пробы области ops в одном запуске с os_smoke"
hasnt stackos "e2e_core"
fresh stackk8s
run stackk8s 0 E2E_CORE=true K8S_SMOKE=true PROBES=g12
fresh stackalone
run stackalone 0 PROBES='g10 g20 console'
# Пробы изменения кластера — в job своего сервиса.
fresh dbchange
run dbchange 0 DBAAS_SMOKE=true DBAAS_SERVICES='pg kafka redis' PROBES='g13 g14 g15'
fresh pgrepeat
run pgrepeat 0 DBAAS_SMOKE=true DBAAS_SERVICES=pg PROBES='pgrepeat'
# pgrepeat и g13 — разными запусками: вывод по Г-13 не должен зависеть от
# исхода пробы повтора.
fresh pgrepeatg13
run pgrepeatg13 1 DBAAS_SMOKE=true DBAAS_SERVICES=pg PROBES='g13 pgrepeat'
has pgrepeatg13 "probes: «pgrepeat» и «g13» в одном запуске не идут"
# pgrepeat — проба job dbaas-pg: без него слово ничего не запускает.
fresh pgrepeatnopg
run pgrepeatnopg 1 DBAAS_SMOKE=true DBAAS_SERVICES=kafka PROBES='pgrepeat'
has pgrepeatnopg "probes: «pgrepeat» — проба джоба dbaas-pg"
# g13 и access в одном запуске — худший ход job dbaas-pg вплотную к его
# пределу: удаление кластера оборвалось бы по времени.
fresh g13access
run g13access 1 DBAAS_SMOKE=true DBAAS_SERVICES=pg PROBES='access g13'
has g13access "probes: «g13» и «access» в одном запуске не идут — худший ход job dbaas-pg вплотную к пределу 300 мин"
# g12 — проба job k8s-smoke: без него слово ничего не запускает; с
# подом из образа (SNAT зоны) худший ход job — вплотную к его пределу.
fresh g12
run g12 0 K8S_SMOKE=true PROBES=g12
fresh g12nok8s
run g12nok8s 1 PROBES=g12
has g12nok8s "probes: «g12» — проба джоба k8s-smoke, а он не идёт (k8s_smoke)"
fresh g12pod
run g12pod 1 K8S_SMOKE=true K8S_POD_CHART=true PROBES=g12
has g12pod "probes: «g12» и k8s_pod_chart в одном запуске не идут — худший ход job k8s-smoke вплотную к пределу 300 мин"
# Операции второго дня кодом evo (гейт rc.1, п. 7): opsevo — своя область
# job live, одна; не с основным e2e, os_smoke и пробами области ops (пик
# ВМ); k8sevo — в job k8s-smoke, отдельным от opsevo запуском и без g12
# (та же группа узлов).
fresh opsevo
run opsevo 0 PROBES=opsevo
fresh opsevocore
run opsevocore 1 E2E_CORE=true PROBES=opsevo
has opsevocore "probes: «opsevo» — область opsevo в одном запуске с основным e2e (e2e_core)"
fresh opsevoos
run opsevoos 1 OS_SMOKE=true PROBES=opsevo
has opsevoos "probes: «opsevo» — область opsevo в одном запуске с os_smoke"
fresh opsevoops
run opsevoops 1 PROBES='opsevo g11'
has opsevoops "probes: «opsevo» и «g11» — области opsevo и ops в одном запуске складывают пик ВМ"
fresh upgradeok
run upgradeok 0 K8S_SMOKE=true PROBES=k8supgrade
fresh upgradenok8s
run upgradenok8s 1 PROBES=k8supgrade
has upgradenok8s "k8s_smoke"
for other in g12 k8sevo; do
	fresh "upgrade-$other"
	run "upgrade-$other" 1 K8S_SMOKE=true PROBES="k8supgrade $other"
	has "upgrade-$other" "пробы меняют один кластер"
done
fresh upgradepod
run upgradepod 1 K8S_SMOKE=true K8S_POD_CHART=true PROBES=k8supgrade
has upgradepod "k8s_pod_chart"

fresh k8sevo
run k8sevo 0 K8S_SMOKE=true PROBES=k8sevo
fresh k8sevonok8s
run k8sevonok8s 1 PROBES=k8sevo
has k8sevonok8s "probes: «k8sevo» — область джоба k8s-smoke, а он не идёт (k8s_smoke)"
fresh k8sevog12
run k8sevog12 1 K8S_SMOKE=true PROBES='k8sevo g12'
has k8sevog12 "probes: «k8sevo» и «g12» в одном запуске не идут"
fresh k8sevoopsevo
run k8sevoopsevo 1 K8S_SMOKE=true PROBES='opsevo k8sevo'
has k8sevoopsevo "probes: «opsevo» и «k8sevo» — разными запусками"
fresh g14nokafka
run g14nokafka 1 DBAAS_SMOKE=true DBAAS_SERVICES=pg PROBES=g14
has g14nokafka "probes: «g14» — проба джоба dbaas-kafka, а он не идёт (dbaas_smoke и kafka в dbaas_services)"
fresh g15redissa
run g15redissa 1 REDIS_SA=true PROBES=g15
fresh g20alone
run g20alone 1 PROBES='g11 g20'
has g20alone "probes: «g20» — ВМ пробы цены оставляет проба g10, а её слова нет"

# Зона прогона без подсети и группы — провал; открытая зона ru.AZ-1 без
# них, куда прогон не идёт, — строка «перезапуск туда не выйдет».
fresh nosubnet
fake_evo_answer list_subnets 0 0 '{"subnets":[]}'
fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
run nosubnet 1
has nosubnet "ru.AZ-2 (e2e): нет подсети проекта"
has nosubnet "ru.AZ-2 (e2e): нет группы безопасности"
has nosubnet "ru.AZ-1: открыта, но нет подсети"

# Остатки прошлых прогонов — списком, не провал: ВМ в ошибке, кластер
# FAILED; чужое (audit-*) не считается.
fresh leftovers
fake_evo_answer vm_list 0 0 '{"vms":[{"id":"v","name":"evo-e2e-app","state":"error"},{"id":"w","name":"audit-vm","state":"error"}]}'
fake_evo_answer pg_list 0 0 '{"clusters":[{"id":"c","name":"evo-e2e-pg2","status":"FAILED"}]}'
run leftovers 0 DBAAS_SMOKE=true DBAAS_SERVICES=pg
has leftovers "ВМ: остаток в состоянии ошибки"
has leftovers "pg: остаток в состоянии ошибки"
hasnt leftovers "audit-vm"
# В отчёте скрыты имена; посторонняя ВМ также не должна попасть в счёт.
if [ "$(grep -Fc 'ВМ: остаток в состоянии ошибки' "$FAKE_DIR/summary")" != 1 ]; then
	echo "FAIL leftovers: ожидается ровно один остаток ВМ"
	fail=1
fi

# Имя этого прогона занято — провал.
fresh taken
fake_evo_answer vm_list 0 0 '{"vms":[{"id":"v","name":"evo-e2e-app-r7a1","state":"running"}]}'
run taken 1
has taken "ВМ: имя этого прогона занято"

# Квота ВМ исчерпана — провал; квоты не читаются (нет области
# организации) — строка, не провал.
fresh quota
fake_evo_answer org_quotas 0 0 '{"quota_usages":[{"resource":"compute.vm.count","limit":10,"usage":10}]}'
run quota 1
has quota "квота ресурса прогона исчерпана: 10 из 10"
fresh noquota
fake_evo_answer org_quotas 0 5 '{"error":{"code":5,"reason":"API_ERROR","message":"Forbidden","details":{"http_status":403,"access_denied":true}}}'
run noquota 0
has noquota "квоты не прочитаны"

# Список не читается — провал с названием списка, а не молчание.
fresh noread
fake_evo_answer list_zones 0 5 '{"error":{"code":5,"reason":"API_ERROR","message":"boom"}}'
run noread 1
has noread "list_zones не прочитан — проверку не провести: API_ERROR"

# Имя, исходная ошибка и посторонний текст из тела не попадают в лог,
# аннотацию или summary; отсутствие обязательного массива блокирует запуск.
fresh private
fake_evo_answer vm_list 0 0 '{"vms":[{"name":"evo-e2e-PRIVATE_MARKER-r7a1","state":"error"}]}'
fake_evo_answer list_subnets 0 5 '{"error":{"reason":"API_ERROR","message":"::notice::PRIVATE_MARKER"}}'
fake_evo_answer list_security_groups 0 0 '{"other":[]}'
run private 1
has private "ВМ: имя этого прогона занято"
has private "list_subnets не прочитан — проверку не провести: API_ERROR"
has private "list_security_groups не прочитан"
has private "причин: 3"
if grep -Fq PRIVATE_MARKER "$FAKE_DIR/out" "$FAKE_DIR/summary"; then
	echo "FAIL private: опубликован текст ответа"
	fail=1
fi

[ "$fail" = 0 ] && echo "e2e-preflight: ok"
exit "$fail"

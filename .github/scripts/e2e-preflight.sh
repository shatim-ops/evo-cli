#!/usr/bin/env bash
# Проверка до прогона cloud-e2e (джоб preflight): только чтение, за минуту,
# до любого создания. Провал — один отчёт со всеми причинами (как отказы до
# вопроса у evo), и джобы с ресурсами не стартуют. Ретро релиза 1.5, run 147
# и 148: имена занимали остатки прошлых прогонов, в ru.AZ-3 у проекта не
# было подсети и группы безопасности — джобы падали после одобрения и часов
# ожидания.
#
# Причины провала:
#   - вход неверен: зона не имя, слово dbaas_services не pg, kafka, redis;
#     слово probes не access, nodes, pgrepeat, p36, p41, p44, p45, dnslink, shared, cmp7, r3f1; access, nodes или
#     p45 без dbaas_smoke и pg (проба DBaaS не пойдёт);
#   - зона джоба не найдена или закрыта (enabled=false);
#   - в зоне джоба у проекта нет подсети или группы безопасности;
#   - пробы области ops в одном запуске с e2e_core или os_smoke — пик ВМ
#     складывается сверх расчёта квот;
#   - имя этого прогона (…-$RUN) уже занято ВМ или кластером;
#   - исчерпана квота ресурса прогона (ВМ, vCPU, RAM, адреса, диски);
#   - список, без которого не проверить, не прочитан.
# Строки отчёта, не провал: остатки прошлых прогонов evo-e2e-* (ВМ в ошибке,
# кластеры FAILED) — их убирает cleanup_only, а платформа — не всегда;
# открытая зона без подсети или группы, куда этот прогон не идёт (перезапуск
# туда не выйдет); квоты, которые не прочитаны или исчерпаны у других
# ресурсов (образы, CMP-16).
#
# Окружение — входы workflow: E2E_CORE (пусто — true, как у входа), ZONE, K8S_ZONE, PG_ZONE, KAFKA_ZONE,
# REDIS_ZONE (пусто — ZONE), OS_SMOKE, K8S_SMOKE, K8S_POD_CHART, DBAAS_SMOKE, DBAAS_SERVICES,
# REDIS_SA (true/false), PROBES (платные пробы плана cloud-e2e rc.1 1.6);
# RUN — суффикс прогона; PROJECT — для org_quotas.
# В публичный отчёт попадают классы ошибок и счётчики.
set -euo pipefail

reasons=()
notes=()
fail() { reasons+=("$1"); }
note() { notes+=("$1"); }
public_zone() {
	if [[ "$1" =~ ^ru\.AZ-[0-9]{1,2}$ ]]; then printf '%s' "$1"; else printf 'зона'; fi
}

# call ПЕРЕМЕННАЯ ИНСТРУМЕНТ КОЛЛЕКЦИЯ — проверяем именно список этого
# инструмента перед проверками ресурсов. Сбой чтения блокирует создание.
err=$(mktemp)
trap 'rm -f "$err"' EXIT
call() {
	local var=$1 tool=$2 collection=$3 out
	if out=$(evo tools call "$tool" --json 2>"$err") &&
		jq -es --arg k "$collection" 'length == 1 and (.[0][$k] | type == "array" and all(.[]; type == "object"))' <<<"$out" >/dev/null 2>&1; then
		printf -v "$var" '%s' "$out"
	else
		printf -v "$var" ''
		fail "$tool не прочитан — проверку не провести: $("$(dirname "$0")/evo_err.sh" "$err")"
	fi
}
# Джобы прогона и их зоны: «джоб зона».
plan=()
zone_of() { printf '%s' "${1:-$ZONE}"; }
plan+=("e2e $ZONE")
[ "${OS_SMOKE:-}" != true ] || plan+=("os-smoke $ZONE")
[ "${K8S_SMOKE:-}" != true ] || plan+=("k8s $(zone_of "${K8S_ZONE:-}")")
declare -A cluster_kinds=()
[ "${K8S_SMOKE:-}" != true ] || cluster_kinds[k8s]=1
if [ "${DBAAS_SMOKE:-}" = true ]; then
	[ -n "${DBAAS_SERVICES// /}" ] || fail "dbaas_services пуст, а dbaas_smoke включён: не пойдёт ни один джоб DBaaS"
	for s in ${DBAAS_SERVICES:-}; do
		case "$s" in
		pg) plan+=("pg $(zone_of "${PG_ZONE:-}")") ;;
		kafka) plan+=("kafka $(zone_of "${KAFKA_ZONE:-}")") ;;
		redis) plan+=("redis $(zone_of "${REDIS_ZONE:-}")") ;;
		*)
			fail "dbaas_services: неизвестное значение — не pg, kafka, redis; такой джоб не пойдёт"
			continue
			;;
		esac
		cluster_kinds[$s]=1
	done
fi
if [ "${REDIS_SA:-}" = true ]; then
	plan+=("redis-sa $(zone_of "${REDIS_ZONE:-}")")
	cluster_kinds[redis]=1
fi

# Пробы: слова известны; пробы DBaaS — при джобе dbaas-pg.
read -ra probe_words <<<"${PROBES:-}"
for w in ${probe_words[@]+"${probe_words[@]}"}; do
	case "$w" in
	p36 | p41 | p44 | dnslink) ;;
	# Пробы графика 1.9 — область ops (live-plan включает её по этим словам).
	g10 | g11 | g17 | g18 | console) ;;
	# g16 с ожиданиями и уборкой — до 115 мин при пределе job области 150:
	# с другой долгой пробой обрыв по времени оставил бы платные остатки.
	g16)
		[[ ! " ${PROBES:-} " =~ " g10 "|" g18 " ]] || fail "probes: «g16» идёт до 115 мин при пределе job 150 — запускайте её отдельно от g10 и g18"
		;;
	# Второй прогон Г-17 без шага tag_names (заключение «Риска» 183, У5):
	# слово меняет ход пробы g17 и без неё ничего не значит.
	g17nonames)
		[[ " ${PROBES:-} " == *" g17 "* ]] || fail "probes: «g17nonames» — слово пробы g17 (без шага tag_names), а её слова нет"
		;;
	# Проба цены: ВМ пробы g10 остаётся остановленной на сутки.
	g20)
		[[ " ${PROBES:-} " == *" g10 "* ]] || fail "probes: «g20» — ВМ пробы цены оставляет проба g10, а её слова нет"
		;;
	shared | cmp7 | r3f1)
		[ "${DISK_SMOKE:-}" = true ] || fail "probes: «$w» — проба области disk, а disk_smoke не включён"
		;;
	access | nodes | p45 | pgrepeat | g13)
		[ -n "${cluster_kinds[pg]:-}" ] || fail "probes: «$w» — проба джоба dbaas-pg, а он не идёт (dbaas_smoke и pg в dbaas_services)"
		# READY до 60 мин + access ~30 + g13 до 60 + удаление до 120 —
		# вплотную к пределу job 300 мин; без access запас 40+ мин.
		# Принятый повтор может оставить кластер не в READY: тогда изменение
		# кластера (g13) записало бы чужое следствие (заключение «Риска» 185).
		[[ "$w" != pgrepeat || " ${PROBES:-} " != *" g13 "* ]] || fail "probes: «pgrepeat» и «g13» в одном запуске не идут — принятый повтор создания может испортить прогон изменения кластера"
		[[ "$w" != g13 || " ${PROBES:-} " != *" access "* ]] || fail "probes: «g13» и «access» в одном запуске не идут — худший ход job dbaas-pg вплотную к пределу 300 мин"
		;;
	# Г-12 — в job k8s-smoke: создание до 40 мин + группа до 30 + проверки
	# job ~35 + проба до 90 + удаление до 30 — при пределе job 300 мин; под
	# из образа (k8s_pod_chart, SNAT до 10 мин и под до 25) снял бы запас.
	g12)
		[ "${K8S_SMOKE:-}" = true ] || fail "probes: «g12» — проба джоба k8s-smoke, а он не идёт (k8s_smoke)"
		[ "${K8S_POD_CHART:-}" != true ] || fail "probes: «g12» и k8s_pod_chart в одном запуске не идут — худший ход job k8s-smoke вплотную к пределу 300 мин"
		;;
	# Операции второго дня кодом evo (гейт rc.1, п. 7): своя область opsevo
	# в job live; часть Kubernetes — k8sevo в job k8s-smoke, отдельным
	# запуском. k8sevo меняет и удаляет ту же группу узлов, что и Г-12, и
	# вместе с ней не укладывается в предел job.
	opsevo)
		[[ " ${PROBES:-} " != *" k8sevo "* ]] || fail "probes: «opsevo» и «k8sevo» — разными запусками (строка плана 1.9: часть Kubernetes — отдельным запуском)"
		;;
	k8sevo)
		[ "${K8S_SMOKE:-}" = true ] || fail "probes: «k8sevo» — область джоба k8s-smoke, а он не идёт (k8s_smoke)"
		[[ " ${PROBES:-} " != *" g12 "* ]] || fail "probes: «k8sevo» и «g12» в одном запуске не идут — обе меняют и удаляют одну группу узлов"
		;;
	k8supgrade)
		[ "${K8S_SMOKE:-}" = true ] || fail "probes: «k8supgrade» требует k8s_smoke"
		[ "${K8S_POD_CHART:-}" != true ] || fail "probes: с k8s_pod_chart не останется резерва для уборки после k8supgrade"
		for other in "${probe_words[@]}"; do
			if [[ $other == g12 || $other == k8sevo ]]; then
				fail "probes: «k8supgrade» и «$other» несовместимы: пробы меняют один кластер"
			fi
		done
		;;
	g14)
		[ -n "${cluster_kinds[kafka]:-}" ] || fail "probes: «$w» — проба джоба dbaas-kafka, а он не идёт (dbaas_smoke и kafka в dbaas_services)"
		;;
	g15)
		[[ " ${DBAAS_SERVICES:-} " == *" redis "* && "${DBAAS_SMOKE:-}" == true ]] || fail "probes: «$w» — проба джоба dbaas-redis, а он не идёт (dbaas_smoke и redis в dbaas_services)"
		;;
	*) fail "probes: неизвестное значение — не access, nodes, pgrepeat, p36, p41, p44, p45, dnslink, shared, cmp7, r3f1, g10, g11, g12, g13, g14, g15, g16, g17, g17nonames, g18, g20, console, opsevo, k8sevo, k8supgrade" ;;
	esac
done

# Живые запуски не складываются (план 1.9, «Живые запуски не
# складываются», правило «релиза» к расчёту квот 12.11): квоты проекта e2e
# рассчитаны на «фон + один запуск», и пробы области ops вместе с основным
# e2e (e2e_core) или os_smoke удваивают пик ВМ. Проход кандидата, пробы и
# базы — разными запусками.
ops_words=() evo_words=()
for w in ${probe_words[@]+"${probe_words[@]}"}; do
	case "$w" in
	g10 | g11 | g16 | g17 | g18 | console) ops_words+=("$w") ;;
	opsevo) evo_words+=("$w") ;;
	esac
done
if [ ${#ops_words[@]} -gt 0 ]; then
	[ "${E2E_CORE:-true}" != true ] || fail "probes: «${ops_words[*]}» — пробы области ops в одном запуске с основным e2e (e2e_core) складывают пик ВМ: запустите пробы отдельно, с e2e_core: false"
	[ "${OS_SMOKE:-}" != true ] || fail "probes: «${ops_words[*]}» — пробы области ops в одном запуске с os_smoke складывают пик ВМ: os_smoke — с проходом кандидата, пробы — отдельным запуском"
fi
# Область opsevo — две ВМ, диски и копия: так же не складывается ни с
# основным e2e и os_smoke, ни с пробами области ops.
if [ ${#evo_words[@]} -gt 0 ]; then
	[ "${E2E_CORE:-true}" != true ] || fail "probes: «opsevo» — область opsevo в одном запуске с основным e2e (e2e_core) складывает пик ВМ: запустите её отдельно, с e2e_core: false"
	[ "${OS_SMOKE:-}" != true ] || fail "probes: «opsevo» — область opsevo в одном запуске с os_smoke складывает пик ВМ: запустите её отдельно"
	[ ${#ops_words[@]} = 0 ] || fail "probes: «opsevo» и «${ops_words[*]}» — области opsevo и ops в одном запуске складывают пик ВМ: запустите их разными запусками"
fi

# Зоны прогона: «зона» → «джоб, джоб».
declare -A jobs_in=()
for p in "${plan[@]}"; do
	j=${p%% *} z=${p#* }
	if ! [[ "$z" =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ ]]; then
		fail "зона джоба $j: неверное имя зоны"
		continue
	fi
	jobs_in[$z]="${jobs_in[$z]:+${jobs_in[$z]}, }$j"
done

call zones list_zones zones
call subnets list_subnets subnets
call groups list_security_groups security_groups
if [ -n "$zones" ] && [ -n "$subnets" ] && [ -n "$groups" ]; then
	# has ВИД ID_ЗОНЫ ИМЯ_ЗОНЫ — есть подсеть или группа этой зоны (без
	# availability_zone_id — по имени, как pg_create в cloud-e2e).
	has() {
		local list=$subnets field=subnets
		[ "$1" = subnet ] || { list=$groups field=security_groups; }
		jq -e --arg f "$field" --arg z "$2" --arg n "$3" \
			'[.[$f][]? | select(.availability_zone_id == $z or ((.availability_zone_id // "") == "" and ((.name // "") | contains($n))))] | length > 0' \
			<<<"$list" >/dev/null 2>&1
	}
	for z in "${!jobs_in[@]}"; do
		row=$(jq -c --arg n "$z" '[.zones[]? | select(.name == $n)][0] // empty' <<<"$zones")
		if [ -z "$row" ]; then
			fail "$(public_zone "$z") (${jobs_in[$z]}): зоны нет в list_zones"
			continue
		fi
		if [ "$(jq -r '.enabled' <<<"$row")" != true ]; then
			fail "$(public_zone "$z") (${jobs_in[$z]}): зона закрыта (enabled=false) — Cloud.ru в ней сейчас не создаёт; другая зона — входом"
			continue
		fi
		id=$(jq -r '.id' <<<"$row")
		has subnet "$id" "$z" || fail "$(public_zone "$z") (${jobs_in[$z]}): нет подсети проекта в зоне — создайте подсеть или возьмите другую зону"
		has group "$id" "$z" || fail "$(public_zone "$z") (${jobs_in[$z]}): нет группы безопасности проекта в зоне — создайте группу или возьмите другую зону"
	done
	while read -r id z; do
		if [ -z "$id" ] || [ -z "$z" ] || [ -n "${jobs_in[$z]:-}" ]; then
			continue
		fi
		miss=()
		has subnet "$id" "$z" || miss+=("подсети")
		has group "$id" "$z" || miss+=("группы безопасности")
		[ "${#miss[@]}" = 0 ] || note "$(public_zone "$z"): открыта, но нет ${miss[*]} — перезапуск туда не выйдет"
	done < <(jq -r '.zones[]? | select(.enabled == true and (.id | type == "string") and (.name | type == "string" and test("^[A-Za-z0-9._-]+$"))) | "\(.id) \(.name)"' <<<"$zones")
fi

# В jq остаются имена и состояния. Одна строка на каждую причину
# сохраняет число совпадений, даже если в имени ресурса есть перевод строки.
check_names() {
	local kind=$1 field=$2 data=$3 verdicts verdict
	if ! verdicts=$(jq -r --arg f "$field" --arg run "-$RUN" '
		.[$f][] | select(.name | startswith("evo-e2e-")) |
		if (.name | endswith($run)) then "taken"
		elif ($f == "vms" and (.state // "" | contains("error"))) or
			($f == "clusters" and (.status // "" | ascii_upcase | test("^FAILED$|^ERROR|ERROR$")))
		then "leftover" else empty end' <<<"$data" 2>/dev/null); then
		fail "$kind: невозможно проверить имена"
		return
	fi
	while IFS= read -r verdict; do
		case "$verdict" in
		taken) fail "$kind: имя этого прогона занято" ;;
		leftover) note "$kind: остаток в состоянии ошибки" ;;
		esac
	done <<<"$verdicts"
}
call vms vm_list vms
if [ -n "$vms" ]; then check_names ВМ vms "$vms"; fi
for k in "${!cluster_kinds[@]}"; do
	call list "${k}_list" clusters
	if [ -n "$list" ]; then check_names "$k" clusters "$list"; fi
done

# Квоты: ресурс прогона исчерпан — провал. Коды квот платформы не
# документированы: ресурс прогона определяется по составным частям кода квоты.
if q=$(evo tools call org_quotas --arg project_id="${PROJECT:-}" --json 2>/dev/null) && [ "$(jq -r '.status // "ok"' <<<"$q" 2>/dev/null)" = ok ]; then
	while IFS=$'\t' read -r resource limit usage; do
		if [ "$resource" = run ]; then
			fail "квота ресурса прогона исчерпана: $usage из $limit"
		else
			note "квота другого ресурса исчерпана: $usage из $limit"
		fi
	done < <(jq -r '.quota_usages[]? | select((.limit | type) == "number" and .limit > 0 and (.usage | type) == "number" and .usage >= .limit) |
		[(if (.resource | test("(^|[._-])(vms?|instances?|cpu|vcpus?|ram|memory|fip|floating|ips?|disks?|volumes?)([._-]|$)")) then "run" else "other" end), .limit, .usage] | @tsv' <<<"$q" 2>/dev/null)
else
	note "квоты не прочитаны (у ключа нет области организации или ответ не ok) — не проверены"
fi

{
	echo "### cloud-e2e preflight, прогон $RUN"
	echo
	for p in "${plan[@]}"; do echo "- джоб ${p%% *}: зона $(public_zone "${p#* }")"; done
	echo
	if [ "${#reasons[@]}" = 0 ]; then
		echo "preflight: можно запускать"
	else
		echo "preflight: нельзя запускать, причин: ${#reasons[@]}"
		for r in "${reasons[@]}"; do echo "- $r"; done
	fi
	if [ "${#notes[@]}" != 0 ]; then
		echo
		echo "Отчёт (не провал):"
		for n in "${notes[@]}"; do echo "- $n"; done
	fi
} | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"
for r in "${reasons[@]}"; do echo "::error::preflight: $r"; done
[ "${#reasons[@]}" = 0 ]

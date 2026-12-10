#!/usr/bin/env bash
# Удаление кластера Managed Kubernetes e2e по имени: k8s-delete.sh ИМЯ.
# Шаг «Удаление кластера (всегда)» job k8s-smoke в cloud-e2e.yml, после evo
# configure. Трогает только кластеры с именем ровно ИМЯ, ИМЯ — evo-e2e-*.
#
# Каждый найденный кластер удаляется (evo --yes tools call k8s_delete).
# Отказ платформы (кластер в обновлении, группа узлов в переходе) — не
# конец: удаление повторяется, когда состояние кластера сменилось, до
# предела шага K8S_DEL_WAIT (с, 1800 по умолчанию; с пробой Г-12 job
# передаёт больше — на обновление версии). Одна попытка без повтора
# оставляла платный кластер с узлами (заключение «Риска» 189, У2; урок
# остатка ВМ прогона 186). Остаток в конце — ::error:: поимённо: имя,
# состояние, число групп узлов; код 1.
#
# K8S_DEL_ONCE=true — прогон отменён: одна попытка, без ожидания; остаток
# уберёт cleanup_only. K8S_DEL_POLL — пауза опроса, с (60; тест — 0).
# Лог публичный: id только маскируются.
set -euo pipefail

name=${1:?нужно имя кластера}
case "$name" in evo-e2e-*) ;; *)
	echo "::error::cleanup=unknown: имя кластера вне области e2e"
	exit 2
	;;
esac
here=$(cd "$(dirname "$0")" && pwd)
# shellcheck source-path=SCRIPTDIR source=e2e_cluster_list.sh
. "$here/e2e_cluster_list.sh"
poll=${K8S_DEL_POLL:-60}
wait=${K8S_DEL_WAIT:-1800}
err="${RUNNER_TEMP:-/tmp}/k8s-del.err"
unknown() { echo "::error::k8s cleanup=unknown: список или принадлежность кластера не подтверждены"; exit 2; }
[ -n "${PROJECT:-}" ] || unknown
pattern=$(cluster_pattern k8s "$name") || unknown
export CLOUDRU_PROJECT_ID=$PROJECT

rows() {
	local live='^$'
	if [[ $name == *'*' ]]; then
		live=$(E2E_LIVE_TTL=0 "$here/e2e_live_runs.sh") || return 1
	fi
	cluster_list k8s "$name" "$live" "$pattern" | jq -r '.[] | [.id, .status, .name] | @tsv' 2>/dev/null
}
del() {
	local rc=0 why
	evo --json --yes tools call k8s_delete --arg cluster_id="$1" >/dev/null 2>"$err" || rc=$?
	[ "$rc" = 0 ] && { echo "удаление принято"; return 0; }
	why=$(jq -rRs 'fromjson? | if .error.reason == "API_ERROR" then "API_ERROR" else "отказ" end' "$err" 2>/dev/null) || why=
	echo "удаление отвергнуто (код $rc, ${why:-отказ}): повтор — когда состояние кластера сменится"
	return 1
}

declare -A tried=() refused=()
start=$(date +%s)
first=1
while :; do
	list=$(rows) || unknown
	[ -n "$list" ] || {
		[ "${#refused[@]}" = 0 ] || { echo "::error::k8s cleanup=remaining: удаление не принято"; exit 1; }
		if [ "$first" = 1 ]; then echo "кластера нет"; else echo "кластер удалён"; fi
		echo "k8s cleanup=clean"
		exit 0
	}
	while IFS=$'\t' read -r id st owner; do
		# Первая попытка — сразу; после отказа — только при смене состояния.
		if [ -z "${tried[$id]:-}" ] || { [ -n "${refused[$id]:-}" ] && [ "${tried[$id]}" != "$st" ]; }; then
			if [[ $name == *'*' ]]; then
				current=$(rows) || unknown
				awk -F '\t' -v id="$id" -v n="$owner" '$1 == id && $3 == n { found=1 } END { exit !found }' <<<"$current" || unknown
			fi
			tried[$id]=$st
			if del "$id"; then unset "refused[$id]"; else refused[$id]=1; fi
		fi
	done <<<"$list"
	first=0
	if [ "${K8S_DEL_ONCE:-}" = true ]; then
		left=$(rows) || unknown
		if [ -z "$left" ] && [ "${#refused[@]}" = 0 ]; then
			echo "k8s cleanup=clean: кластер удалён"
			exit 0
		fi
		echo "::error::k8s cleanup=remaining: одна попытка, остаток проверит cleanup_only"
		exit 1
	fi
	echo "$(( ($(date +%s) - start) / 60 )) мин: ожидается удаление"
	if [ $(( $(date +%s) - start )) -ge "$wait" ]; then
		while IFS=$'\t' read -r id st owner; do
			pools=$(evo tools call k8s_nodepools --arg cluster_id="$id" --json 2>/dev/null | jq '[.node_pools[]?] | length' 2>/dev/null || echo '?')
			case "$st" in OBJECT_STATUS_UPGRADING|OBJECT_STATUS_RUNNING|OBJECT_STATUS_ERROR|OBJECT_STATUS_DELETING) ;; *) st=other ;; esac
			echo "::error::k8s cleanup=remaining: кластер $name не удалился за $((wait / 60)) мин: состояние $st, групп узлов: $pools — платный остаток; удалите его в консоли Cloud.ru или cleanup_only, строка владельцу"
		done <<<"$list"
		exit 1
	fi
	sleep "$poll"
done

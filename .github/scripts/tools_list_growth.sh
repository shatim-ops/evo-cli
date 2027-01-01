#!/usr/bin/env bash
# Храповик размера tools/list (решения владельца 29.10, #597, п. 12, и
# 04.11): рост tools/list головы PR против базы — только с причиной (D68,
# P13). Число считает эта проверка и пишет в summary прогона; человек
# пишет в описании PR только причину: строку «tools/list: рост — <причина>».
# Ошибались в числе и разметке, а не в причине. Уменьшение и ноль ничего не
# требуют. Потолки (maxToolsListBytes и пределы описаний) — не здесь:
# их держат тесты internal/mcp, которые tools-list.yml гоняет на голове.
#
#   BODY=<описание PR> tools_list_growth.sh <base.json> <head.json>
set -euo pipefail

# Сводка по голове PR независима от сравнения с базой. Абсолютный
# предел сообщает тест, под будущие изменения оставляем 4096 байт.
if [ "$1" = --summary ]; then
	report=$(jq -ser '
		["default", "allow-project", "read-only", "both"] as $modes |
		. as $sizes |
		def size($lang; $mode):
			[$sizes[] | select(.lang == $lang and .mode == $mode) | .bytes] |
			if length == 1 then .[0] else error("tools/list: expected one size for \($lang)/\($mode)") end;
		if length != 8 or (map(.limit) | unique | length) != 1 then error("tools/list: incomplete or inconsistent sizes") else . end |
		.[0].limit as $limit | ($limit - 4096) as $working |
		size("ru"; "allow-project") as $ru |
		"### tools/list, байты", "",
		"| Язык | \($modes | join(" | ")) |",
		"|---|---:|---:|---:|---:|",
		(("en","ru") as $lang | "| \($lang) | \($modes | map(size($lang; .) | tostring) | join(" | ")) |"), "",
		"Остаток RU с `--allow-project` до рабочего потолка \($working) Б — \($working - $ru) Б, до абсолютного \($limit) Б — \($limit - $ru) Б."')
	echo "$report"
	[ -z "${GITHUB_STEP_SUMMARY:-}" ] || echo "$report" >>"$GITHUB_STEP_SUMMARY"
	exit 0
fi

base=$(wc -c <"$1" | tr -d '[:space:]')
head=$(wc -c <"$2" | tr -d '[:space:]')
growth=$((head - base))
sign=''
[ "$growth" -le 0 ] || sign=+
line="tools/list: база $base байт, голова $head байт ($sign$growth байт)"
echo "$line"
[ -z "${GITHUB_STEP_SUMMARY:-}" ] || echo "$line" >>"$GITHUB_STEP_SUMMARY"
[ "$growth" -le 0 ] && exit 0

want="tools/list: рост — "
# Причина — не отписка: не короче 10 знаков после тире.
while IFS= read -r l; do
	reason=${l#*"$want"}
	reason=${reason#"${reason%%[![:space:]]*}"}
	if [ "${#reason}" -ge 10 ]; then
		echo "описание PR объясняет рост: ${reason:0:200}"
		exit 0
	fi
done < <(grep -F -- "$want" <<<"${BODY:-}" || true)
echo "::error::tools/list вырос на $growth байт: добавьте в описание PR строку «${want}<причина, не короче 10 знаков>» (число писать не нужно — его считает проверка) — или сократите описания"
exit 1

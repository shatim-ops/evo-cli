#!/usr/bin/env bash
# Проверка tools_list_growth.sh на образцах: рост без строки, со строкой
# причины, без причины, уменьшение; число роста — в summary прогона.
set -euo pipefail
unset GITHUB_STEP_SUMMARY
here=$(cd "$(dirname "$0")" && pwd)
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
printf '[{"name":"a"}]' >"$dir/base.json"
printf '[{"name":"a"},{"name":"b"}]' >"$dir/head.json"
grow=$(($(wc -c <"$dir/head.json") - $(wc -c <"$dir/base.json")))
fail=0
check() { # имя, ожидаемый код, описание PR, база, голова
	local got=0 out
	out=$(BODY=$3 "$here/tools_list_growth.sh" "$4" "$5" 2>&1) || got=$?
	if [ "$got" = "$2" ]; then echo "ok   $1"; else
		echo "FAIL $1: код $got, ждали $2"; printf '%s\n' "$out" | sed 's/^/  /'; fail=1
	fi
}
check "рост без строки" 1 "Правка описаний." "$dir/base.json" "$dir/head.json"
check "рост со строкой" 0 "Текст.
tools/list: рост — новый инструмент b" "$dir/base.json" "$dir/head.json"
check "без причины" 1 "tools/list: рост — " "$dir/base.json" "$dir/head.json"
check "отписка" 1 "tools/list: рост — ." "$dir/base.json" "$dir/head.json"
check "старая форма с числом — не та строка" 1 "tools/list: +$grow байт, потому что новый инструмент b" "$dir/base.json" "$dir/head.json"
check "спецсимволы в описании" 0 "\$(id) \`x\` [a-z]* \\n
tools/list: рост — новый инструмент b, \$HOME" "$dir/base.json" "$dir/head.json"
check "уменьшение" 0 "" "$dir/head.json" "$dir/base.json"
check "без изменений" 0 "" "$dir/base.json" "$dir/base.json"
# Число считает проверка: оно в summary прогона, человеку его писать не нужно.
sum="$dir/growth"
BODY="tools/list: рост — новый инструмент b" GITHUB_STEP_SUMMARY=$sum "$here/tools_list_growth.sh" "$dir/base.json" "$dir/head.json" >/dev/null
if grep -qF -- "+$grow байт" "$sum"; then echo "ok   число роста — в summary"; else echo "FAIL число роста не в summary: $(cat "$sum")"; fail=1; fi

# Размеры передаются по имени подытога, порядок событий не важен.
events="$dir/limits.json"
for lang in ru en; do
	for mode in both read-only allow-project default; do
		case "$lang/$mode" in
		en/default) bytes=176007 ;;
		en/allow-project) bytes=176962 ;;
		en/read-only) bytes=89598 ;;
		en/both) bytes=89745 ;;
		ru/default) bytes=181750 ;;
		ru/allow-project) bytes=182705 ;;
		ru/read-only) bytes=93129 ;;
		ru/both) bytes=93276 ;;
		esac
		jq -nc --arg test "TestToolsList_SizeBudget/$lang/$mode" --arg n "$bytes" \
			'{Action:"output", Test:$test, Output:"    limits_test.go:80: tools/list: \($n) bytes for 205 tools, budget 196608\n"}'
	done
done >"$events"
report() {
	"$here/tools_list.sh" --sizes | GITHUB_STEP_SUMMARY="$dir/summary" "$here/tools_list_growth.sh" --summary
}
report <"$events" >"$dir/out"
cmp "$dir/out" "$dir/summary"
for line in '| Язык | default | allow-project | read-only | both |' \
	'| en | 176007 | 176962 | 89598 | 89745 |' '| ru | 181750 | 182705 | 93129 | 93276 |' \
	"Остаток RU с \`--allow-project\` до рабочего потолка 192512 Б — 9807 Б, до абсолютного 196608 Б — 13903 Б."; do
	grep -Fxq -- "$line" "$dir/summary" || { echo "FAIL нет строки $line"; fail=1; }
done
if sed '1d' "$events" | report >/dev/null 2>&1; then echo 'FAIL неполная таблица'; fail=1; fi
if sed 's@en/both@en/default@' "$events" | report >/dev/null 2>&1; then echo 'FAIL повтор режима'; fail=1; fi
sed 's/182705/192513/' "$events" | report >"$dir/over"
grep -Fq '192512 Б — -1 Б' "$dir/over" || { echo 'FAIL превышение рабочего потолка'; fail=1; }
[ "$fail" != 0 ] || echo 'ok   восемь размеров и оба остатка RU'
exit "$fail"

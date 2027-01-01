#!/usr/bin/env bash
# Проверка classify.sh и classify_summary.sh на образцах путей: класс,
# области cloud-e2e и чек-лист.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
fail=0
check() { # имя, ожидаемый вывод, пути через пробел [, MIGRATION [, REGISTRY]]
	local got
	got=$(tr ' ' '\n' <<<"$3" | MIGRATION=${4:-} REGISTRY=${5:-} "$here/classify.sh" | grep -Ev '^(macos|sensitive)=')
	if [ "$got" = "$2" ]; then echo "ok   $1"; else
		echo "FAIL $1"; echo "  ждали: $2" | tr '\n' '|'; echo; echo "  вышло: $got" | tr '\n' '|'; echo
		fail=1
	fi
}
nl=$'\n'
check "только документация" "classes=docs${nl}before=${nl}after=" "README.md docs/mcp.md"
check "политика и mcp" "classes=policy${nl}before=${nl}after=mcp" "internal/mcp/http_policy.go"
check "s3 — до слияния" "classes=tools${nl}before=s3${nl}after=" "internal/tools/tools_s3.go"
check "dns и секреты — до слияния" "classes=tools${nl}before=dns secrets${nl}after=" "internal/tools/tools_dns.go internal/secret/client.go internal/tools/tools_certmanager.go"
check "сеть, диски, ca, стек — после" "classes=tools${nl}before=${nl}after=ca disk net stack" "internal/nlb/nlb.go internal/tools/tools_disk.go internal/containerapp/app.go internal/stack/apply.go internal/tools/tools_snat.go"
check "группы безопасности и подсети — net" "classes=tools${nl}before=${nl}after=net" "internal/tools/tools_sg.go internal/tools/tools_sg_create.go internal/tools/tools_subnet.go"
check "k8s и pg — после" "classes=tools${nl}before=${nl}after=dbaas k8s" "internal/tools/tools_k8s.go internal/tools/tools_pg.go"
check "резервные копии — opsevo" "classes=tools${nl}before=${nl}after=opsevo" "internal/tools/tools_backup.go"
check "движок — e2e до слияния" "classes=${nl}before=e2e${nl}after=" "internal/engine/deploy.go internal/sgrules/sgrules.go"
check "ключи — секреты" "classes=secrets${nl}before=${nl}after=" "internal/tools/creds.go"
check "адаптер: транспорт и e2e" "classes=transport${nl}before=e2e${nl}after=" "internal/provision/adapter.go"
check "тесты не зовут облако" "classes=tests${nl}before=${nl}after=" "internal/engine/deploy_test.go internal/tools/tools_s3_test.go"
check "секреты и mcp" "classes=secrets${nl}before=${nl}after=mcp" "internal/mcp/http_redact.go"
check "зависимости и CI" "classes=ci deps${nl}before=${nl}after=" "go.mod go.sum .github/workflows/ci.yml"
check "ломающее" "classes=breaking docs${nl}before=${nl}after=" "CHANGELOG.md" 1
check "пусто" "classes=${nl}before=${nl}after=" ""
sensitive() { # ожидаемое yes|no, пути через пробел, классы реестра
	local got
	got=$(tr ' ' '\n' <<<"$2" | REGISTRY=${3:-} "$here/classify.sh" | grep '^sensitive=')
	if [ "$got" = "sensitive=$1" ]; then echo "ok   $got $2${3:+ $3}"; else
		echo "FAIL $2${3:+ $3}: ждали sensitive=$1, вышло «$got»"; fail=1
	fi
}
for path in .github/scripts/preflight_merge.py internal/workflows/workflows_test.go .github/README.md \
	internal/patch/a.go internal/pager/pager.go internal/httpretry/httpretry.go \
	internal/gateway/entry.go internal/gateway/packs/cnapp/adapter.json; do
	sensitive yes "$path"
done
sensitive yes "internal/tools/gate.go docs/internal/release-plan.md internal/cli/help_test.go"
sensitive no "internal/cli/help_test.go"
sensitive no "docs/internal/release-plan.md"
sensitive no ""
# Защищённые пути и границы политики проверяем отдельно от исходного списка.
for path in go.mod go.sum Dockerfile .goreleaser.yaml install.sh \
	CLAUDE.md docs/RELEASING.md docs/internal/standalone/DECISIONS.md \
	internal/testrules/classify_areas_test.go internal/testrules/README.md scripts/check-gateway.py \
	internal/mcp/readonly.go internal/tools/project_bound.go internal/cli/mcp.go \
	internal/tools/argcheck.go internal/tools/argrules.go internal/log/logger.go \
	internal/tools/creds.go internal/cli/credentials.go internal/projectscope/policy.go \
	internal/netguard/public.go internal/cli/modules.go; do
	sensitive yes "$path"
done
for class in policy secrets breaking; do
	sensitive yes internal/tools/tools_dns.go "$class"
done
sensitive no internal/tools/tools_dns.go "new-tool tool-change"

# Чувствительность и области живых проверок независимы.
live_areas() { # путь, до слияния, после слияния, чувствительность
	local got
	got=$("$here/classify.sh" <<<"$1" | grep -E '^(before|after|sensitive)=')
	if [ "$got" != "before=$2${nl}after=$3${nl}sensitive=$4" ]; then
		echo "FAIL $1: $got"; fail=1
	else
		echo "ok   области и чувствительность $1"
	fi
}
live_areas internal/tools/tools_secret.go secrets "" yes
live_areas internal/tools/tools_stack.go "" stack yes
live_areas internal/tools/tools_dns.go dns "" no
live_areas internal/tools/tools_secret_test.go "" "" no
if ! printf '%s' go.mod | "$here/classify.sh" | grep -Fx 'sensitive=yes' >/dev/null ||
	! printf '%s' go.mod | "$here/classify.sh" -z | grep -Fx 'sensitive=yes' >/dev/null; then
	echo "FAIL путь без завершающего разделителя"; fail=1
fi
# Git передаёт такие имена без кавычек только с -z.
if ! printf '%s\0' $'.github/путь\nс переносом.md' | "$here/classify.sh" -z | grep -Fx 'sensitive=yes' >/dev/null; then
	echo "FAIL имя с переносом строки"; fail=1
fi
# macOS на PR (CLAUDE.md §4, решение владельца 03.11, #800): снимается, только
# если все пути — docs/internal/*.md; любой другой путь или пустой список —
# macOS есть.
mac() { # имя, ожидаемое yes|no, пути через пробел
	local got
	got=$(tr ' ' '\n' <<<"$3" | "$here/classify.sh" | sed -n 's/^macos=//p')
	if [ "$got" = "$2" ]; then echo "ok   $1"; else echo "FAIL $1: ждали macos=$2, вышло «$got»"; fail=1; fi
}
mac "macOS: план" no "docs/internal/release-plan.md"
mac "macOS: вложенные docs/internal" no "docs/internal/state/process.md docs/internal/handoff/1.7.md"
mac "macOS: docs вне internal" yes "docs/internal/release-plan.md docs/mcp.md"
mac "macOS: CLAUDE.md" yes "CLAUDE.md docs/internal/release-plan.md"
mac "macOS: .github" yes "docs/internal/release-plan.md .github/workflows/ci.yml"
mac "macOS: код после docs/internal" yes "docs/internal/release-plan.md internal/engine/deploy.go docs/internal/x.md"
mac "macOS: не .md в docs/internal" yes "docs/internal/audits/plan.png"
mac "macOS: тест в docs/internal" yes "docs/internal/x_test.go"
mac "macOS: пусто" yes ""
# Чек-лист: области превращаются во флажки cloud-e2e, тесты — без пунктов.
has() { # имя, пути через пробел, ожидаемые строки чек-листа
	local name=$1 paths=$2 summary want
	shift 2
	summary=$(tr ' ' '\n' <<<"$paths" | "$here/classify.sh" | "$here/classify_summary.sh")
	for want in "$@"; do
		if ! grep -qF "$want" <<<"$summary"; then
			echo "FAIL $name: нет «$want»"; echo "$summary"; fail=1; return
		fi
	done
	echo "ok   $name"
}
has "чек-лист: флажки cloud-e2e" "internal/tools/tools_dns.go internal/engine/deploy.go internal/tools/tools_pg.go" \
	"с ветки PR — \`dns_smoke\`, основной прогон (флажки не нужны)." \
	"из \`main\` (дорогие области): \`dbaas_smoke\`."
has "чек-лист: CI" ".github/README.md" "Класс изменения: ci" "sensitive=yes"
has "чек-лист: только тесты" "internal/engine/deploy_test.go" "sensitive=no" "Дополнительных проверок сверх CI не нужно."
# Классы по diff реестра: tools/list базы и головы.
reg() { # имя, ожидаемые классы через пробел, jq-правка списка базы
	local base head got
	base=$(mktemp) head=$(mktemp)
	printf '%s' '[{"name":"a","annotations":{"readOnlyHint":true},"inputSchema":{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}},
		{"name":"b","annotations":{"destructiveHint":true},"inputSchema":{"type":"object","properties":{"confirmed":{"type":"boolean"}}}}]' > "$base"
	jq "$3" "$base" > "$head"
	got=$("$here/classify_registry.sh" "$base" "$head" | tr '\n' ' ' | sed 's/ $//')
	rm -f "$base" "$head"
	if [ "$got" = "$2" ]; then echo "ok   $1"; else echo "FAIL $1: ждали «$2», вышло «$got»"; fail=1; fi
}
reg "реестр: без изменений" "" '.'
reg "реестр: новый инструмент" "new-tool" '. + [{"name":"c","inputSchema":{}}]'
reg "реестр: инструмент пропал — ломающее" "breaking" 'map(select(.name != "a"))'
reg "реестр: согласие убрано — политика" "policy" 'map(if .name == "b" then del(.inputSchema.properties.confirmed) else . end)'
reg "реестр: аннотация — политика" "policy" 'map(if .name == "a" then .annotations.readOnlyHint = false else . end)'
reg "реестр: обязательный аргумент — политика" "policy" 'map(if .name == "a" then .inputSchema.required = [] else . end)'
reg "реестр: новый аргумент — изменение схемы" "tool-change" 'map(if .name == "a" then .inputSchema.properties.x = {"type":"string"} else . end)'
reg "реестр: описание — без класса" "" 'map(if .name == "a" then .description = "x" else . end)'
reg "реестр: описание аргумента — без класса" "" 'map(if .name == "a" then .inputSchema.properties.id.description = "x" else . end)'
check "классы реестра в classify.sh" "classes=new-tool policy${nl}before=${nl}after=" "" "" "new-tool policy"

# Каждая область, кроме основного прогона e2e, — флажок <область>_smoke
# cloud-e2e: чек-лист не назовёт флажок, которого нет.
while read -r a; do
	[ "$a" = e2e ] && continue
	if [ "$a" = opsevo ]; then
		if ! grep -q 'opsevo)' "$here/../workflows/cloud-e2e.yml"; then
			echo "FAIL область $a: нет opsevo в cloud-e2e.yml"; fail=1
		fi
		continue
	fi
	if ! grep -q "^      ${a}_smoke:" "$here/../workflows/cloud-e2e.yml"; then
		echo "FAIL область $a: нет входа ${a}_smoke в cloud-e2e.yml"; fail=1
	fi
done < <(grep -o 'area [a-z0-9]*' "$here/classify.sh" | cut -d' ' -f2 | sort -u)
[ "$fail" = 0 ] && echo "classify: все случаи верны"
exit "$fail"

#!/usr/bin/env bash
# Класс изменения PR по путям (аудит процессов 1.2.1, PR 8): что затронуто
# и какие проверки этому классу нужны сверх CI (матрица — отчёт аудита, §4).
# Пути PR — только данные: читаются построчно, сравниваются с шаблонами и
# не печатаются. Вызов: список изменённых путей на stdin; MIGRATION=1, если
# PR добавляет раздел «Миграция» в CHANGELOG; REGISTRY — классы по diff
# реестра (classify_registry.sh) через пробел. Флаг -z принимает пути с разделителем
# NUL из git diff -z. Печатает строки:
#   sensitive=<yes | no: затронуты чувствительные пути>
#   classes=<классы через пробел>
#   before=<области cloud-e2e до слияния: дешёвые — ВМ, DNS, S3, секреты>
#   after=<области после слияния из main: остальные, k8s и DBaaS>
#   macos=<yes | no: no — только если все пути — docs/internal/*.md>
# Порог «до/после» — решение владельца В5 (22.10). macos=no снимает
# test (macos-latest) с PR (CLAUDE.md §4, решение владельца 03.11: у GitHub
# не больше 5 macOS-задач одновременно); пустой список — macos=yes.
set -euo pipefail

# Строки вместо ассоциативных массивов для системного Bash на macOS.
cls='' before='' after='' macos='' sensitive=no
delimiter=$'\n'
if [ "${1:-}" = -z ]; then delimiter=''; fi
add() { cls+="$1 "; }
area() {
	case $1 in
	e2e | dns | s3 | secrets) before+="$1 " ;;
	*) after+="$1 " ;;
	esac
}

while IFS= read -r -d "$delimiter" p || [ -n "$p" ]; do
	[ -n "$p" ] || continue
	# macOS is off only if every path is internal docs: the first such path
	# sets no, any other path sets yes for good (no never replaces yes).
	case $p in
	docs/internal/*.md) macos=${macos:-no} ;;
	*) macos=yes ;;
	esac
	case $p in
	.github/* | internal/workflows/*) sensitive=yes; add ci; continue ;;
	CLAUDE.md | docs/RELEASING.md | docs/internal/standalone/DECISIONS.md | \
		internal/testrules/* | scripts/check-gateway.py | internal/log/* | \
		internal/projectscope/* | internal/netguard/* | internal/cli/modules.go) sensitive=yes ;;
	esac
	case $p in
	*_test.go) add tests; continue ;;
	# В case звёздочка пересекает /, включая gateway/packs/*/adapter.json.
	internal/patch/* | internal/pager/* | internal/httpretry/* | \
		internal/auth/* | internal/confirm/* | internal/config/* | internal/gateway/* | \
		internal/tools/gate.go | internal/tools/registry.go | internal/tools/decl.go | internal/tools/tools_secret.go | \
		internal/tools/secret_writes.go | internal/tools/effect.go | internal/tools/cli_spec.go | internal/tools/external.go | \
		internal/tools/intent.go | internal/tools/retry_confirmation.go | internal/tools/intent_targets.go | internal/tools/tools_stack.go | \
		internal/tools/network_retry.go | internal/tools/network_preflight.go | internal/tools/network_delete_receipt.go | internal/tools/namecheck.go | \
		internal/tools/provision_receipt.go | internal/tools/provision_access.go | internal/deployplan/apply.go | \
		internal/tools/history.go | internal/history/* | internal/tools/tools_history.go | internal/cli/history_view.go | \
		internal/tools/tools_auth.go | internal/intent/* | internal/secret/* | internal/secretsent/* | internal/login/flow.go | \
		internal/cli/trees.go | internal/cli/login.go | internal/cli/tools.go | internal/floatingip/floatingip.go | internal/receipt/receipt.go | \
		internal/tools/preview_args.go | internal/tools/made_repeat.go | internal/tools/errreason.go | internal/tools/delete_preview.go | \
		internal/tools/tools_backup.go | internal/tools/tools_k8s_upgrade.go | internal/tools/journal.go | internal/tools/card.go | internal/tools/completion.go | \
		internal/tools/untrusted.go | internal/journal/journal.go | internal/mcp/http.go | \
		internal/mcp/http_policy.go | internal/mcp/http_redact.go | internal/mcp/http_kube.go) sensitive=yes ;;
	esac
	case $p in
	*.md) add docs; continue ;;
	go.mod | go.sum | Dockerfile) sensitive=yes; add deps; continue ;;
	.goreleaser.yaml | install.sh) sensitive=yes; add ci; continue ;;
	esac
	case $p in
	internal/mcp/http_policy.go | internal/mcp/readonly.go | internal/mcp/http.go | \
		internal/tools/registry.go | internal/tools/project_bound.go | internal/tools/argcheck.go | \
		internal/tools/argrules.go | internal/confirm/* | internal/cli/mcp.go) sensitive=yes; add policy ;;
	internal/mcp/http_redact.go | internal/tools/creds.go | internal/config/* | internal/auth/* | internal/cli/credentials.go | internal/log/*) sensitive=yes; add secrets ;;
	internal/httpretry/* | internal/provision/adapter.go | internal/tools/opwait.go) add transport ;;
	internal/output/* | internal/cli/text_views.go | internal/cli/billing_views.go | internal/cli/cards.go) add output ;;
	esac
	case $p in
	internal/tools/tools*.go | internal/tools/cli_spec.go | internal/tools/descriptions_ru.go) add tools ;;
	esac
	case $p in
	internal/engine/* | internal/provision/* | internal/deploy/* | internal/deployplan/* | internal/bootstrap/* | \
		internal/sgrules/* | internal/compose/* | \
		internal/state/* | internal/tools/tools_deploy.go | internal/tools/tools_vm.go | internal/tools/tools_vm_diagnose.go) area e2e ;;
	internal/dns/* | internal/tools/tools_dns.go) area dns ;;
	internal/s3/* | internal/tools/tools_s3.go) area s3 ;;
	internal/secret/* | internal/certmanager/* | internal/tools/tools_secret.go | internal/tools/tools_certmanager.go) area secrets ;;
	internal/vpc/* | internal/nlb/* | internal/tools/tools_vpc.go | internal/tools/tools_nlb.go | internal/tools/tools_snat.go | \
		internal/tools/tools_sg*.go | internal/tools/tools_subnet.go) area net ;;
	internal/images/* | internal/tools/tools_disk.go | internal/tools/tools_image*.go) area disk ;;
	internal/containerapp/* | internal/artifact/* | internal/tools/tools_ca.go | internal/tools/tools_ar.go) area ca ;;
	internal/stack/* | internal/tools/tools_stack.go) area stack ;;
	internal/mcp/*) area mcp ;;
	internal/mk8s/* | internal/kubetools/* | internal/tools/tools_k8s*.go | internal/tools/tools_kube.go) area k8s ;;
	internal/postgresql/* | internal/dbaas/* | internal/tools/tools_pg.go | internal/tools/tools_kafka.go | internal/tools/tools_redis.go) area dbaas ;;
	internal/tools/tools_backup.go) area opsevo ;;
	esac
done

[ "${MIGRATION:-}" != 1 ] || add breaking
# Классы по diff реестра (classify_registry.sh), если CI их посчитал.
for c in ${REGISTRY:-}; do
	case $c in
	policy | secrets | breaking) sensitive=yes ;;
	esac
	add "$c"
done

keys() {
	local words=$2
	printf '%s=' "$1"
	words=${words% }
	case $words in
	*" "*) tr ' ' '\n' <<<"$words" | sort -u | paste -sd ' ' - ;;
	*) printf '%s\n' "$words" ;;
	esac
}
keys classes "$cls"
keys before "$before"
keys after "$after"
echo "sensitive=$sensitive"
# No paths at all: nothing shows the PR is only internal docs.
echo "macos=${macos:-yes}"

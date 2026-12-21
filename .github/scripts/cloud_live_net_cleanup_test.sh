#!/usr/bin/env bash
# П-68: маршрут в общей сети и правила с теми же параметрами принадлежат
# разным запускам. Проверяем адресата каждого удаления без доступа к облаку.
set -euo pipefail
exec 3>&2
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
finish_test() {
	local rc=$?
	set +e
	if [ "${BASHPID:-$$}" = "$$" ]; then
		if [ "$rc" -ne 0 ] && [ -f "${FAKE_DIR:-}/out" ]; then
			tail -n 200 "$FAKE_DIR/out" >&3 2>/dev/null || true
		fi
		rm -rf "${work:-}"
	fi
}
trap finish_test EXIT
# shellcheck source-path=SCRIPTDIR source=fake_evo.sh
. "$here/fake_evo.sh"
fake_evo_install "$work/bin"
export PATH="$work/bin:$PATH" RUN=r5a1 KEY_ID=test SECRET=test PROJECT=test
export GITHUB_RUN_NUMBER=5 GITHUB_RUN_ATTEMPT=1
export GITHUB_STEP_SUMMARY=/dev/null SWEEP_PAUSE=0 API_RETRY_PAUSE=0
prefix=evo-e2e-net-$RUN

world() {
	export FAKE_DIR="$work/$1" RUNNER_TEMP="$work/$1"
	mkdir "$FAKE_DIR"
	: >"$FAKE_DIR/actions"
	touch "$FAKE_DIR/foreign-rule" "$FAKE_DIR/old-rule"
	for pair in lb_list:load_balancers tg_list:target_groups snat_list:nat_gateways list_floating_ips:floating_ips disk_list:disks list_subnets:subnets; do
		fake_evo_answer "${pair%:*}" 0 0 "$(jq -nc --arg k "${pair#*:}" '{($k):[]}')"
	done
	# r5a10 начинается так же, как r5a1, но это другая попытка запуска.
	fake_evo_answer vm_list 0 0 '{"vms":[{"id":"other-vm","name":"evo-e2e-net-r5a10-a"}]}'
	fake_evo_answer list_zones 0 0 '{"zones":[]}'
	fake_evo_answer vpc_list 0 0 '{"vpcs":[{"id":"shared-vpc","name":"default"},{"id":"another-vpc","name":"other"}]}'
	fake_evo_answer vpc_route_create 0 0 '{"status":"creating","operation_id":"create-op","route_id":"own-route"}'
	fake_evo_answer vpc_operation 0 0 '{"done":true,"resourceId":"own-route"}'
	fake_evo_answer vpc_route_delete 0 0 '{"status":"deleting","operation_id":"delete-op"}'
}

# Журналируем аргументы изменений рядом с ответами общей заглушки.
# «Облако» даёт одинаковую подсеть и в том же, и в другом VPC; собственный
# маршрут появляется после создания и исчезает только после его удаления по ID.
evo() {
	local group answer
	case " $* " in
	*' vpc_route_create '*)
		printf '%s\n' "$@" | grep '^subnet=' >>"$FAKE_DIR/route-cidrs"
		command evo "$@" || return $?
		touch "$FAKE_DIR/own-route"
		return
		;;
	*' vpc_routes '*)
		local routes='[{"id":"foreign-route","subnet":"198.18.255.0/24"}]'
		case " $* " in
		*' vpc_id=another-vpc '*) routes='[{"id":"other-vpc-route","subnet":"198.18.255.0/24"}]' ;;
		*' vpc_id=shared-vpc '*)
			if [ -e "$FAKE_DIR/own-route" ]; then
				routes=${routes%]}',{"id":"own-route","subnet":"198.18.255.0/24"}]'
			fi ;;
		esac
		printf '{"routes":%s}\n' "$routes" >"$FAKE_DIR/vpc_routes.0.json"
		;;
	*' list_security_groups '*)
		echo "project-wide: $*" >>"$FAKE_DIR/actions"
		jq -nc --argjson foreign "$(rule_page foreign)" --argjson old "$(rule_page old)" \
			'{security_groups:[{id:"foreign-sg",name:"shared",rules:$foreign.items},
				{id:"old-sg",name:"evo-e2e-net-r5a10-sg",rules:$old.items}]}' \
			>"$FAKE_DIR/list_security_groups.0.json"
		;;
	*' open_ports '* | *' close_ports '*)
		echo "$*" >>"$FAKE_DIR/actions"
		case " $* " in
		*' security_group=own-sg '*) group=own ;;
		*' security_group=foreign-sg '*) group=foreign ;;
		*' security_group=old-sg '*) group=old ;;
		*) return 1 ;;
		esac
		case " $* " in
		*' open_ports '*)
			if [ -e "$FAKE_DIR/$group-rule" ]; then
				answer=$(printf '{"security_group_id":"%s-sg","created_rules":[],"already_open":["18085"]}' "$group")
				[ ! -f "$FAKE_DIR/omit-repeat-open-sg-id" ] || answer=$(jq -c 'del(.security_group_id)' <<<"$answer")
				[ ! -f "$FAKE_DIR/omit-repeat-open-created" ] || answer=$(jq -c 'del(.created_rules)' <<<"$answer")
			else
				answer=$(printf '{"security_group_id":"%s-sg","created_rules":[{"id":"%s-rule","port":18085}],"opened":["18085"]}' "$group" "$group")
				[ ! -f "$FAKE_DIR/omit-open-sg-id" ] || answer=$(jq -c 'del(.security_group_id)' <<<"$answer")
				[ ! -f "$FAKE_DIR/omit-open-created" ] || answer=$(jq -c 'del(.created_rules)' <<<"$answer")
			fi
			touch "$FAKE_DIR/$group-rule"
			printf '%s\n' "$answer" >"$FAKE_DIR/open_ports.0.json"
			;;
		*' close_ports '*)
			if [ -e "$FAKE_DIR/$group-rule" ]; then
				answer=$(printf '{"security_group_id":"%s-sg","deleted_rules":[{"id":"%s-rule","port":18085}],"closed":["18085"]}' "$group" "$group")
				[ ! -f "$FAKE_DIR/omit-close-sg-id" ] || answer=$(jq -c 'del(.security_group_id)' <<<"$answer")
				[ ! -f "$FAKE_DIR/omit-close-deleted" ] || answer=$(jq -c 'del(.deleted_rules)' <<<"$answer")
			else
				answer=$(printf '{"security_group_id":"%s-sg","deleted_rules":[],"status":"already_deleted"}' "$group")
				[ ! -f "$FAKE_DIR/omit-repeat-close-sg-id" ] || answer=$(jq -c 'del(.security_group_id)' <<<"$answer")
				[ ! -f "$FAKE_DIR/omit-repeat-close-deleted" ] || answer=$(jq -c 'del(.deleted_rules)' <<<"$answer")
			fi
			case " $* " in *' --yes '*) rm -f "$FAKE_DIR/$group-rule" ;; esac
			printf '%s\n' "$answer" >"$FAKE_DIR/close_ports.0.json"
			;;
		esac
		;;
	*' vpc_route_delete '*)
		echo "$*" >>"$FAKE_DIR/actions"
		case " $* " in *' vpc_id=shared-vpc '*' route_id=own-route '*) rm -f "$FAKE_DIR/own-route" ;; esac
		;;
	*' destroy '*|*' sg_delete '*|*' sg_rule_delete '*) echo "$*" >>"$FAKE_DIR/actions" ;;
	esac
	command evo "$@"
}
# Одинаковые правила живут в трёх разных группах. Лишь одна из них
# принадлежит этому прогону, остальные должны пережить все проверки.
rule_page() {
	local items='[]'
	if [ -e "$FAKE_DIR/$1-rule" ]; then
		items=$(jq -nc --arg id "$1-rule" '[{id:$id, direction:"ingress", ip_protocol:"tcp", port_range:"18085:18085",
			remote_ip_prefix:"198.18.255.1/32", description:"opened via open_ports"}]')
	fi
	if [ "$1" = own ] && [ -f "$FAKE_DIR/own-sg" ]; then
		# Платформа создаёт исходящее правило вместе с группой. В ответе POST
		# есть только счётчик: ID становится известен из первого GET правил.
		items=$(jq -c '. + [{id:"initial-egress",direction:"egress"}]' <<<"$items")
		if [ -f "$FAKE_DIR/foreign-in-sg" ]; then
			items=$(jq -c '. + [{id:"added-by-other",direction:"ingress",ip_protocol:"tcp",
				port_range:"18085:18085",remote_ip_prefix:"198.18.255.1/32"}]' <<<"$items")
		fi
	fi
	if [ -f "$FAKE_DIR/incomplete-page" ]; then
		jq -c '{items:.,total:(length + 1)}' <<<"$items"
	elif [ -f "$FAKE_DIR/invalid-total" ]; then
		jq -c '{items:.,total:false}' <<<"$items"
	else
		jq -c '{items:.,total:length}' <<<"$items"
	fi
}
# HTTP с фиксированным состоянием групп. Любое удаление, в том числе
# запрос, который вернул бы ошибку, остаётся в журнале для сравнения.
curl() {
	local method=GET out=/dev/stdout path='' body='{}' sent='' code=500
	while [ "$#" -gt 0 ]; do
		case $1 in
		-X) method=$2; shift ;;
		-o) out=$2; shift ;;
		https://*) path=${1#*/api/v1} ;;
		@-) sent=$(cat) ;;
		esac
		shift
	done
	case "$method $path" in
	'POST /auth/token') echo '{"access_token":"fixture"}'; return ;;
	'POST /security-groups')
		jq -e '.name == "evo-e2e-net-r5a1-sg"' <<<"$sent" >/dev/null || return 1
		touch "$FAKE_DIR/own-sg"
		code=201 body='{"id":"own-sg","ingress_rules_count":0,"egress_rules_count":1}' ;;
	'GET /security-groups/own-sg')
		if [ -f "$FAKE_DIR/own-sg" ]; then
			if [ -f "$FAKE_DIR/own-sg-attached" ]; then
				code=200 body='{"id":"own-sg","name":"evo-e2e-net-r5a1-sg","state":"created","has_interfaces":true}'
			else
				code=200 body='{"id":"own-sg","name":"evo-e2e-net-r5a1-sg","state":"created","has_interfaces":false}'
			fi
			if [ -f "$FAKE_DIR/inject-foreign-on-second-sg-get" ]; then
				if [ -f "$FAKE_DIR/seen-first-sg-get" ]; then
					touch "$FAKE_DIR/foreign-in-sg"
					rm -f "$FAKE_DIR/inject-foreign-on-second-sg-get"
				else
					touch "$FAKE_DIR/seen-first-sg-get"
				fi
			fi
		else code=404; fi ;;
	'GET /security-groups/own-sg/rules?offset=0&limit=100')
		if [ -f "$FAKE_DIR/fail-second-rules-get" ]; then
			if [ -f "$FAKE_DIR/seen-first-rules-get" ]; then
				code=500 body='{"message":"boom"}'
			else
				touch "$FAKE_DIR/seen-first-rules-get"
				code=200 body=$(rule_page own)
			fi
		else
			code=200 body=$(rule_page own)
			if [ -f "$FAKE_DIR/inject-foreign-after-rules" ]; then
				touch "$FAKE_DIR/foreign-in-sg"
				rm -f "$FAKE_DIR/inject-foreign-after-rules"
			fi
		fi ;;
	'GET /security-groups/foreign-sg')
		code=200 body='{"id":"foreign-sg","name":"shared","state":"created","has_interfaces":false}' ;;
	*'/security-groups/foreign-sg/'* | *'/security-groups/old-sg/'* | 'GET /security-groups?'*)
		echo "outside current group: $method $path" >>"$FAKE_DIR/actions"
		case "$method $path" in
		'GET /security-groups/foreign-sg/rules?'*) code=200 body=$(rule_page foreign) ;;
		'GET /security-groups/old-sg/rules?'*) code=200 body=$(rule_page old) ;;
		esac ;;
	'DELETE /security-groups/own-sg/rules/own-rule')
		if [ -f "$FAKE_DIR/own-rule" ]; then
			rm -f "$FAKE_DIR/own-rule"
			code=204
		else
			code=404
		fi ;;
	'DELETE /security-groups/own-sg')
		if [ -f "$FAKE_DIR/delete-sg-409" ]; then
			code=409 body='{"message":"conflict"}'
		else
			rm -f "$FAKE_DIR/own-sg" "$FAKE_DIR/own-rule" "$FAKE_DIR/foreign-in-sg"
			code=204
		fi ;;
	esac
	[ "$method" != DELETE ] || echo "$method $path" >>"$FAKE_DIR/actions"
	printf '%s' "$body" >"$out"
	printf '%s' "$code"
}
export -f evo curl rule_page

# Настоящие функции и EXIT trap cloud-live.sh; заменён только выбор
# большой области, чтобы проверить один шаг без моделирования ВМ и балансировщика.
net_steps() {
	bash -c '
		. <(sed '\''/^case "\$area" in$/,$d'\'' "$0")
		shift
		if [ "$1" = interrupted ]; then
			# Исходный процесс остановился до его EXIT trap. Постоянные квитанции
			# в RUNNER_TEMP останутся для отдельного workflow-шага always().
			trap '\''rm -rf "$tmp"'\'' EXIT
		fi
		shift
		"$@"
	' "$here/cloud-live.sh" net "$@"
}

check_actions() {
	local expected=$1
	[ -f "$FAKE_DIR/foreign-rule" ] && [ -f "$FAKE_DIR/old-rule" ] || { echo 'удалено чужое правило'; exit 1; }
	if ! diff -u <(printf '%s' "$expected" | sort) <(sort "$FAKE_DIR/actions"); then
		exit 1
	fi
}
own_route_delete='--yes tools call vpc_route_delete --arg vpc_id=shared-vpc --arg route_id=own-route --json'
own_rule_delete='DELETE /security-groups/own-sg/rules/own-rule'
own_group_delete='DELETE /security-groups/own-sg'
create_sg_rule_receipt() {
	net_create_group test-zone
	# В выделенной группе появился результат open_ports; такие же правила
	# уже существуют в чужой группе и в группе прежнего запуска.
	touch "$FAKE_DIR/own-rule"
	net_record_opened_rule own-rule
}
create_receipts() {
	create_sg_rule_receipt
	touch "$FAKE_DIR/own-route"
	record_route_receipt shared-vpc create-op own-route
}
export -f create_sg_rule_receipt create_receipts

# Страховка на новом раннере: в облаке есть ресурсы прежнего шага, но
# квитанции утрачены. По совпадению имени или подсети их не удаляем.
world runner_lost
touch "$FAKE_DIR/own-route" "$FAKE_DIR/own-sg"
if "$here/cloud-live.sh" sweep "$prefix" net >"$FAKE_DIR/out" 2>&1; then
	echo 'ждали unknown после потери раннера'; exit 1
fi
grep -Fq 'route: unknown' "$FAKE_DIR/out"
grep -Fq 'net_sg: unknown' "$FAKE_DIR/out"
check_actions ''

# Правильные id в квитанции соседнего проекта, прогона или попытки
# также не дают права на удаление ни группы, ни маршрута.
for key in project run attempt; do
	world "foreign-$key"
	net_steps interrupted create_receipts >"$FAKE_DIR/out" 2>&1
	for receipt in "$FAKE_DIR"/evo-e2e-net-*.json; do
		jq --arg key "$key" '.[$key] = "other"' "$receipt" >"$receipt.new"
		mv "$receipt.new" "$receipt"
	done
	if "$here/cloud-live.sh" sweep "$prefix" net >>"$FAKE_DIR/out" 2>&1; then
		echo "ждали отказ при несовпадении $key"; exit 1
	fi
	grep -Fq 'route: unknown' "$FAKE_DIR/out"
	grep -Fq 'net_sg: unknown' "$FAKE_DIR/out"
	check_actions ''
done

# Штатный сценарий проверяет обе команды на собственной группе; код выхода
# и журнал также подтверждают, что EXIT убрал именно эту группу.
world ports
net_steps interrupted record_route_receipt shared-vpc create-op own-route true >"$FAKE_DIR/out" 2>&1
net_steps normal net_ports test-zone >"$FAKE_DIR/out" 2>&1
port_args='--arg security_group=own-sg --arg ports=[18085] --arg cidr=198.18.255.1/32 --json'
check_actions "$(printf '%s\n' "--yes tools call open_ports $port_args" "--yes tools call open_ports $port_args" \
	"--yes tools call close_ports $port_args" "--dry-run tools call close_ports $port_args" "$own_group_delete")"$'\n'

# Штатный шаг: после успешного создания в списке перед собственным стоит
# чужой маршрут в том же VPC с той же подсетью. Проверяем точный ID удаления.
world route
net_steps interrupted net_create_group test-zone >"$FAKE_DIR/out" 2>&1
net_steps interrupted cleanup_net_group >>"$FAKE_DIR/out" 2>&1
check_actions "$own_group_delete"$'\n'
: >"$FAKE_DIR/actions"
net_steps normal route_steps shared-vpc vm-owned iface-owned >"$FAKE_DIR/out" 2>&1
check_actions "$own_route_delete"$'\n'

# При явном отказе на первой подсети пробуем вторую. При неясном
# исходе остаётся начальная квитанция, повтор и удаление запрещены.
while read -r name rc reason message; do
	world "route-$name"
	fake_evo_answer vpc_route_create 1 0 "$(<"$FAKE_DIR/vpc_route_create.0.json")"
	fake_evo_answer vpc_route_create 0 "$rc" "$(jq -nc --arg reason "$reason" --arg message "$message" '{error:{$reason,$message}}')"
	if [[ $name == retry-* ]]; then
		net_steps interrupted route_steps shared-vpc vm-owned iface-owned >"$FAKE_DIR/out" 2>&1
		diff -u <(printf 'subnet=198.18.255.0/24\nsubnet=10.255.255.0/24\n') "$FAKE_DIR/route-cidrs"
		check_actions "$own_route_delete"$'\n'
	else
		if net_steps interrupted route_steps shared-vpc vm-owned iface-owned >"$FAKE_DIR/out" 2>&1; then
			echo "$name: ждали отказ без повтора"; exit 1
		fi
		diff -u <(echo 'subnet=198.18.255.0/24') "$FAKE_DIR/route-cidrs"
		jq -e '.vpc == "shared-vpc" and .operation == "" and .route == "" and .seen == false' "$FAKE_DIR/$prefix-route.json" >/dev/null
		check_actions ''
	fi
done <<'EOF'
retry-ru 5 API_ERROR vpc_route_create: создание маршрута: Cloud.ru отклонил запрос (vpc API 400). Ответ облака: «конфликт»
retry-en 5 API_ERROR create route: vpc API 409: conflict
retry-usage 1 USAGE destination taken
timeout 5 API_ERROR create route: vpc API 408: request timed out
limit 5 API_RATE_LIMITED vpc API 429: too many requests
limit-ru 5 API_RATE_LIMITED создание маршрута: Cloud.ru отклонил запрос (vpc API 429).
server 5 API_ERROR создание маршрута: Cloud.ru отклонил запрос (vpc API 500). Ответ облака: «vpc API 400: конфликт»
network 1 API_UNREACHABLE create route: connection reset
other 5 API_ERROR create route: compute API 400: vpc API 400: conflict
unknown 5 API_ERROR HTTP 400
EOF

# Потерянный ответ POST: инструмент может вернуть ID, найденный по подсети.
# Без операции создания такое совпадение не даёт права на удаление.
world lost
fake_evo_answer vpc_route_create 0 0 '{"status":"created","route_id":"foreign-route"}'
if net_steps normal route_steps shared-vpc vm-owned iface-owned >"$FAKE_DIR/out" 2>&1; then
	echo 'ждали отказ при непроверенной принадлежности маршрута'; exit 1
fi
check_actions ''

# Страховка другого шага CI, на том же runner. Старые группы, маршруты и
# соседняя попытка остаются на месте. Повтор уже завершённой уборки безопасен.
world sweep
net_steps interrupted create_receipts >"$FAKE_DIR/out" 2>&1
"$here/cloud-live.sh" sweep "$prefix" net >>"$FAKE_DIR/out" 2>&1
check_actions "$own_rule_delete"$'\n'"$own_group_delete"$'\n'"$own_route_delete"$'\n'
: >"$FAKE_DIR/actions"
"$here/cloud-live.sh" sweep "$prefix" net >>"$FAKE_DIR/out" 2>&1
check_actions ''

# Отказ живой области до первого create тоже проходит через EXIT. В проекте
# есть совпадения; квитанций этого запуска нет, ни одного DELETE быть не должно.
world early
if "$here/cloud-live.sh" net >"$FAKE_DIR/out" 2>&1; then echo 'нет зоны: ждали отказ'; exit 1; fi
grep -Fq 'не найдена' "$FAKE_DIR/out"
check_actions ''

# Чужое правило появилось внутри собственной группы. Удаление группы целиком
# снесло бы и его: группа остаётся, уборка сообщает о незавершённости.
world mixed
net_steps interrupted net_create_group test-zone >"$FAKE_DIR/out" 2>&1
touch "$FAKE_DIR/foreign-in-sg"
if "$here/cloud-live.sh" sweep "$prefix" net >>"$FAKE_DIR/out" 2>&1; then
	echo 'ждали ошибку уборки группы с чужим правилом'; exit 1
fi
check_actions ''

# Неполный список и неверный тип счётчика не позволяют удалить группу.
for pagination_error in incomplete-page invalid-total; do
	world "$pagination_error"
	net_steps interrupted net_create_group test-zone >"$FAKE_DIR/out" 2>&1
	touch "$FAKE_DIR/$pagination_error"
	if "$here/cloud-live.sh" sweep "$prefix" net >>"$FAKE_DIR/out" 2>&1; then
		echo "ждали ошибку пагинации: $pagination_error"; exit 1
	fi
	check_actions ''
done

# Гонка: чужое правило с тем же портом и адресом появляется в собственной
# группе между проверкой принадлежности и удалением. Свое правило (если есть)
# снимается строго по ID, а чужое правило и сама группа сохраняются.
world race
net_steps interrupted create_receipts >"$FAKE_DIR/out" 2>&1
touch "$FAKE_DIR/inject-foreign-after-rules"
if "$here/cloud-live.sh" sweep "$prefix" net >>"$FAKE_DIR/out" 2>&1; then
	echo 'ждали отказ уборки при появлении чужого правила после проверки'; exit 1
fi
[ -f "$FAKE_DIR/own-sg" ] && [ -f "$FAKE_DIR/foreign-in-sg" ] || { echo 'гонка: удалена группа или чужое правило'; exit 1; }
check_actions "$own_rule_delete"$'\n'"$own_route_delete"$'\n'

world race_no_rule
net_steps interrupted net_create_group test-zone >"$FAKE_DIR/out" 2>&1
touch "$FAKE_DIR/inject-foreign-on-second-sg-get"
if "$here/cloud-live.sh" sweep "$prefix" net >>"$FAKE_DIR/out" 2>&1; then
	echo 'ждали отказ уборки при появлении чужого правила перед DELETE группы'; exit 1
fi
[ -f "$FAKE_DIR/own-sg" ] && [ -f "$FAKE_DIR/foreign-in-sg" ] || { echo 'гонка без своего правила: удалена группа или чужое правило'; exit 1; }
check_actions ''

# Граница HTTP без ETag: отказ сервера (HTTP 409) при DELETE, сбой повторного
# чтения правил, подмена ID в квитанции на чужую группу и привязанная группа
# завершают уборку с ошибкой и оставляют саму группу и чужие правила
# нетронутыми.
world delete_409
net_steps interrupted net_create_group test-zone >"$FAKE_DIR/out" 2>&1
touch "$FAKE_DIR/delete-sg-409"
if "$here/cloud-live.sh" sweep "$prefix" net >>"$FAKE_DIR/out" 2>&1; then
	echo 'ждали ошибку уборки при HTTP 409 на DELETE группы'; exit 1
fi
[ -f "$FAKE_DIR/own-sg" ] || { echo 'HTTP 409: группа не должна удаляться'; exit 1; }
check_actions "$own_group_delete"$'\n'

# К моменту HTTP 500 на втором чтении правил удалено только своё правило
# прогона; затем cleanup_net_group возвращает ошибку, а маршрут удаляется
# по ID уже в следующем sweep, при этом сама группа безопасности и чужие
# правила сохраняются.
world second_rules_500
net_steps interrupted create_receipts >"$FAKE_DIR/out" 2>&1
touch "$FAKE_DIR/fail-second-rules-get"
if "$here/cloud-live.sh" sweep "$prefix" net >>"$FAKE_DIR/out" 2>&1; then
	echo 'ждали ошибку уборки при сбое повторного чтения правил'; exit 1
fi
[ -f "$FAKE_DIR/own-sg" ] || { echo 'сбой чтения правил: группа не должна удаляться'; exit 1; }
check_actions "$own_rule_delete"$'\n'"$own_route_delete"$'\n'

world foreign_receipt
net_steps interrupted net_create_group test-zone >"$FAKE_DIR/out" 2>&1
printf '{"group":"foreign-sg","defaults":[]}\n' >"$FAKE_DIR/evo-e2e-net-$RUN.sg.json"
if "$here/cloud-live.sh" sweep "$prefix" net >>"$FAKE_DIR/out" 2>&1; then
	echo 'ждали отказ при чужой группе в квитанции'; exit 1
fi
check_actions ''

world attached_sg
net_steps interrupted net_create_group test-zone >"$FAKE_DIR/out" 2>&1
touch "$FAKE_DIR/own-sg-attached"
if "$here/cloud-live.sh" sweep "$prefix" net >>"$FAKE_DIR/out" 2>&1; then
	echo 'ждали отказ при наличии интерфейсов на группе'; exit 1
fi
[ -f "$FAKE_DIR/own-sg" ] || { echo 'attached_sg: группа не должна удаляться'; exit 1; }
check_actions ''

# Отсутствие security_group_id, created_rules или deleted_rules в ответах
# open_ports/close_ports (включая повторные вызовы) должно проваливать
# net_ports без эвристики по порту и без подстановки пустого массива.
for omit_case in omit-open-sg-id omit-open-created omit-repeat-open-sg-id omit-repeat-open-created \
	omit-close-sg-id omit-close-deleted omit-repeat-close-sg-id omit-repeat-close-deleted; do
	world "$omit_case"
	touch "$FAKE_DIR/$omit_case"
	if net_steps normal net_ports test-zone >"$FAKE_DIR/out" 2>&1; then
		echo "ждали отказ net_ports при $omit_case"; exit 1
	fi
	grep -Fq 'FAIL' "$FAKE_DIR/out" || { echo "нет FAIL в выводе при $omit_case"; exit 1; }
	case "$omit_case" in
	omit-open-*)
		! grep -Fq 'close_ports' "$FAKE_DIR/actions" || { echo "$omit_case: close_ports не должен запускаться"; exit 1; }
		;;
	omit-repeat-open-*)
		[ "$(grep -Fc 'open_ports' "$FAKE_DIR/actions")" = 2 ] || { echo "$omit_case: ждали два вызова open_ports"; exit 1; }
		grep -Fq 'open_ports повтор' "$FAKE_DIR/out" || { echo "$omit_case: ждали FAIL на повторе open_ports"; exit 1; }
		! grep -Fq 'close_ports' "$FAKE_DIR/actions" || { echo "$omit_case: close_ports не должен запускаться"; exit 1; }
		;;
	omit-close-*)
		! grep -Fq -- '--dry-run tools call close_ports' "$FAKE_DIR/actions" || { echo "$omit_case: повтор close_ports не должен запускаться"; exit 1; }
		;;
	omit-repeat-close-*)
		grep -Fq -- '--dry-run tools call close_ports' "$FAKE_DIR/actions" || { echo "$omit_case: ждали повтор close_ports"; exit 1; }
		grep -Fq 'close_ports повтор' "$FAKE_DIR/out" || { echo "$omit_case: ждали FAIL на повторе close_ports"; exit 1; }
		;;
	esac
done

# Ошибка jq (код 5) при проверке принадлежности правила должна немедленно
# прерывать уборку без единого вызова DELETE.
world jq_exit_5
net_steps interrupted create_sg_rule_receipt >"$FAKE_DIR/out" 2>&1
real_jq=$(command -v jq)
mkdir -p "$work/jq5"
cat >"$work/jq5/jq" <<EOF
#!/usr/bin/env bash
case " \$* " in
*'any(.[]; .id == \$r)'*) exit 5 ;;
esac
exec "$real_jq" "\$@"
EOF
chmod +x "$work/jq5/jq"
if PATH="$work/jq5:$PATH" "$here/cloud-live.sh" sweep "$prefix" net >>"$FAKE_DIR/out" 2>&1; then
	echo 'ждали отказ уборки при коде 5 от jq'; exit 1
fi
[ -f "$FAKE_DIR/own-sg" ] && [ -f "$FAKE_DIR/own-rule" ] || { echo 'jq=5: удалена группа или правило'; exit 1; }
check_actions ''
echo 'cloud-live net cleanup: ok'

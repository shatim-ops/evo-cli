#!/usr/bin/env bash
# Проверка области ops cloud-live.sh (пробы графика 1.9, вход probes) на
# поддельном evo и заглушке curl, без облака: проба шлёт запросы по описи
# docs/internal/probes/requests-1.9.md в заданном порядке, убирает за собой
# и при отказе платформы не идёт дальше; уборка области находит и удаляет
# вид ресурса пробы (ось 3: проба без уборки своего вида не запускается).
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin"
# shellcheck source-path=SCRIPTDIR source=fake_evo.sh
. "$here/fake_evo.sh"
fake_evo_install "$tmp/bin"
# Заглушка curl: «МЕТОД URL» — в $FAKE_DIR/calls; ответ — по первой строке
# $FAKE_DIR/http, чей образец (МЕТОД и окончание пути, glob) подходит:
# «МЕТОД ОБРАЗЕЦ КОД [ТЕЛО]»; «МЕТОД!» — строка на один запрос (следующий
# такой же запрос получит следующую подходящую строку: состояния по
# очереди; код 000 — обрыв без ответа; ТЕЛО «-» — пустое тело). Нет подходящей — так же по $FAKE_DIR/http.default (пустые
# списки копий и планов для уборки области); нет и там — 404 с телом {}.
# Заголовки ответа — строки $FAKE_DIR/http.h «МЕТОД ОБРАЗЕЦ ЗАГОЛОВОК», чей
# образец подходит (все такие, по порядку).
cat >"$tmp/bin/curl" <<'FAKE'
#!/usr/bin/env bash
out=/dev/stdout url= method=GET hdr=
while [ $# -gt 0 ]; do
	case $1 in
	-o) out=$2; shift ;; -D) hdr=$2; shift ;; -X) method=$2; shift ;; -w | -H | -m) shift ;;
	@-) cat >"$FAKE_DIR/body" ;; https://*) url=$1 ;;
	esac
	shift
done
# Тело запроса — ещё и в body.<МЕТОД>.<путь через точки> (последнее).
p=${url#https://compute.api.cloud.ru/api/v1/}
[ ! -s "$FAKE_DIR/body" ] || cp "$FAKE_DIR/body" "$FAKE_DIR/body.$method.$(printf '%s' "${p%%\?*}" | tr / .)"
[ ! -s "$FAKE_DIR/body" ] || { cat "$FAKE_DIR/body"; echo; } >>"$FAKE_DIR/bodies"
! grep -q remote_security_group_id "$FAKE_DIR/body" 2>/dev/null || cp "$FAKE_DIR/body" "$FAKE_DIR/body.$method.$(printf '%s' "${p%%\?*}" | tr / .).group"
: >"$FAKE_DIR/body"
case "$url" in */auth/token) printf '{"access_token":"tok"}'; exit 0 ;; esac
echo "$method ${url#https://compute.api.cloud.ru/api/v1}" >>"$FAKE_DIR/calls"
if [ -n "$hdr" ]; then
	: >"$hdr"
	while read -r m pat h; do
		# shellcheck disable=SC2254 # образец — glob
		case "$method ${url#https://compute.api.cloud.ru/api/v1}" in "$m "$pat) printf '%s\r\n' "$h" >>"$hdr" ;; esac
	done < <(cat "$FAKE_DIR/http.h" 2>/dev/null)
fi
code=404 body='{}' i=0
while read -r m pat c b; do
	i=$((i + 1))
	once=0
	case "$m" in *!) once=1 m=${m%!} ;; esac
	[ "$once" = 0 ] || ! grep -qx "$i" "$FAKE_DIR/http.used" 2>/dev/null || continue
	# shellcheck disable=SC2254 # образец — glob
	case "$method ${url#https://compute.api.cloud.ru/api/v1}" in "$m "$pat)
		code=$c
		body=${b:-{\}}
		[ "$once" = 0 ] || echo "$i" >>"$FAKE_DIR/http.used"
		break
		;;
	esac
done < <(cat "$FAKE_DIR/http" "$FAKE_DIR/http.default" 2>/dev/null)
[ "$body" != - ] || body=
# Код 000 — curl не получил ответа: тела нет, код выхода 56 (обрыв).
[ "$code" != 000 ] || { printf '000'; exit 56; }
printf '%s' "$body" >"$out"
printf '%s' "$code"
FAKE
chmod +x "$tmp/bin/curl"
# Разовый ключ пробы (vm_meta) — без настоящего ssh-keygen.
cat >"$tmp/bin/ssh-keygen" <<'FAKE'
#!/usr/bin/env bash
while [ $# -gt 0 ]; do case $1 in -f) : >"$2"; echo "ssh-ed25519 AAAA evo-probe" >"$2.pub"; shift ;; esac; shift; done
FAKE
chmod +x "$tmp/bin/ssh-keygen"
export PATH="$tmp/bin:$PATH" KEY_ID=k SECRET=s PROJECT=p RUN=r7a1 GITHUB_RUN_NUMBER=7 GITHUB_RUN_ATTEMPT=1 ZONE=ru.AZ-2 GITHUB_STEP_SUMMARY=/dev/null PROBE_PAUSE=0 PROBE_WAIT_TWICE=1 SWEEP_PAUSE=1 API_RETRY_PAUSE=0
fail=0
n=0
RM=https://resource-manager.api.cloud.ru/v1
world() {
	n=$((n + 1))
	export FAKE_DIR="$tmp/w$n" RUNNER_TEMP="$tmp/w$n"
	mkdir "$FAKE_DIR"
	fake_evo_answer list_zones 0 0 '{"zones":[{"id":"z2","name":"ru.AZ-2"}]}'
	fake_evo_answer vm_list 0 0 '{"vms":[]}'
	fake_evo_answer list_floating_ips 0 0 '{"floating_ips":[]}'
	fake_evo_answer disk_list 0 0 '{"disks":[]}'
	fake_evo_answer list_subnets 0 0 '{"subnets":[]}'
	printf '%s\n' 'GET /backups[?]* 200 {"items":[],"total":0}' 'GET /protection-plans[?]* 200 {"items":[],"total":0}' \
		"GET $RM/tags[?]* 200 {\"tags\":[]}" >"$FAKE_DIR/http.default"
}
# Уборка области читает списки планов защиты, копий и тегов (виды pplan,
# backup и tag) дважды: в цикле удаления и при проверке остатков. Запрос к
# «Менеджеру ресурсов» заглушка пишет с хостом: он не Compute.
TAGS="GET $RM/tags?projectId=p&pageSize=100;"
SW1="GET /protection-plans?project_id=p&limit=1000;GET /backups?project_id=p&limit=1000;$TAGS"
SW="$SW1$SW1"
want() { if [ "$2" != "$3" ]; then printf 'FAIL %s\n  got:  %s\n  want: %s\n' "$1" "$2" "$3"; fail=1; fi; }
calls() { tr '\n' ';' <"$FAKE_DIR/calls"; }

world
(
	# shellcheck source=/dev/null
	. <(sed -n '/^disk_card() {/,/^}/p' "$here/cloud-live.sh")
	export data=d1 prefix=evo-e2e-disk-r7a1 vid=vm1 vm=evo-e2e-disk-r7a1-vm
	markers='["id","name","state","zone","disk_type","vms"]'
	base=$(jq -nc --arg name "$prefix-data" --arg z "$ZONE" --argjson labels "$markers" '{
		id:"d1",name:$name,disk_type:"SSD",zone:$z,size_gb:10,state:"available",
		bootable:false,vms:[],_untrusted:$labels}')
	fake_evo_answer disk_get 0 0 "$base"
	disk_card created 10 || exit 1
	for bad in '.id="other"' '.zone="other"' '.size_gb=20' 'del(.vms)' '._untrusted=[]'; do
		fake_evo_answer disk_get 0 0 "$(jq "$bad" <<<"$base")"
		if disk_card created 10; then exit 1; fi
	done
	attached=$(jq --arg vm "$vm" '.state="in_use" | .vms=[{id:"vm1",name:$vm}]' <<<"$base")
	fake_evo_answer disk_get 0 0 "$attached"
	disk_card attached 10 || exit 1
	fake_evo_answer disk_get 0 0 "$(jq '.vms[0].id="other"' <<<"$attached")"
	if disk_card attached 10; then exit 1; fi
	fake_evo_answer disk_get 0 0 "$(jq '.size_gb=20' <<<"$attached")"
	disk_card attached 20 || exit 1
	fake_evo_answer disk_get 0 0 "$(jq '.size_gb=20' <<<"$base")"
	disk_card detached 20
) >"$FAKE_DIR/card-output" 2>&1 || { echo "FAIL: предикаты disk_get"; fail=1; }

world
(
	# shellcheck source=/dev/null
	. <(sed -n '/^registry_card() {/,/^}/p' "$here/cloud-live.sh")
	base='{"id":"reg1","name":"fixture","registryType":"DOCKER","status":"ACTIVE","isPublic":false,"projectId":"p","_untrusted":["id","name","registryType","status","isPublic","projectId"]}'
	fake_evo_answer ar_get 0 0 "$base"
	registry_card reg1 fixture || exit 1
	for bad in '.id="other"' '.projectId="other"' '.isPublic=true' 'del(.registryType)' '.status="CREATING"' '._untrusted=[]'; do
		fake_evo_answer ar_get 0 0 "$(jq "$bad" <<<"$base")"
		if registry_card reg1 fixture; then exit 1; fi
	done
) >"$FAKE_DIR/card-output" 2>&1 || { echo "FAIL: предикаты ar_get"; fail=1; }

# Реестр, публикация одного манифеста и повтор после отказа в создании.
# Остановка приложения проходит только после ответа команды и независимой карточки.
world
if ! bash -c 'source /dev/stdin' "$here/cloud-live.sh" ca <<'CA_STOP_TEST'
source <(sed '/^case "\$area" in$/,$d' "$0")
trap 'rm -rf "$tmp"' EXIT
source "$here/fake_evo.sh"
reg="evo-e2e-ca-$RUN"
app="$prefix-app"
fake_evo_answer ar_create 0 0 '{"operation_id":"op","registry_id":"reg"}'
fake_evo_answer ar_operation 0 0 '{"done":true,"resourceId":"reg"}'
fake_evo_answer ar_list 0 0 "$(jq -nc --arg n "$reg" '{registries:[{id:"reg",name:$n}]}')"
fake_evo_answer ar_get 0 0 "$(jq -nc --arg n "$reg" '{id:"reg",name:$n,registryType:"DOCKER",isPublic:false,status:"ACTIVE",_untrusted:["id","name","registryType","isPublic","status"]}')"
fake_evo_answer ca_logs 0 0 '{"logs":["ready"]}'
for tool in ca_deploy ca_start ca_delete ar_delete; do fake_evo_answer "$tool" 0 0 '{}'; done
cat >"$tmp/docker" <<'DOCKER'
#!/bin/sh
case "$1" in
	login) cat >/dev/null ;;
	pull|push) echo "$*" >>"$FAKE_DIR/images" ;;
esac
DOCKER
chmod +x "$tmp/docker"
export PATH="$tmp:$PATH"
probe_ar_pages() { :; }
# Две попытки чтения реестра, одна для ca_stopped, без обращения к ingress и ожидания удаления.
poll() {
	case "$3" in
	app_up|gone) return 0 ;;
	registry_card) shift 2; "$@" || "$@" ;;
	*) shift 2; "$@" ;;
	esac
}
sleep() { echo "$1" >>"$FAKE_DIR/pauses"; }

check_stop() {
	local stop_rc=$1 stop_status=$2 card_name=$3 card_status=$4 expected=$5 actual=0 marks=0 reads=0
	local stop_body='{"error":{"reason":"API_ERROR"}}'
	if [[ $stop_rc == 0 ]]; then
		stop_body=$(jq -nc --arg n "$app" --arg s "$stop_status" '{name:$n,action:"stop",status:$s}')
	fi
	fake_evo_answer ca_stop 0 "$stop_rc" "$stop_body"
	fake_evo_answer ca_get 0 0 "$(jq -nc --arg n "$card_name" --arg s "$card_status" '{name:$n,status:$s}')"
	covered=()
	: >"$FAKE_DIR/evo-calls"
	area_ca >"$FAKE_DIR/out" 2>&1 || actual=$?
	[[ $stop_rc != 0 || $stop_status == waiting ]] || reads=1
	[[ " ${covered[*]} " != *' ca_stop '* ]] || marks=1
	grep -qx 'ca_stop yes=1' "$FAKE_DIR/evo-calls" &&
		[[ $(grep -cx 'ca_get yes=0' "$FAKE_DIR/evo-calls" || true) == "$reads" && $actual == "$expected" && $marks == "$((1-expected))" ]] ||
		{ echo "FAIL ca_stop ($stop_rc/$stop_status, $card_name/$card_status): код $actual, покрытие $marks"; return 1; }
}
check_stop 5 ok "$app" stopped 1
check_stop 0 waiting "$app" stopped 1
check_stop 0 stopping "$app" running 1
check_stop 0 stopping "$app" for_suspend 1
check_stop 0 ok other STOPPED 1
check_stop 0 ok other SUSPENDED 1
check_stop 0 ok "$app" stopped 0
check_stop 0 stopping "$app" STOPPED 0
check_stop 0 ok "$app" suspended 0
check_stop 0 stopping "$app" SUSPENDED 0

# Прогоняем area_ca до конца с готовыми ответами ca_stop и ca_get.
card=$(cat "$FAKE_DIR/ar_get.0.json")
fake_evo_answer ar_get 0 0 "$(jq '.status="CREATING"' <<<"$card")"
fake_evo_answer ar_get 1 0 "$card"
echo 0 >"$FAKE_DIR/.n.ar_get"
: >"$FAKE_DIR/images"
empty='{"containers":[]}'
invalid='ca_deploy: container-apps API 400: Container image is invalid'
refusal() { jq -nc --arg m "$1" '{error:{reason:"API_ERROR",message:$m}}'; }
check_deploy() {
	local label=$1 expected=$2 attempts=$3 actual=0 marks=0 calls
	fake_evo_answer ca_list 0 0 "$4"
	fake_evo_answer ca_deploy 0 5 "$(refusal "$5")"
	echo 0 >"$FAKE_DIR/.n.ca_deploy"
	: >"$FAKE_DIR/evo-calls"
	: >"$FAKE_DIR/pauses"
	covered=() failed=0
	area_ca >"$FAKE_DIR/out" 2>&1 || actual=$?
	calls=$(grep -cx 'ca_deploy yes=1' "$FAKE_DIR/evo-calls" || true)
	[[ " ${covered[*]} " != *' ca_deploy '* ]] || marks=1
	[[ $actual == "$expected" && $failed == "$expected" && $calls == "$attempts" && $marks == "$((1-expected))" ]] ||
		{ echo "FAIL ca_deploy ($label): код $actual, попыток $calls из $attempts, покрытие $marks"; return 1; }
}
fake_evo_answer ca_deploy 1 5 "$(refusal 'ca_deploy: Cloud.ru отклонил запрос (container-apps API 400). Ответ облака: «Container image is invalid»')"
fake_evo_answer ca_deploy 2 0 '{"status":"deploying"}'
check_deploy 'образ стал доступен' 0 3 "$empty" "$invalid"
[[ $(grep -cx 'ar_get yes=0' "$FAKE_DIR/evo-calls") == 2 && $(cat "$FAKE_DIR/pauses") == $'10\n10' ]] ||
	{ echo "FAIL: ожидание реестра и образа"; exit 1; }
grep -Fxq 'pull -q --platform linux/amd64 nginxinc/nginx-unprivileged:alpine' "$FAKE_DIR/images" &&
	grep -Fxq "push -q --platform linux/amd64 $reg.cr.cloud.ru/evo-e2e:live" "$FAKE_DIR/images" ||
	{ echo "FAIL: нужна одна платформа при pull и push"; exit 1; }
fake_evo_answer ca_deploy 2 5 "$(refusal "$invalid")"
check_deploy 'предел повторов' 1 3 "$empty" "$invalid"
check_deploy 'имя занято' 1 1 "$(jq -nc --arg n "$app" '{containers:[{name:$n}]}')" "$invalid"
check_deploy 'неполный список' 1 1 '{"containers":[],"partial":true}' "$invalid"
check_deploy 'другой отказ' 1 1 "$empty" 'ca_deploy: container-apps API 400: Port is invalid'
check_deploy 'цитата в ошибке операции' 1 1 "$empty" "ca_deploy: operation failed: $invalid"
check_deploy 'нет ответа' 1 1 "$empty" 'ca_deploy: timeout'
for status in 408 429 500; do
	check_deploy "$status" 1 1 "$empty" "${invalid/400/$status}"
done
# При недоступной карточке не публикуем образ и выводим только класс ошибки.
fake_evo_answer ar_get 1 5 "$(refusal 'PRIVATE_REGISTRY_DETAIL')"
: >"$FAKE_DIR/images"
if area_ca >"$FAKE_DIR/out" 2>&1 || [[ -s $FAKE_DIR/images ]] ||
	! grep -q 'ar_get.*API_ERROR' "$FAKE_DIR/out" || grep -q PRIVATE_REGISTRY_DETAIL "$FAKE_DIR/out"; then
	echo "FAIL: ar_get не подтвердил реестр"; exit 1
fi
CA_STOP_TEST
then fail=1; fi

world
(
	# shellcheck source=/dev/null
	. <(sed -n '/^s3_removed() {/,/^}/p' "$here/cloud-live.sh")
	bucket=fixture-bucket
	fake_evo_answer s3_get 0 4 '{"error":{"reason":"NOT_FOUND"}}'
	empty='{"bucket":"fixture-bucket","count":0,"objects":null}'
	fake_evo_answer s3_ls 0 0 "$empty"
	s3_removed "$bucket" || exit 1
	for bad in '{}' '{"bucket":"fixture-bucket","objects":[]}' '{"bucket":"fixture-bucket","count":"0","objects":[]}' '{"bucket":"other","count":0,"objects":null}'; do
		fake_evo_answer s3_ls 0 0 "$bad"
		if s3_removed "$bucket"; then exit 1; fi
	done
	fake_evo_answer s3_ls 0 0 "$empty"
	fake_evo_answer s3_get 0 0 '{"content":"still here"}'
	if s3_removed "$bucket"; then exit 1; fi
) >"$FAKE_DIR/check-output" 2>&1 || { echo "FAIL: подтверждение s3_rm"; fail=1; }

world
for tool in secret_create secret_add_version secret_get secret_delete cert_get cert_versions cert_usage cert_delete; do
	fake_evo_answer "$tool" 0 0 '{}'
done
fake_evo_answer secret_value 0 4 '{"error":{"reason":"NOT_FOUND"}}'
fake_evo_answer secret_list 0 0 '{"secrets":[]}'
fake_evo_answer cert_list 0 0 '{"certificates":[]}'
fake_evo_answer cert_import 0 0 '{"status":"imported","certificate":{"id":"fixture-cert"}}'
fake_evo_answer cert_private_key 0 5 '{"error":{"reason":"API_ERROR"}}'
for tool in cert_renew cert_issue_le; do
	fake_evo_answer "$tool" 0 5 '{"error":{"reason":"API_ERROR","message":"certmanager API 400: fixture refused"}}'
done
PROJECT='' "$here/cloud-live.sh" secrets >"$FAKE_DIR/out" 2>&1 || true
want "выведена сводка покрытия" "$(grep -c '^прошли изменяющие инструменты' "$FAKE_DIR/out")" 1
for tool in cert_renew cert_issue_le; do
	want "виден ожидаемый отказ $tool" "$(grep -c "^$tool .*не покрыто" "$FAKE_DIR/out")" 1
	want "проверен отказ $tool" "$(grep -c "^$tool yes=1" "$FAKE_DIR/evo-calls")" 1
	want "отказ $tool не даёт покрытия" "$(grep '^прошли изменяющие инструменты' "$FAKE_DIR/out" | grep -cw "$tool" || true)" 0
done

# Успешный повтор стека обязан сохранить единственную ВМ первоначального задания.
for case_vm in same duplicate replaced; do
	world
	fake_evo_answer stack_plan 0 1 '{"error":{"reason":"USAGE"}}'
	fake_evo_answer stack_plan 1 0 '{"job_id":"test-stack","steps":[1],"cost":{}}'
	fake_evo_answer stack_apply 0 0 '{"job_id":"test-stack","status":"done"}'
	fake_evo_answer stack_apply 1 0 '{"job_id":"test-stack","status":"done","unchanged":true}'
	fake_evo_answer stack_destroy 0 0 '{"status":"destroyed","deleted":[1],"deleting":[]}'
	fake_evo_answer stack_status 0 0 '{"status":"destroyed"}'
	fake_evo_answer secret_list 0 0 '{"secrets":[{"path":"evo-e2e-stack-r7a1/token"}]}'
	fake_evo_answer secret_list 1 0 '{"secrets":[]}'
	fake_evo_answer lb_list 0 0 '{"load_balancers":[]}'
	fake_evo_answer tg_list 0 0 '{"target_groups":[]}'
	one='{"vms":[{"name":"evo-e2e-stack-r7a1-vm","id":"vm-before"}]}'
	after=$one expected=0
	case "$case_vm" in
	duplicate) after=$(jq '.vms += [.vms[0] | .id="vm-extra"]' <<<"$one"); expected=1 ;;
	replaced) after=$(jq '.vms[0].id="vm-after"' <<<"$one"); expected=1 ;;
	esac
	fake_evo_answer vm_list 0 0 "$one"
	fake_evo_answer vm_list 1 0 "$after"
	fake_evo_answer vm_list 2 0 '{"vms":[]}'
	rc=0
	"$here/cloud-live.sh" stack >"$FAKE_DIR/out" 2>&1 || rc=$?
	want "stack_apply $case_vm: код" "$rc" "$expected"
	want "stack_apply $case_vm: повтор исполнен" "$(grep -c '^stack_apply yes=1' "$FAKE_DIR/evo-calls")" 2
	want "stack_apply $case_vm: покрытие" "$(grep '^прошли изменяющие инструменты' "$FAKE_DIR/out" | grep -cw stack_apply || true)" "$((1-expected))"
done

# Превью и подтверждение работают на одной собственной зоне. Вторая связь
# нужна только фикстуре: доказать, что случайное снятие всех связей заметно.
dns_check() (
	local scenario=$1
	local zone=zone1 vpc=vpc1 domain=evo-e2e-dns-r7a1.test.
	local calls="$FAKE_DIR/unlink.calls"
	# shellcheck source-path=SCRIPTDIR source=cloud_live_dns.sh
	. "$here/cloud_live_dns.sh"
	safe_id() { [[ $1 =~ ^[a-zA-Z0-9-]+$ ]]; }
	poll() { shift 2; "$@"; }
	opwait() { [[ $1 == dns && $2 == op1 ]]; }
	fake_evo_answer dns_zone_get 0 0 '{"id":"zone1","domain":"evo-e2e-dns-r7a1.test.","projectId":"p","linkedVpcIds":["vpc2","vpc1"]}'
	local remaining='["vpc2"]'
	[ "$scenario" != lost ] || remaining='[]'
	fake_evo_answer dns_zone_get 1 0 "$(jq -nc --argjson links "$remaining" '{id:"zone1",domain:"evo-e2e-dns-r7a1.test.",projectId:"p",linkedVpcIds:$links}')"
	export DNS_FIXTURE=$scenario
	fake_evo_run dns <<'DNSCLI'
#!/usr/bin/env bash
case "$*" in
"--dry-run --json dns zone-unlink zone1 --vpc-id vpc1")
	remaining='["vpc2"]'
	[ "$DNS_FIXTURE" != wrong ] || remaining='[]'
	jq -nc --argjson left "$remaining" '{status:"dry_run",preview:{details:{status:"confirmation_required",project_id:"p",target:{zone_id:"zone1",vpc_id:"vpc1",remaining_vpc_ids:$left}}}}'
	;;
"--yes --json dns zone-unlink zone1 --vpc-id vpc1")
	echo write >>"$FAKE_DIR/unlink.calls"
	echo '{"status":"unlinking","zone_id":"zone1","vpc_id":"vpc1","operation_id":"op1"}'
	;;
*) exit 1 ;;
esac
DNSCLI
	mcp_call() {
		[ "$1" = dns_zone_unlink ] &&
			jq -e '.zone_id=="zone1" and .vpc_id=="vpc1" and (has("confirmed")|not)' <<<"$2" >/dev/null || return 1
		echo repeat >>"$calls"
		local status=already_unlinked
		[ "$scenario" != repeat ] || status=confirmation_required
		jq -nc --arg s "$status" '{status:$s,zone_id:"zone1",vpc_id:"vpc1"}' >"$tmp/r.json"
		MCP_ISERR=false
	}
	dns_check_unlink "$zone" "$domain" "$vpc"
)
for scenario in wrong lost repeat pass; do
	world
	rc=0
	dns_check "$scenario" >"$tmp/out" 2>&1 || rc=$?
	case "$scenario" in
	wrong) want "DNS: чужое превью" "$rc" 1; want "DNS: записей" "$(cat "$FAKE_DIR/unlink.calls" 2>/dev/null || true)" "" ;;
	lost) want "DNS: потеря второй связи" "$rc" 1; want "DNS: остановка после GET" "$(cat "$FAKE_DIR/unlink.calls")" write ;;
	repeat) want "DNS: повтор не подтвердил идемпотентность" "$rc" 1; want "DNS: записей при повторе" "$(grep -c '^write$' "$FAKE_DIR/unlink.calls")" 1 ;;
	pass) want "DNS: независимое подтверждение" "$rc" 0; want "DNS: одна запись и повтор" "$(tr '\n' ' ' <"$FAKE_DIR/unlink.calls")" 'write repeat ' ;;
	esac
	if grep -Eq 'zone1|vpc[12]|evo-e2e-dns-' "$tmp/out"; then echo "FAIL: DNS опубликовал параметры"; fail=1; fi
done

# Значение маски остаётся данными одной команды раннера.
(
	# shellcheck source=/dev/null
	. <(sed -n '/^mask() {/,/^}/p' "$here/cloud-live.sh")
	mask $'a%\r\nb'
) >"$tmp/mask"
want "маска состоит из одной строки" "$(cat "$tmp/mask")" '::add-mask::a%25%0D%0Ab'

# Недопустимый адрес или ID не должен доходить даже до диагностики.
world
mkdir "$tmp/transport"
cat >"$tmp/transport/timeout" <<'STUB'
#!/usr/bin/env bash
echo called >>"$FAKE_DIR/connect"
exit 124
STUB
chmod +x "$tmp/transport/timeout"
for addr in "bad'host" 169.254.169.254 127.0.0.1 2130706433 ::1; do
	PATH="$tmp/transport:$PATH" "$here/ssh_diag.sh" vm1 "$addr" >/dev/null 2>&1 || true
done
PATH="$tmp/transport:$PATH" "$here/ssh_diag.sh" "bad'id" 203.0.113.1 >/dev/null 2>&1 || true
if [[ -f $FAKE_DIR/connect || -f $FAKE_DIR/evo-calls ]]; then
	echo "FAIL: диагностика использовала недопустимый адрес или ID"
	exit 1
fi

# У ingress только HTTPS и проверенный числовой адрес. DNS, curl и TCP
# подменены: даже сломанная проверка не выйдет из локального теста.
python3 - "$here/cloud_endpoint.py" <<'PYTEST'
import runpy
import sys
from unittest.mock import patch

probe = runpy.run_path(sys.argv[1])
url = "https://app.containerapps.ru"
legacy = "https://app.containers.cloud.ru"
with patch("socket.getaddrinfo") as lookup, patch("subprocess.run") as request:
    for invalid in ("https://containerapps.ru", "https://containers.cloud.ru",
                    "http://app.containerapps.ru", url + "/tail", url + ":8443",
                    url + "@evil.example", "https://evilcontainerapps.ru",
                    "http://app.containers.cloud.ru", legacy + "/tail", legacy + ":8443",
                    "https://169.254.169.254", legacy + "@other.example", "bad'host"):
        try:
            probe["container_status"](invalid, "page")
        except ValueError:
            continue
        raise AssertionError(f"invalid ingress accepted: {invalid}")
    lookup.assert_not_called()
    for origin in (url, legacy):
        for ip in ("127.0.0.1", "169.254.169.254", "10.0.0.1"):
            lookup.return_value = [(None, None, None, "", (ip, 443))]
            try:
                probe["container_status"](origin, "page")
            except ValueError:
                continue
            raise AssertionError(f"unsafe DNS answer accepted: {ip}")
    request.assert_not_called()
    lookup.return_value = [(None, None, None, "", ("203.0.113.1", 443))]
    for origin, host in ((legacy, "app.containers.cloud.ru"),
                         (url, "app.containerapps.ru"),
                         ("app.containerapps.ru", "app.containerapps.ru"),
                         ("https://App-1.ContainerApps.RU/", "app-1.containerapps.ru")):
        request.reset_mock()
        probe["container_status"](origin, "page")
        request.assert_called_once()
        args = request.call_args.args[0]
        assert args[1] == "--disable" and args[args.index("--noproxy") + 1] == "*"
        assert args[args.index("--proto") + 1] == "=https"
        assert args[args.index("--resolve") + 1] == f"{host}:443:203.0.113.1"
        assert args[args.index("--max-redirs") + 1] == "0" and args[-1] == f"https://{host}/"

for value in ("postgres://me@169.254.169.254/db", "host=127.0.0.1", "host=bad'quote",
              "postgres://me@bad'host/db", "2130706433", "host=::1"):
    try:
        probe["pg_host"](value)
    except ValueError:
        continue
    raise AssertionError("invalid database host accepted")
assert probe["pg_host"]("postgresql://me:password@pg.example/db") == "pg.example"
assert probe["pg_host"]("host=10.10.0.1 port=5432") == "10.10.0.1"
PYTEST

# Г-11: группа → пять правил и правило с группой-источником → чтение правил
# списком группы (в карточке группы правил нет — только счётчики, прогон
# 205) → повтор правила → удаление правила: повтор сразу, ожидание
# исчезновения, повтор после → то же для группы. Группы после пробы нет.
world
cat >"$FAKE_DIR/http" <<'H'
POST /security-groups 201 {"id":"sg1","name":"evo-e2e-ops-r7a1-sg"}
GET! /security-groups/sg1 200 {"id":"sg1","state":"created"}
POST /security-groups/sg1/rules 201 {"id":"rule1"}
GET! /security-groups/sg1/rules/rule1 200 {"id":"rule1","remote_ip_prefix":null,"remote_security_group":{"id":"sg1","name":"evo-e2e-ops-r7a1-sg"}}
GET! /security-groups/sg1/rules/rule1 200 {"id":"rule1","remote_ip_prefix":"0.0.0.0/0","remote_security_group":null}
GET /security-groups/sg1/rules/rule1 404
GET /security-groups/sg1/rules?limit=100 200 {"items":[{"id":"rule1","remote_ip_prefix":"0.0.0.0/0","state":"created"},{"id":"rule1","port_range":"18092:18092","remote_ip_prefix":null,"remote_security_group":{"id":"sg1","name":"evo-e2e-ops-r7a1-sg"}},{"id":"rule1","port_range":"18093:18093","remote_ip_prefix":"0.0.0.0/0","remote_security_group":null},{"id":"rule1","ip_protocol":"tcp","port_range":"1:65535","remote_ip_prefix":"198.18.255.1/32"}],"total":4}
DELETE! /security-groups/sg1/rules/rule1 204
DELETE! /security-groups/sg1/rules/rule1 422 [{"code":"security_group_rule_can_not_be_deleted_from_current_state","message":"no"}]
DELETE /security-groups/sg1/rules/rule1 404 [{"code":"security_group_rule_not_found","message":"no"}]
DELETE! /security-groups/sg1 204
DELETE! /security-groups/sg1 422 [{"code":"security_group_can_not_be_deleted_from_current_state","message":"no"}]
DELETE /security-groups/sg1 404 [{"code":"security_group_not_found","message":"no"}]
GET /security-groups/sg1 404
H
fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
rc=0
PROBES=g11 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-11: код" "$rc" 0
R=/security-groups/sg1/rules
want "Г-11: запросы по порядку" "$(calls)" "POST /security-groups;GET /security-groups/sg1;POST $R;POST $R;POST $R;POST $R;POST $R;POST $R;GET $R/rule1;POST $R;GET $R/rule1;POST $R;GET $R?limit=100;POST $R;GET $R?limit=100;DELETE $R/rule1;DELETE $R/rule1;GET $R/rule1;DELETE $R/rule1;DELETE /security-groups/sg1;DELETE /security-groups/sg1;GET /security-groups/sg1;DELETE /security-groups/sg1;$SW"
grep -q 'Г-11: готовность группы.*состояния: created' "$tmp/out" || { echo "FAIL: Г-11: готовность группы до правил не записана"; fail=1; }
grep -q 'Г-11: чтение правил.*HTTP 200, правил: 4, поля правила: \["id","remote_ip_prefix","state"\].*«весь интернет» хранится как: <ip>/0' "$tmp/out" || { echo "FAIL: Г-11: правила не прочитаны списком группы"; grep 'чтение' "$tmp/out" | sed 's/^/  | /'; fail=1; }
grep -q 'Г-11: удаление правила.*HTTP 204, повтор сразу — HTTP 422, машинный код security_group_rule_can_not_be_deleted_from_current_state.*состояния: нет (404).*повтор после исчезновения — HTTP 404, машинный код security_group_rule_not_found' "$tmp/out" || { echo "FAIL: Г-11: повтор удаления правила после исчезновения не записан"; grep 'удаление правила' "$tmp/out" | sed 's/^/  | /'; fail=1; }
grep -q 'Г-11: удаление группы.*повтор после исчезновения — HTTP 404, машинный код security_group_not_found' "$tmp/out" || { echo "FAIL: Г-11: повтор удаления группы после исчезновения не записан"; grep 'удаление группы' "$tmp/out" | sed 's/^/  | /'; fail=1; }
# Правило с группой-источником в ответе списка (по списку его узнаёт evo):
# форма источника и префикс — те же слова, что у чтения по id.
grep -q 'Г-11: чтение правил.*правило с группой-источником в списке: объект remote_security_group с полями \["id","name"\], remote_ip_prefix: null' "$tmp/out" || { echo "FAIL: Г-11: форма группы-источника в списке не записана"; grep 'чтение правил' "$tmp/out" | sed 's/^/  | /'; fail=1; }
# Гипотеза Г5 дельта-аудита 1.9: правило без источника в ответе списка (по
# списку evo решает, что останется открытым) и правило «все порты» — что
# платформа хранит в port_range; при пустом значении evo не посчитает
# правило ни открывающим порт, ни последним правилом SSH. Тело правила «все
# порты»: tcp, port_range «any», источник — тестовый адрес, не интернет.
grep -q 'Г-11: чтение правил.*правило без источника в списке: группы в ответе нет.*remote_ip_prefix: весь IPv4' "$tmp/out" || { echo "FAIL: Г-11: правило без источника в списке не записано"; grep 'чтение правил' "$tmp/out" | sed 's/^/  | /'; fail=1; }
jq -e 'select(.port_range == "any" and .ip_protocol == "tcp") | .remote_ip_prefix == "198.18.255.1/32"' "$FAKE_DIR/bodies" >/dev/null || { echo "FAIL: Г-11: тело правила «все порты» не то"; grep '"any"' "$FAKE_DIR/bodies"; fail=1; }
grep -q 'Г-11: правило «все порты».*HTTP 201, port_range в ответе создания: «нет поля».*в списке: «1:65535»' "$tmp/out" || { echo "FAIL: Г-11: что хранится у правила «все порты», не записано"; grep 'все порты' "$tmp/out" | sed 's/^/  | /'; fail=1; }
# Правило «откуда угодно» без источника вовсе: в теле нет ни адреса, ни
# группы; в строке — что платформа хранит в remote_ip_prefix (от этого
# зависит ветка «без префикса — любой» в sgrules.Coverage, план 1.9).
jq -e 'select(.port_range == "18093:18093") | (has("remote_ip_prefix") | not) and (has("remote_security_group_id") | not)' "$FAKE_DIR/bodies" >/dev/null ||
	{ echo "FAIL: Г-11: тело правила без источника не то"; grep 18093 "$FAKE_DIR/bodies"; fail=1; }
grep -q 'Г-11: правило без источника.*HTTP 201.*remote_ip_prefix в ответе создания: null.*remote_ip_prefix в чтении по id: весь IPv4.*remote_security_group: null' "$tmp/out" || { echo "FAIL: Г-11: что хранится у правила без источника, не записано"; grep 'без источника' "$tmp/out" | sed 's/^/  | /'; fail=1; }
# ICMP — с port_range any: без диапазона платформа отвечает 422 (прогон 205).
grep -q '"ip_protocol":"icmp","port_range":"any"' "$FAKE_DIR/bodies" || { echo "FAIL: Г-11: правило icmp без port_range any"; fail=1; }
grep -q 'Г-11: повтор создания того же правила' "$tmp/out" || { echo "FAIL: нет строки о повторе правила"; fail=1; }
# Правило с группой-источником: в теле — remote_security_group_id самой
# группы, без remote_ip_prefix; в строке — форма источника в ответе чтения.
jq -e '.remote_security_group_id == "sg1" and (has("remote_ip_prefix") | not)' "$FAKE_DIR/body.POST.security-groups.sg1.rules.group" >/dev/null ||
	{ echo "FAIL: Г-11: тело правила с группой-источником не то: $(cat "$FAKE_DIR/body.POST.security-groups.sg1.rules.group" 2>/dev/null)"; fail=1; }
grep -q 'Г-11: правило с группой-источником.*HTTP 201.*источник в ответе чтения по id: объект remote_security_group с полями \["id","name"\].*remote_ip_prefix: null' "$tmp/out" || { echo "FAIL: Г-11: форма группы-источника не записана"; grep 'группой-источником' "$tmp/out" | sed 's/^/  | /'; fail=1; }
if grep -v '::add-mask::' "$tmp/out" | grep -q 'sg1\|rule1'; then echo "FAIL: id в строке лога"; fail=1; fi

# Правило создано, а чтение по id не удалось (404 без тела): строка
# называет код чтения, а не «null» — непрочитанное не выдаётся за ответ
# платформы о том, что хранит правило.
world
cat >"$FAKE_DIR/http" <<'H'
POST /security-groups 201 {"id":"sg1","name":"evo-e2e-ops-r7a1-sg"}
GET! /security-groups/sg1 200 {"id":"sg1","state":"created"}
POST /security-groups/sg1/rules 201 {"id":"rule1"}
GET /security-groups/sg1/rules/rule1 404
GET /security-groups/sg1/rules?limit=100 200 {"items":[],"total":0}
DELETE /security-groups/sg1/rules/rule1 404 [{"code":"security_group_rule_not_found","message":"no"}]
DELETE! /security-groups/sg1 204
DELETE /security-groups/sg1 404 [{"code":"security_group_not_found","message":"no"}]
GET /security-groups/sg1 404
H
fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
rc=0
PROBES=g11 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-11, правило не прочитано: код" "$rc" 0
for step in 'правило с группой-источником' 'правило без источника'; do
	grep -q "Г-11: $step.*HTTP 201.*чтение по id: HTTP 404" "$tmp/out" || { echo "FAIL: Г-11: $step — непрочитанное правило не названо кодом"; grep "$step" "$tmp/out" | sed 's/^/  | /'; fail=1; }
	if grep "Г-11: $step" "$tmp/out" | grep -q 'чтени[ия] по id.*remote_ip_prefix'; then echo "FAIL: Г-11: $step — префикс записан по непрочитанному правилу"; fail=1; fi
done

# Группа не создана (отказ платформы): дальше проба не идёт, код 0 — это
# ответ платформы, а не провал; правил и удалений нет.
world
echo 'POST /security-groups 422 {"code":"quota_exceeded","message":"limit of 3f2b8c1e-1111-4222-8333-444455556666"}' >"$FAKE_DIR/http"
fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
rc=0
PROBES=g11 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-11, отказ создания: код" "$rc" 0
# Машинный код отказа — квота: строка считает, что осталось создано (ещё
# одно чтение списков копий и планов).
want "Г-11, отказ создания: один запрос" "$(calls)" "POST /security-groups;$SW1$SW"
grep -q 'квота по машинному коду: да' "$tmp/out" || { echo "FAIL: Г-11: отказ по квоте не назван"; fail=1; }
grep -q 'HTTP 422' "$tmp/out" || { echo "FAIL: отказ создания не назван кодом"; fail=1; }
# UUID из текста отказа платформы в лог не попадает (api_why идёт через redact.sed).
if grep -q '3f2b8c1e-1111-4222-8333-444455556666' "$tmp/out"; then echo "FAIL: id из текста отказа в логе"; fail=1; fi

# Проба оборвалась после создания (удаление группы не принято): уборка
# области находит группу по префиксу и удаляет её; остаток — провал.
world
cat >"$FAKE_DIR/http" <<'H'
POST /security-groups 201 {"id":"sg1"}
POST /security-groups/sg1/rules 500 {"message":"boom"}
GET /security-groups/sg1 200 {"id":"sg1","rules":[]}
DELETE /security-groups/sg1 500 {"message":"boom"}
DELETE /security-groups/sgleft 204
H
fake_evo_answer list_security_groups 0 0 '{"security_groups":[{"id":"sgleft","name":"evo-e2e-ops-r7a1-sg"},{"id":"other","name":"SSH-access_ru.AZ-2"}]}'
fake_evo_answer list_security_groups 1 0 '{"security_groups":[{"id":"other","name":"SSH-access_ru.AZ-2"}]}'
rc=0
# Группа в этом мире не исчезает: без PROBE_WAIT проба ждала её полные
# две минуты — 122 с из 180 с всего теста (замер 13.11).
# wall-clock: граница 30 с — доля продового ожидания (120 с).
t0=$SECONDS
PROBE_WAIT=1 PROBES=g11 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-11, остаток: код" "$rc" 0
[ $((SECONDS - t0)) -lt 30 ] || { echo "FAIL: Г-11, остаток: проба ждала неисчезающую группу $((SECONDS - t0)) с — предел ожидания не взят из PROBE_WAIT"; fail=1; }
grep -q 'Г-11: удаление группы.*не исчезло' "$tmp/out" || { echo "FAIL: Г-11, остаток: неисчезнувшая группа не названа"; grep 'удаление группы' "$tmp/out" | sed 's/^/  | /'; fail=1; }
grep -q '^DELETE /security-groups/sgleft$' "$FAKE_DIR/calls" || { echo "FAIL: уборка области не удалила группу пробы"; sed 's/^/  | /' "$tmp/out"; fail=1; }
if grep -q 'DELETE /security-groups/other' "$FAKE_DIR/calls"; then echo "FAIL: уборка удалила чужую группу"; fail=1; fi

# Общая уборка cleanup_only (sweep evo-e2e-) рядом с живым запуском 185:
# его группа не удаляется, группа завершённого запуска 184 удаляется
# (фильтр e2e_live_runs.sh действует на каждый вид, и на новый sg).
world
printf '#!/bin/sh\ncase "$*" in *status=in_progress*) echo 185 ;; esac\n' >"$tmp/bin/gh"
chmod +x "$tmp/bin/gh"
echo 'DELETE /security-groups/* 204' >"$FAKE_DIR/http"
fake_evo_answer list_security_groups 0 0 '{"security_groups":[{"id":"sglive","name":"evo-e2e-ops-r185a1-sg"},{"id":"sgdone","name":"evo-e2e-ops-r184a1-sg"}]}'
fake_evo_answer list_security_groups 1 0 '{"security_groups":[{"id":"sglive","name":"evo-e2e-ops-r185a1-sg"},{"id":"sgdone","name":"evo-e2e-ops-r184a1-sg"}]}'
fake_evo_answer list_security_groups 2 0 '{"security_groups":[{"id":"sglive","name":"evo-e2e-ops-r185a1-sg"}]}'
rc=0
GITHUB_REPOSITORY=o/r GH_TOKEN=t E2E_LIVE_TTL=0 "$here/cloud-live.sh" sweep evo-e2e- ops >"$tmp/out" 2>&1 || rc=$?
want "общая уборка рядом с живым запуском: код" "$rc" 0
want "общая уборка: удалена только группа завершённого запуска" "$(grep -c '^DELETE /security-groups/' "$FAKE_DIR/calls") $(grep -c '^DELETE /security-groups/sgdone$' "$FAKE_DIR/calls")" "1 1"

# Отказ снимает только успешный повтор DELETE той же копии. В последнем
# сценарии одна копия исчезает без подтверждения, другая удалена повтором.
for scenario in retry vanished mixed; do
	world
	fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
	first='{"id":"a","name":"evo-e2e-ops-r7a1-a"}'
	case "$scenario" in
	retry) expected='clean' expected_rc=0 deletes='a a' ;;
	vanished) expected='remaining' expected_rc=1 deletes='a' ;;
	mixed) expected='remaining' expected_rc=1 deletes='a b a' ;;
	esac
	{
		if [[ $scenario == mixed ]]; then
			echo "GET! /backups[?]* 200 {\"items\":[$first,{\"id\":\"b\",\"name\":\"evo-e2e-ops-r7a1-b\"}],\"total\":2}"
		else
			echo "GET! /backups[?]* 200 {\"items\":[$first],\"total\":1}"
		fi
		[[ $scenario == vanished ]] || echo "GET! /backups[?]* 200 {\"items\":[$first],\"total\":1}"
		echo 'DELETE! /backups/a 409'
		echo 'DELETE /backups/b 409'
		echo 'DELETE /backups/a 204'
	} >"$FAKE_DIR/http"
	rc=0
	SWEEP_PAUSE=0 "$here/cloud-live.sh" sweep "evo-e2e-ops-$RUN" ops >"$tmp/out" 2>&1 || rc=$?
	want "уборка $scenario: код" "$rc" "$expected_rc"
	want "уборка $scenario: итог" "$(grep '^backup: ' "$tmp/out")" "backup: $expected"
	want "уборка $scenario: DELETE" "$(sed -n 's|^DELETE /backups/||p' "$FAKE_DIR/calls" | paste -sd ' ' -)" "$deletes"
done

# Каждое чтение длится больше 10 минут. Даже в последней сверке маска
# должна попасть в stdout шага перед каждым чтением с новым токеном.
world
if ! bash -c 'source /dev/stdin' "$here/cloud-live.sh" sweep >"$tmp/out" <<'SWEEP_MASK'
source <(sed '/^case "\$area" in$/,$d' "$0")
lst_done() {
	[[ $((SECONDS - TOKEN_AT)) -lt 600 ]] || return 1
	SECONDS=$((SECONDS + 601))
}
sweep "evo-e2e-ops-$RUN" "backup tag"
SWEEP_MASK
then echo "FAIL: обновление токена перед последней сверкой"; fail=1; fi
want "маски токенов уборки в stdout" "$(grep -cx '::add-mask::tok' "$tmp/out")" 4

# Г-10: ВМ → карточка → остановка и её повтор → запуск и его повтор →
# перезагрузка и повтор сразу → set-power по id, которого нет → flavor на
# шаг вверх: на запущенной отказ не по квоте, остановка, смена, возврат.
V='"id":"vm1","flavor":{"name":"lowcost10-2-4"},"interfaces":[{"ip":"203.0.113.7"}]'
g10_world() {
	world
	fake_evo_answer provision 0 0 '{"vm_id":"vm1","vm_ip":"203.0.113.7","status":"ok"}'
	fake_evo_answer list_flavors 0 0 '{"flavors":[{"name":"lowcost10-8-16","vcpus":8,"ram_gb":16},{"name":"lowcost10-4-8","vcpus":4,"ram_gb":8},{"name":"lowcost10-2-4","vcpus":2,"ram_gb":4},{"name":"gen-4-16","vcpus":4,"ram_gb":16}]}'
	fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
	cat >"$FAKE_DIR/http" <<H
GET! /vms/vm1 200 {$V,"state":"running"}
POST! /vms/vm1/set-power 204
GET! /vms/vm1 200 {$V,"state":"stopping"}
GET! /vms/vm1 200 {$V,"state":"stopped"}
POST! /vms/vm1/set-power 422 {"code":"vm_wrong_state","message":"already stopped"}
POST! /vms/vm1/set-power 204
GET! /vms/vm1 200 {$V,"state":"starting"}
GET! /vms/vm1 200 {$V,"state":"running"}
POST! /vms/vm1/set-power 204
GET! /vms/vm1 200 {$V,"state":"running"}
POST! /vms/vm1/set-power 204
POST! /vms/vm1/set-power 422 {"code":"vm_wrong_state","message":"rebooting"}
GET! /vms/vm1 200 {$V,"state":"running"}
GET! /vms/vm1 200 {$V,"state":"rebooting"}
GET! /vms/vm1 200 {$V,"state":"running"}
POST /vms/00000000-0000-4000-8000-000000000000/set-power 404 {"code":"vm_not_found"}
H
}
g10_world
cat >>"$FAKE_DIR/http" <<H
PUT! /vms/vm1 422 {"code":"vm_must_be_stopped","message":"stop it"}
GET! /vms/vm1 200 {$V,"state":"running"}
POST! /vms/vm1/set-power 204
GET! /vms/vm1 200 {$V,"state":"stopped"}
PUT! /vms/vm1 200 {"state":"updating"}
GET! /vms/vm1 200 {"id":"vm1","state":"updating","flavor":{"name":"lowcost10-4-8"}}
GET! /vms/vm1 200 {"id":"vm1","state":"updating"}
GET! /vms/vm1 200 {"id":"vm1","state":"stopped","flavor":{"name":"lowcost10-4-8"}}
GET! /vms/vm1 200 {"id":"vm1","state":"stopped","flavor":{"name":"lowcost10-4-8"}}
PUT! /vms/vm1 200 {"state":"updating"}
GET /vms/vm1 200 {$V,"state":"stopped"}
H
rc=0
PROBES=g10 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-10: код" "$rc" 0
P='POST /vms/vm1/set-power;' G='GET /vms/vm1;'
want "Г-10: запросы по порядку" "$(calls)" "$G$P$G$G$P$P$G$G$P$G$P$P$G$G$G""POST /vms/00000000-0000-4000-8000-000000000000/set-power;PUT /vms/vm1;$G$P$G""PUT /vms/vm1;$G$G$G$G""PUT /vms/vm1;$G$G$G$SW"
want "Г-10: шаг вверх — соседний flavor семейства, возврат — исходный" "$(jq -r .flavor_name "$FAKE_DIR/body.PUT.vms.vm1")" lowcost10-2-4
for s in 'Г-10: остановка.*stopping → stopped' 'Г-10: остановка.*первое чтение после ответа: уже stopping' 'Г-10: запуск.*первое чтение после ответа: уже starting' 'Г-10: перезагрузка.*первое чтение после ответа: ещё running, смена состояния — в чтении через [0-9]* с' 'повтор остановки остановленной.*HTTP 422, машинный код vm_wrong_state' 'Г-10: запуск.*публичный адрес тот же: да' 'Г-10: перезагрузка.*running → rebooting → running' 'id, которого нет.*HTTP 404, машинный код vm_not_found' 'смена flavor на запущенной ВМ.*машинный код: vm_must_be_stopped' 'смена flavor на шаг вверх, ВМ остановленной.*в первом чтении после запроса: state updating, flavor целевой.*вышла в stopped.*тем, что просили' 'возврат исходного flavor, ВМ остановленной.*тем, что просили'; do
	grep -q "$s" "$tmp/out" || { echo "FAIL: Г-10: нет строки «$s»"; sed 's/^/  | /' "$tmp/out"; fail=1; }
done
if grep -v '::add-mask::' "$tmp/out" | grep -q 'vm1\|203\.0\.113\.7'; then echo "FAIL: Г-10: id или адрес в строке лога"; fail=1; fi
if grep -q 'квота по машинному коду' "$tmp/out"; then echo "FAIL: Г-10: отказ не по квоте назван квотой"; fail=1; fi

# Смена flavor принята на запущенной ВМ: состояние running — конечное, а не
# переходное (оканчивается на «ing»): ожидание не тянется до предела.
g10_world
cat >>"$FAKE_DIR/http" <<H
PUT /vms/vm1 200 {"state":"running"}
GET /vms/vm1 200 {"id":"vm1","state":"running","flavor":{"name":"lowcost10-2-4"}}
H
rc=0
PROBES=g10 timeout 30 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-10, смена на запущенной: не ждёт предела, код" "$rc" 0
grep -q 'смена flavor на шаг вверх, ВМ запущенной.*состояния: running,.*вышла в running' "$tmp/out" || { echo "FAIL: Г-10: running не принят как конечное состояние"; fail=1; }

# Возврат исходного flavor после первого круга не удался: второй круг (на
# остановленной) не шлётся — изменение не уходит в ВМ, которая не
# вернулась в исходное.
g10_world
cat >>"$FAKE_DIR/http" <<H
PUT! /vms/vm1 200 {"state":"updating"}
PUT /vms/vm1 500 {"message":"boom"}
GET /vms/vm1 200 {"id":"vm1","state":"running","flavor":{"name":"lowcost10-4-8"}}
POST /vms/vm1/set-power 204
H
rc=0
PROBES=g10 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-10, возврат не удался: второго круга нет" "$(grep -c '^PUT' "$FAKE_DIR/calls") $(sed -n '/^PUT/,$p' "$FAKE_DIR/calls" | grep -c 'set-power' || true)" "2 0"
grep -q 'смена flavor на остановленной ВМ.*не покрыто.*второй круг не шлю' "$tmp/out" || { echo "FAIL: Г-10: пропуск второго круга не назван"; grep 'Г-10' "$tmp/out" | tail -4 | sed 's/^/  | /'; fail=1; }

# Отказ по квоте на смене flavor (машинный код, не текст): шесть полей
# одной строкой, остановки и второй попытки смены нет, возврата нет.
g10_world
echo 'PUT /vms/vm1 422 {"code":"organization_quota_exceeded","message":"limit of 3f2b8c1e-1111-4222-8333-444455556666 reached"}' >>"$FAKE_DIR/http"
rc=0
PROBES=g10 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-10, квота: код" "$rc" 0
want "Г-10, квота: одна попытка смены, остановки после неё нет" "$(sed -n '/^PUT/,$p' "$FAKE_DIR/calls" | grep -c '^PUT\|set-power')" 1
for s in 'отказ HTTP 422 (синхронно)' 'машинный код: organization_quota_exceeded' 'evo сегодня: операции в evo нет' 'квота по машинному коду: да' 'осталось создано: pplan 0, backup 0, vm 0, fip 0, disk 0, subnet 0, sg 0' 'строка Г-01'; do
	grep -qF "$s" "$tmp/out" || { echo "FAIL: Г-10, квота: нет поля «$s»"; grep 'смена flavor' "$tmp/out" | sed 's/^/  | /'; fail=1; }
done
if grep -q '3f2b8c1e-1111-4222-8333-444455556666' "$tmp/out"; then echo "FAIL: Г-10, квота: id из текста отказа в логе"; fail=1; fi
# Compute отвечает на отказ телом-массивом [{"message":…,"code":…}]
# (прогон 201): машинный код читается и из него — иначе квота не
# распознаётся, и проба идёт дальше.
g10_world
echo 'PUT /vms/vm1 422 [{"message":"Quota exceeded","code":"project_quota_exceeded"}]' >>"$FAKE_DIR/http"
rc=0
PROBES=g10 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-10, квота в теле-массиве: одна попытка смены" "$(sed -n '/^PUT/,$p' "$FAKE_DIR/calls" | grep -c '^PUT\|set-power')" 1
grep -qF 'машинный код: project_quota_exceeded' "$tmp/out" || { echo "FAIL: Г-10: машинный код из тела-массива не прочитан"; grep 'смена flavor' "$tmp/out" | sed 's/^/  | /'; fail=1; }

# Слово «quota» только в тексте, машинного кода нет — квотой не называется
# (разбор текста запрещён), проба идёт дальше: остановка и вторая попытка.
g10_world
cat >>"$FAKE_DIR/http" <<H
PUT /vms/vm1 422 {"message":"quota exceeded"}
POST /vms/vm1/set-power 204
GET /vms/vm1 200 {$V,"state":"stopped"}
H
rc=0
PROBES=g10 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-10, квота только в тексте: вторая попытка смены есть" "$(grep -c '^PUT' "$FAKE_DIR/calls")" 2
if grep -q 'квота по машинному коду' "$tmp/out"; then echo "FAIL: Г-10: квота названа по тексту"; fail=1; fi

# Г-20: со словом g20 ВМ называется …-g20, в конце остановлена и остаётся:
# уборка области её, её диск и адрес не удаляет и остатком не считает.
g10_world
cat >>"$FAKE_DIR/http" <<H
PUT /vms/vm1 422 {"code":"quota_exceeded"}
GET! /vms/vm1 200 {$V,"state":"running"}
GET /vms/vm1 200 {$V,"state":"stopped"}
POST /vms/vm1/set-power 204
H
fake_evo_answer vm_list 0 0 '{"vms":[{"id":"vm1","name":"evo-e2e-ops-r7a1-g20"}]}'
fake_evo_answer list_floating_ips 0 0 '{"floating_ips":[{"id":"f1","name":"fip-evo-e2e-ops-r7a1-g20","state":"in_use","available":false,"nat_gateway":false}]}'
rc=0
PROBES="g10 g20" "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-20: код" "$rc" 0
grep -q 'Г-20: ВМ пробы цены оставлена.*state stopped' "$tmp/out" || { echo "FAIL: Г-20: нет строки об оставленной ВМ"; sed 's/^/  | /' "$tmp/out"; fail=1; }
want "Г-20: последний запрос set-power — остановка" "$(jq -r .state "$FAKE_DIR/body.POST.vms.vm1.set-power")" power_off
if grep -q '^destroy\|^release_floating_ip' "$FAKE_DIR/evo-calls"; then echo "FAIL: Г-20: уборка области удалила ВМ или адрес пробы цены"; fail=1; fi
# Г-20, возврат исходного flavor не удался: ВМ на шаг дороже под
# исключением не остаётся — проба удаляет её, её адрес и диск сразу.
g10_world
cat >>"$FAKE_DIR/http" <<H
PUT! /vms/vm1 200 {"state":"updating"}
GET! /vms/vm1 200 {"id":"vm1","state":"running","flavor":{"name":"lowcost10-4-8"}}
GET! /vms/vm1 200 {"id":"vm1","state":"running","flavor":{"name":"lowcost10-4-8"}}
PUT /vms/vm1 500 {"message":"boom"}
GET /vms/vm1 200 {"id":"vm1","state":"stopped","flavor":{"name":"lowcost10-4-8"}}
POST /vms/vm1/set-power 204
H
fake_evo_answer vm_list 0 0 '{"vms":[]}'
fake_evo_answer list_floating_ips 0 0 '{"floating_ips":[{"id":"f1","name":"fip-evo-e2e-ops-r7a1-g20","state":"available","available":true}]}'
fake_evo_answer list_floating_ips 1 0 '{"floating_ips":[]}'
fake_evo_answer destroy 0 0 '{"status":"deleted"}'
fake_evo_answer release_floating_ip 0 0 '{"status":"released"}'
rc=0
PROBE_WAIT=1 PROBES="g10 g20" "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
grep -q 'Г-20: проба цены не состоялась' "$tmp/out" || { echo "FAIL: Г-20: ВМ не в исходном flavor, а строки «не состоялась» нет"; sed 's/^/  | /' "$tmp/out"; fail=1; }
if grep -q 'ВМ пробы цены оставлена' "$tmp/out"; then echo "FAIL: Г-20: ВМ с flavor на шаг выше оставлена"; fail=1; fi
want "Г-20, flavor не исходный: ВМ удалена, адрес освобождён" "$(grep -c '^destroy yes=1' "$FAKE_DIR/evo-calls") $(grep -c '^release_floating_ip yes=1' "$FAKE_DIR/evo-calls")" "1 1"

# Общая уборка завершённого запуска: без слова g20 ВМ пробы цены не
# трогает, со словом — удаляет (сутки прошли, потребление прочитано).
world
: >"$FAKE_DIR/http"
printf '#!/bin/sh\nexit 0\n' >"$tmp/bin/gh"
chmod +x "$tmp/bin/gh"
fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
fake_evo_answer vm_list 0 0 '{"vms":[{"id":"vm1","name":"evo-e2e-ops-r5a1-g20"}]}'
rc=0
GITHUB_REPOSITORY=o/r GH_TOKEN=t E2E_LIVE_TTL=0 "$here/cloud-live.sh" sweep evo-e2e- ops >"$tmp/out" 2>&1 || rc=$?
want "общая уборка без слова g20: код" "$rc" 0
if grep -q '^destroy' "$FAKE_DIR/evo-calls"; then echo "FAIL: общая уборка без слова g20 удалила ВМ пробы цены"; fail=1; fi
world
: >"$FAKE_DIR/http"
fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
fake_evo_answer vm_list 0 0 '{"vms":[{"id":"vm1","name":"evo-e2e-ops-r5a1-g20"}]}'
fake_evo_answer vm_list 1 0 '{"vms":[{"id":"vm1","name":"evo-e2e-ops-r5a1-g20"}]}'
fake_evo_answer vm_list 2 0 '{"vms":[]}'
fake_evo_answer destroy 0 0 '{"status":"deleted"}'
rc=0
PROBES=g20 GITHUB_REPOSITORY=o/r GH_TOKEN=t E2E_LIVE_TTL=0 "$here/cloud-live.sh" sweep evo-e2e- ops >"$tmp/out" 2>&1 || rc=$?
want "общая уборка со словом g20: код" "$rc" 0
want "общая уборка со словом g20: ВМ пробы цены удалена" "$(grep -c '^destroy' "$FAKE_DIR/evo-calls")" 1

# Г-18: ВМ и подсеть → второй интерфейс, повтор его создания, список
# интерфейсов ВМ, удаление своих и повтор удаления → пересоздание из
# другого образа того же семейства: на запущенной отказ не по квоте,
# остановка, вторая попытка; что с адресом и загрузочным диском.
g18_world() {
	world
	fake_evo_answer provision 0 0 '{"vm_id":"vm1","vm_ip":"203.0.113.7","status":"ok"}'
	fake_evo_answer subnet_create 0 0 '{"subnet_id":"sn1","status":"ok"}'
	# Подсеть сначала создаётся, затем готова; дальше списки — для уборки.
	fake_evo_answer list_subnets 0 0 '{"subnets":[{"id":"sn1","name":"evo-e2e-ops-r7a1-g18-sn","state":"creating"}]}'
	fake_evo_answer list_subnets 1 0 '{"subnets":[{"id":"sn1","name":"evo-e2e-ops-r7a1-g18-sn","state":"CREATED"}]}'
	fake_evo_answer list_subnets 2 0 '{"subnets":[]}'
	fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
	fake_evo_answer image_list 0 0 '{"images":[{"id":"img-d","name":"debian-12","min_cpu":1},{"id":"img-22","name":"ubuntu-22.04","min_cpu":1},{"id":"img-24","name":"ubuntu-24.04","min_disk_gb":10},{"id":"img-g","name":"ubuntu-gpu","min_disk_gb":100}]}'
	fake_evo_answer image_get 0 0 '{"fields":[{"name":"hostname","filled_by":"evo","role":"vm_name"},{"name":"password","filled_by":"evo","role":"password"}]}'
	fake_evo_answer disk_list 0 0 '{"disks":[{"id":"boot1","name":"evo-e2e-ops-r7a1-g18-boot","bootable":true,"size_gb":10,"state":"in_use","attached_to":["evo-e2e-ops-r7a1-g18"]}]}'
	# После удаления ВМ загрузочный диск исчезает из повторного списка.
	for i in 1 2; do cp "$FAKE_DIR/disk_list.0.json" "$FAKE_DIR/disk_list.$i.json"; done
	fake_evo_answer disk_list 3 0 '{"disks":[]}'
	fake_evo_answer subnet_delete 0 0 '{"status":"deleted"}'
}
g18_world
cat >"$FAKE_DIR/http" <<H
POST! /interfaces 201 {"id":"if1","state":"creating"}
GET! /vms/vm1 200 {$V,"state":"running"}
POST! /interfaces 422 {"code":"interface_name_exists","message":"dup"}
GET /interfaces?project_id=p&vm_id=vm1&limit=100 200 {"items":[{"id":"if0","name":"main"},{"id":"if1","name":"evo-e2e-ops-r7a1-g18-if"}],"total":2}
DELETE! /interfaces/if1 204
DELETE /interfaces/if1 404 {"code":"interface_not_found"}
GET! /vms/vm1 200 {$V,"state":"running"}
POST! /vms/vm1/rebuild 422 [{"code":"vm_can_not_be_changed","message":"Vm can not be changed from current state"}]
POST /vms/vm1/set-power 204
GET! /vms/vm1 200 {$V,"state":"stopped"}
POST! /vms/vm1/rebuild 200 {"id":"vm1","state":"rebuilding"}
GET! /vms/vm1 200 {$V,"state":"rebuilding"}
GET /vms/vm1 200 {$V,"state":"stopped","image":{"name":"ubuntu-24.04"}}
H
rc=0
PROBES=g18 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-18: код" "$rc" 0
want "Г-18: запросы по порядку" "$(calls)" "POST /interfaces;GET /vms/vm1;POST /interfaces;GET /interfaces?project_id=p&vm_id=vm1&limit=100;GET /interfaces/if1;DELETE /interfaces/if1;DELETE /interfaces/if1;GET /vms/vm1;POST /vms/vm1/rebuild;POST /vms/vm1/set-power;GET /vms/vm1;POST /vms/vm1/rebuild;GET /vms/vm1;GET /vms/vm1;$SW"
jq -e --arg p p '.vm_id == "vm1" and .subnet_id == "sn1" and .name == "evo-e2e-ops-r7a1-g18-if" and .project_id == $p' "$FAKE_DIR/body.POST.interfaces" >/dev/null ||
	{ echo "FAIL: Г-18: тело создания интерфейса не то: $(cat "$FAKE_DIR/body.POST.interfaces" 2>/dev/null)"; fail=1; }
# Другой образ — того же семейства, что образ ВМ, и не требует больше её flavor.
jq -e '.image_id == "img-24" and (has("image_name") | not) and .image_metadata.hostname == "evo-e2e-ops-r7a1-g18" and (.image_metadata.password | test("^Ev1-[0-9a-f]{32}$"))' "$FAKE_DIR/body.POST.vms.vm1.rebuild" >/dev/null ||
	{ echo "FAIL: Г-18: тело пересоздания не то: $(cat "$FAKE_DIR/body.POST.vms.vm1.rebuild" 2>/dev/null)"; fail=1; }
for s in 'Г-18: второй интерфейс.*HTTP 201' 'повтор создания с тем же именем.*HTTP 422, машинный код interface_name_exists' 'удаление интерфейса.*HTTP 204, повтор — HTTP 404' 'пересоздание на запущенной ВМ.*машинный код: vm_can_not_be_changed' 'Г-18: пересоздание из ubuntu-24.04.*на остановленной.*rebuilding → stopped.*образ тот, что просили.*публичный адрес тот же: да.*загрузочный диск тот же: да'; do
	grep -q "$s" "$tmp/out" || { echo "FAIL: Г-18: нет строки «$s»"; sed 's/^/  | /' "$tmp/out"; fail=1; }
done
if grep -v '::add-mask::' "$tmp/out" | grep -qw 'vm1\|if1\|sn1\|boot1\|203\.0\.113\.7'; then echo "FAIL: Г-18: id или адрес в строке лога"; fail=1; fi
# Чужой интерфейс ВМ (основной, не под именем пробы) проба не удаляет.
if grep -q 'DELETE /interfaces/if0' "$FAKE_DIR/calls"; then echo "FAIL: Г-18: удалён основной интерфейс ВМ"; fail=1; fi

if grep -q '^disk_delete' "$FAKE_DIR/evo-calls"; then echo "FAIL: Г-18: загрузочный диск тот же, а диск удалён"; fail=1; fi
# Интерфейс создаётся только в готовой подсети (прогон 201: запрос сразу
# после subnet_create получил «состояние подсети не даёт создать интерфейс»).
want "Г-18: подсеть читалась до готовности" "$(grep -c '^list_subnets' "$FAKE_DIR/evo-calls")" 4
grep -q 'Г-18: подсеть.*creating → CREATED' "$tmp/out" || { echo "FAIL: Г-18: готовность подсети не записана"; fail=1; }

# Отказ пересоздания не про состояние ВМ (проверка тела): остановки и второй
# попытки нет — прогон 201 останавливал ВМ зря.
g18_world
fake_evo_answer subnet_create 0 1 '{"error":{"reason":"USAGE","message":"cidr занят"}}'
cat >"$FAKE_DIR/http" <<H
GET /vms/vm1 200 {$V,"state":"running"}
POST /vms/vm1/rebuild 422 [{"message":"Input should be a valid UUID","code":"uuid_parsing"}]
H
rc=0
PROBES=g18 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-18, отказ не про состояние: одна попытка, без остановки" "$(grep -c 'rebuild' "$FAKE_DIR/calls") $(grep -c 'set-power' "$FAKE_DIR/calls" || true)" "1 0"

# Прогон 204. Список интерфейсов ВМ отвечает отказом: интерфейс удаляется по
# id из ответа создания, а отказ списка записан с машинным кодом. Запрос без
# ответа (обрыв, код 000) — не «отказ платформы»: строка «не покрыто», исход
# неизвестен; тело прошлого ответа за ответ не выдаётся.
g18_world
cat >"$FAKE_DIR/http" <<H
POST! /interfaces 201 {"id":"if1","state":"creating"}
GET! /vms/vm1 200 {$V,"state":"running"}
POST! /interfaces 422 [{"code":"only_one_interface","message":"dup"}]
GET /interfaces?* 422 [{"code":"list_refused","message":"no"}]
DELETE! /interfaces/if1 204
DELETE /interfaces/if1 404 [{"code":"interface_not_found"}]
GET /vms/vm1 200 {$V,"state":"running"}
POST /vms/vm1/rebuild 000
H
rc=0
PROBES=g18 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-18, список отказал: интерфейс удалён по id создания" "$(grep -c '^DELETE /interfaces/if1$' "$FAKE_DIR/calls")" 2
grep -q 'Г-18: удаление интерфейса.*список: HTTP 422, машинный код list_refused.*удаление интерфейса: HTTP 204' "$tmp/out" || { echo "FAIL: Г-18: отказ списка интерфейсов не записан или интерфейс не удалён"; grep 'Г-18' "$tmp/out" | sed 's/^/  | /'; fail=1; }
grep -q 'Г-18: пересоздание на запущенной ВМ.*не покрыто.*ответа нет (curl: код 56)' "$tmp/out" || { echo "FAIL: Г-18: обрыв без ответа записан не как «не покрыто»"; grep 'пересоздание' "$tmp/out" | sed 's/^/  | /'; fail=1; }
if grep -q 'отказ HTTP 000\|"state":"running"' "$tmp/out"; then echo "FAIL: Г-18: обрыв выдан за отказ или напечатано тело прошлого ответа"; fail=1; fi
want "Г-18, обрыв: второй попытки и остановки нет" "$(grep -c 'rebuild' "$FAKE_DIR/calls") $(grep -c 'set-power' "$FAKE_DIR/calls" || true)" "1 0"

# Прогон 207. Чтение без ответа повторяется: карточка ВМ прочитана со
# второго раза, исходный flavor известен. Первое правило группы отказано по
# состоянию — «повтор» повторяет правило, которое создано, а не первое в
# списке. Образ больше загрузочного диска ВМ для пересоздания не берётся.
world
fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
cat >"$FAKE_DIR/http" <<'H'
POST /security-groups 201 {"id":"sg1","name":"evo-e2e-ops-r7a1-sg"}
GET! /security-groups/sg1 000
GET! /security-groups/sg1 200 {"id":"sg1","state":"created"}
POST! /security-groups/sg1/rules 422 [{"code":"security_group_state_blocks_security_group_rule_creation","message":"no"}]
POST /security-groups/sg1/rules 201 {"id":"rule2"}
GET! /security-groups/sg1/rules/rule2 200 {"id":"rule2"}
GET /security-groups/sg1/rules/rule2 404
GET /security-groups/sg1/rules?limit=100 200 {"items":[{"id":"rule2"}],"total":1}
DELETE /security-groups/sg1/rules/rule2 204
DELETE /security-groups/sg1 204
GET /security-groups/sg1 404
H
rc=0
PROBES=g11 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-11, группа не сразу готова: чтение без ответа повторено" "$(grep -c '^GET /security-groups/sg1$' "$FAKE_DIR/calls")" 3
grep -q 'Г-11: готовность группы.*состояния: created' "$tmp/out" || { echo "FAIL: Г-11: чтение группы после обрыва не повторено"; grep 'готовность' "$tmp/out" | sed 's/^/  | /'; fail=1; }
# Повтор — последний запрос правила в журнале тел: он повторяет второе
# правило (udp), а не первое (tcp), которое не создалось. По номеру строки
# сверять нельзя: журнал начинается с тела запроса токена, и прежняя
# проверка «восьмая строка» смотрела не на повтор.
[ "$(grep '"port_range":"18090:18090"' "$FAKE_DIR/bodies" | tail -1 | jq -r .ip_protocol)" = udp ] || { echo "FAIL: Г-11: повторено не то правило, что создано: $(grep '"port_range":"18090:18090"' "$FAKE_DIR/bodies" | tail -1)"; fail=1; }
[ "$(grep -c '"ip_protocol":"udp"' "$FAKE_DIR/bodies")" = 2 ] || { echo "FAIL: Г-11: правило udp отправлено не дважды (создание и повтор)"; fail=1; }
grep -q '^DELETE /security-groups/sg1/rules/rule2$' "$FAKE_DIR/calls" || { echo "FAIL: Г-11: удаляется не созданное правило"; fail=1; }

g18_world
fake_evo_answer subnet_create 0 1 '{"error":{"reason":"USAGE","message":"cidr занят"}}'
fake_evo_answer image_list 0 0 '{"images":[{"id":"img-22","name":"ubuntu-22.04","min_disk_gb":10},{"id":"img-24","name":"ubuntu-24.04","min_disk_gb":20}]}'
: >"$FAKE_DIR/http"
rc=0
PROBES=g18 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
grep -q 'Г-18: пересоздание.*не покрыто.*помещается на диск ВМ (10 ГБ)' "$tmp/out" || { echo "FAIL: Г-18: образ больше диска не отсеян"; grep 'пересоздание' "$tmp/out" | sed 's/^/  | /'; fail=1; }
if grep -q 'rebuild' "$FAKE_DIR/calls" 2>/dev/null; then echo "FAIL: Г-18: пересоздание ушло с образом больше диска"; fail=1; fi

# Пересоздание выдало ВМ новый загрузочный диск, а старый оставило без ВМ:
# под именем пробы уборка его может не найти — проба удаляет его по id.
g18_world
fake_evo_answer subnet_create 0 1 '{"error":{"reason":"USAGE","message":"cidr занят"}}'
# disk_list до пересоздания читают дважды: размер диска и id.
cp "$FAKE_DIR/disk_list.0.json" "$FAKE_DIR/disk_list.1.json"
fake_evo_answer disk_list 2 0 '{"disks":[{"id":"boot2","name":"auto","bootable":true,"size_gb":10,"state":"in_use","attached_to":["evo-e2e-ops-r7a1-g18"]},{"id":"boot1","name":"old-boot","bootable":true,"state":"available","attached_to":[]}]}'
cp "$FAKE_DIR/disk_list.2.json" "$FAKE_DIR/disk_list.3.json"
fake_evo_answer disk_list 4 0 '{"disks":[]}'
fake_evo_answer disk_delete 0 0 '{"status":"deleted"}'
cat >"$FAKE_DIR/http" <<H
POST /vms/vm1/rebuild 200 {"id":"vm1"}
GET /vms/vm1 200 {$V,"state":"running","image":{"name":"ubuntu-24.04"}}
H
rc=0
PROBES=g18 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-18, диск сменился: код" "$rc" 0
want "Г-18, диск сменился: старый удалён по id" "$(grep -c '^disk_delete yes=1' "$FAKE_DIR/evo-calls")" 1
grep -q 'загрузочный диск тот же: нет.*старый диск без ВМ удалён по id' "$tmp/out" || { echo "FAIL: Г-18: удаление старого диска не названо"; sed 's/^/  | /' "$tmp/out"; fail=1; }

# Подсеть не создана: интерфейс не создаётся, пересоздание идёт; отказ по
# квоте на пересоздании — без остановки и второй попытки.
g18_world
fake_evo_answer subnet_create 0 1 '{"error":{"reason":"USAGE","message":"cidr занят"}}'
cat >"$FAKE_DIR/http" <<H
GET /vms/vm1 200 {$V,"state":"running"}
POST /vms/vm1/rebuild 422 {"code":"quota_exceeded","message":"no"}
H
rc=0
PROBES=g18 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-18, без подсети и с квотой: код" "$rc" 0
want "Г-18, без подсети и с квотой: запросы" "$(grep -c '/interfaces' "$FAKE_DIR/calls" || true) $(grep -c 'rebuild' "$FAKE_DIR/calls") $(grep -c 'set-power' "$FAKE_DIR/calls" || true)" "0 1 0"
grep -q 'Г-18: подсеть.*USAGE' "$tmp/out" || { echo "FAIL: Г-18: отказ подсети не назван"; fail=1; }

# Подсеть пробы — вид уборки области: остаток находится и удаляется.
g18_world
fake_evo_answer provision 0 1 '{"error":{"reason":"API_ERROR","message":"boom"}}'
for i in 0 1 2; do fake_evo_answer disk_list "$i" 0 '{"disks":[]}'; done
fake_evo_answer list_subnets 0 0 '{"subnets":[{"id":"snleft","name":"evo-e2e-ops-r7a1-g18-sn"},{"id":"snother","name":"default"}]}'
fake_evo_answer list_subnets 1 0 '{"subnets":[{"id":"snother","name":"default"}]}'
fake_evo_answer subnet_delete 0 0 '{"status":"deleted"}'
: >"$FAKE_DIR/http"
rc=0
PROBES=g18 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-18, остаток подсети: код" "$rc" 0
want "Г-18, остаток подсети: удалена одна" "$(grep -c '^subnet_delete yes=1' "$FAKE_DIR/evo-calls")" 1

# Г-16: диск и ВМ → копия диска и копия ВМ (ожидание created) → список и
# фильтр по имени → восстановление диска и ВМ под именами с префиксом пробы
# → удаление копии, повтор сразу и после исчезновения → план защиты с
# выключенным расписанием: создание, список, удаление и повтор → копии
# ресурсов пробы под чужим именем (их создал бы план) — нет.
g16_world() {
	world
	fake_evo_answer disk_create 0 0 '{"disk_id":"d1","status":"ok"}'
	fake_evo_answer provision 0 0 '{"vm_id":"vm1","status":"ok"}'
	fake_evo_answer vm_get 0 0 '{"id":"vmr","state":"running"}'
	fake_evo_answer destroy 0 0 '{"status":"deleted"}'
	fake_evo_answer disk_delete 0 0 '{"status":"deleted"}'
	fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
}
g16_world
fake_evo_answer disk_list 0 0 '{"disks":[{"id":"boot1","name":"evo-e2e-ops-r7a1-g16-boot","bootable":true,"disk_type":"SSD-NVMe","state":"in_use","attached_to":["evo-e2e-ops-r7a1-g16"]},{"id":"rd1","name":"evo-e2e-ops-r7a1-g16-rd","state":"available","attached_to":[]},{"id":"rb1","name":"evo-e2e-ops-r7a1-g16-rv-boot","bootable":true,"state":"in_use","attached_to":["evo-e2e-ops-r7a1-g16-rv"]}]}'
# disk_list читают: появление восстановленного диска, счёт дисков после
# второго восстановления, загрузочный диск ВМ,
# диски восстановленной ВМ, диск после удаления копии; дальше — уборка.
for i in 1 2 3 4; do cp "$FAKE_DIR/disk_list.0.json" "$FAKE_DIR/disk_list.$i.json"; done
fake_evo_answer disk_list 5 0 '{"disks":[]}'
cat >"$FAKE_DIR/http" <<'H'
POST! /backups 201 {"id":"bd","state":"creating"}
POST! /backups 201 {"id":"bv","state":"creating"}
GET! /backups/bd 200 {"id":"bd","state":"creating","size":0}
GET! /backups/bd 200 {"id":"bd","state":"created","size":5,"type":"full","created_at":"2026-11-12T10:00:00Z"}
GET! /backups/bd 200 {"id":"bd","state":"created","size":5,"last_restore_time":"2026-11-12T10:05:00"}
GET! /backups/bd 200 {"id":"bd","state":"deleting"}
GET /backups/bd 404 {"code":"not_found"}
GET! /backups/bv 200 {"id":"bv","state":"created","size":9}
GET! /backups/bv 200 {"id":"bv","state":"created","size":9}
GET /backups/bv 404
GET! /backups?project_id=p&limit=1000 200 {"items":[{"id":"bd","name":"evo-e2e-ops-r7a1-g16-bd"},{"id":"bv","name":"evo-e2e-ops-r7a1-g16-bv"},{"id":"x","name":"someone"}],"total":3}
GET /backups?project_id=p&name=evo-e2e-ops-r7a1-g16-bd 200 {"items":[{"id":"bd","name":"evo-e2e-ops-r7a1-g16-bd"}],"total":1}
GET /disks/rd1 200 {"id":"rd1","project":{"id":"p"}}
POST! /backups/bd/action 201 {"id":"bd","state":"updating"}
POST! /backups/bd/action 409 {"code":"disk_name_exists","message":"no"}
POST /backups/bv/action 201 {"id":"bv","state":"updating"}
DELETE! /backups/bd 204
DELETE! /backups/bd 409 {"code":"conflict","message":"deleting"}
DELETE /backups/bd 404 {"code":"not_found"}
DELETE /backups/bv 204
POST /protection-plans 201 {"id":"pp","state":"created"}
GET! /protection-plans/pp 200 {"id":"pp","state":"created"}
GET /protection-plans/pp 404
GET! /protection-plans?project_id=p&limit=1000 200 {"items":[{"id":"pp","name":"evo-e2e-ops-r7a1-g16-pp"}],"total":1}
DELETE! /protection-plans/pp 204
DELETE /protection-plans/pp 404 {"code":"not_found"}
H
rc=0
PROBES=g16 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-16: код" "$rc" 0
grep -q 'Г-16: восстановление диска.*проект диска по карточке: проект пробы' "$tmp/out" || { echo "FAIL: Г-16: проект восстановленного диска не записан"; grep 'восстановление диска' "$tmp/out" | sed 's/^/  | /'; fail=1; }
L='?project_id=p&limit=1000'
want "Г-16: запросы по порядку" "$(calls)" "POST /backups;GET /backups/bd;GET /backups/bd;POST /backups;GET /backups/bv;GET /backups$L;GET /backups?project_id=p&name=evo-e2e-ops-r7a1-g16-bd;POST /backups/bd/action;GET /backups/bd;GET /disks/rd1;POST /backups/bd/action;POST /backups/bv/action;GET /backups/bv;DELETE /backups/bd;DELETE /backups/bd;GET /backups/bd;GET /backups/bd;DELETE /backups/bd;DELETE /backups/bv;DELETE /backups/bv;GET /backups/bv;DELETE /backups/bv;POST /protection-plans;GET /protection-plans/pp;GET /protection-plans$L;DELETE /protection-plans/pp;DELETE /protection-plans/pp;GET /protection-plans/pp;GET /backups$L;$SW"
for s in 'Г-16: копия диска, ожидание готовности' 'creating → created' 'Г-16: восстановление диска' 'Г-16: восстановление ВМ' 'повтор сразу — HTTP 409' 'после исчезновения — HTTP 404' 'Г-16: план защиты' 'Г-16: копии ресурсов пробы под чужим именем'; do
	grep -q "$s" "$tmp/out" || { echo "FAIL: Г-16: нет строки «$s»"; sed 's/^/  | /' "$tmp/out"; fail=1; }
done
# Гипотезы дельта-аудита 1.9 (Г3, Г7): вид времени у копии — от него зависят
# возраст копии и предупреждение о недавнем восстановлении; второе
# восстановление той же копии под тем же именем — отказ или второй диск.
grep -q 'Г-16: копия диска, ожидание готовности.*created_at: RFC3339 с зоной' "$tmp/out" || { echo "FAIL: Г-16: вид created_at не записан"; grep 'ожидание готовности' "$tmp/out" | sed 's/^/  | /'; fail=1; }
grep -q 'Г-16: восстановление диска.*last_restore_time: без зоны' "$tmp/out" || { echo "FAIL: Г-16: вид last_restore_time не записан"; grep 'восстановление диска' "$tmp/out" | sed 's/^/  | /'; fail=1; }
grep -q 'Г-16: второе восстановление той же копии под тем же именем.*HTTP 409, машинный код disk_name_exists.*дисков с этим именем: 1' "$tmp/out" || { echo "FAIL: Г-16: второе восстановление не записано"; grep 'второе восстановление' "$tmp/out" | sed 's/^/  | /'; fail=1; }
# Восстановление: копия восстанавливается в новый ресурс с именем пробы
# (уборка области найдёт его по префиксу); диск восстановленной ВМ назван
# и привязан к загрузочному диску исходной.
jq -e '.action == "restore" and .resource.target_config.name == "evo-e2e-ops-r7a1-g16-rv" and (.resource.target_config.disks == [{"name":"evo-e2e-ops-r7a1-g16-rv-boot","related_disk_id":"boot1","disk_type_name":"SSD-NVMe"}])' "$FAKE_DIR/body.POST.backups.bv.action" >/dev/null ||
	{ echo "FAIL: Г-16: тело восстановления ВМ не то: $(cat "$FAKE_DIR/body.POST.backups.bv.action" 2>/dev/null)"; fail=1; }
# План защиты не запускает копирование: расписание выключено, немедленного
# запуска нет.
jq -e '.execute_immediately == false and (.schedules | length == 1) and .schedules[0].enabled == false and .resources == [{"resource_id":"d1","resource_type":"disk"}]' "$FAKE_DIR/body.POST.protection-plans" >/dev/null ||
	{ echo "FAIL: Г-16: тело плана защиты не то: $(cat "$FAKE_DIR/body.POST.protection-plans" 2>/dev/null)"; fail=1; }
if grep -v '::add-mask::' "$tmp/out" | grep -qw 'bd\|bv\|pp\|boot1'; then echo "FAIL: Г-16: id в строке лога"; fail=1; fi

# Копия не создана (отказ платформы): восстановления и удаления этой копии
# нет, проба идёт дальше — отказ и есть ответ; код 0.
g16_world
fake_evo_answer provision 0 1 '{"error":{"reason":"QUOTA_EXCEEDED","message":"нет квоты"}}'
cat >"$FAKE_DIR/http" <<'H'
POST /backups 422 {"code":"backup_not_allowed","message":"no"}
POST /protection-plans 422 {"code":"x","message":"no"}
H
rc=0
PROBES=g16 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-16, отказы: код" "$rc" 0
want "Г-16, отказы: запросы" "$(calls)" "POST /backups;GET /backups$L;POST /protection-plans;GET /backups$L;$SW"
grep -q 'Г-16: копия диска.*отказ HTTP 422' "$tmp/out" || { echo "FAIL: Г-16: отказ копии не назван"; fail=1; }
grep -q 'Г-16: ВМ.*QUOTA_EXCEEDED' "$tmp/out" || { echo "FAIL: Г-16: отказ ВМ не назван"; fail=1; }

# После восстановления копию какое-то время нельзя удалить (прогон 202:
# 422 backup_restore_in_progress при состоянии created): проба повторяет
# удаление, пока запрет не снят, и записывает, сколько он держался.
g16_world
fake_evo_answer provision 0 1 '{"error":{"reason":"API_ERROR","message":"boom"}}'
fake_evo_answer disk_list 0 0 '{"disks":[{"id":"rd1","name":"evo-e2e-ops-r7a1-g16-rd","state":"available","attached_to":[]}]}'
# disk_list читают: появление восстановленного диска и диск после удаления
# копии; дальше — уборка.
cp "$FAKE_DIR/disk_list.0.json" "$FAKE_DIR/disk_list.1.json"
fake_evo_answer disk_list 2 0 '{"disks":[]}'
cat >"$FAKE_DIR/http" <<'H'
POST /backups 201 {"id":"bd","state":"created"}
POST /backups/bd/action 201 {"resource":{}}
DELETE! /backups/bd 422 [{"message":"Backup cannot be deleted while restore is in progress","code":"backup_restore_in_progress"}]
DELETE! /backups/bd 422 [{"message":"Backup cannot be deleted while restore is in progress","code":"backup_restore_in_progress"}]
DELETE! /backups/bd 422 [{"message":"Backup cannot be deleted while restore is in progress","code":"backup_restore_in_progress"}]
DELETE! /backups/bd 204
DELETE /backups/bd 404 [{"code":"backup_not_found"}]
GET! /backups/bd 200 {"id":"bd","state":"created"}
GET! /backups/bd 200 {"id":"bd","state":"created","last_restore_time":"t"}
GET /backups/bd 404
POST /protection-plans 422 [{"code":"value_error"}]
H
rc=0
# Предел ожидания — с запасом, а не секунда: повторы кончаются ответом 204
# заглушки, а не часами. С PROBE_WAIT=1 на медленном раннере окно
# закрывалось до первого повтора, и случай краснел в чужих PR (#1535).
PROBE_WAIT=120 PROBES=g16 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-16, запрет после восстановления: код" "$rc" 0
grep -q 'Г-16: восстановление диска.*проект диска по карточке: не прочитан (HTTP 404)' "$tmp/out" || { echo "FAIL: Г-16: непрочитанная карточка диска не названа кодом"; grep 'восстановление диска' "$tmp/out" | sed 's/^/  | /'; fail=1; }
# В этом мире второе восстановление принято (2xx), а второго диска за
# предел ожидания нет: диск может появиться после уборки области — платный
# остаток, которого никто не видел. Проба
# говорит это предупреждением и называет, что сделать после прогона.
grep -q '::warning::Г-16: второе восстановление принято, а второго диска за .* с нет' "$tmp/out" || { echo "FAIL: Г-16: принятое второе восстановление без диска не названо предупреждением"; grep 'второе восстановление' "$tmp/out" | sed 's/^/  | /'; fail=1; }
grep -q 'Г-16: второе восстановление.*через 30 минут — уборка области' "$tmp/out" || { echo "FAIL: Г-16: в строке нет отложенной уборки"; fail=1; }
want "Г-16, запрет после восстановления: DELETE до принятия и повтор после исчезновения" "$(grep -c '^DELETE /backups/bd$' "$FAKE_DIR/calls")" 6
grep -q 'удаление копии диска.*запрет «идёт восстановление» снят через .* с (попыток: 4).*повтор после исчезновения — HTTP 404' "$tmp/out" || { echo "FAIL: Г-16: время запрета после восстановления не записано"; grep 'удаление копии' "$tmp/out" | sed 's/^/  | /'; fail=1; }

# У загрузочного диска в disk_list нет типа: без него платформа отвергает
# восстановление ВМ (прогон 202), проба его не шлёт и говорит почему.
g16_world
fake_evo_answer disk_create 0 1 '{"error":{"reason":"API_ERROR","message":"boom"}}'
fake_evo_answer disk_list 0 0 '{"disks":[{"id":"boot1","name":"evo-e2e-ops-r7a1-g16-boot","bootable":true,"state":"in_use","attached_to":["evo-e2e-ops-r7a1-g16"]}]}'
fake_evo_answer disk_list 1 0 '{"disks":[]}'
cat >"$FAKE_DIR/http" <<'H'
POST /backups 201 {"id":"bv","state":"created"}
GET! /backups/bv 200 {"id":"bv","state":"created"}
GET /backups/bv 404
DELETE /backups/bv 204
H
rc=0
PROBE_WAIT=1 PROBES=g16 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-16, диск без типа: код" "$rc" 0
if grep -q '^POST /backups/bv/action' "$FAKE_DIR/calls"; then echo "FAIL: Г-16: восстановление ВМ ушло без типа диска"; fail=1; fi
grep -q 'Г-16: восстановление ВМ.*тип не найден' "$tmp/out" || { echo "FAIL: Г-16: не сказано, что типа диска нет"; sed 's/^/  | /' "$tmp/out"; fail=1; }

# Копия создана, но не дошла до created (error_creating): из неё не
# восстанавливают; удаление копии и остальное идёт.
g16_world
fake_evo_answer provision 0 1 '{"error":{"reason":"API_ERROR","message":"boom"}}'
cat >"$FAKE_DIR/http" <<'H'
POST /backups 201 {"id":"bd","state":"creating"}
GET! /backups/bd 200 {"id":"bd","state":"error_creating"}
GET /backups/bd 404
DELETE /backups/bd 204
POST /protection-plans 422 {"code":"x"}
H
rc=0
PROBES=g16 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-16, копия не готова: код" "$rc" 0
if grep -q '/action' "$FAKE_DIR/calls"; then echo "FAIL: Г-16: восстановление из копии, которая не дошла до created"; fail=1; fi
grep -q 'Г-16: копия диска, ожидание готовности.*error_creating' "$tmp/out" || { echo "FAIL: Г-16: состояние неготовой копии не названо"; fail=1; }
want "Г-16, копия не готова: копия удалена" "$(grep -c '^DELETE /backups/bd$' "$FAKE_DIR/calls")" 3

# Копия ресурса пробы под чужим именем (её создал план защиты): уборка по
# префиксу её не найдёт — проба удаляет её по id; копию чужого ресурса не
# трогает. Остаток с именем пробы убирает уборка области (виды backup, pplan).
g16_world
fake_evo_answer disk_create 0 0 '{"disk_id":"3f2b8c1e-1111-4222-8333-44445555aaaa","status":"ok"}'
fake_evo_answer provision 0 1 '{"error":{"reason":"API_ERROR","message":"boom"}}'
cat >"$FAKE_DIR/http" <<'H'
POST /backups 500 {"message":"boom"}
POST /protection-plans 500 {"message":"boom"}
GET! /backups?project_id=p&limit=1000 200 {"items":[],"total":0}
GET! /backups?project_id=p&limit=1000 200 {"items":[{"id":"auto1","name":"plan-copy","resource":{"resource_id":"3f2b8c1e-1111-4222-8333-44445555aaaa"}},{"id":"foreign","name":"other 3f2b8c1e-1111-4222-8333-44445555aaaa","resource":{"resource_id":"zz"}}],"total":2}
GET! /protection-plans?project_id=p&limit=1000 200 {"items":[{"id":"ppleft","name":"evo-e2e-ops-r7a1-g16-pp"},{"id":"ppother","name":"prod-plan"}],"total":2}
GET! /backups?project_id=p&limit=1000 200 {"items":[{"id":"bleft","name":"evo-e2e-ops-r7a1-g16-bd"},{"id":"foreign","name":"other"}],"total":2}
DELETE /backups/* 204
DELETE /protection-plans/* 204
H
rc=0
PROBES=g16 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-16, остатки: код" "$rc" 0
want "Г-16, остатки: удалено" "$(grep '^DELETE' "$FAKE_DIR/calls" | sort | tr '\n' ';')" "DELETE /backups/auto1;DELETE /backups/bleft;DELETE /protection-plans/ppleft;"

# id диска пробы — не UUID (один символ): отбор «чужих» копий по нему
# выключен, ни одна копия не тронута.
g16_world
fake_evo_answer disk_create 0 0 '{"disk_id":"a","status":"ok"}'
fake_evo_answer provision 0 1 '{"error":{"reason":"API_ERROR","message":"boom"}}'
cat >"$FAKE_DIR/http" <<'H'
POST /backups 500 {"message":"boom"}
POST /protection-plans 500 {"message":"boom"}
GET! /backups?project_id=p&limit=1000 200 {"items":[],"total":0}
GET! /backups?project_id=p&limit=1000 200 {"items":[{"id":"x1","name":"a-backup","resource":{"resource_id":"a"}},{"id":"x2","name":"data","resource":{"resource_id":"abc"}}],"total":2}
DELETE /backups/* 204
H
rc=0
PROBES=g16 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-16, id не UUID: код" "$rc" 0
if grep -q '^DELETE' "$FAKE_DIR/calls"; then echo "FAIL: Г-16: по id не вида UUID удалена копия: $(grep '^DELETE' "$FAKE_DIR/calls" | tr '\n' ' ')"; fail=1; fi
grep -q 'не UUID: отбор по ним выключен' "$tmp/out" || { echo "FAIL: Г-16: выключенный отбор не назван"; fail=1; }

# Восстановленной ВМ платформа выдала публичный адрес не под именем пробы
# (уборка ищет адреса по имени fip-<префикс> и его не найдёт): проба
# удаляет ВМ и освобождает адрес по id (заключение 133, К2).
g16_world
fake_evo_answer disk_create 0 1 '{"error":{"reason":"API_ERROR","message":"boom"}}'
fake_evo_answer disk_list 0 0 '{"disks":[{"id":"boot1","name":"evo-e2e-ops-r7a1-g16-boot","bootable":true,"disk_type":"SSD-NVMe","state":"in_use","attached_to":["evo-e2e-ops-r7a1-g16"]}]}'
fake_evo_answer vm_list 0 0 '{"vms":[{"id":"rvid","name":"evo-e2e-ops-r7a1-g16-rv"}]}'
fake_evo_answer vm_list 1 0 '{"vms":[]}'
fake_evo_answer release_floating_ip 0 0 '{"status":"released"}'
cat >"$FAKE_DIR/http" <<'H'
POST /backups 201 {"id":"bv","state":"created"}
GET! /backups/bv 200 {"id":"bv","state":"created"}
GET! /backups/bv 200 {"id":"bv","state":"created"}
GET /backups/bv 404
POST /backups/bv/action 201 {"id":"bv"}
GET /vms/rvid 200 {"id":"rvid","interfaces":[{"floating_ip":{"id":"fipx","name":"auto-fip"}},{"floating_ip":null}]}
DELETE /backups/bv 204
H
rc=0
PROBES=g16 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
grep -q 'публичных адресов у неё: 1, из них не под именем пробы: 1' "$tmp/out" || { echo "FAIL: Г-16: адрес восстановленной ВМ не назван"; sed 's/^/  | /' "$tmp/out"; fail=1; }
want "Г-16, адрес восстановленной ВМ: ВМ удалена, адрес освобождён" "$(grep -c '^destroy yes=1' "$FAKE_DIR/evo-calls") $(grep -c '^release_floating_ip yes=1' "$FAKE_DIR/evo-calls")" "1 1"
if grep -v '::add-mask::' "$tmp/out" | grep -qw 'fipx\|rvid'; then echo "FAIL: Г-16: id адреса или ВМ в строке лога"; fail=1; fi

# Восстановление ВМ принято, а ВМ не появилась: предупреждение о дисках,
# которые уборка по имени не найдёт.
g16_world
fake_evo_answer disk_create 0 1 '{"error":{"reason":"API_ERROR","message":"boom"}}'
fake_evo_answer disk_list 0 0 '{"disks":[{"id":"boot1","name":"evo-e2e-ops-r7a1-g16-boot","bootable":true,"disk_type":"SSD-NVMe","state":"in_use","attached_to":["evo-e2e-ops-r7a1-g16"]}]}'
fake_evo_answer vm_get 0 1 '{"error":{"reason":"NOT_FOUND","message":"нет"}}'
cat >"$FAKE_DIR/http" <<'H'
POST /backups 201 {"id":"bv","state":"created"}
GET! /backups/bv 200 {"id":"bv","state":"created"}
GET! /backups/bv 200 {"id":"bv","state":"created"}
GET /backups/bv 404
POST /backups/bv/action 201 {"id":"bv"}
DELETE /backups/bv 204
H
rc=0
PROBE_WAIT=1 PROBES=g16 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
grep -q '::warning::Г-16: восстановление ВМ принято, но ВМ не появилась' "$tmp/out" || { echo "FAIL: Г-16: нет предупреждения о ВМ, которая не появилась"; fail=1; }

# Список копий не полон (total больше, чем отдано) или не прочитан: вид не
# считается чистым — уборка области падает, а не говорит «остатков нет».
world
: >"$FAKE_DIR/http"
echo 'GET /backups[?]* 200 {"items":[],"total":1001}' >"$FAKE_DIR/http.default"
fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
rc=0
PROBES="" "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "список копий не полон и список планов не прочитан: код" "$rc" 1
for s in 'backup: список не прочитан' 'pplan: список не прочитан'; do
	grep -q "$s" "$tmp/out" || { echo "FAIL: непрочитанный список не назван: $s"; sed 's/^/  | /' "$tmp/out"; fail=1; }
done

# Стенд (план 1.9, Г-50): общая уборка завершённых запусков видит в
# списках ВМ, адрес, диск, подсеть, группу, копию и план стенда и ничего из
# них не удаляет; уборка по префиксу стенда — отказ до чтения списков.
# shellcheck source-path=SCRIPTDIR source=e2e_stand.sh
. "$here/e2e_stand.sh"
world
: >"$FAKE_DIR/http"
printf '#!/bin/sh\nexit 0\n' >"$tmp/bin/gh"
chmod +x "$tmp/bin/gh"
S=$STAND_PREFIX
fake_evo_answer vm_list 0 0 '{"vms":[{"id":"svm","name":"'"$S"'-vm"}]}'
fake_evo_answer list_floating_ips 0 0 '{"floating_ips":[{"id":"sfip","name":"fip-'"$S"'-vm-abc123","state":"available","available":true}]}'
fake_evo_answer disk_list 0 0 '{"disks":[{"id":"sdisk","name":"'"$S"'-data","state":"available","attached_to":[]}]}'
fake_evo_answer list_subnets 0 0 '{"subnets":[{"id":"ssn","name":"'"$S"'-sn"}]}'
fake_evo_answer list_security_groups 0 0 '{"security_groups":[{"id":"ssg","name":"'"$S"'-sg"}]}'
printf '%s\n' 'GET /backups[?]* 200 {"items":[{"id":"sbk","name":"'"$S"'-bk"}],"total":1}' 'GET /protection-plans[?]* 200 {"items":[{"id":"spp","name":"'"$S"'-pp"}],"total":1}' \
	"GET $RM/tags[?]* 200 {\"tags\":[{\"id\":\"stag\",\"tagKeyValue\":\"$S-tag=x\"}]}" >"$FAKE_DIR/http.default"
rc=0
PROBES=g20 GITHUB_REPOSITORY=o/r GH_TOKEN=t E2E_LIVE_TTL=0 "$here/cloud-live.sh" sweep evo-e2e- ops >"$tmp/out" 2>&1 || rc=$?
want "стенд, общая уборка: код" "$rc" 0
if grep -q '^DELETE' "$FAKE_DIR/calls" || grep -q 'yes=1' "$FAKE_DIR/evo-calls"; then echo "FAIL: общая уборка тронула стенд: $(calls) $(tr '\n' ';' <"$FAKE_DIR/evo-calls")"; fail=1; fi
world
: >"$FAKE_DIR/http"
rc=0
GITHUB_REPOSITORY=o/r GH_TOKEN=t E2E_LIVE_TTL=0 "$here/cloud-live.sh" sweep "$S" ops >"$tmp/out" 2>&1 || rc=$?
want "стенд, уборка по его префиксу: отказ" "$rc" 1
grep -q 'не evo-e2e-\*' "$tmp/out" || { echo "FAIL: отказ уборки по префиксу стенда не назван"; sed 's/^/  | /' "$tmp/out"; fail=1; }
if [ -s "$FAKE_DIR/calls" ] || grep -q 'yes=1' "$FAKE_DIR/evo-calls" 2>/dev/null; then echo "FAIL: уборка по префиксу стенда что-то слала"; fail=1; fi

# Общая уборка без PROJECT (шаг без секрета проекта): списки копий и планов
# не прочитаны — провал, а не молчаливый пропуск вида.
world
: >"$FAKE_DIR/http"
printf '#!/bin/sh\nexit 0\n' >"$tmp/bin/gh"
chmod +x "$tmp/bin/gh"
rc=0
PROJECT='' GITHUB_REPOSITORY=o/r GH_TOKEN=t E2E_LIVE_TTL=0 "$here/cloud-live.sh" sweep evo-e2e-ops-r7a1 ops >"$tmp/out" 2>&1 || rc=$?
want "уборка без PROJECT: код" "$rc" 1
grep -q 'нет PROJECT' "$tmp/out" || { echo "FAIL: уборка без PROJECT не назвала причину"; fail=1; }

# Отказ по квоте останавливает свою пробу, а не следующую: после квоты на
# группе безопасности (Г-11) проба Г-16 делает копию своей ВМ.
g16_world
fake_evo_answer disk_create 0 1 '{"error":{"reason":"API_ERROR","message":"boom"}}'
cat >"$FAKE_DIR/http" <<'H'
POST /security-groups 422 {"code":"quota_exceeded"}
POST /backups 500 {"message":"boom"}
H
rc=0
PROBES="g11 g16" "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "квота в Г-11 не выключает Г-16: копия ВМ запрошена" "$(grep -c '^POST /backups$' "$FAKE_DIR/calls")" 1

# Область dbchange (пробы Г-13…Г-15): изменение готового кластера DBaaS
# прямым PATCH. PostgreSQL: класс на шаг вверх → возврат класса → диск
# больше → число узлов; после каждого принятого шага — ожидание исходного
# состояния кластера. Ресурсов область не создаёт.
S='https://postgresql.api.cloud.ru/v1/clusters/c1'
db_world() {
	world
	fake_evo_answer pg_specs 0 0 '{"specifications":[{"id":"s1","cpu":2,"memory_gb":4,"deployment_mode":"standard","max_hosts":3},{"id":"s3","cpu":8,"memory_gb":16,"deployment_mode":"standard"},{"id":"s2","cpu":4,"memory_gb":8,"deployment_mode":"standard"},{"id":"h2","cpu":4,"memory_gb":4,"deployment_mode":"ha"}]}'
	fake_evo_answer redis_specs 0 0 '{"specifications":[{"id":"s1","cpu":2,"memory_gb":4,"deployment_mode":"standard"},{"id":"s2","cpu":4,"memory_gb":8,"deployment_mode":"standard"}]}'
}
C='"id":"c1","specification_id":"s1","instances":1,"storage":{"pg_data_gb":20}'
db_world
cat >"$FAKE_DIR/http" <<H
GET! $S 200 {$C,"status":"RUNNING"}
PATCH! $S 200 {"id":"op1"}
GET! $S 200 {$C,"status":"UPDATING"}
GET! $S 200 {$C,"status":"RUNNING"}
PATCH! $S 200 {"id":"op2"}
GET! $S 200 {$C,"status":"UPDATING"}
GET! $S 200 {$C,"status":"RUNNING"}
PATCH! $S 400 {"code":"INVALID_ARGUMENT","message":"storage step is 50"}
PATCH! $S 200 {"id":"op4"}
GET! $S 200 {$C,"status":"UPDATING"}
GET $S 200 {$C,"status":"RUNNING"}
H
: >"$FAKE_DIR/bodies"
rc=0
DB_KIND=pg DB_CLUSTER_ID=c1 DB_SETTLE=0 "$here/cloud-live.sh" dbchange >"$tmp/out" 2>&1 || rc=$?
want "Г-13: код" "$rc" 0
want "Г-13: запросы по порядку" "$(sed "s#$S#C#" "$FAKE_DIR/calls" | tr '\n' ';')" "GET C;PATCH C;GET C;GET C;PATCH C;GET C;GET C;PATCH C;PATCH C;GET C;GET C;"
want "Г-13: тела PATCH — класс вверх, возврат, диск, узлы" "$(jq -c 'select(has("keyId") | not) | del(.cluster_id)' "$FAKE_DIR/bodies" | tr '\n' ';')" '{"specification_id":"s2"};{"specification_id":"s1"};{"storage":{"pg_data_gb":30}};{"instances":2};'
for s in 'Г-13: класс на шаг вверх.*HTTP 200.*UPDATING → RUNNING' 'Г-13: возврат класса.*HTTP 200' 'Г-13: диск больше.*отказ HTTP 400.*машинный код: INVALID_ARGUMENT' 'Г-13: число узлов.*HTTP 200'; do
	grep -q "$s" "$tmp/out" || { echo "FAIL: Г-13: нет строки «$s»"; sed 's/^/  | /' "$tmp/out"; fail=1; }
done
if grep -v '::add-mask::' "$tmp/out" | grep -qw 'c1\|op1'; then echo "FAIL: Г-13: id в строке лога"; fail=1; fi
if grep -q '^DELETE\|yes=1' "$FAKE_DIR/calls" "$FAKE_DIR/evo-calls"; then echo "FAIL: dbchange что-то удаляла или создавала через evo"; fail=1; fi

# Отказ по квоте на классе вверх (машинный код): возврата и следующих шагов нет.
db_world
cat >"$FAKE_DIR/http" <<H
GET $S 200 {$C,"status":"RUNNING"}
PATCH $S 429 {"code":"RESOURCE_EXHAUSTED","message":"quota of 3f2b8c1e-1111-4222-8333-444455556666","details":[{"reason":"QUOTA_EXCEEDED"}]}
H
rc=0
DB_KIND=pg DB_CLUSTER_ID=c1 DB_SETTLE=0 "$here/cloud-live.sh" dbchange >"$tmp/out" 2>&1 || rc=$?
want "Г-13, квота: код" "$rc" 0
want "Г-13, квота: один PATCH" "$(grep -c '^PATCH' "$FAKE_DIR/calls")" 1
grep -q 'квота по машинному коду: да' "$tmp/out" || { echo "FAIL: Г-13: квота не названа"; sed 's/^/  | /' "$tmp/out"; fail=1; }
# То же, когда details — объект, а не массив объектов.
db_world
cat >"$FAKE_DIR/http" <<H
GET $S 200 {$C,"status":"RUNNING"}
PATCH $S 429 {"code":"RESOURCE_EXHAUSTED","details":{"reason":"QUOTA_EXCEEDED"}}
H
rc=0
DB_KIND=pg DB_CLUSTER_ID=c1 DB_SETTLE=0 "$here/cloud-live.sh" dbchange >"$tmp/out" 2>&1 || rc=$?
want "Г-13, квота, details — объект: один PATCH" "$(grep -c '^PATCH' "$FAKE_DIR/calls")" 1

# Отказ с пустым телом (прогон 212, DB-4, DB-28): причина — в заголовках
# grpc-status и grpc-message (значение в процентной кодировке gRPC), строка
# называет их; отказ без тела и без этих заголовков так и назван — «не
# реализовано» отличается от «значение не принято».
db_world
cat >"$FAKE_DIR/http" <<H
GET $S 200 {$C,"status":"RUNNING"}
PATCH! $S 501 -
PATCH $S 400 -
H
printf '%s\n' "PATCH $S grpc-status: 12" "PATCH $S grpc-message: method%20is%20not%20implemented%3A%203f2b8c1e-1111-4222-8333-444455556666" >"$FAKE_DIR/http.h"
rc=0
DB_KIND=pg DB_CLUSTER_ID=c1 DB_SETTLE=0 "$here/cloud-live.sh" dbchange >"$tmp/out" 2>&1 || rc=$?
want "Г-13, пустое тело: код" "$rc" 0
grep -q 'Г-13: класс на шаг вверх.*отказ HTTP 501.*машинный код: UNIMPLEMENTED.*тело пустое; grpc-status 12 (UNIMPLEMENTED); grpc-message: method is not implemented: <id>' "$tmp/out" || { echo "FAIL: Г-13: отказ с пустым телом не назван по заголовкам grpc"; sed 's/^/  | /' "$tmp/out"; fail=1; }
if grep -q '3f2b8c1e-1111-4222-8333-444455556666' "$tmp/out"; then echo "FAIL: id из grpc-message в логе"; fail=1; fi
db_world
cat >"$FAKE_DIR/http" <<H
GET $S 200 {$C,"status":"RUNNING"}
PATCH $S 400 -
H
rc=0
DB_KIND=pg DB_CLUSTER_ID=c1 DB_SETTLE=0 "$here/cloud-live.sh" dbchange >"$tmp/out" 2>&1 || rc=$?
grep -q 'Г-13: класс на шаг вверх.*отказ HTTP 400.*машинный код: нет.*текст: тело пустое, заголовков grpc-status и grpc-message нет' "$tmp/out" || { echo "FAIL: Г-13: отказ без тела и без заголовков не назван"; sed 's/^/  | /' "$tmp/out"; fail=1; }
# Код вне 0–16 (ревью Qwen на #1664): назван числом, не пустыми скобками;
# «+» в grpc-message — буква, а не пробел (процентная кодировка gRPC — не
# форма x-www-form-urlencoded).
db_world
cat >"$FAKE_DIR/http" <<H
GET $S 200 {$C,"status":"RUNNING"}
PATCH $S 400 -
H
printf '%s\n' "PATCH $S grpc-status: 17" "PATCH $S grpc-message: a+b%20c" >"$FAKE_DIR/http.h"
rc=0
DB_KIND=pg DB_CLUSTER_ID=c1 DB_SETTLE=0 "$here/cloud-live.sh" dbchange >"$tmp/out" 2>&1 || rc=$?
grep -q 'Г-13: класс на шаг вверх.*машинный код: код 17.*grpc-status 17 (код 17); grpc-message: a+b c' "$tmp/out" || { echo "FAIL: Г-13: код gRPC вне 0–16 или «+» в тексте названы не так"; sed 's/^/  | /' "$tmp/out"; fail=1; }

# Кластер не вернулся в исходное состояние после смены класса: в него
# уходит только возврат класса; PATCH диска и узлов не шлётся — каждый
# PATCH поверх незавершённого повышает шанс кластера, который API не
# удаляет.
db_world
cat >"$FAKE_DIR/http" <<H
GET! $S 200 {$C,"status":"RUNNING"}
PATCH $S 200 {"id":"op"}
GET $S 200 {$C,"status":"UPDATING"}
H
: >"$FAKE_DIR/bodies"
rc=0
DB_KIND=pg DB_CLUSTER_ID=c1 DB_WAIT=1 DB_RETURN_WAIT=1 DB_SETTLE=0 "$here/cloud-live.sh" dbchange >"$tmp/out" 2>&1 || rc=$?
want "Г-13, кластер не вернулся: код" "$rc" 0
want "Г-13, кластер не вернулся: только класс и его возврат" "$(jq -c 'select(has("keyId") | not) | del(.cluster_id)' "$FAKE_DIR/bodies" | tr '\n' ';')" '{"specification_id":"s2"};{"specification_id":"s1"};'
grep -q 'кластер не вернулся в RUNNING, дальше не меняю' "$tmp/out" || { echo "FAIL: Г-13: остановка пробы не названа"; sed 's/^/  | /' "$tmp/out"; fail=1; }
# Срок всей пробы вышел: новый шаг не шлётся (К2).
db_world
cat >"$FAKE_DIR/http" <<H
GET $S 200 {$C,"status":"RUNNING"}
PATCH $S 200 {"id":"op"}
H
rc=0
DB_KIND=pg DB_CLUSTER_ID=c1 DB_BUDGET=0 DB_SETTLE=0 "$here/cloud-live.sh" dbchange >"$tmp/out" 2>&1 || rc=$?
want "Г-13, срок пробы вышел: ни одного PATCH" "$(grep -c '^PATCH' "$FAKE_DIR/calls" || true)" 0
grep -q 'срок пробы' "$tmp/out" || { echo "FAIL: Г-13: истёкший срок не назван"; fail=1; }

# Redis: класс вверх и возврат, диск больше, затем одна попытка уменьшить
# диск — ожидаемый отказ записан, кластер не тронут дальше.
R='https://redis.api.cloud.ru/v1/clusters/c1'
db_world
cat >"$FAKE_DIR/http" <<H
PATCH! $R 200 {"id":"op"}
PATCH! $R 200 {"id":"op"}
PATCH! $R 200 {"id":"op"}
PATCH! $R 400 {"code":"FAILED_PRECONDITION","message":"cannot shrink"}
GET $R 200 {"id":"c1","specification_id":"s1","storage_gib":8,"status":"RUNNING"}
H
: >"$FAKE_DIR/bodies"
rc=0
DB_KIND=redis DB_CLUSTER_ID=c1 DB_SETTLE=0 "$here/cloud-live.sh" dbchange >"$tmp/out" 2>&1 || rc=$?
want "Г-15: код" "$rc" 0
want "Г-15: тела PATCH" "$(jq -c 'select(has("keyId") | not) | del(.cluster_id)' "$FAKE_DIR/bodies" | tr '\n' ';')" '{"specification_id":"s2"};{"specification_id":"s1"};{"storage_gib":9};{"storage_gib":8};'
grep -q 'Г-15: диск меньше (ожидаемый отказ).*отказ HTTP 400' "$tmp/out" || { echo "FAIL: Г-15: отказ уменьшения диска не записан"; sed 's/^/  | /' "$tmp/out"; fail=1; }

# Kafka: диск больше, класс вверх, возврат — поле диска storage_gib.
K='https://kafka.api.cloud.ru/v1/clusters/c1'
db_world
fake_evo_answer kafka_specs 0 0 '{"specifications":[{"id":"k1","cpu":2,"memory_gb":4,"deployment_mode":"standard"},{"id":"k2","cpu":4,"memory_gb":8,"deployment_mode":"standard"}]}'
cat >"$FAKE_DIR/http" <<H
PATCH $K 200 {"id":"op"}
GET $K 200 {"cluster":{"id":"c1","specification_id":"k1","storage_gib":100,"status":"RUNNING"}}
H
: >"$FAKE_DIR/bodies"
rc=0
DB_KIND=kafka DB_CLUSTER_ID=c1 DB_SETTLE=0 "$here/cloud-live.sh" dbchange >"$tmp/out" 2>&1 || rc=$?
want "Г-14: код" "$rc" 0
want "Г-14: тела PATCH" "$(jq -c 'select(has("keyId") | not) | del(.cluster_id)' "$FAKE_DIR/bodies" | tr '\n' ';')" '{"storage_gib":110};{"specification_id":"k2"};{"specification_id":"k1"};'
grep -q 'Г-14: возврат класса.*HTTP 200' "$tmp/out" || { echo "FAIL: Г-14: возврат класса не записан"; sed 's/^/  | /' "$tmp/out"; fail=1; }

# Нет кластера или вида — область отказывает, запросов нет.
db_world
: >"$FAKE_DIR/http"
rc=0
DB_KIND=mysql DB_CLUSTER_ID=c1 "$here/cloud-live.sh" dbchange >"$tmp/out" 2>&1 || rc=$?
want "dbchange, чужой вид: код" "$rc" 1
[ ! -s "$FAKE_DIR/calls" ] || { echo "FAIL: dbchange с чужим видом слала запросы"; fail=1; }

# Область k8schange (проба Г-12 с Г6): группа узлов кластера job k8s-smoke
# прямыми запросами mk8s v3 — масштаб 1→2 и повтор сразу, 2→1, версия
# кластера, затем группы, вторая группа (evo) и её удаление, пока она
# создаётся, масштаб до 0, удаление последней группы. Каждая строка —
# первое чтение после ответа и форма error операции; отказ — ответ, не
# провал; шаг поверх незавершённого и после срока пробы не шлётся.
MK=https://mk8s.api.cloud.ru/v3
P=$MK/nodePools/np1 P2=$MK/nodePools/np2 KC=$MK/clusters/c1 O=$MK/operations
pool() { printf '{"id":"%s","status":"OBJECT_STATUS_%s","scalePolicy":{"fixedScale":{"count":%s}},"version":"v1.31.1"}' "${3:-np1}" "$1" "$2"; }
k8s_world() {
	world
	fake_evo_answer k8s_nodepools 0 0 '{"node_pools":[{"id":"np1","name":"np-e2e","status":"OBJECT_STATUS_RUNNING","desired":1}]}'
	fake_evo_answer k8s_add_nodepool 0 0 '{"status":"creating","nodepool_id":"np2","operation_id":"op9"}'
}
k8s_world
cat >"$FAKE_DIR/http" <<H
PATCH! $P 200 {"id":"op1","done":false}
GET! $P 200 $(pool RUNNING 2)
PATCH! $P 200 {"id":"op2","done":false}
GET! $O/op1 200 {"id":"op1","done":false,"error":{}}
GET! $P 200 $(pool SCALING_UP 2)
GET! $P 200 $(pool RUNNING 2)
GET! $O/op1 200 {"id":"op1","done":true}
GET! $O/op2 200 {"id":"op2","done":true,"error":null}
PATCH! $P 200 {"id":"op3"}
GET! $P 200 $(pool SCALING_DOWN 1)
GET! $P 200 $(pool RUNNING 1)
GET! $KC 200 {"id":"c1","status":"OBJECT_STATUS_RUNNING","controlPlane":{"version":"v1.31.1"},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.0","v1.31.9"]}}
POST $KC:upgrade 200 {"id":"op4"}
GET! $KC 200 {"id":"c1","status":"OBJECT_STATUS_UPGRADING","controlPlane":{"version":"v1.31.1"}}
GET! $KC 200 {"id":"c1","status":"OBJECT_STATUS_RUNNING","controlPlane":{"version":"v1.32.0"}}
GET! $P 200 {"id":"np1","status":"OBJECT_STATUS_RUNNING","version":"v1.31.1","versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.0"]}}
POST $P:upgrade 400 {"code":9,"message":"cluster or node pool has state which prohibits node pool editing"}
DELETE! $P2 409 {"code":"FAILED_PRECONDITION","message":"node pool is being created"}
GET! $P2 200 $(pool PROVISIONING 1 np2)
GET! $P2 200 $(pool RUNNING 1 np2)
DELETE! $P2 200 {"id":"op5"}
GET! $P2 200 $(pool DELETING 1 np2)
GET! $P2 404 {"code":"NOT_FOUND"}
DELETE! $P2 404 {"code":"NOT_FOUND","message":"node pool not found"}
PATCH! $P 400 {"code":"INVALID_ARGUMENT","message":"count must be at least 1"}
DELETE! $P 200 {"id":"op6"}
GET! $P 200 $(pool DELETING 1)
GET $P 404 {"code":"NOT_FOUND"}
GET $O/* 200 {"done":true,"error":{"code":0}}
H
: >"$FAKE_DIR/bodies"
rc=0
K8S_CLUSTER_ID=c1 K8S_UPGRADE_TO=v1.32.1 K8S_SETTLE=1000 "$here/cloud-live.sh" k8schange >"$tmp/out" 2>&1 || rc=$?
want "Г-12: код" "$rc" 0
# Версия обновления — новейшая из тех, что карточка кластера (затем
# группы) называет допустимыми (versionUpgrade.availableVersions), а не
# версия каталога K8S_UPGRADE_TO: прогон 215 — каталог дал v1.36.3, кластер
# её отверг (K8S-18).
want "Г-12: тела запросов — масштаб 2, повтор 2, 1, версия кластера и группы по карточке, 0" "$(jq -c 'select(has("keyId") | not)' "$FAKE_DIR/bodies" | tr '\n' ';')" '{"scalePolicy":{"fixedScale":{"count":2}}};{"scalePolicy":{"fixedScale":{"count":2}}};{"scalePolicy":{"fixedScale":{"count":1}}};{"version":"v1.32.0"};{"version":"v1.32.0"};{"scalePolicy":{"fixedScale":{"count":0}}};'
# Обновление версии — долгий и необратимый шаг — идёт после второй группы:
# зависшее обновление не съедает её.
first() { grep -n "$1" "$FAKE_DIR/calls" | head -1 | cut -d: -f1; }
[ "$(first "^DELETE $P2")" -lt "$(first ':upgrade$')" ] || { echo "FAIL: Г-12: обновление версии раньше второй группы"; sed 's/^/  | /' "$FAKE_DIR/calls"; fail=1; }
want "Г-12: удаления — вторая группа (отказ, готовая, повтор) и последняя" "$(grep '^DELETE' "$FAKE_DIR/calls" | sed "s#$MK##" | tr '\n' ';')" "DELETE /nodePools/np2;DELETE /nodePools/np2;DELETE /nodePools/np2;DELETE /nodePools/np1;"
for s in 'Г-12: масштаб 1→2.*первое чтение после ответа: OBJECT_STATUS_RUNNING/2 узл.*повтор сразу: HTTP 200, вторая операция; операция сразу: done=false, error: {}; состояния: .*SCALING_UP.*операция в конце: done=true, error: нет поля; вторая операция в конце: done=true, error: null' \
	'Г-12: масштаб 2→1.*SCALING_DOWN/1 узл.* → OBJECT_STATUS_RUNNING/1 узл' \
	'Г-12: обновление версии кластера: цель.*карточка: \["v1.32.0","v1.31.9"\], upgradeAvailable=true; выбрана v1.32.0; каталог: v1.32.1' \
	'Г-12: обновление версии кластера ok.*UPGRADING/v1.31.1 → OBJECT_STATUS_RUNNING/v1.32.0.*операция в конце: done=true, error: объект, ключи code' \
	'Г-12: обновление версии группы: цель.*карточка: \["v1.32.0"\], upgradeAvailable=true; выбрана v1.32.0' \
	'Г-12: обновление версии группы ok.*отказ HTTP 400.*машинный код: 9 (FAILED_PRECONDITION)' \
	'Г-12: удаление создающейся группы.*отказ HTTP 409' 'Г-12: вторая группа готова.*PROVISIONING.* → OBJECT_STATUS_RUNNING' \
	'Г-12: удаление готовой группы.*DELETING/1 узл.* → нет (404)' 'Г-12: повтор удаления после исчезновения.*отказ HTTP 404.*NOT_FOUND' \
	'Г-12: масштаб 1→0.*отказ HTTP 400.*evo сегодня: k8s_nodepool_scale' 'Г-12: удаление последней группы.*DELETING/1 узл.* → нет (404)'; do
	grep -q "$s" "$tmp/out" || { echo "FAIL: Г-12: нет строки «$s»"; sed 's/^/  | /' "$tmp/out"; fail=1; }
done
if grep -v '::add-mask::' "$tmp/out" | grep -qw 'c1\|np1\|np2\|op1\|op2'; then echo "FAIL: Г-12: id в строке лога"; fail=1; fi
want "Г-12: через evo создана только вторая группа" "$(grep -c 'yes=1' "$FAKE_DIR/evo-calls")" 1
grep -q '^k8s_add_nodepool yes=1' "$FAKE_DIR/evo-calls" || { echo "FAIL: Г-12: вторая группа не через evo"; fail=1; }

# Масштаб 1→2 не дошёл до конца (группа так и в SCALING_UP): дальше ни
# одного запроса записи — масштаб, версия и удаления поверх незавершённого
# не шлются; вторая группа не создаётся.
k8s_world
cat >"$FAKE_DIR/http" <<H
PATCH $P 200 {"id":"op1"}
GET $P 200 $(pool SCALING_UP 2)
GET $O/* 200 {"done":false}
H
: >"$FAKE_DIR/bodies"
rc=0
K8S_CLUSTER_ID=c1 K8S_UPGRADE_TO=v1.32.1 K8S_WAIT=1 "$here/cloud-live.sh" k8schange >"$tmp/out" 2>&1 || rc=$?
want "Г-12, группа не устоялась: код" "$rc" 0
want "Г-12, группа не устоялась: только масштаб и его повтор" "$(grep -c '^PATCH' "$FAKE_DIR/calls")" 2
want "Г-12, группа не устоялась: ни версии, ни удалений" "$(grep -c '^POST\|^DELETE' "$FAKE_DIR/calls" || true)" 0
if grep -q 'k8s_add_nodepool' "$FAKE_DIR/evo-calls"; then echo "FAIL: Г-12: вторая группа поверх незавершённого масштаба"; fail=1; fi
grep -q 'прошлый шаг не завершился' "$tmp/out" || { echo "FAIL: Г-12: остановка не названа"; sed 's/^/  | /' "$tmp/out"; fail=1; }

# Срок пробы вышел — ни одного запроса записи; версии некуда обновлять —
# строка «не покрыто», запросов обновления нет.
k8s_world
: >"$FAKE_DIR/http"
rc=0
K8S_CLUSTER_ID=c1 K8S_BUDGET=0 "$here/cloud-live.sh" k8schange >"$tmp/out" 2>&1 || rc=$?
want "Г-12, срок вышел: код" "$rc" 0
want "Г-12, срок вышел: запросов к mk8s нет" "$(if [ -f "$FAKE_DIR/calls" ]; then grep -c mk8s "$FAKE_DIR/calls" || true; else echo 0; fi)" 0
grep -q 'обновление версии кластера.*срок пробы' "$tmp/out" || { echo "FAIL: Г-12: версия после срока не названа"; sed 's/^/  | /' "$tmp/out"; fail=1; }
grep -q 'срок пробы' "$tmp/out" || { echo "FAIL: Г-12: истёкший срок не назван"; fail=1; }

# Карточка кластера не называет версий обновления — обновления не шлются
# (ни кластера, ни группы), строка «не покрыто» называет, что ответила
# карточка и что предлагал каталог; масштаб до 0 и удаление идут дальше.
k8s_world
cat >"$FAKE_DIR/http" <<H
PATCH! $P 200 {"id":"op1"}
GET! $P 200 $(pool RUNNING 2)
PATCH! $P 400 {"code":9,"message":"cluster or node pool has state which prohibits node pool editing"}
PATCH! $P 200 {"id":"op3"}
GET! $P 200 $(pool RUNNING 1)
DELETE! $P2 200 {"id":"op5"}
GET! $P2 404 {"code":5,"message":"resource not found"}
DELETE! $P2 404 {"code":5,"message":"resource not found"}
GET! $KC 200 {"id":"c1","status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":false,"availableVersions":[]}}
PATCH! $P 200 {"id":"op6"}
GET! $P 200 $(pool RUNNING 0)
DELETE! $P 200 {"id":"op7"}
GET $P 404 {"code":5}
GET $O/* 200 {"done":true}
H
: >"$FAKE_DIR/bodies"
rc=0
K8S_CLUSTER_ID=c1 K8S_UPGRADE_TO=v1.36.3 K8S_SETTLE=0 "$here/cloud-live.sh" k8schange >"$tmp/out" 2>&1 || rc=$?
want "Г-12, версий в карточке нет: код" "$rc" 0
want "Г-12, версий в карточке нет: обновлений не слали" "$(grep -c ':upgrade$' "$FAKE_DIR/calls" || true)" 0
want "Г-12, версий в карточке нет: масштаб до 0 и удаление последней группы" "$(grep -Ec "^(PATCH|DELETE) $P\$" "$FAKE_DIR/calls" | tr -d ' ')" 5
for s in 'Г-12: обновление версии кластера.*не покрыто.*карточка не называет версий обновления: \[\], upgradeAvailable=false; каталог: v1.36.3' \
	'Г-12: обновление версии группы.*не покрыто.*версия кластера не обновлена' \
	'повтор сразу: отказ HTTP 400, машинный код: 9 (FAILED_PRECONDITION)' \
	'Г-12: повтор удаления после исчезновения.*отказ HTTP 404.*машинный код: 5 (NOT_FOUND)'; do
	grep -q "$s" "$tmp/out" || { echo "FAIL: Г-12, версий в карточке нет: нет строки «$s»"; sed 's/^/  | /' "$tmp/out"; fail=1; }
done

# Не одна группа в кластере или нет кластера — запросов нет.
k8s_world
fake_evo_answer k8s_nodepools 0 0 '{"node_pools":[{"id":"np1"},{"id":"np3"}]}'
: >"$FAKE_DIR/http"
rc=0
K8S_CLUSTER_ID=c1 "$here/cloud-live.sh" k8schange >"$tmp/out" 2>&1 || rc=$?
want "Г-12, две группы: код" "$rc" 0
[ ! -s "$FAKE_DIR/calls" ] || { echo "FAIL: Г-12 с двумя группами слала запросы"; fail=1; }
k8s_world
rc=0
"$here/cloud-live.sh" k8schange >"$tmp/out" 2>&1 || rc=$?
want "Г-12 без кластера: код" "$rc" 1
[ ! -s "$FAKE_DIR/calls" ] || { echo "FAIL: Г-12 без кластера слала запросы"; fail=1; }

# Слова проб нет — область ничего не шлёт.
world
: >"$FAKE_DIR/http"
fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
rc=0
PROBES="" "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "без слов проб: код" "$rc" 0
want "без слов проб: только списки уборки" "$(calls)" "$SW"
# Строка списка — только «id<TAB>имя»: команда маски токена в список не
# попадает (иначе уборка шлёт DELETE по ней).
if grep -q '^DELETE' "$FAKE_DIR/calls"; then echo "FAIL: уборка без остатков что-то удаляла: $(calls)"; fail=1; fi

# Г-17: первое чтение тегов → тег в «Менеджере ресурсов»: создание, чтение,
# изменение → диск и ВМ с tag_ids в запросе создания → отбор по тегу в
# Compute и в «Менеджере» → диск с tag_names → снятие и назначение диску →
# ВМ удалена → удаление назначенного тега и повтор → диски удалены.
# Запись — только после чтения, только по id
# своего тега и на свои ВМ и диск (У3), удаление тега — после удаления ВМ
# (У4); все запросы к «Менеджеру» — на хост из спецификации (У1).
G=evo-e2e-ops-r7a1-g17
g17_world() {
	world
	fake_evo_answer list_subnets 0 0 '{"subnets":[{"id":"sn0","name":"default","availability_zone_id":"z2"}]}'
	fake_evo_answer image_get 0 0 '{"fields":[{"name":"hostname","filled_by":"evo","role":"vm_name"},{"name":"password","filled_by":"evo","role":"password"}]}'
	fake_evo_answer destroy 0 0 '{"status":"deleted"}'
	fake_evo_answer disk_delete 0 0 '{"status":"deleted"}'
	fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
}
g17_world
cat >"$FAKE_DIR/http" <<H
GET! $RM/tags[?]projectId=p&pageSize=100 200 {"tags":[{"id":"other","tagKeyValue":"env=prod","projectId":"p"}]}
GET! $RM/tags[?]projectId=p&pageSize=100 200 {"tags":[{"id":"other","tagKeyValue":"env=prod","projectId":"p"},{"id":"t1","tagKeyValue":"$G=probe","projectId":"p"}]}
GET! $RM/tags[?]projectId=p&pageSize=100 200 {"tags":[{"id":"other","tagKeyValue":"env=prod","projectId":"p"},{"id":"t1","tagKeyValue":"$G=probe","projectId":"p"}]}
POST $RM/tags 200 {"id":"t1","tagKeyValue":"$G=probe","projectId":"p","customerId":"c-secret"}
GET $RM/tags/t1[?]* 200 {"id":"t1","tagKeyValue":"$G=probe","projectId":"p"}
GET $RM/tags[?]projectId=p&key=* 200 {"tags":[{"id":"t1"}]}
PATCH $RM/tags/t1 200 {"id":"t1"}
POST! /disks 201 {"id":"d1"}
POST! /disks 201 {"id":"d2"}
GET /disks/d1 200 {"id":"d1","tags":[{"id":"t1","name":"$G"}]}
GET /disks/d2 200 {"id":"d2","tags":[{"id":"t1","name":"$G"}]}
POST .1/vms 201 [{"id":"vm1"}]
GET /vms/vm1 200 {"id":"vm1","tags":[{"id":"t1","name":"$G"}]}
GET /vms[?]* 200 {"items":[{"id":"vm1"}]}
GET $RM/resources[?]* 200 {"resources":[{"resourceId":"d1","resourceTypeName":"disk"},{"resourceId":"vm1","resourceTypeName":"vm"}]}
POST $RM/tags/t1/unassignResource 200 {}
POST $RM/tags/t1/assignResource 200 {}
DELETE! $RM/tags/t1[?]projectId=p 200 {}
DELETE $RM/tags/t1[?]projectId=p 404 {"code":5,"message":"not found"}
H
rc=0
PROBE_WAIT=1 PROBES=g17 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-17: код" "$rc" 0
want "Г-17: запросы по порядку" "$(calls)" "${TAGS}POST $RM/tags;${TAGS}GET $RM/tags/t1?projectId=p;GET $RM/tags?projectId=p&key=$G;PATCH $RM/tags/t1;POST /disks;GET /disks/d1;POST .1/vms;GET /vms/vm1;GET /vms?project_id=p&tag_ids=t1&limit=100;GET $RM/resources?projectIds=p&tagIds=t1&pageSize=100;POST /disks;GET /disks/d2;${TAGS}POST $RM/tags/t1/unassignResource;GET /disks/d1;POST $RM/tags/t1/assignResource;GET /disks/d1;DELETE $RM/tags/t1?projectId=p;DELETE $RM/tags/t1?projectId=p;GET /disks/d1;${TAGS}$SW"
want "Г-17: тело создания тега" "$(jq -c . "$FAKE_DIR/body.POST.https:..resource-manager.api.cloud.ru.v1.tags" 2>/dev/null)" "{\"key\":\"$G\",\"value\":\"probe\",\"description\":\"evo e2e probe\",\"projectId\":\"p\"}"
want "Г-17: ВМ и оба диска удалены" "$(grep -c '^destroy yes=1' "$FAKE_DIR/evo-calls") $(grep -c '^disk_delete yes=1' "$FAKE_DIR/evo-calls")" "1 2"
for s in 'Г-17: чтение тегов до записи.*тегов: 1.*тегов другого проекта в ответе: 0' "Г-17: создание тега.*пара в ответе: «$G=probe», проект тега: проект пробы" 'Г-17: чтение тега.*список уборки показывает созданный тег: да.*отбор по ключу — HTTP 200, найдено: 1' 'Г-17: изменение тега.*HTTP 200' 'Г-17: диск с tag_ids в запросе создания.*HTTP 201; tags в карточке диска: 1, поля тега: \["id","name"\]' 'Г-17: ВМ с tag_ids в запросе создания.*tags в карточке ВМ: 1.*отбор ВМ по tag_ids — HTTP 200, найдено: 1' 'Г-17: ресурсы по тегу в «Менеджере».*найдено: 2, виды: \["disk","vm"\]' 'Г-17: диск с tag_names.*id тега тот же, что у тега «Менеджера»: да; тегов с ключом пробы в «Менеджере»: 1' 'Г-17: снятие и назначение тега диску.*снятие — HTTP 200.*назначение — HTTP 200' 'Г-17: удаление тега, назначенного диску.*HTTP 200, повтор — HTTP 404.*tags диска после удаления тега: 1.*в «Менеджере»: 0'; do
	grep -q "$s" "$tmp/out" || { echo "FAIL: Г-17: нет строки «$s»"; grep 'Г-17' "$tmp/out" | sed 's/^/  | /'; fail=1; }
done
# Тело ВМ несёт tag_ids; в журнале нет id и значений полей тега (в объекте
# тега — организация: customerId).
jq -e '.[0].tag_ids == ["t1"]' "$FAKE_DIR/body.POST.https:..compute.api.cloud.ru.api.v1.1.vms" >/dev/null 2>&1 || { echo "FAIL: Г-17: в теле ВМ нет tag_ids"; fail=1; }
if grep -v '::add-mask::' "$tmp/out" | grep -q 't1\|vm1\|c-secret\|env=prod'; then echo "FAIL: Г-17: id или значение чужого поля в строке лога"; grep -v '::add-mask::' "$tmp/out" | grep 't1\|vm1\|c-secret\|env=prod' | sed 's/^/  | /'; fail=1; fi
if grep -q '::warning::Г-17' "$tmp/out"; then echo "FAIL: Г-17: предупреждение при одной сущности"; fail=1; fi
# У3: ни одной записи по чужому тегу и ни одного запроса вне двух хостов.
if grep -E '^(POST|PATCH|DELETE|PUT) ' "$FAKE_DIR/calls" | grep -q 'other'; then echo "FAIL: Г-17: запись по чужому тегу"; fail=1; fi
if grep -q '^[A-Z]* https://' "$FAKE_DIR/calls" && grep '^[A-Z]* https://' "$FAKE_DIR/calls" | grep -qv "^[A-Z]* $RM/"; then echo "FAIL: Г-17: запрос на хост вне Compute и «Менеджера»"; fail=1; fi

# У2: первое чтение не прошло — ни одной записи.
g17_world
echo "GET! $RM/tags[?]* 403 {\"code\":7,\"message\":\"permission denied\"}" >"$FAKE_DIR/http"
rc=0
PROBES=g17 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-17, чтение отказано: код" "$rc" 0
want "Г-17, чтение отказано: записи нет" "$(calls)" "$TAGS$SW"
grep -q 'Г-17.*не покрыто.*первое чтение тегов не прошло: HTTP 403.*запись не начинаю' "$tmp/out" || { echo "FAIL: Г-17: отказ первого чтения не назван"; grep 'Г-17' "$tmp/out" | sed 's/^/  | /'; fail=1; }

# У2: список проекта отдаёт тег другого проекта — тег шире проекта, записи нет.
g17_world
echo "GET! $RM/tags[?]* 200 {\"tags\":[{\"id\":\"o\",\"tagKeyValue\":\"a=b\",\"projectId\":\"another\"}]}" >"$FAKE_DIR/http"
rc=0
PROBES=g17 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-17, тег шире проекта: записи нет" "$(calls)" "$TAGS$SW"
grep -q 'Г-17.*тег шире проекта — не покрыто' "$tmp/out" || { echo "FAIL: Г-17: «тег шире проекта» не назван"; fail=1; }

# У5: tag_names принят, а тег на диске — не тег «Менеджера»: предупреждение
# об остатке неизвестной сущности; со словом g17nonames во входе probes шаг не идёт.
g17_world
cat >"$FAKE_DIR/http" <<H
GET! $RM/tags[?]projectId=p&pageSize=100 200 {"tags":[]}
GET! $RM/tags[?]projectId=p&pageSize=100 200 {"tags":[{"id":"t1","tagKeyValue":"$G=probe","projectId":"p"}]}
GET! $RM/tags[?]projectId=p&pageSize=100 200 {"tags":[{"id":"t1","tagKeyValue":"$G=probe","projectId":"p"}]}
POST $RM/tags 200 {"id":"t1","tagKeyValue":"$G=probe","projectId":"p"}
POST! /disks 422 {"code":"tag_not_found","message":"no such tag"}
POST! /disks 201 {"id":"d1"}
POST! /disks 201 {"id":"d2"}
GET /disks/d1 200 {"id":"d1","tags":[]}
GET /disks/d2 200 {"id":"d2","tags":[{"id":"zz","name":"$G"}]}
POST .1/vms 422 {"code":"tag_not_found","message":"no such tag"}
DELETE $RM/tags/t1[?]* 200 {}
H
rc=0
PROBE_WAIT=1 PROBES=g17 "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-17, две сущности: код" "$rc" 0
want "Г-17, две сущности: три запроса диска (с tag_ids, без тега, с tag_names)" "$(grep -c '^POST /disks$' "$FAKE_DIR/calls")" 3
for s in 'Г-17: диск с tag_ids в запросе создания.*отказ HTTP 422.*машинный код: tag_not_found' 'Г-17: ВМ с tag_ids в запросе создания.*отказ HTTP 422' 'Г-17: диск с tag_names.*id тега тот же, что у тега «Менеджера»: нет; тегов с ключом пробы в «Менеджере»: 1' '::warning::Г-17: диск с tag_names принят, а тег на нём — не тег «Менеджера»'; do
	grep -q "$s" "$tmp/out" || { echo "FAIL: Г-17, две сущности: нет строки «$s»"; grep 'Г-17' "$tmp/out" | sed 's/^/  | /'; fail=1; }
done
if grep -q 'квота по машинному коду' "$tmp/out"; then echo "FAIL: Г-17: отказ не по квоте назван квотой"; fail=1; fi
g17_world
cat >"$FAKE_DIR/http" <<H
POST $RM/tags 200 {"id":"t1","tagKeyValue":"$G=probe","projectId":"p"}
POST /disks 201 {"id":"d1"}
GET /disks/d1 200 {"id":"d1","tags":[]}
POST .1/vms 422 {"code":"x","message":"no"}
DELETE $RM/tags/t1[?]* 200 {}
H
rc=0
PROBE_WAIT=1 PROBES="g17 g17nonames" "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-17, без tag_names: один запрос диска" "$(grep -c '^POST /disks$' "$FAKE_DIR/calls")" 1
grep -q 'Г-17: диск с tag_names.*не повторяется: остаток неубираем' "$tmp/out" || { echo "FAIL: Г-17: пропуск tag_names не назван"; fail=1; }
# У7: тег создан, а список, которым читает уборка, его не показывает (в этом
# мире список отвечает объектом без tags): предупреждение, и счёт «тегов
# пробы в Менеджере» — «не установлено», а не зелёный ноль. Свой тег проба
# удаляет по id.
g17_world
cat >"$FAKE_DIR/http" <<H
GET $RM/tags[?]* 200 {}
POST $RM/tags 200 {"id":"t1","tagKeyValue":"$G=probe","projectId":"p"}
POST /disks 201 {"id":"d1"}
GET /disks/d1 200 {"id":"d1","tags":[]}
POST .1/vms 422 {"code":"x","message":"no"}
DELETE $RM/tags/t1[?]* 200 {}
H
rc=0
PROBE_WAIT=1 PROBES="g17 g17nonames" "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "Г-17, список слеп: код" "$rc" 1
grep -q 'tag: unknown' "$tmp/out" || { echo "FAIL: потеря списка тегов не обнаружена"; fail=1; }
for s in '::warning::Г-17: список тегов не показывает созданный тег: уборка по списку слепа' 'Г-17: чтение тега.*список уборки показывает созданный тег: нет' 'Г-17: удаление тега, назначенного диску.*тегов с ключом пробы в «Менеджере»: не установлено'; do
	grep -q "$s" "$tmp/out" || { echo "FAIL: Г-17, список слеп: нет строки «$s»"; grep 'Г-17' "$tmp/out" | sed 's/^/  | /'; fail=1; }
done
want "Г-17, список слеп: свой тег удалён по id" "$(grep -c "^DELETE $RM/tags/t1?projectId=p$" "$FAKE_DIR/calls")" 2

# Уборка области: тег пробы, оставшийся после обрыва, удаляется по ключу;
# чужой тег проекта — нет. Тег читается постранично.
world
cat >"$FAKE_DIR/http" <<H
GET! $RM/tags[?]projectId=p&pageSize=100 200 {"tags":[{"id":"other","tagKeyValue":"env=prod"}],"nextPageToken":"n2"}
GET! $RM/tags[?]projectId=p&pageSize=100&pageToken=n2 200 {"tags":[{"id":"tleft","tagKeyValue":"$G=probe"}]}
DELETE $RM/tags/tleft[?]projectId=p 200 {}
H
fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
rc=0
PROBES="" "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "уборка тега: код" "$rc" 0
want "уборка тега: удалён только тег пробы" "$(grep '^DELETE' "$FAKE_DIR/calls" | tr '\n' ';')" "DELETE $RM/tags/tleft?projectId=p;"
# Без массива tags отсутствие тегов не подтверждено.
world
echo "GET $RM/tags[?]* 200 {}" >"$FAKE_DIR/http"
fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
rc=0
PROBES="" "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "уборка тега, ответ без tags: код" "$rc" 1
grep -q 'tag: unknown' "$tmp/out" || { echo "FAIL: отсутствие tags не обнаружено"; fail=1; }
world
echo "GET $RM/tags[?]* 200 []" >"$FAKE_DIR/http"
fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
rc=0
SWEEP_WAIT=1 PROBES="" "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
[ "$rc" != 0 ] || { echo "FAIL: уборка тега: ответ-массив вместо объекта — зелёная уборка"; fail=1; }
# Список тегов не прочитан — вид не считается чистым: уборка красная.
world
echo "GET $RM/tags[?]* 500 {\"message\":\"boom\"}" >"$FAKE_DIR/http"
fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
rc=0
SWEEP_WAIT=1 PROBES="" "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
[ "$rc" != 0 ] || { echo "FAIL: уборка тега: непрочитанный список тегов — зелёная уборка"; fail=1; }

# Консоль ВМ (D110, раздел 6 ТЗ vm-console.md): POST vnc на running — когда
# ссылка появилась в карточке, есть ли она в списке, меняет ли её повтор,
# serial, карточка через CONSOLE_WAIT, POST на stopped; вопросы человека —
# «не покрыто». Ссылка и её токен в вывод не попадают.
world
fake_evo_answer provision 0 0 '{"vm_id":"vm1","vm_ip":"203.0.113.7","status":"ok"}'
fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
U1='"remote_console_url":"https://console.example.test/vnc/abcdefghijklmnopqrst?token=SECRET1LONG&x=1","remote_console_ws":"wss://console.example.test/ws","remote_console_protocol":"vnc"'
U2='"remote_console_url":"https://console.example.test/vnc?token=SECRET2&x=1","remote_console_ws":"wss://console.example.test/ws","remote_console_protocol":"vnc"'
cat >"$FAKE_DIR/http" <<H
GET! /vms/vm1 200 {"id":"vm1","state":"running","is_serial_ready":true}
POST! /vms/vm1/remote-console 204
GET! /vms/vm1 200 {"id":"vm1","state":"running"}
GET! /vms/vm1 200 {"id":"vm1","state":"running",$U1}
GET /vms[?]* 200 {"items":[{"id":"vm1",$U1}]}
POST! /vms/vm1/remote-console 204
GET! /vms/vm1 200 {"id":"vm1","state":"running",$U2}
POST! /vms/vm1/remote-console 422 {"code":"serial_console_unavailable","console":{"url":"https://console.example.test/serial?token=SECRET3"}}
GET! /vms/vm1 200 {"id":"vm1","state":"running",$U2}
POST! /vms/vm1/set-power 204
GET! /vms/vm1 200 {"id":"vm1","state":"stopped"}
POST /vms/vm1/remote-console 409 {"detail":"console is at https://console.example.test/x?token=SECRET4 already"}
H
: >"$FAKE_DIR/bodies"
rc=0
CONSOLE_WAIT=0 CONSOLE_APPEAR=5 PROBES=console "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
want "консоль: код" "$rc" 0
want "консоль: тела POST — vnc, vnc, serial, power_off, vnc" "$(jq -c 'select(has("keyId") | not)' "$FAKE_DIR/bodies" | tr '\n' ';')" '{"protocol":"vnc"};{"protocol":"vnc"};{"protocol":"serial"};{"state":"power_off"};{"protocol":"vnc"};'
for s in 'Консоль ВМ: карточка до POST.*url: нет; ws: нет; протокол: нет; is_serial_ready: true' \
	'Консоль ВМ: POST vnc на running.*HTTP 204, поля тела: \[\]; ссылка в карточке: через [0-9]* с; url: есть, [0-9]* зн.; хост: другой; до «@»: нет; путь: 25 зн.; параметры: token,x; фрагмент: нет; ws: есть; протокол: vnc' \
	'Консоль ВМ: элемент списка ВМ.*ссылка в элементе: есть, та же, что в карточке' \
	'Консоль ВМ: повтор POST vnc.*HTTP 204, поля тела: \[\]; ссылка: другая' \
	'Консоль ВМ: карточка через 0 с.*ссылка держится в карточке: да' \
	'Консоль ВМ: POST serial.*HTTP 422, машинный код: serial_console_unavailable; поля тела: \["code","console"\]' \
	'Консоль ВМ: POST vnc на running.*поля карточки консоли: remote_console_protocol,remote_console_url,remote_console_ws' \
	'Консоль ВМ: POST vnc на stopped.*HTTP 409, машинный код: .*поля тела: \["detail"\]; текст: console is at <ссылка вырезана> already' \
	'Консоль ВМ: вопросы 1, 2, 5 (ключ только на чтение), 6, 8 раздела 6 *не покрыто'; do
	grep -q "$s" "$tmp/out" || { echo "FAIL: консоль: нет строки «$s»"; sed 's/^/  | /' "$tmp/out"; fail=1; }
done
# serial — после остальных шагов консоли: перед
# ним уже прошли оба vnc и чтение через CONSOLE_WAIT.
grep -n 'Консоль ВМ: карточка через\|Консоль ВМ: POST serial' "$tmp/out" | head -1 | grep -q 'карточка через' || { echo "FAIL: консоль: serial раньше прочих шагов"; fail=1; }
# По ссылке скрипт не ходит (У4): запросов на хост ссылки нет.
if grep -q 'console.example.test' "$FAKE_DIR/calls"; then echo "FAIL: консоль: запрос на хост ссылки"; fail=1; fi
# Значения — ещё и под маской (У1, второй барьер), и части ссылки, которые
# отказ может привести без схемы: значение параметра от 8 знаков, сегмент
# пути от 16.
for m in 'https://console.example.test/vnc/abcdefghijklmnopqrst?token=SECRET1LONG' SECRET1LONG abcdefghijklmnopqrst; do
	grep -q "^::add-mask::$m" "$tmp/out" || { echo "FAIL: консоль: не под маской: $m"; fail=1; }
done
if grep -qx '::add-mask::1' "$tmp/out"; then echo "FAIL: консоль: короткое значение под маской"; fail=1; fi

# Отказ остановки с телом карточки (ссылка в нём, полей ошибки нет) — тот же
# con_answer: ни ссылки, ни сырого тела в строке «остановка».
world
fake_evo_answer provision 0 0 '{"vm_id":"vm1","vm_ip":"203.0.113.7","status":"ok"}'
fake_evo_answer list_security_groups 0 0 '{"security_groups":[]}'
cat >"$FAKE_DIR/http" <<H
GET! /vms/vm1 200 {"id":"vm1","state":"running"}
POST! /vms/vm1/remote-console 204
GET /vms/vm1 200 {"id":"vm1","state":"running",$U1}
GET /vms[?]* 200 {"items":[{"id":"vm1",$U1}]}
POST! /vms/vm1/remote-console 204
POST! /vms/vm1/remote-console 204
POST /vms/vm1/set-power 409 {"id":"vm1",$U1}
H
rc=0
CONSOLE_WAIT=0 CONSOLE_APPEAR=5 PROBES=console "$here/cloud-live.sh" ops >"$tmp/out" 2>&1 || rc=$?
grep -q 'Консоль ВМ: остановка.*отказ: HTTP 409, машинный код: .*; поля тела: \["id","remote_console_protocol","remote_console_url","remote_console_ws"\]; текст: нет полей ошибки' "$tmp/out" || { echo "FAIL: консоль: отказ остановки"; sed 's/^/  | /' "$tmp/out"; fail=1; }
if grep -v '::add-mask::' "$tmp/out" | grep -q 'SECRET\|console.example.test'; then echo "FAIL: консоль: ссылка в отказе остановки"; fail=1; fi
if grep -v '::add-mask::' "$tmp/out" | grep -q 'SECRET\|console.example.test\|wss://'; then echo "FAIL: консоль: ссылка в выводе"; fail=1; fi

# Токены deploy живут только в процессе, который их выдал. Заглушка сверяет
# всю цепочку, включая новые preview_token и compose_hash в next_args.
world
if ! bash -c 'source /dev/stdin' "$here/cloud-live.sh" mcp <<'MCP_TEST'
source <(sed '/^case "\$area" in$/,$d' "$0")
trap 'rm -rf "$tmp"' EXIT
source "$here/fake_evo.sh"
export MCP_WORK=$tmp MCP_FOLLOW_SLEEP=0 MCP_SESSION_LIMIT=15 IMAGE=fixture FLAVOR=small
fake_evo_run mcp <<'SERVER'
#!/usr/bin/env python3
import json, os, sys
base = dict(region="z2", image="fixture", flavor="small")
confirmed = dict(base, confirmed=True, preview_token="FIRST_TOKEN")
repeat = dict(confirmed, preview_token="NEXT_TOKEN", compose_hash="hash")
preview = dict(status="confirmation_required", update=True, vm_id="own", preview_token="FIRST_TOKEN")
mode = os.environ["PREVIEW"]
if mode == "foreign":
    preview["vm_id"] = "other"
if mode == "missing":
    del preview["preview_token"]
if mode == "wrong_status":
    preview["status"] = "ok"
assert json.loads(input())["method"] == "initialize"
print('{"jsonrpc":"2.0","id":1,"result":{}}', flush=True)
assert json.loads(input())["method"] == "notifications/initialized"
for args, body in [(base, preview), (confirmed, dict(status="deploying", next_tool="deploy", next_args=repeat)), (repeat, dict(status="ok"))]:
    request = json.loads(input())
    with open(os.environ["FAKE_DIR"] + "/steps", "a") as out:
        print("call", file=out)
    assert request["params"] == dict(name="deploy", arguments=args)
    result = dict(isError=args == base, content=[dict(type="text", text=json.dumps(body))])
    print('{"jsonrpc":"2.0","method":"notifications/progress"}')
    print(json.dumps(dict(jsonrpc="2.0", id=request["id"], result=result)), flush=True)
    if mode == "closed":
        sys.exit(0)
SERVER
for PREVIEW in pass foreign missing wrong_status closed; do
	export PREVIEW
	: >"$FAKE_DIR/steps"
	rc=0
	mcp_session mcp_deploy own z2 >"$tmp/out" 2>&1 || rc=$?
	if [[ $PREVIEW == pass ]]; then
		[[ $rc == 0 && $(j -r .status) == ok && $(grep -c call "$FAKE_DIR/steps") == 3 ]]
	else
		[[ $rc != 0 && $(grep -c call "$FAKE_DIR/steps") == 1 ]]
	fi
	if grep -Eq 'FIRST_TOKEN|NEXT_TOKEN' "$tmp/out"; then exit 1; fi
done

# Имя поля берём из карточки. Обе фазы получают один и тот же публичный ключ.
fake_evo_answer image_get 0 0 '{"fields":[{"name":"login","role":"login","filled_by":"evo"},{"name":"owner","role":"ssh_key","filled_by":"evo"}]}'
hcall() {
	iserr=true
	case $1 in
	provision)
		jq -e '. == {name:"web",region:"z2",image:"fixture",flavor:"small",image_metadata:{owner:"ssh-ed25519 AAAA evo-probe"}}' <<<"$2" >/dev/null || exit 1
		printf '%s\n' "$2" >"$tmp/before"
		jq -nc --argjson proof "$proof" '{status:"confirmation_required"} + $proof' >"$tmp/r.json" ;;
	destroy)
		[[ $2 == '{"name":"web"}' ]] || exit 1
		jq -nc --arg id "$target" '{status:"confirmation_required",target:{name:"web",id:$id}}' >"$tmp/r.json" ;;
	*) exit 1 ;;
	esac
}
hfollow() {
	iserr=false hcalls=1
	echo "$1" >>"$tmp/confirmed"
	case $1 in
	provision)
		jq -e --slurpfile prev "$tmp/before" --argjson proof "$proof" '. == ($prev[0] + {confirmed:true} + $proof)' <<<"$2" >/dev/null || exit 1
		if [[ $target == failure ]]; then iserr=true; fi
		echo '{"status":"ok","vm_id":"own"}' >"$tmp/r.json" ;;
	destroy)
		jq -e '. == {vm_id:"own",confirmed:true}' <<<"$2" >/dev/null || exit 1
		echo '{"status":"ok","deleted_vm":"own"}' >"$tmp/r.json" ;;
	*) exit 1 ;;
	esac
}
for target in own other failure; do
	proof='{"preview_id":"HTTP_ID","preview_token":"HTTP_TOKEN"}'
	: >"$tmp/confirmed"
	rc=0
	mcp_http_vm web z2 >"$tmp/out" 2>&1 || rc=$?
	if grep -Eq 'HTTP_ID|HTTP_TOKEN' "$tmp/out"; then exit 1; fi
	if [[ $target == own ]]; then
		[[ $rc == 0 && $(cat "$tmp/confirmed") == $'provision\ndestroy' ]]
	else
		[[ $rc != 0 && $(cat "$tmp/confirmed") == provision ]]
	fi
done
target=own
for proof in '{"preview_token":"HTTP_TOKEN"}' '{"preview_id":"HTTP_ID"}'; do
	: >"$tmp/confirmed"
	mcp_http_vm web z2 >"$tmp/out" 2>&1
	[[ $(cat "$tmp/confirmed") == $'provision\ndestroy' ]]
done
for proof in '{}' '{"preview_token":"  ","preview_id":null}' '{"preview_id":1}' '{"preview_token":"HTTP_TOKEN","status":"ok"}'; do
	: >"$tmp/confirmed"
	if mcp_http_vm web z2 >"$tmp/out" 2>&1; then exit 1; fi
	[[ ! -s $tmp/confirmed ]]
done
# Без ключевого поля даже превью provision отправлять нельзя.
fake_evo_answer image_get 0 0 '{"fields":[{"name":"login","role":"login","filled_by":"evo"}]}'
hcall() { exit 1; }
if mcp_http_vm web z2 >"$tmp/out"; then exit 1; fi

# Для восстановления токен HTTP не заменяет одноразовый ID сеанса.
# Ни при плохом превью, ни после срока не должно быть второго вызова.
mcp_call() {
	[[ $1 == backup_restore && $2 == "$restore" && $calls == 0 ]] || exit 1
	calls=1
	MCP_ISERR=true MCP_TOOK=0
	printf '%s\n' "$preview" >"$tmp/r.json"
}
restore='{"backup_id":"own","name":"restored"}'
ev_deadline='' EV_BUDGET=1
for preview in '{"status":"confirmation_required","preview_token":"TOKEN_ONLY"}' \
	'{"status":"confirmation_required","preview_id":" "}' '{"status":"ok","preview_id":"WRONG_STATUS"}' \
	'{"status":"confirmation_required","preview_id":"TOO_LATE"}'; do
	calls=0
	if [[ $preview == *TOO_LATE* ]]; then ev_deadline=1; fi
	if mcp_restore "$restore" >"$tmp/out" 2>&1; then exit 1; fi
	[[ $calls == 1 ]]
done
MCP_TEST
then echo "FAIL: согласие MCP для deploy, provision или backup_restore"; fail=1; fi

# Область opsevo (гейт rc.1, п. 7): операции второго дня кодом evo — каждая
# через CLI (команда evo по CLISpec) и через MCP (evo mcp по stdio),
# повтор — через другую поверхность и безопасен, после каждого шага
# — чтение через evo. Поддельные команды CLI (vm, vpc, backup, k8s) и evo mcp
# отвечают ответами инструмента из того же каталога, что evo tools call, и
# пишут «поверхность инструмент» в $FAKE_DIR/surface, аргументы — в
# $FAKE_DIR/surface.args.
evo_cli_mcp() {
	local g
	for g in vm vpc backup k8s; do
		fake_evo_run "$g" <<'RUN'
#!/usr/bin/env bash
yes=() w=() flags=()
while [ $# -gt 0 ]; do
	case $1 in
	--yes) yes=(--yes) ;;
	--json | --dry-run) ;;
	--*) flags+=("$1" "$2"); shift ;;
	*) w+=("$1") ;;
	esac
	shift
done
case "${w[0]} ${w[1]}" in
"vm "*) tool=vm_${w[1]} ;;
"vpc sg-rule-"*) tool=${w[1]//-/_} ;;
"backup "*) tool=backup_${w[1]} ;;
"k8s upgrade") tool=k8s_upgrade ;;
"k8s nodepool-"*) tool=k8s_nodepool_${w[1]#nodepool-} ;;
*) echo "{\"error\":{\"reason\":\"USAGE\",\"message\":\"fake: ${w[*]}\"}}" >&2; exit 2 ;;
esac
echo "cli $tool" >>"$FAKE_DIR/surface"
echo "cli $tool ${w[*]:2} ${flags[*]}" >>"$FAKE_DIR/surface.args"
exec evo "${yes[@]}" tools call "$tool" --json
RUN
	done
	fake_evo_run mcp <<'RUN'
#!/usr/bin/env bash
IFS= read -r init || exit 1
jq -ce 'select(.method == "initialize") | {jsonrpc: "2.0", id, result: {protocolVersion: .params.protocolVersion}}' <<<"$init" || exit 1
IFS= read -r initialized || exit 1
jq -e '.method == "notifications/initialized"' <<<"$initialized" >/dev/null || exit 1
IFS= read -r req || exit 1
id=$(jq -r .id <<<"$req")
tool=$(jq -r .params.name <<<"$req")
if [[ $tool == backup_create || $tool == backup_restore ]]; then
	jq -e '.params.arguments | (has("confirmed") or has("preview_id") or has("preview_token")) | not' <<<"$req" >/dev/null || exit 1
	# Повтор создания уже на первом запросе возвращает already_exists.
	# Восстановление требует второго запроса в этом же процессе.
	if [[ $tool == backup_restore ]]; then
		preview='{"status":"confirmation_required","preview_id":"RESTORE_ID"}'
		jq -nc --argjson id "$id" --arg t "$preview" '{jsonrpc:"2.0",id:$id,result:{content:[{type:"text",text:$t}],isError:true}}'
		IFS= read -r next || exit 1
		jq -e --argjson prev "$req" '.params == ($prev.params | .arguments += {confirmed:true,preview_id:"RESTORE_ID"})' <<<"$next" >/dev/null || exit 1
		req=$next
		id=$(jq -r .id <<<"$req")
	fi
fi
echo "mcp $tool" >>"$FAKE_DIR/surface"
echo "mcp $tool $(jq -c .params.arguments <<<"$req")" >>"$FAKE_DIR/surface.args"
if out=$(evo tools call "$tool" --json 2>"$FAKE_DIR/mcp.err"); then e=false; else e=true out=$(cat "$FAKE_DIR/mcp.err"); fi
jq -nc --argjson i "$id" --arg t "$out" --argjson e "$e" '{jsonrpc: "2.0", id: $i, result: {content: [{type: "text", text: $t}], isError: $e}}'
RUN
}
# ssh: true — ответ; «bash -s write» и «bash -s» — sha256 записанного и
# прочитанного файла ($FAKE_DIR/sha.write, sha.read).
cat >"$tmp/bin/ssh" <<'FAKE'
#!/usr/bin/env bash
cat >/dev/null 2>&1 <&0 &
case " $* " in
*" bash -s write "*) cat "$FAKE_DIR/sha.write" ;;
*" bash -s "*) cat "$FAKE_DIR/sha.read" ;;
esac
FAKE
chmod +x "$tmp/bin/ssh"
SHA_A=$(printf a | sha256sum | cut -c1-64)
SHA_B=$(printf b | sha256sum | cut -c1-64)
export EV_WAIT=1 EV_PAUSE=0 EV_PAUSE_DEL=0 MCP_FOLLOW_SLEEP=0
# Небольшие синтетические данные для перекрёстной проверки карточек.
nic_row='{"id":"nic1","name":"main","state":"created","type":"regular","primary":true,"ip_address":"10.12.0.4","security_groups":[{"id":"sg1","name":"default"}]}'
vm_iface=$(jq -c '. + {subnet:{id:"sub1"},allowed_address_pairs:[]}' <<<"$nic_row")
list_iface=$(jq -c '. + {free:false,vm_id:"vmid1",subnet_id:"sub1"}' <<<"$nic_row")
card_iface=$(jq -c '. + {free:false,vm:{id:"vmid1"},subnet:{id:"sub1"},allowed_address_pairs:[],_untrusted:["name","vm","subnet","security_groups","allowed_address_pairs"]}' <<<"$nic_row")
backup_row='{"id":"bkid1","state":"created","resource_id":"diskid1","resource_type":"disk","size_mb":32}'
fake_tasks() {
	jq -nc --argjson n "$1" '[range(0;$n) | {id:("00000000-0000-4000-8000-00000000000"+tostring),
		action:"Set VM power",state:"complete",created_time:"2026-01-01T10:00:00Z"}] |
		{source:"Compute Tasks",partial:false,tasks:.,count:length,_untrusted:["tasks"]}'
}
vmget() { jq -nc --arg state "$1" --argjson n "$vm_iface" '{id:"vmid1",name:"evo-e2e-opsevo-r7a1-vm",state:$state,public_ip:"",interfaces:[$n]}'; }
answers() { # ИНСТРУМЕНТ ОТВЕТ… — ответы вызовов по порядку
	local t=$1 i=0 a
	shift
	for a in "$@"; do fake_evo_answer "$t" "$i" 0 "$a"; i=$((i + 1)); done
}
opsevo_cards() {
	answers list_interfaces "$(jq -nc --argjson n "$list_iface" '{interfaces:[$n],_untrusted:["interfaces"]}')"
	answers interface_get "$card_iface"
	answers vm_history "$(fake_tasks 1)" "$(fake_tasks 2)" "$(fake_tasks 3)" "$(fake_tasks 4)" "$(fake_tasks 5)"
	answers destroy '{"status":"ok","deleted_vm":"vmid1"}'
	fake_evo_run history <<-'JOURNAL'
	#!/usr/bin/env bash
	case " $* " in
	*" --check "*)
		grep -q '^destroy yes=1' "$FAKE_DIR/evo-calls" || exit 1
		printf '%s\n' '{"lines":[{"project_id":"p","intent_id":"new","tool":"provision","resource_id":"vmid1","outcome":"created"},{"intent_id":"gone","tool":"destroy","resource_id":"vmid1","outcome":"deleted"}],"live":[],"checked":{"read":0,"would_close":0},"would_close":[],"_untrusted":["lines","live","would_close"]}' ;;
	*) printf '%s\n' '{"lines":[],"live":[],"_untrusted":["lines","live"]}' ;;
	esac
	JOURNAL
}
opsevo_world() {
	world
	evo_cli_mcp
	opsevo_cards
	echo "$SHA_A" >"$FAKE_DIR/sha.write"
	echo "$SHA_A" >"$FAKE_DIR/sha.read"
	answers provision '{"vm_id":"vmid1","status":"ok"}' '{"vm_id":"vmid2","vm_ip":"203.0.113.9","ssh_user":"user1","status":"ok"}'
	answers vm_get "$(vmget running)" "$(vmget stopped)" "$(vmget stopped)" "$(vmget running)" "$(vmget running)" \
		"$(vmget stopped)" "$(vmget stopped)" "$(vmget running)"
	answers vm_stop '{"status":"stopped"}' '{"status":"already_stopped"}' '{"status":"stopped"}' '{"status":"already_stopped"}'
	answers vm_start '{"status":"started"}' '{"status":"already_running"}' '{"status":"started"}' '{"status":"already_running"}'
	answers vm_reboot '{"status":"rebooted"}' '{"status":"reboot_accepted"}'
	answers list_flavors '{"flavors":[{"name":"lowcost10-2-4","vcpus":2,"ram_gb":4},{"name":"lowcost10-4-8","vcpus":4,"ram_gb":8},{"name":"lowcost10-8-16","vcpus":8,"ram_gb":16}]}'
	answers vm_resize '{"status":"resized"}' '{"status":"already_resized"}' '{"status":"resized"}' '{"status":"already_resized"}'
	answers vm_console '{"vm_id":"vmid1","state":"running","console_available":true,"where":"Откройте консоль ВМ в личном кабинете Cloud.ru."}'
	answers sg_rule_create '{"status":"created","rule_id":"ruleid1"}' '{"status":"already_exists","rule_id":"ruleid1"}'
	answers list_security_groups '{"security_groups":[{"id":"sgid1","name":"evo-e2e-opsevo-r7a1-sg","rules":[{"id":"ruleid1"}]}]}' \
		'{"security_groups":[{"id":"sgid1","name":"evo-e2e-opsevo-r7a1-sg","rules":[]}]}' '{"security_groups":[]}'
	answers sg_rule_delete '{"status":"deleted"}' '{"status":"already_deleted"}'
	answers disk_create '{"disk_id":"diskid1","status":"ok"}'
	answers disk_list '{"disks":[{"id":"diskid1","attached_to":["vmid2"],"state":"in-use"}]}' \
		'{"disks":[{"id":"diskid1","attached_to":[],"state":"available"}]}' \
		'{"disks":[{"id":"diskid1","state":"available"},{"id":"diskid2","state":"available"}]}' \
		'{"disks":[{"id":"diskid1","state":"available"},{"id":"diskid2","attached_to":["vmid2"],"state":"in-use"}]}' '{"disks":[]}'
	answers disk_detach '{"status":"ok"}'
	answers disk_attach '{"status":"ok"}'
	answers backup_create '{"status":"created","backup_id":"bkid1"}' '{"status":"already_exists","backup_id":"bkid1"}'
	answers backup_list "{\"backups\":[$backup_row]}" "{\"backups\":[$backup_row]}" '{"backups":[]}'
	answers backup_get "$(jq -c '. + {resource_exists:true,source:{size_gb:10,disk_type:"SSD"}}' <<<"$backup_row")"
	answers backup_restore '{"status":"created","disk_id":"diskid2"}'
	answers backup_delete '{"status":"deleted"}' '{"status":"already_deleted"}'
	cat >"$FAKE_DIR/http" <<-'H'
		POST /security-groups 201 {"id":"sgid1","name":"evo-e2e-opsevo-r7a1-sg"}
		GET /security-groups/sgid1 200 {"id":"sgid1","state":"created"}
		GET! /vms/vmid1 200 {"id":"vmid1","flavor":{"name":"lowcost10-4-8"}}
		GET /vms/vmid1 200 {"id":"vmid1","flavor":{"name":"lowcost10-2-4"}}
	H
}
surface() { if [ -f "$FAKE_DIR/surface" ]; then tr '\n' ';' <"$FAKE_DIR/surface"; fi; }
opsevo_world
rc=0
"$here/cloud-live.sh" opsevo >"$tmp/out" 2>&1 || rc=$?
want "opsevo: код" "$rc" 0
want "opsevo: поверхности по порядку" "$(surface)" "cli vm_stop;mcp vm_stop;mcp vm_start;cli vm_start;mcp vm_stop;cli vm_stop;cli vm_start;mcp vm_start;cli vm_reboot;mcp vm_reboot;cli vm_resize;mcp vm_resize;mcp vm_resize;cli vm_resize;cli vm_console;mcp vm_console;cli sg_rule_create;mcp sg_rule_create;mcp sg_rule_delete;cli sg_rule_delete;cli backup_create;mcp backup_create;cli backup_list;mcp backup_list;mcp backup_restore;cli backup_delete;cli backup_list;mcp backup_delete;"
# После каждого шага ВМ — чтение vm_get (и одно после provision).
want "opsevo: чтений vm_get" "$(grep -c '^vm_get ' "$FAKE_DIR/evo-calls")" 15
for s in 'provision без публичного адреса *ok' 'vm_stop (cli) *ok *status stopped; vm_get после: stopped' 'vm_stop (mcp) *ok *status already_stopped' \
	'vm_reboot (mcp) *ok *status reboot_accepted' 'vm_resize: flavor в карточке *ok *lowcost10-4-8' 'vm_resize: flavor в карточке *ok *lowcost10-2-4' \
	'vm_resize (cli) *ok *status already_resized' 'vm_console (mcp) *ok' 'sg_rule_create (mcp) *ok *already_exists, то же правило' \
	'sg_rule_delete (cli) *ok *повтор — already_deleted' 'backup_create (mcp) *ok *already_exists, та же копия' 'backup_list (mcp) *ok' \
	'backup_restore (mcp) *ok' 'sha256 файла после восстановления *ok *совпал' 'backup_delete (mcp) *ok *повтор — already_deleted' \
	'остатков evo-e2e-opsevo-r7a1\* нет'; do
	grep -q "$s" "$tmp/out" || { echo "FAIL: opsevo: нет строки «$s»"; sed 's/^/  | /' "$tmp/out"; fail=1; }
done
# Повтор backup_create читает существующую копию без согласия на новую.
grep -qx 'mcp backup_create {"name":"evo-e2e-opsevo-r7a1-bk","disk_id":"diskid1"}' "$FAKE_DIR/surface.args" || { echo "FAIL: opsevo: повтор backup_create"; fail=1; }
if grep '^mcp ' "$FAKE_DIR/surface.args" | grep -v '^mcp backup_create ' | grep -vq '"confirmed":true'; then echo "FAIL: opsevo: вызов MCP без confirmed"; fail=1; fi
if grep -q RESTORE_ID "$tmp/out"; then echo "FAIL: opsevo: preview_id в логе"; fail=1; fi
grep -qx 'cli vm_resize vmid1 --flavor lowcost10-4-8' "$FAKE_DIR/surface.args" || { echo "FAIL: opsevo: vm resize не той командой"; grep resize "$FAKE_DIR/surface.args"; fail=1; }
grep -qx 'cli sg_rule_delete sgid1 --rule-id ruleid1' "$FAKE_DIR/surface.args" || { echo "FAIL: opsevo: sg-rule-delete не той командой"; fail=1; }
grep -qx 'cli backup_create evo-e2e-opsevo-r7a1-bk --disk-id diskid1' "$FAKE_DIR/surface.args" || { echo "FAIL: opsevo: backup create не той командой"; fail=1; }
grep -q '^mcp vm_resize {"vm_id":"vmid1","flavor":"lowcost10-2-4","confirmed":true}$' "$FAKE_DIR/surface.args" || { echo "FAIL: opsevo: vm_resize по MCP не с теми аргументами"; grep 'mcp vm_resize' "$FAKE_DIR/surface.args"; fail=1; }
grep -q '^provision yes=1' "$FAKE_DIR/evo-calls" || { echo "FAIL: opsevo: provision"; fail=1; }
# id — только под маской.
if grep -v '::add-mask::' "$tmp/out" | grep -qE 'vmid1|sgid1|ruleid1|bkid1|diskid[12]'; then echo "FAIL: opsevo: id в строке лога"; grep -v '::add-mask::' "$tmp/out" | grep -E 'vmid1|sgid1|ruleid1|bkid1|diskid[12]' | sed 's/^/  | /'; fail=1; fi

# Строгие чтения на собственной ВМ, затем история по ID после destroy.
for card in 'list_interfaces, interface_get' 'vm_history до изменения' 'vm_history после vm_stop' \
	'vm_history после vm_start' 'vm_history после удаления' 'evo history' 'backup_get'; do
	grep -q "^$card *ok" "$tmp/out" || { echo "FAIL: нет успешной проверки $card"; fail=1; }
done
# vm_start по MCP дольше предела evo (прогон 228): повторы по next_tool
# отвечают starting, у предела evo передаёт шаг vm_get, ВМ ещё starting —
# честный ход, не провал. Строка называет передачу и состояние при ней;
# шаг ждёт running чтением.
opsevo_world
answers vm_start '{"status":"starting","next_tool":"vm_start","next_args":{"vm_id":"vmid1"}}' \
	'{"status":"starting","next_tool":"vm_get","next_args":{"vm_id":"vmid1"}}' \
	'{"status":"already_running"}' '{"status":"started"}' '{"status":"already_running"}'
answers vm_get "$(vmget running)" "$(vmget stopped)" "$(vmget stopped)" "$(vmget starting)" "$(vmget running)" "$(vmget running)" \
	"$(vmget stopped)" "$(vmget stopped)" "$(vmget running)"
rc=0
"$here/cloud-live.sh" opsevo >"$tmp/out" 2>&1 || rc=$?
want "opsevo, vm_start у предела evo: код" "$rc" 0
grep -q 'vm_start (mcp) *ok *status starting; vm_get после: running, .*evo перестал ждать и передал vm_get: starting, vm_get — starting через' "$tmp/out" ||
	{ echo "FAIL: opsevo: передача vm_get у предела не названа"; sed 's/^/  | /' "$tmp/out"; fail=1; }
grep -q 'vm_resize (cli) *ok' "$tmp/out" || { echo "FAIL: opsevo: после передачи vm_get шаги питания и vm_resize не шли"; fail=1; }

# vm_start по MCP у предела вызова (прогон 229): первый ответ — ход и тот
# же vm_start в next_tool, повтор застал ВМ running — already_running. Это
# переход, который прошёл: шаг принят, строка называет первый ответ и итог.
opsevo_world
answers vm_start '{"status":"starting","next_tool":"vm_start","next_args":{"vm_id":"vmid1"}}' \
	'{"status":"already_running"}' '{"status":"already_running"}' '{"status":"started"}' '{"status":"already_running"}'
rc=0
"$here/cloud-live.sh" opsevo >"$tmp/out" 2>&1 || rc=$?
want "opsevo, vm_start продолжен тем же вызовом: код" "$rc" 0
grep -q 'vm_start (mcp) *ok *status already_running; vm_get после: running, .*evo продолжил тем же вызовом: первый ответ starting, итог повтора already_running через' "$tmp/out" ||
	{ echo "FAIL: opsevo: продолжение тем же вызовом не принято или не названо"; sed 's/^/  | /' "$tmp/out"; fail=1; }
grep -q 'vm_resize (cli) *ok' "$tmp/out" || { echo "FAIL: opsevo: после продолжения шаги питания и vm_resize не шли"; fail=1; }

# Тот же итог без хода в первом ответе — ВМ уже шла до шага: провал, а не
# «продолжение».
opsevo_world
answers vm_start '{"status":"already_running"}' '{"status":"already_running"}' '{"status":"started"}' '{"status":"already_running"}'
rc=0
"$here/cloud-live.sh" opsevo >"$tmp/out" 2>&1 || rc=$?
[ "$rc" != 0 ] || { echo "FAIL: opsevo: already_running без хода принят как старт"; fail=1; }
grep -q 'vm_start (mcp) *FAIL *status already_running, ждали started' "$tmp/out" ||
	{ echo "FAIL: opsevo: already_running без хода не назван провалом"; sed 's/^/  | /' "$tmp/out"; fail=1; }
if grep -q 'evo продолжил' "$tmp/out"; then echo "FAIL: opsevo: продолжение принято без хода"; fail=1; fi

# Ход другого действия (stopping) и already_running у старта — не
# продолжение старта: провал.
opsevo_world
answers vm_start '{"status":"stopping","next_tool":"vm_start","next_args":{"vm_id":"vmid1"}}' \
	'{"status":"already_running"}' '{"status":"already_running"}' '{"status":"started"}' '{"status":"already_running"}'
rc=0
"$here/cloud-live.sh" opsevo >"$tmp/out" 2>&1 || rc=$?
[ "$rc" != 0 ] || { echo "FAIL: opsevo: ход другого действия принят как продолжение старта"; fail=1; }
if grep -q 'evo продолжил' "$tmp/out"; then echo "FAIL: opsevo: продолжение принято после stopping"; fail=1; fi

# Повтор (ждут already_stopped) ответил словом хода и передал vm_get: не
# принимается — шаг провален, охвата нет.
opsevo_world
answers vm_stop '{"status":"stopped"}' '{"status":"stopping","next_tool":"vm_get","next_args":{"vm_id":"vmid1"}}' \
	'{"status":"stopped"}' '{"status":"already_stopped"}'
rc=0
"$here/cloud-live.sh" opsevo >"$tmp/out" 2>&1 || rc=$?
[ "$rc" != 0 ] || { echo "FAIL: opsevo: повтор со словом хода прошёл"; fail=1; }
grep -q 'vm_stop (mcp) *FAIL *status stopping, ждали already_stopped' "$tmp/out" ||
	{ echo "FAIL: opsevo: повтор со словом хода не назван провалом"; sed 's/^/  | /' "$tmp/out"; fail=1; }
if grep -q 'evo перестал ждать' "$tmp/out"; then echo "FAIL: opsevo: передача vm_get принята у повтора"; fail=1; fi

# Ссылка консоли в ответе (D110): провал, ответ и ссылка в лог не идут.
# sha256 восстановленного файла другой — провал. Повтор удаления правила
# ответил не already_deleted (D26) — провал.
opsevo_world
answers vm_console '{"vm_id":"vmid1","state":"running","console_available":true,"url":"https://console.example.test/vnc?token=SECRETCON1"}'
echo "$SHA_B" >"$FAKE_DIR/sha.read"
answers sg_rule_delete '{"status":"deleted"}' '{"status":"deleted"}'
rc=0
"$here/cloud-live.sh" opsevo >"$tmp/out" 2>&1 || rc=$?
want "opsevo, провалы: код" "$rc" 1
for s in 'vm_console (cli) *FAIL *в ответе есть адрес со схемой' 'sha256 файла после восстановления *FAIL *другой' \
	'sg_rule_delete (cli) *FAIL *status deleted, ждали already_deleted'; do
	grep -q "$s" "$tmp/out" || { echo "FAIL: opsevo: нет строки «$s»"; sed 's/^/  | /' "$tmp/out"; fail=1; }
done
if grep -q 'SECRETCON1\|console.example.test' "$tmp/out"; then echo "FAIL: opsevo: ссылка консоли в выводе"; fail=1; fi

# Шаг питания не прошёл: дальше ВМ не меняется (смены flavor и консоли
# нет), группа и копия не созданы — а оставшуюся ВМ находит и удаляет
# уборка области (trap EXIT).
world
evo_cli_mcp
opsevo_cards
answers provision '{"vm_id":"vmid1","status":"ok"}' '{"error":{"reason":"API_ERROR","message":"quota"}}'
fake_evo_answer provision 1 1 '{"error":{"reason":"API_ERROR","message":"quota"}}'
answers vm_get "$(vmget running)"
fake_evo_answer vm_stop 0 1 '{"error":{"reason":"API_ERROR","message":"refused"}}'
answers vm_list '{"vms":[{"id":"vmid1","name":"evo-e2e-opsevo-r7a1-vm"}]}' '{"vms":[]}'
answers destroy '{"status":"deleted"}'
answers list_security_groups '{"security_groups":[]}'
echo 'POST /security-groups 422 {"code":"quota_exceeded","message":"no"}' >"$FAKE_DIR/http"
rc=0
"$here/cloud-live.sh" opsevo >"$tmp/out" 2>&1 || rc=$?
want "opsevo, провал питания: код" "$rc" 1
want "opsevo, провал питания: поверхности" "$(surface)" "cli vm_stop;"
grep -q 'vm_stop (cli) *FAIL *код 1, API_ERROR' "$tmp/out" || { echo "FAIL: opsevo: провал остановки не назван"; sed 's/^/  | /' "$tmp/out"; fail=1; }
grep -q 'vm_resize, vm_console *не покрыто' "$tmp/out" || { echo "FAIL: opsevo: после провала питания ВМ менялась дальше"; fail=1; }
grep -q '^destroy yes=1' "$FAKE_DIR/evo-calls" || { echo "FAIL: opsevo: уборка не удалила ВМ"; fail=1; }
grep -q 'остатков evo-e2e-opsevo-r7a1\* нет' "$tmp/out" || { echo "FAIL: opsevo: остатки после уборки"; sed 's/^/  | /' "$tmp/out"; fail=1; }

# Некорректные ответы бесплатных чтений проверяем без повторного сценария VM.
world
opsevo_cards
jq -nc --argjson n "$vm_iface" '{id:"vmid1",interfaces:[$n]}' >"$FAKE_DIR/vm.json"
backup_card=$(jq -c '. + {source:{size_gb:10,disk_type:"SSD"}}' <<<"$backup_row")
answers backup_get "$(jq -c '.resource_exists=true' <<<"$backup_card")" "$backup_card" \
	"$(jq -c '.resource_exists=null' <<<"$backup_card")" "$(jq -c '.resource_exists=false' <<<"$backup_card")" "$backup_card"
jq -nc --argjson row "$backup_row" '{backups:[$row]}' >"$FAKE_DIR/backup-list"
if bash -c 'source /dev/stdin' "$here/cloud-live.sh" opsevo <<'CARD_TEST'
set -eu
source <(sed '/^case "\$area" in$/,$d' "$0")
trap 'rm -rf "$tmp"' EXIT
backup_card_matches bkid1 diskid1 "$FAKE_DIR/backup-list" # true
backup_card_matches bkid1 diskid1 "$FAKE_DIR/backup-list" # поле отсутствует
backup_card_matches bkid1 diskid1 "$FAKE_DIR/backup-list" # null
if backup_card_matches bkid1 diskid1 "$FAKE_DIR/backup-list"; then exit 1; fi # false
if backup_card_matches bkid1 other "$FAKE_DIR/backup-list"; then exit 1; fi
journal_before_vm
if journal_after_vm vmid1; then exit 1; fi
check_vm_interface vmid1 "$FAKE_DIR/vm.json"
# Привязка публичного адреса видна во всех трёх ответах.
jq -c '.interfaces[0].floating_ip = "203.0.113.8"' "$FAKE_DIR/vm.json" >"$tmp/vm-with-ip"
jq -c '.interfaces[0].floating_ip = "203.0.113.8"' "$FAKE_DIR/list_interfaces.0.json" >"$tmp/list-with-ip"
cp "$tmp/list-with-ip" "$FAKE_DIR/list_interfaces.0.json"
jq -c '.floating_ip = {ip_address:"203.0.113.8"}' "$FAKE_DIR/interface_get.0.json" >"$tmp/nic-with-ip"
cp "$tmp/nic-with-ip" "$FAKE_DIR/interface_get.0.json"
check_vm_interface vmid1 "$tmp/vm-with-ip"
if check_vm_interface vmid1 "$FAKE_DIR/vm.json"; then exit 1; fi
jq -c '.vm.id = "other"' "$FAKE_DIR/interface_get.0.json" >"$tmp/foreign"
cp "$tmp/foreign" "$FAKE_DIR/interface_get.0.json"
if check_vm_interface vmid1 "$tmp/vm-with-ip"; then exit 1; fi
vm_tasks_match vmid1 before
jq -c '.partial = true' "$FAKE_DIR/vm_history.1.json" >"$tmp/partial"
cp "$tmp/partial" "$FAKE_DIR/vm_history.1.json"
if vm_tasks_match vmid1 changed; then exit 1; fi
echo '{"source":"Compute Tasks","partial":false,"count":0,"tasks":[],"_untrusted":["tasks"]}' >"$FAKE_DIR/vm_history.2.json"
if vm_tasks_match vmid1 deleted; then exit 1; fi
CARD_TEST
then :
else echo 'FAIL: карточки VM приняли чужой интерфейс или потерю истории'; fail=1; fi

# Область k8sevo (job k8s-smoke): масштаб 1→2 через CLI и повтор через MCP,
# 2→1 через MCP и повтор через CLI, удаление через CLI и повтор через MCP
# после исчезновения; после каждого шага — k8s_nodepool_get.
np() { printf '{"id":"npid1","status":"OBJECT_STATUS_RUNNING","scale":"fixed","desired":%s}' "$1"; }
world
evo_cli_mcp
answers k8s_nodepools '{"node_pools":[{"id":"npid1"}]}' '{"node_pools":[]}'
answers k8s_nodepool_get "$(np 1)" "$(np 2)" "$(np 2)" "$(np 1)"
answers k8s_nodepool_scale '{"status":"scaled"}' '{"status":"already_scaled"}' '{"status":"scaling","operation_id":"op1"}' '{"status":"already_scaled"}'
answers k8s_nodepool_delete '{"status":"deleting","operation_id":"op2"}' '{"status":"already_deleted"}'
rc=0
K8S_CLUSTER_ID=c1 "$here/cloud-live.sh" k8sevo >"$tmp/out" 2>&1 || rc=$?
want "k8sevo: код" "$rc" 0
want "k8sevo: поверхности по порядку" "$(surface)" "cli k8s_nodepool_scale;mcp k8s_nodepool_scale;mcp k8s_nodepool_scale;cli k8s_nodepool_scale;cli k8s_nodepool_delete;mcp k8s_nodepool_delete;"
want "k8sevo: чтений группы" "$(grep -c '^k8s_nodepool_get ' "$FAKE_DIR/evo-calls")" 5
grep -q '^mcp k8s_nodepool_scale {"nodepool_id":"npid1","count":1,"confirmed":true}$' "$FAKE_DIR/surface.args" || { echo "FAIL: k8sevo: count по MCP — не число"; grep 'mcp k8s' "$FAKE_DIR/surface.args"; fail=1; }
grep -qx 'cli k8s_nodepool_scale npid1 --count 2' "$FAKE_DIR/surface.args" || { echo "FAIL: k8sevo: nodepool-scale не той командой"; fail=1; }
grep -q 'k8s_nodepool_delete (mcp) *ok *повтор — already_deleted' "$tmp/out" || { echo "FAIL: k8sevo: повтор удаления"; sed 's/^/  | /' "$tmp/out"; fail=1; }
# Срок области вышел — шаг не шлётся (предел шага job k8s-smoke).
world
evo_cli_mcp
answers k8s_nodepools '{"node_pools":[{"id":"npid1"}]}'
answers k8s_nodepool_get "$(np 1)"
rc=0
EV_BUDGET=0 K8S_CLUSTER_ID=c1 "$here/cloud-live.sh" k8sevo >"$tmp/out" 2>&1 || rc=$?
want "k8sevo, срок вышел: код" "$rc" 1
want "k8sevo, срок вышел: вызовов нет" "$(surface)" ""
grep -q 'код 1, BUDGET: срок области (0 с) вышел' "$tmp/out" || { echo "FAIL: k8sevo: срок не назван"; sed 's/^/  | /' "$tmp/out"; fail=1; }

# Срок выходит, пока MCP ведёт операцию по next_tool: повторы не идут до
# MCP_FOLLOW_MAX — цикл останавливается по сроку.
world
evo_cli_mcp
answers k8s_nodepools '{"node_pools":[{"id":"npid1"}]}'
answers k8s_nodepool_get "$(np 1)" "$(np 2)"
answers k8s_nodepool_scale '{"status":"scaled"}' '{"status":"scaling","next_tool":"k8s_operation","next_args":{"operation_id":"op1"}}'
answers k8s_operation '{"status":"pending","next_tool":"k8s_operation","next_args":{"operation_id":"op1"}}'
rc=0
EV_BUDGET=3 MCP_FOLLOW_SLEEP=2 K8S_CLUSTER_ID=c1 "$here/cloud-live.sh" k8sevo >"$tmp/out" 2>&1 || rc=$?
want "k8sevo, срок в повторах MCP: код" "$rc" 1
operation_calls=$(grep -c '^mcp k8s_operation$' "$FAKE_DIR/surface" || true)
[ "$operation_calls" -le 2 ] || { echo "FAIL: k8sevo: повторы MCP после срока ($operation_calls)"; fail=1; }
grep -q 'повторы по next_tool остановлены' "$tmp/out" || { echo "FAIL: k8sevo: остановка повторов по сроку не названа"; sed 's/^/  | /' "$tmp/out"; fail=1; }

# Один кластер, его единственный пул и две разные операции. Сначала
# подтверждается версия control plane, затем возможен запрос для пула.
# В изолированной копии скриптов можно передать собранный в checkout бинарник.
if [[ -z ${K8S_VERSION_PICKER:-} ]]; then
	export K8S_VERSION_PICKER=$tmp/k8s-versions
	go -C "$here" build -o "$K8S_VERSION_PICKER" ./k8sversion
fi
pick=$("$K8S_VERSION_PICKER" catalog <<'JSON'
{"versions_by_channel":{"STABLE":["v1.30.5-rc.2+base","v1.30.5-rc.10+base","v1.31.2+build.2","v1.31.2-rc.9","v9.99.01"],"FAST":["v1.40.1"]}}
JSON
)
want "k8supgrade: исходная версия STABLE" "$pick" '{"base":"v1.30.5-rc.10+base","to":"v1.31.2+build.2"}'
want "k8supgrade: допустим переход между сборками одинакового приоритета" \
	"$("$K8S_VERSION_PICKER" target v1.31.2+build.1 "" <<< '["v1.31.2+build.2","1.31.2+build.1"]')" 'v1.31.2+build.2'

upgrade_world() {
	world
	evo_cli_mcp
	fake_evo_answer k8s_nodepools 0 0 '{"node_pools":[{"id":"test-pool","name":"np-e2e"}]}'
	fake_evo_answer k8s_get 0 0 '{"id":"test-cluster","name":"test-name","projectId":"p","status":"OBJECT_STATUS_RUNNING","controlPlane":{"version":"v1.31.2-rc.2+build.2"},"versionUpgrade":{"availableVersions":["v1.31.2-rc.10+build.2","v1.31.2-rc.9+build.99"]}}'
	fake_evo_answer k8s_get 1 0 '{"id":"test-cluster","name":"test-name","projectId":"p","status":"OBJECT_STATUS_RUNNING","controlPlane":{"version":"v1.31.2-rc.10+build.2"}}'
	fake_evo_answer k8s_nodepool_get 0 0 '{"id":"test-pool","cluster_id":"test-cluster","status":"OBJECT_STATUS_RUNNING","version":"v1.31.2-rc.2+build.2","upgrade_versions":["v1.31.2-rc.10+build.2","v1.31.2-rc.10+build.99"]}'
	fake_evo_answer k8s_nodepool_get 1 0 '{"id":"test-pool","cluster_id":"test-cluster","status":"OBJECT_STATUS_RUNNING","version":"v1.31.2-rc.10+build.2"}'
	local tool card op
	for tool in k8s_upgrade k8s_nodepool_upgrade; do
		op=test-op1
		card='{"cluster_id":"test-cluster","version":"v1.31.2-rc.10+build.2"}'
		if [[ $tool == k8s_nodepool_upgrade ]]; then
			op=test-op2
			card=$(jq -c '.nodepool_id="test-pool"' <<<"$card")
		fi
		fake_evo_answer "$tool" 0 0 "$(jq -c '{status:"dry_run",preview:{details:{preview:(. + {irreversible:true,from_version:"v1.31.2-rc.2+build.2"})}}}' <<<"$card")"
		fake_evo_answer "$tool.yes" 0 0 "$(jq -c --arg op "$op" '. + {status:"upgrading", operation_id:$op}' <<<"$card")"
		fake_evo_answer "$tool" 1 0 "$(jq -c '. + {status:"already_upgraded"}' <<<"$card")"
	done
	fake_evo_answer k8s_operation 0 0 '{"id":"test-op1","resourceId":"test-cluster","done":false}'
	fake_evo_answer k8s_operation 1 0 '{"id":"test-op1","resourceId":"test-cluster","done":true}'
	fake_evo_answer k8s_operation 2 0 '{"id":"test-op2","resourceId":"test-pool","done":true}'
}
run_upgrade() {
	rc=0
	K8S_CLUSTER_ID=test-cluster K8S_POOL_ID=test-pool CLUSTER=test-name PROBES=k8supgrade K8S_BUDGET=120 \
		"$here/cloud-live.sh" k8supgrade >"$tmp/out" 2>&1 || rc=$?
}
upgrade_world
# Операция уже завершилась, RUNNING и установленная версия уже видны, но
# фаза ещё активна. Подтверждение по MCP допустимо после следующего чтения.
for reader in k8s_get k8s_nodepool_get; do
	if [[ $reader == k8s_get ]]; then info='["controlPlane","upgradeInfo"]'; else info='["upgrade_info"]'; fi
	terminal=$(jq -c --argjson info "$info" 'setpath($info; {phase:"UPGRADE_PHASE_COMPLETED", desiredVersion:"1.31.2-rc.10+build.2"})' "$FAKE_DIR/$reader.1.json")
	fake_evo_answer "$reader" 1 0 "$(jq -c --argjson info "$info" 'setpath($info+["phase"]; "UPGRADE_PHASE_IN_PROGRESS")' <<<"$terminal")"
	fake_evo_answer "$reader" 2 0 "$terminal"
done
run_upgrade
want "k8supgrade: код" "$rc" 0
want "k8supgrade: порядок" "$(awk '/^k8s_(upgrade|nodepool_upgrade|operation|nodepool_get|get) /{print}' "$FAKE_DIR/evo-calls" | tr '\n' ';')" \
	'k8s_get yes=0;k8s_upgrade yes=0;k8s_upgrade yes=1;k8s_operation yes=0;k8s_operation yes=0;k8s_get yes=0;k8s_get yes=0;k8s_upgrade yes=0;k8s_nodepool_get yes=0;k8s_nodepool_upgrade yes=0;k8s_nodepool_upgrade yes=1;k8s_operation yes=0;k8s_nodepool_get yes=0;k8s_nodepool_get yes=0;k8s_nodepool_upgrade yes=0;'
want "k8supgrade: поверхности" "$(surface)" "cli k8s_upgrade;cli k8s_upgrade;mcp k8s_upgrade;cli k8s_nodepool_upgrade;cli k8s_nodepool_upgrade;mcp k8s_nodepool_upgrade;"
for tool in k8s_upgrade k8s_nodepool_upgrade; do
	awk -v t="$tool" '$1=="mcp" && $2==t {print $3}' "$FAKE_DIR/surface.args" | jq -e '.confirmed != true and .version=="v1.31.2-rc.10+build.2"' >/dev/null ||
		{ echo "FAIL: k8supgrade: повтор по MCP должен проверять ту же версию без согласия на новую запись"; fail=1; }
done
grep -q 'прошли изменяющие инструменты (2): k8s_upgrade k8s_nodepool_upgrade' "$tmp/out" || { echo "FAIL: k8supgrade: нет покрытия двух переходов"; fail=1; }
if grep -Eq 'test-(cluster|name|pool|op)' "$tmp/out"; then echo "FAIL: k8supgrade: имена или ID в выводе"; fail=1; fi
upgrade_world
fake_evo_answer k8s_operation 1 0 '{"id":"test-op1","resourceId":"foreign","done":true}'
run_upgrade
want "k8supgrade: чужая операция" "$rc" 1
if grep -q '^k8s_nodepool_upgrade ' "$FAKE_DIR/evo-calls"; then echo "FAIL: k8supgrade: пул после чужой операции"; fail=1; fi
upgrade_world
fake_evo_answer k8s_upgrade 0 0 '{"status":"dry_run","preview":{"details":{"preview":{"irreversible":true,"cluster_id":"foreign","from_version":"v1.31.2-rc.2+build.2","version":"v1.31.2-rc.10+build.2"}}}}'
run_upgrade
want "k8supgrade: чужая цель превью" "$rc" 1
if grep -q '^k8s_upgrade yes=1' "$FAKE_DIR/evo-calls"; then echo "FAIL: k8supgrade: отправка после чужого превью"; fail=1; fi
upgrade_world
fake_evo_answer k8s_nodepool_get 1 0 '{"id":"test-pool","cluster_id":"test-cluster","status":"OBJECT_STATUS_RUNNING","version":"v1.31.2-rc.2+build.2"}'
K8S_UPGRADE_WAIT=1 run_upgrade
want "k8supgrade: версия не сменилась" "$rc" 1
if grep -q 'прошли изменяющие инструменты (2)' "$tmp/out"; then echo "FAIL: k8supgrade: охват без версии"; fail=1; fi

upgrade_world
fake_evo_answer k8s_nodepool_get 1 0 '{"id":"test-pool","cluster_id":"test-cluster","status":"OBJECT_STATUS_RUNNING","version":"v1.31.2-rc.10+build.2","upgrade_info":{"phase":"UPGRADE_PHASE_ROLLBACK"}}'
run_upgrade
want "k8supgrade: откат завершённой операции пула" "$rc" 1
if grep -q '^mcp k8s_nodepool_upgrade ' "$FAKE_DIR/surface.args"; then echo "FAIL: k8supgrade: повтор после отката"; fail=1; fi
upgrade_world
fake_evo_answer k8s_nodepool_get 1 0 '{"id":"test-pool","cluster_id":"test-cluster","status":"OBJECT_STATUS_RUNNING","version":"v1.31.2-rc.10+build.2","upgrade_info":{"phase":"COMPLETED","desiredVersion":"v1.31.2-rc.10+build.99"}}'
K8S_UPGRADE_WAIT=1 run_upgrade
want "k8supgrade: несовпадающая желаемая сборка" "$rc" 1
if grep -q '^mcp k8s_nodepool_upgrade ' "$FAKE_DIR/surface.args"; then echo "FAIL: k8supgrade: повтор при несовпадении сборки"; fail=1; fi
upgrade_world
fake_evo_answer k8s_nodepool_get 0 0 '{"id":"test-pool","cluster_id":"test-cluster","status":"OBJECT_STATUS_RUNNING","version":"v1.31.2-rc.2+build.2","upgrade_versions":["v1.31.2-rc.10+build.99"]}'
run_upgrade
want "k8supgrade: пулу доступна только другая сборка" "$rc" 1
if grep -q '^k8s_nodepool_upgrade yes=1' "$FAKE_DIR/evo-calls"; then echo "FAIL: k8supgrade: выбрана чужая сборка"; fail=1; fi

[ "$fail" = 0 ] && echo "cloud-live ops: ok"
exit "$fail"

#!/usr/bin/env bash
# Контракты живого шага на синтетических ответах CLI и MCP.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d /tmp/qa-readonly.XXXXXXXX)
trap 'rm -rf "$tmp"' EXIT
export TMPDIR="$tmp"
# shellcheck source-path=SCRIPTDIR source=cloud_readonly_contracts.sh
. "$here/cloud_readonly_contracts.sh"
# shellcheck source-path=SCRIPTDIR source=mcp_stdio.sh
. "$here/mcp_stdio.sh"
# shellcheck source-path=SCRIPTDIR source=fake_evo.sh
. "$here/fake_evo.sh"
j() { jq "$@" 2>/dev/null; }
fail() { echo "FAIL: $1"; exit 1; }
rpc() { jq -cn --argjson result "$1" '{jsonrpc:"2.0",id:2,result:$result}'; }

tool_names <<<'[{"name":"b"},{"name":"a"}]' >"$tmp/names"
rpc '{"tools":[{"name":"a"},{"name":"b"}]}' | same_tools "$tmp" || fail 'перестановка имён'
for invalid in '' '{}' '[]' '[{"name":"a"},{"name":"a"}]' '[] []'; do
	if tool_names <<<"$invalid" >/dev/null; then fail 'некорректный реестр CLI'; fi
done
for invalid in '' '{"jsonrpc":"2.0","id":2,"error":{}}' \
	"$(rpc '{"tools":[{"name":"a"},{"name":"c"}]}')" "$(rpc '{"tools":[{"name":"a"},{"name":"a"}]}')"; do
	if same_tools "$tmp" <<<"$invalid"; then fail 'ложный паритет MCP'; fi
done
collection='{"other":[{"id":"wrong"}],"records":[{"id":"right"}],"_untrusted":["other","records"]}'
[ "$(firstid records <<<"$collection")" = right ] || fail 'id из другого массива'
for invalid in '' '{}' '{"records":null}' '{"records":[{"name":"missing"}]}'; do
	if firstid records <<<"$invalid"; then fail 'некорректная коллекция'; fi
done
[ -z "$(firstid records <<<'{"records":[]}')" ] || fail 'пустая коллекция'
for invalid in '' '[]' '{}' '{"vms":[]}' '{"vms":[],"_untrusted":"vms"}' '{"vms":[],"warnings":[],"_untrusted":["vms"]}'; do
	if answer_valid vm_list <<<"$invalid"; then fail 'некорректный ответ vm_list'; fi
done
answer_valid vm_list <<<'{"vms":[],"warnings":[],"_untrusted":["vms","warnings"]}' || fail 'помеченные поля'
answer_valid list_interfaces <<<'{"interfaces":[],"_untrusted":["interfaces"]}' || fail 'интерфейсы'
answer_valid vm_history <<<'{"source":"Compute Tasks","partial":false,"count":0,"tasks":[],"_untrusted":["tasks"]}' || fail 'задачи'

ro='[{"name":"vm_list","annotations":{"readOnlyHint":true}},{"name":"stack_status","annotations":{}},{"name":"k8s_kubeconfig","annotations":{}}]'
rpc "$(jq -cn --argjson tools "$ro" '{tools:$tools}')" | readonly_list_ok "$tmp" || fail 'каталог --read-only'
for name in secret_value cert_private_key; do
	if rpc "$(jq -cn --argjson tools "$ro" --arg name "$name" '{tools: ($tools + [{name:$name}])}')" | readonly_list_ok "$tmp"; then fail 'секрет в каталоге --read-only'; fi
done

export PATH="$tmp/bin:$PATH" FAKE_DIR="$tmp/fake"
fake_evo_install "$tmp/bin"
mkdir -p "$FAKE_DIR"
rc=0
intent_smoke "$tmp/missing" || rc=$?
[ "$rc" = 1 ] || fail 'отсутствие intent close должно быть ошибкой'
fake_evo_run intent <<'SH'
#!/usr/bin/env bash
if [ "${3:-}" = --help ]; then echo 'evo intent close <id>'; exit 0; fi
printf '%s\n' "$*" >>"$FAKE_DIR/close-calls"
exit "${FAKE_CLOSE_RC:-3}"
SH
case "$(uname -s)" in MINGW* | MSYS* | CYGWIN*) export FAKE_CLOSE_RC=2 ;; esac
intent_smoke "$tmp/intent" || fail 'обязательный отказ intent close'
[ "$(wc -l <"$FAKE_DIR/close-calls" | tr -d ' ')" = 4 ] || fail 'не все режимы intent close'
if FAKE_CLOSE_RC=0 intent_smoke "$tmp/false-green"; then fail 'ложный успех intent close'; fi

# Пустой stdout при коде 0. Проба должна завершиться до любых сетевых
# вызовов и сохранить только класс ошибки в stdout, stderr и summary.
fake_evo_run whoami <<'SH'
#!/usr/bin/env bash
echo 'PRIVATE_MARKER' >&2
exit 0
SH
KEY_ID='' SECRET='' PROJECT=fixture GITHUB_STEP_SUMMARY="$tmp/summary" \
	bash "$here/cloud-readonly.sh" >"$tmp/log" 2>&1 && fail 'пустой реестр прошёл'
grep -q 'whoami.*FAIL.*некорректный ответ JSON' "$tmp/log" || fail 'пустой stdout принят'
grep -q 'tools list.*FAIL.*некорректный реестр' "$tmp/log" || fail 'пустой реестр пропущен'
if grep -q PRIVATE_MARKER "$tmp/log" "$tmp/summary"; then fail 'текст ошибки опубликован'; fi
# Даже ошибочная декларация всех четырёх как чтений без аргументов
# не должна отправить ни одного такого вызова в общем цикле.
fake_evo_answer '' 0 0 '[{"name":"secret_value","mutating":false},{"name":"cert_private_key","mutating":false},{"name":"k8s_kubeconfig","mutating":false},{"name":"stack_status","mutating":false}]'
n=1
for t in secret_value cert_private_key k8s_kubeconfig stack_status; do
	fake_evo_answer '' "$n" 0 "$(jq -cn --arg t "$t" '{name:$t,inputSchema:{}}')"
	n=$((n + 1))
done
printf '#!/bin/sh\nexit 1\n' >"$tmp/bin/curl"
printf '#!/bin/sh\nexit 0\n' >"$tmp/bin/sleep"
chmod +x "$tmp/bin/curl" "$tmp/bin/sleep"
KEY_ID='' SECRET='' PROJECT=fixture GITHUB_STEP_SUMMARY="$tmp/summary" \
	bash "$here/cloud-readonly.sh" >"$tmp/log" 2>&1 && fail 'неполный реестр прошёл'
grep -q 'tools call vm_list.*FAIL' "$tmp/log" || fail 'обход реестра пропущен'
if grep -Eq '^(secret_value|cert_private_key|k8s_kubeconfig|stack_status) yes=' "$FAKE_DIR/evo-calls"; then
	fail 'запрещённое чтение попало в общий цикл'
fi
# Полный прогон без облака. У каждого варианта собственные ответы CLI,
# журнал вызовов MCP и summary. Одинаковая заглушка отвечает по stdio и HTTP.
scripts="$tmp/repo/.github/scripts"
packs="$tmp/repo/internal/gateway/packs"
mkdir -p "$scripts" "$packs"
cp "$here"/{cloud-readonly,cloud_readonly_contracts,public_reason,mcp_stdio,delete_absent_verdict,response_shape}.sh "$scripts/"
cp -R "$here"/../../internal/gateway/packs/. "$packs/"
mkdir "$packs/fourth"
echo '{"group":"fourth","prefix":"fourth_"}' >"$packs/fourth/manifest.json"
world="$tmp/world"
export FAKE_DIR="$world"
mkdir -p "$world"
reads=(list_zones list_images list_flavors list_disk_types list_subnets list_security_groups list_floating_ips vm_list disk_list)
fake_evo_answer '' 0 0 "$(printf '%s\n' "${reads[@]}" | jq -Rsc 'split("\n")[:-1] | map({name:.,group:"core",mutating:false}) + [{name:"fourth_get",group:"fourth",mutating:true}]')"
for i in "${!reads[@]}"; do
	t=${reads[i]}
	fake_evo_answer '' "$((i + 1))" 0 "$(jq -nc --arg t "$t" '{name:$t,inputSchema:{}}')"
	fake_evo_answer "$t" 0 0 '{}'
done
fake_evo_answer vm_list 0 0 '{"vms":[],"_untrusted":["vms"]}'
for t in lb_delete tg_delete vpc_delete snat_delete; do
	fake_evo_answer "$t" 0 0 '{"status":"already_deleted","existed":false}'
done
for cmd in whoami project list-zones list-images vm k8s marketplace; do
	fake_evo_run "$cmd" <<'SH'
#!/usr/bin/env bash
case "$*" in
'whoami --json') echo '{"project_from":"profile","token_ttl_seconds":60}' ;;
whoami) echo 'Profile: default' ;;
'project list --json') echo '{"projects":[]}' ;;
'list-zones --json') echo '[{"name":"ru.AZ-2"}]' ;;
'list-images --json') echo '[{}]' ;;
'vm get '*|'k8s addon-versions no-such-addon-evo '*) echo '{"error":{"reason":"NOT_FOUND"}}' >&2; exit 4 ;;
vm*) echo '{}' ;;
'k8s addons --json') echo '{"addons":[{}],"total":1}' ;;
'k8s addon-versions '*) echo '{"releases":[{}]}' ;;
'marketplace list --json') cat "$FAKE_DIR/marketplace.json" ;;
*) exit 2 ;;
esac
SH
done
echo '{"items":[{},{}],"shown":2,"counts":{"vm-os":1,"k8s-addon":1},"warnings":[]}' >"$world/marketplace.json"

cat >"$world/transport.py" <<'PY'
import json
import os
from pathlib import Path
import sys

directory = Path(os.environ["FAKE_DIR"])
scenario = os.environ["FIXTURE_CASE"]
token = os.environ["FIXTURE_TOKEN"]
transport, *args = sys.argv[1:]


def reply(request, readonly):
    method = request["method"]
    if method == "notifications/initialized":
        return None
    if method == "initialize":
        result = {"serverInfo": {"name": "evo"}, "protocolVersion": "2025-06-18"}
    elif method == "tools/list":
        tools = json.loads((directory / ".0.json").read_text())
        if transport == "curl" and scenario != "exposed":
            tools = [tool for tool in tools if tool["group"] != "fourth"]
        if readonly:
            tools += [{"name": t, "annotations": {}} for t in ("stack_status", "k8s_kubeconfig")]
        result = {"tools": tools}
    else:
        name = request["params"]["name"]
        with (directory / "rpc-calls").open("a") as calls:
            print(name, file=calls)
        lists = {"pg_list": "clusters", "k8s_list": "clusters", "vpc_list": "vpcs",
                 "cert_list": "certificates", "lb_list": "load_balancers",
                 "tg_list": "target_groups", "image_list": "images", "dns_records": "records"}
        if name in lists:
            body = {lists[name]: []}
        elif name == "dns_zones":
            zone = {"id": "test-zone"}
            if scenario != "malformed":
                zone["visibility"] = "private"
            body = {"zones": [zone]}
        elif name == "dns_zone_get":
            body = {"id": "test-zone"}
        elif name == "vm_list":
            body = {"reason": "CONFIG_INVALID"} if readonly else {"vms": [], "_untrusted": ["vms"]}
        elif name == "release_floating_ip":
            body = {"status": "already_deleted", "existed": False}
        elif name == "k8s_kubeconfig":
            body = {"reason": "USAGE", "error": "--read-only" if readonly else "allow-secret-export"}
        elif name == "k8s_kubectl":
            body = {"reason": "USAGE", "error": "disabled over HTTP"}
        else:
            raise ValueError("unexpected tool")
        result = {"isError": "reason" in body, "content": [{"type": "text", "text": json.dumps(body)}]}
    return {"jsonrpc": "2.0", "id": request["id"], "result": result}


if transport == "mcp":
    if "--http" in args:
        if "0.0.0.0:18082" in args:
            sys.exit(2)
        print("shorter than 32", file=sys.stderr)
    else:
        for line in sys.stdin:
            message = reply(json.loads(line), "--read-only" in args)
            if message:
                print(json.dumps(message))
    sys.exit(0)

url = next(arg for arg in args if arg.startswith(("http://", "https://")))
if url.endswith("/healthz"):
    sys.exit(1 if ":18082/" in url else 0)
if url.endswith("/auth/token"):
    sys.stdin.read()
    if scenario == "iam-failure":
        print("PRIVATE_MARKER", file=sys.stderr)
        sys.exit(22)
    print(json.dumps({"access_token": token}))
    sys.exit(0)

headers = Path(args[args.index("-D") + 1])
output = Path(args[args.index("-o") + 1])
if url.startswith(("https://monitoring.api.cloud.ru/", "https://audit.api.cloud.ru/")):
    assert sys.stdin.read().strip() == "Authorization: Bearer " + token
    headers.write_text("Content-Type: application/json\n")
    output.write_text("{}")
    print("200", end="")
elif url.endswith("/mcp"):
    auth = next((arg for arg in args if arg.startswith("Authorization: Bearer ")), "")
    headers.write_text("Mcp-Session-Id: fixture\n")
    if not auth or auth.startswith("Authorization: Bearer wrong-"):
        output.write_text("{}")
        print("401", end="")
    else:
        request = json.loads(args[args.index("-d") + 1])
        message = reply(request, ":18081/" in url)
        output.write_text(json.dumps(message) if message else "")
        print("200" if message else "202", end="")
else:
    raise ValueError("unexpected URL")
PY
fake_evo_run mcp <<'SH'
#!/usr/bin/env bash
exec python3 "$FAKE_DIR/transport.py" "$@"
SH
cat >"$tmp/bin/curl" <<'SH'
#!/usr/bin/env bash
exec python3 "$FAKE_DIR/transport.py" curl "$@"
SH
chmod +x "$tmp/bin/curl"

export FIXTURE_TOKEN='sample-IAM%token-for-log-check'
mask_line='::add-mask::sample-IAM%25token-for-log-check'
run_cloud() {
	local scenario=$1 actions=$2 expected=$3 rc=0
	export FAKE_DIR="$tmp/$scenario"
	cp -R "$world" "$FAKE_DIR"
	if [ "$scenario" != no-intent ]; then
		cp "$tmp/fake/intent.run" "$FAKE_DIR/"
	fi
	if [ "$scenario" = malformed ]; then
		fake_evo_answer lb_delete 0 0 'PRIVATE_MARKER {'
		echo 'PRIVATE_MARKER {' >"$FAKE_DIR/marketplace.json"
	fi
	log="$FAKE_DIR/log"
	summary="$FAKE_DIR/summary"
	GITHUB_ACTIONS="$actions" GITHUB_STEP_SUMMARY="$summary" FIXTURE_CASE="$scenario" \
		KEY_ID=fixture SECRET=fixture PROJECT=fixture bash "$scripts/cloud-readonly.sh" >"$log" 2>&1 || rc=$?
	[ "$rc" = "$expected" ] || fail "$scenario: код $rc вместо $expected"
	case $scenario in
	missing-manifest | broken-manifest)
		grep -Fq '| http: встроенные группы | FAIL |' "$summary" || fail "$scenario: пропущена ошибка манифеста" ;;
	*) grep -Fq '| http: журнал без аргументов | ok |' "$summary" || fail "$scenario: прогон прерван до конца HTTP-проверок" ;;
	esac
	if grep -Fq PRIVATE_MARKER "$log" "$summary"; then fail "$scenario: в отчёте сырые данные"; fi
}

run_cloud healthy true 0
grep -Fq '| intent close | ok |' "$summary" || fail 'пропущен intent close'
grep -Fxq "$mask_line" "$log" || fail 'токен не зарегистрирован как маска Actions'
if grep -Fvx "$mask_line" "$log" | grep -F sample-IAM >/dev/null ||
	grep -Fq sample-IAM "$summary"; then fail 'токен Actions за пределами команды маскирования'; fi
grep -Fq '| форма ответа: monitoring | ok |' "$summary" || fail 'пропущен monitoring'
grep -Fq '| форма ответа: audit | ok |' "$summary" || fail 'пропущен audit'
grep -Fxq dns_zone_get "$FAKE_DIR/rpc-calls" || fail 'карточка корректной зоны пропущена'

run_cloud exposed '' 1
grep -Fq '| http: tools/list | FAIL |' "$summary" || fail 'четвёртая группа доступна по HTTP'
grep -Fq '| http: tools/list --read-only | FAIL |' "$summary" || fail 'четвёртая группа доступна по HTTP --read-only'

run_cloud no-intent '' 1
grep -Fq '| intent close | FAIL |' "$summary" || fail 'отсутствие intent close пропущено'

run_cloud malformed '' 1
grep -Fq '| lb_delete <нет такого> → already_deleted | FAIL |' "$summary" || fail 'нет итога повреждённого превью'
grep -Fq '| tg_delete <нет такого> → already_deleted | ok |' "$summary" || fail 'повреждённое превью прервало следующий контракт'
grep -Fq '| http: dns_zones | FAIL |' "$summary" || fail 'отсутствие visibility пропущено'
if grep -Fxq dns_zone_get "$FAKE_DIR/rpc-calls"; then fail 'карточка зоны без visibility запрошена'; fi
grep -E -q '^\| marketplace list --json \| FAIL \| .*предупреждений: \? \|' "$summary" ||
	fail 'нет безопасного значения для числа предупреждений'
grep -Fq '| форма ответа: audit | ok |' "$summary" || fail 'обязательные ошибки оборвали дальнейшие проверки'
if grep -Fq 'sample-IAM' "$log" "$summary"; then fail 'публикация токена вне Actions'; fi

run_cloud iam-failure '' 0
grep -Fq '| форма ответа: monitoring, audit | skip |' "$summary" || fail 'сбой IAM прервал необязательные проверки'
# Остальные манифесты остаются целыми.
mv "$packs/fourth/manifest.json" "$tmp/saved-manifest.json"
run_cloud missing-manifest '' 1
echo 'PRIVATE_MARKER {' >"$packs/fourth/manifest.json"
run_cloud broken-manifest '' 1
echo 'cloud_readonly: ok'

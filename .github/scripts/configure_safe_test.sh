#!/usr/bin/env bash
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
# shellcheck source-path=SCRIPTDIR source=fake_evo.sh
. "$here/fake_evo.sh"
FAKE_DIR=$(mktemp -d)
export FAKE_DIR
trap 'rm -rf "$FAKE_DIR"' EXIT
fake_evo_install "$FAKE_DIR/bin"
export PATH="$FAKE_DIR/bin:$PATH" KEY_ID=fixture-key PROJECT=fixture-project SECRET=fixture-secret
export GITHUB_STEP_SUMMARY="$FAKE_DIR/summary"
touch "$GITHUB_STEP_SUMMARY"

cat >"$FAKE_DIR/bin/sleep" <<'STUB'
#!/usr/bin/env bash
[[ -z ${SECRET+x} ]] || exit 1
printf ' sleep %s ' "$*" >>"$FAKE_DIR/trace"
STUB
chmod +x "$FAKE_DIR/bin/sleep"

fake_evo_run configure <<'STUB'
#!/usr/bin/env bash
set -eu
[[ -z ${SECRET+x} ]]
[ "$*" = "configure --key-id fixture-key --secret-stdin --project-id fixture-project" ]
secret=$(cat)
[ "$secret" = fixture-secret ]
printf 'configure' >>"$FAKE_DIR/trace"
printf '::notice::%s\n' "$secret"
printf 'https://console.cloud.ru?token=%s\n' "$secret" >&2
if [[ $(wc -l <"$FAKE_DIR/evo-calls") -lt $ATTEMPTS ]]; then
  exit 1
fi
exit "$STATUS"
STUB

# До последней попытки evo возвращает 1, на последней — заданный код.
check() {
  local rc=0
  export ATTEMPTS=$1 STATUS=$2
  : >"$FAKE_DIR/evo-calls"
  : >"$FAKE_DIR/trace"
  "$here/configure_safe.sh" >"$FAKE_DIR/out" 2>"$FAKE_DIR/err" || rc=$?
  [[ $rc == "$STATUS" ]]
  [[ $(wc -l <"$FAKE_DIR/evo-calls") -eq $ATTEMPTS ]]
  [[ $(cat "$FAKE_DIR/trace") == "$3" ]]
  if [[ $STATUS == 0 ]]; then
    printf 'configure ok=true\n' | cmp -s - "$FAKE_DIR/out"
    [[ ! -s "$FAKE_DIR/err" ]]
  else
    printf 'configure ok=false exit=%d\n' "$STATUS" | cmp -s - "$FAKE_DIR/err"
    [[ ! -s "$FAKE_DIR/out" ]]
  fi
  [[ ! -s "$GITHUB_STEP_SUMMARY" ]]
}

check 1 0 'configure'
check 2 0 'configure sleep 5 configure'
for status in 0 1 5; do
  check 3 "$status" 'configure sleep 5 configure sleep 10 configure'
done
echo 'configure_safe: ok'

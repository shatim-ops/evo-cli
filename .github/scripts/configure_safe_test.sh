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

fake_evo_run configure <<'STUB'
#!/usr/bin/env bash
set -eu
[ "$*" = "configure --key-id fixture-key --secret-stdin --project-id fixture-project" ]
[ "$(cat)" = fixture-secret ]
printf '::notice::PRIVATE_MARKER\n'
printf 'https://console.cloud.ru?token=PRIVATE_MARKER\n' >&2
exit "$STATUS"
STUB

for STATUS in 0 5; do
  export STATUS
  rc=0
  "$here/configure_safe.sh" >"$FAKE_DIR/out" 2>"$FAKE_DIR/err" || rc=$?
  [[ $rc == "$STATUS" ]]
  if [[ $STATUS == 0 ]]; then
    [[ $(cat "$FAKE_DIR/out") == 'configure ok=true' && ! -s "$FAKE_DIR/err" ]]
  else
    [[ $(cat "$FAKE_DIR/err") == 'configure ok=false exit=5' && ! -s "$FAKE_DIR/out" ]]
  fi
  [[ ! -s "$GITHUB_STEP_SUMMARY" ]]
done
echo 'configure_safe: ok'

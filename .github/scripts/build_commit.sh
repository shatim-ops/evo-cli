#!/usr/bin/env bash
# В бинарь попадает только SHA checkout. Оба ожидания независимы:
# явное указание коммита не должно отключать проверку ревизии события.
set -euo pipefail
commit="$(git rev-parse HEAD)"
if [[ ${GITHUB_SHA-$commit} != "$commit" || ${EVO_EXPECTED_COMMIT-$commit} != "$commit" ]]; then
  echo "::error::HEAD не совпадает с ожидаемым коммитом сборки" >&2
  exit 1
fi
printf '%s\n' "$commit"

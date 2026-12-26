#!/usr/bin/env bash
# Go разбирает -ldflags повторно. Проверяем каждое значение целиком,
# включая переводы строк, до подстановки в аргумент сборки.
set -euo pipefail
export LC_ALL=C
ver=$1 commit=$2 date_iso=$3

# SemVer без префикса v, с тем же ограничением длины, что у шлюза.
valid_version() {
  local version_re='^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$'
  [[ ${#ver} -le 64 && $ver =~ $version_re ]] || return 1

  # В ядре и prerelease числовые идентификаторы не начинаются с 0,
  # кроме самого 0. В build metadata ведущие нули допустимы.
  local core_pre=${ver%%+*} build=${BASH_REMATCH[2]:-}
  core_pre=${core_pre/-/.}
  [[ ! .${core_pre}. =~ [.]0[0-9]+[.] ]] || return 1
  # Пустые идентификаторы запрещены в обеих частях.
  [[ .${core_pre}${build/+/.}. != *..* ]]
}

if ! valid_version; then
  echo "::error::Недопустимая версия сборки" >&2
  exit 1
fi
if [[ ! $commit =~ ^[0-9a-f]{40}$ ]]; then
  echo "::error::Недопустимый SHA коммита" >&2
  exit 1
fi

# git show --format=%cI или date -u с суффиксом Z.
hour='([01][0-9]|2[0-3])'
date_re="^[0-9]{4}-(0[1-9]|1[0-2])-(0[1-9]|[12][0-9]|3[01])T$hour:[0-5][0-9]:[0-5][0-9](Z|[+-]$hour:[0-5][0-9])$"
if [[ ! $date_iso =~ $date_re ]]; then
  echo "::error::Недопустимая дата сборки" >&2
  exit 1
fi

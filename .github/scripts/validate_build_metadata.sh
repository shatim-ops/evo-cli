#!/usr/bin/env bash
# Go разбирает -ldflags повторно. Проверяем каждое значение целиком,
# включая переводы строк, до подстановки в аргумент сборки.
set -euo pipefail
export LC_ALL=C
ver=$1 commit=$2 date_iso=$3

# SemVer без префикса v, с тем же ограничением длины, что у шлюза.
num='(0|[1-9][0-9]*)'
pre="($num|[0-9]*[A-Za-z-][0-9A-Za-z-]*)"
id='[0-9A-Za-z-]+'
version_re="^${num}[.]${num}[.]${num}(-$pre([.]$pre)*)?([+]$id([.]$id)*)?$"
if [[ ${#ver} -gt 64 || ! $ver =~ $version_re ]]; then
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

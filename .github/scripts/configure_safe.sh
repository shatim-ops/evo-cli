#!/usr/bin/env bash
# Настройка профиля с одним публичным результатом для всех раннеров.
set -euo pipefail
if printf '%s' "$SECRET" | evo configure --key-id "$KEY_ID" --secret-stdin --project-id "$PROJECT" >/dev/null 2>&1; then
  echo 'configure ok=true'
else
  rc=$?
  printf 'configure ok=false exit=%d\n' "$rc" >&2
  exit "$rc"
fi

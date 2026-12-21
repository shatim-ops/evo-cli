#!/usr/bin/env bash
# Настройка профиля с одним публичным результатом для всех раннеров.
set -euo pipefail
# Дочерним процессам секрет нужен только на stdin у evo.
export -n SECRET
for delay in 0 5 10; do
  if (( delay > 0 )); then
    sleep "$delay"
  fi
  if printf '%s' "$SECRET" | evo configure --key-id "$KEY_ID" --secret-stdin --project-id "$PROJECT" >/dev/null 2>&1; then
    echo 'configure ok=true'
    exit 0
  else
    rc=$?
  fi
done
printf 'configure ok=false exit=%d\n' "$rc" >&2
exit "$rc"

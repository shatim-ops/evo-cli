#!/usr/bin/env bash
# Класс заголовков, код HTTP и признак единственного JSON-документа.
# Тело ответа и неизвестные значения заголовков остаются на раннере.
response_shape() (
  local dir code ct srv valid=false verdict=warn
  dir=$(mktemp -d) || return 1
  trap 'rm -rf "$dir"' EXIT
  code=$(printf 'Authorization: Bearer %s\n' "$2" |
    curl -sS -o "$dir/body" -D "$dir/headers" -w '%{http_code}' \
      --connect-timeout 10 --max-time 30 -H @- "$1" 2>/dev/null) || code=000
  ct=$(awk 'tolower($1)=="content-type:" {split(tolower($2), a, /[;\r]/); print a[1]; exit}' "$dir/headers")
  srv=$(awk 'tolower($1)=="server:" {print tolower($2); exit}' "$dir/headers")
  case "$ct" in application/json|text/html|text/plain) ;; "") ct="без Content-Type" ;; *) ct=другой ;; esac
  case "$srv" in envoy*) srv=envoy ;; nginx*) srv=nginx ;; istio*) srv=istio ;; "") srv=нет ;; *) srv=другой ;; esac
  if [[ "$code" != 000 ]] && jq -es 'length == 1' "$dir/body" >/dev/null 2>&1; then
    valid=true
    if [[ "$ct" == application/json ]]; then verdict=ok; fi
  fi
  printf '%s\tHTTP %s, %s, server %s, json=%s\n' "$verdict" "$code" "$ct" "$srv" "$valid"
)

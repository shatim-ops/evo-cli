#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail
cd "$(dirname "$0")/../.."
export GITHUB_WORKSPACE=$PWD
# shellcheck source=/dev/null
. .github/scripts/api_probe.sh
# shellcheck source=/dev/null
. .github/scripts/api_probe_contracts.sh
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
TOKEN='fixture-token'
export TOKEN
marker=PRIVATE_PROBE_FIXTURE
base=https://example.invalid/items
: >"$tmp/header"
printf '{"items":[{"id":"%s"}],"nextPageToken":"a&b"}' "$marker" >"$tmp/p1"
printf '{"items":[{"id":"second"}]}' >"$tmp/p2"
curl() {
  local body='' headers='' arg
  for arg do
    case $arg in
      -o) body=$2 ;;
      -D) headers=$2 ;;
    esac
    shift
  done
  [[ -z $headers ]] || cp "$tmp/header" "$headers"
  case $arg in
    "$base"|"$base/clusters/fixture?project_id=p"|"$base?offset=0&limit=100") cp "$tmp/p1" "$body" ;;
    "$base?pageToken=a%26b"|"$base?offset=1&limit=100") cp "$tmp/p2" "$body" ;;
    *) return 7 ;;
  esac
  printf '%s' "${http:-200}"
  return "${transport:-0}"
}
expect_fail() {
  if "$@" >"$tmp/log" 2>&1; then echo 'expected failure' >&2; exit 1; fi
  grep -q 'predicate=false' "$tmp/log"
  if grep -Fq "$marker" "$tmp/log"; then echo 'response reached log' >&2; exit 1; fi
}
list() { contract_list fixture "$base" items pageToken; }
list >"$tmp/log"
grep -q 'pages=2 items=2 .*predicate=true' "$tmp/log"
! grep -Fq "$marker" "$tmp/log" || exit 1
transport=18 expect_fail list
http=500 expect_fail list
http=403 contract_list org_projects "$base" items pageToken >"$tmp/log"
grep -q 'prerequisite=false predicate=false' "$tmp/log"
REQUIRE_NONEMPTY=true http=403 expect_fail contract_list org_projects "$base" items pageToken
http=401 expect_fail contract_list org_projects "$base" items pageToken
http=206 expect_fail list
printf 'CONTENT-RANGE: bytes 0-19/700\r\n' >"$tmp/header"
expect_fail list
: >"$tmp/header"
for payload in '' 'invalid' '{} {}'; do
  printf '%s' "$payload" >"$tmp/p2"
  expect_fail list
done
printf '{"items":[{"id":"second"}],"nextPageToken":"a&b"}' >"$tmp/p2"
expect_fail list
printf '{"items":[{"id":"%s"}]}' "$marker" >"$tmp/p2"
expect_fail list
printf '{"items":[{"id":"%s"}],"nextPageToken":"fresh"}' "$marker" >"$tmp/p2"
contract_list registries "$base" items pageToken >"$tmp/log"
grep -q 'pages=2 items=1 .*predicate=true' "$tmp/log"
printf '{"items":[{"id":"%s"}],"nextPageToken":"a&b"}' "$marker" >"$tmp/p2"
expect_fail contract_list registries "$base" items pageToken
for payload in '{"items":null}' '{"items":[null]}' '{"items":[{}]}' '{"items":[],"nextPageToken":null}'; do
  printf '%s' "$payload" >"$tmp/p1"
  expect_fail list
done
for payload in '{}' '{"logs":[],"events":[]}' '{"logs":null}'; do
  printf '%s' "$payload" >"$tmp/p1"
  expect_fail contract_list audit_events "$base" logs nextPageToken
done
for payload in '[]' '{"events":[]}' '{"logs":[]}'; do
  printf '%s' "$payload" >"$tmp/p1"
  contract_list audit_events "$base" logs nextPageToken >"$tmp/log"
done
for field in certificates secrets; do
  printf '{}' >"$tmp/p1"
  contract_list "$field" "$base" "$field" none >"$tmp/log"
  printf '{"%s":[{"id":"s"}],"nextPageToken":"more"}' "$field" >"$tmp/p1"
  expect_fail contract_list "$field" "$base" "$field" none
done
printf '{"consumptions":[{"amount":1},{"amount":1}]}' >"$tmp/p1"
contract_list billing_consumption "$base" consumptions page_filter.page_token .id >"$tmp/log"
grep -q 'items=2 .*predicate=true' "$tmp/log"
card='{"id":"fixture","controlPlane":{"version":"v1"},"versionUpgrade":{"availableVersions":["v2"]}}'
for payload in "$card" "{\"cluster\":$card}"; do
  printf '%s' "$payload" >"$tmp/p1"
  cluster_upgrade_card "$base" project_id=p fixture >"$tmp/log"
  grep -q 'items=1 predicate=true' "$tmp/log"
done
printf '{"items":[]}' >"$tmp/p1"
list >"$tmp/log"
grep -q 'items=0 nonempty=0 predicate=true' "$tmp/log"
REQUIRE_NONEMPTY=true expect_fail list
expect_fail probe required fixture "$base" 'false' "$tmp/page"
printf '{"items":[{"id":"one"}],"total":2}' >"$tmp/p1"
printf '{"items":[{"id":"two"}],"total":2,"offset":1}' >"$tmp/p2"
contract_list fixture "$base" items offset >"$tmp/log"
grep -q 'pages=2 items=2 .*predicate=true' "$tmp/log"
printf '{"items":[],"total":2,"offset":1}' >"$tmp/p2"
expect_fail contract_list fixture "$base" items offset
printf '{"items":[{"id":"two"}],"total":3}' >"$tmp/p2"
expect_fail contract_list fixture "$base" items offset
# The error and shape publishers must not echo any text, including an API key
# masquerading as a JSON key or a string in a public counter field.
printf '{"%s":"%s","n":"%s","total":2}' "$marker" "$marker" "$marker" >"$tmp/p1"
probe fixture "$base" '.' >"$tmp/log" 2>&1
grep -q '"total":2' "$tmp/log"
! grep -Fq "$marker" "$tmp/log" || exit 1
echo 'api_probe_test: OK'

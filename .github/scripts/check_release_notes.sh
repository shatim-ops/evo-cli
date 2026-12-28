#!/usr/bin/env bash
# Общее условие для постановки тега и прямого выпуска из тега.
set -euo pipefail
tag=$1 sha=$2
if [[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+-rc\.[0-9]+$ ]]; then
  exit 0
fi
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ && $sha =~ ^[0-9a-f]{40}$ ]] || {
  echo "::error::неверный тег или SHA выпуска"
  exit 1
}
heading="## [${tag#v}]"
git cat-file blob "$sha:CHANGELOG.md" |
  awk -v heading="$heading" 'index($0, heading) == 1 { found=1 } END { exit !found }' || {
    echo "::error::на $sha в CHANGELOG.md нет заголовка $heading"
    exit 1
  }
notes="docs/release-notes/$tag.md"
if ! git cat-file -e "$sha:$notes" ||
   [[ $(git ls-tree "$sha" -- "$notes") != 100???\ blob\ * ]] ||
   ! git cat-file blob "$sha:$notes" | grep '[^[:space:]]' >/dev/null; then
  echo "::error::на $sha нужен непустой файл $notes"
  exit 1
fi

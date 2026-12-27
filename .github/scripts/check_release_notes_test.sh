#!/usr/bin/env bash
# Проверяем именно выбранный коммит, даже когда рабочее дерево уже исправлено.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
repo=$(mktemp -d)
trap 'rm -rf "$repo"' EXIT
cd "$repo"
git init -q
git config user.email test@example.invalid
git config user.name test
git config commit.gpgsign false
snapshot() {
  git add -A
  git commit -qm snapshot
  git rev-parse HEAD
}
tag=v1.2.3
notes=docs/release-notes/$tag.md
mkdir -p docs/release-notes
echo '## [1.2.3] — 2026-01-01' >CHANGELOG.md
missing=$(snapshot)
: >"$notes"
empty=$(snapshot)
echo 'Изменения выпуска' >"$notes"
good=$(snapshot)
printf '%s\n' '## [1x2x3]' '## [1.2.30]' '### [1.2.3]' >CHANGELOG.md
wrong=$(snapshot)
"$here/check_release_notes.sh" "$tag" "$good"
"$here/check_release_notes.sh" "$tag-rc.1" "$missing"
"$here/check_release_notes.sh" "$tag-rc.2" "$wrong"
git restore --source="$good" -- CHANGELOG.md
for sha in "$missing" "$empty" "$wrong"; do
  if "$here/check_release_notes.sh" "$tag" "$sha" >"$repo/log" 2>&1; then
    echo "FAIL: пропущена неполная версия $sha"
    exit 1
  fi
done
echo "release notes: ok"

#!/usr/bin/env bash
# Сборка evo в job cloud-e2e и api-probe: бинарь — evo-real с явной версией
# (не dev: шлюз модулей 1.11 отвергает dev при допуске каталога) и commit SHA,
# в PATH — обёртка evo, у которой stderr идёт через redact.sed (evo_wrapper.sh).
set -euo pipefail
commit="$(.github/scripts/build_commit.sh)" || exit 1
bin="$RUNNER_TEMP/evo-bin"
mkdir -p "$bin"

date_iso="$(git show -s --format=%cI HEAD 2>/dev/null || date -u +%Y-%m-%dT%H:%M:%SZ)"
ver="${EVO_BUILD_VERSION:-}"
ver="${ver#v}"
if [ -z "$ver" ]; then
  case "${GITHUB_REF:-}" in
    refs/tags/v*) ver="${GITHUB_REF#refs/tags/v}" ;;
    refs/heads/release/[0-9]*.[0-9]*)
      line="$(printf '%s' "${GITHUB_REF#refs/heads/release/}" | sed -E 's/^([0-9]+\.[0-9]+).*/\1/')"
      ver="${line}.0-ci.g${commit:0:12}"
      ;;
    *)
      last="$(sed -nE 's/^## \[([0-9]+)\.([0-9]+)\.[0-9]+\].*/\1 \2/p' CHANGELOG.md | head -n 1)"
      if [ -n "$last" ]; then
        read -r maj min <<<"$last"
        ver="${maj}.$((min + 1)).0-ci.g${commit:0:12}"
      else
        ver="0.0.0-ci.g${commit:0:12}"
      fi
      ;;
  esac
fi

.github/scripts/validate_build_metadata.sh "$ver" "$commit" "$date_iso"
go build -trimpath -ldflags "-s -w -X main.version=${ver} -X main.commit=${commit} -X main.date=${date_iso}" -o "$bin/evo-real" ./cmd/evo
"$bin/evo-real" version --json | jq -e --arg v "$ver" --arg c "$commit" \
  '.version == $v and .commit == $c and .version != "dev"' >/dev/null || {
  echo "::error::build_evo.sh: evo version --json не совпал с version=${ver} commit=${commit}"
  exit 1
}
echo "evo built: version=${ver} commit=${commit:0:12}"
"$GITHUB_WORKSPACE/.github/scripts/evo_wrapper.sh" "$bin/evo-real" "$GITHUB_WORKSPACE/.github/scripts/redact.sed" "$bin/evo"
echo "$bin" >> "$GITHUB_PATH"

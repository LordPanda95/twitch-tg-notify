#!/usr/bin/env bash
# Prints the text of a release: a section of CHANGELOG.md, the image and a link
# to the changes. Usage: release-notes.sh <tag> <owner/repository>
set -euo pipefail

tag=$1
repo=$2

if ! [[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "tag must look like v1.2.3 or v1.2.3-rc.1: $tag" >&2
  exit 1
fi
version=${tag#v}
image=ghcr.io/$(tr '[:upper:]' '[:lower:]' <<<"$repo")

prerelease=false
previous=(--match 'v*')
if [[ $version == *-* ]]; then
  prerelease=true
else
  previous+=(--exclude '*-*') # a release is compared with a release
fi

# A pre-release uses the section of the version it precedes.
section=$(awk -v want="${version%%-*}" '
  /^## / { found = ($2 == want); next }
  found' CHANGELOG.md)
if ! grep -q '[^[:space:]]' <<<"$section"; then
  echo "CHANGELOG.md has no section for ${version%%-*}" >&2
  exit 1
fi

printf '%s\n\n## 🐳 Образ\n\n```bash\ndocker pull %s:%s\n```\n\nПлатформы: `linux/amd64`, `linux/arm64`.\n' \
  "$section" "$image" "$version"
if base=$(git describe --tags --abbrev=0 "${previous[@]}" "$tag^" 2>/dev/null); then
  printf '\n**Все изменения:** https://github.com/%s/compare/%s...%s\n' "$repo" "$base" "$tag"
fi

if [ -n "${GITHUB_OUTPUT:-}" ]; then
  printf 'version=%s\nimage=%s\nprerelease=%s\n' "$version" "$image" "$prerelease" >>"$GITHUB_OUTPUT"
fi

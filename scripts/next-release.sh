#!/usr/bin/env bash
# Prints the next engine release tag: the highest vMAJOR.MINOR.PATCH tag in this repository,
# bumped at the given level (patch by default). Used by .github/workflows/release.yml; safe to
# run anywhere. SDK tags (sdk/<language>/v*) are separate and not counted.
#
#   scripts/next-release.sh            # v0.3.1 -> v0.3.2
#   scripts/next-release.sh minor      # v0.3.1 -> v0.4.0
#   scripts/next-release.sh major      # v0.3.1 -> v1.0.0
set -euo pipefail

bump=${1:-patch}
case $bump in patch | minor | major) ;; *) echo "bump must be patch, minor or major, not '$bump'" >&2; exit 1 ;; esac

latest=$(git tag -l 'v*' | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | sort -V | tail -n 1 || true)
if [[ -z $latest ]]; then
  echo v0.1.0
  exit 0
fi
IFS=. read -r major minor patch <<<"${latest#v}"
case $bump in
  patch) patch=$((patch + 1)) ;;
  minor) minor=$((minor + 1)) patch=0 ;;
  major) major=$((major + 1)) minor=0 patch=0 ;;
esac
echo "v$major.$minor.$patch"

#!/usr/bin/env bash
# Builds the npm packages of the sancho CLI into dist/npm/:
#   dist/npm/sancho-cli                    the launcher package (bin/sancho.js)
#   dist/npm/sancho-cli-<os>-<cpu>         one package per platform with the Go binary
#
#   cli/npm/build.sh <version> [<os>-<cpu> ...]   e.g. cli/npm/build.sh 0.1.0 linux-x64
#
# Without platforms it builds all of them. SANCHO_CLI_DEFAULT_URL, if set, becomes the URL the
# CLI signs in to when none is configured (pkg/cli.DefaultURL).
set -euo pipefail

version="${1:?usage: cli/npm/build.sh <version> [platform ...]}"
shift
platforms=("$@")
if [ ${#platforms[@]} -eq 0 ]; then
  platforms=(darwin-arm64 darwin-x64 linux-arm64 linux-x64 win32-arm64 win32-x64)
fi

root="$(cd "$(dirname "$0")/../.." && pwd)"
out="$root/dist/npm"
rm -rf "$out"
mkdir -p "$out"

ldflags="-s -w -X github.com/nomukaiki/sancho-observer/pkg/buildinfo.Version=v$version"
ldflags+=" -X github.com/nomukaiki/sancho-observer/pkg/buildinfo.Commit=$(git -C "$root" rev-parse HEAD)"
if [ -n "${SANCHO_CLI_DEFAULT_URL:-}" ]; then
  ldflags+=" -X github.com/nomukaiki/sancho-observer/pkg/cli.DefaultURL=$SANCHO_CLI_DEFAULT_URL"
fi

for p in "${platforms[@]}"; do
  os="${p%-*}"
  cpu="${p#*-}"
  case "$os" in darwin) goos=darwin ;; linux) goos=linux ;; win32) goos=windows ;; *) echo "unknown os $os" >&2; exit 1 ;; esac
  case "$cpu" in x64) goarch=amd64 ;; arm64) goarch=arm64 ;; *) echo "unknown cpu $cpu" >&2; exit 1 ;; esac
  exe=sancho
  [ "$goos" = windows ] && exe=sancho.exe
  dir="$out/sancho-cli-$p"
  mkdir -p "$dir/bin"
  (cd "$root" && CGO_ENABLED=0 GOOS=$goos GOARCH=$goarch go build -trimpath -ldflags "$ldflags" -o "$dir/bin/$exe" ./cmd/sancho)
  cp "$root/LICENSE" "$dir/"
  cat > "$dir/package.json" <<JSON
{
  "name": "sancho-cli-$p",
  "version": "$version",
  "description": "The sancho command-line binary for $os $cpu. Install sancho-cli instead.",
  "license": "Apache-2.0",
  "repository": { "type": "git", "url": "git+https://github.com/nomukaiki/sancho-observer.git", "directory": "cli/npm" },
  "os": ["$os"],
  "cpu": ["$cpu"],
  "files": ["bin", "LICENSE"],
  "preferUnplugged": true
}
JSON
done

# The launcher package, with the optional dependencies pinned to this version.
cp -r "$root/cli/npm/sancho-cli" "$out/sancho-cli"
cp "$root/LICENSE" "$out/sancho-cli/"
node -e '
  const fs = require("fs"), f = process.argv[1], v = process.argv[2];
  const p = JSON.parse(fs.readFileSync(f, "utf8"));
  p.version = v;
  for (const k of Object.keys(p.optionalDependencies)) p.optionalDependencies[k] = v;
  fs.writeFileSync(f, JSON.stringify(p, null, 2) + "\n");
' "$out/sancho-cli/package.json" "$version"
echo "built $out"

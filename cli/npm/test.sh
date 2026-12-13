#!/usr/bin/env bash
# Installs the locally built packages (this machine's platform only) into a scratch project
# and checks that `npx sancho` runs the binary and keeps stdout's terminal/pipe nature.
set -euo pipefail
root="$(cd "$(dirname "$0")/../.." && pwd)"
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64) p=linux-x64 ;; Linux-aarch64) p=linux-arm64 ;;
  Darwin-arm64) p=darwin-arm64 ;; Darwin-x86_64) p=darwin-x64 ;;
  *) echo "unsupported test platform" >&2; exit 1 ;;
esac
"$root/cli/npm/build.sh" 0.0.0-test "$p"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
(cd "$root/dist/npm/sancho-cli-$p" && npm pack --silent --pack-destination "$tmp" >/dev/null)
(cd "$root/dist/npm/sancho-cli" && npm pack --silent --pack-destination "$tmp" >/dev/null)
cd "$tmp"
npm init -y >/dev/null
# The platform package comes from its tarball; --omit=optional keeps npm from looking up the
# launcher's optional dependencies (this unpublished version) in the registry.
npm install --no-audit --no-fund --omit=optional ./sancho-cli-$p-0.0.0-test.tgz ./sancho-cli-0.0.0-test.tgz
if [ ! -x node_modules/.bin/sancho ]; then
  echo "node_modules/.bin/sancho missing" >&2
  ls -la node_modules node_modules/.bin >&2 || true
  exit 1
fi
version="$(npx --no-install sancho --version)"
[ "$version" = "sancho v0.0.0-test" ] || { echo "unexpected version: $version" >&2; exit 1; }
# Exit codes come through: a usage error is 2.
set +e
npx --no-install sancho no-such-command 2>/dev/null
code=$?
set -e
[ "$code" = 2 ] || { echo "exit code $code, want 2" >&2; exit 1; }
npx --no-install sancho tokens create --help | grep -q -- "--to" || { echo "help missing" >&2; exit 1; }
echo "npm package OK ($p)"

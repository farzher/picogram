#!/usr/bin/env bash
# Build a self-extracting installer (also works in Git Bash on Windows).
set -euo pipefail
cd -- "$(dirname -- "$0")"
command -v go >/dev/null || { printf 'Go 1.25+ must be on PATH.\n' >&2; exit 1; }
version=${PICOGRAM_VERSION:-$(git describe --tags --match 'v[0-9]*' --always --dirty 2>/dev/null || echo dev)}
[[ $version =~ ^[a-zA-Z0-9._+-]+$ ]] || { printf 'Invalid Picogram version\n' >&2; exit 1; }
mkdir -p dist
stage=$(mktemp -d ./dist/.build.XXXXXX)
trap 'rm -rf -- "$stage"' EXIT
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -C src -trimpath -ldflags="-s -w -X main.version=$version" -o "../$stage/picogram-$arch" .
done
tr -d '\r' < src/installer/picogram.service > "$stage/picogram.service"
{
  # Keep the shell header LF-terminated even in a Windows autocrlf checkout.
  tr -d '\r' < src/installer/installer.sh | sed "s/@VERSION@/$version/g"
  printf '\n__PICOGRAM_PAYLOAD__\n'
  tar -czf - -C "$stage" picogram-amd64 picogram-arm64 picogram.service
} > "$stage/picogram.sh"
chmod 0755 "$stage/picogram.sh"
mv -f -- "$stage/picogram.sh" dist/picogram.sh
printf 'Built Picogram %s: %s\n' "$version" dist/picogram.sh

#!/usr/bin/env bash
# Release order: Core (core/vX.Y.Z), any adapter that needs publishing, then Lune (vX.Y.Z).
# Verify the published tags outside the repository with GOWORK=off; never put local directories in a replace.
set -euo pipefail

repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
version=${1:?Usage: scripts/build-release.sh VERSION [OUTPUT_DIRECTORY]}
if [[ ! "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  printf 'Expected a version like v0.1.0.\n' >&2
  exit 2
fi
mkdir -p -- "${2:-$repo/bin/release}"
destination=$(cd -- "${2:-$repo/bin/release}" && pwd -P)
cd -- "$repo"
export GOWORK=off CGO_ENABLED=0

for target in linux-amd64 linux-arm64 darwin-amd64 darwin-arm64 windows-amd64; do
  export GOOS=${target%-*} GOARCH=${target##*-}
  suffix=
  [[ "$GOOS" != windows ]] || suffix=.exe
  archive="lune-$version-$target"
  staging="$repo/bin/release-stage/$archive"
  mkdir -p -- "$staging"
  go build -trimpath -ldflags='-s -w' -o "$staging/lune$suffix" ./cmd
  go build -trimpath -ldflags='-s -w' -o "$staging/lune-sandbox$suffix" github.com/afterlune/lune/ext/sandbox/cmd/lune-sandbox
  cp -- LICENSE NOTICE README.md config.example.json "$staging/"
  printf '%s\n' 'home-dot-lune' > "$staging/user-data-layout"
  if [[ "$GOOS" == windows ]]; then
    (cd -- "$(dirname -- "$staging")" && python3 -m zipfile -c "$destination/$archive.zip" "$archive")
  else
    tar -czf "$destination/$archive.tar.gz" -C "$(dirname -- "$staging")" "$archive"
  fi
done

(
  cd -- "$destination"
  sha256sum \
    "lune-$version-linux-amd64.tar.gz" \
    "lune-$version-linux-arm64.tar.gz" \
    "lune-$version-darwin-amd64.tar.gz" \
    "lune-$version-darwin-arm64.tar.gz" \
    "lune-$version-windows-amd64.zip" > SHA256SUMS
)

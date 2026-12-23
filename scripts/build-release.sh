#!/usr/bin/env bash
# Build release archives from this checkout's Go workspace. The version only names the artifacts.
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
engram_version=$(tr -d '[:space:]' < scripts/engram.version)
if [[ -z "$engram_version" ]]; then
  printf 'Missing Engram version in scripts/engram.version.\n' >&2
  exit 1
fi

if ! command -v npm >/dev/null 2>&1; then
  printf 'npm is required to embed the Web assets.\n' >&2
  exit 1
fi

(
  cd desktop
  npm ci --ignore-scripts
  npm run build:web
  node scripts/embed-web.mjs
)

engram_module=github.com/Gentleman-Programming/engram/v3
if ! engram_module_directory=$(GOWORK=off go list -m -f '{{.Dir}}' "${engram_module}@${engram_version}"); then
  printf 'Could not download Engram %s.\n' "$engram_version" >&2
  exit 1
fi
if [[ -z "$engram_module_directory" || ! -d "$engram_module_directory" ]]; then
  printf 'Engram %s has no module source directory.\n' "$engram_version" >&2
  exit 1
fi

export GOWORK="$repo/go.work" CGO_ENABLED=0
stage_root="$repo/bin/release-stage"
rm -rf -- "$stage_root"
mkdir -p -- "$stage_root"

for target in linux-amd64 linux-arm64 darwin-amd64 darwin-arm64 windows-amd64; do
  export GOOS=${target%-*} GOARCH=${target##*-}
  suffix=
  [[ "$GOOS" != windows ]] || suffix=.exe
  archive="lune-$version-$target"
  staging="$stage_root/$archive"
  mkdir -p -- "$staging"
  go build -trimpath -tags lune_web -ldflags='-s -w' -o "$staging/lune$suffix" ./app/cmd
  go build -trimpath -ldflags='-s -w' -o "$staging/lune-sandbox$suffix" github.com/afterlune/lune/app/extensions/sandbox/cmd/lune-sandbox
  (
    cd -- "$engram_module_directory"
    GOWORK=off GOOS="$GOOS" GOARCH="$GOARCH" CGO_ENABLED=0 \
      go build -trimpath -ldflags="-s -w -X main.version=${engram_version#v}" -o "$staging/engram$suffix" ./cmd/engram
  )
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

#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")/.."
lab=$(mktemp -d)
trap 'rm -rf -- "$lab"' EXIT
mkdir "$lab/bundle"
cp scripts/desktop-fixture/main.py "$lab/bundle/"
if [[ -n ${CUA_DRIVER_BIN:-} ]]; then
  driver="$CUA_DRIVER_BIN"
else
  curl -fsSL --retry 2 --max-time 180 https://github.com/trycua/cua/releases/download/cua-driver-rs-v0.86.0/cua-driver-rs-0.86.0-linux-x86_64-binary.tar.gz -o "$lab/driver.tgz"
  echo "07b49e93c1b05f9f4d60f50ed25e01f0a8ef93ecffb65f255970075c3277afff  $lab/driver.tgz" | sha256sum -c -
  tar -C "$lab" -xzf "$lab/driver.tgz" cua-driver
  driver="$lab/cua-driver"
fi
go test -c -o "$lab/bundle/check" ./app/extensions/mcp
timeout 40 scripts/desktop-lab.sh --check "$driver" "$lab/bundle" python3 main.py
(
  cd desktop
  npm run build
  npm run build:web
  node scripts/eval-ui.mjs web
  timeout 60 ../scripts/desktop-lab.sh --ui "$(command -v node)" "$PWD" electron
)

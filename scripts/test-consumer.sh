#!/usr/bin/env bash
set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
cd "$repo"
export GOWORK=off
# Retain the toolchain selected by the repository after leaving its module.
export PATH="$(go env GOROOT)/bin:$PATH"
export GOTOOLCHAIN=local
dir=$(mktemp -d)
trap 'chmod -R u+w "$dir"; rm -rf "$dir"' EXIT

mkdir "$dir/copied" "$dir/consumer"
cp ./*.go scripts/testdata/device_test.go "$dir/copied/"
(
  cd "$dir/copied"
  sed -i 's|github.com/afterlune/lune|example.org/custom|g' ./*_test.go
  export GOPROXY=off GOMODCACHE="$dir/modules"
  go mod init example.org/custom
  go test -count=1 ./...
)

python3 scripts/candidate-proxy.py "$dir/proxy"
kernel=github.com/afterlune/lune
app=$kernel/app
upstream="file://$(go env GOMODCACHE)/cache/download,$(go env GOPROXY)"
export GOPROXY="file://$dir/proxy" GOMODCACHE="$dir/modules"
export GONOPROXY=none GONOSUMDB="$kernel"
cd "$dir/consumer"
go mod init example.org/consumer
go mod edit -require="$kernel@$(cat "$dir/proxy/$kernel/@v/list")"
cp "$repo"/*_test.go "$repo/scripts/testdata/device_test.go" .
go test -mod=mod -count=1 ./...
# Start with the app alone so a direct kernel pin cannot mask a broken dependency.
mkdir appcheck
(cd appcheck && go mod init example.org/appcheck)
cp "$repo/app/go.sum" appcheck/
sed "s/^package tools_test$/package main_test/" "$repo/app/tools/default_test.go" >appcheck/default_test.go
cp "$repo/scripts/testdata/consumer.go" appcheck/
sed 's/^package modeladapters_test$/package main_test/' "$repo/app/adapters/model/portable_test.go" >appcheck/portable_test.go
cd appcheck
export GOPROXY="$GOPROXY,$upstream"
go mod edit -require="$app@$(cat "$dir/proxy/$app/@v/list")"
go test -mod=mod -count=1 .
go build -mod=readonly -o check .
mkdir workspace
echo "external-consumer" >workspace/sample
./check start
./check resume

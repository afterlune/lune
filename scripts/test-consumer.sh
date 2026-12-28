#!/usr/bin/env bash
set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
cd "$repo"
export GOWORK=off
# Retain the toolchain selected by the repository after leaving its module.
export PATH="$(go env GOROOT)/bin:$PATH"
export GOTOOLCHAIN=local
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT

mkdir "$dir/copied" "$dir/consumer"
cp ./*.go scripts/testdata/device_test.go "$dir/copied/"
(
  cd "$dir/copied"
  sed -i 's|github.com/afterlune/lune|example.org/custom|g' ./*_test.go
  export GOPROXY=off GOMODCACHE="$dir/modules"
  go mod init example.org/custom
  go test -count=1 ./...
)

cd "$dir/consumer"
go mod init example.org/consumer
go mod edit -require=github.com/afterlune/lune@v0.0.0 -replace="github.com/afterlune/lune=$repo"
cp "$repo"/*_test.go "$repo/scripts/testdata/device_test.go" .
GOPROXY=off GOMODCACHE="$dir/modules" go test -count=1 ./...
mkdir appcheck
sed "s/^package tools_test$/package main_test/" "$repo/app/tools/default_test.go" >appcheck/default_test.go
cp "$repo/scripts/testdata/consumer.go" appcheck/
sed 's/^package modeladapters_test$/package main_test/' "$repo/app/adapters/model/portable_test.go" >appcheck/portable_test.go
go mod edit -require=github.com/afterlune/lune/app@v0.0.0 -replace="github.com/afterlune/lune/app=$repo/app"
go test -mod=mod -count=1 ./appcheck
go build -mod=readonly -o check ./appcheck
mkdir workspace
echo "external-consumer" >workspace/sample
./check start
./check resume

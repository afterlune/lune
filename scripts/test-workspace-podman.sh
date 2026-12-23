#!/bin/sh
set -eu

repo_root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)
host_go=${GO:-go}
host_goroot=$($host_go env GOROOT)
host_modcache=$($host_go env GOMODCACHE)
image=${LUNE_PODMAN_GO_IMAGE:-docker.io/library/golang:1.27.4-bookworm}

podman run --rm \
	--security-opt no-new-privileges \
	--userns=keep-id \
	--network none \
	--volume "$repo_root:/src:ro" \
	--volume "$host_goroot:/opt/go-toolchain:ro" \
	--volume "$host_modcache:/go/pkg/mod:ro" \
	--workdir /src \
	--env HOME=/tmp \
	--env GOCACHE=/tmp/go-build \
	--env GOROOT=/opt/go-toolchain \
	--env GOMODCACHE=/go/pkg/mod \
	--env GOTOOLCHAIN=local \
	--env GOWORK=/src/go.work \
	--env GOPROXY=off \
	--env LUNE_PODMAN_WORKSPACE_TEST=1 \
	"$image" \
	/bin/sh -ec '
		cd /src/app/adapters/storage/sqlite
		/opt/go-toolchain/bin/go test -mod=readonly -count=1 -run "^TestWorkspaceCoordinator" .
		cd /src/app/extensions/coding/workspace
		/opt/go-toolchain/bin/go test -mod=readonly -count=1 .
		cd /src/app/extensions/coding/tools
		/opt/go-toolchain/bin/go test -mod=readonly -count=1 -run "^TestWorkspaceRootRebind" .
	'

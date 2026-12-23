#!/usr/bin/env bash
set -euo pipefail

script_directory="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
workspace_root="$(cd -- "${script_directory}/.." && pwd -P)"
output_directory="${workspace_root}/bin"
engram_version="$(tr -d '[:space:]' < "${script_directory}/engram.version")"
export GOWORK="${workspace_root}/go.work"
go_binary="${GO:-${GOROOT:+${GOROOT}/bin/go}}"

if [[ -z "${engram_version}" ]]; then
	printf 'Missing Engram version in %s.\n' "${script_directory}/engram.version" >&2
	exit 1
fi

if [[ "$(uname -s)" != "Linux" ]]; then
	printf 'This script must run on Linux.\n' >&2
	exit 1
fi

if [[ "${go_binary}" != */* ]]; then
	go_binary="$(command -v "${go_binary}" || true)"
fi

if [[ ! -x "${go_binary}" && -z "${GO:-}" && -z "${GOROOT:-}" ]]; then
	go_binary="$(command -v go || true)"
fi

if [[ -z "${go_binary}" || ! -x "${go_binary}" ]]; then
	printf 'Go was not found. Add it to PATH or set GO=/path/to/go (or GOROOT=/path/to/go-root).\n' >&2
	exit 1
fi

mkdir -p "${output_directory}"
cd "${workspace_root}"

engram_module="github.com/Gentleman-Programming/engram/v3"
if ! engram_module_directory="$(GOWORK=off "${go_binary}" list -m -f '{{.Dir}}' "${engram_module}@${engram_version}")"; then
	printf 'Could not download Engram %s.\n' "${engram_version}" >&2
	exit 1
fi
if [[ -z "${engram_module_directory}" || ! -d "${engram_module_directory}" ]]; then
	printf 'Engram %s has no module source directory.\n' "${engram_version}" >&2
	exit 1
fi

build_engram() {
	local destination=$1
	local target_os=$2
	local target_arch=$3
	local output="${destination}/engram"
	local ldflags="-s -w -X main.version=${engram_version#v}"
	if [[ -n "${target_os}" ]]; then
		(cd "${engram_module_directory}" && GOOS="${target_os}" GOARCH="${target_arch}" CGO_ENABLED=0 GOWORK=off "${go_binary}" build -trimpath -ldflags="${ldflags}" -o "${output}" ./cmd/engram)
	else
		(cd "${engram_module_directory}" && GOWORK=off "${go_binary}" build -trimpath -ldflags="${ldflags}" -o "${output}" ./cmd/engram)
	fi
}

web_tags=()
if [[ "${LUNE_EMBED_WEB:-}" == 1 ]]; then
  (cd desktop && npm ci --ignore-scripts && npm run build:web && node scripts/embed-web.mjs)
  web_tags=(-tags lune_web)
fi

printf 'Building local Linux lune, lune-sandbox, and Engram %s...\n' "${engram_version}"
"${go_binary}" build -trimpath -ldflags="-s -w" -o "${output_directory}/lune-sandbox" github.com/afterlune/lune/app/extensions/sandbox/cmd/lune-sandbox
"${go_binary}" build -trimpath "${web_tags[@]}" -ldflags="-s -w" -o "${output_directory}/lune" ./app/cmd
build_engram "${output_directory}" '' ''

for architecture in amd64 arm64; do
	target_directory="${output_directory}/linux-${architecture}"
	mkdir -p "${target_directory}"
	printf 'Building Linux %s lune, lune-sandbox, and Engram %s...\n' "${architecture}" "${engram_version}"
	GOOS=linux GOARCH="${architecture}" CGO_ENABLED=0 "${go_binary}" build -trimpath -ldflags="-s -w" -o "${target_directory}/lune-sandbox" github.com/afterlune/lune/app/extensions/sandbox/cmd/lune-sandbox
	GOOS=linux GOARCH="${architecture}" CGO_ENABLED=0 "${go_binary}" build -trimpath "${web_tags[@]}" -ldflags="-s -w" -o "${target_directory}/lune" ./app/cmd
	build_engram "${target_directory}" linux "${architecture}"
done

printf 'Built local binaries in %s and Linux amd64/arm64 binaries under %s.\n' "${output_directory}" "${output_directory}"

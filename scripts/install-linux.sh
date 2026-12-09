#!/usr/bin/env bash
set -euo pipefail

if [[ "$(uname -s)" != "Linux" ]]; then
	printf 'This script must run on Linux.\n' >&2
	exit 1
fi

: "${HOME:?HOME is not set; cannot choose a per-user install directory.}"

script_directory="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
workspace_root="$(cd -- "${script_directory}/.." && pwd -P)"
source_directory="${workspace_root}/bin"
source_app="${source_directory}/lune"
source_helper="${source_directory}/lune-sandbox"

for source_path in "${source_app}" "${source_helper}"; do
	if [[ ! -f "${source_path}" ]]; then
		printf 'Missing build output: %s. Run scripts/build-linux.sh first.\n' "${source_path}" >&2
		exit 1
	fi
done

install_directory="${HOME}/.local/bin"
config_root="${XDG_CONFIG_HOME:-${HOME}/.config}"
legacy_config="${config_root}/lune"
config_directory="${HOME}/.lune"
config_path="${config_directory}/config.json"

install -d -m 0755 "${install_directory}"
install -m 0755 "${source_app}" "${install_directory}/lune"
install -m 0755 "${source_helper}" "${install_directory}/lune-sandbox"

# Install engram (persistent memory for AI coding agents via MCP).
engram_installed=false
go_binary="${GO:-${GOROOT:+${GOROOT}/bin/go}}"
if [[ -z "${go_binary}" ]]; then
	go_binary=go
fi
if [[ "${go_binary}" != */* ]]; then
	go_binary="$(command -v "${go_binary}" || true)"
fi

if [[ -n "${go_binary}" && -x "${go_binary}" ]]; then
	printf "Installing / updating engram via 'go install github.com/Gentleman-Programming/engram/v3/cmd/engram@latest'...\n"
	if GOWORK="${GOWORK:-off}" GOBIN="${install_directory}" "${go_binary}" install -trimpath github.com/Gentleman-Programming/engram/v3/cmd/engram@latest; then
		if [[ -x "${install_directory}/engram" ]]; then
			engram_installed=true
			printf 'Installed engram to %s\n' "${install_directory}"
		else
			printf 'Warning: Go install succeeded but engram was not found in %s.\n' "${install_directory}" >&2
		fi
	else
		printf 'Warning: Could not build/install engram; continuing without updating it.\n' >&2
	fi
else
	printf 'Warning: Go was not found; skipping optional engram installation.\n' >&2
fi

if [[ ! -e "${config_path}" && ! -L "${config_path}" ]]; then
	migrate_user_data=false
	for entry in "${legacy_config}"/{config.json,settings.db,logs,model-credentials} "${HOME}/.local/share/lune/web-host"; do
		if [[ -e "${entry}" || -L "${entry}" ]]; then
			migrate_user_data=true
			break
		fi
	done
	if [[ "${migrate_user_data}" == true ]]; then
		printf 'Existing Lune data found. Close Lune, then run lune migrate --user-data.\n'
	else
		install -d -m 0700 "${config_directory}"
		install -m 0600 "${workspace_root}/config.example.json" "${config_path}"
	fi
fi

if [[ "${engram_installed}" == true ]]; then
	printf 'Installed lune, lune-sandbox, and engram to %s\n' "${install_directory}"
else
	printf 'Installed lune and lune-sandbox to %s\n' "${install_directory}"
fi
printf 'User config: %s\n' "${config_path}"

case ":${PATH:-}:" in
	*":${install_directory}:"*) ;;
	*)
		printf '%s is not in PATH. Add the following to your shell startup file to run lune from any terminal:\n' "${install_directory}"
		if [[ "${SHELL:-}" == "fish" || "${SHELL:-}" == */fish ]]; then
			printf '  fish_add_path "$HOME/.local/bin"\n'
		else
			printf '  export PATH="$HOME/.local/bin:$PATH"\n'
		fi
		;;
esac

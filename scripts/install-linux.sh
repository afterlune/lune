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
binary_names=(lune lune-sandbox engram)

for binary_name in "${binary_names[@]}"; do
	source_path="${source_directory}/${binary_name}"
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

if [[ ! -e "${config_path}" && ! -L "${config_path}" ]]; then
	for legacy_entry in config.json settings.db logs model-credentials; do
		if [[ -e "${legacy_config}/${legacy_entry}" || -L "${legacy_config}/${legacy_entry}" ]]; then
			printf 'Legacy user data found at %s/%s; Lune now uses %s and legacy locations are not supported or migrated. Stop Lune, move %s to a private backup, then reinstall and reconfigure models. Sign in again. Sessions are not migrated.\n' "${legacy_config}" "${legacy_entry}" "${config_directory}" "${legacy_config}" >&2
			exit 1
		fi
	done
	if [[ -e "${HOME}/.local/share/lune/web-host" || -L "${HOME}/.local/share/lune/web-host" ]]; then
		printf 'Legacy web host data found at %s/.local/share/lune/web-host; Lune now uses %s and legacy locations are not supported or migrated. Stop Lune, move it to a private backup, then reinstall and reconfigure models. Sign in again. Sessions are not migrated.\n' "${HOME}" "${config_directory}" >&2
		exit 1
	fi
	install -d -m 0700 "${config_directory}"
	install -m 0600 "${workspace_root}/config.example.json" "${config_path}"
fi

install -d -m 0755 "${install_directory}"
for binary_name in "${binary_names[@]}"; do
	install -m 0755 "${source_directory}/${binary_name}" "${install_directory}/${binary_name}"
done
printf 'Installed lune, lune-sandbox, and engram to %s\n' "${install_directory}"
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

#!/bin/sh
set -eu

config_dir="${HOME}/.lune"
legacy_config_dir="${XDG_CONFIG_HOME:-${HOME}/.config}/lune"
if [ ! -e "$config_dir/config.json" ] && [ ! -L "$config_dir/config.json" ]; then
	for legacy_entry in config.json settings.db logs model-credentials; do
		if [ -e "$legacy_config_dir/$legacy_entry" ] || [ -L "$legacy_config_dir/$legacy_entry" ]; then
			printf 'Legacy user data found at %s/%s; Lune now uses %s and legacy locations are not supported or migrated.\n' "$legacy_config_dir" "$legacy_entry" "$config_dir" >&2
			exit 1
		fi
	done
fi
umask 077
mkdir -p "$config_dir"
if [ ! -e "$config_dir/config.json" ]; then
	cp /run/lune-runtime/config.json "$config_dir/config.json"
	chmod 600 "$config_dir/config.json"
fi

exec /usr/local/bin/lune-a2a-proxy

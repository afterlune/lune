#!/bin/sh
set -eu

config_dir="${HOME}/.lune"
legacy_config="${XDG_CONFIG_HOME:-$HOME/.config}/lune"
if [ ! -f "$config_dir/config.json" ]; then
	for entry in config.json settings.db logs model-credentials; do
		if [ -e "$legacy_config/$entry" ]; then
			printf '%s\n' 'Existing Lune data found. Stop the services and run lune migrate --user-data in the container with the same home volume.' >&2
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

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

: "${LUNE_WEB_TOKEN:?Set LUNE_WEB_TOKEN in lune/.env}"
web_host_dir="$config_dir/web-host"
mkdir -p "$web_host_dir"
printf '%s' "$LUNE_WEB_TOKEN" > "$web_host_dir/access.token"
openssl req -x509 -newkey rsa:2048 -nodes -days 3650 \
	-subj "/CN=lune-web" -addext "subjectAltName=DNS:lune-web" \
	-keyout "$web_host_dir/key.pem" -out "$web_host_dir/cert.pem" >/dev/null 2>&1

exec /usr/local/bin/lune-web web \
	--workspace /workspace \
	--shared-state \
	--listen 0.0.0.0:18094 \
	--no-open \
	--tls-cert "$web_host_dir/cert.pem" \
	--tls-key "$web_host_dir/key.pem" \
	--token-file "$web_host_dir/access.token"

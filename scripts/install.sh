#!/bin/sh

fail() {
    printf 'Lune installer: %s\n' "$*" >&2
    exit 1
}

update_profile() {
    profile=$1
    line=$2
    [ ! -f "$profile" ] || ! grep -Fqx "$line" "$profile" || return 0
    mkdir -p "${profile%/*}" && printf '\n%s\n' "$line" >> "$profile"
}

add_to_path() {
    case ":${PATH:-}:" in
        *":$bin:"*) return 0 ;;
    esac

    sh_line='case ":$PATH:" in *":$HOME/.local/bin:"*) ;; *) export PATH="$HOME/.local/bin:$PATH" ;; esac # Lune installer'
    case "${SHELL##*/}" in
        bash)
            login="$HOME/.profile"
            for candidate in "$HOME/.bash_profile" "$HOME/.bash_login"; do
                if [ -f "$candidate" ]; then
                    login=$candidate
                    break
                fi
            done
            update_profile "$HOME/.bashrc" "$sh_line" && update_profile "$login" "$sh_line"
            ;;
        zsh) update_profile "${ZDOTDIR:-$HOME}/.zshrc" "$sh_line" ;;
        fish)
            update_profile "${XDG_CONFIG_HOME:-$HOME/.config}/fish/conf.d/lune.fish" \
                'fish_add_path --path "$HOME/.local/bin" # Lune installer'
            ;;
        sh|dash|ksh|'') update_profile "$HOME/.profile" "$sh_line" ;;
        *) return 1 ;;
    esac
}

cleanup() {
    status=$?
    trap - 0 HUP INT TERM
    set +e
    if [ "$committed" = no ] && [ -n "$stage" ]; then
        for name in $changed; do
            if [ -e "$stage/previous-$name" ] || [ -L "$stage/previous-$name" ]; then
                mv -f "$stage/previous-$name" "$bin/$name" || keep_stage=yes
            else
                rm -f "$bin/$name" || keep_stage=yes
            fi
        done
    fi
    if [ "$keep_stage" = yes ]; then
        printf 'Lune installer: could not restore the previous install. Backups are in %s\n' "$stage" >&2
    elif [ -n "$stage" ]; then
        rm -rf "$stage"
    fi
    [ -z "$config_tmp" ] || rm -f "$config_tmp"
    rmdir "$lock"
    exit "$status"
}

main() {
    set -eu
    umask 077
    [ -n "${HOME:-}" ] || fail 'HOME is required.'
    SHELL=${SHELL:-}

    os=$(uname -s)
    machine=$(uname -m)
    case "$os" in
        Linux)
            platform=linux
            legacy_config="${XDG_CONFIG_HOME:-$HOME/.config}/lune"
            ;;
        Darwin)
            platform=darwin
            legacy_config="$HOME/Library/Application Support/lune"
            if [ "$(sysctl -in sysctl.proc_translated 2>/dev/null || :)" = 1 ]; then
                machine=arm64
            fi
            ;;
        *) fail "unsupported operating system: $os." ;;
    esac
    case "$machine" in
        x86_64|amd64) arch=amd64 ;;
        aarch64|arm64) arch=arm64 ;;
        *) fail "unsupported architecture: $machine." ;;
    esac
    target="$platform-$arch"
    releases=https://github.com/afterlune/lune/releases
    bin="$HOME/.local/bin"
    lock="$bin/.lune-install.lock"
    stage=
    config_tmp=
    changed=
    committed=no
    keep_stage=no

    mkdir -p "$bin" || fail "cannot create $bin."
    mkdir "$lock" 2>/dev/null || fail "cannot acquire $lock. Check for another installer."
    trap cleanup 0
    trap 'exit 1' HUP INT TERM
    stage=$(mktemp -d "$bin/.lune-install.XXXXXXXX") || fail 'cannot create a staging directory.'

    curl -fsSL --proto '=https' --proto-redir '=https' -o "$stage/SHA256SUMS" \
        "$releases/latest/download/SHA256SUMS" || fail 'could not download release checksums.'
    selection=$(awk -v target="$target" '
        $2 ~ ("^lune-v[0-9]+\\.[0-9]+\\.[0-9]+-" target "\\.tar\\.gz$") &&
        length($1) == 64 && $1 !~ /[^a-fA-F0-9]/ { print tolower($1), $2; count++ }
        END { if (count != 1) exit 1 }
    ' "$stage/SHA256SUMS") || fail "latest stable release has no unique verified package for $target. See https://github.com/afterlune/lune/releases"
    expected=${selection%% *}
    archive=${selection#* }
    version=${archive#lune-}
    version=${version%-"$target.tar.gz"}

    curl -fsSL --proto '=https' --proto-redir '=https' -o "$stage/$archive" \
        "$releases/download/$version/$archive" || fail "could not download $archive."
    if command -v sha256sum >/dev/null 2>&1; then
        actual=$(sha256sum < "$stage/$archive") || fail 'could not calculate SHA-256.'
    elif command -v shasum >/dev/null 2>&1; then
        actual=$(shasum -a 256 < "$stage/$archive") || fail 'could not calculate SHA-256.'
    else
        fail 'sha256sum or shasum is required.'
    fi
    [ "${actual%% *}" = "$expected" ] || fail "SHA-256 mismatch for $archive."

    tar -xzf "$stage/$archive" -C "$stage" || fail "could not extract $archive."
    files="$stage/${archive%.tar.gz}"
    layout="$files/user-data-layout"
    [ -f "$layout" ] && [ ! -L "$layout" ] && [ "$(cat "$layout")" = home-dot-lune ] || fail "unsupported user data layout in $archive."
    binaries='lune lune-sandbox engram'
    for name in $binaries config.example.json; do
        [ -f "$files/$name" ] && [ ! -L "$files/$name" ] || fail "missing regular file $name in $archive."
    done
    config="$HOME/.lune"
    for name in $binaries; do
        chmod 755 "$files/$name" || fail 'could not make the binaries executable.'
    done
    for name in $binaries; do
        [ ! -d "$bin/$name" ] || fail "$bin/$name is a directory."
        if [ -e "$bin/$name" ] || [ -L "$bin/$name" ]; then
            cp -pP "$bin/$name" "$stage/previous-$name" || fail "could not back up $bin/$name."
        fi
    done

    if [ -e "$config/config.json" ] || [ -L "$config/config.json" ]; then
        [ -f "$config/config.json" ] || fail "$config/config.json is not a file."
    else
        for legacy_entry in config.json settings.db logs model-credentials; do
            if [ -e "$legacy_config/$legacy_entry" ] || [ -L "$legacy_config/$legacy_entry" ]; then
                fail "legacy user data found at $legacy_config/$legacy_entry; Lune now uses $config and legacy locations are not supported or migrated. Stop Lune, move $legacy_config to a private backup, then reinstall and reconfigure models. Sign in again. Sessions are not migrated."
            fi
        done
        if [ -e "$HOME/.local/share/lune/web-host" ] || [ -L "$HOME/.local/share/lune/web-host" ]; then
            fail "legacy web host data found at $HOME/.local/share/lune/web-host; Lune now uses $config and legacy locations are not supported or migrated. Stop Lune, move it to a private backup, then reinstall and reconfigure models. Sign in again. Sessions are not migrated."
        fi
        mkdir -p "$config" || fail "cannot create $config."
        config_tmp=$(mktemp "$config/.lune-config.XXXXXXXX") || fail 'could not stage config.json.'
        cat "$files/config.example.json" > "$config_tmp" || fail 'could not copy the configuration.'
        ln "$config_tmp" "$config/config.json" || [ -f "$config/config.json" ] || fail 'could not create config.json.'
    fi

    for name in $binaries; do
        changed="$name $changed"
        mv -f "$files/$name" "$bin/$name" || fail "could not install $bin/$name."
    done
    committed=yes

    printf 'Installed Lune %s: %s/lune\nUser configuration: %s/config.json\n' "$version" "$bin" "$config"
    case ":${PATH:-}:" in
        *":$bin:"*) ;;
        *)
            if add_to_path; then
                printf 'Open a new terminal to run lune.\n'
            else
                printf 'Add %s to PATH, or run "%s/lune" directly.\n' "$bin" "$bin" >&2
            fi
            ;;
    esac
}

main "$@"

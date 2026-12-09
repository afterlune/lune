# Install and run Lune

[简体中文](quickstart.zh-CN.md) · [Documentation](README.md) · [Download](#download) · [Configure a model](#configure-a-model) · [Run a task](#run-a-task)

## Download

Download the Linux amd64, Linux arm64, or Windows amd64 archive from [Lune Releases](https://github.com/afterlune/lune/releases/latest) and check it against `SHA256SUMS`. Extract the archive and keep `lune` and `lune-sandbox` together. Both filenames end in `.exe` on Windows.

On macOS, [build both binaries from source](../CONTRIBUTING.md#build-and-verify). To try the core workflow without an API key, run the [approval recovery demo](../core/README.md#try-approval-recovery).

## Configure a model

Run the command for your system to copy the bundled `config.example.json` while preserving an existing config. On Linux and Windows, run it from the extracted directory. On macOS, run it from the repository root after building.

### Linux

```sh
config_dir="${XDG_CONFIG_HOME:-$HOME/.config}/lune"
mkdir -p "$config_dir"
[ -f "$config_dir/config.json" ] || cp config.example.json "$config_dir/config.json"
lune_bin="$PWD/lune"
```

### macOS

```sh
config_dir="$HOME/Library/Application Support/lune"
mkdir -p "$config_dir"
[ -f "$config_dir/config.json" ] || cp config.example.json "$config_dir/config.json"
lune_bin="$PWD/bin/lune"
```

### Windows

```powershell
$configDir = Join-Path $env:APPDATA 'lune'
$config = Join-Path $configDir 'config.json'
New-Item -ItemType Directory -Force $configDir | Out-Null
if (-not (Test-Path $config)) { Copy-Item config.example.json $config }
$luneBin = (Resolve-Path .\lune.exe).Path
```

Open `config.json`. Choose `models.defaultProfile`, look up that profile's `provider` in `models.profiles`, and fill in the matching entry under `models.providers`. Use `apiKeyEnv` to read credentials from an environment variable. See the [credential guide](maintenance.md#用户配置与凭证).

## Run a task

In the same terminal, change to your project directory and choose interactive mode or a single task:

### Linux and macOS

```sh
"$lune_bin"
"$lune_bin" "Summarize this project"
```

### Windows

```powershell
& $luneBin
& $luneBin 'Summarize this project'
```

The single-task command prints a reply. Sessions are stored in the project's `.lune/` directory. After adding the executable directory to PATH, you can run `lune` directly. See the [terminal guide](../TUI.md) for controls.

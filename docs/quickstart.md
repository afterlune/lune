# Install and run Lune

[简体中文](quickstart.zh-CN.md) · [Documentation](README.md) · [Install](#install) · [Configure a model](#configure-a-model) · [Run a task](#run-a-task)

## Install

**Linux and macOS**

```sh
curl -fsSL https://raw.githubusercontent.com/afterlune/lune/main/scripts/install.sh | sh
```

Open a new terminal after installation. The script installs into `~/.local/bin` and adds it to PATH for Bash, Zsh, and Fish when needed.

**Windows x64** (Windows PowerShell 5.1 or newer)

```powershell
& ([scriptblock]::Create((Invoke-WebRequest -UseBasicParsing 'https://raw.githubusercontent.com/afterlune/lune/main/scripts/install-release.ps1').Content))
```

You can run `lune` in the same PowerShell session after installation.

The installers download the latest stable release, check its SHA-256 checksum, and keep any existing `config.json`. Run the same command to update.

## Configure a model

Run `lune` to open the terminal. If you have no usable model yet, choose **Use ChatGPT plan** or **Connect OpenRouter**, authorize Lune in your browser, and pick a model. You can also open this screen later with `/login`.

ChatGPT needs an eligible plan and consent to use its allowance. OpenRouter charges your OpenRouter balance. `/model` changes the active model and `/logout` disconnects an account. Lune remembers connected accounts. On Linux and macOS, when the system keyring cannot save a new connection, Lune saves it in an owner-only file under the user configuration directory. The file is protected by filesystem permissions.

If you already use an API key, keep your existing `config.json`. For manual setup, look up `models.defaultProfile` in `models.profiles`, then fill in the matching provider under `models.providers`. Use `apiKeyEnv` to read the key from an environment variable. See the [credential guide](maintenance.md#user-configuration-and-credentials).

Browser login is available in the local terminal interface. Configure model keys separately in Web or desktop settings.

## Run a task

Open a terminal in your project and run `lune` to start a conversation or `lune "Summarize this project"` for a single reply. Sessions are saved in the project's `.lune/` directory. See the [terminal guide](../TUI.md).

## Manual installation

Choose your archive from [Lune Releases](https://github.com/afterlune/lune/releases/latest) and verify it against `SHA256SUMS`. Keep `lune` and `lune-sandbox` together after extraction. Both binaries end in `.exe` on Windows. Add their directory to PATH or run Lune by its full path.

The v0.1.1 release includes Linux x64/ARM64 and Windows x64 packages. For macOS, use a release with a macOS package or [build from source](../CONTRIBUTING.md#build-and-verify).

The installer creates the configuration on a fresh install and prints its path. If you install manually, copy the bundled `config.example.json` to that path. If the installer detects old data, exit Lune and run `lune migrate --user-data`.

| System | Configuration path |
| --- | --- |
| Linux / macOS | `~/.lune/config.json` |
| Windows | `%USERPROFILE%\.lune\config.json` |

## TUI activity words

Lune picks a new word every 5–15 seconds while working. To use your own words, add this top-level property to your user config.json and restart Lune. Use append to extend the built-in list or replace with a single word to keep it fixed. Empty lists fall back to the defaults.

```json
{
  "spinnerVerbs": {"mode": "replace", "verbs": ["Moonwalking", "正在炼丹", "🌙"]}
}
```

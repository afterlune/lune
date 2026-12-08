# Install and run Lune

[简体中文](quickstart.zh-CN.md) · [Documentation](README.md)

1. Download the archive for Linux amd64, Linux arm64, macOS amd64, macOS arm64, or Windows amd64 from [Lune Releases](https://github.com/afterlune/lune/releases). Check the archive against `SHA256SUMS`.
2. Extract the archive and keep `lune` and `lune-sandbox` together. On Windows these files end in `.exe`. Add their directory to your PATH or invoke `lune` by its path.
3. Configure a model, then run Lune from the project you want it to work in.

## Configure a model

Copy [config.example.json](../config.example.json) from the archive or repository to `${XDG_CONFIG_HOME:-~/.config}/lune/config.json` on Linux, `~/Library/Application Support/lune/config.json` on macOS, or `%APPDATA%\lune\config.json` on Windows. Select a profile under `models.defaultProfile` and fill in its provider settings. Use `apiKeyEnv` to reference an environment variable instead of placing an API key in the file. See the [configuration example](../core/config.example.json) for Core's configuration shape and the [credential guide](maintenance.md#用户配置与凭证) for local storage behavior.

## Run a first task

Open a terminal in your project and run:

```sh
lune
```

Try asking for a summary of the project. For a single response in the shell, run `lune "Summarize this project"`. Session data is saved in the project's `.lune` directory. See the [terminal guide](../TUI.md) for controls and the [Core runtime guide](../core/docs/runtime-guide.md) for approvals and execution behavior.

For a no-credentials example, run the [approval recovery demo](../core/README.md#try-approval-recovery) with the local mock model.

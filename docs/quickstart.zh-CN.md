# 安装 Lune 并运行第一个任务

[English](quickstart.md) · [文档索引](README.md)

1. 从 [Lune Releases](https://github.com/afterlune/lune/releases) 下载 Linux amd64、Linux arm64、macOS amd64、macOS arm64 或 Windows amd64 压缩包，并用 `SHA256SUMS` 核对。
2. 解压后将 `lune` 和 `lune-sandbox` 放在同一个目录。Windows 下文件名带 `.exe`。把该目录加入 PATH，或用完整路径执行。
3. 复制压缩包里的 [config.example.json](../config.example.json)。Linux 放在 `${XDG_CONFIG_HOME:-~/.config}/lune/config.json`，macOS 放在 `~/Library/Application Support/lune/config.json`，Windows 放在 `%APPDATA%\lune\config.json`。设置 `models.defaultProfile` 和对应 provider，可用 `apiKeyEnv` 引用环境变量中的密钥。
4. 在项目目录运行 `lune`，试着让它概述项目。也可单次运行 `lune "概述这个项目"`。会话保存在项目下的 `.lune`。

无密钥试用见 [审批恢复演示](../core/README_CN.md#体验审批恢复)。命令和控制方式见 [终端指南](../TUI.md)。

# 安装 Lune 并运行第一个任务

[English](quickstart.md) · [文档索引](README.md) · [安装](#安装) · [配置模型](#配置模型) · [运行任务](#运行任务)

## 安装

**Linux 和 macOS**

```sh
curl -fsSL https://raw.githubusercontent.com/afterlune/lune/main/scripts/install.sh | sh
```

安装完成后重新打开终端。脚本将程序放到 `~/.local/bin`，并按需为 Bash、Zsh、Fish 添加 PATH。

**Windows x64**（Windows PowerShell 5.1 或更新版本）

```powershell
& ([scriptblock]::Create((Invoke-WebRequest -UseBasicParsing 'https://raw.githubusercontent.com/afterlune/lune/main/scripts/install-release.ps1').Content))
```

安装完成后，可以在当前 PowerShell 窗口运行 `lune`。

脚本下载最新稳定版并校验 SHA-256，保留已有的 `config.json`。升级时再运行一次相同的命令。

## 配置模型

运行 `lune` 打开终端界面。还没有可用模型时，选择 **Use ChatGPT plan** 或 **Connect OpenRouter**，在浏览器里授权后回到终端选模型。之后也可随时用 `/login` 打开连接页面。

ChatGPT 需要可用的套餐，并由你授权使用额度。OpenRouter 使用你自己的账户余额。用 `/model` 切换模型，用 `/logout` 退出登录。Lune 会记住已连接的账号。在 Linux 和 macOS 上，如果系统凭据库无法保存新连接，Lune 会将授权保存到用户配置目录下、仅当前用户可读写的文件中，由文件权限保护。

已经在用 API Key 的用户可以继续使用原来的 `config.json`。手工配置时，在 `models.profiles` 中找到 `models.defaultProfile` 对应的模型，然后在 `models.providers` 里填写对应供应商的设置。可用 `apiKeyEnv` 从环境变量读取密钥。见[凭证配置](maintenance.zh-CN.md#用户配置与凭证)。

浏览器登录目前在本机终端界面可用。Web 和桌面继续在各自的设置里配置模型密钥。

## 运行任务

进入项目目录，运行 `lune` 开始对话，或运行 `lune "Summarize this project"` 直接得到一次回复。会话保存在项目的 `.lune/` 目录。见[终端操作指南](../TUI.md)。

## 手动安装

从 [Lune Releases](https://github.com/afterlune/lune/releases/latest) 选择压缩包，用 `SHA256SUMS` 校验。解压后保持 `lune` 和 `lune-sandbox` 在同一目录。Windows 下两个程序都带 `.exe`。将目录加入 PATH，或用完整路径运行 Lune。

v0.1.1 提供 Linux x64/ARM64 和 Windows x64 安装包。macOS 用户可选择含 macOS 包的版本，或[从源码构建](../CONTRIBUTING.md#build-and-verify)。

首次通过脚本安装时，安装器会创建 `config.json` 并打印路径。手动安装时，把随包的 `config.example.json` 复制到下列位置。如果安装器检测到旧数据，退出 Lune 后运行 `lune migrate --user-data`。

| 系统 | 配置文件路径 |
| --- | --- |
| Linux / macOS | `~/.lune/config.json` |
| Windows | `%USERPROFILE%\.lune\config.json` |

## TUI 动态状态词

任务运行时每隔 5～15 秒随机换词。将下面的字段加入用户 config.json 顶层，重启 Lune 生效。replace 替换内置词库，append 追加词汇。只想固定显示一个词时，用 replace 并只填一个词。空列表回退到内置词库。

```json
{
  "spinnerVerbs": {"mode": "replace", "verbs": ["Moonwalking", "正在炼丹", "🌙"]}
}
```

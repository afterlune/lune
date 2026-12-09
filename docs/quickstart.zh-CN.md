# 安装 Lune 并运行第一个任务

[English](quickstart.md) · [文档索引](README.md) · [下载](#下载) · [配置模型](#配置模型) · [运行任务](#运行任务)

## 下载

从 [Lune Releases](https://github.com/afterlune/lune/releases/latest) 下载 Linux amd64、Linux arm64 或 Windows amd64 压缩包，用 `SHA256SUMS` 核对。解压后保持 `lune` 和 `lune-sandbox` 在同一目录。Windows 下载包中两个文件都带 `.exe`。

macOS 用户可以[从源码构建两个程序](../CONTRIBUTING.md#build-and-verify)。想先试核心流程，可以运行[无需 API Key 的审批恢复演示](../core/README_CN.md#体验审批恢复)。

## 配置模型

运行对应平台的命令，首次复制随包的 `config.example.json`。已有配置会保留。Linux 和 Windows 用户在解压目录运行，macOS 用户从源码构建后在仓库根目录运行。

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

打开刚才的 `config.json`。先选 `models.defaultProfile`，在 `models.profiles` 找到该档案对应的 `provider`，再填好 `models.providers` 中的供应商配置和密钥。可以用 `apiKeyEnv` 引用环境变量。见[凭证配置](maintenance.md#用户配置与凭证)。

## 运行任务

在同一个终端切换到你的项目目录，任选交互或单次执行：

### Linux 和 macOS

```sh
"$lune_bin"
"$lune_bin" "Summarize this project"
```

### Windows

```powershell
& $luneBin
& $luneBin 'Summarize this project'
```

单次执行应打印任务结果。项目会话保存在 `.lune/`。将程序目录加入 PATH 后，可直接运行 `lune`。见[终端操作指南](../TUI.md)。

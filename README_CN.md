# Lune

[English](README.md)

Lune 是可在终端运行的 Agent，提供交互式 TUI、行式 CLI、Web 工作台及 A2A 服务。任务可以暂停等待审批，在进程重启后继续执行。

- **使用 Lune** · 从 [Releases](https://github.com/afterlune/lune/releases/latest) 下载对应系统和架构的压缩包，将 `lune` 和 `lune-sandbox` 一起解压。复制 [示例配置](config.example.json)，填入模型配置，然后在项目目录运行 `lune`。配置位置见[用户配置与凭证](docs/maintenance.md#用户配置与凭证)。
- **嵌入 Core** · 运行 `go get github.com/afterlune/lune/core@latest`。从 [Core 快速上手](core/README.md) 查看 Go API、独立运行时和无需密钥的审批恢复演示。

## 前端与数据位置

| 前端 | 入口 | 会话数据 | 配置来源 |
| --- | --- | --- | --- |
| TUI（Bubble Tea v2） | `cmd/main.go`，默认在交互终端启动 | 项目内 `.lune/` | `%APPDATA%\lune\config.json` |
| 行式 CLI | `cmd/main.go`，`--cli` 或非 TTY 环境 | 项目内 `.lune/` | 同上 |
| A2A 服务端 | `cmd/main.go`，`--a2a-listen <addr>` | 项目内 `.lune/` | 同上 |

工作区外目录读取、命令执行与 Web 工具的授权规则见 [`AGENTS.md`](AGENTS.md)。本地外观与已授权宿主工具链设置保存在 `%APPDATA%\lune\settings.db`（Linux 为 `${XDG_CONFIG_HOME:-~/.config}/lune/settings.db`）。

## 快速开始

需要 Go 1.27.4。

```powershell
# 生成 bin/lune.exe 与 bin/lune-sandbox.exe
$env:GOWORK = 'off'
./scripts/build.ps1
./scripts/install.ps1      # 安装到 %LOCALAPPDATA%\Programs\lune\bin 并加入 PATH
```

```bash
# Linux：本机构建 + amd64/arm64 交叉构建，产物在 bin/ 与 bin/linux-<arch>/
./scripts/build-linux.sh
./scripts/install-linux.sh  # 安装到 ~/.local/bin；配置写入 XDG_CONFIG_HOME 或 ~/.config/lune
```

无桌面服务器可在 provider 中设置 `"apiKeyEnv": "LUNE_DEEPSEEK_API_KEY"`，由启动环境提供密钥；配置文件只保存变量名，无需 Secret Service。配置与启动示例见[用户配置与凭证](docs/maintenance.md#用户配置与凭证)。

所有会产出仓库二进制文件的 Go 构建都必须传入 `-trimpath`，脚本、文档与测试辅助代码保持一致。

## 验证

```powershell
$env:GOWORK = 'off'
go vet -unsafeptr=false ./...
go test -trimpath ./...
```

CI 分别运行应用、Core 和适配器测试，完整命令见 [`docs/maintenance.md`](docs/maintenance.md)。

## 部署

见 [A2A 与容器部署](docs/a2a.md)。

## 文档

- [`TUI.md`](TUI.md)：TUI 界面、快捷键与交互规范
- [`docs/tui-core.md`](docs/tui-core.md)：TUI 与 Core 的边界、状态所有权
- [`docs/desktop-web.md`](docs/desktop-web.md)：Web 与 Electron 前端、Core 连接与打包
- [`docs/maintenance.md`](docs/maintenance.md)：依赖更新、验证命令、生成文件与发布
- [`docs/a2a.md`](docs/a2a.md)：A2A 权限、认证、任务生命周期与交互合同
- [`docs/mcp.md`](docs/mcp.md)：外部 MCP 服务器配置
- [`AGENTS.md`](AGENTS.md)：设计准则、权限档位与仓库约定

## 非目标

不实现 skill（技能）机制：没有 `/skill` 命令、没有 skill 加载器、没有 `skills/*.md` 目录约定。能力扩展走既有的工具注册表与工具分类（`select_tool_category`），Plan 模式通过工具元数据把可见工具集裁剪为只读工具。

旧执行存储升级前请停止所有实例，运行 `lune migrate --state-dir <状态目录>`。升级保留历史、设置和已记录用量，备份后作废旧未完成任务；操作说明见[工程维护指南](docs/maintenance.md#执行存储升级)。

## 开源协议

本项目采用 [Apache-2.0 许可证](LICENSE)。

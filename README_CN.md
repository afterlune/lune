# Lune

[English](README.md) · [文档](docs/README.md) · [下载](https://github.com/afterlune/lune/releases/latest) · [嵌入 Core](#嵌入-lune-core)

**支持持久会话的终端 Agent，也提供可独立嵌入的 Go 运行时。**

在项目里启动 Lune，可以查看文件、制定计划并执行获批的操作。任务停在已持久化的审批时，可以退出进程，重启后继续同一个任务。除了终端界面和命令行，也可以从浏览器、桌面客户端或其他 Agent 接入运行时。

![Core 演示：重启后找回同一条审批，工具只执行一次](core/docs/approval-restart.gif)

演示中，第一个进程提交任务，在等待审批时退出。第二个进程批准原请求，工具随后执行一次。[无需 API Key 复现演示](core/README_CN.md#体验审批恢复)。

## 安装并运行 Lune

1. [下载发布包](https://github.com/afterlune/lune/releases/latest)，选择 Linux amd64、Linux arm64、macOS amd64、macOS arm64 或 Windows amd64。用 `SHA256SUMS` 核对压缩包。
2. 解压后把 `lune` 和 `lune-sandbox` 放在同一个目录。Windows 下两个文件都带 `.exe`。把该目录加到 PATH，或用完整路径运行。
3. 将随包的 [`config.example.json`](config.example.json) 复制到用户配置目录并命名为 `config.json`：

   | 平台 | 配置路径 |
   | --- | --- |
   | Linux | `$XDG_CONFIG_HOME/lune/config.json`，未设置时为 `~/.config/lune/config.json` |
   | macOS | `~/Library/Application Support/lune/config.json` |
   | Windows | `%APPDATA%\lune\config.json` |

4. 为 `models.defaultProfile` 选中的模型填写供应商配置。Lune 用户配置支持用 `apiKeyEnv` 从环境变量读取密钥。参见[模型配置](docs/quickstart.zh-CN.md)。

在项目目录任选一条运行：

```sh
lune
lune "Summarize this project"
```

第一条打开交互界面，第二条执行一次任务并打印结果。项目会话保存于 `.lune/`，可用 `--session <id>` 继续指定会话。快捷键和控制方式见[终端指南](TUI.md)。

## 可以用 Lune 做什么

| 能力 | 使用场景 | 参考 |
| --- | --- | --- |
| 持久会话与审批 | 重新打开等待工具审批的会话，选择仅允许本次、允许本会话或拒绝。 | [会话运行时](core/docs/runtime-guide.zh-CN.md#存储与会话运行时) · [审批决策](core/docs/runtime-guide.zh-CN.md#审批决策与会话授权记忆) |
| 排队、提问与目标 | Core 宿主可以排队后续任务、引导正在运行的任务、收集结构化答复，或设定有 Token 预算的持久目标。 | [队列控制](core/docs/runtime-guide.zh-CN.md#轮次提交模式与队列精细控制) · [提问](core/docs/runtime-guide.zh-CN.md#澄清问题与审批流) · [目标](core/docs/runtime-guide.zh-CN.md#持久化跨轮次目标-goal) |
| 规划、权限与沙箱 | 在 Plan 模式用只读工具调查。权限档位控制工作区访问和审批，沙箱约束本地命令。 | [Plan 模式](core/docs/runtime-guide.zh-CN.md#plan-模式与执行阻断) · [权限](core/docs/runtime-guide.zh-CN.md#权限控制显式审批与工具链) · [沙箱](core/docs/runtime-guide.zh-CN.md#长命令执行与沙箱机制) |
| MCP 工具与覆盖 | 连接 stdio 或 HTTP MCP 服务。受支持的内置工具被覆盖后，服务不可用时 Core 会恢复内置实现并报告变化。 | [Lune MCP](docs/mcp.md) · [覆盖和回退](core/docs/runtime-guide.zh-CN.md#覆盖内置执行工具) |
| 可注册的模型与工具 | 默认提供 Responses、Anthropic Messages 和 Gemini 适配器。Go 宿主可以注册自己的模型提供方、协议适配器或工具。 | [宿主注册](core/README_CN.md#由宿主装配运行时) · [内置工具](core/docs/runtime-guide.zh-CN.md#内置工具完整参考) |

## 嵌入 Lune Core

Core 是独立发布的 Go 模块。使用 Go 1.27.4 或更高版本，先创建宿主模块：

```sh
mkdir lune-host
cd lune-host
go mod init example.com/lune-host
go get github.com/afterlune/lune/core@latest
```

在该目录准备一份 [Core `config.json`](core/config.example.json)，配置可用的模型和供应商。将代码保存为 `main.go`，运行 `go run .`。示例会创建会话、运行一个只读任务，然后打印原始模型响应。

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/afterlune/lune/core"
)

func main() {
	ctx := context.Background()
	client, err := core.New(core.Config{Workspace: "."})
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close(ctx)
	if err := client.SetPermissionMode(core.PermissionReadOnly); err != nil {
		log.Fatal(err)
	}

	session, err := client.CreateSession(ctx, nil)
	if err != nil {
		log.Fatal(err)
	}
	input, err := core.NewTaskInput("Summarize this project.")
	if err != nil {
		log.Fatal(err)
	}
	result, err := client.RunTask(ctx, core.TaskRequest{
		SessionID: session.ID, Input: input,
	})
	if err != nil {
		log.Fatal(err)
	}
	if result.Status != core.TaskCompleted {
		log.Fatalf("task ended with status %s", result.Status)
	}
	fmt.Println(string(result.Response))
}
```

异步轮次、事件重放、自定义工具和模型注册见 [Core 快速上手](core/README_CN.md)与[运行时指南](core/docs/runtime-guide.zh-CN.md)。

Core 默认用本地 SQLite。Go 宿主可以按需安装 [PostgreSQL](core/adapters/postgres) 以共享会话、检查点和租约，或安装 [Redis](core/adapters/redis) 传递跨实例事件和控制信号。各适配器的职责见[分布式运行时指南](core/docs/architecture-distributed-takeover.md)。

```sh
go get github.com/afterlune/lune/core/adapters/postgres@latest
go get github.com/afterlune/lune/core/adapters/redis@latest
```

## 运行方式

| 入口 | 适用场景 |
| --- | --- |
| [终端界面与 CLI](TUI.md) | 在本地项目中交互，或从 shell 执行一次任务。 |
| [Web 与 Electron](docs/desktop-web.md) | 使用浏览器工作台或桌面端。指南说明怎样构建 Web 界面并连接 Core。 |
| [A2A 服务](docs/a2a.md) | 其他 Agent 或服务通过 A2A 提交任务并跟踪状态。 |
| [Runtime Protocol](core/docs/runtime-protocol-v1.md) | 用其他语言直接控制运行时，通过本地 stdio 或远程 WebSocket 连接。 |

## 构建与贡献

Linux 使用 `./scripts/build-linux.sh`，Windows 使用 `./scripts/build.ps1`，macOS 可直接用 `go build -trimpath` 构建 `./cmd` 和 `github.com/afterlune/lune/core/cmd/lune-sandbox`。开发和验证见[贡献指南](CONTRIBUTING.md)，完整参考见[文档索引](docs/README.md)，也可以直接[提交问题](https://github.com/afterlune/lune/issues/new/choose)。

Lune 使用 [Apache 2.0 许可证](LICENSE)。

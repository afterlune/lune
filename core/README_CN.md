# Lune Core

[English](README.md) · [Lune 首页](../README_CN.md) · [运行时指南](docs/runtime-guide.zh-CN.md)

[运行审批恢复演示](#体验审批恢复) · [在 Go 中嵌入 Core](docs/host-integration.zh-CN.md) · [文档索引](../docs/README.md)

**可嵌入的 Agent 运行时。任务可以暂停等待人工审批，并在进程重启后继续执行。**

可以在 Go 进程内嵌入 Core，也可以从其他语言通过 [stdio 或 WebSocket](docs/runtime-protocol-v1.md) 接入。模型和工具可以自行注册，也可以使用默认模型适配器和 MCP 集成。[Lune](../README_CN.md) 的终端和 A2A 服务使用这个运行时。

## 体验审批恢复

需要 Go 1.27.4 或更高版本和 POSIX shell。示例使用固定输出的模拟模型、本地 SQLite 和一个返回固定文本的工具。无需 API Key、Docker 或运行中的服务。Go 首次构建时可能下载依赖。

```sh
git clone https://github.com/afterlune/lune.git
cd lune/core
demo_dir=$(mktemp -d)
go run ./examples/approval-restart start "$demo_dir"
go run ./examples/approval-restart resume "$demo_dir"
```

第一个进程在等待审批时退出。第二个进程读出同一条审批请求，批准一次，然后等待原任务完成。

```text
Waiting for approval c4
Tool calls: 0
Recovered approval c4
Tool calls: 1
Task: completed
```

![终端演示：重启后恢复审批](docs/approval-restart.gif)

下一步可以[接入真实模型](#快速上手)或[注册自己的工具](#由宿主装配运行时)。架构见[设计准则](DESIGN_PRINCIPLES.md)。

## 安装

```sh
go get github.com/afterlune/lune/core@latest
```

## 由宿主装配运行时

通过 `core.New` 创建运行时，即可使用默认工具、MCP 管理器以及 Responses、Anthropic Messages 和 Gemini 适配器。模型配置从 `config.json` 读取，也可通过 `core.Config` 提供。Responses 和 Anthropic 需要显式填写 `baseURL`。Gemini 使用 `gemini-native` 协议，需要 API Key，默认连接 Google 的 `v1beta` 端点。

通过 `Config.ProtocolAdapters` 和 `Config.Tools` 在启动时按名称添加或覆盖默认项。`Config.ModelProviders` 中直接传入的 Provider 对同名配置优先，也可通过 `model.ProtocolCapabilityProvider` 声明可选能力。通过 `Config.MCPFactory` 提供自定义管理器，由 Core 负责重载和关闭。宿主也可用 `Core.ReplaceToolGroup` 发布或撤销某个来源的工具，并在打开或恢复相关会话前完成注册。

## 快速上手

```go
package main

import (
	"context"
	"encoding/json"
	"log"

	core "github.com/afterlune/lune/core"
)

func main() {
	ctx := context.Background()
	// Core 默认从工作区根目录读取 config.json；也可通过 core.Config 传入编程式配置
	client, err := core.New(core.Config{Workspace: "."})
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close(context.Background())

	session, found, err := client.LatestSession(ctx)
	if err != nil {
		log.Fatal(err)
	}
	if !found {
		session, err = client.CreateSession(ctx, json.RawMessage("null"))
		if err != nil {
			log.Fatal(err)
		}
	}

	input, err := core.NewTaskInput("审查当前工作区代码。")
	if err != nil {
		log.Fatal(err)
	}
	_, err = client.RunTask(ctx, core.TaskRequest{SessionID: session.ID, Input: input})
	if err != nil {
		log.Fatal(err)
	}
}
```

工作区提供 `config.json` 来配置模型凭据、运行时参数及外部服务。模型提供商与 Profile 位于 `models`；执行默认参数位于 `runtime`；多模态附件限制位于 `attachments`；外部 MCP 服务位于 `mcpServers`：

```json
{
  "models": {
    "providers": {
      "deepseek": {
        "protocol": "responses",
        "baseURL": "https://api.deepseek.com",
        "apiKey": "your-api-key",
        "serverCompaction": true
      },
      "primary": {
        "protocol": "responses",
        "baseURL": "https://api.example.com",
        "apiKey": "your-api-key",
        "serverCompaction": true
      },
      "anthropic": {
        "protocol": "anthropic-messages",
        "baseURL": "https://api.anthropic.com",
        "apiKey": "your-api-key"
      }
    },
    "profiles": {
      "main": {
        "provider": "primary",
        "model": "model-id",
        "displayName": "主模型",
        "contextWindow": 1000000,
        "maxOutputTokens": 8192,
        "supportsInputAudio": false
      }
    },
    "defaultProfile": "main"
  },
  "runtime": {
    "contextWindow": 0,
    "maxParallelAgents": 4,
    "maxTeamChildrenPerAgent": 4,
    "maxTeamDepth": 2,
    "autoCompact": true,
    "autoCompactThreshold": 0.8,
    "reserveOutputTokens": 0
  },
  "attachments": {
    "maxFiles": 5,
    "maxFileBytes": 10485760,
    "maxTotalBytes": 20971520
  },
  "mcpServers": {
    "local-tools": {
      "transport": "stdio",
      "command": "tool-binary",
      "args": ["--mode", "server"],
      "env": {
        "SERVER_TOKEN": "secret-value"
      }
    },
    "remote-tools": {
      "transport": "streamable-http",
      "url": "https://mcp.example.com/api",
      "clientMetadataURL": "https://example.com/oauth/client.json"
    }
  }
}
```

此分组配置结构为强制规范。旧版平铺配置已被拒绝，详见附带的 `config.example.json`。只有注册的适配器声明支持时，Provider 才能配置 `"serverCompaction": true` 启用服务端会话上下文压缩。

运行时行为见[英文正式参考](docs/runtime-guide.md)及[中文运行时指南](docs/runtime-guide.zh-CN.md)。

## 开源协议

本项目采用 [Apache 2.0 许可证](LICENSE)。

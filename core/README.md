# Lune Core

[简体中文](README_CN.md) · [Lune project](../README.md) · [Runtime guide](docs/runtime-guide.md)

[Run the recovery demo](#try-approval-recovery) · [Embed Core in Go](docs/host-integration.md) · [Documentation](../docs/README.md)

**An embeddable agent runtime that can pause for human approval and resume after a process restart.**

Embed Lune Core in a Go application or connect from another language over [stdio or WebSocket](docs/runtime-protocol-v1.md). Bring your own model provider and tools, or use the included model adapters and MCP integration. [Lune](../README.md) uses it for its terminal and A2A front ends.

## Try approval recovery

Use Go 1.27.4 or later and a POSIX shell. The example uses a deterministic mock model, a local SQLite state directory, and a tool that returns a fixed string. It needs no API key, Docker, or running service. The first Go build may download dependencies.

```sh
git clone https://github.com/afterlune/lune.git
cd lune/core
demo_dir=$(mktemp -d)
go run ./examples/approval-restart start "$demo_dir"
go run ./examples/approval-restart resume "$demo_dir"
```

The first command exits with the approval pending. The second process loads that same approval, grants it once, then waits for the original task to complete.

```text
Waiting for approval c4
Tool calls: 0
Recovered approval c4
Tool calls: 1
Task: completed
```

![Terminal replay of approval recovery](docs/approval-restart.gif)

Next, [connect a real model](#quick-start) or [register your own tool](docs/runtime-guide.md#host-managed-runtime). See the [design principles](DESIGN_PRINCIPLES.md) for the architecture.

## Install

```sh
go get github.com/afterlune/lune/core@latest
```

## Quick start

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
	// Core loads config.json from the workspace by default, or accepts
	// programmatic model/project settings via core.Config.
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

	input, err := core.NewTaskInput("Review this workspace.")
	if err != nil {
		log.Fatal(err)
	}
	_, err = client.RunTask(ctx, core.TaskRequest{SessionID: session.ID, Input: input})
	if err != nil {
		log.Fatal(err)
	}
}
```

The workspace supplies `config.json` for model profiles, project runtime settings, and tool configurations. Provider credentials and model profiles live under `models`; execution defaults live under `runtime`; attachment limits live under `attachments`; external tool servers live under `mcpServers`:

`apiKey` is optional for compatible endpoints that do not require authentication; Core omits the authentication header when it is empty.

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
        "displayName": "Primary Model",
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

This grouped shape is required. Core rejects the previous flat config format and points to `config.example.json`; update existing files before upgrading. A provider may enable `serverCompaction: true` only when its registered adapter declares that capability.

For host registration, storage, approvals, MCP, and session behavior, see the [Core runtime guide](docs/runtime-guide.md). For non-Go clients, see [Runtime Protocol v1](docs/runtime-protocol-v1.md).

## License

This project is licensed under the [Apache License 2.0](LICENSE).

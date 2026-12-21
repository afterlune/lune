# Lune Core

[Lune project](../README.md) · [Contributor guidance](../AGENTS.md) · [Runtime Protocol v1](docs/runtime-protocol-v1.md)

> **Security change for all hosts.** Built-in readers can access files readable by the current OS user, including SSH keys and OAuth tokens. Read-only mode prevents writes but cannot keep secrets out of model requests. This applies to interactive, unattended, remote and embedded use. Run untrusted workloads under a dedicated OS account or container with only the required files.

[Run the recovery demo](#try-approval-recovery) · [Embed Core in Go](#quick-start) · [Examples](examples/)

**An embeddable microkernel agent runtime built on `luneGraph` that can pause for human approval and resume after a restart.**

`core` depends only on `github.com/afterlune/luneGraph` and the Go standard library, running a two-node execution loop (`model_request` ↔ `execute_tool`) with durable continuations (`tool_approval`, `model_recovery`, `external_wait`, `token_budget`), persist-first at-most-once tool execution, and extension slots/hooks. Model protocol adapters (`adapters/model`), persistent stores (`adapters/storage/{sqlite,postgres,redis}`), coding/sandbox/MCP/workflow/team extensions (`ext/*`), and the full coding runtime (`preset/coding`) live in separate workspace modules.

Embed Lune Core in a Go application or connect from another language over [stdio or WebSocket](docs/runtime-protocol-v1.md). [Lune](../README.md) uses it for its terminal, Web, desktop, and A2A front ends.

## Try approval recovery

Use Go 1.27.5 or later. The example uses a deterministic mock model, the zero-dependency in-memory storage adapters (`core/storage/memory`), and a tool that returns a fixed string. It needs no API key, SQLite, Docker, or running service.

```sh
git clone https://github.com/afterlune/lune.git
cd lune/core
go run ./examples/approval-restart
```

The first Core instance pauses with the approval pending and shuts down. The second instance recovers that same approval from the shared store, grants it once, and waits for the original task to complete.

```text
Waiting for approval c4
Tool calls: 0
Recovered approval c4
Tool calls: 1
Task: completed
```

![Terminal replay of approval recovery](docs/approval-restart.gif)

Next, [connect a real model](#quick-start) or [register your own tool](examples/host-integration). See the [design principles](../AGENTS.md) for the architecture.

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
	"os"

	core "github.com/afterlune/lune/core"
)

func main() {
	ctx := context.Background()
	// The host owns configuration discovery. Core never reads workspace files.
	data, err := os.ReadFile("config.json")
	if err != nil {
		log.Fatal(err)
	}
	project := core.DefaultProjectConfig()
	if err := json.Unmarshal(data, &project); err != nil {
		log.Fatal(err)
	}
	client, err := core.New(core.Config{Workspace: ".", ProjectConfig: &project})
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

The host supplies `ProjectConfig` for model profiles, project runtime settings, and extension configurations. Provider credentials and model profiles live under `models`; kernel execution defaults live under `runtime`; attachment limits live under `attachments`; extension-owned settings live under `extensions` (for example `extensions.mcp`, `extensions.coding`, and `extensions.team`, decoded and validated by the corresponding extensions or `preset/coding`). `apiKey` is optional for compatible endpoints that do not require authentication; Core omits the authentication header when it is empty.

```json
{
  "models": {
    "providers": {
      "primary": {
        "protocol": "responses",
        "baseURL": "https://api.example.com",
        "apiKey": "your-api-key"
      }
    },
    "profiles": {
      "main": {
        "provider": "primary",
        "model": "model-id",
        "displayName": "Primary Model",
        "contextWindow": 1000000,
        "maxOutputTokens": 8192
      }
    },
    "defaultProfile": "main"
  }
}
```

This grouped shape is required. Core rejects the previous flat config format and unknown fields; extension settings belong under `extensions`. The complete reference, including `runtime`, `attachments`, `extensions`, and per-provider options, lives in [config.example.json](config.example.json); a provider may enable `serverCompaction: true` only when its registered adapter declares that capability.

For host registration, storage, approvals, MCP, and session behavior, see the [Go package documentation](https://pkg.go.dev/github.com/afterlune/lune/core) and [examples](examples/). For non-Go clients, see [Runtime Protocol v1](docs/runtime-protocol-v1.md).

## License

This project is licensed under the [Apache License 2.0](LICENSE).

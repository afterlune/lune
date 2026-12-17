# Lune Core

[Lune project](../README.md) · [Contributor guidance](../AGENTS.md) · [Runtime Protocol v1](docs/runtime-protocol-v1.md)

> **Security change for all hosts.** Built-in readers can access files readable by the current OS user, including SSH keys and OAuth tokens. Read-only mode prevents writes but cannot keep secrets out of model requests. This applies to interactive, unattended, remote and embedded use. Run untrusted workloads under a dedicated OS account or container with only the required files.

[Run the recovery demo](#try-approval-recovery) · [Embed Core in Go](#quick-start) · [Examples](examples/)

**An embeddable agent runtime that can pause for human approval and resume after a process restart.**

Embed Lune Core in a Go application or connect from another language over [stdio or WebSocket](docs/runtime-protocol-v1.md). Bring your own model provider and tools, or use the included model adapters and MCP integration. [Lune](../README.md) uses it for its terminal and A2A front ends.

## Try approval recovery

Use Go 1.27.5 or later and a POSIX shell. The example uses a deterministic mock model, a local SQLite state directory, and a tool that returns a fixed string. It needs no API key, Docker, or running service. The first Go build may download dependencies.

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

The workspace supplies `config.json` for model profiles, project runtime settings, and tool configurations. Provider credentials and model profiles live under `models`; execution defaults live under `runtime`; attachment limits live under `attachments`; external tool servers live under `mcpServers`. `apiKey` is optional for compatible endpoints that do not require authentication; Core omits the authentication header when it is empty.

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

This grouped shape is required. Core rejects the previous flat config format. The complete reference, including `runtime`, `attachments`, `mcpServers`, and per-provider options, lives in [config.example.json](config.example.json); a provider may enable `serverCompaction: true` only when its registered adapter declares that capability.

For host registration, storage, approvals, MCP, and session behavior, see the [Go package documentation](https://pkg.go.dev/github.com/afterlune/lune/core) and [examples](examples/). For non-Go clients, see [Runtime Protocol v1](docs/runtime-protocol-v1.md).

## License

This project is licensed under the [Apache License 2.0](LICENSE).

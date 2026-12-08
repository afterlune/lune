# Lune

[简体中文](README_CN.md) · [Documentation](docs/README.md) · [Download](https://github.com/afterlune/lune/releases/latest) · [Embed Core](#embed-lune-core)

**A terminal agent with durable sessions and an embeddable Go runtime.**

Run Lune in a project to inspect files, plan changes, and execute approved work. When a task pauses at a persisted approval, you can exit, restart, and continue the same task. Use the terminal UI or CLI, or connect a browser, desktop client, or another agent to the runtime.

![Core demo showing the same approval recovered after restart and a tool running once](core/docs/approval-restart.gif)

The demo starts a task and exits with an approval pending. A second process finds the same approval and grants it once. The tool runs once after approval. [Run the demo without an API key](core/README.md#try-approval-recovery).

## Install and run Lune

1. [Download a release](https://github.com/afterlune/lune/releases/latest) for Linux amd64, Linux arm64, macOS amd64, macOS arm64, or Windows amd64. Check the archive against `SHA256SUMS`.
2. Extract it and keep `lune` and `lune-sandbox` together. On Windows both end in `.exe`. Add the directory to your PATH or invoke the executable by its path.
3. Copy the included [`config.example.json`](config.example.json) to your user configuration directory as `config.json`:

   | Platform | Configuration path |
   | --- | --- |
   | Linux | `$XDG_CONFIG_HOME/lune/config.json`, or `~/.config/lune/config.json` when unset |
   | macOS | `~/Library/Application Support/lune/config.json` |
   | Windows | `%APPDATA%\lune\config.json` |

4. Fill in the provider settings for the profile selected by `models.defaultProfile`. Use `apiKeyEnv` in the Lune user config to read the key from an environment variable. See [model configuration](docs/quickstart.md#configure-a-model).

Run either command from the project directory:

```sh
lune
lune "Summarize this project"
```

The first opens Lune in your terminal. The second runs one task and prints its response. Session data lives in the project's `.lune/`. Use `--session <id>` to continue a specific session. See the [terminal guide](TUI.md) for controls.

## What you can do

| Capability | What it looks like | Details |
| --- | --- | --- |
| Durable sessions and approvals | Reopen a session waiting on a tool request and allow it once, allow it for that session, or deny it. | [Session runtime](core/docs/runtime-guide.md#storage-and-session-runtime) · [Approval decisions](core/docs/runtime-guide.md#explicit-approval-decisions-and-session-memory) |
| Queued turns, questions, and goals | A Core host can queue follow-up work, steer a running turn, collect structured answers, or set a persistent goal with a token budget. | [Queue control](core/docs/runtime-guide.md#submission-modes-and-queue-control) · [Questions](core/docs/runtime-guide.md#clarifications-and-user-questions) · [Goals](core/docs/runtime-guide.md#persistent-cross-turn-goals) |
| Planning, permissions, and sandboxing | Use Plan mode to investigate with read-only tools. Permission modes control workspace access and approvals. The sandbox constrains local commands. | [Plan mode](core/docs/runtime-guide.md#plan-mode-and-plan-implementation) · [Permissions](core/docs/runtime-guide.md#tool-permissions-approvals-and-toolchains) · [Sandbox](core/docs/runtime-guide.md#long-running-commands-and-sandbox) |
| MCP tools and overrides | Connect a stdio or HTTP MCP server. For supported overrides, Core restores the built-in tool if the server becomes unavailable and reports the change. | [MCP in Lune](docs/mcp.md) · [Overrides and fallback](core/docs/runtime-guide.md#replacing-built-in-execution-tools) |
| Pluggable models and tools | Start with the bundled Responses, Anthropic Messages, and Gemini adapters. A Go host can register its own provider, protocol adapter, or tool. | [Host registration](core/docs/runtime-guide.md#host-managed-runtime) · [Built-in tools](core/docs/runtime-guide.md#built-in-tools-reference) |

## Embed Lune Core

Core is published as a standalone Go module. With Go 1.27.4 or later, create a host module:

```sh
mkdir lune-host
cd lune-host
go mod init example.com/lune-host
go get github.com/afterlune/lune/core@latest
```

Add a [Core `config.json`](core/config.example.json) in that directory with a working provider and model profile. Save the snippet as `main.go` and run `go run .`. It creates a session, runs a read-only task, and prints the raw model response.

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

For asynchronous turns, event replay, and extension registration, see the [Core quickstart](core/README.md) and [runtime guide](core/docs/runtime-guide.md).

Core defaults to local SQLite. Go hosts can add [PostgreSQL](core/adapters/postgres) for shared sessions, checkpoints, and leases, or [Redis](core/adapters/redis) for cross-instance events and control. See the [distributed runtime guide](core/docs/architecture-distributed-takeover.md).

```sh
go get github.com/afterlune/lune/core/adapters/postgres@latest
go get github.com/afterlune/lune/core/adapters/redis@latest
```

## Choose how to run Lune

| Interface | Use it when |
| --- | --- |
| [Terminal UI and CLI](TUI.md) | You want to work in a local project or run one task from a shell. |
| [Web and Electron](docs/desktop-web.md) | You want a browser workspace or desktop client. The guide covers building the Web UI and connecting it to Core. |
| [A2A service](docs/a2a.md) | Another agent or service should submit work and track its status through A2A. |
| [Runtime Protocol](core/docs/runtime-protocol-v1.md) | A client in another language needs direct runtime control over local stdio or remote WebSocket. |

## Build and contribute

Use `./scripts/build-linux.sh` on Linux, `./scripts/build.ps1` on Windows, or `go build -trimpath` on macOS (`./cmd` and `github.com/afterlune/lune/core/cmd/lune-sandbox`) to build Lune and its sandbox helper. See the [contribution guide](CONTRIBUTING.md) for development and checks, the [documentation index](docs/README.md) for the full reference, or [open an issue](https://github.com/afterlune/lune/issues/new/choose).

Lune is licensed under [Apache 2.0](LICENSE).

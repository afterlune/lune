# Embed Core in a Go application

[简体中文](host-integration.zh-CN.md) · [Documentation](../../docs/README.md) · [Core quickstart](../README.md)

[Run the demo](#run-the-demo) · [How it works](#how-it-works) · [Use a real model](#use-a-real-model)

## Run the demo

With Go 1.27.4 or later, run these commands in a fresh directory:

```sh
git clone https://github.com/afterlune/lune.git
cd lune
go -C core run -trimpath ./examples/host-integration
```

```text
Host tool returned: Lune Docs is a sample project.
```

The demo uses a mock model and a disposable local workspace. It needs no API key or model service. The first Go build may download dependencies.

## How it works

1. The Go host provides a model and registers `project_summary` in `core.Config.Tools` with read-only metadata.
2. The host calls `core.New`, opens a session, and submits a task with `RunTask`.
3. The mock model requests `project_summary`. Core runs the registered tool and sends its output to the model. The host prints the resulting assistant message.

[Read the full Go example](../examples/host-integration/main.go). The separate [approval recovery demo](../README.md#try-approval-recovery) shows how a pending decision survives a restart.

## Use a real model

To run the [full example](../examples/host-integration/main.go) in a new project, save it as `main.go` in an empty directory and run:

```sh
go mod init example.com/lune-host
go get github.com/afterlune/lune/core@latest
go run -trimpath .
```

Keep the tool registration and remove the demo's `ModelProviders` and inline `ModelConfig`. Point `Workspace` at your project, remove the explicit `ProjectConfig` override, and place a [Core config.json](../config.example.json) in that workspace. Configure a provider, model profile, and credentials using that example. Start with a prompt that explicitly asks the model to call `project_summary`. See [provider and tool registration](runtime-guide.md#host-managed-runtime) for programmatic configuration and protocol adapters.

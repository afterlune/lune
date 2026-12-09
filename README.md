# Lune

[简体中文](README_CN.md) · [Quickstart](#quickstart) · [Demos](#demos) · [Core integration](#core-integration) · [Docs](#documentation)

**A terminal agent that can resume work after a restart, with a Go runtime you can embed.**

[Install Lune](docs/quickstart.md) · [Try approval recovery](core/README.md#try-approval-recovery) · [Embed Core](core/docs/host-integration.md)

![Lune TUI showing the result of a sample task run against a local mock model](docs/images/lune-tui.png)

## Quickstart

1. [Download Lune](https://github.com/afterlune/lune/releases/latest). The current release has Linux amd64, Linux arm64, and Windows amd64 archives.
2. Extract both `lune` and `lune-sandbox` into the same directory. On Windows, both end in `.exe`.
3. [Configure a model and run your first task](docs/quickstart.md#configure-a-model).

## Demos

![Core terminal demo recovering the same approval after a process restart](core/docs/approval-restart.gif)

The first process exits with an approval pending. The second recovers the same request and, once approved, runs the tool. [Reproduce it without an API key](core/README.md#try-approval-recovery).

## Core integration

A Go host can register its own tools and model providers. From a Lune checkout, run this demo with Go 1.27.4 or later:

```sh
go -C core run -trimpath ./examples/host-integration
```

```text
Host tool returned: Lune Docs is a sample project.
```

[Follow the integration guide](core/docs/host-integration.md) for the full code, independent installation, and use with a real provider. Clients written in other languages can use the [Runtime Protocol](core/docs/runtime-protocol-v1.md) over stdio or WebSocket.

## Documentation

[Documentation index](docs/README.md) · [Terminal controls](TUI.md) · [Web and desktop](docs/desktop-web.md) · [A2A](docs/a2a.md) · [Contributing](CONTRIBUTING.md)

[Apache 2.0](LICENSE)

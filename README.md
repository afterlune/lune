# Lune

## In your terminal

Ask Lune where to start in a new project. See what it reads and where it suggests looking next.

[![Lune terminal showing a file read and a suggested starting point](docs/images/lune-tui.png)](docs/images/lune-tui.png)

## In your browser

Open the project in the Web workspace to browse conversations and read the file alongside the reply.

[![Lune Web with the conversation in the center and a preview of README.md on the right](docs/images/lune-web.png)](docs/images/lune-web.png)

## What Lune does

Lune is a coding agent that can read and edit files and run commands in your project. When a tool needs approval, you can close Lune and come back to the same request later.

The same runtime runs as a terminal app (TUI and line CLI), a browser workspace, a desktop app, an A2A service, and an embeddable Go runtime in `core`.

## Install

**Linux and macOS**

```sh
curl -fsSL https://raw.githubusercontent.com/afterlune/lune/main/scripts/install.sh | sh
```

**Windows x64** (Windows PowerShell 5.1 or newer)

```powershell
& ([scriptblock]::Create((Invoke-WebRequest -UseBasicParsing 'https://raw.githubusercontent.com/afterlune/lune/main/scripts/install-release.ps1').Content))
```

Open a new terminal after installation; on Linux and macOS the script installs into `~/.local/bin`. Run the same command to update; an existing configuration is kept. For a manual install, choose an archive and `SHA256SUMS` from [Releases](https://github.com/afterlune/lune/releases/latest), keep `lune`, `lune-sandbox`, and `engram` together, and add their directory to `PATH`.

## Configure

Connect a ChatGPT plan or OpenRouter account on first launch, or set a provider and API key in `~/.lune/config.json` (`%USERPROFILE%\.lune\config.json` on Windows). Project settings and model profiles live in the workspace `config.json`; [core/config.example.json](core/config.example.json) is the complete reference. Sessions and workspace state live under `~/.lune/workspaces/` (grouped by workspace).

Builds use the Go version in `go.mod` (1.27.5). `core` is a minimal microkernel depending only on `luneGraph`; model adapters (`adapters/model`), storage backends (`adapters/storage/{sqlite,postgres,redis}`), coding/sandbox/MCP/workflow/team extensions (`ext/*`), and the coding preset (`preset/coding`) live in layered workspace modules.

## Resume a session

Run `lune resume` or type `/resume` in the TUI. Press **← / →** to switch between the current directory and all known workspaces. Search by title, path, or ID, then press **Enter** to continue in the original workspace with its saved permissions.

Use `lune resume --all` to start in the all-directory view. In the line CLI, use `/resume --all` to list sessions and `/resume --all <id-or-prefix>` to open one. [中文说明](docs/resume.zh-CN.md)

## Security

Built-in readers can access files readable by the current OS user, including SSH keys and OAuth tokens. Read-only mode prevents writes but cannot keep secrets out of model requests. This applies to interactive, unattended, remote and embedded use. Run untrusted workloads under a dedicated OS account or container with only the required files.

## Use Core from Go

Lune Core brings the same agent runtime to your Go program. Add `github.com/afterlune/lune/core` to your module and keep your model settings in the project's [config.json](core/config.example.json).

```go
agent, err := core.New(core.Config{Workspace: "."})
if err != nil {
	log.Fatal(err)
}
defer agent.Close(ctx)

session, err := agent.CreateSession(ctx, nil)
input, err := core.NewTaskInput("Read README.md and tell me where to start.")
result, err := agent.RunTask(ctx, core.TaskRequest{SessionID: session.ID, Input: input})
```

See [core/README.md](core/README.md) for the module guide and approval-recovery demo, [core/docs/runtime-protocol-v1.md](core/docs/runtime-protocol-v1.md) for non-Go clients, and [core/examples](core/examples) for runnable hosts.

## Contributing

Read [AGENTS.md](AGENTS.md) for design principles, rules, and documentation policy.

## License

[Apache License 2.0](LICENSE)

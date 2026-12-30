# Lune

## In your terminal

Ask Lune where to start in a new project. See what it reads and where it suggests looking next.

[![Lune terminal showing a file read and a suggested starting point](docs/images/lune-tui.png)](docs/images/lune-tui.png)

## In your browser

Open the project in the Web workspace to browse conversations and read the file alongside the reply.

[![Lune Web with the conversation in the center and a preview of README.md on the right](docs/images/lune-web.png)](docs/images/lune-web.png)

## What Lune does

Lune helps a model carry out a task and verify the result. For coding work, it can inspect a project, edit files, run tests and use the results to correct its own changes. When a tool needs approval, you can close Lune and come back to the same request later.

The same runtime runs as a terminal app (TUI and line CLI), a browser workspace, a desktop app, an A2A service, and an embeddable Go runtime in the root Go package.

## Install

**Linux and macOS**

```sh
curl -fsSL https://raw.githubusercontent.com/afterlune/lune/main/scripts/install.sh | sh
```

**Windows x64** (Windows PowerShell 5.1 or newer)

```powershell
& ([scriptblock]::Create((Invoke-WebRequest -UseBasicParsing 'https://raw.githubusercontent.com/afterlune/lune/main/scripts/install-release.ps1').Content))
```

Open a new terminal after installation; on Linux and macOS the script installs into `~/.local/bin`. Updates preserve an existing `~/.lune/config.json`. For older layouts, see the [upgrade instructions](scripts/UPGRADE.txt). For a manual install, choose an archive and `SHA256SUMS` from [Releases](https://github.com/afterlune/lune/releases/latest), keep `lune`, `lune-sandbox`, and `engram` together, and add their directory to `PATH`.

## Configure

Connect a ChatGPT plan or OpenRouter account on first launch, or configure a provider in `~/.lune/config.json` (`%USERPROFILE%\.lune\config.json` on Windows). See the [example configuration](config.example.json).

The local terminal uses shared model settings, including workspace overrides, when a model catalog is configured there. Otherwise it reads the user configuration file. Editing the file alone does not replace a credential saved in shared settings. Sessions and workspace state live under `~/.lune/workspaces/`, grouped by workspace.

The Go workspace includes the library and the application.

## Resume a session

Run `lune resume` or type `/resume` in the TUI. Press **← / →** to switch between the current directory and all known workspaces. Search by title, path, or ID, then press **Enter** to continue in the original workspace with its saved permissions.

Use `lune resume --all` to start in the all-directory view. In the line CLI, use `/resume --all` to list sessions and `/resume --all <id-or-prefix>` to open one.

## Security

Built-in readers can access files readable by the current OS user, including SSH keys and OAuth tokens. Read-only mode prevents writes but cannot keep secrets out of model requests. This applies to interactive, unattended, remote and embedded use. Run untrusted workloads under a dedicated OS account or container with only the required files.

## Go library

The root package `github.com/afterlune/lune` provides the execution loop and checkpoint contracts using only the Go standard library. The application and its model, database and operating-system integrations live in the separate `app` module. Remote clients use the [runtime protocol](app/internal/host/docs/runtime-protocol-v1.md).

## Contributing

See the [roadmap and progress](ROADMAP.md) for project goals and priorities. Read [AGENTS.md](AGENTS.md) for design principles, rules, and documentation policy.

## License

[Apache License 2.0](LICENSE)

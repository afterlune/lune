# Engineering maintenance

[简体中文](maintenance.zh-CN.md) · [Documentation index](README.md) · [Workspace](#go-modules-and-workspace) · [Windows acceptance](#windows-acceptance) · [User configuration](#user-configuration-and-credentials) · [Storage upgrade](#running-the-storage-upgrade)

This is the maintenance entry point for the Lune application and Core. The Go version comes from the `go` directive in the root `go.mod`.

## Go modules and workspace

The root `go.work` combines the application, Core, PostgreSQL, and Redis modules. Day-to-day development uses the workspace for direct integration; `go test ./...` at the root covers only the application module. Run tests per module:

```sh
go test -trimpath ./...
go -C core test -trimpath ./...
go -C core/adapters/postgres test -trimpath ./...
go -C core/adapters/redis test -trimpath ./...
```

Point `LUNE_TEST_POSTGRES_DSN` at a dedicated test database for the PostgreSQL integration tests. Lune vet on Windows uses `go vet -unsafeptr=false ./...`, because ConPTY tests use opaque handles per the Win32 API contract. Scripts use the repository workspace by default; set `GOWORK=off` to verify the published, pinned dependencies.

The release order is Core (`core/vX.Y.Z`), any adapter that needs publishing (`core/adapters/<name>/vX.Y.Z`), then Lune (`vX.Y.Z`). Consume the real tags outside the repository with the workspace disabled, and build release artifacts with `GOWORK=off`. Never put local directories into a module replace. On Linux with Python 3 installed, `./scripts/build-release.sh vX.Y.Z` produces five CLI archives (Linux / macOS / Windows) plus `SHA256SUMS`.

## Dependency updates

List updatable modules first, then update root-module dependencies in single-module mode. Never write local directories into `go.mod`; use a local `go.work` when you need integration:

```powershell
$env:GOWORK = 'off'
go list -m -u all
go get -u ./...
go get github.com/afterlune/lune/core@latest
go mod tidy
```

If a dependency requires a newer Go version, raise the `go` directive in `go.mod` and the build image version in `deploy/Dockerfile.a2a` together.

## Windows acceptance

Windows CI for Core and Lune runs on Windows 11 ARM64. Before publishing a Windows amd64 installer, validate Core, Lune, and sandboxed offline Go compilation on Windows 11 x64 using the candidate commit; the latter must pass for real. After unpacking the Windows amd64 candidate, use `python scripts/smoke-lune.py <lune.exe>` to verify the first task and session recovery after a restart.

In GitHub Actions diagnostics on Windows Server 2025 x64, opening `NUL` inside an AppContainer returns access denied (error code `5`), and sandboxed offline Go compilation then fails. The Windows Server diagnostic can be triggered manually through **Windows NUL diagnostics** in Actions for troubleshooting.[Diagnostic record](https://github.com/afterlune/lune/actions/runs/47968163184)

## User configuration and credentials

The TUI, the CLI, and native Web share `~/.lune/`; on Windows this is `%USERPROFILE%\.lune\`. The configuration file is `config.json`, the application settings database is `settings.db`, and logs and OAuth file credentials live in `logs/` and `model-credentials/` respectively. Install scripts create the configuration file on first install and leave existing configuration untouched.

When an upgrade finds legacy data, close the Lune TUI, CLI, and Web processes, then run `lune migrate --user-data`. The migration command copies data from the previous platform configuration directory; the legacy Linux directory is still located through `XDG_CONFIG_HOME`. The old directory is kept as a backup, and keys and account references in the system credential store keep working. Users who only use OAuth also receive an editable `config.json`. If a local Web service was started with explicit paths to migrated certificate or token files, point those paths at the matching files under `~/.lune/web-host/`.

Reading the configuration tightens the file to mode 0600 and protects each provider's `apiKey` according to the platform.

- Windows: a plaintext `apiKey` is encrypted with DPAPI into `apiKeyEncrypted` and written back; on startup it is decrypted in memory and handed to Core, so the file no longer stores a plaintext key.
- Linux: when Secret Service is available, keys live in the system credential store and the configuration file keeps only random references; on startup the key is restored in memory and handed to Core. Without a desktop credential service or when the write fails, the plaintext configuration is kept with a risk warning on stderr, and the file remains restricted to the current user.
- Other platforms: `apiKey` stays plaintext; startup prints a risk warning on stderr and the platform must restrict file permissions itself.

Headless servers can use `apiKeyEnv` to replace a provider's `apiKey` with an environment variable reference, for example:

```json
{
  "protocol": "responses",
  "baseURL": "https://api.deepseek.com",
  "apiKeyEnv": "LUNE_DEEPSEEK_API_KEY"
}
```

Every platform supports this field. At startup the variable value is injected only into the in-memory configuration handed to Core; the configuration file always stores the variable name. Using only this source skips credential-store probing and produces no plaintext-configuration warning. Every explicit environment variable reference in the configuration must be readable and non-empty; a missing reference, an empty value, or an additional non-empty key source makes startup report the provider and the field or variable name. An empty `apiKey` field may remain.

In Bash, provide the key for the current session through hidden input so the value never reaches command history:

```bash
IFS= read -r -s -p 'Provider API key: ' LUNE_DEEPSEEK_API_KEY
printf '\n'
export LUNE_DEEPSEEK_API_KEY
./bin/lune
```

Unattended deployments inject the same variable before startup through the credential mechanism of the CI system, container runtime, or service manager. The start script simply inherits it, for example:

```bash
#!/usr/bin/env bash
exec /opt/lune/bin/lune "$@"
```

The variable is read on every start, so rotating a key only requires updating the start environment. The environment itself provides no disk encryption; the deployment system owns where the value comes from.

## Generated files and repository hygiene

`bin/`, `sessions.db`, and a project workspace's `.lune/` are build artifacts or runtime data, excluded by `.gitignore`, and must never be committed. TUI logs live in the user configuration directory under `logs/` and are not written into the workspace.

## Large-file maintenance

Split files by responsibility, state ownership, and reason to change; there is no mechanical line limit. Splits keep external commands, the Go API, and runtime behavior unchanged; tests move with clear functional boundaries, and tests that concentrate on one responsibility do not need splitting just to shorten a file.

State-ownership boundaries inside `internal/tui`: `usage.go` owns session usage and context windows, `view_cache.go` owns transcript render caching and dirty flags, `modal_state.go` owns mutually exclusive modal overlays and their priority, `composer_state.go` owns the input box, completion, history, selection, and copy feedback, and `run_state.go` owns task runtime state (running flags, Core task snapshots, queues, streaming buffers, and load freezing); `tuiModel` keeps only cross-cutting state (session identity, interaction cards, attention reminders, and theme settings). A new field first decides ownership, then decides its file. Slash-command names, help text, target frontend, session requirements, and mid-run availability all live in UI-independent `internal/slashcmd`; the CLI and TUI frontends keep only dispatch and subcommand exceptions.

The current boundaries: `internal/app/app.go` initializes Core and dispatches by run mode to the line CLI (`internal/cli`), the full-screen TUI (`internal/tui`), or the A2A server (`internal/a2a`); `internal/cli/core_cli.go` keeps the line CLI's main loop and interaction coordination, while CLI execution, authorization, status queries, process operations, session operations, and project integration each have their own file. `internal/settings/store.go` initializes SQLite and stores the TUI theme and `/toolchains` host toolchain settings. `internal/tui` keeps the interaction coordination of the shared `tuiModel`; workspace file mentions and Markdown/plan tag handling live in separate subpackages, and rendering themes are passed in as palette parameters. New responsibilities go to the matching module first; when a large amount of mutable state has to cross modules, converge ownership before moving functions.

## Security scanning and command tests

Core CI pins `go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...`; when raising Go, verify the analyzer still understands the new syntax. To run the full Core validation on Linux separately, use `GOWORK=off` and run `go test -race -trimpath -p 1 ./internal/runtime ./internal/tool ./internal/command ./internal/mcp`. The sandbox integration tests build the helper with `-trimpath` and grant the Go toolchain its full installation root.

See [A2A service](a2a.md) for A2A permissions, remote deployment, and the interaction contract.

## Running the storage upgrade

The new execution engine uses the `execution-format` marker and `executions-v2.db`. Old state directories are never upgraded implicitly during a normal start.
After stopping every Lune instance that uses the directory, run:

```bash
lune migrate --state-dir /absolute/path/to/.lune
```

The command needs no model configuration or credentials. The upgrade takes an exclusive lock, creates a private
`upgrade-backup-*` backup inside the directory with SQLite `VACUUM INTO`, converts sessions and cleans up execution
state, then writes the version marker.
History, settings, titles, and recorded usage are preserved; previously unfinished tasks are marked discarded and
never replayed automatically.
Queued input that never ran stays in the backup and can be inspected and resubmitted by hand. Old checkpoint files
are left untouched, provider context is rebuilt from history, and active goals become paused and need an explicit
resume. On failure the backup is kept and a retry is allowed.
Never let an old binary reopen an upgraded directory, and never replace database files while an instance is running.

Core's `Close(ctx)`, `SessionRuntime.Close(ctx)`, `Interrupt(ctx, id)`, and
`ResolveApprovalDecision(ctx, id, decision)` all take the caller's context. `Interrupt` returns `(accepted, error)`;
the boolean authorization API is gone, and callers explicitly choose allow-once, allow-session, or deny. Once
resource shutdown begins, a timeout only ends the caller's wait while the single cleanup pass continues; MCP
operations and transports keep storage open until they exit, after which storage closes automatically. Calling Close
again waits for the same cleanup result. Accepting new work is forbidden during shutdown. Custom providers and tools
must still honor context cancellation.

When queue coordination or result submission fails, the drain stops and WaitTurn returns a transient error; the queue
and checkpoints are kept, and there is no automatic retry timer. After fixing the storage problem, reopening the
session or calling WaitTurn again triggers coordination; finished checkpoints submit their results without re-running
the model or completed tools.

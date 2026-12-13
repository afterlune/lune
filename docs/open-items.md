# Open items

[简体中文](open-items.zh-CN.md) · [Documentation index](README.md)

Known gaps that are intentionally left open. Each entry says what happens today, what would change, and where the change belongs. Nothing here is a commitment to a release.

## Plan mode without a sandbox

Plan mode and `read-only` mode disable `command` and `command_stop` uniformly across tool visibility, discovery, and execution, regardless of whether sandboxing is enabled.

The underlying OS read-only sandbox capability (`core/internal/tool/command.go` setting `ReadOnlyWorkspace` and `Network: false`, enforced via Landlock/Seatbelt in `core/internal/sandbox`) is preserved for explicit read-only shell callers, and both `CommandTool` and `DirectCommandExecutor` refuse `ReadOnlyWorkspace` when the sandbox is disabled (`--no-sandbox`, `LUNE_SANDBOX=off`, or `LUNE_NO_SANDBOX=1`).

## Windows Plan-mode shell

`core/internal/sandbox/run_windows.go` runs commands inside an AppContainer but cannot currently make the workspace read-only, so `CommandTool` rejects `ReadOnlyWorkspace` on Windows with an explicit error rather than silently allowing writes. Plan mode and `read-only` mode keep `command` disabled uniformly across platforms until cross-platform read-only Git or OS read-only isolation is designed separately.

Implementing Windows read-only AppContainer isolation would require removing the write ACE for the AppContainer SID on the workspace while keeping it on the cache and temp directories, validated on a real Windows host.

## Core CI on Windows ARM

The `Core` workflow matrix only has `windows-11-arm`, and its `go test` step has failed on every run since the sandbox tests landed, always inside AppContainer tests:

- `TestGrantedGoToolchainRunsOfflineStandardLibraryTests` reports success from the sandboxed command but finds no `go-test-output.txt`, so the shell redirect never produced the file.
- `TestSandboxAppliesPlanPathGrantsAndFullAccessProfile` prints `profile-accessible` and then hits a 31.97-second context deadline, because the PowerShell child never exits after printing.

Both reproduce with an identical duration across runs, so they are deterministic rather than flaky, and the `Lune` workflow on the same runner image passes `go test ./...`. The runner is healthy; the sandbox tests assume process and redirect behaviour the AppContainer path does not provide on that image.

No Windows ARM host is available to debug this, so the options are to fix the exit and redirect handling in `core/internal/sandbox` (needs hardware), or to skip those tests on `windows/arm64` with an explicit reason and rely on Linux and macOS for coverage.

## Session restore replay

Resuming a session replays durable runtime events. Three effects remain:

- Replayed `usage` events are added to the footer counters before the snapshot values arrive, so the numbers jump for a moment.
- The transcript rebuilds incrementally during replay, which looks like the content is being re-read line by line.
- The first turn after a resume can subscribe from cursor `0`, which replays the whole journal instead of continuing after the last processed event (`internal/tui/runtime.go`, `startRuntimeEventSubscription`).

The plan-review side of this is fixed: restored history no longer opens the implementation choices, and a replayed user turn no longer clears a live review (`internal/tui/runtime_events.go`, `internal/tui/runtime_transcript.go`).

## Terminal restore on interrupt

Releasing the terminal from a signal handler raced with the running Bubble Tea program and was reverted. The intended shape is to request `program.Quit()` from the handler and let the normal shutdown path restore the terminal, with a short timeout that falls back to `ReleaseTerminal` plus a non-zero exit.

Until that lands, interrupting the TUI can leave bracketed paste or raw mode enabled, so the shell echoes input that was pasted while Lune was running.

## Documentation translations

`doc-audit.py` lists the pages that still lack a counterpart: `TUI.md`, `core/docs/runtime-protocol-v1.md`, and the stale sections of `core/docs/runtime-guide.zh-CN.md`. The CI job runs the audit in advisory mode until those are done, then should switch to `--strict`.

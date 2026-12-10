# Web and Electron frontends

[简体中文](desktop-web.zh-CN.md) · [Documentation index](README.md) · [One-command local Web](#one-command-local-web) · [Connect a Web Core](#connect-a-web-core) · [Electron packaging](#electron-packaging)

`desktop/` is one React/TypeScript chat interface that connects to a separately running `lune-core` over Runtime Protocol v1. The Web page connects only to a remote WSS Core; Electron can start a local Core as a stdio child process or connect to a remote WSS Core. Core owns the workspace, configuration, permissions, sessions, and execution state, and the frontend passes an explicit `sessionId` with every RPC.

One Core can serve several frontends and devices. A new session gets its own history and task queue; selecting the same session ID on another device shares history, pending requests, and runtime events.

## Sessions, tasks, and attachments

- The session sidebar supports paging, archived filtering, and title and body search. Narrow screens and compact Electron windows open the same list from the session button above the chat, closed with Esc. The session menu can rename, archive, delete, fork, export Markdown, and adjust reasoning effort. Forking copies the current history and uses a new session ID with an independent queue.
- The composer's **Plan** uses Core's read-only tool filter. Input during a run is queued by default; **Add to running task** adds input to the current task. Each queued message can be cancelled individually. Manual compaction and rewind wait for the session to be idle, and rewind previews the turns it will remove.
- Attachments support selection and drag-and-drop. UTF-8 text, Markdown, CSV, PNG, and JPEG are accepted, up to 5 files and 4 MiB total per message. Images are limited to 2 MiB each and text to 128 KiB each. The image entry point requires the selected model profile to set `"supportsInputImages": true`. Attachments are stored with the session, and other clients can read them back from the same Core.
- Electron's **Screenshot** lets you pick a display and drop the capture into the draft preview. **Quick window** uses the current window's compact mode with a default global shortcut of `Ctrl+Shift+Space`, changeable in connection settings; returning to the main window keeps the current session and draft.

A new Core advertises supported extensions during the handshake. Older Cores still support basic chat, and their extension entry points stay hidden according to handshake capabilities. The TUI keeps using an in-process Core directly.

## Appearance

Choose **System**, **Light**, or **Dark** from the connection page or the **Appearance** menu above the chat. The default follows the system and updates when the system switches. Web stores the choice for the current site, and Electron stores it in the application's user configuration. Appearance settings are independent of Core and sessions.

## Web workspace

The left side shows workspaces and sessions. The Files button at the top right opens a directory tree on the right, and the selected file previews read-only on the same side. The preview header can reopen the tree. Remote file browsing is enabled by the `workspace.files` capability in the Core handshake and is scoped to the server-designated working directory.

The top bar switches between Simplified Chinese and English. Local Web remembers the language in Lune user settings, remote Web remembers it for the current site. Session titles, chat content, and file names keep their original text.

Local `lune web` can open other working directories on the left. Each directory has its own Core runtime and `.lune/` state. Tasks in other directories keep running while switching, and the left side shows the running or pending state of the currently subscribed session. Quitting `lune web` keeps queued tasks and recoverable execution state according to Core's shutdown rules.

## Development

Node.js 22.12 or newer and npm are required. Install dependencies and start Electron:

```sh
cd desktop
npm ci
npm run dev
```

Electron's local mode needs a configured Go Core binary. Build for the current platform:

```sh
npm run build:core
npm run dev
```

Electron configures providers and models through **Configure Core**. The default configuration, optional workspace overrides, appearance, shortcuts, and recent connections live in `settings.sqlite` under the application user directory. A local Core receives configuration over private stdin, and session state stays in the workspace's `.lune/`. Remote mode leaves model configuration to the server.

After adding or changing a Runtime Protocol call in the renderer, run `npm run methods:check`: it verifies every method the renderer requests is in the `allowedRuntimeMethods` allowlist in `src/electron/main.ts`. Without that, sessions fail only on the desktop at runtime, which packaging and type checking never catch.

**Import config.json…** previews and imports legacy configuration while leaving the original file in the user directory or workspace. Provider API keys and a remembered remote token are written to SQLite only as system-protected ciphertext; when the system credential store is unavailable they stay in memory for the current run and are not written to disk (plaintext rows left by older versions are still readable but never added). `apiKeyEnv` may reference an environment variable inherited by Electron. Configuration changes take effect the next time the local Core starts.

Develop the Web page separately:

```sh
cd desktop
npm run dev:web
```

Browser mode offers remote connections only. Core must use a trusted TLS certificate and allow the exact page origin; the browser does not store access tokens, so a refresh asks for the token again.

## One-command local Web

Setting `LUNE_EMBED_WEB=1` at build time embeds static assets into `lune`. The build machine needs Node.js and npm; running the shipped `lune` and `lune-sandbox` needs neither Node.js nor a static asset directory.

```sh
LUNE_EMBED_WEB=1 ./scripts/build-linux.sh
./bin/lune web --workspace /path/to/workspace
```

On PowerShell set `$env:LUNE_EMBED_WEB = '1'` and run `./scripts/build.ps1`. A default build needs no Node.js. The Web build loads model settings from the Lune user configuration directory, uses the workspace's `.lune/`, and defaults to `workspace` permissions. Opening it in a browser on the same machine needs no TLS and no manual token setup. Use `--no-open` to get a one-step launch link in the terminal; a pairing code works once, and refreshing the current tab keeps working. Press Ctrl+C to stop.

## Connect a Web Core

Deploy Core's `serve` endpoint and an HTTPS static site. Core's token file must contain a non-empty random token, and the certificate must be trusted by the browser:

```sh
lune-core serve --workspace /path/to/workspace --config /path/to/config.json --listen 0.0.0.0:18092 \
  --tls-cert /path/to/server.crt --tls-key /path/to/server.key \
  --token-file /path/to/runtime.token \
  --web-origins https://app.example.com
```

The page connects to `wss://<host>:18092/v1/runtime` and passes the token through the WebSocket subprotocol defined by Runtime Protocol v1. The token lives only in the current page's memory and is never written to the URL, static assets, or browser storage. HTTPS/WSS is mandatory between Core and the page; never expose the Core port to an untrusted network.

Build Web assets that any static HTTPS host can serve:

```sh
npm run build:web
```

Output goes to `desktop/dist/`. When deploying Core, list every real page origin in `--web-origins`; never replace origin validation with a wildcard.

## Electron packaging

Electron's local mode ships Core and the sandbox helper and uses the provider configuration in application settings. The build and packaging commands produce Core for the target platform:

```sh
npm run package:linux
npm run package:windows
```

Current desktop packages support Linux x64 and Windows x64. Build the Windows installer on Windows; cross-packaging NSIS from Linux needs Wine. macOS and ARM64 desktop packages are not configured yet.

The Electron main process holds remote tokens and exposes a limited set of Runtime Protocol methods through a context-isolated preload. Tokens live only in process memory; disconnecting clears them, and quitting the app requires re-entering them. Browser and Electron differ in local connection and credential persistence, which is the boundary of each host's security model.

## Core version

Desktop local mode builds `lune-core`, `lune-sandbox`, and `lune-pty` from the same repository. `npm run build:core` uses the currently checked-out Core source by default; desktop packaging disables the Go workspace and downloads the pinned Core version from the root module. See [Runtime Protocol](../core/docs/runtime-protocol-v1.md) for the protocol.

Remote mode enables extension entry points only when the connected Core supports them.


## Local acceptance record

On 2026-11-23 local acceptance ran against Lune `da7fd49` and Core `f9bd12e`. Temporary workspaces, TLS certificates, tokens, and a mock Responses API all lived under `/tmp`.

- In a Chromium page runtime without the Electron preload, the page authenticated to the WSS Core with the native WebSocket subprotocol; the packaged Electron app authenticated to the same Core with Bearer. Both clients created sessions independently and could read the same explicitly specified session.
- Core acceptance passed independent session isolation, streaming replies, rejection of invalid tokens and disallowed origins, event replay after a disconnect, and no duplicate execution for a repeated submission ID.
- Electron inside the Linux AppImage completed one mock model round trip over both remote WSS and local stdio Core. The packaged Core/helper came from the pinned `a326fa3` module source.
- A standalone `GOWORK=off` checkout passed module download and Go build, frontend TypeScript checking, Web build, Linux x64 AppImage packaging, and Windows x64 Core/helper cross-compilation.
- The Windows NSIS installer was not built or run in this environment; no Windows build environment or Wine was available.

Frontend type checking and builds:

```sh
npm run typecheck
npm run build:web
npm run build
```

### Session and attachment extension acceptance

Built from local Core source with a temporary workspace, TLS certificate, and mock Responses service. Chromium sent attachments, searched archived bodies, forked, and rewound over WSS. The Linux AppImage ran the same conversations with the shipped Core, actually triggered the global shortcut under X11, and captured a display screenshot into a message draft. Electron remote mode read the archived session and attachments the browser created.

Core's WSS tests covered expired rewind previews, Plan tool filtering, per-item queue cancellation, attachment limits, and repeated submissions. Windows x64 Core and sandbox helper cross-builds passed. Wine in the current Linux environment cannot run the program the NSIS uninstaller generator needs, so no usable Windows installer was produced.

### Default Core and narrow-screen acceptance

In a standalone checkout, `GOWORK=off` downloaded pinned modules from `go.mod` and packaged the Linux AppImage. The shipped Core and sandbox helper matched the build output. Local stdio mode verified Plan, attachment sending, and forking with attachments, and an older Core verified basic chat plus extension-entry capability negotiation.

A 360px Chromium page and the compact Electron window both passed session paging, archived body search, switching and creating, closing with Esc, focus return, and dark-theme checks. Web additionally verified showing an error inside the drawer when the list is stale and that the conversation keeps running while the drawer is open. Electron restored compact window state and returned to the wide sidebar after a reload. Windows installer acceptance is pending.

### SQLite and embedded Web acceptance

The Linux AppImage was packaged with the matching Core source. After pinned dependencies were updated, a standalone checkout separately verified building Core and the embedded Web binary from Go module source. Two directories without `config.json` verified first-run configuration, default model inheritance and workspace overrides, import preview and save, session recovery after restart, and a named WSS connection. The test environment had no secure credential store; environment variable references survived a restart, and the API key and remote token from that run were never written to SQLite, database logs, or application diagnostics.

The embedded build started in a standalone directory and with a PATH that had no Node.js, and the browser completed one-time pairing, streaming replies, and refresh. Host, Origin, and reuse of an existing pairing code were all exercised as rejections. The regular build still works, and `lune web` explains how to enable embedded assets.

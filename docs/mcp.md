# MCP client

[简体中文](mcp.zh-CN.md) · [Documentation index](README.md) · [Management](#management) · [OAuth](#oauth) · [Interaction and results](#interaction-and-results)

`mcpServers` in the project configuration describes candidate servers; reading the configuration alone neither starts a process nor touches the network. Lune connects automatically to a configured `engram` server and offers automatic memory guidance to the agent only when that server is configured. Other MCP servers still require an explicit `/mcp enable`.

```json
{
  "mcpServers": {
    "local-search": {
      "transport": "stdio",
      "command": "mcp-local-search",
      "args": ["--root", "./docs"],
      "env": {"INDEX_MODE": "compact"}
    },
    "remote-docs": {
      "transport": "streamable-http",
      "url": "https://mcp.example.test/v1/mcp",
      "clientMetadataURL": "https://client.example.test/oauth/lune.json"
    }
  }
}
```

stdio commands run directly, without a shell. The server inherits the current Lune process environment, which `env` then overrides. Both stdio and Streamable HTTP servers use the standard MCP `2025-11-25` handshake (`initialize` + `notifications/initialized`) before `tools/list`, track `Mcp-Session-Id` with best-effort `DELETE` on disconnect, and dynamically refresh tools upon receiving `notifications/tools/list_changed`. HTTP requests accept JSON and request-scoped SSE responses without falling back to the legacy HTTP+SSE protocol.

## Management

Core, the TUI, and the CLI all provide MCP management and interaction; the TUI covers light and dark themes, narrow terminals, and error states, with regression tests in `internal/tui`. The commands are:

- `/mcp list` shows configured servers, enablement, connection state, and tool count.
- `/mcp enable <name>` connects to a server and discovers its tools.
- `/mcp disable <name>` removes that server's tools and closes the connection.
- `/mcp auth <name>` runs OAuth for a Streamable HTTP server.

Running `/mcp enable <name>` again reconnects and refreshes the server's tools; the list shows connection errors, tool counts, and a redacted endpoint.

The CLI, the TUI, and the A2A server all enable a configured `engram` automatically when they open Core; other MCP servers keep the explicit enablement path (`/mcp enable <name>`). Once enabled, the agent restores relevant project context when a new conversation starts and, after a substantive task completes, selectively saves durable decisions, discoveries, and next steps rather than whole transcripts. Memory reads and writes still follow the current permissions and Plan mode.

`/mcp disable engram` stops only the connection in the current Core instance; while `mcpServers.engram` remains configured, the next start reconnects. To keep automatic memory off permanently, remove that entry from the user or project configuration. Headless clients cannot handle elicitation and return an explicit error instead.

All MCP tools belong to the on-demand `mcp` category and use the `Network` permission category, so they still follow the current `/permissions` mode. Plan mode exposes only tools a server annotates with `readOnlyHint: true`; that annotation does not affect actual permission approval.

## OAuth

HTTP OAuth uses the OAuth 2.1 authorization-code flow with PKCE S256. When `clientMetadataURL` is configured and the authorization server advertises CIMD support, Lune uses that HTTPS document; otherwise it attempts Dynamic Client Registration. A CIMD document must contain the fixed callback `http://127.0.0.1:42477/oauth/callback`; dynamic registration uses the loopback address of the current authorization. Access and refresh tokens and the dynamically registered client ID are stored only in the operating-system keyring. When the keyring is unavailable the authorization fails; Lune never writes a plaintext fallback file.

`/mcp auth <name>` opens the system browser in the background while the TUI shows a waiting state; pressing Esc cancels the authorization. The callback verifies the random state and, before exchanging the code, verifies the authorization server issuer. Expired access tokens use the refresh token; insufficient scope prompts the user to run the authorization command again.

## Interaction and results

MRTR handles only `elicitation/create`, with at most 5 interaction rounds per original request; retries use a fresh JSON-RPC ID and echo the server's opaque `requestState` unchanged. Forms move between fields with Tab/Shift+Tab, submit with Enter, decline with Ctrl+N, and cancel with Esc; URL mode opens with `y`, declines with `n`, and cancels with Esc. A URL page opens only after the user confirms with `y`; the preview hides the query and fragment, and Lune never collects passwords entered on external pages. Sampling and roots requests fail explicitly, and subagents never raise user interaction.

Tool results keep text, images, audio, resources, and structured content. Resource links are read automatically through `resources/read` on the same server. Content for a user-only audience is written to the user transcript and never enters model context. Binary content that cannot be given to the model shows its MIME type and size; MCP results follow the attachment limits: at most 5 binary blocks, 10 MiB per block, 20 MiB in total, overridable through the project's `attachments` settings. A model profile's `supportsInputAudio` is off by default; when enabled it is allowed only for Responses-protocol profiles.

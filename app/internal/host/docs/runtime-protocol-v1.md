# Lune Core Runtime Protocol v1

[Documentation](../../../../README.md) · [Connections](#connections) · [Methods](#methods) · [Service setup](#starting-the-service) · [Python example](#python-stdio-example) · [Restart](#disconnect-and-restart)

The protocol connects frontends to one independently running Core process.
Each Runtime Protocol connection is bound to one workspace and state directory. Each session operation
names its `sessionId`, so one process can serve different sessions to different
frontends. Clients that use the same session ID share its history, queue,
pending requests, and event stream.

## Connections

Local foreign-language frontends launch `lune-core stdio`. Standard input and
standard output carry one UTF-8 JSON-RPC 2.0 message per line. Standard output
is reserved for protocol messages. Logs go to standard error. Closing standard
input shuts down the child process.

Remote frontends connect to `wss://host:port/v1/runtime`. The server requires
TLS certificate and key files and a non-empty token file. Send the token in the
HTTP upgrade request as `Authorization: Bearer <token>`. The server defaults to
`127.0.0.1:18092`. Set `--listen 0.0.0.0:18092` only when the service should
accept connections from other machines. The browser's native WebSocket API
cannot set an `Authorization` header, so browser clients send the token as a
WebSocket auth subprotocol instead. Cross-origin browser apps must be listed
with `--web-origins`; the server always permits its own origin.

Both connections carry JSON-RPC 2.0 objects. Stdio uses newline-delimited JSON.
WebSocket uses one text message per JSON object. The maximum message size is
32 MiB. Requests may be processed concurrently, so clients match responses by
their JSON-RPC `id`. Notifications have no `id`. After connecting, call
`runtime.hello` and require `protocolVersion` to equal `1`.

For browser clients, offer the protocol `lune-core.jsonrpc.v1` and a second
subprotocol `lune-core-auth.<token>` where `<token>` is the token encoded as
unpadded Base64 URL-safe text. The server negotiates only
`lune-core.jsonrpc.v1`; the auth subprotocol is never selected. For example:

```js
function base64url(text) {
  const bytes = new TextEncoder().encode(text);
  let binary = "";
  for (const byte of bytes) binary += String.fromCharCode(byte);
  return btoa(binary).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/g, "");
}

const socket = new WebSocket("wss://core.example.com:18092/v1/runtime", [
  "lune-core.jsonrpc.v1",
  "lune-core-auth." + base64url(token),
]);
```

The browser must trust the server's TLS certificate. Configure cross-origin
access with exact origins, for example
`--web-origins https://app.example.com,http://localhost:3000`. Keep the token
in frontend memory where possible and do not put it in the WebSocket URL or a
public static JavaScript bundle. Obtain it from the user or a protected
application bootstrap.

## Methods

| Method | Parameters | Result |
|---|---|---|
| `runtime.hello` | optional `clientName`, `clientVersion` | protocol version and limits |
| `session.create` | optional `history` | created session |
| `session.list` | optional `offset`, `limit`, `includeArchived` | page of sessions |
| `session.get` | `sessionId` | session metadata and settings. Optional `contextEstimate` is the estimated size of the committed compacted window until a newer main request measures it. It is not billable usage. |
| `session.history` | `sessionId` | provider-neutral history JSON |
| `session.setTitle` | `sessionId`, `title` | `{ "updated": true }` |
| `session.setSettings` | `sessionId`, `settings` | updated settings, active roles and optional notice |
| `session.setArchived` | `sessionId`, `archived` | `{ "updated": true }` |
| `session.delete` | `sessionId` | `{ "deleted": true }` |
| `model.list` | none | configured model profiles |
| `runtime.state` | `sessionId` | task, queue, and goal state |
| `runtime.pending` | `sessionId` | pending approvals and interaction requests |
| `runtime.subscribe` | `sessionId`, `subscriptionId`, `afterCursor` or `fromNow` | subscription ID |
| `runtime.unsubscribe` | `subscriptionId` | whether it was removed |
| `turn.submit` | `sessionId`, `submissionId`, `input`, optional `mode`, `model`, `maxToolRounds`, `execution` | accepted or queued turn |
| `turn.replaceHistory` | `sessionId`, `turns`, `historyDigest`, `submissionId`, `input`, and optional `turn.submit` fields | atomically replaces recent user turns and queues the replacement; stale history leaves the transcript unchanged, and retries return the original acceptance |
| `review.start` | `submissionId`, `sourceSessionId`, optional `sourceExecutionId`, `path` | creates an independent read-only review session and starts its first turn |
| `review.get` | `sessionId`; older clients may also send `sourceSessionId`, `sourceExecutionId`, `materialsDigest`, `executionId`, and `path` | restores the source and original execution from the session; returns current runtime/history, that execution's durable result and report, and whether workspace evidence changed |
| `diagnosis.start` | `sourceSessionId`, optional `sourceExecutionId` | creates a separate read-only diagnosis session from runtime state, pending requests, recent events, command logs, and recent conversation |
| `diagnosis.get` | `sessionId`; older clients may also send `sourceSessionId`, `sourceExecutionId`, `evidenceDigest`, and analysis `executionId` | restores the source and original execution from the session; returns that execution's durable result and report, and whether source runtime evidence changed |
| `turn.changes` | `sessionId`, optional `executionId` (latest non-queued by default), `after`, `limit` (1–8) | Confirmed built-in workspace file writes only. Returns `executionId`, `status`, `files`, optional `unverified` and `next`. Continue with the returned execution ID and next path as after. Active results may change. Mixed sources and omitted previews carry no patch. |
| `turn.wait` | `sessionId`, `executionId` | terminal turn result |
| `turn.pause` | `sessionId`, `executionId` | `requested` acknowledges a pause for the matching running attempt with a checkpoint. Observe the resulting state before recovery. |
| `turn.interrupt` | `sessionId`, `executionId` | whether cancellation was accepted |
| `turn.pauseRecovery` | `sessionId`, `executionId` | suspend automatic recovery of a waiting model request |
| `turn.recover` | `sessionId`, optional `execution` or the exact `executionId` and `callId` with an optional task-only `recovery` mode | resumed turn submission |
| `turn.discardPaused` | `sessionId` | whether the paused turn was discarded |
| `approval.resolve` | `sessionId`, `id`, `decision` | resolution acknowledgement |
| `externalWait.complete` | `sessionId`, `requestId`, optional `output`, `modelOutput`, `error` | Pass the current `externalWait.id` from `runtime.pending`. The tool's `waitId` is a reusable correlation key. |
| `question.resolve` | `sessionId`, `answer` | resolution acknowledgement |
| `interaction.resolve` | `sessionId`, `id`, `response` | resolution acknowledgement |
| `toolRecovery.resolve` | `sessionId`, `invocationId`, `decision` (skip, retry when allowed, or resolve with nonempty text `output`) | resolution acknowledgement |

Session results contain metadata and settings. Read conversation content with
`session.history`. Session setting fields use camel case, including
`modelProfile`, `contextWindow`, `maxOutputTokens`, `reserveOutputTokens` and `autoCompactThreshold`.
Omitting an override preserves it. Sending null restores automatic selection.
Role settings use `context_window` and `max_output_tokens` independently of
single-model overrides. The output reserve sets aside context space and does
not specify a response length. A running or paused task reports its frozen
limits. A usage record may show a smaller request limit after budget fitting.

`mode` is `start_if_idle`, `queue_input`, or `steer_input`. The `execution`
object uses the Core `ExecutionOptions` JSON field names, such as `max_steps`,
`max_concurrency`, and `token_budget`. A frontend cannot set the permission
mode or change the server's workspace permissions through this protocol.

The submission receipt reports the effective `mode` and `permissionMode`.
A steering request that cannot safely join its parent is admitted as
`queue_input` without a parent. A queued edit keeps its original execution
and model and cannot raise the permission ceiling.

A paused task with `retrying: true` is waiting for automatic recovery. Its pending model failure includes `mode`, `attempts`, `uncertain`, `retry_not_before` and, for a provider cooldown, `server_until`. A manual retry may shorten local backoff but never the provider cooldown. Set `settings.recovery` to `safe`, `auto`, `persistent` or `off` for future turns. An empty string inherits the workspace policy. Persistent mode can repeat billable requests.

Omit `execution` on `turn.recover` to keep the saved limits. Sending an object
applies its nonzero fields to the current host defaults. An empty object
resets all execution limits to those defaults.

`turn.submit` requires a frontend-generated `submissionId`. The Core persists
the accepted result atomically with the queue entry and event. Repeating the
same ID with the same request returns the original queue and execution IDs.
Reusing it with different request content returns error data code
`submission_conflict`. IDs are scoped to their session.

### Optional frontend extensions

`runtime.hello` returns a `capabilities` array on builds with extensions. Older
clients can ignore it and newer clients can keep using the base methods.

| Capability | Method and fields |
|---|---|
| `session.search` | `session.search` filters titles and user/assistant message text case insensitively. Accepts `query`, `offset`, `limit`, and `includeArchived`. |
| `session.fork` | `session.fork` takes `sessionId` and returns the copied session with a new ID and no queued work. |
| `session.rewind` | `session.rewindPreview` takes `sessionId` and `turns`, returning `removed`, `excerpts`, and `digest`. Pass the same fields and returned digest to `session.rewind`. Changed history invalidates the preview. |
| `session.compact` | `session.compact` takes `sessionId` and returns the compaction result. An active task, queued turn or paused checkpoint prevents a new compaction. When settlement is pending, repeat `session.compact` to settle the saved replies before continuing queued work. The result identifies the `backend`, `strategy` and optional `fallback` reason code. |
| `turn.cancelQueued` | `turn.cancelQueued` takes `sessionId` and `executionId`. It can only cancel a waiting turn. |
| `turn.cancelWaiting` | `sessionId` and a nonempty list of observed `executionIds` cancel only the matching unstarted inputs in one transaction. The result lists `cancelledExecutionIds`. Newer work, active attempts and checkpointed resumptions are preserved. |
| `turn.cancelPending` | `turn.cancelPending` takes `sessionId`, atomically cancels waiting queued turns, interrupts the active turn, and returns `cancelledExecutionIds`. |
| `turn.queuedInput` | Pass `sessionId` and `executionId` to read an unstarted turn's editable `input`, optional `attachmentNames` and `version`. File bodies stay on the server. |
| `turn.replaceQueued` | Pass `sessionId`, `executionId`, `version`, and the revised text `input`. Omit `attachments` to keep files, pass `[]` to remove them, or supply replacements. A successful edit retains the queue position, cancels later queued turns and returns `submission` and `cancelledExecutionIds`. A version conflict returns `queued_input_changed` and leaves the queue intact. |
| `turn.plan` | `planMode: true` requests planning guidance. Send the chosen permission mode explicitly to enforce the corresponding restrictions. Plan submissions run as separate turns. |
| `workspace.files` | `workspace.info` returns `{name, path}` for the bound workspace. `workspace.listDirectory` takes optional `path` and `offset` and returns `{items, nextOffset, more}`. Each item has a name and kind (`directory` or `file`). `workspace.readFile` takes `path` and returns `{text}`. |
| `session.defaults` | Read the effective interactive session defaults and optional roles without creating a session. An optional `settings` patch uses the validation and permission ceiling of `session.setSettings` and writes no preference. |
| `review.draft` | With `review.start` and `turn.lookupSubmission`, set `fromDraft: true` instead of a source session or execution ID. Optional `draftSettings` on `review.start` selects the draft model and context limits. The service assigns read-only access and scopes the receipt to this workspace. A draft review has no source and cannot be handed back for execution. |
| `review.workspace` | `review.start` collects staged and unstaged diffs plus non-ignored untracked text files, then runs a new conversation with a per-turn `read-only` permission override. The source IDs, original analysis execution ID, evidence digest, and path are persisted in the analysis session in the same transaction that queues its first turn. `review.get` can therefore take only `sessionId`; it returns that execution's durable result and report, and recomputes the evidence digest so clients can flag stale or deleted sources. |
| `task.diagnose` | `diagnosis.start` snapshots task state, pending requests, recent durable events, bounded command logs, and recent user/assistant messages before starting an independent read-only model session. The event window is per session, with the execution filter applied afterwards. If the requested execution has no diagnostic events in that window, the evidence records this in `omitted`. Its source IDs, original execution ID, and evidence digest are committed with the queued turn. `diagnosis.get` can take only `sessionId`, returns the original execution's durable report even after follow-up turns, and recomputes evidence freshness while marking deleted sources stale. |
| `turn.implementPlan` | `turn.implementPlan` takes `sessionId`, `sourceExecutionId`, and optional `mode` (`same_context` or `new_context`), starting an approved plan under the server's active permission mode and returning `sessionId` and `submission`. |
| `turn.attachments` | `turn.submit` accepts `attachments` with `name`, `mediaType`, and standard base64 `data`. For these requests `input` is a string. |
| `agent.interrupt` | Request cancellation of a live descendant by `sessionId`, `executionId` and `agentId`. Only the currently running root execution can address its own descendants. A missing or finished descendant returns `interrupted: false`. |
| `session.trajectory` | Read timing and correlation metadata for the session in the durable cursor interval (after, through]. Use the view cursor as the inclusive boundary. Advance after to next until done, including on empty filtered pages. Excludes message bodies, tool arguments and results. Requires an available session lease. |
| `session.view` | Read the session, state, latest terminal receipt identity and status (`lastResult`), pending interactions, cursor, optional draft and first timeline page. Page boundaries use encoded response size. A single large entry may exceed the page target if it still fits in the RPC response. The RPC host attaches the current optional goal and saved question drafts by wait identity after reading Core state. Pass the returned `revision` and `nextOffset` as `offset` for subsequent pages until `done`. Restart on a changed revision. The first page includes `completedSourceId` only for an idle session whose latest completed turn still owns the timeline tail. Queued recoveries carry `resuming: true` and cannot be edited as waiting input. |
| `session.historyPage` | `session.historyPage` takes `sessionId` and optional `offset` and `digest`. Returns `items`, `nextOffset`, `done`, and `digest`. Copy the digest into subsequent requests and restart if the history changes. |
| `goal.manage` | `goal.get`, `goal.create` (`objective`, optional `tokenBudget`, `noInteractiveDecisions`), `goal.pause`, `goal.resume` (optional `noInteractiveDecisions`), `goal.edit` (`objective`), `goal.setBudget` (`tokenBudget`), and `goal.clear` manage persistent cross-turn session goals. |
| `question.draft` | `question.saveDraft` takes `sessionId`, `wait`, and either structured `draft` or arbitrary JSON `payload` to persist uncommitted clarification form state without resuming execution. |
| `command.resolve` | `sessionId` and `target` (a command ID or unique prefix and optional `--cursor BYTE` or `--tail N`) return `id` and the requested log position. |
| `command.stopMatching` | `sessionId` and `target` (a command ID, unique prefix, or `all`) stop active commands in the observed list and return `stopped` IDs and `failures`. |
| `command.control` | `command.list`, `command.read` (`commandId`, optional byte `cursor` or `tail: true` for the last page or the requested positive `tailLines` count within the retained suffix, `waitMs` 0–5000), and `command.stop` (`commandId`) inspect and stop session commands. Each log page covers process bytes `[cursor, next_cursor)` through `end_cursor`. An optional `gap` identifies discarded bytes `[from, to)`. A read in the gap starts at `to`. Terminals return screen revisions. |
| `mcp.inspect` | `mcp.servers`, `mcp.enable` (`serverName`), `mcp.disable` (`serverName`), `mcp.listPrompts`, `mcp.getPrompt` (`serverName`, `promptName`, optional `arguments`), `mcp.listResources`, `mcp.listResourceTemplates`, and `mcp.readResource` (`serverName`, `uri`) manage configured MCP servers and read host-controlled prompts and resources. |

Attachment names are basenames. Supported media types are `text/plain`,
`text/markdown`, `text/csv`, `image/png`, and `image/jpeg`. Attach up to five
files with a combined decoded size of at most 4 MiB. Each image can be at most
2 MiB and each UTF-8 text file at most 128 KiB. Core applies workspace image
limits as well. Set `supportsInputImages` on the configured model profile to
admit image attachments. A successful submission persists the attachment as part
of its user message and uses the same idempotency receipt as a text turn.

For each subscription, the server sends a JSON-RPC notification with method
`runtime.event` and params `{ "subscriptionId": "...", "event": { ... } }`.
Events with a non-zero cursor are durable. Model stream increments are live
only and may be dropped for a slow client. On reconnect, subscribe from the
last durable cursor and refresh `runtime.state` and `runtime.pending` after
receiving the `runtime_replay_complete` event.

Errors use standard JSON-RPC codes for malformed requests, invalid parameters,
and unknown methods. Runtime errors use code `-32000` and include a stable
application code in `error.data.code`.

Workspace file methods use the same authenticated Runtime Protocol connection.
File paths are slash-separated and relative to the bound workspace. An omitted
directory path lists the root. Listings return up to 200 entries, with directories
first, followed by files in name order. State directories named `.lune`, links,
and special files are excluded. Text previews accept regular UTF-8 files up to 256 KiB.

## Starting the service

```sh
lune-core stdio --workspace /path/to/workspace --sandbox-helper /path/to/lune-sandbox
lune-core serve --workspace /path/to/workspace --config /path/to/config.json --listen 0.0.0.0:18092 \
  --tls-cert /path/to/server.crt --tls-key /path/to/server.key \
  --token-file /path/to/runtime.token \
  --web-origins https://app.example.com
```

`serve` requires the explicit configuration file and does not search the
workspace for one. Its RPC permission-mode ceiling defaults to the initial
permission mode. The token still grants runtime API access and must be kept
private.

The standalone process exclusively owns its state directory. It refuses to
start if an embedded or standalone Core already has that directory open.

## Python stdio example

Run the [Python example](../examples/runtime_stdio.py) with the built binary, a
workspace, and a host-owned project configuration file.

```sh
python3 examples/runtime_stdio.py ./lune-core /path/to/workspace \
  --config ~/.lune/config.json \
  "Ask me which environment to summarize before writing the summary." --answer local
```

The example subscribes before submitting, answers a clarification, denies
tool approvals, and reads the final result. The parent closes stdin and waits
for the child to exit.

## Disconnect and restart

The subscription acknowledgement arrives before the first event for that
subscription. Store the latest durable cursor separately for each session.
On WSS reconnect, call `runtime.hello` before restoring a subscription.
`workspaceKey` names the logical workspace for receipts. `workspaceBinding`
identifies its current filesystem binding. Both are required, opaque and neither grants
access. A change to either stops automatic reattachment until the user opens
the target again. For an unchanged target, subscribe from the saved cursor
and refresh state and pending requests after the replay marker.

If a submit response was lost, check `turn.lookupSubmission` with the original
source and submission ID. A missing receipt can still be in flight. An explicit
retry uses the original `submissionId` and identical input. A normal
`turn.submit` acknowledgement must identify the original session and an
execution. An edit also stays in the original session. Applying a report
targets its saved source. Review and diagnosis replies identify the new report
session in `session.id`. A plan identifies the chosen session in `sessionId`
and the execution in `submission.executionId`. Treat contradictory or
incomplete acknowledgements as unconfirmed and look up the original ID.

Each connection buffers up to 64 outgoing messages and 32 MiB, including
the message being written. The service closes the connection if either limit
is exceeded or a write takes longer than five seconds. Error `-32003` means
the server could not admit a request because the concurrent request limit
was reached.

A WSS client disconnect leaves admitted work running. Closing stdio input or
stopping the service first closes Core admission and cancels active turns, then
joins RPC handlers. The Core shutdown path preserves queued turns and pauses
active turns that have a resumable checkpoint. An RPC `turn.submit` response
that was lost during disconnect or shutdown can be retried with the same
`submissionId`; it returns the original execution ID rather than enqueuing a
second turn. After starting Core again, opening the session lets the queue
drain. Use `turn.recover` to resume a paused turn, or answer its pending
clarification if one remains.

Each frontend can own a separate session while sharing one Core. Frontends that
intentionally use the same `sessionId` also share its history and event stream;
clients should keep their session IDs distinct when they need independent
conversations.

### Offline device receipts

A paired host can expose `device_artifact_digest` through the `device` tool
category. After approval, `runtime.pending` carries an external wait with kind
`device_receipt`. Relay the complete `metadata` JSON to the named device.
It identifies the device key, workspace binding, session, execution, invocation
and one-time request. Only the device operator selects a file. The request
cannot supply a path or a command.

Send the device's signed JSON as the `output` string of `externalWait.complete`,
using the current session and request ID. Do not include `modelOutput` or
`error`. A disconnected device leaves the wait pending. An invalid signature,
changed registration or mismatched request cannot advance the turn. A lost
acknowledgement is reconciled from the existing session, never by issuing a
new tool call. The committed `tool_finished` event carries `tool.deviceReceipt`
as evidence. The model receives the verified device name, digest and byte
count, without the signing key, signature, file path or file contents.

### Joining a live session

When another process owns the session, `runtime.subscribe` returns `session_in_use`.
Request `session.view` with `committedOnly: true` and no subscription ID to read
committed history without acquiring a lease. Repeat the flag for each page.
This view has no live draft, actionable requests or recovery capability.
Subscribe again to acquire control after the owner releases the session.

Subscribe with `fromNow: true` before loading `session.view`. Buffer notifications until the view is installed.
A subscription is ready after both a complete view and `runtime_replay_complete`.
If buffered events invalidate pending decisions, finish refreshing the view before enabling actions.
An unexpected end sends `runtime_stream_failed` while the connection may remain open. Retire that subscription ID,
subscribe again with a new ID, and reload the view. Do not resubmit turns or approval decisions.
Skip durable events through the first page's cursor. For main reply text, apply only consecutive
`sequence` values for the same `streamId`, starting after the draft's sequence. Reload the view on a gap.
A draft is local to the running process. A truncated draft is a preview. Timeline entries with the
same stream identity supersede it. Use `inputId` for submitted messages and `callEntryId` for tool results.
The revision covers the timeline, independently of the live draft and the digest used for history edits.

For incremental refresh, include the active `subscriptionId` on every `session.view` page.
On the first request of a refresh, pass the last fully installed `revision` as `baseRevision`.
Keep the first `replaceFrom` entries and replace everything after them with the returned pages,
including when the suffix is empty. All offsets are absolute. Always apply the new first-page
metadata, even when no entries changed. Continuations use `revision` and `offset` alone
alongside the session and subscription IDs. Discard partial results and restart without a base
if the revision changes during paging. A missing or stale baseline returns a full view starting
at zero. The subscription must belong to this connection and session. Without a subscription,
use full pages, for example for an independent export.

# A2A service

[简体中文](a2a.zh-CN.md) · [Documentation index](README.md) · [On-demand Docker proxy](#on-demand-docker-proxy) · [On-demand Lune A2A container](#on-demand-lune-a2a-container)

`lune --a2a-listen 127.0.0.1:18091` uses workspace permissions by default. `--permission read-only|workspace|auto|full-access` takes effect before the listener starts. Only numeric loopback addresses may omit a token; wildcard addresses, plain hostnames, and non-loopback addresses require `LUNE_A2A_TOKEN`. Clients authenticate with a Bearer token. Remote services are exposed over HTTPS through a trusted reverse proxy.

SendMessage accepts ordered text and JSON data parts. The initial data part reaches the model as user content marked as JSON and is never parsed as a control command. A new task returns the Core session ID as its contextId; later tasks with a valid contextId continue the same workspace session, and unknown IDs are an error. Only one A2A task runs per context at a time.

A request waits at most 15 seconds before returning a task snapshot; disconnecting does not cancel an accepted task, and clients keep polling through GetTask. CancelTask asks Core to interrupt, and the task shows canceled only after Core confirms a terminal state. A normal shutdown stops accepting requests, stops this service's tasks, then closes Core.

Pending interaction state carries data with `kind`, `request_id`, and `payload`. Approval payloads use `tool`, `arguments`, `path_grant` (`path`, `access`), `auto_review_reason`, and `fingerprint`; question payloads carry every question and option under `questions`. Model recovery supplies `failure`, tool recovery supplies `tool` and `arguments`, and MCP interaction supplies `server` and `request`. Continuation messages carry the taskId and must include the matching request_id in data:

```json
{"request_id":"approval-id","decision":"allow_once"}
```

| kind | reply fields |
|---|---|
| approval | decision: allow_once, allow_session, or deny |
| user_question | answers: answer objects keyed by question ID |
| model_recovery | decision: retry or cancel |
| tool_recovery | decision: retry, skip, or cancel |
| user_interaction | response: structured MCP JSON response |

The text yes/allow/approve approves once; only the text allow_session creates a session grant. Structured replies must match the request_id; a single pending question may also be answered with text. A validation or recovery failure keeps the pending state and allows a retry.

Execution blockers that require replanning, budget pauses, and pauses with no mappable interaction end the current A2A task with a structured reason; the Core session and checkpoints remain. A2A never raises the budget or widens authorization on its own, and a host that supports those operations can resume the session.

One process keeps at most 16 non-terminal tasks and 128 terminal tasks; terminal tasks live at most one hour, and cleanup runs on task access, acceptance, and completion. A query after expiry returns task not found. The task index lives in the workspace under `.lune/a2a`, is restored when the service restarts, and reopens confirmed executions through Core's durable sessions. A task whose submission state is unknown is marked failed and requires inspecting the session first. A context maps to a durable Core session, and cleaning up a task never deletes that session.

## On-demand Docker proxy

`deploy/docker-compose.a2a.yml` runs a resident Go proxy that forwards to a native A2A worker started on demand. The proxy serves its own health check and Agent Card; the first authenticated JSON-RPC request starts a loopback-only Lune child process. The external Bearer token terminates at the proxy and is never forwarded to the worker. The proxy unloads the worker only after every observed task is terminal and the service has been idle for an hour; tasks waiting on interaction keep running until they resume or are canceled.

To inspect the same session created by a MoonFei delegation in Lune Web, start `lune web --workspace <workspace> --shared-state` on the same workspace. An A2A task's `contextId` is the Core session ID. Lune Web opens that session with `?sessionId=<contextId>`; both Cores share state, and Core's session lock still prevents concurrent execution of one session.

The working directory is fixed at `/workspace`, bound by default to the Windows host's `D:\WorkSpace`, with `workspace` permissions. The container uses its own Linux configuration and receives the model key through `apiKeyEnv`; never commit `.env` or `deploy/lune-runtime.config.json`. After a restart, active or waiting tasks already confirmed by Core restore their original task ID and context. Submissions Core has not confirmed are marked failed; the proxy does not replay them automatically, and MoonFei hands tasks with an unknown outcome to the user.

## On-demand Lune A2A container

`deploy/docker-compose.a2a.yml` provides a resident lightweight proxy plus a Lune Web workbench over a shared workspace. The proxy publishes the A2A 1.0 Bearer endpoint on a dedicated internal network and starts the native `lune --a2a-listen` worker only when a request arrives. Active or waiting tasks keep the worker running, and it is unloaded only one hour after every task reaches a terminal state. The worker restores the task index from the workspace's `.lune/a2a` and reopens confirmed executions through Core. Tasks whose Core submission state is unknown are marked failed and require inspecting the session; the proxy never replays them automatically.

To open an A2A session from Lune Web on the same workspace, run `lune web --workspace <same workspace> --shared-state`. The Cores share workspace state, and per-session locks still guarantee that two executors never run the same session at once.

First copy `deploy/lune-runtime.config.example.json` to the Git-ignored `deploy/lune-runtime.config.json`, then copy `.env.example` to `.env` and set a random `LUNE_A2A_TOKEN` and `LUNE_DEEPSEEK_API_KEY`. Windows DPAPI configuration cannot be decrypted by a Linux container, so this service uses its own Linux provider configuration. The default working directory binds `D:\WorkSpace:/workspace` and uses only Lune `workspace` permissions; session state is written under `D:\WorkSpace\.lune`, and global settings live in a Compose named volume.

```powershell
docker compose --env-file .env -f deploy/docker-compose.a2a.yml up -d --build
docker compose -f deploy/docker-compose.a2a.yml ps
```

Compose creates the internal `moonfei-lune-a2a` network and publishes no host ports. MoonFei reaches `http://lune-a2a:18091` over that network. Lune Web serves HTTPS with its own access token at `lune-web:18094` on the same network; when Cloudflare Tunnel publishes `lune.paxatra.com`, point the service at `https://lune-web:18094`, set the Host header to `lune.paxatra.com`, and disable origin TLS verification to accept the internal certificate generated when the container starts. Then fill the workbench address into the Lune node under MoonFei's "Settings → External protocol extensions". Both Cores share `/workspace/.lune`; Lune Web uses `--shared-state`, and Core's session lock serializes execution of the same session. The image includes Git, Bash, Go, Python 3, and Java 17/Maven; the Flutter/Android SDK is not included.


When upgrading a deployment that already uses persistent volumes, stop the Lune service first, then run the migration command in a container that mounts the same user volume.

```sh
docker compose -f deploy/docker-compose.a2a.yml stop
docker compose -f deploy/docker-compose.a2a.yml build lune-a2a
docker compose -f deploy/docker-compose.a2a.yml run --rm --no-deps --entrypoint /usr/local/bin/lune lune-a2a migrate --user-data
docker compose -f deploy/docker-compose.a2a.yml up -d
```

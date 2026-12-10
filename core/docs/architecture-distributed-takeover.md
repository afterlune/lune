# Lune Core: zero-dependency single node and cluster crash takeover

[简体中文](architecture-distributed-takeover.zh-CN.md) · [Documentation](../../docs/README.md) · [Host assembly example](#5-host-assembly-example)

This document sets the design boundaries and rollout path for moving `Lune Core` from an embedded single-node agent runtime to a horizontally scalable cluster that can fully take over after a crash.

---

## 1. Two non-negotiable baselines

1. **The single-node shape keeps zero external binary dependencies**: with no external database or middleware configured, `core.New` assembles local SQLite, an in-memory event bus, and in-process execution locks, so one binary works out of the box and fully recovers after a local process crash and restart.
2. **The cluster shape rests on "a crashed worker can be fully taken over without losing information"**: whether a worker restarts on the same node or another healthy worker takes over, session history, queue state, tool approvals, Graph checkpoints, tool-invocation idempotency records, usage, and durable events are never lost, never executed twice, and never overwritten by a split-brained old worker.

---

## 2. The five hard invariants behind "a crash can be fully taken over"

1. **No in-memory source of truth (all durable state in the store)**
   - The queue (`queued_turn_inputs`), steering injections, **tool approvals (`ToolApprovalContinuation` + `graph_resume_inputs`)**, user questions (`UserQuestionContinuation`), Graph checkpoints, tool-invocation idempotency records (`tool_invocations`), durable events with a monotonic `cursor`, session and path grants, goals, usage, and provider-private recovery state (such as Gemini signatures) all live in the storage layer.
   - **Redis/Valkey never holds the only copy**: even if Redis and the worker crash and restart together, no task information is lost — the worker re-reports its heartbeat, the gateway rebuilds routing from durable leases, and clients replay by DB `cursor` to catch up on every durable event.
2. **Approvals and long waits become checkpoints**
   - Tool approvals, like user questions, suspend and persist through `luneGraph` `graph.Wait` + Continuation instead of blocking on goroutines and in-process maps.
   - While waiting for approval the worker exits immediately and frees its concurrency slot; whether the approval happens after a local restart or hours later on another healthy worker routed by the gateway, the run resumes seamlessly from the checkpoint.
3. **Single source of truth plus `lease_epoch` fencing (no zombie writes)**
   - In cluster mode, session state and `luneGraph` checkpoints share one PostgreSQL database that supports ACID transactions. Every transfer of task ownership increments `lease_epoch` monotonically.
   - Every durable write path (queue advancement, checkpoint commit, tool-result persistence, durable event append) verifies `lease_epoch`, so late writes from a worker that lost ownership are rejected at the database level instead of relying on Redis lock-timeout assumptions.
4. **Idempotent tool side effects and streaming attempt isolation**
   - A `Completed` tool reuses its persisted output (`Recovered: true`) and never runs twice; a tool still `Running` at crash time becomes `Unknown` and is decided by the recovery policy.
   - When a worker crashes mid-stream, the takeover's retry carries an independent `RequestID` (distinct from `TaskID`/attempt) so frontends never confuse the two half-streams.
5. **An explicit split between `stateless` and `workspace-bound` takeover**
   - **`stateless` (model plus remote API / remote MCP)**: no local file state, so any healthy worker can take over after a crash and the cluster scales horizontally.
   - **`workspace-bound` (local working tree, command sandbox, stdio MCP)**: cross-node takeover requires the workspace to live on a shared durable volume or an external sandbox; when it depends on local disk, routing waits for the same node to restart by `workspace_affinity` rather than pretending a diskless migration is possible.

---

## 3. Layering and the four `Lune Core` extension points

```text
                        clients / TUI / business systems
                                     |
                                     v
        +--------------------------------------------------+
        |        Gateway (stateless ingress and routing)   |
        |  - state routing and LB from Redis routing table |
        |    and worker load                              |
        |  - streaming deltas + durable replay by cursor   |
        |  - write approvals/questions to DB, interrupt    |
        +-------------------+------------------+-----------+
                            |                  |
       hot coordination (disposable) |          | durable truth (strong)
                            v                  v
              +----------------------+  +-----------------------------+
              |  Redis / Valkey      |  |  PostgreSQL (cluster)/SQLite|
              |  - worker heartbeat  |  |  - sessions / queued_turns  |
              |  - session->worker   |  |  - graph_checkpoints        |
              |  - streaming pub/sub |  |  - tool_invocations         |
              |  - durable wakeups   |  |  - graph_resume_inputs      |
              |  - realtime interrupt|  |  - runtime_events (cursor)  |
              +----------+-----------+  |  - lease_epoch (fencing)    |
                         ^              +--------------+--------------+
                         |                             ^
                         +-------------+---------------+
                                       |
               +-----------------------+-----------------------+
               |                                               |
               v                                               v
    +-----------------------+                       +-----------------------+
    | Worker 1 (Lune Core)  |                       | Worker N (Lune Core)  |
    | - PG + Redis adapters |                       | - PG + Redis adapters |
    | - local exec handles  |                       | - local exec handles  |
    | - luneGraph state     |                       | - luneGraph state     |
    +-----------------------+                       +-----------------------+
```

`Lune Core` keeps the "abstract core + default assembly + host override" shape. The core package never imports a PG or Redis client directly; the configuration layer exposes four extension points that all have defaults:

1. **`SessionStore`**: local SQLite (`sessions.db`) by default; clusters override it with the PostgreSQL implementation.
2. **`GraphStore` (`graph.Store[agentgraph.State]`)**: local SQLite (`executions-v2.db`) by default; clusters override it with a PostgreSQL implementation sharing the `SessionStore` database and transactions.
3. **`EventBroker`**: the in-process `sessionEventHub` by default; clusters override it with Redis Pub/Sub (live model deltas plus durable-event wakeups).
4. **`LeaseGuard` / `ControlChannel`**: local `FileLock` plus in-memory `taskCancels` by default; clusters override them with `lease_epoch` write validation and cross-process cancel/steering notifications.

---

## 4. Rollout path and boundary closure

> **The Core module closes out at Phase 3**: `Lune Core` focuses on the embedded agent runtime core (Phase 1), the zero-dependency public storage/event/lease contracts (Phase 2), and the separately versioned PostgreSQL / Redis cluster adapter submodules (Phase 3). The outer stateless gateway, multi-worker scheduling, heartbeat operations, and business traffic routing (the original Phase 4) belong to an outer host such as `moonfei/go-host` or a custom gateway service.

| Phase | Scope | Status | Delivery and acceptance summary |
| :--- | :--- | :--- | :--- |
| **Phase 1: remove in-memory state (full crash takeover)** | `Lune Core` only | ✅ Done | Tool approvals became `ToolApprovalContinuation` + `GraphResumeInputs` (freeing execution slots); the `steeringExecutions` memory dependency was removed; retried requests carry a distinct `RequestID`; verified end to end by `internal/runtime/crash_takeover_test.go` |
| **Phase 2: storage and event interfaces** | `Lune Core` only | ✅ Done | Extracted the zero-dependency public contract package `storage` (`SessionStore`, `GraphStore`, `EventBroker`, `LeaseGuard`, `ControlChannel`) and exposed injection through `core.Config`; kept the default SQLite plus in-memory assembly; verified by `internal/runtime/pluggable_storage_test.go` |
| **Phase 3: standalone PG + Redis cluster adapters** | Separate optional submodules | ✅ Done | Added the standalone `go.mod` submodules `adapters/postgres` (single-database schema plus `lease_epoch` fencing at the DB level) and `adapters/redis` (Pub/Sub `EventBroker`/`ControlChannel` plus `WorkerRegistry` hot routing); the root `go.mod` gained no external dependency; verified with `-race` unit tests and integration tests against real PostgreSQL 18.4 / Valkey 8.0 containers |
| **Phase 4: outer gateway and worker routing** | Outer host project | ⏭ Host-owned | Not implemented inside Core; a host can reuse `adapters/postgres` (durable truth plus `lease_epoch` enforcement) and `adapters/redis` (`WorkerRegistry` + `Broker`) to build its own multi-worker gateway and scheduler |

---

## 5. Host assembly example

1. **Single-node zero-dependency mode** (no PG / Redis submodules, one binary):

```go
engine, err := core.New(core.Config{
    Workspace: workspaceDir,
    StateDir:  stateDir,
})
```

2. **Cluster worker mode** (with `adapters/postgres` + `adapters/redis`):

Install the adapters in the host's Go module:

```sh
go get github.com/afterlune/lune/core/adapters/postgres@latest
go get github.com/afterlune/lune/core/adapters/redis@latest
```

```go
pgStore, err := postgres.Open(ctx, postgres.Config{
    DSN:      postgresDSN,
    WorkerID: workerID,
})
broker, err := redis.New(redis.Config{
    Addr: redisAddr,
})

engine, err := core.New(core.Config{
    Workspace:      workspaceDir,
    StateDir:       localScratchDir,
    SessionStore:   pgStore,
    GraphStore:     pgStore.GraphStore(),
    LeaseGuard:     pgStore,
    EventBroker:    broker,
    ControlChannel: broker,
})
```

An outer gateway and node scheduler can use `redis.NewWorkerRegistry(...)` to maintain worker heartbeat/load placement and the `epoch` CAS hot-routing cache, and combine `broker.Subscribe` with `SessionRuntime.SubscribeEvents(ctx, cursor)` for live streams plus database replay.

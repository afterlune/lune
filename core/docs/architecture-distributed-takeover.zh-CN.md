# Lune Core 单机零依赖与集群崩溃接管架构设计

[English](architecture-distributed-takeover.md) · [文档索引](../../docs/README.md) · [宿主装配示例](#5-宿主装配示例)

本文档确立 `Lune Core` 从“单机嵌入式 Agent 运行时”向“集群可水平扩展且崩溃可完整接管”演进的设计边界与实施路线。

---

## 1. 两条不可动摇的架构基线

1. **单机形态保留二进制 0 外部依赖**：不配置任何外部数据库或中间件时，`core.New` 默认装配本地 SQLite、内存事件总线和进程内执行锁，单个二进制即可开箱即用，并在本机进程崩溃重启后完整恢复运行。
2. **集群形态以“Worker 崩溃后可完整接管、不丢信息”为基础**：无论 Worker 崩溃后在本节点重启，还是由另一台健康 Worker 接替推进，会话历史、队列状态、工具审批、Graph 检查点、工具调用幂等记录、用量和持久事件均不丢失、不重复执行副作用、不发生旧 Worker 脑裂覆盖。

---

## 2. 保证“崩溃可完整接管”的 5 条硬不变量

1. **零内存真相源（All Durable State in Store）**
   - 队列（`queued_turn_inputs`）、steering 注入、**工具审批（`ToolApprovalContinuation` + `graph_resume_inputs`）**、用户问答（`UserQuestionContinuation`）、Graph 检查点、工具调用幂等记录（`tool_invocations`）、带单调 `cursor` 的持久事件、会话授权与路径授权、Goal、用量以及模型协议私有恢复状态（如 Gemini 签名），全部持久化在存储层。
   - **Redis/Valkey 绝不持有唯一副本**：即使 Redis 与 Worker 同时崩溃重启，任务信息零丢失——Worker 重报心跳，网关由持久租约重建路由，客户端凭 DB `cursor` 回放补齐所有持久事件。
2. **审批与长等待彻底 Checkpoint 化**
   - 工具审批与用户问答一样通过 `luneGraph` `graph.Wait` + Continuation 挂起并持久化，不再用 goroutine 和进程内存 map 阻塞等待。
   - 等待审批期间 Worker 立即退出释放并发槽位；无论审批发生在本机重启后，还是跨小时由网关路由至另一台健康 Worker，均能无缝从检查点续跑。
3. **单一真相源 + `lease_epoch` Fencing（防僵尸 Worker 脏写）**
   - 集群模式下，会话状态与 `luneGraph` Checkpoint 共用同一个支持 ACID 事务的 PostgreSQL 数据库。每次任务所有权被接管时单调递增 `lease_epoch`。
   - 所有持久写路径（队列推进、Checkpoint Commit、工具结果落盘、持久事件追加）均校验 `lease_epoch`，从数据库层面拒绝对失权旧 Worker 的迟到写回，而不依赖 Redis 锁的超时假设。
4. **工具副作用幂等边界与流式 Attempt 隔离**
   - `Completed` 工具直接复用已持久化的输出（`Recovered: true`），绝不重复执行；崩溃时尚处于 `Running` 的工具转入 `Unknown` 并交由恢复策略决断。
   - 模型流式输出中途 Worker 崩溃后，接管方重试发起的新一次模型请求携带独立的 `RequestID`（区分 `TaskID` / attempt），避免前端混淆前后两次半截流。
5. **明确区分 `stateless` 与 `workspace-bound` 的接管边界**
   - **`stateless`（纯模型 + 远程 API / 远程 MCP）**：无本地文件状态，任意 Worker 崩溃后可由任意健康 Worker 接管并水平扩缩容。
   - **`workspace-bound`（涉及本地工作树/命令沙箱/stdio MCP）**：跨节点接管的前提是工作区位于共享持久化卷或外置 Sandbox；若依赖单机本地磁盘，则按 `workspace_affinity` 路由等待同节点重启接管，不做虚假的无盘漂移。

---

## 3. 分层职责与 `Lune Core` 四大扩展点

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

`Lune Core` 保持“抽象核心 + 默认装配 + 宿主覆盖”，核心包绝不直接引入 PG 或 Redis 客户端，仅在配置装配层暴露 4 个带默认实现的扩展点：

1. **`SessionStore`**：默认本地 SQLite（`sessions.db`）；集群覆盖为 PostgreSQL 实现。
2. **`GraphStore`（`graph.Store[agentgraph.State]`）**：默认本地 SQLite（`executions-v2.db`）；集群覆盖为与 `SessionStore` 同库同事务的 PostgreSQL 实现。
3. **`EventBroker`**：默认进程内 `sessionEventHub`；集群覆盖为 Redis Pub/Sub（实时模型 delta + 持久事件落盘唤醒）。
4. **`LeaseGuard` / `ControlChannel`**：默认本地 `FileLock` + 内存 `taskCancels`；集群覆盖为 `lease_epoch` 写校验与跨进程取消/steering 实时通知。

---

## 4. 实施路线与边界收口

> **Core 模块在 Phase 3 收口**：`Lune Core` 聚焦嵌入式 Agent 运行时核心（Phase 1）、零依赖公共存储/事件/租约契约（Phase 2）以及独立可选 PostgreSQL / Redis 集群适配器子模块（Phase 3）。外层无状态接入网关、多 Worker 调度、心跳运维与业务流量路由（原 Phase 4）由外层宿主（如 `moonfei/go-host` 或自定义网关服务）按需装配实现。

| 阶段 | 范围 | 状态 | 交付与验收摘要 |
| :--- | :--- | :--- | :--- |
| **Phase 1：单机去内存态（崩溃完整接管）** | 仅 `Lune Core` | ✅ 已完成 | 工具审批改为 `ToolApprovalContinuation` + `GraphResumeInputs`（释放执行槽位）；解除 `steeringExecutions` 内存依赖；区分重试请求的 `RequestID`；通过 `internal/runtime/crash_takeover_test.go` 闭环验证 |
| **Phase 2：`Lune Core` 存储与事件接口化** | 仅 `Lune Core` | ✅ 已完成 | 抽出零外部依赖公共契约包 `storage`（`SessionStore`、`GraphStore`、`EventBroker`、`LeaseGuard`、`ControlChannel`）并在 `core.Config` 开放注入；保留默认 SQLite + 内存装配；通过 `internal/runtime/pluggable_storage_test.go` 验证 |
| **Phase 3：独立 PG + Redis 集群适配器** | 独立可选子模块 | ✅ 已完成 | 新增独立 `go.mod` 子模块 `adapters/postgres`（单库全量表 + `lease_epoch` DB 级 Fencing）与 `adapters/redis`（Pub/Sub `EventBroker`/`ControlChannel` + `WorkerRegistry` 热路由），根 `go.mod` 零新增外部依赖，已通过 `-race` 单测与 PostgreSQL 18.4 / Valkey 8.0 真实容器集成测试 |
| **Phase 4：外层 Gateway / Worker 路由调度** | 外层宿主工程 | ⏭ 交由宿主层 | 不在 Core 模块内实现；宿主层可直接复用 `adapters/postgres`（持久真相 + `lease_epoch` 强一致保护）与 `adapters/redis`（`WorkerRegistry` + `Broker`）构建自己的多 Worker 网关与调度器 |

---

## 5. 宿主装配示例

1. **单机零依赖模式**（不引入 PG / Redis 子模块，单二进制运行）：

```go
engine, err := core.New(core.Config{
    Workspace: workspaceDir,
    StateDir:  stateDir,
})
```

2. **集群 Worker 模式**（引入 `adapters/postgres` + `adapters/redis`）：

在宿主的 Go 模块中安装适配器：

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

外层网关与节点调度器可使用 `redis.NewWorkerRegistry(...)` 维护 Worker 心跳/负载选址与 `epoch` CAS 热路由缓存，并通过 `broker.Subscribe` / `SessionRuntime.SubscribeEvents(ctx, cursor)` 组合实时流与按库回放。

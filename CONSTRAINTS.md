# CONSTRAINTS.md — 约束与验证门禁 / Constraints and Gates

[设计准则](AGENTS.md) · [贡献流程](CONTRIBUTING.md) · [交互约定](TUI.md) · [工程维护](docs/maintenance.md)

本文件只写**可验证的约束**：每条约束都有编号、代码位置和守护它的测试。设计哲学与取舍理由见 [AGENTS.md](AGENTS.md)，两者冲突时以 `AGENTS.md` 为准。

总原则：**能在代码里判定的，不要留给模型判断。** 规则与提示词是最后手段，且必须有用例证明它确实改善了行为。

## 1. 持久化与执行

- **C1 先落库，再执行工具。** 工具调用前必须成功写入 `StartToolInvocation`；写入失败时工具不得执行，错误以 `ErrToolInvocationPersistence` 返回。位置：[tool_recovery.go](core/internal/runtime/tool_recovery.go)。守护：[fault_injection_test.go](core/internal/runtime/fault_injection_test.go)。
- **C2 先落库，再执行审批。** 审批决定必须经 `AdmitToolApproval` 持久化后才可推进任务；写入失败必须保持 pending，不能「先执行后补写」。位置：[core_tasks.go](core/internal/runtime/core_tasks.go)。守护：同上。
- **C3 会话状态向后兼容。** `ConversationState` 新增字段一律 `omitempty`，缺失时的语义必须与旧版本一致（`nil` 不能等于「空集合」）。位置：[runtime_context.go](core/internal/agentgraph/runtime_context.go)。守护：[cache_regression_test.go](core/internal/agentgraph/cache_regression_test.go)。
- **C4 同一 `call_id` 至多执行一次。** 重试、恢复、崩溃接管路径都必须幂等，重复的调用返回已保存的结果而不是重新执行。位置：[tool_recovery.go](core/internal/runtime/tool_recovery.go)。守护：[crash_takeover_test.go](core/internal/runtime/crash_takeover_test.go)。
- **C5 状态只经 store 变更。** 队列、恢复输入、后台命令状态不得存在「内存里先改、事后补写」的路径。

## 2. 上下文与前缀（成本约束）

- **C6 历史只追加。** 压缩是唯一允许改写历史的路径，且改写后必须使版本前进。位置：[compaction.go](core/internal/agentgraph/compaction.go)。
- **C7 已声明的工具定义只增不减。** 这里指**已经进入历史与请求前缀的工具定义**不得消失或改写；**当前可调用集合**仍可因权限收紧而缩小。Normal ↔ Plan 模式切换不改写可见工具集以保住请求前缀与缓存；收缩仅在权限档位收紧时发生，客户端保证收缩体现在本次请求的可调用集合里；它是否影响缓存复用取决于供应商如何构造前缀（见 C11、C12），因此这类收缩必须作为显式变更说明，不得静默发生。`SelectedTools` 必须跨任务保留，否则新任务会重新展开整类工具并击穿前缀。位置：[tool_visibility.go](core/internal/agentgraph/tool_visibility.go)、[runtime_context.go](core/internal/agentgraph/runtime_context.go)。守护：[cache_regression_test.go](core/internal/agentgraph/cache_regression_test.go)。
- **C8 指令与系统消息在会话内字节稳定。** 改动这类文本必须附 `first_request_miss_tokens` 的前后对比。位置：[model_node.go](core/internal/agentgraph/model_node.go)。
- **C9 输出预算不可绕过。** 单次工具输出预算（命令输出 64 KB、可选配置 `runtime.commandOutputMaxLines`，默认不限行数；通用模型工具输出 50 KB）是硬约束，不再对每轮并行工具输出施加 256 KB 合计上限，新增工具与调用路径必须复用同一套裁剪逻辑。位置：[truncate.go](core/internal/tool/truncate.go)。守护：[truncate_test.go](core/internal/tool/truncate_test.go)（`TestTruncateOutput*`）、[parallel_tools_test.go](core/internal/agentgraph/parallel_tools_test.go)。

## 3. Provider 能力边界

- **C10 服务端压缩只对官方 OpenAI 与 ChatGPT 登录可用。** 其余端点返回 404/405/501 或 5xx 时一律视为「不支持」并降级本地压缩，不得让 `/compact` 直接失败。位置：[responses_provider.go](core/adapters/responses/responses_provider.go)。守护：[responses_provider_test.go](core/adapters/responses/responses_provider_test.go)。
- **C11 增量续传只对 ChatGPT 登录可用。** 其他 provider 每轮全量上行，因此前缀稳定性优先于单次请求体积。
- **C12 缓存键只对官方端点可用。** `prompt_cache_key` 与 `session-id` / `thread-id` 只发给 ChatGPT 登录与 `api.openai.com`，不得为第三方伪造。

## 4. 交互模式

- **C13 Plan 模式按需出计划并强制只读隔离边界。** Normal 下 Workspace 和 Auto 默认离线，命令联网单独申请。Plan 下禁止命令联网提权（见 `TestOfflineCommandAndNetworkEscalation`）。 Plan 模式安全边界优先于权限档位（含 `full-access`）：可见工具列表保持不变以保住缓存（C7），执行期硬拦截 `ToolPermissionWorkspaceWrite` 与宿主机敏感凭据读取，且内置 `command` 强制在工作区只读、无网/无宿主机 Socket、独立 `$TMPDIR` 可写、隔离 `$HOME` 的 OS 沙箱中运行（Linux 优先 Bubblewrap + Landlock + seccomp，不可用时回退至经验证的 Landlock + seccomp；无沙箱能力时 fail-closed 拒绝）；只有「需要改动工作区」的请求才产出 `<proposed_plan>`，纯提问、解释、诊断直接回答。位置：[protected_paths.go](core/internal/tool/protected_paths.go)、[command.go](core/internal/tool/command.go)、[registry_execution.go](core/internal/tool/registry_execution.go)、[model_node.go](core/internal/agentgraph/model_node.go)。守护：[protected_paths_test.go](core/internal/tool/protected_paths_test.go)、[plan_shell_policy_test.go](core/internal/tool/plan_shell_policy_test.go)、[permissions_test.go](core/internal/tool/permissions_test.go)、[agent_instructions_test.go](core/internal/agentgraph/agent_instructions_test.go)。
- **C14 指令文本是契约。** 任何提示词改动都必须有断言测试，禁止只改字符串不留证据。

## 5. 验证门禁（Definition of Done）

- **C15 新增持久化字段 → 跨任务 + 跨重启测试。**
- **C16 并发或共享状态改动 → `-race` 通过 + 不变量断言。**
- **C17 失败路径 → 故障注入测试。** 存储失败、5xx、流中断、进程被杀都要有对应用例；可复用 `faultySessionStore`（[fault_injection_test.go](core/internal/runtime/fault_injection_test.go)）。
- **C18 不可信输入的解析 → fuzz 目标。** 现有先例：[sse_fuzz_test.go](core/internal/modeltransport/sse_fuzz_test.go)。
- **C19 发版前全绿。** `go vet`、`go test`、`-race` 三件套；CI 定义见 [core.yml](.github/workflows/core.yml) 与 [lune.yml](.github/workflows/lune.yml)。
- **C20 可替换实现必须走槽位。** 替换 Core 存储、沙箱、压缩、调度、指令、上下文、重试、权限实现时，必须经 [ext.Slot](core/internal/ext/slot.go) 登记，带 owner 与能力声明；禁止直接赋值绕过。启动时 `Config.Require` 不满足必须失败，不得降级运行。

## 6. 禁止事项

- 不得静默扩大可见工具集合（扩集合等于改前缀）。
- 不得在回复文本里写入未持久化的状态，让用户看到「已完成」但会话里没有。
- 不得依赖 `go.work` 之外的构建假设：根 [go.mod](go.mod) 固定的是已发布的 Core 版本，本地 Core 改动只有工作区生效，见 [go.work](go.work)。
- 不得把启发式（token 估算、压缩选择、缓存命中预估）当成契约或断言依据。

## 7. 约束与守护者对照

| 约束 | 守护者 |
|---|---|
| C1、C2、C5、C17 | [fault_injection_test.go](core/internal/runtime/fault_injection_test.go) |
| C6 | [后台压缩前缀校验、追加消息与回退](core/internal/agentgraph/background_compaction_test.go) |
| C3、C7 | [cache_regression_test.go](core/internal/agentgraph/cache_regression_test.go)（含跨任务子集用例） |
| C1、C4 | [流式读取落库](core/internal/runtime/stream_reads_test.go)、[并发顺序、指令与流中断](core/internal/agentgraph/stream_reads_test.go) |
| C4、C15 | [crash_takeover_test.go](core/internal/runtime/crash_takeover_test.go) |
| C8、C13、C14 | [agent_instructions_test.go](core/internal/agentgraph/agent_instructions_test.go) |
| C9 | [truncate_test.go](core/internal/tool/truncate_test.go)、[parallel_tools_test.go](core/internal/agentgraph/parallel_tools_test.go) |
| C10 | [responses_provider_test.go](core/adapters/responses/responses_provider_test.go) |
| C11、C12 | [docs/tui-core.md](docs/tui-core.md) 的能力矩阵（文档约束，靠评审守） |
| C18 | [sse_fuzz_test.go](core/internal/modeltransport/sse_fuzz_test.go)、[web_fuzz_test.go](core/internal/tool/web_fuzz_test.go)、[stream_fuzz_test.go](core/adapters/chatcompletions/stream_fuzz_test.go) |
| C19 | [core.yml](.github/workflows/core.yml)、[lune.yml](.github/workflows/lune.yml) |
| C20 | [extensions_test.go](core/internal/runtime/extensions_test.go)、[slot_test.go](core/internal/ext/slot_test.go) |

## 8. 变更记录

破坏性变更在此登记：日期、影响的约束编号、迁移方式。

| 日期 | 约束 | 变更 | 迁移 |
|---|---|---|---|
| 2026-12-10 | C3 | `ConversationState` 新增 `selected_tools` | 旧快照缺失该字段即视为「整类工具」，无需迁移 |
| 2026-12-10 | C10 | 服务端压缩 5xx 归入「不支持」并降级本地 | 无需配置变更；如需强制服务端压缩，仅限官方 OpenAI / ChatGPT |
| 2026-12-10 | C7 | 措辞澄清：「已声明的工具定义」与「当前可调用集合」是两件事；权限收紧只保证收缩生效，是否影响缓存复用以供应商前缀构造为准 | 无行为变更，仅文档 |
| 2026-12-13 | C3 | `agentgraph.State` 新增 `response_text`、`allowed_tools`、`pending_external_wait`、`external_wait_result`、`external_wait_ready` 等 `omitempty` 字段 | 旧快照缺失字段即保持默认行为，无需迁移 |
| 2026-12-14 | C9 | 移除每轮 256 KB 批量工具输出限制；工具输出最大行数默认改为不限（`0`），命令输出支持通过 `runtime.commandOutputMaxLines` 可选配置行数上限 | 无需配置变更；保留单次命令 64 KB 与通用工具 50 KB 字节上限 |
| 2026-12-14 | C7、C13、C14 | Plan 模式改为 Codex 式协作模式：不再基于 `ReadOnly` 元数据隐藏或硬禁工具（包括 `command`），工具可见性与沙箱由当前权限档位独立控制；在 `taskInstructions` 中以规划规则约束非变更探索与 `<proposed_plan>` 输出 | 如需在规划期间于操作系统层硬阻止写入和命令，可切换 `/permissions read-only` |
| 2026-12-15 | C7、C13、C14 | 移除 `escalate`，确立 Plan 安全边界优先于权限档位（fail-closed 无静默降级 + 凭据读取拦截）；Linux 接入 Bubblewrap + Landlock + seccomp 并诚实报告降级能力；新增文件/沙箱两层 Protected Paths（含 git worktree 共享目录与自定义 `hooksPath`）；新增高危数据库/卷销毁命令独立强制人工确认；TUI/CLI 默认权限档位改为 `auto` | 无需 `escalate`；Normal 下不可逆删库/清卷命令会独立触发单次人工确认 |

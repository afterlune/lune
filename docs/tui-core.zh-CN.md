# Core 驱动的 TUI

[English](tui-core.md) · [文档索引](README.md) · [运行时边界](#运行时边界) · [状态归属](#状态归属) · [构建与运行](#构建与运行)

命令入口把进程装配交给 `internal/app`。应用选择行式 CLI（`internal/cli`）或 Bubble Tea 界面（`internal/tui`），创建一个 Core 客户端，并在所选前端退出后关闭它。两个前端都是 Core 的宿主，都不运行 agent 循环，也不拥有工具执行。

界面设计、布局、快捷键与交互生命周期的详细规范见根目录的 [TUI.md](../TUI.md)。

## 运行时边界

- `internal/tui` 通过 Core 客户端完成工作区与会话管理。
- `SessionRuntime` 负责单个会话的轮次提交、等待、事件、中断、恢复与用户决策。
- `Run` 启动草稿会话：启动 TUI 或执行 `/new` 都不会持久化任何内容，第一条提交的消息才创建 Core 会话（应用延后的标题/模型/推理强度选择），随后打开其运行时。Core 事件再被投影到 Bubble Tea 视图。
- 行式 CLI 在 `internal/cli` 中负责提示输入、命令、键盘中断与审批提示；它使用同一套会话运行时 API。
- `internal/tui` 保持为单个包，因为其更新循环与视图共享私有模型状态；源文件按命令域、运行时事件、模型状态、转录渲染、面板与模态拆分。

交互式 TUI 持有终端的备用屏幕，因此转录、输入区和状态栏位置固定。

## 状态归属

`tuiModel` 只保留跨域状态（会话身份、任务运行态、任务卡片）。其余状态都放在只有一个写入者的值类型里，改动时不必在多个文件里追同一个数字：

| 归属 | 文件 | 持有内容 |
| --- | --- | --- |
| `sessionUsage` | `internal/tui/usage.go` | 会话累计用量、上下文窗口、最后一次主 Agent 请求、压缩标记、生成速度 |
| `viewCache` | `internal/tui/view_cache.go` | 已渲染条目块、行范围，以及两个过期标记（`cachedDirty` 需要重渲染，`transcriptDirty` 只需重新拼装） |
| `modalState` | `internal/tui/modal_state.go` | 全部浮层（快捷键、agents、sessions、memory、MCP、主题/模型/权限/推理强度选择器、进程、pager、diff），提供 `active()`、`open()` 与 `close()` |
| `composerState` | `internal/tui/composer_state.go` | 输入框、自动补全弹窗、`@` 文件扫描、提示历史、选区与复制反馈 |
| `runState` | `internal/tui/run_state.go` | 运行标志、Core 任务快照、队列、等待记账、流式缓冲、恢复冻结 |

这套拆分带来以下规则：

- 用量数字只通过 `sessionUsage` 的方法写入（`applyTotals`、`applyLeadRequest`、`addEventUsage`、`setContextWindow`、`setSpeed`、`beginCompaction`、`finishCompaction`、`resetCompaction`、`applyCompactResult`）；`loadSessionSnapshot` 与 `refreshSessionUsageSnapshot` 共用这些方法，恢复会话时一次就能渲染出最终页脚。
- 同时最多只开一个浮层。打开浮层调用 `modalState.open()`，它会关闭上一个，因此按键路由（`handleKeyPress`）与布局（`overlaySection`）不可能不一致。
- `overlaySection` 是浮层与任务卡片的唯一有序列表；它同时返回渲染文本与预留高度，布局不会再出现"量的是一个面板、画的是另一个"。
- 推理强度选择器归属 `tuiModel` 而不是 `modalState`，进行中的 MCP 授权是状态面板：两者按同一顺序渲染，但都不会从待处理的问答或审批手里抢走键盘。
- 斜杠命令元数据（名称、帮助文案、目标前端、是否需要会话、任务运行中是否可用）位于 `internal/slashcmd`；两个前端都从那里生成表格，本地只保留派发与子命令规则。

## 问答、审批与执行记录

- **用户问答（`ask_user`）**：输入区上方的交互卡片，提供单选式选项与自由文本。`Up`/`Down` 选择选项；`Left`/`Right` 浏览问题但不循环、不确认，并保留每个问题的选择、自定义答案与备注。`Enter` 确认当前答案并前进到下一个未确认问题；修改已确认答案需要再次确认。只有当所有问题都确认后，答案才按问题顺序一并提交。Core 接受答案期间整批保持可见；失败时保留草稿以便重试。精确的等待标识与任务尝试代数可防止延迟到达的暂停通知重新打开已作答的批次。
- **Agent 状态**：当有效委派上限禁止子 Agent 时，页脚显示 `disabled`；否则显示活动 worker 与调度并发度（`parallel`）。`/status` 与 `/context` 区分并行容量、每个 Agent 的累计子 Agent 数与递归深度。`runtime.maxParallelAgents: 0` 表示继承调度器默认值；而 `runtime.maxTeamChildrenPerAgent: 0` 在没有正数宿主/任务覆盖时禁用委派。
- **工具执行记录**：按时间排列的工具卡片，以及运行中或手动展开的工具轮次里的每一步，都会显示 3 行预览与运行中的耗时徽标。成功的输出预览前 3 行；运行中或失败的输出预览后 3 行，让实时进度与错误摘要保持可见。点击卡片或步骤可就地展开完整输出，或执行 `/detail` 打开完整输出 pager。展开的轮次底部还有一行 `⌃ Show less`，从底部折叠该块；`Ctrl+O` 展开或折叠转录中的所有轮次，但不影响单步展开状态。文件编辑预览前 3 行 diff，展开后显示完整 diff。
- **模型叙述与推理**：轮次进行中的模型文本按主色正文渲染，前面是加粗的 `•` 标记，与最终回答一致；推理内容保持弱化斜体（`Thought for Xs`，默认折叠）。只有已注册的斜杠命令会被派发；其它仅以 `/` 开头的输入（例如粘贴的绝对路径）都作为普通提示提交。
- **实时转录**：助手、推理与子 Agent 输出在流式期间留在主滚动转录中，不占用单独的固定高度条带。视图跟随底部时，实时块由保留的尾部（最近 32 行源文本）渲染，稳定历史行与命中范围独立缓存，视口一次只取一屏，因此长回复不会因为每个 token 就重渲染整段 Markdown；滚动、选择、出现计划或轮次结束时才固化完整消息。属于运行中执行的工具轮次会保持展开，直到该执行结束，除非用户手动折叠。
- **长任务可观测性**：终端标题用纯文字（`running`、`waiting`、`paused`）表示任务状态而不是图标，标签页也能看出后台进度。滚出屏幕的提示条、页脚状态徽标、常驻队列条与检查点横幅同样使用纯文字：终端画布中不出现彩色 emoji，但保留 `✓`、`!`、`↓` 这类排版符号。出现决策卡片时响一次终端铃，运行至少 10 秒的轮次结束时再响一次；滚出屏幕的提示条还会显示运行中、暂停、完成、失败或取消状态。
- **工具审批**：当权限档位要求用户同意才能执行 shell 命令或修改文件时出现的交互卡片。
- **计划评审**：完成的、具体的 `<proposed_plan>` 可以在普通模式或 Plan 模式下选择同上下文或新上下文实施。完整计划与周边助手文本一起就地内联显示，流式、完成与历史恢复时顺序一致；只有用户轮次之间用整宽分隔线。空占位或仅省略号的占位不会打开评审控件。评审选项按终端宽度换行。实施使用当前选中的权限并退出 Plan 模式。已批准的计划仍然归档；执行状态来自 Core，不做步骤完成度推断。
- **模型恢复（`ActiveRecovery`）**：模型限流或超时时的琥珀色交互卡片，提供重试（`Enter`）或放弃（`Esc`）。
- **键盘快捷键**：速查表模态（`?` 或 `/shortcuts`），三列布局（Compose、Session、Transcript）。
- **会话管理**：通过 `/sessions`、`/resume [prefix]`、`/rewind [N]`、`/clear` 与 `/title [name]` 提供完整生命周期支持。`/resume` 切换会话但不启动模型轮次。中断任务后，发送后续消息即可从该对话开始新轮次；已保存的暂停检查点被丢弃而不是直接续跑。`/new` 回到未保存的草稿会话，会话级命令在首条消息创建会话前会报告 `No session yet — send a message first.`。切换会话时立即渲染存储的快照；持久事件回放只用于补充工具与子 Agent 细节——任务状态、用量、审批与问答来自快照加上 Core 的 `State`/`PendingRequests`，因此页脚指标不会抖动——回放结束时转录只重渲染一次：Core 的回放完成事件结束冻结，看门狗则在三秒内没有收到任何内容时判定回放结束，避免缺失完成事件导致视图一直冻结。
- 使用 `/rewind` 搜索任意用户消息，包括压缩前的消息。按 Enter 预览，再按 Enter 确认，Esc 返回。TUI 会把选中的消息放回输入框，重新发送前请检查附件。CLI 显示带编号的列表。两个终端都支持 `/rewind to 5` 直接移除第 5 轮及之后的所有轮次，`/rewind 2` 直接移除最近两轮，`/rewind preview 2` 只预览。工作区文件保持原样。
- **上下文压缩**：启用 `serverCompaction: true` 后，内置 Responses 适配器仅对 OpenAI 官方端点或经认证的 ChatGPT 端点使用服务端压缩。其他端点直接使用本地摘要。`/compact` 使用 provider 的独立 Responses 压缩端点；若端点明确报告不支持，则回退本地压缩。自动压缩发送 `context_management`，当 provider 在配置阈值处拒绝或忽略时切换到本地压缩。本地压缩保留按当前请求大小确定、上限为可用上下文窗口 16% 的最近完整轮次尾部，对过大的近期工具结果按 call ID 摘要，并用结构化交接摘要替换更早的历史。如果摘要未达目标但仍把请求压到硬上下文预算之下，Core 保留该最佳结果，并单独报告未达标与 server 能力回退。手动压缩期间页脚显示 `Context: compacting…/<window>`，终端标题显示 `compacting · `，滚动提示显示 `Compacting <dur>`，此时再次 `/compact` 或发送新消息都会被拒绝，且 `Esc` 不能取消。CLI 与 TUI 都会报告手动压缩用的是 provider 还是本地摘要；provider 结果不会宣称端点未返回的压缩后 token 数。
- **排队轮次**：任务运行中输入的内容会作为 steering 输入交给 Core，在当前工具调用轮次之后、下一次模型请求之前注入。如果最终回答已经在生成，则先让它完成；后续输入随后在 Core finalize 任务前注入，因此计划评审会等待最终回答。排队卡片在注入前常驻输入区上方，`/cancel-queue` 可在注入前移除等待中的输入。与任务完成竞争的提交会回退为独立的 FIFO 轮次。
- **工作区 Diff**：通过 `/diff [path]` 打开只读的彩色 Git diff 模态。它读取未暂存改动，没有未暂存 diff 时回退到已暂存改动。Git 写入使用 Core 工具或外部 Git 客户端；没有 `/commit` 或 `/push` 命令。

## 权限、模式与主题

- 四种权限档位：`read-only`、`workspace`、`auto`、`full-access`。交互式终端新会话默认使用 `auto`。每个会话单独保存 `/permissions` 的选择，包括 `full-access`。`-p` 只临时覆盖启动时打开的会话。已排队任务沿用提交时的权限。用 `/permissions` 打开选择器，或用 `/permissions <mode>` 直接设置；`Shift+Tab` 用于切换 Plan 模式，不用于循环权限。
- 内置文件工具可直接读取普通外部文件。Linux 启用 Bubblewrap 时，命令也可只读访问 `/mnt` 等宿主机路径，命令使用独立可写的 `$TMPDIR`。缺少挂载隔离时，命令可见范围更窄。`read-only` 禁止写工作区和联网。`workspace` 允许写工作区，外部文件修改和联网需审批。`auto` 自动评审，无法确定时询问用户。文件授权不扩大 shell 权限。`full-access` 仍保留高危命令检查。
- 使用 `/plan` 或 `Shift+Tab` 切换模式。普通模式和 Plan 分别保存权限预设。Plan 通过提示词要求模型只调查、不修改。需要强制限制时请选择 `read-only`。两种模式的工具目录一致。

> **所有入口的安全行为变更。** 内置读取工具可以访问当前系统用户可读的文件，包括 SSH 私钥和 OAuth 令牌。只读模式限制写入，无法防止文件内容进入模型请求。交互、无人值守、远程服务和嵌入式应用都受影响。处理不可信任务时，请使用独立系统账号或容器，仅提供所需文件。

- 优先使用所选模型报告的上下文窗口，缺失时使用全局默认值。会话和角色可进一步限制窗口。开启自动压缩后，下一次发送前会检查请求大小。
- 主题自适应（`/theme`）：通过 Bubble Tea v2 的 `tea.RequestBackgroundColor` 与 `tea.BackgroundColorMsg` 协商原生背景色，并支持手动覆盖（`dark`、`light`、`auto`）。

## 构建与运行

运行命令入口：

```powershell
go run -trimpath ./cmd
```

构建本机可执行文件、Linux amd64/arm64 可执行文件与沙箱 helper：

```powershell
./scripts/build.ps1
```

Linux 目标输出到 `bin/linux-amd64/` 与 `bin/linux-arm64/`。直接执行 `go build -trimpath` 仍然只构建当前选中的 Go 目标。

## 验证

```powershell
go test -trimpath ./...
```


## 缓存诊断

页脚的 `Cache: … session` 是会话内全部用量的加权累计缓存率，工具类别则跨轮次与重启累计。`/context` 显示最近一次主 Agent 请求的已缓存与未缓存输入、请求 ID、attempt 以及本地观测到的 prompt 变化。本地变化描述的是请求改写，不是 provider 的缓存淘汰原因。Plan 与权限切换仍会按元数据过滤可见工具，可能改变发送给 provider 的工具声明。

ChatGPT 登录时，可在 TUI 日志中按请求 ID 与 attempt 查找 `model cache wire request` 与 `model cache wire usage`。每个任务结束还会输出一行 `task cache summary`：请求数、输入、缓存与未命中 token、命中率、有多少请求续接了响应、有多少工具结果被截断，以及发送过的最大请求体。请求条目列出改动的 wire 字段，以及上一请求在同一 thread 上一开始的匹配输入项数。usage 条目报告 provider 的输入、缓存读与缓存写 token 数；`input_tokens` 只覆盖该次请求，`input_items` 才是 Lune 这次发送的条目数——两者不做区分时，长会话的条目数看起来会与很小的单请求 token 数矛盾。匹配项数描述的是 Lune 发送的 JSON；provider 如何渲染、能复用多长前缀由 provider 决定。

ChatGPT 登录会先尝试基于 WebSocket 的 Responses。历史与请求设置匹配时，只在该连接上发送新增项与上一个 response ID。若升级失败或服务器在生成前拒绝续接，则改用 SSE 发送完整历史。若连接在请求可能已被接受后断开，Lune 报告失败且不重复生成。`model cache transport` 日志条目报告传输方式、是否续接响应以及发送字节数。启动 Lune 时设置 `LUNE_CHATGPT_TRANSPORT=sse` 可让 ChatGPT 登录使用 HTTP SSE。

在官方 OpenAI Responses 或 ChatGPT 登录下使用 GPT-5.6 与 GPT-6 时，固定指令放在第一条 developer 消息中发送。当历史只声明仍可见的工具时，发现某个类别会追加工具声明并把 `tool_choice` 保持为 `auto`。若历史包含不可用工具，Lune 会按当前权限发送允许清单。`select_tool_category` 接受可选的 `tools` 列表，模型因此可以只公开需要的定义，请求只增加几个 schema 而不是整个类别。官方 OpenAI Responses 通过端点探测 `prompt_cache_key` 支持情况，因此自定义 provider 名称也能与 `https://api.openai.com` 配合。

Core 把固定规则放进 Instructions，把变化的运行时指引作为仅模型可见的历史快照追加。这些快照不会以用户消息出现在转录中。权限与审批仍由 Core 强制执行。`core` 模块包含一个可选执行的 API 冒烟测试（`internal/runtime/cache_api_smoke_test.go`），它在隔离工作区运行，绝不把凭证写进报告。

## Provider 能力

各 provider 的传输与缓存特性不同。未列出的部分与 provider 无关：单次工具输出预算、上下文窗口核算、压缩以及 `task cache summary` 行。

| Provider | 传输 | 续接 | `prompt_cache_key` | 工具加载 | Fast 模式 |
|---|---|---|---|---|---|
| ChatGPT 登录 | WebSocket，SSE 回退 | `previous_response_id` | 是 | 按需，GPT-5.6/GPT-6 追加到历史 | 是 |
| 官方 OpenAI（`api.openai.com`） | SSE | 否 | 是 | 按需，GPT-5.6/GPT-6 追加到历史 | 是 |
| OpenRouter 登录 | SSE | 否 | 否 | 按需，顶层 `tools` | 否 |
| DeepSeek | SSE | 否 | 否 | 按需，顶层 `tools` | 否 |
| 其它 Responses 端点 | SSE | 否 | 否 | 按需，顶层 `tools` | 否 |

"按需"指 `select_tool_category` 接受 `tools` 列表，只声明点名的定义。该子集属于会话状态，因此能跨任务保留：否则下一个任务会重新声明整个类别，使 provider 已缓存的前缀失效。

对符合条件的端点，`/compact` 会请求 `/responses/compact`。收到 HTTP 404、405 或 501 后，当前供应商实例会跳过该路由。其他 5xx 只触发本次回退。认证失败或额度耗尽时停止压缩。本地压缩仍会调用所选模型生成摘要。

没有续接能力的 provider 每次请求都要重发整个请求体（实测一个较长的 DeepSeek 会话每次请求 300–600 KB），因此保持前缀逐字节一致比单纯控制 token 数更重要。

缓存诊断（`model cache wire request`、`model cache wire usage`、`model cache payload`、`model cache transport`）覆盖所有 Responses provider；ChatGPT 登录路径报告其传输层改写后的请求体，其余报告适配器请求体。

压缩失败时保留原上下文，TUI 显示简短原因，不展示供应商响应正文。手动压缩日志记录模式、耗时、可用的压缩前后 token 估算和回退状态。自动压缩日志记录阈值和策略。

## 会话模型默认值

新会话使用该工作区上次用过的模型 profile、推理强度与 Fast 模式。这些选择按工作区记忆在 `~/.lune/settings.db`，在你修改（`/model`、`/effort`、`/fast`）或创建草稿会话时写入，因此重启不再重置它们。每个会话仍把自己的设置存进检查点：打开旧会话显示的是该会话的模型，浏览它也不会改写工作区默认值。如果记忆的 profile 已不存在（provider 或账号被删除），新会话回退到项目的 `defaultProfile`。

## 工具输出上限

模型可见的工具输出在到达模型前统一受预算限制：默认上限为 64 KB 且不限制行数（命令保留尾部，因为命令输出的结尾通常才是关键，并可通过 `runtime.commandOutputMaxLines` 可选配置最大行数）。文件读取保留自己的 500 行与 20k 字符预算，分页仍然可用。

超出预算时，完整文本会按会话隔离写入 `~/.cache/lune/tool-output/<session>/<invocation>.log`（可用 `LUNE_TOOL_OUTPUT_DIR` 覆盖根目录），工具结果以 `Warning: truncated output` 加 `Full output: <path>` 结尾，模型可以用 `read_file` 或 `grep` 读取其余部分，而不必重放全部内容；每个会话仅可免审批读取自己的溢出日志。宿主 UI 仍可通过 `ExecutionDetails` 拿到未截断的文本。

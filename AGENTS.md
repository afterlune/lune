# AGENTS.md

Guidance for contributors and AI agents working in this repository.
本文件写给本仓库的贡献者与 AI agent。

## 设计准则 / Design principles

以下准则用于判断"该不该这么改"；与其它规则冲突时，以准则为准。
These principles decide whether a change belongs here; they win when they conflict with other rules.

1. **实用性高于象征性**
   不为了"看起来像框架""概念完整""和某项目对齐"而增加能力。任何抽象、接口和功能，都必须解决真实问题。
2. **简洁优雅高于复杂完备**
   在满足需求的前提下，优先选择更少的概念、更少的状态、更少的配置、更短的调用链。复杂度必须有明确收益，否则删除。
3. **正确设计高于向后兼容**
   当出现明显更好的实现时，允许并鼓励破坏性更新。不得为了兼容旧 API、旧数据结构或旧行为而永久保留次优设计。
4. **兼容成本不得污染核心**
   如果兼容旧版本会提高核心复杂度，则放弃兼容。必要的迁移成本应由版本升级、迁移工具或调用方承担，而不是由核心长期背负。
   本项目只有单一用户：不为旧 API、旧数据或旧行为保留兼容层、迁移路径或弃用别名，直接删除或改写。
5. **不为假想需求设计**
   不因为"未来可能需要"提前增加抽象。只有真实用例或已经出现的结构性问题，才有资格推动核心设计变化。
6. **包边界表达真实职责**
   按职责、状态归属与变更原因组织包与文件；内部实现不得反向依赖公共入口包；文件大小本身不构成拆分的理由。
7. **清晰直白高于性能工程**
   不为了微基准性能牺牲可读性，不引入无锁技巧或反直觉抽象；保持单一事实来源，顺应语言原生惯用法。

Evaluate complexity across the kernel, hosts, extensions and callers together. Apply the same
criteria to proposals and existing designs, and require verifiable benefits for added complexity.
When trade-offs conflict, preserve safety, correctness and accepted work first.
从内核、宿主、扩展和调用方整体衡量复杂度。对新建议和既有设计采用同一标准，新增复杂度必须有可验证的收益。
取舍冲突时优先保证安全、正确性和已接收任务的完整性。

Keep the execution mechanism in a single Go package that works when copied into an unrelated
module with only the standard library. Hosts own provider, authorization and persistence policies.
执行机制保留在可独立复制到其他模块、只依赖标准库的 Go 单包内。模型服务、授权和持久化策略由宿主负责。

## Non-goals / 非目标

The skill mechanism is out of scope: no `/skill` command, no skill loader, no `skills/*.md` (or similar)
directory convention, and no skill-based capability extension. Extend capabilities through the existing
mechanisms instead: the tool registry and tool categories with on-demand discovery (`select_tool_category`),
and the permission modes.
明确不实现 skill（技能）机制：不提供 `/skill` 命令、不实现 skill 加载器、不引入 `skills/*.md`（或类似）
目录约定，也不做任何基于 skill 的能力扩展。能力扩展改用既有机制：工具注册表与工具分类按需发现
（`select_tool_category`），以及权限档位。

## Rules / 规范

### Security and permissions / 安全与权限

- Never bypass or weaken authentication, approvals, or authorization checks; default to least privilege.
  不得绕过或削弱既有认证、审批与授权校验；默认权限最小化。
- Interactive approvals offer allow once, allow for session, or deny. Only an explicit user choice of
  session approval is remembered, for that session alone; new or forked sessions do not inherit it.
  交互式授权提供允许本次、本会话允许、拒绝三项选择。只有用户显式选择的会话级授权才被记住，且仅限该
  会话，新会话与分叉会话不继承。
- The isolation boundary is defined by OS sandbox capabilities and explicit permissions, not by string
  matching. When a requested restriction cannot be enforced, fail explicitly instead of silently relaxing it.
  隔离边界由 OS 沙箱能力与显式权限定义，字符串匹配不是安全边界；要求的限制无法强制执行时必须显式失败，
  不得静默放宽。
- Irreversible destruction of databases or container volumes requires independent human confirmation in
  every permission mode.
  不可逆的数据库与容器卷销毁在任何权限档位下都需要独立人工确认。
- Protected paths and state directories stay protected in every permission mode.
  保护路径与状态目录在任何权限档位下都保持保护。
- Secrets, passwords, and tokens must never be hardcoded, committed, logged, or echoed; when missing, fail
  safely instead of falling back to defaults.
  密钥、口令、令牌不得硬编码、提交、写入日志或回显；缺失时安全失败，不回退到默认值。

### State and execution / 状态与执行

- Persist first, then act: a tool call and an approval decision must be stored successfully before they proceed.
  先落库再执行：工具调用与审批决定必须先成功持久化才可推进。
- A repeated invocation runs at most once across retry, recovery, and crash takeover.
  同一调用在重试、恢复、崩溃接管路径中至多执行一次。
- State changes go through the store only; never mutate in memory and write back later.
  状态只经 store 变更，不得内存先改、事后补写。
- History is append-only during execution; only compaction and explicit user-initiated rewind/edit may rewrite it.
  执行期间历史只追加；只有压缩和用户显式发起的 rewind/edit 可以改写历史。
- Declared tool definitions and instruction text are contracts: declared definitions never disappear or
  change, instruction text stays byte-stable, and prompt changes ship with assertion tests.
  已声明的工具定义与指令文本是契约：已声明定义不得消失或改写，指令保持字节稳定，提示词改动必须带断言测试。
- Output budgets are hard limits; new tools and paths reuse the same truncation logic.
  输出预算不可绕过；新增工具与路径复用同一套裁剪逻辑。
- Replaceable implementations register through extension slots with an owner and capability declaration;
  missing required capabilities fail at startup.
  可替换实现必须经槽位登记并声明能力；能力要求不满足时启动失败，不得降级运行。

### Change and verification / 变更与验证

- Minimal change: read the implementation, callers, and tests before editing; reuse existing capabilities;
  keep changes reversible.
  最小改动：先读实现、调用方与测试；复用既有能力；变更可回滚。
- Confirm before destructive actions or anything touching production data or host configuration.
  破坏性操作、影响生产数据或宿主机配置的动作先确认。
- After a change, run the most relevant tests and checks and report honestly what could not be verified.
  改动后运行最相关的测试与检查，并如实说明无法验证之处。
- Where documentation and code disagree, code wins and the documentation gets fixed.
  文档与代码冲突时以代码为准，并顺手修正文档。

### Documentation / 文档

- Documentation records only facts code cannot express accurately: project positioning, external
  dependencies, external contracts, and non-derivable conventions or trade-offs.
  文档只记录代码无法准确表达的事实：项目定位、外部依赖、对外契约，以及无法从代码推导的约定与取舍。
- `README.md` introduces the project only. Operational, release, and migration facts live in scripts, CI
  workflows, CLI help, or the nearest code comment. Local reasons stay in the nearest code comment;
  host-facing contracts live in Go doc comments on the public API.
  `README.md` 只做项目介绍。操作、发布与迁移事实写在脚本、CI、CLI help 或就近代码注释；局部实现原因
  写在就近代码注释；宿主契约写在公共 API 的 Go doc 注释中。
- Change history, breaking changes, and migration history belong in commit messages and git history, not in
  documents. Do not record expiring snapshots such as known gaps, acceptance records, file-boundary
  inventories, or dated status.
  变更历史、破坏性变更与迁移经过写在提交信息与 git 历史中，不进文档；不记录会过期的现状快照（已知缺口、
  验收记录、文件边界清单、带日期的状态）。
- Do not add `docs/*.md` pages or parallel translations; keep the Chinese and English text in this file in sync.
  不新增 `docs/*.md` 页面，不做多语言镜像文档；本文件的中英文需保持同步。
- When a rule needs a concrete flag, path list, command, default, or threshold, the value lives in code or
  CI and the rule refers to the concept, not the enumeration.
  规则需要具体 flag、路径清单、命令、默认值或阈值时，值以代码与 CI 为准，规则只引用概念，不复述枚举。

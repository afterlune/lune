# AGENTS.md

Guidance for contributors and AI agents working in this repository.
本文件写给本仓库的贡献者与 AI agent。

## 设计准则

以下五条是用户定下的长期准则，是判断"该不该这么改"的依据；本文件其余规则都由它们派生。
与其它规则冲突时，以准则为准。

1. **实用性高于象征性**
   不为了"看起来像框架""概念完整""和某项目对齐"而增加能力。任何抽象、接口和功能，都必须解决真实问题。
2. **简洁优雅高于复杂完备**
   在满足需求的前提下，优先选择更少的概念、更少的状态、更少的配置、更短的调用链。复杂度必须有明确收益，否则删除。
3. **正确设计高于向后兼容**
   当出现明显更好的实现时，允许并鼓励破坏性更新。不得为了兼容旧 API、旧数据结构或旧行为而永久保留次优设计。
4. **兼容成本不得污染核心**
   如果兼容旧版本会提高核心复杂度，则放弃兼容。必要的迁移成本应由版本升级、迁移工具或调用方承担，而不是由核心长期背负。
5. **不为假想需求设计**
   不因为"未来可能需要"提前增加抽象。只有真实用例或已经出现的结构性问题，才有资格推动核心设计变化。

## Non-goals / 非目标

### Skill / 技能机制

- **English:** The skill mechanism is explicitly **out of scope**. Do not implement a skill layer:
  no `/skill` (or `/skills`) command, no skill loader, no `skills/*.md` (or similar) directory
  convention, and no skill-based capability extension.
- **中文：** 明确**不实现** skill（技能）机制。不新增 skill 层：不提供 `/skill`（或 `/skills`）
  命令、不实现 skill 加载器、不引入 `skills/*.md`（或类似）目录约定，也不做任何基于 skill 的能力扩展。

Capability extension must go through the existing mechanisms instead:
能力扩展请改用既有机制：

- Tool registry plus tool categories with on-demand discovery (`select_tool_category`)
  — see `core/internal/tool` and `core/internal/agentgraph` in the Core module.
  工具注册表 + 工具分类按需发现（`select_tool_category`）—— 见 Core 模块中的 `core/internal/tool`、`core/internal/agentgraph`。
- Plan mode keeps the visible tool catalog intact (C7) while hard-blocking workspace writes, host credential reads, and un-sandboxed commands, prioritizing Plan isolation over permission mode (including `full-access`) — see `core/internal/tool`, `core/internal/sandbox`, and `core/internal/agentgraph` in the Core module.
  Plan 模式保持可见工具目录不变（C7），同时执行期硬阻断工作区写入、宿主机凭据读取与无沙箱命令，且 Plan 安全边界始终优先于权限档位（包括 `full-access`）—— 见 Core 模块中的 `core/internal/tool`、`core/internal/sandbox`、`core/internal/agentgraph`。

## Permission modes / 权限档位

The tool permission setting has four modes:
工具权限设置有四档：

- `read-only`: Read workspace files and run commands only in a verified read-only offline sandbox. Writes and command networking are blocked.
  `read-only`：读取工作区文件，仅在可靠的只读断网沙箱中执行命令。禁止写入和命令联网。
- `workspace`: Edit workspace files and run offline sandboxed commands directly. Ask for network access, external paths and unclassified tools.
  `workspace`：直接读写工作区并执行离线沙箱命令。联网、访问外部路径和未分类工具需授权。
- `auto`: Run the same offline commands directly. Review requests for extra access once per invocation. Ask the user on risk or review failure. Unclassified tools require human approval.
  `auto`：离线沙箱命令直接执行。对额外权限申请进行单次模型审查，存在风险或审查失败时询问用户。未分类工具仍需人工授权。
- `full-access`: registered tools run without approval and may use current-user filesystem access; known extremely dangerous command patterns are blocked as an additional safeguard.
  `full-access`：已注册工具均无需授权，可访问当前用户有权访问的文件；已知极度危险命令模式会被额外拦截。

Custom registries default to `read-only`; the built-in registry explicitly uses `workspace`. CLI/TUI sessions start in `auto` unless `--permission <mode>` is provided. Unattended one-shot runs (`lune "prompt"` or piped stdin) start in `workspace` instead, because nobody can answer an approval prompt. In the TUI, `/permissions` opens the permission selector and `/permissions <mode>` selects a mode directly; `Shift+Tab` toggles Plan mode instead of cycling permissions.
自定义 Registry 默认使用 `read-only`；内置 Registry 显式使用 `workspace`。CLI/TUI 会话默认以 `auto` 启动，可通过 `--permission <mode>` 指定档位。One-Shot 与管道等无人值守运行默认使用 `workspace`，因为没有人能回答审批。TUI 中 `/permissions` 打开权限选择器，`/permissions <mode>` 可直接选择权限档位；`Shift+Tab` 用于切换 Plan 模式，不再循环权限档位。

Plan mode always takes precedence over the active permission mode (including `full-access`): it keeps the visible tool catalog intact while blocking workspace-write tools (`ToolPermissionWorkspaceWrite`), blocking reads under host credential paths, and requiring an active read-only, network-isolated, credential-isolated OS sandbox (Bubblewrap + Landlock + seccomp on Linux when userns permits, or verified Landlock + seccomp fallback) with `$TMPDIR` writable for isolated exploration/experiments. If the OS sandbox cannot guarantee that boundary (`--no-sandbox`, Windows, or non-built-in `command` overrides), `command` fails closed (`read-only` permission mode continues to block writes and unsandboxed commands). Independently, built-in file writes block `.git` (and shared worktree `commondir` / custom `core.hooksPath`), `.lune`, `stateDir`, `checkpoints`, and `~/.lune` across all modes; command sandboxes lock hooks/config/state paths read-only on platforms supporting subpath locks. Irreversible destructive database and volume commands require explicit human confirmation independent of `auto` review and `full-access` (though arbitrary shell under Normal `full-access` can still reach host databases).
Plan 模式的安全边界始终优先于当前权限档位（包括 `full-access`）：在保持可见工具目录不变的同时，硬阻断工作区写入工具（`ToolPermissionWorkspaceWrite`）与宿主机敏感凭据路径读取，并强制 `command` 运行在工作区只读、断网/断宿主机 Socket、独立 `$TMPDIR` 可写、隔离 `$HOME` 的 OS 沙箱中（Linux 下支持 userns 时使用 Bubblewrap + Landlock + seccomp，否则回退至经验证的 Landlock + seccomp）。若当前环境无法满足只读无网沙箱边界（`--no-sandbox`、Windows 或非内置 `command` 覆写），`command` 直接 fail-closed 拒绝执行（`read-only` 档位阻断写入和无沙箱命令）。全模式下文件工具均禁写 `.git`（含 worktree 共享 `commondir` 与自定义 `core.hooksPath`）、`.lune`、`stateDir`、`checkpoints` 与 `~/.lune`；支持子路径只读锁的沙箱对 hooks/config/状态目录加内核只读保护（Normal 下仍允许正常 git 操作）。不可逆数据库/容器卷销毁命令在所有非只读模式下强制独立人工确认（不走 `auto` 自动评审，也不允许 `full-access` 免审；但需如实注意 Normal `full-access` 下其他 shell 命令仍可能访问宿主机数据库）。

Normal `full-access` commands have network access by default. In `workspace` and `auto`, request `sandbox_permissions: "network"` with a nonempty `justification` to enable networking for that command without relaxing filesystem isolation. Direct execution requires Normal `full-access`. `full-access` is also supported when running as root in container environments (e.g. Docker, Podman, WSL). When sandboxing causes container conflicts or native execution is preferred, the OS sandbox can be bypassed using the `--no-sandbox` flag or `LUNE_SANDBOX=off` environment variable.
Normal 下 `full-access` 命令默认联网。`workspace` 和 `auto` 通过 `sandbox_permissions: "network"` 和非空 `justification` 为当前命令申请联网，文件隔离保持不变。直接执行仅适用于 Normal 的 `full-access`。在容器环境（如 Docker、Podman、WSL）中以 root 运行时亦支持 `full-access` 模式。当沙箱产生容器环境冲突或需要原生执行时，可通过 `--no-sandbox` 参数或 `LUNE_SANDBOX=off` 环境变量跳过 OS 沙箱。

## Conventions / 约定

- Every Go build that produces a repository binary must pass `-trimpath`, including development builds and test helpers that compile executables. Keep scripts and documented build commands consistent.
  所有会生成仓库二进制文件的 Go 构建均需传入 `-trimpath`，包括开发构建和会编译可执行文件的测试辅助代码。脚本与文档中的构建命令需保持一致。
- Register each tool with metadata for its category, permission class, and read-only behavior; an empty category means the tool is not discovered by category. Keep permission decisions and read-only batching based on this metadata rather than tool names.
  注册工具时统一声明类别、权限类别和只读属性；类别为空表示该工具不参与按类别发现。权限判断和只读批处理均读取元数据，不按工具名称判断。
- Unclassified tools require approval in `read-only`, `workspace`, and `auto` modes; `full-access` allows every registered tool.
  未分类工具在 `read-only`、`workspace` 和 `auto` 模式下需交互授权；`full-access` 允许所有已注册工具。
- Interactive tool approvals offer three explicit choices: allow once, allow for session, or deny. Model auto-review in `auto` mode authorizes that single invocation only and never forms persistent session grants automatically. Only explicit user choice of session approval is remembered for the session; subsequent identical operations within the same execution boundary (matching workspace, shell, toolchains, and sandbox mode) do not require re-approval.
  交互式工具授权提供三项明确选项：允许本次、本会话允许相同操作、拒绝。`auto` 模式下的模型自动审查仅单次放行，绝不自动形成会话持久授权。仅当用户显式选择“本会话允许相同操作”时才在会话中记录；同执行边界（匹配工作区、Shell、工具链和沙箱模式）下的后续相同操作无需重复授权。
- The `/toolchains` command manages authorized host toolchains (`list`, `detect`, `refresh`), providing read and execute access to compiler and version control installations within command sandboxes.
  `/toolchains` 命令用于管理已授权的宿主工具链（`list` 查看、`detect` 检测、`refresh` 刷新），为命令沙箱提供编译器与版本控制软件安装目录的读取与执行权限。
- Built-in file tools can request a session-scoped directory grant for paths outside the workspace. A grant covers that directory and descendants with either `read` or `read_write` access; a write grant also covers reads. Denials are not remembered, grants persist when reopening the same session, and new or forked sessions do not inherit them. Deleting a session deletes its grants. There is no separate grant-management UI. These grants apply only to built-in file tools, never to shell commands.
  内置文件工具可为工作区外路径请求会话级目录授权。授权范围覆盖指定目录及其子目录，权限为 `read` 或 `read_write`；读写授权也包含读取。拒绝不会被记住；重新打开同一会话时授权继续有效；新会话和分叉会话不继承授权。删除会话即删除授权，不另设授权管理界面。目录授权只作用于内置文件工具，不作用于 Shell 命令。
- Commands that can be approved interactively are not permanently denied just because they match a high-risk pattern. A narrow denylist blocks known extreme-danger command spellings in every mode, including `full-access`. Shell expansion and arbitrary programs can evade string matching; OS sandbox capabilities and explicit permissions define the isolation boundary; non-interactive plan execution still requires exact authorization for high-risk commands.
  可交互授权的命令不会仅因匹配一般高风险模式而永久禁止。少数已知极度危险命令写法在所有档位（包括 `full-access`）下会被拦截。Shell 展开和任意程序可绕过字符串匹配；隔离边界由 OS 沙箱能力与显式权限决定；非交互计划执行仍要求对高风险命令逐条精确授权。
- Follow [the engineering maintenance guide](docs/maintenance.md) for dependency updates, validation commands, generated files, and release builds.
  依赖更新、验证命令、生成文件和发布构建按[工程维护指南](docs/maintenance.md)执行。
- Keep the Chinese and English text in this file in sync.
  本文件的中英文需保持同步。
- Verify changes against [CONSTRAINTS.md](CONSTRAINTS.md) before merging; it lists the numbered invariants (C1–C19) and the test that guards each one. Design principles above win when they conflict with a constraint.
  合并前对照 [CONSTRAINTS.md](CONSTRAINTS.md) 核对；其中列出编号约束（C1–C19）与各自的守护测试。约束与本文件准则冲突时，以准则为准。

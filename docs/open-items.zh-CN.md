# 待观察与待实现

[English](open-items.md) · [文档索引](README.md)

这里记录有意留空的已知缺口。每条写明：现在是什么行为、改了会怎样、改动属于哪一层。这里的内容不构成发布承诺。

## 无沙箱时的 Plan 模式

Plan 模式执行 `command` 时走只读、禁网的沙箱策略（`core/internal/tool/command.go` 设置 `ReadOnlyWorkspace` 与 `Network: false`，`core/internal/sandbox` 把它们翻译成 Landlock 或 Seatbelt 规则）。

沙箱被关闭时（`--no-sandbox`、`LUNE_SANDBOX=off` 或 `LUNE_NO_SANDBOX=1`），`DirectCommandExecutor` 完全忽略这份策略：工作区不再只读，网络不再被拦。于是 Plan 模式变成可写、可联网，与这个名字的承诺相反。

可选做法：

- 沙箱关闭时拒绝 Plan 模式的 `command`，让 Plan 模式不承诺它做不到的事。只需在 `core/internal/tool/command.go` 现有的 Windows 判断旁加一行守卫。
- 或者接受这个行为，并把它写成"沙箱关闭时 Plan 模式只是建议性的"。

尚未决定，因为它是在"安全保证"与 `--no-sandbox` 想提供的"自由"之间做取舍。

## Windows 的 Plan 模式 shell

`core/internal/sandbox/run_windows.go` 在 AppContainer 里运行命令，但目前无法把工作区变成只读。因此 Plan 模式在 Windows 上直接拒绝 `command` 并给出明确错误，而不是悄悄允许写入。

要实现它，需要去掉工作区上 AppContainer SID 的写 ACE，同时保留缓存目录与临时目录的写权限。这必须在真实 Windows 主机上验证，Linux 开发环境无法覆盖。

## Windows ARM 上的 Core CI

`Core` workflow 的矩阵只有 `windows-11-arm`，其 `go test` 步骤自沙箱测试落地起每次都是红的，失败点始终在 AppContainer 相关用例：

- `TestGrantedGoToolchainRunsOfflineStandardLibraryTests`：沙箱命令返回成功，却找不到 `go-test-output.txt`，说明 shell 重定向没有产生文件。
- `TestSandboxAppliesPlanPathGrantsAndFullAccessProfile`：打印 `profile-accessible` 后撞上 31.97 秒的上下文超时，PowerShell 子进程打印完不退出。

两者在多次运行中的耗时完全一致，属确定性失败而非抖动；同一 runner 镜像上的 `Lune` workflow 跑 `go test ./...` 是通过的。runner 本身正常，是沙箱测试假定的进程与重定向行为在该镜像的 AppContainer 路径上不成立。

目前没有 Windows ARM 机器可调试，因此只有两条路：在 `core/internal/sandbox` 修正退出与重定向处理（需要硬件），或在 `windows/arm64` 上带明确理由跳过这些用例，由 Linux 与 macOS 覆盖。

## 会话恢复的重放

恢复会话会重放持久化的运行时事件。仍有三处影响：

- 重放阶段的 `usage` 事件会先累加到页脚，快照值随后才到，数字因此短暂跳动。
- 转录在重放时增量重建，看起来像内容被逐行重新读取。
- resume 后的第一次提交可能从游标 `0` 开始订阅，从而重放整个日志，而不是从最后处理过的事件继续（`internal/tui/runtime.go` 的 `startRuntimeEventSubscription`）。

计划评审那一侧已经修好：恢复的历史不再打开"实施计划"选项，重放的用户轮次也不再清空正在进行的评审（`internal/tui/runtime_events.go`、`internal/tui/runtime_transcript.go`）。

## 中断时的终端恢复

从信号处理器里直接释放终端会与正在运行的 Bubble Tea 程序竞争，该改动已回退。预期形态是在处理器里请求 `program.Quit()`，由正常退出路径恢复终端；再加一个短超时，超时后兜底调用 `ReleaseTerminal` 并以非零码退出。

在这条落地之前，中断 TUI 可能留下 bracketed paste 或 raw mode，shell 会回显 Lune 运行期间粘贴的内容。

## 文档翻译

`doc-audit.py` 列出了仍缺对应版本的页面：`TUI.md`、`core/docs/runtime-protocol-v1.md`，以及 `core/docs/runtime-guide.zh-CN.md` 中滞后的章节。CI 目前以建议模式运行审计，这些补齐后应切换到 `--strict`。

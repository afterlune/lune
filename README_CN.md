# Lune

[English](README.md)

## 在终端里用

第一次打开一个项目，可以让 Lune 读一下 README，告诉你从哪个文件看起。

[![Lune 在终端里读取文件，并给出了解项目的起点](docs/images/lune-tui.png)](docs/images/lune-tui.png)

## 在浏览器里用

在 Web 工作台里打开项目，左侧切换会话，右侧对照原文看 Lune 的回答。

[![Lune Web 工作台中间显示对话，右侧预览 README.md](docs/images/lune-web.png)](docs/images/lune-web.png)

## Lune 能做什么

Lune 是一个能在项目里读代码、改文件、跑命令的编程助手。遇到需要你批准的操作，可以先关掉 Lune，下次打开时再处理那条请求。

## 在 Go 里使用 Core

Lune Core 把同一套 agent 运行时带进你的 Go 程序。给你的模块加上 `github.com/afterlune/lune/core`，并把模型配置放进项目的 [config.json](core/config.example.json)。

```go
agent, err := core.New(core.Config{Workspace: "."})
if err != nil {
	log.Fatal(err)
}
defer agent.Close(ctx)

session, err := agent.CreateSession(ctx, nil)
input, err := core.NewTaskInput("Read README.md and tell me where to start.")
result, err := agent.RunTask(ctx, core.TaskRequest{SessionID: session.ID, Input: input})
```

完整程序、工具注册、可运行示例和真实模型接入见[宿主集成指南](core/docs/host-integration.md)。

## 相关文档

- [安装与配置](docs/quickstart.zh-CN.md)
- [终端操作](TUI.md) · [Web 与桌面](docs/desktop-web.md)
- [集成 Core 并注册自己的工具](core/docs/host-integration.zh-CN.md) · [运行时协议](core/docs/runtime-protocol-v1.md)
- [文档索引](docs/README.md) · [Apache 2.0](LICENSE)

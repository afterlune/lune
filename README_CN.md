# Lune

[English](README.md) · [快速开始](#快速开始) · [能力演示](#能力演示) · [Core 集成](#core-集成) · [文档](#文档)

**可以重启后继续任务的终端 Agent，也提供可独立嵌入的 Go 运行时。**

[安装 Lune](docs/quickstart.zh-CN.md) · [体验审批恢复](core/README_CN.md#体验审批恢复) · [嵌入 Core](core/docs/host-integration.zh-CN.md)

![Lune 终端界面展示本地模拟模型完成的示例任务](docs/images/lune-tui.png)

## 快速开始

1. [下载 Lune](https://github.com/afterlune/lune/releases/latest)。当前发布包含 Linux amd64、Linux arm64 和 Windows amd64 压缩包。
2. 解压，把 `lune` 和 `lune-sandbox` 放在同一目录。Windows 下两个文件都带 `.exe`。
3. [配置模型并运行第一个任务](docs/quickstart.zh-CN.md#配置模型)。

## 能力演示

![Core 终端演示：进程重启后找回同一条审批](core/docs/approval-restart.gif)

第一个进程在等待审批时退出。第二个进程找回同一条请求，获批后执行工具。[无需 API Key 复现](core/README_CN.md#体验审批恢复)。

## Core 集成

Go 宿主可以注册自己的工具和模型提供方。使用 Go 1.27.4 或更高版本，在 Lune 检出目录运行：

```sh
go -C core run -trimpath ./examples/host-integration
```

```text
Host tool returned: Lune Docs is a sample project.
```

完整代码、独立安装和接入真实模型见[集成指南](core/docs/host-integration.zh-CN.md)。其他语言的客户端可以通过 stdio 或 WebSocket 使用 [Runtime Protocol](core/docs/runtime-protocol-v1.md)。

## 文档

[文档索引](docs/README.md) · [终端操作](TUI.md) · [Web 和桌面](docs/desktop-web.md) · [A2A](docs/a2a.md) · [贡献指南](CONTRIBUTING.md)

[Apache 2.0](LICENSE)

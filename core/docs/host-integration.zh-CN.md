# 在 Go 应用中嵌入 Core

[English](host-integration.md) · [文档索引](../../docs/README.md) · [Core 快速上手](../README_CN.md)

[运行演示](#运行演示) · [工作流程](#工作流程) · [接入真实模型](#接入真实模型)

## 运行演示

使用 Go 1.27.4 或更高版本，在新目录运行：

```sh
git clone https://github.com/afterlune/lune.git
cd lune
go -C core run -trimpath ./examples/host-integration
```

```text
Host tool returned: Lune Docs is a sample project.
```

演示使用模拟模型和临时本地工作区，无需 API Key 或模型服务。Go 第一次构建时可能需要下载依赖。

## 工作流程

1. Go 宿主提供模型，在 `core.Config.Tools` 中将 `project_summary` 注册为只读工具。
2. 宿主调用 `core.New`，创建会话，并用 `RunTask` 提交任务。
3. 模拟模型请求 `project_summary`。Core 调用注册的工具，把结果返回给模型。宿主打印模型的最终回复。

[查看完整 Go 示例](../examples/host-integration/main.go)。另一个[审批恢复演示](../README_CN.md#体验审批恢复)展示待审批请求如何跨进程保留。

## 接入真实模型

要在自己的项目中运行[完整示例](../examples/host-integration/main.go)，把它保存到空目录中的 `main.go`，然后运行：

```sh
go mod init example.com/lune-host
go get github.com/afterlune/lune/core@latest
go run -trimpath .
```

保留工具注册，移除演示里的 `ModelProviders` 和内联 `ModelConfig`。将 `Workspace` 指向项目目录，移除显式传入的 `ProjectConfig`，并在工作区放一份 [Core config.json](../config.example.json)。参考配置样例设置供应商、模型档案和密钥。首次可以明确让模型调用 `project_summary`。通过代码传入配置或添加协议适配器，见[宿主注册](runtime-guide.md#host-managed-runtime)。

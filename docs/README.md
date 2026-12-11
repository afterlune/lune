# Lune documentation / 文档索引

[Project home](../README.md) · [中文首页](../README_CN.md)

[安装 / Install](#install-and-run) · [集成 Core / Embed Core](#embed-core) · [连接客户端 / Connect clients](#connect-clients) · [部署 / Deploy](#deploy) · [贡献 / Contribute](#contribute)

## Install and run

- [Install and run Lune](quickstart.md) · [中文快速上手](quickstart.zh-CN.md)
- [Terminal controls](../TUI.md) · [Model configuration](quickstart.md#configure-a-model) · [Permissions and approvals](../core/docs/runtime-guide.md#tool-permissions-approvals-and-toolchains) · [MCP configuration](mcp.md) · [中文](mcp.zh-CN.md)

## Embed Core

- [Runnable Go host integration](../core/docs/host-integration.md) · [Go 宿主集成演示](../core/docs/host-integration.zh-CN.md)
- [Restart and recover an approval](../core/README.md#try-approval-recovery) · [恢复审批演示](../core/README_CN.md#体验审批恢复)
- [Runtime guide](../core/docs/runtime-guide.md) · [中文运行时指南](../core/docs/runtime-guide.zh-CN.md)
- [Migrate an existing Core integration](migration.md) · [中文迁移说明](migration.zh-CN.md)

## Connect clients

- [Runtime Protocol v1](../core/docs/runtime-protocol-v1.md) for local stdio and remote WebSocket.
- [Web and Electron](desktop-web.md) for browser and desktop clients.
- [A2A](a2a.md) · [中文](a2a.zh-CN.md) for requests from another agent or service.

## Deploy

- [A2A deployment](a2a.md#on-demand-docker-proxy) · [中文](a2a.zh-CN.md#按需-docker-代理) and [Web deployment](desktop-web.md#connect-a-web-core) · [中文](desktop-web.zh-CN.md#连接-web-core).
- [Storage, leases, and distributed execution](../core/docs/architecture-distributed-takeover.md) · [中文](../core/docs/architecture-distributed-takeover.zh-CN.md) · [Install PostgreSQL and Redis adapters](../core/docs/architecture-distributed-takeover.md#5-host-assembly-example).

## Contribute

- [Contribution guide](../CONTRIBUTING.md) and [engineering maintenance](maintenance.md) · [中文](maintenance.zh-CN.md).
- [Constraints and verification gates](../CONSTRAINTS.md) — numbered invariants C1–C19 plus the test that guards each one.
- [Application and Core boundary](tui-core.md) · [中文](tui-core.zh-CN.md)
- [Open items](open-items.md) · [中文](open-items.zh-CN.md) and [Core design](../core/DESIGN_PRINCIPLES.md).
- [v0.1.1 launch notes](../core/docs/launch/v0.1.1.md).

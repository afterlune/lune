# 迁移到 Lune 主仓的 Core

[English](migration.md) · [文档索引](README.md)

新开发在 [Lune 主仓](https://github.com/afterlune/lune)。[旧仓库](https://github.com/afterlune/luneCore) 已归档，旧标签和发布版本仍可从原地址使用。

将 Go 导入前缀 `github.com/afterlune/luneCore` 改为 `github.com/afterlune/lune/core`，包括子包和使用中的 PostgreSQL、Redis 适配器。然后运行 `go get github.com/afterlune/lune/core@latest`、`go mod tidy` 和 `go test ./...`。仓库迁移沿用现有运行时协议和会话格式。旧存储格式的升级见[维护指南](maintenance.md#执行存储升级)。

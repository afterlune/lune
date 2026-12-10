# 迁移到 Lune 主仓的 Core

[English](migration.md) · [文档索引](README.md)

新开发在 [Lune 主仓](https://github.com/afterlune/lune)。[旧仓库](https://github.com/afterlune/luneCore) 已归档，旧标签和发布版本仍可从原地址使用。

将 Go 导入前缀 `github.com/afterlune/luneCore` 改为 `github.com/afterlune/lune/core`，包括子包在内。运行：

```sh
go get github.com/afterlune/lune/core@latest
go mod tidy
go test ./...
```

单独发布的 PostgreSQL 与 Redis 适配器也使用同样的新前缀。应用与适配器的导入要一起更新，确保它们共享同一套 Core 类型。仓库迁移沿用现有运行时协议和会话格式。旧存储格式的升级见[维护指南](maintenance.zh-CN.md#执行存储升级)。

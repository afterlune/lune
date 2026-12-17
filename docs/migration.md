# Migrate to Lune Core in the main repository

[简体中文](migration.zh-CN.md) · [Documentation](README.md)

> **Security change for all hosts.** Built-in readers can access files readable by the current OS user, including SSH keys and OAuth tokens. Read-only mode prevents writes but cannot keep secrets out of model requests. This applies to interactive, unattended, remote and embedded use. Run untrusted workloads under a dedicated OS account or container with only the required files.

Development has moved to [afterlune/lune](https://github.com/afterlune/lune). The [original repository](https://github.com/afterlune/luneCore) is a read-only archive, with the old module tags and releases available at their original URLs.

For an existing Go integration, replace the `github.com/afterlune/luneCore` import prefix, including subpackages, with `github.com/afterlune/lune/core`. Run:

```sh
go get github.com/afterlune/lune/core@latest
go mod tidy
go test ./...
```

Use the same new prefix for the separately versioned PostgreSQL and Redis adapters. Update application and adapter imports together so they share the same Core types. The repository move preserves the Runtime Protocol and session formats. For an older session format, follow the [storage upgrade procedure](maintenance.md#running-the-storage-upgrade).

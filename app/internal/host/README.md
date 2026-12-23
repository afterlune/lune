# Lune application host

The host connects [Lune](../../../README.md) sessions to workspace storage, provider settings and the [runtime protocol](docs/runtime-protocol-v1.md). This package is internal to the application.

Workspace readers can access files readable by the OS user. Read-only mode prevents writes but cannot keep sensitive files out of model requests. Run untrusted workloads under a dedicated OS account or container with only the required files.

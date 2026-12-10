# Contribute to Lune

[Documentation](docs/README.md) · [Build and verify](#build-and-verify) · [Release](#release)

Go version comes from the root `go.mod`. The repository workspace combines the Lune application, the independently published Core module, and both storage adapters. The application uses Core's public Go API or Runtime Protocol; Core owns execution, tools, and session state. The optional adapters depend on Core's storage contracts.

## Build and verify

Run `./scripts/build-linux.sh` on Linux or `./scripts/build.ps1` on Windows for the local app and sandbox helper. Use `-trimpath` for Go builds that produce binaries.

On macOS, build both binaries from the repository root:

```sh
mkdir -p bin
go build -trimpath -o bin/lune ./cmd
go build -trimpath -o bin/lune-sandbox github.com/afterlune/lune/core/cmd/lune-sandbox
```

Run the same module checks as CI:

```sh
go test -trimpath ./...
go -C core test -trimpath -p 1 ./...
go -C core/adapters/postgres test -trimpath ./...
go -C core/adapters/redis test -trimpath ./...
python3 scripts/check-doc-links.py
```

The PostgreSQL integration tests require `LUNE_TEST_POSTGRES_DSN` pointing to a dedicated test instance. Windows Lune vet uses `go vet -unsafeptr=false ./...` for the ConPTY handle convention. See [engineering maintenance](docs/maintenance.md) for platform and dependency details.

Pull requests state which invariants they touch using the C-numbers in [CONSTRAINTS.md](CONSTRAINTS.md); a change that adds a durable field, a failure path, or a prompt string must ship with the guard that constraint requires.

Use a descriptive PR and link relevant changes to user-facing documentation. For a bug, report your operating system, Lune or Core version, the smallest reproduction, and expected and actual output. Remove credentials and private workspace data from logs.

## Release

Run the Linux and Windows suites against the reviewed commit. Publish the Core module first when it changes, then pin its tag in the application. Release adapters with their own version when they change. Use `GOWORK=off` to verify released dependencies in a fresh directory.

Run the **Release artifacts** workflow on the release candidate commit. It verifies checksums and exercises the one-command installers with the candidate archives. Run the Core smoke paths and complete the [Windows acceptance checks](docs/maintenance.md#windows-acceptance) before publishing the reviewed artifacts. Once the release is public, run the commands from the [installation guide](docs/quickstart.md#install) in a clean environment.

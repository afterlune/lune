module github.com/afterlune/lune/preset/coding

go 1.27.5

require (
	github.com/afterlune/lune/core v0.0.0
	github.com/afterlune/lune/ext/coding v0.0.0
	github.com/afterlune/lune/ext/mcp v0.0.0
	github.com/afterlune/lune/ext/subagent v0.0.0
	github.com/afterlune/lune/ext/workflow v0.0.0
)

require (
	github.com/go-keyring/keyring v0.3.1 // indirect
	golang.org/x/sys v0.50.0 // indirect
)

replace (
	github.com/afterlune/lune/adapters/model => ../../adapters/model
	github.com/afterlune/lune/adapters/storage/sqlite => ../../adapters/storage/sqlite
	github.com/afterlune/lune/core => ../../core
	github.com/afterlune/lune/ext/coding => ../../ext/coding
	github.com/afterlune/lune/ext/mcp => ../../ext/mcp
	github.com/afterlune/lune/ext/sandbox => ../../ext/sandbox
	github.com/afterlune/lune/ext/subagent => ../../ext/subagent
	github.com/afterlune/lune/ext/workflow => ../../ext/workflow
)

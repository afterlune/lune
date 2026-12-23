module github.com/afterlune/lune/ext/rpc

go 1.27.5

require (
	github.com/afterlune/lune/adapters/model v0.0.0
	github.com/afterlune/lune/adapters/storage/sqlite v0.0.0
	github.com/afterlune/lune/core v0.0.0
	github.com/afterlune/lune/ext/coding v0.0.0
	github.com/afterlune/lune/ext/mcp v0.0.0
	github.com/afterlune/lune/ext/sandbox v0.0.0
	github.com/afterlune/lune/ext/subagent v0.0.0
	github.com/afterlune/lune/ext/workflow v0.0.0
	github.com/afterlune/lune/preset/coding v0.0.0
	github.com/coder/websocket v1.8.14
)

replace (
	github.com/afterlune/lune/adapters/model => ../../adapters/model
	github.com/afterlune/lune/adapters/storage/sqlite => ../../adapters/storage/sqlite
	github.com/afterlune/lune/core => ../../core
	github.com/afterlune/lune/ext/coding => ../coding
	github.com/afterlune/lune/ext/mcp => ../mcp
	github.com/afterlune/lune/ext/sandbox => ../sandbox
	github.com/afterlune/lune/ext/subagent => ../subagent
	github.com/afterlune/lune/ext/workflow => ../workflow
	github.com/afterlune/lune/preset/coding => ../../preset/coding
)

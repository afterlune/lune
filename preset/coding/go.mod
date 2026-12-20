module github.com/afterlune/lune/preset/coding

go 1.27.5

require (
	github.com/afterlune/lune/core v0.0.0
	github.com/afterlune/lune/ext/coding v0.0.0
	github.com/afterlune/lune/ext/mcp v0.0.0
	github.com/afterlune/lune/ext/team v0.0.0
	github.com/afterlune/lune/ext/workflow v0.0.0
)

require (
	github.com/afterlune/luneGraph v0.0.0-20261220090339-f1a4a3a8dbf2 // indirect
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
	github.com/afterlune/lune/ext/team => ../../ext/team
	github.com/afterlune/lune/ext/workflow => ../../ext/workflow
)

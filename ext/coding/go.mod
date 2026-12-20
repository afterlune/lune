module github.com/afterlune/lune/ext/coding

go 1.27.5

require (
	github.com/afterlune/lune/core v0.0.0
	github.com/afterlune/lune/ext/sandbox v0.0.0
	github.com/pmezard/go-difflib v1.0.0
	golang.org/x/net v0.64.0
	golang.org/x/sys v0.50.0
)

require (
	github.com/afterlune/luneGraph v0.0.0-20261220090339-f1a4a3a8dbf2 // indirect
)

replace (
	github.com/afterlune/lune/core => ../../core
	github.com/afterlune/lune/ext/mcp => ../mcp
	github.com/afterlune/lune/ext/sandbox => ../sandbox
)

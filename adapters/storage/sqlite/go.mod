module github.com/afterlune/lune/adapters/storage/sqlite

go 1.27.5

require (
	github.com/afterlune/lune/core v0.0.0
	github.com/afterlune/luneGraph v0.0.0-20261220090339-f1a4a3a8dbf2
	golang.org/x/sys v0.50.0
	modernc.org/sqlite v1.59.0
)

replace github.com/afterlune/lune/core => ../../../core

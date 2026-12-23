module github.com/afterlune/lune/adapters/storage/sqlite

go 1.27.5

require (
	github.com/afterlune/lune/core v0.0.0
	golang.org/x/sys v0.50.0
	modernc.org/sqlite v1.59.0
)

replace github.com/afterlune/lune/core => ../../../core

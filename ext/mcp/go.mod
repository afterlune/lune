module github.com/afterlune/lune/ext/mcp

go 1.27.5

require (
	github.com/afterlune/lune/core v0.0.0
	github.com/go-keyring/keyring v0.3.1
	golang.org/x/sys v0.50.0
)

require (
	github.com/afterlune/luneGraph v0.0.0-20261220090339-f1a4a3a8dbf2 // indirect
	github.com/danieljoos/wincred v1.2.3 // indirect
	github.com/ebitengine/purego v0.10.2 // indirect
	github.com/go-freedesktop/secretservice v0.1.0 // indirect
	github.com/go-macos/keychain v0.1.0 // indirect
	github.com/go-macos/objc v0.1.1 // indirect
	github.com/godbus/dbus/v5 v5.2.2 // indirect
)

replace github.com/afterlune/lune/core => ../../core

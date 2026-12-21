module github.com/afterlune/lune

go 1.27.5

require (
	charm.land/bubbles/v2 v2.2.1
	charm.land/bubbletea/v2 v2.1.0
	charm.land/lipgloss/v2 v2.0.6
	github.com/afterlune/lune/adapters/model v0.0.0
	github.com/afterlune/lune/adapters/storage/sqlite v0.0.0
	github.com/afterlune/lune/core v0.0.0
	github.com/afterlune/lune/ext/coding v0.0.0
	github.com/afterlune/lune/ext/mcp v0.0.0
	github.com/afterlune/lune/ext/rpc v0.0.0
	github.com/afterlune/lune/ext/sandbox v0.0.0
	github.com/afterlune/lune/ext/team v0.0.0
	github.com/afterlune/lune/ext/workflow v0.0.0
	github.com/afterlune/lune/preset/coding v0.0.0
	github.com/atotto/clipboard v0.1.4
	github.com/charmbracelet/colorprofile v0.4.3
	github.com/charmbracelet/x/ansi v0.11.9
	github.com/charmbracelet/x/term v0.2.2
	github.com/coder/websocket v1.8.14
	github.com/eiannone/keyboard v0.0.0-20220611211555-0d226195f203
	github.com/go-keyring/keyring v0.4.0
	github.com/rivo/uniseg v0.4.7
	golang.org/x/sys v0.50.0
	modernc.org/sqlite v1.60.1
)

require (
	github.com/afterlune/luneGraph v0.0.0-20261220090339-f1a4a3a8dbf2 // indirect
	github.com/charmbracelet/ultraviolet v0.0.0-20261008173134-6b8d4baf91b4 // indirect
	github.com/charmbracelet/x/termios v0.1.1 // indirect
	github.com/charmbracelet/x/windows v0.2.2 // indirect
	github.com/clipperhouse/displaywidth v0.11.0 // indirect
	github.com/clipperhouse/uax29/v2 v2.7.0 // indirect
	github.com/danieljoos/wincred v1.2.3 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/ebitengine/purego v0.11.2 // indirect
	github.com/go-freedesktop/secretservice v0.2.0 // indirect
	github.com/go-macos/keychain v0.3.0 // indirect
	github.com/go-macos/objc v0.11.2 // indirect
	github.com/godbus/dbus/v5 v5.2.4 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/lucasb-eyer/go-colorful v1.4.1 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/mattn/go-runewidth v0.0.31 // indirect
	github.com/muesli/cancelreader v0.2.2 // indirect
	github.com/ncruces/go-strftime v1.1.0 // indirect
	github.com/pmezard/go-difflib v1.0.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	github.com/xo/terminfo v1.2.0 // indirect
	golang.org/x/net v0.64.0 // indirect
	golang.org/x/sync v0.24.0 // indirect
	modernc.org/libc v1.79.0 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.12.1 // indirect
)

replace (
	github.com/afterlune/lune/adapters/model => ./adapters/model
	github.com/afterlune/lune/adapters/storage/sqlite => ./adapters/storage/sqlite
	github.com/afterlune/lune/core => ./core
	github.com/afterlune/lune/ext/coding => ./ext/coding
	github.com/afterlune/lune/ext/mcp => ./ext/mcp
	github.com/afterlune/lune/ext/rpc => ./ext/rpc
	github.com/afterlune/lune/ext/sandbox => ./ext/sandbox
	github.com/afterlune/lune/ext/team => ./ext/team
	github.com/afterlune/lune/ext/workflow => ./ext/workflow
	github.com/afterlune/lune/preset/coding => ./preset/coding
)

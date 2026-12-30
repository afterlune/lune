// Package release identifies the application independently of the kernel module.
package release

import (
	_ "embed"
	"strings"
)

//go:embed VERSION
var raw string

func Version() string { return strings.TrimSpace(raw) }
func Tag() string     { return "v" + Version() }

package lune

import (
	"context"
	"fmt"
)

type Mode string

const (
	ReadOnly   Mode = "read-only"
	Workspace  Mode = "workspace"
	FullAccess Mode = "full-access"
)

type Access uint8

const (
	Read Access = iota
	Write
	Network
	ExternalWrite
)

// Permissions checks declared tool access. Tools are trusted Go code and
// must enforce any requested OS sandbox and protected paths themselves.
type Permissions func(context.Context, Mode, Definition, Call) error

func DefaultPermissions(ctx context.Context, mode Mode, d Definition, _ Call) error {
	switch mode {
	case ReadOnly:
		if d.Access == Read {
			return ctx.Err()
		}
	case Workspace:
		if d.Access <= Write {
			return ctx.Err()
		}
	case FullAccess:
		if d.Access <= ExternalWrite {
			return ctx.Err()
		}
	}
	return fmt.Errorf("tool %q denied in %q mode", d.Name, mode)
}

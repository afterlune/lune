// Package access supplies the application's permission profiles for embedded
// Lune sessions. The application registry still checks each tool's arguments.
package access

import (
	"context"
	"fmt"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/host/permissions"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type Mode string

const (
	ReadOnly   Mode = "read-only"
	Workspace  Mode = "workspace"
	FullAccess Mode = "full-access"
)

// Authorize implements lune.Config.Authorize. Pass the returned context to
// the tool so its registry can enforce the same ceiling. This check alone
// cannot sandbox arbitrary Go code.
func (m Mode) Authorize(ctx context.Context, d lune.Definition, _ lune.Call) (context.Context, error) {
	p, ok := (permissions.Default{}).Resolve(string(m))
	if !ok {
		return nil, fmt.Errorf("unknown permission mode %q", m)
	}
	switch d.Access {
	case lune.Read:
	case lune.Write:
		if !p.WriteWorkspace {
			return nil, fmt.Errorf("%w: tool %q in %q mode", lune.ErrPermissionDenied, d.Name, m)
		}
	case lune.Network, lune.ExternalWrite:
		if !p.Unrestricted {
			return nil, fmt.Errorf("%w: tool %q in %q mode", lune.ErrPermissionDenied, d.Name, m)
		}
	default:
		return nil, fmt.Errorf("unknown access for %q", d.Name)
	}
	return tool.WithPermissionMode(ctx, p.Name), ctx.Err()
}

// Package audit demonstrates an embedded host with a single permission profile.
// The model can discuss supplied input but cannot invoke registered tools.
package audit

import (
	"context"
	"errors"

	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/permissions"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type Provider struct{ permissions.Default }

func (Provider) Modes() []permissions.Mode {
	return []permissions.Mode{{Name: "audit", Description: "Review supplied input without calling tools"}}
}
func (p Provider) Resolve(name string) (permissions.Mode, bool) {
	return p.Modes()[0], name == "audit"
}
func (Provider) DefaultMode() string { return "audit" }
func (Provider) Fingerprint() string { return "audit-v1" }
func (Provider) Restrict(a, b string) (string, error) {
	if a == "audit" && b == "audit" {
		return a, nil
	}
	return "", errors.New("unknown audit profile")
}
func (Provider) Authorize(context.Context, tool.PermissionEvaluation) (tool.PermissionVerdict, error) {
	return tool.PermissionVerdict{Decision: tool.PermissionDeny, Reason: "audit disallows tools"}, nil
}
func (Provider) ToolVisible(context.Context, string, tool.Metadata, string, bool) bool { return false }

func New(config core.Config) (*core.Core, error) {
	config.PermissionProvider = Provider{}
	return core.New(config)
}

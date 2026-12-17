// Package permissions provides replaceable, instance-scoped authorization profiles.
package permissions

import (
	"context"
	"fmt"
	"github.com/afterlune/lune/core/tool"
)

// Mode describes the kernel-enforced ceiling, independently of the profile name.
type Mode struct {
	Name, Description                        string
	WriteWorkspace, Unrestricted, AutoReview bool
}
type Provider interface {
	tool.PermissionPolicy
	Modes() []Mode
	DefaultMode() string
	Resolve(string) (Mode, bool)
	Restrict(requested, limit string) (string, error)
	Fingerprint() string
}

// Default supplies the bundled policy. Its methods are safe for concurrent use.
type Default struct{}

func (Default) Modes() []Mode {
	return []Mode{
		{Name: "read-only", Description: "Read files and run isolated read-only commands"},
		{Name: "workspace", Description: "Edit the workspace and ask for network access or external edits", WriteWorkspace: true},
		{Name: "auto", Description: "Edit the workspace and review network access or external edits", WriteWorkspace: true, AutoReview: true},
		{Name: "full-access", Description: "Allow current-user access with destructive command checks", WriteWorkspace: true, Unrestricted: true},
	}
}
func (Default) DefaultMode() string { return "workspace" }
func (d Default) Resolve(name string) (Mode, bool) {
	for _, m := range d.Modes() {
		if m.Name == name {
			return m, true
		}
	}
	return Mode{}, false
}
func (Default) Fingerprint() string { return "lune-default-v2" }
func (d Default) Restrict(a, b string) (string, error) {
	if _, ok := d.Resolve(a); !ok {
		return "", fmt.Errorf("unknown permission %q", a)
	}
	if _, ok := d.Resolve(b); !ok {
		return "", fmt.Errorf("unknown permission %q", b)
	}
	for _, m := range d.Modes() {
		if m.Name == a || m.Name == b {
			return m.Name, nil
		}
	}
	return "", fmt.Errorf("incompatible permissions")
}
func (Default) Authorize(_ context.Context, e tool.PermissionEvaluation) (tool.PermissionVerdict, error) {
	return tool.PermissionVerdict{Decision: e.DefaultDecision, PathGrant: e.PathGrant}, nil
}
func Validate(p Provider) error {
	if p.Fingerprint() == "" {
		return fmt.Errorf("missing permission provider fingerprint")
	}
	seen := map[string]bool{}
	for _, m := range p.Modes() {
		r, ok := p.Resolve(m.Name)
		if !ok || m != r || m.Name == "" || seen[m.Name] || m.Unrestricted && !m.WriteWorkspace {
			return fmt.Errorf("invalid permission profile %q", m.Name)
		}
		seen[m.Name] = true
	}
	if !seen[p.DefaultMode()] {
		return fmt.Errorf("unknown default permission profile")
	}
	return nil
}

// Decision supplies the standard decision for each tool class.
func Decision(name string, class tool.PermissionClass) tool.PermissionDecisionKind {
	m, ok := (Default{}).Resolve(name)
	if !ok {
		return tool.PermissionDeny
	}
	if m.Unrestricted || class == tool.PermissionWorkspaceRead || class == tool.PermissionSessionControl {
		return tool.PermissionAllow
	}
	switch class {
	case tool.PermissionWorkspaceWrite:
		if m.WriteWorkspace {
			return tool.PermissionAllow
		}
		return tool.PermissionDeny
	case tool.PermissionNetwork, tool.PermissionCommand:
		if !m.WriteWorkspace {
			return tool.PermissionDeny
		}
	}
	return tool.PermissionRequireApproval
}

func IsDefault(p Provider) bool {
	switch p.(type) {
	case Default, *Default:
		return true
	}
	return false
}

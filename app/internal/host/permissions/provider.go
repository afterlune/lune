// Package permissions provides replaceable, instance-scoped authorization profiles.
package permissions

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/afterlune/lune/app/internal/host/tool"
)

// Mode describes the host-enforced ceiling, independently of the profile name.
type Mode struct {
	Name, Description            string
	WriteWorkspace, Unrestricted bool
}
type Provider interface {
	tool.PermissionPolicy
	Modes() []Mode
	DefaultMode() string
	Resolve(string) (Mode, bool)
	Restrict(requested, limit string) (string, error)
	Fingerprint() string
}

// Class names an additional effect declared by a permission provider.
// ReadOnly permits use in a read-only profile only if the tool is also marked
// read-only. Authorize is still required for every call.
type Class struct {
	Name     tool.PermissionClass
	ReadOnly bool
}

// ClassProvider is an optional capability of a Provider. The registry snapshots
// these declarations once. New classes default to requiring approval.
// Change Fingerprint when authorization rules change.
type ClassProvider interface {
	Provider
	PermissionClasses() []Class
}

// Classes returns a private snapshot. Providers cannot redefine built-in classes.
func Classes(p Provider) (map[tool.PermissionClass]Class, error) {
	owner, ok := p.(ClassProvider)
	if !ok {
		return nil, nil
	}
	declared := owner.PermissionClasses()
	classes := make(map[tool.PermissionClass]Class, len(declared))
	for _, class := range declared {
		name := string(class.Name)
		if name == "" || !utf8.ValidString(name) || strings.IndexFunc(name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
			return nil, fmt.Errorf("invalid permission class %q", name)
		}
		if _, exists := classes[class.Name]; exists || class.Name.Builtin() {
			return nil, fmt.Errorf("duplicate or reserved permission class %q", name)
		}
		classes[class.Name] = class
	}
	return classes, nil
}

// Default supplies the bundled policy. Its methods are safe for concurrent use.
type Default struct{}

func (Default) Modes() []Mode {
	return []Mode{
		{Name: "read-only", Description: "Read files and allow host-approved read-only operations"},
		{Name: "workspace", Description: "Edit the workspace and ask for network access or external edits", WriteWorkspace: true},
		{Name: "full-access", Description: "Allow current-user access", WriteWorkspace: true, Unrestricted: true},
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
	if !ok || !class.Builtin() {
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

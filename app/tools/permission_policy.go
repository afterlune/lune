package tools

import (
	"context"
	"encoding/json"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

// SupportsReadOnlySandbox reports whether the configured command tool can enforce
// a read-only, network-isolated execution boundary.
func (t *Toolset) SupportsReadOnlySandbox() bool {
	if t == nil {
		return false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.commandTool != nil && t.commandTool.supportsReadOnlySandbox()
}

// PermissionPolicy composes coding-tool policy with an optional host policy.
// The coding layer owns command-specific risk and sandbox constraints while
// Core retains permission modes, approvals, and durable authorization.
func (t *Toolset) PermissionPolicy(inner publictool.PermissionPolicy) publictool.PermissionPolicy {
	return codingPermissionPolicy{toolset: t, inner: inner}
}

type codingPermissionPolicy struct {
	toolset *Toolset
	inner   publictool.PermissionPolicy
}

func (p codingPermissionPolicy) UsesDefaultDecision(tool string) bool {
	return p.inner == nil && tool != "command" && tool != "command_input"
}

func (p codingPermissionPolicy) Authorize(ctx context.Context, eval publictool.PermissionEvaluation) (publictool.PermissionVerdict, error) {
	if p.inner != nil {
		return p.inner.Authorize(ctx, eval)
	}
	// Interactive input is already confined to an explicitly approved,
	// offline, read-only worker. The manager checks its owner on each input.
	if eval.Tool == "command_input" && eval.Metadata.PermissionClass == publictool.PermissionCommand && eval.Mode == string(PermissionModeWorkspace) {
		if p.toolset != nil {
			p.toolset.mu.RLock()
			_, builtin := p.toolset.tools["command_input"].(CommandInputTool)
			p.toolset.mu.RUnlock()
			if builtin {
				return publictool.PermissionVerdict{Decision: publictool.PermissionAllow}, nil
			}
		}
	}
	if eval.Tool != "command" || eval.Metadata.PermissionClass != publictool.PermissionCommand {
		return publictool.PermissionVerdict{Decision: eval.DefaultDecision, PathGrant: eval.PathGrant}, nil
	}
	network := commandRequestsNetwork(eval.Arguments)
	switch eval.Mode {
	case string(PermissionModeReadOnly):
		if network {
			return publictool.PermissionVerdict{Decision: publictool.PermissionDeny, Reason: "network is unavailable in read-only mode"}, nil
		}
		if !p.readOnlySandboxAvailable() {
			if !p.toolset.SupportsAdvisoryReadOnly() {
				return publictool.PermissionVerdict{Decision: publictool.PermissionDeny, Reason: "no offline workspace sandbox available"}, nil
			}
			if !eval.SessionApproved {
				return publictool.PermissionVerdict{Decision: publictool.PermissionRequireApproval, Reason: advisoryWarning}, nil
			}
		}
		return publictool.PermissionVerdict{Decision: publictool.PermissionAllow}, nil
	case string(PermissionModeWorkspace):
		if network {
			return publictool.PermissionVerdict{Decision: publictool.PermissionRequireApproval, Reason: "network access requires approval"}, nil
		}
		return publictool.PermissionVerdict{Decision: publictool.PermissionAllow}, nil
	default:
		return publictool.PermissionVerdict{Decision: eval.DefaultDecision, PathGrant: eval.PathGrant}, nil
	}
}

func (p codingPermissionPolicy) ToolVisible(ctx context.Context, name string, metadata publictool.Metadata, mode string, defaultVisible bool) bool {
	if visibility, ok := p.inner.(publictool.ToolVisibilityPolicy); ok && !visibility.ToolVisible(ctx, name, metadata, mode, defaultVisible) {
		return false
	}
	if name != "command" {
		return defaultVisible
	}
	if mode == string(PermissionModeReadOnly) {
		return p.readOnlySandboxAvailable() || (!publictool.NoInteractiveDecisions(ctx) && p.toolset.SupportsAdvisoryReadOnly())
	}
	return defaultVisible
}

func (p codingPermissionPolicy) readOnlySandboxAvailable() bool {
	return p.toolset != nil && p.toolset.SupportsReadOnlySandbox()
}

// SupportsAdvisoryReadOnly reports whether inspection commands require
// review because the sandbox cannot enforce a read-only workspace.
func (t *Toolset) SupportsAdvisoryReadOnly() bool {
	if t == nil {
		return false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.commandTool != nil && t.commandTool.supportsAdvisoryReadOnly()
}

func commandRequestsNetwork(arguments json.RawMessage) bool {
	var args struct {
		SandboxPermissions string `json:"sandbox_permissions"`
	}
	return json.Unmarshal(arguments, &args) == nil && args.SandboxPermissions == "network"
}

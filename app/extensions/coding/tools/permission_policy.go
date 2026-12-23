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
	commandTool := t.commandTool
	t.mu.RUnlock()
	return commandTool != nil && commandTool.supportsReadOnlySandbox()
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
	return p.inner == nil && tool != "command"
}

func (p codingPermissionPolicy) Authorize(ctx context.Context, eval publictool.PermissionEvaluation) (publictool.PermissionVerdict, error) {
	if p.inner != nil {
		return p.inner.Authorize(ctx, eval)
	}
	if eval.Tool != "command" || eval.Metadata.PermissionClass != publictool.PermissionCommand {
		return publictool.PermissionVerdict{Decision: eval.DefaultDecision, PathGrant: eval.PathGrant}, nil
	}
	network := commandRequestsNetwork(eval.Arguments)
	switch eval.Mode {
	case string(PermissionModeReadOnly):
		if !p.readOnlySandboxAvailable() || network {
			return publictool.PermissionVerdict{Decision: publictool.PermissionDeny, Reason: "network is unavailable in read-only mode"}, nil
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
		return p.readOnlySandboxAvailable()
	}
	return defaultVisible
}

func (p codingPermissionPolicy) readOnlySandboxAvailable() bool {
	return p.toolset != nil && p.toolset.SupportsReadOnlySandbox()
}

func commandRequestsNetwork(arguments json.RawMessage) bool {
	var args struct {
		SandboxPermissions string `json:"sandbox_permissions"`
	}
	return json.Unmarshal(arguments, &args) == nil && args.SandboxPermissions == "network"
}

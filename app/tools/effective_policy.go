package tools

import (
	"context"
	"errors"
	"os"
	"runtime"
	"slices"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

type effectiveSandboxPolicyContextKey struct{}

func withEffectiveSandboxPolicy(ctx context.Context, policy publictool.SandboxPolicy) context.Context {
	if ctx == nil {
		return nil
	}
	copied := policy
	copied.Grants = append([]publictool.PathGrant(nil), policy.Grants...)
	copied.CommandToolchainPaths = append([]string(nil), policy.CommandToolchainPaths...)
	copied.ProtectedPaths = append([]string(nil), policy.ProtectedPaths...)
	copied.DeniedReadPaths = append([]string(nil), policy.DeniedReadPaths...)
	return context.WithValue(ctx, effectiveSandboxPolicyContextKey{}, copied)
}

func effectiveSandboxPolicyFromContext(ctx context.Context) (publictool.SandboxPolicy, bool) {
	if ctx == nil {
		return publictool.SandboxPolicy{}, false
	}
	policy, ok := ctx.Value(effectiveSandboxPolicyContextKey{}).(publictool.SandboxPolicy)
	return policy, ok
}

func commandProtectedPaths(workspace, stateDir string, extra []string) []string {
	return dedupePaths(append(ResolveProtectedPaths(workspace, stateDir).CommandReadOnly, extra...))
}

// buildEffectiveCommandSandboxPolicy converges the permission mode, read-only
// execution constraint, inherited grants, toolchain paths, and protected paths into a
// single non-escalatable execution policy for OS sandboxes.
func buildEffectiveCommandSandboxPolicy(
	ctx context.Context,
	workspace string,
	stateDir string,
	extraProtected []string,
	toolchainPaths []string,
	supportsReadOnlySandbox bool,
) (publictool.SandboxPolicy, error) {
	mode := PermissionModeFromContext(ctx)
	if mode == "" {
		mode = PermissionModeWorkspace
	}
	policy := publictool.SandboxPolicy{
		PermissionMode:        string(mode),
		Workspace:             workspace,
		CommandToolchainPaths: slices.Clone(toolchainPaths),
		ProtectedPaths:        commandProtectedPaths(workspace, stateDir, extraProtected),
	}
	if mode == PermissionModeReadOnly || publictool.ReadOnlyShell(ctx) {
		if runtime.GOOS == "windows" {
			// AppContainer cannot mount the workspace read-only yet, so refuse
			// instead of silently running with write access.
			return publictool.SandboxPolicy{}, errors.New("read-only shell is not supported on Windows: the sandbox cannot make the workspace read-only")
		}
		if !supportsReadOnlySandbox {
			return publictool.SandboxPolicy{}, errors.New("read-only shell requires an active OS sandbox; cannot fall back to direct execution")
		}

		policy.PermissionMode = string(PermissionModeWorkspace)
		policy.ReadOnlyWorkspace = true
		policy.HostReadOnly = mode == PermissionModeReadOnly
		policy.IsolateHostRuntime = true
	} else if mode == PermissionModeWorkspace && runtime.GOOS == "linux" {
		policy.HostReadOnly = true
		policy.DeniedReadPaths = []string{publictool.ToolOutputDir()}
	} else if mode == PermissionModeFullAccess {
		policy.Network = true
		policy.HomeDir, _ = os.UserHomeDir()
	}
	if grant, ok := publictool.ApprovedPathGrantFromContext(ctx); ok {
		if policy.ReadOnlyWorkspace {
			grant.Access = publictool.PathRead
		}
		policy.Grants = append(policy.Grants, grant)
	}
	for _, path := range toolchainPaths {
		policy.Grants = append(policy.Grants, publictool.PathGrant{Path: path, Access: publictool.PathRead})
	}
	return policy, nil
}

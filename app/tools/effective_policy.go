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
	protected := commandProtectedPaths(workspace, stateDir, extraProtected)

	mode := resolvedMode(ctx)
	if mode == "" {
		mode = PermissionModeWorkspace
	}
	sandboxMode := mode

	readOnlyShell := sandboxMode == PermissionModeReadOnly || ReadOnlyShellFromContext(ctx)

	if readOnlyShell {
		if runtime.GOOS == "windows" {
			// AppContainer cannot mount the workspace read-only yet, so refuse
			// instead of silently running with write access.
			return publictool.SandboxPolicy{}, errors.New("read-only shell is not supported on Windows: the sandbox cannot make the workspace read-only")
		}
		if !supportsReadOnlySandbox {
			return publictool.SandboxPolicy{}, errors.New("read-only shell requires an active OS sandbox; cannot fall back to direct execution")
		}

		var grants []publictool.PathGrant
		if grant, ok := publictool.ApprovedPathGrantFromContext(ctx); ok {
			grant.Access = publictool.PathRead
			grants = append(grants, grant)
		}
		for _, path := range toolchainPaths {
			grants = append(grants, publictool.PathGrant{Path: path, Access: publictool.PathRead})
		}
		return publictool.SandboxPolicy{
			PermissionMode:        string(PermissionModeWorkspace),
			Workspace:             workspace,
			HomeDir:               "",
			Grants:                grants,
			CommandToolchainPaths: slices.Clone(toolchainPaths),
			ProtectedPaths:        protected,

			Network:            false,
			ReadOnlyWorkspace:  true,
			HostReadOnly:       mode == PermissionModeReadOnly,
			IsolateHostRuntime: true,
		}, nil
	}

	var grants []publictool.PathGrant
	if grant, ok := publictool.ApprovedPathGrantFromContext(ctx); ok {
		grants = append(grants, grant)
	}
	for _, path := range toolchainPaths {
		grants = append(grants, publictool.PathGrant{Path: path, Access: publictool.PathRead})
	}
	policy := publictool.SandboxPolicy{
		PermissionMode:        string(sandboxMode),
		Workspace:             workspace,
		Grants:                grants,
		CommandToolchainPaths: slices.Clone(toolchainPaths),
		ProtectedPaths:        protected,
		Network:               sandboxMode == PermissionModeFullAccess,
	}
	if sandboxMode == PermissionModeWorkspace && runtime.GOOS == "linux" {
		policy.HostReadOnly = true
		policy.DeniedReadPaths = []string{toolOutputDir()}
	}
	if sandboxMode == PermissionModeFullAccess {
		policy.HomeDir, _ = os.UserHomeDir()
	}
	return policy, nil
}

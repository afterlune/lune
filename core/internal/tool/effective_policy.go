package tool

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"

	publictool "github.com/afterlune/lune/core/tool"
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

// buildEffectiveCommandSandboxPolicy converges the permission mode, Plan
// ceiling, inherited grants, toolchain paths, and dynamic protected paths into a
// single non-escalatable execution policy for OS sandboxes.
func buildEffectiveCommandSandboxPolicy(
	ctx context.Context,
	workspace string,
	stateDir string,
	extraProtected []string,
	toolchainPaths []string,
	supportsReadOnlySandbox bool,
) (publictool.SandboxPolicy, error) {
	protected := dedupePaths(append(ResolveProtectedPaths(workspace, stateDir).CommandReadOnly, extraProtected...))

	mode := PermissionModeFromContext(ctx)
	if mode == "" {
		mode = PermissionModeWorkspace
	}
	sandboxMode := mode
	if sandboxMode == PermissionModeAuto {
		// Auto approval is resolved by the Core permission controller. Once
		// approved, execute with the regular workspace sandbox boundaries.
		sandboxMode = PermissionModeWorkspace
	}

	authorization := publictool.PlanAuthorizationFromContext(ctx)
	planReadOnly := publictool.PlanReadOnlyShell(ctx) || PlanModeFromContext(ctx)
	readOnlyShell := sandboxMode == PermissionModeReadOnly || planReadOnly

	if readOnlyShell {
		if runtime.GOOS == "windows" {
			// AppContainer cannot mount the workspace read-only yet, so refuse
			// instead of silently running with write access.
			return publictool.SandboxPolicy{}, errors.New("read-only shell is not supported on Windows: the sandbox cannot make the workspace read-only")
		}
		if !supportsReadOnlySandbox {
			return publictool.SandboxPolicy{}, errors.New("read-only shell requires an active OS sandbox; cannot fall back to direct execution")
		}
		credMatcher := newSensitiveCredentialMatcher()
		if matched, ok := credMatcher.Matches(workspace, true); ok {
			return publictool.SandboxPolicy{}, fmt.Errorf("Plan shell cannot run when workspace %q is inside sensitive credential path %q", workspace, matched)
		}
		var grants []publictool.PathGrant
		for _, grant := range authorization.Paths {
			if credMatcher.OverlapsSensitiveRoot(grant.Path) {
				continue
			}
			clamped := grant
			clamped.Access = publictool.PathRead
			grants = append(grants, clamped)
		}
		var filteredToolchains []string
		for _, path := range toolchainPaths {
			if credMatcher.OverlapsSensitiveRoot(path) {
				continue
			}
			filteredToolchains = append(filteredToolchains, path)
			grants = append(grants, publictool.PathGrant{Path: path, Access: publictool.PathRead})
		}
		return publictool.SandboxPolicy{
			PermissionMode:        string(PermissionModeWorkspace),
			Workspace:             workspace,
			HomeDir:               "",
			Grants:                grants,
			CommandToolchainPaths: filteredToolchains,
			ProtectedPaths:        protected,
			DeniedReadPaths:       credMatcher.SensitiveRoots(),
			Network:               false,
			ReadOnlyWorkspace:     true,
			HostReadOnly:          mode == PermissionModeReadOnly,
			IsolateHostRuntime:    true,
		}, nil
	}

	grants := append([]publictool.PathGrant(nil), authorization.Paths...)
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
		policy.DeniedReadPaths = append(newSensitiveCredentialMatcher().SensitiveRoots(), toolOutputDir())
	}
	if sandboxMode == PermissionModeFullAccess {
		policy.HomeDir, _ = os.UserHomeDir()
	}
	return policy, nil
}

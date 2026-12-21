package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	publictool "github.com/afterlune/lune/core/tool"
	codingworkspace "github.com/afterlune/lune/ext/coding/workspace"
)

// Compile-time checks that coding tools implement Core's generic auth interfaces.
var (
	_ publictool.AuthorizableTool    = CommandTool{}
	_ publictool.FingerprintTool     = CommandTool{}
	_ publictool.ReadOnlySandboxTool = CommandTool{}
	_ publictool.SelfBudgetedTool    = CommandTool{}

	_ publictool.AuthorizableTool  = CommandControlTool{}
	_ publictool.FallbackOwnerTool = CommandControlTool{}
	_ publictool.AvailabilityTool  = CommandControlTool{}
	_ publictool.SelfBudgetedTool  = CommandControlTool{}

	_ publictool.AuthorizableTool   = ReadFileTool{}
	_ publictool.StreamReadableTool = ReadFileTool{}
	_ publictool.AuthorizableTool   = ReadImageTool{}
	_ publictool.StreamReadableTool = ReadImageTool{}
	_ publictool.AuthorizableTool   = ListDirTool{}
	_ publictool.StreamReadableTool = ListDirTool{}
	_ publictool.AuthorizableTool   = GlobTool{}
	_ publictool.StreamReadableTool = GlobTool{}
	_ publictool.AuthorizableTool   = GrepTool{}
	_ publictool.StreamReadableTool = GrepTool{}

	_ publictool.AuthorizableTool = WriteFileTool{}
	_ publictool.AuthorizableTool = EditFileTool{}
)

func (t CommandTool) currentToolchainPaths() []string {
	if t.toolchainMu != nil && t.toolchainPathsRef != nil {
		t.toolchainMu.RLock()
		defer t.toolchainMu.RUnlock()
		return slices.Clone(*t.toolchainPathsRef)
	}
	return slices.Clone(t.CommandToolchainPaths)
}

func (t CommandTool) SetCommandToolchainPaths(paths []string) {
	if t.toolchainMu != nil && t.toolchainPathsRef != nil {
		t.toolchainMu.Lock()
		*t.toolchainPathsRef = slices.Clone(paths)
		t.toolchainMu.Unlock()
	}
}

func (t CommandTool) SetOutputMaxLines(limit int) {
	if t.outputMaxLinesRef != nil {
		if limit < 0 {
			limit = 0
		}
		t.outputMaxLinesRef.Store(int64(limit))
	}
}

func (t CommandTool) GetOutputMaxLines() int {
	if t.outputMaxLinesRef != nil {
		return int(t.outputMaxLinesRef.Load())
	}
	return t.OutputMaxLines
}

func (t CommandTool) SupportsReadOnlySandbox() bool { return t.supportsReadOnlySandbox() }
func (t CommandTool) SelfBudgetsOutput() bool       { return t.selfBudgetsOutput() }

func (t CommandTool) ExecutionFingerprint() string {
	workspace := t.Workspace
	if t.workspace != nil {
		if root, release, err := t.workspace.acquireRoot(); err == nil {
			workspace = root.Name()
			release()
		}
	}
	toolchains := t.currentToolchainPaths()
	parts := []string{"workspace=" + workspace, "sandboxDisabled=" + fmt.Sprint(IsSandboxDisabled(t.AllowLocalCommand))}
	if wsID, err := codingworkspace.FilesystemIdentity(workspace); err == nil && wsID != "" {
		parts = append(parts, "workspaceID="+wsID)
	}
	if len(toolchains) > 0 {
		parts = append(parts, "toolchains="+strings.Join(toolchains, ","))
	}
	return strings.Join(parts, ";")
}

func (t CommandTool) PrepareAuthorization(ctx context.Context, arguments json.RawMessage, mode string, planMode bool) (publictool.AuthorizationPrep, error) {
	var commandRequest commandArguments
	if err := decodeArguments(arguments, &commandRequest); err != nil {
		return publictool.AuthorizationPrep{}, fmt.Errorf("invalid command arguments: %w", err)
	}
	var prep publictool.AuthorizationPrep
	prep.Background = commandRequest.Background
	if commandRequest.Command != "" {
		if reason := commandPolicy(ctx).ExtremeDangerCommandReason(commandRequest.Command); reason != "" {
			return publictool.AuthorizationPrep{}, &publictool.ExecutionBlockerError{Tool: "command", Reason: "command matches a blocked dangerous pattern: " + reason}
		}
		if destructiveReason := commandPolicy(ctx).DestructiveConfirmReason(commandRequest.Command); destructiveReason != "" {
			prep.RequireExplicitConfirmation = true
			switch {
			case PermissionMode(mode) == PermissionModeReadOnly:
				prep.Reason = "Irreversible destructive commands are not allowed in read-only mode: " + destructiveReason
			case planMode:
				prep.Reason = "Irreversible destructive commands are not allowed in Plan mode: " + destructiveReason
			default:
				prep.Reason = "Irreversible destructive operation requires explicit confirmation: " + destructiveReason
			}
		}
	}
	if planMode {
		if !t.supportsReadOnlySandbox() {
			prep.PlanSandboxUnavailableReason = fmt.Sprintf("tool %q requires an active OS read-only, network-isolated sandbox in Plan mode", "command")
		} else {
			prep.PlanReadOnlyShell = true
		}
	}
	switch commandRequest.SandboxPermissions {
	case "", "default":
	case "network":
		if planMode || publictool.PlanReadOnlyShell(ctx) || prep.PlanReadOnlyShell || PermissionMode(mode) == PermissionModeReadOnly {
			return publictool.AuthorizationPrep{}, &publictool.ExecutionBlockerError{Tool: "command", Reason: "sandbox_denied: network is unavailable in Plan or read-only mode"}
		}
		if strings.TrimSpace(commandRequest.Justification) == "" {
			return publictool.AuthorizationPrep{}, errors.New("network access requires justification")
		}
		prep.NetworkCommand = true
		prep.ExtraFingerprint = ";network=requested"
	default:
		return publictool.AuthorizationPrep{}, errors.New("unknown sandbox_permissions")
	}
	if reporter, ok := t.Executor.(interface{ Capabilities() []string }); ok && slices.Contains(reporter.Capabilities(), "sandbox-policy") {
		prep.OfflineCommand = !prep.NetworkCommand && PermissionMode(mode) == PermissionModeWorkspace
	} else if PermissionMode(mode) != PermissionModeFullAccess {
		return publictool.AuthorizationPrep{}, errors.New("restricted commands require an OS sandbox")
	}
	return prep, nil
}

func (t CommandTool) FinalizeAuthorization(ctx context.Context, arguments json.RawMessage, prep publictool.AuthorizationPrep) (context.Context, error) {
	if PlanModeFromContext(ctx) {
		ctx = publictool.WithPlanReadOnlyShell(ctx, true)
	}
	workspace := t.Workspace
	if t.workspace != nil {
		resolved, err := t.workspace.resolvedPath()
		if err != nil {
			return ctx, err
		}
		workspace = resolved
	} else if resolved, err := canonicalWorkspace(workspace); err == nil {
		workspace = resolved
	}
	policy, err := buildEffectiveCommandSandboxPolicy(
		ctx,
		workspace,
		t.StateDir,
		t.ProtectedPaths,
		t.currentToolchainPaths(),
		t.supportsReadOnlySandbox(),
	)
	if err != nil {
		if publictool.NoInteractiveDecisions(ctx) {
			return ctx, &publictool.ExecutionBlockerError{Tool: "command", Reason: err.Error()}
		}
		return ctx, err
	}
	if prep.NetworkCommand && !policy.ReadOnlyWorkspace {
		policy.Network = true
	}
	ctx = withEffectiveSandboxPolicy(ctx, policy)
	if publictool.NoInteractiveDecisions(ctx) {
		var request struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(arguments, &request) == nil && request.Command != "" {
			if commandPolicy(ctx).HighRiskCommandReason(request.Command) != "" && !commandApproved(request.Command, publictool.PlanAuthorizationFromContext(ctx).ApprovedHighRiskCommands) {
				return ctx, &publictool.ExecutionBlockerError{Tool: "command", Reason: "high-risk command is not individually approved in the plan"}
			}
		}
	}
	return ctx, nil
}

func (c CommandControlTool) OwnsCall(ctx context.Context, args json.RawMessage) bool {
	return c.Manager != nil && c.authorizeCommand(ctx, args) == nil
}

func (c CommandControlTool) PrepareAuthorization(ctx context.Context, args json.RawMessage, _ string, _ bool) (publictool.AuthorizationPrep, error) {
	return publictool.AuthorizationPrep{}, c.authorizeCommand(ctx, args)
}

func (c CommandControlTool) FinalizeAuthorization(ctx context.Context, _ json.RawMessage, _ publictool.AuthorizationPrep) (context.Context, error) {
	return ctx, nil
}

func (c CommandControlTool) SelfBudgetsOutput() bool { return c.selfBudgetsOutput() }

func isOrdinaryHostRead(arguments json.RawMessage, grant *publictool.PathGrant) bool {
	if grant == nil || grant.Access != publictool.PathRead {
		return false
	}
	raw, err := extractTargetPathArgument(arguments)
	spill := canonicalizeExistingOrMissing(toolOutputDir())
	return err == nil && spill != "" &&
		!pathWithin("/proc", grant.Path) && !pathWithin("/sys", grant.Path) && !pathWithin("/dev", grant.Path) &&
		!pathWithin(filepath.Clean(toolOutputDir()), filepath.Clean(raw)) &&
		!pathWithin(spill, grant.Path) && !pathWithin(grant.Path, spill)
}

func checkWriteBoundary(workspace, stateDir string, protected []string, arguments json.RawMessage) error {
	rawPath, err := extractTargetPathArgument(arguments)
	if err != nil {
		return nil
	}
	targetAbs, err := resolveRequestedFileTarget(workspace, rawPath, pathFile)
	if err != nil {
		return nil
	}
	effective := protected
	if workspace != "" {
		effective = ResolveProtectedPaths(workspace, stateDir).FileWrite
	}
	if matched, ok := IsProtectedWriteTarget(targetAbs, effective); ok {
		return protectedWriteError(rawPath, matched)
	}
	return nil
}

func (t ReadFileTool) PrepareAuthorization(ctx context.Context, args json.RawMessage, _ string, _ bool) (publictool.AuthorizationPrep, error) {
	grant, err := t.PathAccessRequest(ctx, args)
	if err != nil {
		return publictool.AuthorizationPrep{}, err
	}
	return publictool.AuthorizationPrep{PathGrant: grant, OrdinaryHostRead: isOrdinaryHostRead(args, grant)}, nil
}
func (t ReadFileTool) FinalizeAuthorization(ctx context.Context, _ json.RawMessage, _ publictool.AuthorizationPrep) (context.Context, error) {
	return ctx, nil
}
func (ReadFileTool) ValidStreamRead(args json.RawMessage) bool {
	_, _, _, err := parseReadFileArgs(args)
	return err == nil
}

func (t ReadImageTool) SetMaxBytes(limit int64) {
	if t.maxFileBytesRef != nil {
		t.maxFileBytesRef.Store(limit)
	}
}
func (t ReadImageTool) PrepareAuthorization(ctx context.Context, args json.RawMessage, _ string, _ bool) (publictool.AuthorizationPrep, error) {
	grant, err := t.PathAccessRequest(ctx, args)
	if err != nil {
		return publictool.AuthorizationPrep{}, err
	}
	return publictool.AuthorizationPrep{PathGrant: grant, OrdinaryHostRead: isOrdinaryHostRead(args, grant)}, nil
}
func (t ReadImageTool) FinalizeAuthorization(ctx context.Context, _ json.RawMessage, _ publictool.AuthorizationPrep) (context.Context, error) {
	return ctx, nil
}
func (ReadImageTool) ValidStreamRead(args json.RawMessage) bool {
	_, err := parseReadImageArgs(args)
	return err == nil
}

func (t ListDirTool) PrepareAuthorization(ctx context.Context, args json.RawMessage, _ string, _ bool) (publictool.AuthorizationPrep, error) {
	grant, err := t.PathAccessRequest(ctx, args)
	if err != nil {
		return publictool.AuthorizationPrep{}, err
	}
	return publictool.AuthorizationPrep{PathGrant: grant, OrdinaryHostRead: isOrdinaryHostRead(args, grant)}, nil
}
func (t ListDirTool) FinalizeAuthorization(ctx context.Context, _ json.RawMessage, _ publictool.AuthorizationPrep) (context.Context, error) {
	return ctx, nil
}
func (ListDirTool) ValidStreamRead(args json.RawMessage) bool {
	_, _, err := parseListDirArgs(args)
	return err == nil
}

func (t GlobTool) PrepareAuthorization(ctx context.Context, args json.RawMessage, _ string, _ bool) (publictool.AuthorizationPrep, error) {
	grant, err := t.PathAccessRequest(ctx, args)
	if err != nil {
		return publictool.AuthorizationPrep{}, err
	}
	return publictool.AuthorizationPrep{PathGrant: grant, OrdinaryHostRead: isOrdinaryHostRead(args, grant)}, nil
}
func (t GlobTool) FinalizeAuthorization(ctx context.Context, _ json.RawMessage, _ publictool.AuthorizationPrep) (context.Context, error) {
	return ctx, nil
}
func (GlobTool) ValidStreamRead(args json.RawMessage) bool {
	_, _, _, err := parseGlobArgs(args)
	return err == nil
}

func (t GrepTool) PrepareAuthorization(ctx context.Context, args json.RawMessage, _ string, _ bool) (publictool.AuthorizationPrep, error) {
	grant, err := t.PathAccessRequest(ctx, args)
	if err != nil {
		return publictool.AuthorizationPrep{}, err
	}
	return publictool.AuthorizationPrep{PathGrant: grant, OrdinaryHostRead: isOrdinaryHostRead(args, grant)}, nil
}
func (t GrepTool) FinalizeAuthorization(ctx context.Context, _ json.RawMessage, _ publictool.AuthorizationPrep) (context.Context, error) {
	return ctx, nil
}
func (GrepTool) ValidStreamRead(args json.RawMessage) bool {
	_, _, _, err := parseGrepArgs(args)
	return err == nil
}

func (t WriteFileTool) PrepareAuthorization(ctx context.Context, args json.RawMessage, _ string, _ bool) (publictool.AuthorizationPrep, error) {
	grant, err := t.PathAccessRequest(ctx, args)
	if err != nil {
		return publictool.AuthorizationPrep{}, err
	}
	if err := checkWriteBoundary(t.Workspace, t.StateDir, t.ProtectedPaths, args); err != nil {
		return publictool.AuthorizationPrep{}, err
	}
	return publictool.AuthorizationPrep{PathGrant: grant}, nil
}
func (t WriteFileTool) FinalizeAuthorization(ctx context.Context, _ json.RawMessage, _ publictool.AuthorizationPrep) (context.Context, error) {
	return ctx, nil
}

func (t EditFileTool) PrepareAuthorization(ctx context.Context, args json.RawMessage, _ string, _ bool) (publictool.AuthorizationPrep, error) {
	grant, err := t.PathAccessRequest(ctx, args)
	if err != nil {
		return publictool.AuthorizationPrep{}, err
	}
	if err := checkWriteBoundary(t.Workspace, t.StateDir, t.ProtectedPaths, args); err != nil {
		return publictool.AuthorizationPrep{}, err
	}
	return publictool.AuthorizationPrep{PathGrant: grant}, nil
}
func (t EditFileTool) FinalizeAuthorization(ctx context.Context, _ json.RawMessage, _ publictool.AuthorizationPrep) (context.Context, error) {
	return ctx, nil
}

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	codingworkspace "github.com/afterlune/lune/app/extensions/coding/workspace"
)

// Compile-time checks that coding tools implement Core's generic auth interfaces.
var (
	_ publictool.AuthorizableTool           = CommandTool{}
	_ publictool.ApprovalArgumentNormalizer = CommandTool{}
	_ publictool.FingerprintTool            = CommandTool{}
	_ publictool.SelfBudgetedTool           = CommandTool{}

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
	shell := "/bin/sh"
	if runtime.GOOS == "windows" {
		shell = "cmd.exe"
	}
	parts := []string{
		"workspace=" + workspace,
		"shell=" + shell,
		"sandbox=" + fmt.Sprint(!IsSandboxDisabled(t.AllowLocalCommand)),
	}
	if wsID, err := codingworkspace.FilesystemIdentity(workspace); err == nil && wsID != "" {
		parts = append(parts, "workspaceID="+wsID)
	}
	if len(toolchains) > 0 {
		parts = append(parts, "toolchains="+strings.Join(toolchains, ","))
	}
	return strings.Join(parts, ";")
}

func (t CommandTool) NormalizeApprovalArguments(arguments json.RawMessage, fingerprint string) json.RawMessage {
	if !strings.HasSuffix(fingerprint, ";network=requested") {
		return arguments
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(arguments, &args) != nil || string(args["sandbox_permissions"]) != `"network"` {
		return arguments
	}
	delete(args, "justification")
	normalized, err := json.Marshal(args)
	if err != nil {
		return arguments
	}
	return normalized
}

func (t CommandTool) PrepareAuthorization(ctx context.Context, arguments json.RawMessage, mode string, restricted bool) (publictool.AuthorizationPrep, error) {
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
			if restricted || PermissionMode(mode) == PermissionModeReadOnly {
				return publictool.AuthorizationPrep{}, &publictool.ExecutionBlockerError{Tool: "command", Reason: "irreversible destructive commands are not allowed in read-only mode: " + destructiveReason}
			}
			prep.RequireExplicitConfirmation = true
			prep.Reason = "Irreversible destructive operation requires explicit confirmation: " + destructiveReason
		}
	}
	if restricted || PermissionMode(mode) == PermissionModeReadOnly {
		if !t.supportsReadOnlySandbox() {
			return publictool.AuthorizationPrep{}, &publictool.ExecutionBlockerError{Tool: "command", Reason: "read-only commands require an active OS read-only, network-isolated sandbox"}
		}
		prep.ReadOnlyShell = true
	}
	switch commandRequest.SandboxPermissions {
	case "", "default":
	case "network":
		if restricted || prep.ReadOnlyShell || ReadOnlyShellFromContext(ctx) || PermissionMode(mode) == PermissionModeReadOnly {
			output := model.NewToolOutputText(`{"error":"sandbox_denied","permission":"network","reason":"network is unavailable in read-only mode"}`)
			return publictool.AuthorizationPrep{}, &publictool.ExecutionBlockerError{
				Tool: "command", Reason: "network is unavailable in read-only mode", ModelOutput: &output,
			}
		}
		if strings.TrimSpace(commandRequest.Justification) == "" {
			return publictool.AuthorizationPrep{}, errors.New("network access requires justification")
		}
		prep.ExtraFingerprint = ";network=requested"
	default:
		return publictool.AuthorizationPrep{}, errors.New("unknown sandbox_permissions")
	}
	if PermissionMode(mode) != PermissionModeFullAccess {
		reporter, ok := t.Executor.(interface{ Capabilities() []string })
		if !ok || !slices.Contains(reporter.Capabilities(), "sandbox-policy") {
			return publictool.AuthorizationPrep{}, errors.New("restricted commands require an OS sandbox")
		}
	}
	return prep, nil
}

func (t CommandTool) FinalizeAuthorization(ctx context.Context, arguments json.RawMessage, prep publictool.AuthorizationPrep) (context.Context, error) {
	if prep.ReadOnlyShell {
		ctx = publictool.WithReadOnlyShell(ctx, true)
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
	var commandRequest commandArguments
	_ = json.Unmarshal(arguments, &commandRequest)
	if commandRequest.SandboxPermissions == "network" && !policy.ReadOnlyWorkspace {
		policy.Network = true
	}
	ctx = withEffectiveSandboxPolicy(ctx, policy)
	if publictool.NoInteractiveDecisions(ctx) {
		if commandRequest.Command != "" {
			if commandPolicy(ctx).HighRiskCommandReason(commandRequest.Command) != "" {
				return ctx, &publictool.ExecutionBlockerError{Tool: "command", Reason: "high-risk command requires interactive approval"}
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

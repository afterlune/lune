package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	workspacefs "github.com/afterlune/lune/app/extensions/workspace"
	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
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

	_ publictool.AuthorizableTool = WriteFileTool{}
	_ publictool.AuthorizableTool = EditFileTool{}
)

func (t CommandTool) currentToolchainPaths() ([]string, error) {
	if t.toolchainPaths != nil {
		return t.toolchainPaths(), nil
	}
	// A directly constructed command has not passed through NewToolset.
	return NormalizeCommandToolchainPaths(t.CommandToolchainPaths)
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
	shell, _ := directShell()
	if local, ok := t.Executor.(localCommandEnvironment); ok {
		shell, _ = local.LocalCommandEnvironment(nil)
	}
	parts := []string{
		"workspace=" + workspace,
		"shell=" + shell,
		"sandbox=" + fmt.Sprint(!IsSandboxDisabled(t.AllowLocalCommand)),
	}
	if wsID, err := workspacefs.FilesystemIdentity(workspace); err == nil && wsID != "" {
		parts = append(parts, "workspaceID="+wsID)
	}
	if toolchains, err := t.currentToolchainPaths(); err != nil {
		parts = append(parts, "invalid-toolchains")
	} else if len(toolchains) > 0 {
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

const advisoryWarning = "The sandbox cannot enforce read-only access. This command may modify workspace files. Only allow it after checking that it is an offline inspection command."

// The interactive protocol belongs to the local worker, even when an MCP
// server supplies the non-interactive command implementation.
func (t CommandTool) OwnsCall(_ context.Context, raw json.RawMessage) bool {
	var args commandArguments
	return decodeArguments(raw, &args) == nil && args.TTY
}

func (t CommandTool) PrepareAuthorization(ctx context.Context, arguments json.RawMessage, mode string, restricted bool) (publictool.AuthorizationPrep, error) {
	var commandRequest commandArguments
	if err := decodeArguments(arguments, &commandRequest); err != nil {
		return publictool.AuthorizationPrep{}, fmt.Errorf("invalid command arguments: %w", err)
	}
	var prep publictool.AuthorizationPrep
	prep.Background = commandRequest.Background
	if commandRequest.TTY {
		if restricted || PermissionMode(mode) == PermissionModeReadOnly || !t.interactive() || commandRequest.Background || commandRequest.SandboxPermissions == "network" || publictool.NoInteractiveDecisions(ctx) || publictool.ReadOnlyShell(ctx) {
			return prep, errors.New("interactive mode requires an approved offline foreground terminal")
		}
		prep.RequireApproval = true
		prep.ExtraFingerprint = ";tty=isolated"
		prep.Reason = "Allow interactive input to this process until the task ends? The workspace is read-only; temporary files are writable and networking is disabled."
	}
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
		switch {
		case t.supportsReadOnlySandbox():
			prep.ReadOnlyShell = true
		case t.supportsAdvisoryReadOnly() && !publictool.ReadOnlyShell(ctx):
			if publictool.NoInteractiveDecisions(ctx) || commandRequest.Background {
				return publictool.AuthorizationPrep{}, &publictool.ExecutionBlockerError{Tool: "command", Reason: "advisory read-only commands require interactive approval and foreground execution"}
			}
			prep.RequireApproval = true
			prep.ExtraFingerprint = ";read-only=advisory"
			prep.Reason = advisoryWarning
		default:
			return publictool.AuthorizationPrep{}, &publictool.ExecutionBlockerError{Tool: "command", Reason: "read-only commands require an offline OS sandbox"}
		}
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
		if !t.sandboxCapability("sandbox-policy") {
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
	var commandRequest commandArguments
	if err := decodeArguments(arguments, &commandRequest); err != nil {
		return ctx, err
	}
	if commandRequest.TTY {
		if !prep.RequireApproval || prep.ExtraFingerprint != ";tty=isolated" {
			return ctx, errors.New("missing terminal authorization")
		}
		policy, err := buildEffectiveCommandSandboxPolicy(publictool.WithReadOnlyShell(ctx, true), workspace, t.StateDir, t.ProtectedPaths, nil, t.supportsReadOnlySandbox())
		if err != nil {
			return ctx, err
		}
		policy.HostReadOnly = false
		policy.Grants = nil
		return withEffectiveSandboxPolicy(context.WithValue(ctx, ttyAuthorization{}, true), policy), nil
	}
	roots, err := t.currentToolchainPaths()
	if err != nil {
		return ctx, err
	}
	if prep.RequireApproval {
		if !t.supportsAdvisoryReadOnly() || publictool.ReadOnlyShell(ctx) || publictool.NoInteractiveDecisions(ctx) || commandRequest.Background || commandRequest.SandboxPermissions == "network" {
			return ctx, errors.New("invalid advisory read-only command")
		}
		// Only this command gets the reviewed offline policy. Keep the
		// caller's read-only mode and do not inherit any external grants.
		return withEffectiveSandboxPolicy(ctx, publictool.SandboxPolicy{
			PermissionMode: string(PermissionModeWorkspace), Workspace: workspace,
			AdvisoryReadOnly: true, IsolateHostRuntime: true,
			ProtectedPaths:        commandProtectedPaths(workspace, t.StateDir, t.ProtectedPaths),
			CommandToolchainPaths: roots,
		}), nil
	}
	policy, err := buildEffectiveCommandSandboxPolicy(ctx, workspace, t.StateDir, t.ProtectedPaths, roots, t.supportsReadOnlySandbox())
	if err != nil {
		if publictool.NoInteractiveDecisions(ctx) {
			return ctx, &publictool.ExecutionBlockerError{Tool: "command", Reason: err.Error()}
		}
		return ctx, err
	}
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
	var ref struct {
		ID string `json:"command_id"`
	}
	if c.Manager == nil || json.Unmarshal(args, &ref) != nil {
		return false
	}
	// Remote command controls require their own handle. An ID-less query
	// is local history discovery and must never send a page anchor to MCP.
	if !c.Stop && ref.ID == "" {
		return true
	}
	return c.Manager.Manages(ctx, publictool.CallIdentityFromContext(ctx).SessionID, ref.ID)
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
	spill := canonicalizeExistingOrMissing(publictool.ToolOutputDir())
	return err == nil && spill != "" &&
		!pathWithin("/proc", grant.Path) && !pathWithin("/sys", grant.Path) && !pathWithin("/dev", grant.Path) &&
		!pathWithin(filepath.Clean(publictool.ToolOutputDir()), filepath.Clean(raw)) &&
		!pathWithin(spill, grant.Path) && !pathWithin(grant.Path, spill)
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

func (t WriteFileTool) PrepareAuthorization(ctx context.Context, args json.RawMessage, _ string, _ bool) (publictool.AuthorizationPrep, error) {
	path, err := extractTargetPathArgument(args)
	if err != nil {
		return publictool.AuthorizationPrep{}, err
	}
	return prepareMutation(t.Workspace, t.StateDir, t.ProtectedPaths, path, false)
}
func (t WriteFileTool) FinalizeAuthorization(ctx context.Context, _ json.RawMessage, prep publictool.AuthorizationPrep) (context.Context, error) {
	return context.WithValue(ctx, approvedFileKey{}, prep.ExtraFingerprint), nil
}

func (t EditFileTool) PrepareAuthorization(ctx context.Context, args json.RawMessage, _ string, _ bool) (publictool.AuthorizationPrep, error) {
	path, err := extractTargetPathArgument(args)
	if err != nil {
		return publictool.AuthorizationPrep{}, err
	}
	return prepareMutation(t.Workspace, t.StateDir, t.ProtectedPaths, path, true)
}
func (t EditFileTool) FinalizeAuthorization(ctx context.Context, _ json.RawMessage, prep publictool.AuthorizationPrep) (context.Context, error) {
	return context.WithValue(ctx, approvedFileKey{}, prep.ExtraFingerprint), nil
}

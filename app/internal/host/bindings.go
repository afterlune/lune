// Package core exposes the agent runtime without terminal presentation details.
//
// State changes are persisted before their effects run: tool invocations and
// approval decisions are stored first, and one invocation ID runs at most once
// across retry, recovery and crash takeover. Conversation history is
// append-only apart from compaction; declared tool definitions only grow and
// instruction text stays byte-stable within a session.
//
// Interactive approval offers allow-once, allow-session and deny. Only the
// user's explicit session choice persists with the session; new and forked
// sessions inherit neither approvals nor directory grants.
//
// Replaceable kernel providers register through provider slots. Config.Require
// lists the capabilities each slot must declare at startup, and startup fails
// when one is missing. Higher-level tool and feature composition lives in
// the application bootstrap. A requested sandbox restriction that the OS cannot enforce
// fails explicitly instead of falling back to direct execution.
package core

import (
	projectconfig "github.com/afterlune/lune/app/internal/host/internal/config"

	runtimetool "github.com/afterlune/lune/app/internal/host/internal/tool"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	profiles "github.com/afterlune/lune/app/internal/host/permissions"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

type ProjectConfig = projectconfig.ProjectConfig
type RuntimeConfig = projectconfig.RuntimeConfig
type ProjectAttachmentLimits = projectconfig.AttachmentLimits

func DefaultProjectConfig() ProjectConfig { return projectconfig.DefaultProjectConfig() }
func New(config Config) (*Core, error) {
	return NewWithRegistry(config, func(_ string, opts ...runtimetool.RegistryOptions) (*runtimetool.Registry, error) {
		if len(opts) > 0 {
			return runtimetool.NewRegistryWithOptions(opts[0])
		}
		return runtimetool.NewRegistry()
	})
}

const CommandRunning = publictool.CommandRunning
const CommandStopping = publictool.CommandStopping
const CommandSucceeded = publictool.CommandSucceeded
const CommandFailed = publictool.CommandFailed
const CommandCancelled = publictool.CommandCancelled
const CommandTimedOut = publictool.CommandTimedOut
const CommandInterrupted = publictool.CommandInterrupted

var ErrCheckpointUpgradeRequired = storage.ErrCheckpointUpgradeRequired
var ErrWorkspaceBusy = storage.ErrWorkspaceBusy

type CommandInfo = publictool.CommandInfo
type CommandOptions = publictool.CommandOptions
type CommandOutput = publictool.CommandOutput
type CommandReadOptions = publictool.CommandReadOptions
type CommandStatus = publictool.CommandStatus
type PermissionProvider = profiles.Provider
type PermissionProfile = profiles.Mode
type ResponseText = publicmodel.ResponseText
type ResponseTextFormat = publicmodel.ResponseTextFormat
type SessionStore = storage.SessionStore
type LeaseGuard = storage.LeaseGuard
type Lease = storage.Lease
type PermissionDecisionKind = publictool.PermissionDecisionKind
type PermissionEvaluation = publictool.PermissionEvaluation
type PermissionVerdict = publictool.PermissionVerdict
type PermissionPolicy = publictool.PermissionPolicy
type ToolVisibilityPolicy = publictool.ToolVisibilityPolicy
type ToolInvocation = publictool.ToolInvocation
type ToolInvoker = publictool.ToolInvoker
type ToolInterceptor = publictool.Interceptor
type SuspendError = publictool.SuspendError

const TextFormatText = publicmodel.TextFormatText
const TextFormatJSONObject = publicmodel.TextFormatJSONObject
const TextFormatJSONSchema = publicmodel.TextFormatJSONSchema
const PermissionAllow = publictool.PermissionAllow
const PermissionDeny = publictool.PermissionDeny
const PermissionRequireApproval = publictool.PermissionRequireApproval

type WorkspaceUse = storage.WorkspaceUse
type WorkspaceCoordinator = storage.WorkspaceCoordinator
type WorkspaceRebind = storage.WorkspaceRebind
type ProjectRuntimeConfig = RuntimeConfig

package runtime

import (
	"context"

	publicmodel "github.com/afterlune/luneCore/model"
)

// SubagentAssignment describes one subagent branch requested by a parent agent.
type SubagentAssignment struct {
	SessionID      string
	RunID          string
	ExecutionID    string
	ParentAgentID  string
	AgentID        string
	TeamDispatchID string
	ID             string
	RequestedModel string
	Task           string
	DispatchMode   string
	Depth          int
	MaxDepth       int
	PermissionMode string
	PlanMode       bool
}

// SubagentBranchPlan overrides how a subagent branch is configured before
// luneGraph executes it. Zero-value fields preserve defaults.
type SubagentBranchPlan struct {
	ModelProfile         string
	MaxToolRounds        int
	ReasoningEffort      string
	PersonalInstructions string
	SelectedCategories   []string
}

// SubagentBranchInfo identifies a checkpointed subagent branch when resolving
// its model provider (including after crash/restart recovery).
type SubagentBranchInfo struct {
	SessionID    string
	RunID        string
	ExecutionID  string
	AgentID      string
	TeamRunID    string
	TeamTaskID   string
	ModelProfile string
	Provider     string
	Model        string
	Depth        int
}

// SubagentScheduler customizes subagent concurrency, admission control,
// profile routing, and per-branch configuration without modifying luneGraph.
type SubagentScheduler interface {
	MaxParallelAgents(defaultLimit int) int
	Schedule(ctx context.Context, assignment SubagentAssignment) (SubagentBranchPlan, error)
}

// SubagentProviderResolver is optionally implemented by a SubagentScheduler
// to supply a custom model.Provider for subagent branches (deterministically
// across crash/restart recovery). Returning (nil, nil) falls back to Core's
// default ModelConfig catalog provider.
type SubagentProviderResolver interface {
	ResolveProvider(ctx context.Context, branch SubagentBranchInfo) (publicmodel.Provider, error)
}

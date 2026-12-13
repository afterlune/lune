package runtime

import (
	"context"

	"github.com/afterlune/lune/core/internal/agentgraph"
	"github.com/afterlune/lune/core/internal/agentruntime"
	publicmodel "github.com/afterlune/lune/core/model"
)

// SubagentResult reports one subagent branch's final output or error.
type SubagentResult = agentgraph.TeamMemberResult

// SubagentDispatchTask describes one prepared subagent branch in an async
// dispatch batch.
type SubagentDispatchTask struct {
	ID                   string `json:"id"`
	AgentID              string `json:"agentId"`
	ModelProfile         string `json:"modelProfile"`
	Provider             string `json:"provider"`
	Model                string `json:"model"`
	Task                 string `json:"task"`
	DispatchMode         string `json:"dispatchMode,omitempty"`
	MaxToolRounds        int      `json:"maxToolRounds,omitempty"`
	ReasoningEffort      string   `json:"reasoningEffort,omitempty"`
	PersonalInstructions string   `json:"personalInstructions,omitempty"`
	PermissionMode       string   `json:"permissionMode,omitempty"`
	PlanMode             bool     `json:"planMode,omitempty"`
	AllowedTools         []string `json:"allowedTools,omitempty"`
}

// SubagentDispatchRequest describes an entire dispatch_team batch offered to an
// AsyncSubagentDispatcher.
type SubagentDispatchRequest struct {
	SessionID        string                 `json:"sessionId"`
	RunID            string                 `json:"runId"`
	ExecutionID      string                 `json:"executionId"`
	DispatchID       string                 `json:"dispatchId"`
	CallID           string                 `json:"callId"`
	ParentAgentID    string                 `json:"parentAgentId"`
	DispatchMode     string                 `json:"dispatchMode,omitempty"`
	MinimumSuccesses int                    `json:"minimumSuccesses,omitempty"`
	Depth            int                    `json:"depth"`
	MaxDepth         int                    `json:"maxDepth"`
	PermissionMode   string                 `json:"permissionMode,omitempty"`
	PlanMode         bool                   `json:"planMode,omitempty"`
	Tasks            []SubagentDispatchTask `json:"tasks"`
}

// SubagentDispatchInfo identifies a durable suspended subagent dispatch batch
// in runtime events and PendingRequests.
type SubagentDispatchInfo struct {
	ID               string                      `json:"id"`
	DispatchID       string                      `json:"dispatchId"`
	ExecutionID      string                      `json:"executionId"`
	CallID           string                      `json:"callId"`
	ParentAgentID    string                      `json:"parentAgentId"`
	DispatchMode     string                      `json:"dispatchMode,omitempty"`
	MinimumSuccesses int                         `json:"minimumSuccesses,omitempty"`
	Depth            int                         `json:"depth"`
	MaxDepth         int                         `json:"maxDepth"`
	PermissionMode   string                      `json:"permissionMode,omitempty"`
	PlanMode         bool                        `json:"planMode,omitempty"`
	Assignments      []agentgraph.TeamAssignment `json:"assignments"`
}

// AsyncSubagentDispatcher may be implemented by a SubagentScheduler to run
// subagents asynchronously outside the local luneGraph branch runner and resume
// the parent later via Core.CompleteSubagentDispatch. Returning (false, nil)
// falls back to local in-process branch execution.
type AsyncSubagentDispatcher interface {
	Dispatch(ctx context.Context, req SubagentDispatchRequest) (async bool, err error)
}

func subagentDispatchInfoFromPending(item agentruntime.PendingSubagentDispatch) SubagentDispatchInfo {
	return SubagentDispatchInfo{
		ID:               item.ID,
		DispatchID:       item.Dispatch.DispatchID,
		ExecutionID:      item.ExecutionID,
		CallID:           item.Dispatch.CallID,
		ParentAgentID:    item.Dispatch.ParentAgentID,
		DispatchMode:     item.Dispatch.DispatchMode,
		MinimumSuccesses: item.Dispatch.MinimumSuccesses,
		Depth:            item.Dispatch.Depth,
		MaxDepth:         item.Dispatch.MaxDepth,
		PermissionMode:   item.Dispatch.PermissionMode,
		PlanMode:         item.Dispatch.PlanMode,
		Assignments:      append([]agentgraph.TeamAssignment(nil), item.Dispatch.Assignments...),
	}
}

func cloneSubagentDispatchInfo(info SubagentDispatchInfo) SubagentDispatchInfo {
	info.Assignments = append([]agentgraph.TeamAssignment(nil), info.Assignments...)
	return info
}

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
	PermissionMode       string
	PlanMode             *bool
	AllowedTools         []string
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

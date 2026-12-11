package agentgraph

import (
	"context"

	"github.com/afterlune/lune/core/internal/model"
	runtimepermission "github.com/afterlune/lune/core/internal/tool"
	publictool "github.com/afterlune/lune/core/tool"
)

func (a *Agent) executeBusinessTool(ctx context.Context, state State, call model.OutputFunctionCall, callID string) (model.InputFunctionCallOutput, error) {
	toolContext := runtimepermission.WithPermissionMode(ctx, state.PermissionOverride)
	toolContext = publictool.WithPlanAuthorization(toolContext, state.PlanAuthorization)
	toolContext = publictool.WithNoInteractiveDecisions(toolContext, state.NoInteractiveDecisions)
	toolContext = publictool.WithPlanReadOnlyShell(toolContext, state.PlanMode)
	toolContext = model.WithAgentID(toolContext, state.AgentID)
	toolContext = model.WithInputAudioSupport(toolContext, state.SupportsInputAudio)
	identity := publictool.CallIdentityFromContext(toolContext)
	identity.RunID = state.RunID
	identity.ExecutionID = state.ExecutionID
	identity.AgentID = state.AgentID
	identity.InvocationID = callID
	toolContext = publictool.WithCallIdentity(toolContext, identity)
	if a.options.CacheWire != nil {
		toolContext = publictool.WithOutputObserver(toolContext, func(int) {
			a.options.CacheWire.RecordToolTruncation()
		})
	}
	if a.options.DurableApproval {
		toolContext = runtimepermission.WithDurableApproval(toolContext, true)
	}
	if state.ApprovalDecisionReady && state.PendingApproval != nil {
		toolContext = runtimepermission.WithPreapprovedRequest(toolContext, runtimepermission.PreapprovedRequest{
			Decision:    state.ApprovalDecision,
			Tool:        state.PendingApproval.Tool,
			Arguments:   state.PendingApproval.Arguments,
			Fingerprint: state.PendingApproval.Fingerprint,
			PathGrant:   state.PendingApproval.PathGrant,
		})
	}
	if recoverable, ok := a.tools.(interface {
		ExecuteCallRecoverable(context.Context, model.OutputFunctionCall) (model.InputFunctionCallOutput, error)
	}); ok {
		return recoverable.ExecuteCallRecoverable(toolContext, call)
	}
	return a.tools.ExecuteCall(toolContext, call), nil
}

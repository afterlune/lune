package agentgraph

import (
	"context"

	"github.com/afterlune/lune/core/internal/model"
	runtimepermission "github.com/afterlune/lune/core/internal/tool"
	publictool "github.com/afterlune/lune/core/tool"
)

func (a *Agent) buildBusinessToolContext(ctx context.Context, state State, callID string) context.Context {
	toolContext := runtimepermission.WithPermissionMode(ctx, state.PermissionOverride)
	toolContext = publictool.WithPlanAuthorization(toolContext, state.PlanAuthorization)
	toolContext = publictool.WithNoInteractiveDecisions(toolContext, state.NoInteractiveDecisions)
	profile, known := a.profiles().Resolve(a.permissionMode(state))
	toolContext = runtimepermission.WithPlanMode(toolContext, known && !profile.WriteWorkspace)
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
	return toolContext
}

func (a *Agent) executeBusinessTool(ctx context.Context, state State, call model.OutputFunctionCall, callID string) (model.InputFunctionCallOutput, error) {
	toolContext := a.buildBusinessToolContext(ctx, state, callID)
	if meta, ok := a.tools.ToolMetadata(call.Name); ok && meta.Timeout > 0 {
		var cancel context.CancelFunc
		toolContext, cancel = context.WithTimeout(toolContext, meta.Timeout)
		defer cancel()
	}
	if recoverable, ok := a.tools.(interface {
		ExecuteCallRecoverable(context.Context, model.OutputFunctionCall) (model.InputFunctionCallOutput, error)
	}); ok {
		return recoverable.ExecuteCallRecoverable(toolContext, call)
	}
	return a.tools.ExecuteCall(toolContext, call), nil
}

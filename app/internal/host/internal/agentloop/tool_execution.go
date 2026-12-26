package agentloop

import (
	"context"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/host/ext"
	runtimepermission "github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/observe"
	profiles "github.com/afterlune/lune/app/internal/host/permissions"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func (a *Agent) profiles() profiles.Provider {
	if p, ok := a.tools.(interface{ PermissionProvider() profiles.Provider }); ok {
		return p.PermissionProvider()
	}
	return profiles.Default{}
}

// PendingInvocationID is the original durable identity, including after a fork.
func (s State) PendingInvocationID() string {
	if s.PendingIndex < 0 || s.PendingIndex >= len(s.PendingCalls) {
		return ""
	}
	return toolInvocationID(s, s.PendingIndex, s.PendingCalls[s.PendingIndex])
}

func (a *Agent) buildBusinessToolContext(ctx context.Context, state State, callID string) context.Context {
	toolContext := runtimepermission.WithPermissionMode(state.Private.Context(ctx), state.PermissionOverride)
	toolContext = ext.WithTurnState(toolContext, state.Extensions)
	toolContext = publictool.WithNoInteractiveDecisions(toolContext, state.NoInteractiveDecisions)
	toolContext = model.WithAgentID(toolContext, state.AgentID)
	media := a.options.Media
	if state.ModelOverride != "" && state.ModelOverride != a.options.Model {
		media = model.MediaSupport{}
	}
	toolContext = model.WithMediaSupport(toolContext, media)
	identity := publictool.CallIdentityFromContext(toolContext)
	identity.ModelProfile = state.ModelProfile
	identity.PermissionMode = a.permissionMode(state)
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
	if state.ApprovalDecision != "" && state.approvalMatchesCurrentCall() && callID == toolInvocationID(state, state.PendingIndex, state.PendingCalls[state.PendingIndex]) {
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

func (a *Agent) executeBusinessTool(ctx context.Context, state State, call model.OutputFunctionCall, callID string) (out model.InputFunctionCallOutput, err error) {
	defer lune.CatchPanic("tool execution", &err)
	toolContext := a.buildBusinessToolContext(ctx, state, callID)
	toolContext, span := observe.Start(toolContext, a.options.Tracer, observe.SpanToolExecute,
		observe.String("execution_id", state.ExecutionID),
		observe.String("agent_id", state.AgentID),
		observe.String("invocation_id", callID),
		observe.String("tool", call.Name),
	)
	defer span.End()
	if meta, ok := a.tools.ToolMetadata(call.Name); ok && meta.Timeout > 0 {
		var cancel context.CancelFunc
		toolContext, cancel = context.WithTimeout(toolContext, meta.Timeout)
		defer cancel()
	}
	if recoverable, ok := a.tools.(interface {
		ExecuteCallRecoverable(context.Context, model.OutputFunctionCall) (model.InputFunctionCallOutput, error)
	}); ok {
		out, err = recoverable.ExecuteCallRecoverable(toolContext, call)
	} else {
		out = a.tools.ExecuteCall(toolContext, call)
	}
	if err != nil {
		span.SetStatus(observe.StatusError, "tool_error")
	} else {
		span.SetStatus(observe.StatusOK, "")
	}
	return out, err
}

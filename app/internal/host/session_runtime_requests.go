package core

import (
	"context"
	"errors"
	"sort"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func (r *SessionRuntime) PendingRequests(ctx context.Context) ([]PendingRequest, error) {
	if r == nil || r.core == nil || ctx == nil {
		return nil, errors.New("session runtime and context are required")
	}
	v, err := r.core.readSession(ctx, r.sessionID, false, storage.ViewQuery{})
	return v.Pending, err
}

func (c *Core) projectPending(ctx context.Context, id string, cp agentloop.Checkpoint, invocations []storage.ToolInvocation, running bool) ([]PendingRequest, error) {
	var requests []PendingRequest
	seenApprovals := make(map[string]bool)
	c.mu.RLock()
	for _, pending := range c.approvals {
		if pending.sessionID == id && (pending.executionID == "" || cp.State.ExecutionID == "" || pending.executionID == cp.State.ExecutionID) {
			copy := cloneApproval(pending.request)
			seenApprovals[copy.ID] = true
			requests = append(requests, PendingRequest{Kind: PendingApproval, Approval: &copy})
		}
	}
	c.mu.RUnlock()
	durableApprovals := checkpointApprovals(cp)
	for _, item := range durableApprovals {
		if seenApprovals[item.ID] {
			continue
		}
		copy := approvalRequestFromPending(item)
		requests = append(requests, PendingRequest{Kind: PendingApproval, Approval: &copy})
	}
	modelRecovery, hasModelRecovery := checkpointModelRecovery(cp)
	if hasModelRecovery {
		requests = append(requests, PendingRequest{Kind: PendingModelRecoveryRequest, ModelRecovery: &modelRecovery})
	}
	var recoveries []ToolRecoveryRequest
	var err error
	if !running && !cp.Completed {
		recoveries, err = c.projectRecoveries(ctx, id, "", invocations, false)
	}
	if err != nil {
		return nil, err
	}
	for i := range recoveries {
		copy := recoveries[i]
		requests = append(requests, PendingRequest{Kind: PendingToolRecovery, ToolRecovery: &copy})
	}
	externalWaits := checkpointWaits(cp)
	for _, item := range externalWaits {
		info := externalWaitInfoFromPending(item)
		requests = append(requests, PendingRequest{Kind: PendingExternalWaitRequest, ExternalWait: &info})
	}
	sort.Slice(requests, func(i, j int) bool {
		if requests[i].Kind != requests[j].Kind {
			return requests[i].Kind < requests[j].Kind
		}
		return pendingRequestID(requests[i]) < pendingRequestID(requests[j])
	})
	return requests, nil
}

func pendingRequestID(request PendingRequest) string {
	switch request.Kind {
	case PendingApproval:
		if request.Approval != nil {
			return request.Approval.ID
		}
	case PendingToolRecovery:
		if request.ToolRecovery != nil {
			return request.ToolRecovery.InvocationID
		}
	case PendingModelRecoveryRequest:
		if request.ModelRecovery != nil {
			return request.ModelRecovery.CallID
		}
	case PendingExternalWaitRequest:
		if request.ExternalWait != nil {
			return request.ExternalWait.ID
		}
	}
	return ""
}

func (r *SessionRuntime) ResolveApprovalDecision(ctx context.Context, id string, decision publictool.ApprovalDecision) error {
	if r == nil || r.core == nil || ctx == nil || id == "" {
		return errors.New("session runtime, context, and approval id are required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.core.resolveApprovalDecision(ctx, r.sessionID, id, decision)
}

// ResolveApprovalWithPermissionLimit applies the caller's ceiling before
// accepting an approval or scheduling the suspended turn.
func (r *SessionRuntime) ResolveApprovalWithPermissionLimit(ctx context.Context, id string, decision publictool.ApprovalDecision, limit PermissionMode) error {
	if r == nil || r.core == nil || ctx == nil || id == "" || limit == "" {
		return errors.New("runtime, approval and permission limit are required")
	}
	return r.core.resolveApprovalLimited(ctx, r.sessionID, id, decision, limit)
}

func (r *SessionRuntime) ResolveToolRecovery(ctx context.Context, invocationID string, choice ToolRecoveryResolution) error {
	if r == nil || r.core == nil {
		return errors.New("session runtime is nil")
	}
	return r.core.resolveToolRecovery(ctx, r.sessionID, invocationID, choice)
}

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/core/storage"
	"github.com/afterlune/lune/core/tool"
)

type delegateKey struct{}
type delegation struct {
	ParentSessionID, ParentExecutionID, InvocationID string
	RootSessionID, RootExecutionID, AgentID          string
	Depth                                            int
}

func (c *Core) RunChildTask(ctx context.Context, history json.RawMessage, settings SessionSettings, input TaskInput, maxChildren, maxDepth int) (result TaskResult, err error) {
	id, ok := ctx.Value(delegateKey{}).(tool.CallIdentity)
	if !ok || id.InvocationID == "" || id.ExecutionID == "" {
		return result, errors.New("subagent requires a durable parent invocation")
	}
	limit, err := c.capPermissionMode(PermissionMode(id.PermissionMode), PermissionMode(settings.PermissionMode))
	if err != nil || string(limit) != settings.PermissionMode {
		return result, errors.New("parent permission does not allow requested subagent access")
	}
	parent, err := c.getSession(ctx, id.SessionID)
	if err != nil {
		return result, err
	}
	link := delegation{ParentSessionID: id.SessionID, ParentExecutionID: id.ExecutionID, InvocationID: id.InvocationID, RootSessionID: id.SessionID, RootExecutionID: id.ExecutionID, AgentID: "lead", Depth: 1}
	if p := parent.Delegation; p != nil {
		link.RootSessionID, link.RootExecutionID, link.AgentID, link.Depth = p.RootSessionID, p.RootExecutionID, p.AgentID, p.Depth+1
	}
	link.AgentID += "/" + id.InvocationID
	if link.Depth > maxDepth {
		return result, fmt.Errorf("subagent depth limit %d reached", maxDepth)
	}
	_, changed, err := c.sessions.MutateDocument(ctx, id.SessionID, "core.children", id.ExecutionID, id.InvocationID, func(current *storage.Document) (*storage.Document, error) {
		if current != nil && current.Version >= int64(maxChildren) {
			return nil, errors.New("subagent child limit reached")
		}
		return &storage.Document{Data: json.RawMessage("true")}, nil
	}, nil)
	if err != nil {
		return result, err
	}
	if !changed {
		return result, errors.New("subagent invocation already reserved")
	}
	child, err := c.createLinkedSession(ctx, history, settings, &link)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, c.DeleteSession(context.WithoutCancel(ctx), child.ID)) }()
	return c.RunTask(ctx, TaskRequest{SessionID: child.ID, Input: input, PermissionLimit: limit, NoInteractiveDecisions: true})
}

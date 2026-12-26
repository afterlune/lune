package commands

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/afterlune/lune/app/extensions/commands/worker"
	"github.com/afterlune/lune/app/internal/host/tool"
)

// Input delivers one action only to a live, task-owned terminal.
func (m *Manager) Input(ctx context.Context, id string, in worker.Input) (tool.CommandOutput, error) {
	var empty tool.CommandOutput
	owner := tool.CallIdentityFromContext(ctx)
	if !m.Interactive() || owner.SessionID == "" || owner.ExecutionID == "" || owner.AgentID == "" || owner.InvocationID == "" {
		return empty, errors.New("terminal owner required")
	}
	m.mu.Lock()
	j := m.jobs[id]
	scope := m.scopes[owner.ExecutionID]
	active := !m.closing && scope != nil && scope.ctx.Err() == nil && !scope.closed[owner.AgentID]
	m.mu.Unlock()
	if j == nil || !active {
		return empty, errors.New("no active terminal")
	}
	j.mu.Lock()
	r := j.record
	j.mu.Unlock()
	if !owned(r, owner.SessionID, owner.ExecutionID, owner.AgentID) || r.Error != "" || r.Request.Terminal == nil || r.Info.Background || j.ctx.Err() != nil || r.Info.Status != tool.CommandRunning {
		return empty, errors.New("terminal is not active for this owner")
	}
	h, err := worker.Open(m.root, id, r.Info.InvocationID)
	if err != nil {
		return empty, err
	}
	in.Invocation = owner.InvocationID
	if err = h.Send(ctx, in); err != nil {
		return empty, err
	}
	out, err := m.Read(ctx, owner.SessionID, id, owner.ExecutionID, owner.AgentID, tool.CommandReadOptions{AfterRevision: in.Revision, Wait: 500 * time.Millisecond})
	if err != nil {
		return empty, errors.Join(tool.ErrOutcomeUnknown, err)
	}
	return out, nil
}

// Interactive requires a supervised worker and an explicit executor capability.
func (m *Manager) Interactive() bool {
	if m == nil || m.launcher == nil {
		return false
	}
	c, ok := m.executor.(interface{ Capabilities() []string })
	return ok && slices.Contains(c.Capabilities(), "pty")
}

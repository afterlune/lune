package commands

import (
	"context"
	"errors"
	"time"

	"github.com/afterlune/lune/app/extensions/commands/worker"
	tool "github.com/afterlune/lune/app/internal/host/tool"
)

func applySnapshot(r *Record, s worker.Snapshot) {
	r.Output = s.Tail
	r.End = s.End
	r.Info.Status = s.Status
	r.Info.ExitCode = s.ExitCode
	r.Error = s.Error
	if !s.Status.Active() {
		r.Info.FinishedAt = time.Now()
	}
}

// follow never dispatches a command. It may be started repeatedly across
// process restarts. Persist the terminal result before releasing the spool.
func (m *Manager) follow(ctx context.Context, j *job, h worker.Handle) {
	defer j.cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	stopping := ctx.Done()
	for {
		snap, err := h.Takeover()
		j.mu.Lock()
		if err != nil {
			j.record.Info.Status = tool.CommandInterrupted
			j.record.Error = err.Error()
			j.record.Info.FinishedAt = time.Now()
		} else if j.record.End != snap.End || !snap.Status.Active() {
			applySnapshot(&j.record, snap)
			if stopping == nil && snap.Status.Active() {
				j.record.Info.Status = tool.CommandStopping
			}
			close(j.changed)
			j.changed = make(chan struct{})
		}
		if !j.record.Info.Status.Active() {
			persisted := m.finish(ctx, j)
			if persisted && err == nil {
				_ = h.Forget()
			}
			return
		}
		j.mu.Unlock()
		select {
		case <-stopping:
			if h.Stop() == nil {
				stopping = nil
			} else {
				<-tick.C
			}
		case <-tick.C:
		}
	}
}

// restore only follows an existing claim. A missing lease cannot authorize a
// replacement process, even if the original host never saw the ready byte.
func (m *Manager) restore(ctx context.Context, session, execution string) error {
	if m.launcher == nil || session == "" {
		return nil
	}
	records, err := m.store.ListCommands(ctx, session, execution)
	if err != nil {
		return err
	}
	for _, r := range records {
		if !r.Supervised || !r.Info.Status.Active() || r.Info.SessionID != session {
			continue
		}
		if !r.Info.Background && r.Info.ExecutionID != execution {
			continue
		}
		if err := m.attach(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) attach(ctx context.Context, r Record) error {
	m.mu.Lock()
	if m.jobs[r.Info.ID] != nil || m.closing {
		m.mu.Unlock()
		return nil
	}
	h, err := worker.Open(m.root, r.Info.ID, r.Info.InvocationID)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	parent := ctx
	if r.Info.Background {
		parent = context.WithoutCancel(ctx)
	}
	jobCtx, cancel := context.WithCancel(parent)
	j := &job{ctx: jobCtx, cancel: cancel, record: r, changed: make(chan struct{}), done: make(chan struct{}), observerDone: make(chan struct{})}
	m.jobs[r.Info.ID] = j
	m.mu.Unlock()
	go m.follow(jobCtx, j, h)
	return nil
}

// Recover resolves an already persisted invocation without calling Start.
func (m *Manager) Recover(ctx context.Context, owner tool.CallIdentity, command string) (tool.CommandOutput, bool, error) {
	var zero tool.CommandOutput
	if m == nil || owner.InvocationID == "" || owner.SessionID == "" || owner.ExecutionID == "" {
		return zero, false, nil
	}
	records, err := m.store.ListCommands(ctx, owner.SessionID, owner.ExecutionID)
	if err != nil {
		return zero, false, err
	}
	var found *Record
	for _, r := range records {
		i := r.Info
		if i.InvocationID != owner.InvocationID {
			continue
		}
		if found != nil || i.SessionID != owner.SessionID || i.ExecutionID != owner.ExecutionID || i.AgentID != owner.AgentID || i.Command != command || r.Request.Command != command {
			return zero, false, errors.New("conflicting command owner or intent")
		}
		found = &r
	}
	if found == nil {
		return zero, false, nil
	}
	if found.Info.Status.Active() {
		if !found.Supervised || m.launcher == nil {
			return zero, false, nil
		}
		h, err := worker.Open(m.root, found.Info.ID, owner.InvocationID)
		if err != nil {
			return zero, false, err
		}
		snap, err := h.Read()
		if errors.Is(err, worker.ErrLost) {
			// A concurrent follower may have persisted the terminal document
			// and released the spool between our two reads.
			latest, readErr := m.store.GetCommand(ctx, owner.SessionID, found.Info.ID)
			if readErr != nil {
				return zero, false, readErr
			}
			if latest.Info.Status.Active() || latest.Info.Status == tool.CommandInterrupted {
				return zero, false, nil
			}
			page, readErr := output(latest, 0)
			return page, readErr == nil, readErr
		}
		if err != nil {
			return zero, false, err
		}
		applySnapshot(found, snap)
	}
	if found.Info.Status == tool.CommandInterrupted {
		return zero, false, nil
	}
	page, err := output(*found, 0)
	return page, err == nil, err
}

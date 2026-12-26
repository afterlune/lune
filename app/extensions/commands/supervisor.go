package commands

import (
	"context"
	"errors"
	"time"

	"github.com/afterlune/lune/app/extensions/commands/worker"
	tool "github.com/afterlune/lune/app/internal/host/tool"
)

func applySnapshot(r *Record, s worker.Snapshot) {
	r.Screen = s.Screen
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
		changed := false
		switch {
		case errors.Is(err, worker.ErrLost):
			j.record.Info.Status = tool.CommandInterrupted
			j.record.Error = worker.ErrLost.Error()
			j.record.Info.FinishedAt = time.Now()
		case errors.Is(err, worker.ErrStarting):
			// The worker has its lease but has not published a snapshot yet.
		case err != nil:
			// Keep the last confirmed cursor, ownership and stop path. A
			// transient error is an observation, never a terminal receipt.
			const unavailable = "Worker status temporarily unavailable. Waiting for confirmation."
			changed = j.record.Error != unavailable
			j.record.Error = unavailable
		case j.record.End != snap.End || !snap.Status.Active() || j.record.Error != "":
			applySnapshot(&j.record, snap)
			if j.ctx.Err() != nil && snap.Status.Active() {
				j.record.Info.Status = tool.CommandStopping
			}
			changed = true
		}
		if changed {
			close(j.changed)
			j.changed = make(chan struct{})
		}
		if !j.record.Info.Status.Active() {
			m.finish(ctx, j)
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
		if execution != "" && r.Info.ExecutionID != execution {
			continue
		}
		parent := ctx
		if execution == "" {
			parent = context.WithoutCancel(ctx)
		}
		if err := m.attach(parent, r); err != nil {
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
	// A previous follower can finish and remove its spool between the
	// store listing and this lock. Never overwrite that receipt as lost.
	latest, err := m.store.GetCommand(ctx, r.Info.SessionID, r.Info.ID)
	if err != nil || !latest.Info.Status.Active() {
		m.mu.Unlock()
		return err
	}
	if !latest.Supervised || !sameCommand(latest, r) {
		m.mu.Unlock()
		return errors.New("command ownership changed during recovery")
	}
	r = latest
	h, err := worker.Open(m.root, r.Info.ID, r.Info.InvocationID)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	parent := ctx
	if r.Info.Background || r.Request.Terminal != nil {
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
		if err := m.refreshDetached(ctx, found); err != nil {
			return zero, false, err
		}
	}
	if found.Info.Status == tool.CommandInterrupted {
		return zero, false, nil
	}
	page, err := output(*found, 0)
	return page, err == nil, err
}

// refreshDetached reads a worker without assuming ownership. Only the
// follower may publish its terminal record and remove the spool.
func (m *Manager) refreshDetached(ctx context.Context, r *Record) error {
	if !r.Supervised || !r.Info.Status.Active() || m.launcher == nil {
		return nil
	}
	h, err := worker.Open(m.root, r.Info.ID, r.Info.InvocationID)
	if err != nil {
		return err
	}
	snap, err := h.Read()
	switch {
	case err == nil:
		applySnapshot(r, snap)
	case errors.Is(err, worker.ErrLost):
		// A follower may have persisted completion and released the spool
		// between the original lookup and Read.
		latest, err := m.store.GetCommand(ctx, r.Info.SessionID, r.Info.ID)
		if err != nil {
			return err
		}
		if !latest.Supervised || !sameCommand(latest, *r) {
			return errors.New("command owner changed during lookup")
		}
		*r = latest
		if r.Info.Status.Active() {
			r.Info.Status = tool.CommandInterrupted
			r.Error = worker.ErrLost.Error()
		}
	case !errors.Is(err, worker.ErrStarting):
		return err
	}
	return nil
}

package commands

import (
	"context"
	"errors"
	"time"

	"github.com/afterlune/lune/app/extensions/commands/worker"
	"github.com/afterlune/lune/app/internal/host/storage"
	tool "github.com/afterlune/lune/app/internal/host/tool"
)

func applySnapshot(r *Record, s worker.Snapshot) {
	r.Screen = s.Screen
	r.Head, r.Output = s.Head, s.Tail
	r.End, r.Incomplete = s.End, s.Incomplete
	r.Info.Status = s.Status
	r.Info.ExitCode = s.ExitCode
	r.Error = s.Error
	if !s.Status.Active() {
		r.Info.FinishedAt = time.Now()
	}
}

// The caller holds the job lock. Publish the same monotonic snapshot for
// takeover, recovery and reads, even if the next poll has not run yet.
func (j *job) observeWorker(h worker.Handle) {
	if !j.record.Info.Status.Active() {
		return
	}
	snap, err := h.Takeover(j.record.End)
	changed := false
	switch {
	case errors.Is(err, worker.ErrLost):
		j.record.Info.Status = tool.CommandInterrupted
		j.record.Error = worker.ErrLost.Error()
		j.record.Info.FinishedAt = time.Now()
	case err != nil:
		// Keep the last confirmed cursor, ownership and stop path. A
		// transient error is an observation, never a terminal receipt.
		changed = j.record.Error != tool.ErrObservationPending.Error()
		j.record.Error = tool.ErrObservationPending.Error()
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
}

// follow never dispatches a command. It may be started repeatedly across
// process restarts. Persist the terminal result before releasing the spool.
func (m *Manager) follow(ctx context.Context, j *job, h worker.Handle) {
	defer j.cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	stopping := ctx.Done()
	for {
		j.mu.Lock()
		if j.detach && ctx.Err() == nil {
			id := j.record.Info.ID
			j.mu.Unlock()
			m.mu.Lock()
			delete(m.jobs, id)
			m.mu.Unlock()
			close(j.done)
			return
		}
		j.observeWorker(h)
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
	records, err := m.store.CommandHeaders(ctx, storage.CommandQuery{SessionID: session, ExecutionID: execution, ActiveOnly: true})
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

func (m *Manager) attach(ctx context.Context, header storage.CommandHeader) error {
	m.mu.Lock()
	if m.jobs[header.Info.ID] != nil || m.closing {
		m.mu.Unlock()
		return nil
	}
	// A previous follower can finish and remove its spool between the
	// store listing and this lock. Never overwrite that receipt as lost.
	r, err := m.load(ctx, header)
	if err != nil || !r.Info.Status.Active() {
		m.mu.Unlock()
		return err
	}
	if !r.Supervised {
		m.mu.Unlock()
		return errors.New("command has no worker")
	}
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
	j.mu.Lock()
	m.jobs[r.Info.ID] = j
	m.mu.Unlock()
	j.observeWorker(h)
	j.mu.Unlock()
	go m.follow(jobCtx, j, h)
	return nil
}

// Recover resolves an already persisted invocation without calling Start.
func (m *Manager) Recover(ctx context.Context, owner tool.CallIdentity, command string) (tool.CommandOutput, bool, error) {
	var zero tool.CommandOutput
	if m == nil || owner.InvocationID == "" || owner.SessionID == "" || owner.ExecutionID == "" {
		return zero, false, nil
	}
	headers, err := m.store.CommandHeaders(ctx, storage.CommandQuery{SessionID: owner.SessionID, ExecutionID: owner.ExecutionID, InvocationID: owner.InvocationID})
	if err != nil || len(headers) == 0 {
		return zero, false, err
	}
	i := headers[0].Info
	if len(headers) != 1 || i.SessionID != owner.SessionID || i.ExecutionID != owner.ExecutionID || i.InvocationID != owner.InvocationID || i.AgentID != owner.AgentID || i.Command != command {
		return zero, false, errors.New("conflicting command owner or intent")
	}
	// Owner metadata is immutable. Keep host policy outside the job lock.
	readErr := authorizeRead(ctx, i, owner.SessionID, owner.ExecutionID, owner.AgentID, false)
	if readErr != nil && !errors.Is(readErr, errUnreadableCommand) {
		return zero, false, readErr
	}
	m.mu.Lock()
	j := m.jobs[i.ID]
	m.mu.Unlock()
	if j != nil {
		j.mu.Lock()
		defer j.mu.Unlock()
		if !sameOwner(headers[0], j.record.header()) {
			return zero, false, errors.New("command ownership changed during recovery")
		}
		return recoveredPage(j.record, owner, command, readErr == nil)
	}
	found, err := m.load(ctx, headers[0])
	if err != nil {
		return zero, false, err
	}
	if found.Info.Status.Active() {
		if !found.Supervised || m.launcher == nil {
			return zero, false, nil
		}
		if err := m.refreshDetached(ctx, &found); err != nil {
			return zero, false, err
		}
	}
	return recoveredPage(found, owner, command, readErr == nil)
}

func recoveredPage(found Record, owner tool.CallIdentity, command string, readable bool) (tool.CommandOutput, bool, error) {
	if found.Request.Command != command || found.Request.InvocationID != owner.InvocationID {
		return tool.CommandOutput{}, false, errors.New("conflicting command request")
	}
	if found.Info.Status == tool.CommandInterrupted || found.Info.Status.Active() && !found.Supervised {
		return tool.CommandOutput{}, false, nil
	}
	if found.Info.Status.Active() && found.Error != "" {
		return tool.CommandOutput{}, false, tool.ErrObservationPending
	}
	// A confirmed outcome settles the invocation even when the new
	// attempt cannot read the original output. Never re-run it for a preview.
	if !readable {
		info := found.Info.CommandInfo
		return tool.CommandOutput{
			Command: tool.CommandInfo{Status: info.Status, ExitCode: info.ExitCode, Background: info.Background},
			Error:   "Command output unavailable under current permissions.",
		}, true, nil
	}
	page, err := output(found, tool.CommandReadOptions{})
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
	default:
		// Readers can still show the last confirmed page and stop this ID.
		// Recovery must wait for actual evidence before settling an invocation.
		r.Error = tool.ErrObservationPending.Error()
		return tool.ErrObservationPending
	}
	return nil
}

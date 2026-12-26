package commands

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/afterlune/lune/app/extensions/commands/worker"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func (m *Manager) Start(ctx context.Context, request publictool.CommandRequest, timeout, yield time.Duration) (publictool.CommandOutput, error) {
	if ctx == nil {
		return publictool.CommandOutput{}, errors.New("command context is required")
	}
	if request.Terminal != nil && (!m.Interactive() || request.Background || !request.Terminal.Valid()) {
		return publictool.CommandOutput{}, errors.New("terminal requires a supervised foreground command")
	}
	if timeout < 0 || timeout > m.options.Timeout || yield < 0 || yield > MaxWait {
		return publictool.CommandOutput{}, errors.New("command timeout or yield exceeds its limit")
	}
	if timeout == 0 && !request.Background {
		timeout = m.options.Timeout
	}
	identity := publictool.CallIdentityFromContext(ctx)
	if identity.SessionID == "" || identity.ExecutionID == "" || identity.AgentID == "" || identity.InvocationID == "" {
		return publictool.CommandOutput{}, errors.New("command owner identity is required")
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return publictool.CommandOutput{}, err
	}
	id := hex.EncodeToString(random[:])
	m.mu.Lock()
	s, exists := m.scopes[identity.ExecutionID]
	if m.closing || !exists || s.ctx.Err() != nil || ctx.Err() != nil {
		m.mu.Unlock()
		return publictool.CommandOutput{}, errors.New("command task is not running")
	}
	for agent, closed := range s.closed {
		if closed && (identity.AgentID == agent || strings.HasPrefix(identity.AgentID, agent+"/")) {
			m.mu.Unlock()
			return publictool.CommandOutput{}, errors.New("command agent has ended")
		}
	}
	active := 0
	for _, j := range m.jobs {
		j.mu.Lock()
		running := j.record.Info.Status.Active()
		j.mu.Unlock()
		if running {
			active++
		}
	}
	if active >= m.options.MaxConcurrent {
		m.mu.Unlock()
		return publictool.CommandOutput{}, errors.New("concurrent command limit reached")
	}
	var commandCtx context.Context
	var cancel context.CancelFunc
	if request.Background || request.Terminal != nil {
		// A terminal belongs to the execution across attempts. Background
		// services belong to the session. Neither extends its original deadline.
		parent := context.WithoutCancel(ctx)
		if timeout > 0 {
			commandCtx, cancel = context.WithTimeout(parent, timeout)
		} else {
			commandCtx, cancel = context.WithCancel(parent)
		}
	} else {
		commandCtx, cancel = context.WithTimeout(publictool.WithCallIdentity(s.ctx, identity), timeout)
	}
	info := publictool.CommandInfo{Command: request.Command, ID: id, SessionID: identity.SessionID, ExecutionID: identity.ExecutionID, AgentID: identity.AgentID, InvocationID: identity.InvocationID, TaskID: identity.TaskID, Background: request.Background, Status: publictool.CommandRunning, StartedAt: time.Now()}
	request.OnOutput = nil
	j := &job{
		ctx: commandCtx, record: Record{Info: info, Request: request, Supervised: m.launcher != nil}, cancel: cancel,
		done: make(chan struct{}), observerDone: make(chan struct{}), changed: make(chan struct{}),
	}
	if err := m.store.SaveCommand(ctx, &j.record); err != nil {
		cancel()
		m.mu.Unlock()
		return publictool.CommandOutput{}, err
	}
	m.jobs[id] = j
	m.mu.Unlock()
	m.observe(commandCtx, info)
	if m.launcher != nil {
		h, startErr := worker.Open(m.root, id, identity.InvocationID)
		if startErr == nil {
			startErr = h.Start(commandCtx, m.launcher, request)
		}
		if errors.Is(startErr, publictool.ErrOutcomeUnknown) {
			// The worker's durable claim outranks a missing launch acknowledgement.
			if _, err := h.Takeover(0); err != nil {
				go m.follow(commandCtx, j, h)
				return publictool.CommandOutput{}, startErr
			}
			startErr = nil
		}
		if startErr != nil {
			j.mu.Lock()
			j.record.Info.Status = publictool.CommandInterrupted
			j.record.Error = startErr.Error()
			j.record.Info.FinishedAt = time.Now()
			m.finish(commandCtx, j)
			cancel()
			return publictool.CommandOutput{}, startErr
		}
		go m.follow(commandCtx, j, h)
	} else {
		go m.run(commandCtx, j)
	}
	if yield > 0 {
		timer := time.NewTimer(yield)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			cancel()
			return publictool.CommandOutput{}, errors.Join(publictool.ErrOutcomeUnknown, ctx.Err())
		case <-j.done:
		case <-timer.C:
		}
	}
	output, err := m.Read(ctx, identity.SessionID, id, identity.ExecutionID, identity.AgentID, publictool.CommandReadOptions{})
	if err != nil {
		cancel()
		return output, errors.Join(publictool.ErrOutcomeUnknown, err)
	}
	if output.Command.Status == publictool.CommandInterrupted {
		return output, publictool.ErrOutcomeUnknown
	}
	return output, nil
}

func appendOutput(j *job, data []byte) {
	j.record.End += int64(len(data))
	if len(data) >= OutputLimit {
		j.record.Output = append(j.record.Output[:0], data[len(data)-OutputLimit:]...)
	} else {
		j.record.Output = append(j.record.Output, data...)
		if len(j.record.Output) > OutputLimit {
			copy(j.record.Output, j.record.Output[len(j.record.Output)-OutputLimit:])
			j.record.Output = j.record.Output[:OutputLimit]
		}
	}
	close(j.changed)
	j.changed = make(chan struct{})
}

func (m *Manager) run(ctx context.Context, j *job) {
	defer j.cancel()
	request := j.record.Request
	request.OnOutput = func(data []byte) error {
		j.mu.Lock()
		defer j.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		if !j.record.Info.Status.Active() {
			return errors.New("command already ended")
		}
		j.streamed = true
		appendOutput(j, data)
		return nil
	}
	result, err := executeSafely(ctx, m.executor, request)
	j.mu.Lock()
	if !j.streamed {
		appendOutput(j, []byte(result.Output))
	}
	if result.ExitCode != nil {
		code := *result.ExitCode
		j.record.Info.ExitCode = &code
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		j.record.Info.Status = publictool.CommandTimedOut
	case ctx.Err() != nil:
		j.record.Info.Status = publictool.CommandCancelled
	case err != nil || result.ExitCode != nil && *result.ExitCode != 0:
		j.record.Info.Status = publictool.CommandFailed
	default:
		j.record.Info.Status = publictool.CommandSucceeded
	}
	if err != nil {
		j.record.Error = err.Error()
	}
	j.record.Info.FinishedAt = time.Now()
	m.finish(ctx, j)
}

// Caller holds the job lock. Concurrent observers may have saved the
// same worker outcome or advanced its cursor while this host was detached.
func (m *Manager) persistTerminal(ctx context.Context, j *job) error {
	if j.persisted {
		return nil
	}
	err := m.store.SaveCommand(ctx, &j.record)
	if errors.Is(err, storage.ErrDocumentConflict) {
		latest, readErr := m.store.GetCommand(ctx, j.record.Info.SessionID, j.record.Info.ID)
		if readErr != nil {
			return readErr
		}
		if !sameCommand(latest, j.record) {
			return err
		}
		if !latest.Info.Status.Active() {
			j.record = latest
			err = nil
		} else if latest.version != j.record.version {
			j.record.version = latest.version
			err = m.store.SaveCommand(ctx, &j.record)
		}
	}
	j.persisted = err == nil
	if j.persisted && j.record.Supervised && j.record.Info.Status != publictool.CommandInterrupted {
		if h, openErr := worker.Open(m.root, j.record.Info.ID, j.record.Info.InvocationID); openErr == nil {
			_ = h.Forget()
		}
	}
	return err
}

// finish consumes the job lock. Observers run only after persistence.
func (m *Manager) finish(ctx context.Context, j *job) {
	persistErr := m.persistTerminal(context.WithoutCancel(ctx), j)
	info := cloneInfo(j.record.Info)
	close(j.changed)
	j.mu.Unlock()
	if persistErr == nil {
		// The terminal observer persists lifecycle events through Core's session
		// store. Close must not treat the command as finished until that write
		// has returned.
		_ = m.observeTerminal(context.Background(), j, info)
		m.mu.Lock()
		delete(m.jobs, info.ID)
		m.mu.Unlock()
	}
	j.mu.Lock()
	close(j.done)
	j.mu.Unlock()
}

func (m *Manager) Stop(ctx context.Context, sessionID, id, executionID, agentID string) (publictool.CommandOutput, error) {
	if m.launcher != nil {
		r, err := m.store.GetCommand(ctx, sessionID, id)
		if err != nil {
			return publictool.CommandOutput{}, err
		}
		if !owned(r, sessionID, executionID, agentID) {
			return publictool.CommandOutput{}, errors.New("command does not belong to this owner")
		}
		if r.Supervised && r.Info.Status.Active() {
			if err := m.attach(context.WithoutCancel(ctx), r.header()); err != nil {
				return publictool.CommandOutput{}, err
			}
		}
	}
	m.mu.Lock()
	j := m.jobs[id]
	m.mu.Unlock()
	if j != nil {
		j.mu.Lock()
		if !owned(j.record, sessionID, executionID, agentID) {
			j.mu.Unlock()
			return publictool.CommandOutput{}, errors.New("command does not belong to this owner")
		}
		if j.record.Info.Status.Active() {
			j.record.Info.Status = publictool.CommandStopping
			j.cancel()
		}
		j.mu.Unlock()
		select {
		case <-ctx.Done():
			return publictool.CommandOutput{}, ctx.Err()
		case <-j.done:
		}
		if err := m.stopMatching(ctx, func(r Record) bool { return r.Info.ID == id && !r.Info.Status.Active() }); err != nil {
			return publictool.CommandOutput{}, err
		}
	}
	return m.Read(ctx, sessionID, id, executionID, agentID, publictool.CommandReadOptions{})
}

func executeSafely(ctx context.Context, executor publictool.CommandExecutor, request publictool.CommandRequest) (result publictool.CommandResult, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("command executor panicked (%T)", recovered)
		}
	}()
	return executor.Execute(ctx, request)
}

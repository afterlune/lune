// Package command owns task-scoped commands and session-managed services.
package commands

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/afterlune/lune/app/extensions/commands/worker"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

const OutputLimit = worker.OutputLimit
const ReadLimit = 64 << 10
const MaxWait = 5 * time.Second

// Record persists managed command metadata, request, and bounded output.
type Record struct {
	// Incomplete is set only when a non-streaming executor reports its own
	// cut. There are no original byte positions for the data it discarded.
	Incomplete bool                       `json:"incomplete,omitempty"`
	Screen     *publictool.TerminalScreen `json:"screen,omitempty"`
	version    int64
	Supervised bool                      `json:"supervised,omitempty"`
	Info       storage.CommandMetadata   `json:"info"`
	Request    publictool.CommandRequest `json:"request"`
	Head       []byte                    `json:"head,omitempty"`
	Output     []byte                    `json:"output,omitempty"`
	End        int64                     `json:"end"`
	Error      string                    `json:"error,omitempty"`
}

type Store interface {
	SaveCommand(context.Context, *Record) error
	GetCommand(context.Context, string, string) (Record, error)
	storage.CommandIndex
	InterruptCommands(context.Context) error
}

type scope struct {
	ctx    context.Context
	closed map[string]bool
}
type job struct {
	detach          bool
	ctx             context.Context
	mu              sync.Mutex
	record          Record
	cancel          context.CancelFunc
	done            chan struct{}
	observerDone    chan struct{}
	observerStarted bool
	persisted       bool
	changed         chan struct{}
	streamed        bool
}

type Manager struct {
	root     string
	launcher worker.Launcher
	mu       sync.Mutex
	store    Store
	executor publictool.CommandExecutor
	options  publictool.CommandOptions
	scopes   map[string]*scope
	jobs     map[string]*job
	observer func(context.Context, publictool.CommandInfo)
	closing  bool
}

func New(ctx context.Context, store Store, executor publictool.CommandExecutor, options publictool.CommandOptions, observer func(context.Context, publictool.CommandInfo)) (*Manager, error) {
	if store == nil || executor == nil {
		return nil, errors.New("command store and executor are required")
	}
	if options.Timeout < 0 || options.MaxConcurrent < 0 {
		return nil, errors.New("command limits must not be negative")
	}
	if options.Timeout == 0 {
		options.Timeout = 10 * time.Minute
	}
	if options.MaxConcurrent == 0 {
		options.MaxConcurrent = 4
	}
	if err := store.InterruptCommands(ctx); err != nil {
		return nil, err
	}
	m := &Manager{store: store, executor: executor, options: options, scopes: map[string]*scope{}, jobs: map[string]*job{}, observer: observer}
	if options.WorkerRoot != "" {
		m.launcher, _ = executor.(worker.Launcher)
		if m.launcher == nil {
			return nil, errors.New("command executor lacks supervisor support")
		}
		m.root = options.WorkerRoot
	}
	return m, nil
}

func (m *Manager) OpenScope(executionID string, ctx context.Context) error {
	m.mu.Lock()
	if executionID == "" || ctx == nil {
		m.mu.Unlock()
		return errors.New("command execution scope is required")
	}
	if m.closing {
		m.mu.Unlock()
		return errors.New("command manager is closing")
	}
	if _, exists := m.scopes[executionID]; exists {
		m.mu.Unlock()
		return errors.New("command scope already exists")
	}
	m.scopes[executionID] = &scope{ctx: ctx, closed: map[string]bool{}}
	m.mu.Unlock()
	if err := m.restore(ctx, publictool.CallIdentityFromContext(ctx).SessionID, executionID); err != nil {
		m.mu.Lock()
		delete(m.scopes, executionID)
		m.mu.Unlock()
		return err
	}
	return nil
}

func (m *Manager) Active(executionID, agentID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.jobs {
		j.mu.Lock()
		active := !j.record.Info.Background && j.record.Info.ExecutionID == executionID && j.record.Info.AgentID == agentID && j.record.Info.Status.Active()
		j.mu.Unlock()
		if active {
			return true
		}
	}
	return false
}

// EndAttempt closes admission and stops ordinary foreground jobs. An
// approved terminal stays available to the same execution after a pause.
func (m *Manager) EndAttempt(ctx context.Context, executionID string) error {
	return m.closeScope(ctx, executionID, "", true)
}

// FinishExecution is idempotent, including after losing the host between
// committing the terminal turn receipt and stopping its remaining jobs.
func (m *Manager) FinishExecution(ctx context.Context, sessionID, executionID string) error {
	if sessionID == "" || executionID == "" {
		return errors.New("command execution owner is required")
	}
	if err := m.restore(ctx, sessionID, executionID); err != nil {
		return err
	}
	return m.StopScope(ctx, executionID, "")
}

// StopScope closes admission before stopping foreground jobs, including
// interactive terminals. Session-managed background services survive.
func (m *Manager) StopScope(ctx context.Context, executionID, agentID string) error {
	return m.closeScope(ctx, executionID, agentID, false)
}

func (m *Manager) closeScope(ctx context.Context, executionID, agentID string, keepTerminal bool) error {
	if ctx == nil || executionID == "" {
		return errors.New("command cleanup context and execution ID are required")
	}
	m.mu.Lock()
	if s := m.scopes[executionID]; s != nil {
		s.closed[agentID] = true
		if agentID == "" {
			delete(m.scopes, executionID)
		}
	}
	m.mu.Unlock()
	return m.stopMatching(ctx, func(r Record) bool {
		info := r.Info
		return (!keepTerminal || r.Request.Terminal == nil) && !info.Background && info.ExecutionID == executionID &&
			(agentID == "" || info.AgentID == agentID || strings.HasPrefix(info.AgentID, agentID+"/"))
	})
}

func (m *Manager) stopMatching(ctx context.Context, matches func(Record) bool) error {
	if ctx == nil {
		return errors.New("command cleanup context is required")
	}
	m.mu.Lock()
	var jobs []*job
	for _, j := range m.jobs {
		j.mu.Lock()
		match := matches(j.record)
		if match && j.record.Info.Status.Active() {
			j.record.Info.Status = publictool.CommandStopping
			j.cancel()
		}
		j.mu.Unlock()
		if match {
			jobs = append(jobs, j)
		}
	}
	m.mu.Unlock()
	for _, j := range jobs {
		select {
		case <-ctx.Done():
			return fmt.Errorf("command cleanup: %w", ctx.Err())
		case <-j.done:
		}
		j.mu.Lock()
		err := m.persistTerminal(ctx, j)
		info := j.record.Info.CommandInfo
		j.mu.Unlock()
		if err != nil {
			return fmt.Errorf("persist command cleanup: %w", err)
		}
		if err := m.observeTerminal(ctx, j, info); err != nil {
			return err
		}
		m.mu.Lock()
		delete(m.jobs, info.ID)
		m.mu.Unlock()
	}
	return nil
}

// Drain waits for managed background work after the last frontend has
// detached. A supervised foreground terminal at this point belongs to a
// paused turn. Leave its worker and receipt available for a later resume.
func (m *Manager) Drain(ctx context.Context) error {
	for {
		if err := m.Flush(ctx); err != nil {
			return err
		}
		m.mu.Lock()
		var done <-chan struct{}
		for _, j := range m.jobs {
			j.mu.Lock()
			if j.record.Supervised && !j.record.Info.Background && j.record.Request.Terminal != nil && j.ctx.Err() == nil {
				j.detach = true
			}
			done = j.done
			j.mu.Unlock()
		}
		m.mu.Unlock()
		if done == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
		}
	}
}

// Flush retries failed terminal writes without stopping a live command.
func (m *Manager) Flush(ctx context.Context) error {
	return m.stopMatching(ctx, func(r Record) bool { return !r.Info.Status.Active() })
}

func (m *Manager) OpenAgent(executionID, agentID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.scopes[executionID]; s != nil {
		delete(s.closed, agentID)
	}
}

func (m *Manager) Close(ctx context.Context) error {
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return errors.New("command manager is already closing")
	}
	m.closing = true
	m.scopes = map[string]*scope{}
	m.mu.Unlock()
	err := m.stopMatching(ctx, func(Record) bool { return true })
	m.mu.Lock()
	m.closing = false
	m.mu.Unlock()
	return err
}

func (m *Manager) observe(ctx context.Context, info publictool.CommandInfo) {
	if m.observer != nil {
		m.observer(ctx, cloneInfo(info))
	}
}

func (m *Manager) observeTerminal(ctx context.Context, j *job, info publictool.CommandInfo) error {
	j.mu.Lock()
	if !j.observerStarted {
		j.observerStarted = true
		done := j.observerDone
		j.mu.Unlock()
		m.observe(j.ctx, info)
		close(done)
		return nil
	}
	done := j.observerDone
	j.mu.Unlock()
	select {
	case <-ctx.Done():
		return fmt.Errorf("wait for command event observer: %w", ctx.Err())
	case <-done:
		return nil
	}
}

func (m *Manager) StopSession(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return errors.New("command session id is required")
	}
	if err := m.RestoreSession(ctx, sessionID); err != nil {
		return err
	}
	if err := m.stopMatching(ctx, func(r Record) bool { return r.Info.SessionID == sessionID }); err != nil {
		return err
	}
	return m.RequireIdle(ctx, sessionID)
}

// HasJobs includes background commands and outstanding terminal writes.
func (m *Manager) HasJobs() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.jobs) > 0
}

// RequireIdle rejects deletion and rebinding before any session data is changed.
// Report only opaque IDs. The command text can contain sensitive arguments.
func (m *Manager) RequireIdle(ctx context.Context, session string) error {
	if err := m.stopMatching(ctx, func(r Record) bool { return r.Info.SessionID == session && !r.Info.Status.Active() }); err != nil {
		return err
	}
	records, err := m.store.CommandHeaders(ctx, storage.CommandQuery{SessionID: session, ActiveOnly: true})
	if err != nil {
		return err
	}
	var ids []string
	for _, header := range records {
		if header.Info.SessionID != session {
			return errors.New("invalid command owner")
		}
		m.mu.Lock()
		following := m.jobs[header.Info.ID] != nil
		m.mu.Unlock()
		if !following && header.Supervised && m.launcher != nil {
			r, err := m.load(ctx, header)
			if err != nil {
				return err
			}
			if !r.Info.Status.Active() {
				continue
			}
			// A completed worker may still be waiting for its host to commit
			// the terminal record. Fence a pending dispatch before deletion.
			h, err := worker.Open(m.root, r.Info.ID, r.Info.InvocationID)
			if err != nil {
				return err
			}
			snapshot, err := h.Takeover(r.End)
			switch {
			case errors.Is(err, worker.ErrStarting):
			case errors.Is(err, worker.ErrLost):
				r.Info.Status, r.Info.FinishedAt, r.Error = publictool.CommandInterrupted, time.Now(), err.Error()
			case err != nil:
				return fmt.Errorf("cannot verify command %s: %w", r.Info.ID, err)
			default:
				applySnapshot(&r, snapshot)
			}
			if !r.Info.Status.Active() {
				if err := m.persistTerminal(ctx, &job{record: r}); err != nil {
					return err
				}
				continue
			}
		}
		ids = append(ids, header.Info.ID)
	}
	if len(ids) > 0 {
		return fmt.Errorf("session has outstanding commands (%s). Stop running commands before retrying", strings.Join(ids, ", "))
	}
	return nil
}

// RestoreSession only observes previously dispatched commands. The supplied
// context bounds discovery, never the lifetime of the existing processes.
func (m *Manager) RestoreSession(ctx context.Context, session string) error {
	if m.launcher == nil {
		return nil
	}
	return m.restore(ctx, session, "")
}

package goals

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

const maxGoalEmptyTurns = 3

// CreateOptions configures creating a new session goal.
type CreateOptions struct {
	PermissionMode         core.PermissionMode
	Objective              string
	TokenBudget            *int64
	NoInteractiveDecisions bool
}

// ResumeOptions configures resuming a paused/blocked/budget-limited goal.
type ResumeOptions struct {
	NoInteractiveDecisions bool
	PermissionMode         core.PermissionMode
}

// Host abstracts the generic Core methods used by Manager.
type Host interface {
	GetSession(ctx context.Context, id string) (core.Session, error)
	DocumentStore() storage.DocumentStore
	NotifySessionEvents(sessionID string)
	IsSessionRunning(sessionID string) bool
	QueuedTurns(ctx context.Context, sessionID string) ([]storage.QueuedTurn, error)
	SubmitTurn(ctx context.Context, sessionID string, request core.TurnRequest, mode core.SubmissionMode) (core.TurnSubmission, error)
	OpenSessionRuntime(ctx context.Context, sessionID string) (*core.SessionRuntime, error)
}

// Manager coordinates persistent session goals, event notifications, and
// automatic continuation turns without holding locks across turn execution.
type Manager struct {
	store *Store
	host  Host

	mu       sync.Mutex
	sessions map[string]ResumeOptions
	runs     map[string]*Goal
}

// NewManager creates a Manager backed by host's DocumentStore.
func NewManager(host Host) *Manager {
	var docs storage.DocumentStore
	if host != nil {
		docs = host.DocumentStore()
	}
	return &Manager{
		store:    NewStore(docs),
		host:     host,
		sessions: make(map[string]ResumeOptions),
		runs:     make(map[string]*Goal),
	}
}

// Store returns the underlying DocumentStore-backed goal Store.
func (m *Manager) Store() *Store {
	if m == nil {
		return nil
	}
	return m.store
}

// SetHost attaches host (and its DocumentStore) in place after Core initialization.
func (m *Manager) SetHost(host Host) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.host = host
	m.mu.Unlock()
	if host != nil && m.store != nil {
		m.store.SetDocs(host.DocumentStore())
	}
}

// ActiveRef returns the active goal ID and revision for executionID, if tracked.
func (m *Manager) ActiveRef(executionID string) (string, int64) {
	if m == nil || executionID == "" {
		return "", 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	ref, ok := m.runs[executionID]
	if !ok {
		return "", 0
	}
	return ref.ID, ref.Revision
}

func (m *Manager) notify(sessionID string) {
	if m != nil && m.host != nil {
		m.host.NotifySessionEvents(sessionID)
	}
}

func newGoalID() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	return "goal-" + hex.EncodeToString(buf[:])
}

func validateBudget(budget *int64) error {
	if budget != nil && *budget <= 0 {
		return errors.New("goal token budget must be a positive integer, or unset")
	}
	return nil
}

// Get returns the active goal for sessionID, or nil if none is set.
func (m *Manager) Get(ctx context.Context, sessionID string) (*Goal, error) {
	if m == nil || m.store == nil || sessionID == "" {
		return nil, errors.New("goal manager and session id are required")
	}
	if m.host != nil {
		if _, err := m.host.GetSession(ctx, sessionID); err != nil {
			return nil, err
		}
	}
	return m.store.Get(ctx, sessionID)
}

// Create creates a new active goal for sessionID when the session is idle.
func (m *Manager) Create(ctx context.Context, sessionID string, options CreateOptions) (*Goal, error) {
	if m == nil || m.store == nil || sessionID == "" {
		return nil, errors.New("goal manager and session id are required")
	}
	objective := strings.TrimSpace(options.Objective)
	if objective == "" {
		return nil, errors.New("goal objective must not be empty")
	}
	if err := validateBudget(options.TokenBudget); err != nil {
		return nil, err
	}
	if m.host != nil {
		if _, err := m.host.GetSession(ctx, sessionID); err != nil {
			return nil, err
		}
		if m.host.IsSessionRunning(sessionID) {
			return nil, core.ErrSessionBusy
		}
		queued, err := m.host.QueuedTurns(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		if len(queued) > 0 {
			return nil, core.ErrSessionBusy
		}
	}
	var budgetCopy *int64
	if options.TokenBudget != nil {
		v := *options.TokenBudget
		budgetCopy = &v
	}
	now := time.Now().UTC()
	previous, err := m.store.Get(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	goal := &Goal{
		ID: newGoalID(), Revision: 1, Objective: objective, Status: StatusActive,
		TokenBudget: budgetCopy, CreatedAt: now, UpdatedAt: now,
	}
	cfg := ResumeOptions{PermissionMode: options.PermissionMode, NoInteractiveDecisions: options.NoInteractiveDecisions}
	return m.activate(ctx, sessionID, previous, goal, cfg)
}

func (m *Manager) activate(ctx context.Context, sessionID string, previous, goal *Goal, cfg ResumeOptions) (*Goal, error) {
	m.mu.Lock()
	host := m.host
	m.mu.Unlock()
	if err := submitGoalTurn(ctx, host, sessionID, previous, goal, cfg, core.StartIfIdle); err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.sessions[sessionID] = cfg
	m.mu.Unlock()
	return goal, nil
}

func (m *Manager) stopActiveTurn(ctx context.Context, sessionID string) error {
	m.mu.Lock()
	host := m.host
	m.mu.Unlock()
	if host == nil {
		return errors.New("goal host is unavailable")
	}
	rt, err := host.OpenSessionRuntime(ctx, sessionID)
	if err != nil || rt == nil {
		return err
	}
	_, err = rt.CancelPendingTurns(ctx)
	// An already paused checkpoint belongs to explicit task recovery.
	if errors.Is(err, core.ErrTaskPaused) {
		err = nil
	}
	return errors.Join(err, rt.Close(context.WithoutCancel(ctx)))
}

// A previous turn may finish after another manager has paused, cleared
// or replaced the goal. Check the version inside the enqueue transaction.
func replaceGoal(previous, next *Goal) func(*Goal) (*Goal, error) {
	return func(cur *Goal) (*Goal, error) {
		if (cur == nil) != (previous == nil) || cur != nil && (cur.ID != previous.ID || cur.Revision != previous.Revision || cur.Status != previous.Status) {
			return nil, ErrStaleGoal
		}
		return next, nil
	}
}

func submitGoalTurn(ctx context.Context, host Host, sessionID string, previous, goal *Goal, cfg ResumeOptions, mode core.SubmissionMode) error {
	if host == nil {
		return errors.New("goal host is unavailable")
	}
	input, err := core.NewTaskInput("Continue working toward the active goal. Call update_goal when complete or blocked.\n\nGoal: " + goal.Objective)
	if err != nil {
		return err
	}
	change := goalMutation(sessionID, replaceGoal(previous, goal))
	_, err = host.SubmitTurn(ctx, sessionID, core.TurnRequest{
		Document:               &change,
		Input:                  input,
		PermissionMode:         cfg.PermissionMode,
		NoInteractiveDecisions: cfg.NoInteractiveDecisions,
	}, mode)
	return err
}

// Edit updates a paused/stopped goal's objective text.
func (m *Manager) Edit(ctx context.Context, sessionID, objective string) (*Goal, error) {
	if m == nil || m.store == nil || sessionID == "" {
		return nil, errors.New("goal manager and session id are required")
	}
	objective = strings.TrimSpace(objective)
	if objective == "" {
		return nil, errors.New("goal objective must not be empty")
	}
	goal, err := m.store.Mutate(ctx, sessionID, "", func(cur *Goal) (*Goal, error) {
		if cur == nil {
			return nil, errors.New("no goal configured")
		}
		if cur.Status == StatusActive {
			return nil, errors.New("pause the goal before editing it")
		}
		cur.Objective = objective
		cur.Revision++
		cur.UpdatedAt = time.Now().UTC()
		return cur, nil
	})
	if err != nil {
		return nil, err
	}
	m.notify(sessionID)
	return goal, nil
}

// Pause pauses an active goal.
func (m *Manager) Pause(ctx context.Context, sessionID string) (*Goal, error) {
	if m == nil || m.store == nil || sessionID == "" {
		return nil, errors.New("goal manager and session id are required")
	}
	goal, err := m.store.Mutate(ctx, sessionID, "", func(cur *Goal) (*Goal, error) {
		if cur == nil {
			return nil, errors.New("no active goal to pause")
		}
		if cur.Status == StatusActive {
			cur.Status = StatusPaused
			cur.Revision++
			cur.UpdatedAt = time.Now().UTC()
		}
		return cur, nil
	})
	if err != nil {
		return nil, err
	}
	m.notify(sessionID)
	return goal, m.stopActiveTurn(ctx, sessionID)
}

// Resume activates a paused, blocked, or budget-limited goal.
func (m *Manager) Resume(ctx context.Context, sessionID string, opts ...ResumeOptions) (*Goal, error) {
	if m == nil || m.store == nil || sessionID == "" {
		return nil, errors.New("goal manager and session id are required")
	}
	var opt ResumeOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	previous, err := m.store.Get(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if previous == nil {
		return nil, errors.New("no goal to resume")
	}
	goal := *previous
	goal.Status = StatusActive
	goal.StopReason = ""
	goal.Revision++
	goal.UpdatedAt = time.Now().UTC()
	m.mu.Lock()
	cfg := m.sessions[sessionID]
	m.mu.Unlock()
	if opt.PermissionMode != "" {
		cfg.PermissionMode = opt.PermissionMode
	}
	cfg.NoInteractiveDecisions = opt.NoInteractiveDecisions
	return m.activate(ctx, sessionID, previous, &goal, cfg)
}

// SetBudget updates the goal's optional token budget.
func (m *Manager) SetBudget(ctx context.Context, sessionID string, budget *int64) (*Goal, error) {
	if m == nil || m.store == nil || sessionID == "" {
		return nil, errors.New("goal manager and session id are required")
	}
	if err := validateBudget(budget); err != nil {
		return nil, err
	}
	var budgetCopy *int64
	if budget != nil {
		v := *budget
		budgetCopy = &v
	}
	goal, err := m.store.Mutate(ctx, sessionID, "", func(cur *Goal) (*Goal, error) {
		if cur == nil {
			return nil, errors.New("no goal configured")
		}
		cur.TokenBudget = budgetCopy
		if cur.Status == StatusBudgetLimited && (budgetCopy == nil || cur.TokensUsed < *budgetCopy) {
			cur.Status = StatusActive
			cur.StopReason = ""
		}
		cur.Revision++
		cur.UpdatedAt = time.Now().UTC()
		return cur, nil
	})
	if err != nil {
		return nil, err
	}
	m.notify(sessionID)
	return goal, nil
}

// Clear removes the session's active goal.
func (m *Manager) Clear(ctx context.Context, sessionID string) error {
	if m == nil || m.store == nil || sessionID == "" {
		return errors.New("goal manager and session id are required")
	}
	_, err := m.store.Mutate(ctx, sessionID, "", func(_ *Goal) (*Goal, error) {
		return nil, nil
	})
	if err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.sessions, sessionID)
	m.mu.Unlock()
	m.notify(sessionID)
	return m.stopActiveTurn(ctx, sessionID)
}

// OnTurnEvent tracks active goal runs per execution without holding Manager.mu
// across store mutations or follow-up turn submissions.
func (m *Manager) OnTurnEvent(ctx context.Context, event ext.TurnLifecycleEvent) {
	if m == nil || m.store == nil || event.SessionID == "" || event.ExecutionID == "" {
		return
	}
	switch event.Kind {
	case ext.TurnStarted:
		goal, err := m.store.Get(ctx, event.SessionID)
		if err != nil || goal == nil || goal.Status != StatusActive {
			return
		}
		m.mu.Lock()
		m.runs[event.ExecutionID] = goal
		m.mu.Unlock()
	case ext.TurnFinished, ext.TurnPaused:
		m.mu.Lock()
		ref, tracked := m.runs[event.ExecutionID]
		delete(m.runs, event.ExecutionID)
		cfg := m.sessions[event.SessionID]
		host := m.host
		m.mu.Unlock()
		if !tracked || event.Kind != ext.TurnFinished || event.Status != string(core.TaskCompleted) || host == nil {
			return
		}
		// The caller and observer may use different managers. Continue
		// with the running task's effective permission ceiling.
		if mode := publictool.PermissionModeFromContext(ctx); mode != "" {
			cfg.PermissionMode = core.PermissionMode(mode)
			cfg.NoInteractiveDecisions = publictool.NoInteractiveDecisions(ctx)
		}
		bg := context.WithoutCancel(ctx)
		next := *ref
		next.EmptyTurns++
		next.Revision++
		next.UpdatedAt = time.Now().UTC()
		if next.EmptyTurns >= maxGoalEmptyTurns {
			next.Status = StatusBlocked
			next.StopReason = "goal paused after consecutive completed turns without calling update_goal"
		} else {
			err := submitGoalTurn(bg, host, event.SessionID, ref, &next, cfg, core.QueueInput)
			if err == nil || errors.Is(err, ErrStaleGoal) {
				return
			}
			// Wake readers waiting for the next turn even if admission fails.
			next.Status = StatusBlocked
			next.StopReason = "could not queue the next goal turn"
		}
		if _, err := m.store.Mutate(bg, event.SessionID, "", replaceGoal(ref, &next)); err == nil {
			m.notify(event.SessionID)
		}
	}
}

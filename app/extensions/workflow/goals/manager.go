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

type sessionConfig struct {
	PermissionMode         core.PermissionMode
	NoInteractiveDecisions bool
}

type runRef struct {
	SessionID string
	GoalID    string
	Revision  int64
	Automatic bool
}

// Manager coordinates persistent session goals, event notifications, and
// automatic continuation turns without holding locks across turn execution.
type Manager struct {
	store *Store
	host  Host

	mu       sync.Mutex
	sessions map[string]sessionConfig
	runs     map[string]runRef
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
		sessions: make(map[string]sessionConfig),
		runs:     make(map[string]runRef),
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
	return ref.GoalID, ref.Revision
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
	goal, err := m.store.Mutate(ctx, sessionID, "", func(_ *Goal) (*Goal, error) {
		return &Goal{
			ID:          newGoalID(),
			Revision:    1,
			Objective:   objective,
			Status:      StatusActive,
			TokenBudget: budgetCopy,
			CreatedAt:   now,
			UpdatedAt:   now,
		}, nil
	})
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	cfg := sessionConfig{
		PermissionMode:         options.PermissionMode,
		NoInteractiveDecisions: options.NoInteractiveDecisions,
	}
	m.sessions[sessionID] = cfg
	host := m.host
	m.mu.Unlock()
	m.notify(sessionID)
	if host != nil {
		_ = m.submitGoalTurn(ctx, host, sessionID, goal, cfg, core.StartIfIdle)
	}
	return goal, nil
}

func (m *Manager) stopActiveTurn(ctx context.Context, sessionID string) {
	m.mu.Lock()
	host := m.host
	m.mu.Unlock()
	if host == nil || sessionID == "" {
		return
	}
	rt, err := host.OpenSessionRuntime(ctx, sessionID)
	if err != nil || rt == nil {
		return
	}
	defer func() { _ = rt.Close(context.Background()) }()
	_, _ = rt.CancelPendingTurns(ctx)
	if st, err := rt.State(ctx); err == nil && st.Task.Status == core.TaskRunning && st.Task.ExecutionID != "" {
		_, _ = rt.Interrupt(ctx, st.Task.ExecutionID)
		_, _ = rt.WaitTurn(ctx, st.Task.ExecutionID)
	}
}

func (m *Manager) submitGoalTurn(ctx context.Context, host Host, sessionID string, goal *Goal, cfg sessionConfig, mode core.SubmissionMode) error {
	if host == nil || goal == nil || goal.Status != StatusActive {
		return nil
	}
	input, err := core.NewTaskInput("Continue working toward the active goal. Call update_goal when complete or blocked.\n\nGoal: " + goal.Objective)
	if err != nil {
		return err
	}
	_, err = host.SubmitTurn(ctx, sessionID, core.TurnRequest{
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
	m.stopActiveTurn(ctx, sessionID)
	return goal, nil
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
	goal, err := m.store.Mutate(ctx, sessionID, "", func(cur *Goal) (*Goal, error) {
		if cur == nil {
			return nil, errors.New("no goal to resume")
		}
		cur.Status = StatusActive
		cur.StopReason = ""
		cur.Revision++
		cur.UpdatedAt = time.Now().UTC()
		return cur, nil
	})
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	cfg := m.sessions[sessionID]
	if opt.PermissionMode != "" {
		cfg.PermissionMode = opt.PermissionMode
	}
	cfg.NoInteractiveDecisions = opt.NoInteractiveDecisions
	m.sessions[sessionID] = cfg
	host := m.host
	m.mu.Unlock()
	m.notify(sessionID)
	if host != nil {
		_ = m.submitGoalTurn(ctx, host, sessionID, goal, cfg, core.StartIfIdle)
	}
	return goal, nil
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
	m.stopActiveTurn(ctx, sessionID)
	return nil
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
		m.runs[event.ExecutionID] = runRef{
			SessionID: event.SessionID,
			GoalID:    goal.ID,
			Revision:  goal.Revision,
		}
		m.mu.Unlock()
	case ext.TurnFinished, ext.TurnPaused:
		m.mu.Lock()
		ref, tracked := m.runs[event.ExecutionID]
		delete(m.runs, event.ExecutionID)
		cfg := m.sessions[event.SessionID]
		host := m.host
		m.mu.Unlock()
		if tracked && event.Kind == ext.TurnFinished && event.Status == string(core.TaskCompleted) && host != nil {
			// Finish counting this turn before the receipt allows a caller
			// to resume the same goal. A delayed write could count it again
			// against the resumed goal and dispatch an extra turn.
			bg := context.WithoutCancel(ctx)
			var shouldContinue bool
			next, err := m.store.Mutate(bg, event.SessionID, "", func(cur *Goal) (*Goal, error) {
				if cur == nil || cur.Status != StatusActive || cur.ID != ref.GoalID {
					return cur, nil
				}
				cur.EmptyTurns++
				cur.Revision++
				cur.UpdatedAt = time.Now().UTC()
				if cur.EmptyTurns >= maxGoalEmptyTurns {
					cur.Status = StatusBlocked
					cur.StopReason = "goal paused after consecutive completed turns without calling update_goal"
					return cur, nil
				}
				shouldContinue = true
				return cur, nil
			})
			if err != nil || next == nil {
				return
			}
			m.notify(event.SessionID)
			if shouldContinue {
				go m.submitGoalTurn(context.Background(), host, event.SessionID, next, cfg, core.QueueInput)
			}
		}
	}
}

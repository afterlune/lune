package goals

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/permissions"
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
	SessionMetadata(ctx context.Context, id string) (core.Session, error)
	ExecutionUsage(ctx context.Context, sessionID, executionID string) (core.UsageTotals, bool, error)
	DocumentStore() storage.DocumentStore
	MutateTurnOwner(context.Context, string, storage.DocumentMutation) error
	NotifySessionEvents(sessionID string)
	IsSessionRunning(sessionID string) bool
	QueuedTurns(ctx context.Context, sessionID string) ([]storage.QueuedTurn, error)
	SubmitTurn(ctx context.Context, sessionID string, request core.TurnRequest, mode core.SubmissionMode) (core.TurnSubmission, error)
	OpenSessionRuntimeReadOnly(ctx context.Context, sessionID string) (*core.SessionRuntime, error)
	PermissionMode() core.PermissionMode
	PermissionProvider() permissions.Provider
}

// Manager coordinates persistent session goals, event notifications, and
// automatic continuation turns without holding locks across turn execution.
type Manager struct {
	store *Store
	host  Host
}

// NewManager creates a Manager backed by host's DocumentStore.
func NewManager(host Host) *Manager {
	var docs storage.DocumentStore
	if host != nil {
		docs = host.DocumentStore()
	}
	return &Manager{store: NewStore(docs), host: host}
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
	m.host = host
	if host != nil && m.store != nil {
		m.store.SetDocs(host.DocumentStore())
	}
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
		if _, err := m.host.SessionMetadata(ctx, sessionID); err != nil {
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
		if _, err := m.host.SessionMetadata(ctx, sessionID); err != nil {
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
	if m.host == nil {
		return nil, errors.New("goal host is unavailable")
	}
	saved, err := m.host.SessionMetadata(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	mode := cfg.PermissionMode
	if mode == "" {
		mode = core.PermissionMode(saved.Settings.PermissionMode)
	}
	if mode == "" {
		mode = m.host.PermissionMode()
	}
	if goal.PermissionLimit != "" {
		capped, err := m.host.PermissionProvider().Restrict(string(mode), goal.PermissionLimit)
		if err != nil {
			return nil, err
		}
		mode = core.PermissionMode(capped)
	}
	goal.EmptyTurns = 0
	goal.PermissionLimit = string(mode)
	goal.NoInteractiveDecisions = goal.NoInteractiveDecisions || cfg.NoInteractiveDecisions
	// A parked goal still owns its original checkpoint and wait IDs. Restoring
	// the owner must never enqueue a competing turn or answer the user.
	if previous != nil && previous.ID == goal.ID {
		turns, err := m.host.QueuedTurns(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		for _, q := range turns {
			if q.Status != storage.QueuedTurnPaused {
				continue
			}
			owned, err := ownsTurn(q, previous)
			if err != nil {
				return nil, err
			}
			if !owned {
				continue
			}
			rt, err := m.host.OpenSessionRuntimeReadOnly(ctx, sessionID)
			if err != nil {
				return nil, err
			}
			err = rt.ReactivatePausedOwner(ctx, q, mode, goal.NoInteractiveDecisions, goalMutation(sessionID, replaceGoal(previous, goal)))
			if err = errors.Join(err, rt.Close(context.WithoutCancel(ctx))); err != nil {
				return nil, err
			}
			return goal, nil
		}
	}
	goal.ActivationRevision = goal.Revision
	req, err := goalRequest(sessionID, goal)
	if err != nil {
		return nil, err
	}
	change := goalMutation(sessionID, replaceGoal(previous, goal))
	req.Document = &change
	req.PermissionMode = mode
	if _, err := m.host.SubmitTurn(ctx, sessionID, req, core.StartIfIdle); err != nil {
		return nil, err
	}
	return goal, nil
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

func (m *Manager) control(ctx context.Context, sessionID string, update func(*Goal) (*Goal, error)) (*Goal, error) {
	if m.host == nil {
		return nil, errors.New("goal host is unavailable")
	}
	var next *Goal
	change := goalMutation(sessionID, func(cur *Goal) (*Goal, error) {
		var err error
		next, err = update(cur)
		return next, err
	})
	if err := m.host.MutateTurnOwner(ctx, sessionID, change); err != nil {
		return nil, err
	}
	return next, nil
}

// Pause pauses an active goal.
func (m *Manager) Pause(ctx context.Context, sessionID string) (*Goal, error) {
	if m == nil || m.store == nil || sessionID == "" {
		return nil, errors.New("goal manager and session id are required")
	}
	goal, err := m.control(ctx, sessionID, func(cur *Goal) (*Goal, error) {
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
	return goal, m.stopOwned(ctx, sessionID, goal)
}

func (g *Goal) budgetReached() bool {
	return g.TokenBudget != nil && g.TokensUsed >= *g.TokenBudget
}

func (g *Goal) stopAtBudget() {
	g.Status = StatusBudgetLimited
	g.StopReason = "goal token budget reached"
}

// Resume activates a goal only after the user has made budget available.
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
	if previous.budgetReached() {
		return nil, errors.New("goal token budget reached; raise or remove it before resuming")
	}
	goal := *previous
	goal.Status = StatusActive
	goal.StopReason = ""
	goal.Revision++
	goal.UpdatedAt = time.Now().UTC()
	return m.activate(ctx, sessionID, previous, &goal, opt)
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
	goal, err := m.control(ctx, sessionID, func(cur *Goal) (*Goal, error) {
		if cur == nil {
			return nil, errors.New("no goal configured")
		}
		cur.TokenBudget = budgetCopy
		if cur.Status == StatusActive && cur.budgetReached() {
			cur.stopAtBudget()
		} else if cur.Status == StatusBudgetLimited && !cur.budgetReached() {
			cur.Status = StatusPaused
			cur.StopReason = "budget available; resume to continue"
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

// Clear removes the goal and interrupts only turns it submitted.
func (m *Manager) Clear(ctx context.Context, sessionID string) error {
	if m == nil || m.store == nil || sessionID == "" {
		return errors.New("goal manager and session id are required")
	}
	var previous *Goal
	_, err := m.control(ctx, sessionID, func(cur *Goal) (*Goal, error) {
		previous = cur
		return nil, nil
	})
	if err != nil {
		return err
	}
	m.notify(sessionID)
	if previous == nil {
		// A caller may be retrying after the clear committed but the stop failed.
		retired, err := m.store.load(ctx, sessionID)
		if err != nil || retired == nil || retired.Status != statusCleared {
			return err
		}
		previous = retired
	}
	return m.stopOwned(ctx, sessionID, previous)
}

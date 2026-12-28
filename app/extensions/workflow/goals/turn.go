package goals

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/storage"
)

// The queue carries an ownership marker only for a goal-created turn. The
// execution checkpoint additionally binds ordinary work to its active goal.
type turnReference struct {
	SessionID string `json:"session_id"`
	ID        string `json:"id"`
	Revision  int64  `json:"revision"`
	Owned     bool   `json:"owned,omitempty"`
}

func (ref turnReference) belongsTo(sessionID string, g *Goal) bool {
	return g != nil && ref.SessionID == sessionID && ref.ID == g.ID &&
		ref.Revision >= g.ActivationRevision && ref.Revision <= g.Revision
}

func referenceState(sessionID string, g *Goal, owned bool) map[string]json.RawMessage {
	raw, _ := json.Marshal(turnReference{SessionID: sessionID, ID: g.ID, Revision: g.Revision, Owned: owned})
	return map[string]json.RawMessage{ExtensionName: raw}
}

func decodeReference(raw json.RawMessage) (turnReference, error) {
	if len(raw) == 0 {
		return turnReference{}, nil
	}
	var ref turnReference
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&ref); err != nil || decoder.Decode(new(any)) != io.EOF || ref.ID == "" || ref.Revision <= 0 || ref.SessionID == "" {
		return turnReference{}, errors.New("invalid goal turn reference")
	}
	return ref, nil
}

// TurnScope keeps an ordinary task independent of the goal that metered it.
// Only work submitted by the goal needs a live owner to start or resume.
func (m *Manager) TurnScope() ext.TurnScope {
	return ext.TurnScope{
		Key: ExtensionName,
		Check: func(ctx context.Context, sessionID string, raw json.RawMessage) error {
			ref, err := decodeReference(raw)
			if err != nil || !ref.Owned {
				return err
			}
			g, err := m.store.Get(ctx, sessionID)
			if err != nil {
				return err
			}
			if !ref.belongsTo(sessionID, g) || g.Status != StatusActive || g.budgetReached() {
				return fmt.Errorf("%w: goal is inactive or superseded", ErrStaleGoal)
			}
			return nil
		},
		CheckFork: func(raw json.RawMessage) error {
			ref, err := decodeReference(raw)
			if err != nil {
				return err
			}
			if ref.Owned {
				return errors.New("cannot fork a goal-owned task. Fork the conversation instead")
			}
			return nil
		},
	}
}

// Settings reserves submission markers for goal-owned work.
func Settings() core.SettingsExtension {
	return core.SettingsExtension{Key: ExtensionName, TurnRole: func(raw json.RawMessage) (string, error) {
		ref, err := decodeReference(raw)
		if err != nil {
			return "", err
		}
		if !ref.Owned {
			return "", errors.New("goal submission requires an owner")
		}
		return "execution", nil
	}}
}

func goalRequest(sessionID string, g *Goal) (core.TurnRequest, error) {
	input, err := core.NewTaskInput("Continue working toward the active goal. Call update_goal when complete or blocked.\n\nGoal: " + g.Objective)
	if err != nil {
		return core.TurnRequest{}, err
	}
	return core.TurnRequest{Input: input, Extensions: referenceState(sessionID, g, true),
		PermissionLimit: core.PermissionMode(g.PermissionLimit), NoInteractiveDecisions: g.NoInteractiveDecisions}, nil
}

func ownsTurn(q storage.QueuedTurn, g *Goal) (bool, error) {
	raw, err := core.QueuedTurnExtension(q, ExtensionName)
	if err != nil {
		return false, err
	}
	ref, err := decodeReference(raw)
	return ref.Owned && ref.belongsTo(q.SessionID, g), err
}

func (m *Manager) stopOwned(ctx context.Context, sessionID string, g *Goal) error {
	if g == nil {
		return nil
	}
	if m.host == nil {
		return errors.New("goal host is unavailable")
	}
	// A disconnect after the document commit cannot withdraw the stop.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	turns, err := m.host.QueuedTurns(ctx, sessionID)
	if err != nil {
		return err
	}
	for _, q := range turns {
		if q.Status == storage.QueuedTurnPaused {
			continue
		}
		owned, err := ownsTurn(q, g)
		if err != nil {
			return err
		}
		if !owned {
			continue
		}
		// Acquire ownership without triggering recovery of the stopped task.
		rt, err := m.host.OpenSessionRuntimeReadOnly(ctx, sessionID)
		if err != nil {
			return err
		}
		interrupted, err := rt.Interrupt(ctx, q.ExecutionID)
		if err == nil && interrupted {
			_, err = rt.WaitTurn(ctx, q.ExecutionID)
		}
		if err = errors.Join(err, rt.Close(context.WithoutCancel(ctx))); err != nil {
			return err
		}
	}
	return nil
}

func conditionalChange(session string, previous, next *Goal) storage.DocumentMutation {
	replace := replaceGoal(previous, next)
	return goalMutation(session, func(current *Goal) (*Goal, error) {
		updated, err := replace(current)
		if errors.Is(err, ErrStaleGoal) {
			return nil, storage.ErrDocumentConflict
		}
		return updated, err
	})
}

// CompleteTurn prepares a change only. The host commits it together with
// the source receipt, including when recovering a completed checkpoint.
func (m *Manager) CompleteTurn(ctx context.Context, in core.CompletionInput, allowContinuation bool) (*core.CompletionChange, error) {
	ref, err := decodeReference(in.Extensions[ExtensionName])
	if err != nil {
		return nil, err
	}
	if ref.ID == "" || ref.SessionID != in.SessionID {
		return nil, nil
	}
	g, err := m.store.Get(ctx, in.SessionID)
	if err != nil || !ref.belongsTo(in.SessionID, g) {
		return nil, err
	}
	// Root task totals already include subagents and compaction. The
	// request history is bounded, so summing it undercounts long turns.
	usage, complete, err := m.host.ExecutionUsage(ctx, in.SessionID, in.ExecutionID)
	if err != nil {
		return nil, err
	}
	next := *g
	next.TokensUsed += max(int64(0), usage.Total-usage.Cached)
	next.CachedTokens += usage.Cached
	charged := next.TokensUsed != g.TokensUsed || next.CachedTokens != g.CachedTokens
	next.Revision++
	next.UpdatedAt = time.Now().UTC()
	change := &core.CompletionChange{}
	switch {
	case g.Status != StatusActive:
		// A tool decision or a user pause takes precedence over scheduling.
		if !charged {
			return nil, nil
		}
	case next.budgetReached():
		next.stopAtBudget()
	case in.Status != core.TaskCompleted:
		if !ref.Owned {
			if !charged {
				return nil, nil
			}
			break
		}
		next.Status = StatusPaused
		next.StopReason = "goal turn ended without completion"
	case !complete || g.TokenBudget != nil && usage.Measured < usage.Requests:
		next.Status = StatusPaused
		next.StopReason = "token usage is incomplete; automatic continuation paused"
	case !allowContinuation:
		next.Status = StatusPaused
		next.StopReason = "automatic continuation is paused for this task mode"
	default:
		next.EmptyTurns++
		if next.EmptyTurns >= maxGoalEmptyTurns {
			next.Status = StatusBlocked
			next.StopReason = "goal paused after consecutive completed turns without calling update_goal"
		} else {
			req, err := goalRequest(in.SessionID, &next)
			if err != nil {
				return nil, err
			}
			change.FollowUp = &req
			blocked := next
			blocked.Status = StatusBlocked
			blocked.StopReason = "could not queue the next goal turn"
			rejected := conditionalChange(in.SessionID, g, &blocked)
			change.Rejected = &rejected
		}
	}
	change.Document = conditionalChange(in.SessionID, g, &next)
	return change, nil
}

// Install binds goal context, ownership and transactional continuation to
// the same manager. The composition root supplies other modes' restrictions.
func (m *Manager) Install(cfg *core.Config, blocked func(map[string]json.RawMessage) bool) {
	cfg.ContextContributors = append(slices.Clone(cfg.ContextContributors), Contributor{Store: m.Store()})
	cfg.TurnScopes = append(slices.Clone(cfg.TurnScopes), m.TurnScope())
	cfg.CompletionHooks = append(slices.Clone(cfg.CompletionHooks), func(ctx context.Context, in core.CompletionInput) (*core.CompletionChange, error) {
		return m.CompleteTurn(ctx, in, blocked == nil || !blocked(in.Extensions))
	})
}

// Package goals implements persistent session goals on top of Core's generic
// DocumentStore, Extension events, ContextContributor, and transactional completion hooks.
package goals

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

const (
	// ExtensionName identifies goal events emitted via EventExtension.
	ExtensionName = "lune.goals"
	// EventUpdated is emitted when a goal is created or updated.
	EventUpdated = "updated"
	// EventCleared is emitted when a goal is cleared.
	EventCleared = "cleared"
	// Namespace is the DocumentStore namespace for session goals.
	Namespace = "lune.goal"
	// ActiveKey is the DocumentStore key for the session's active goal.
	ActiveKey = "active"
)

// Status represents a goal's lifecycle state.
type Status string

const (
	statusCleared       Status = "cleared"
	StatusActive        Status = "active"
	StatusPaused        Status = "paused"
	StatusBlocked       Status = "blocked"
	StatusBudgetLimited Status = "budget_limited"
	StatusComplete      Status = "complete"
)

// Goal is a persistent session objective.
type Goal struct {
	ID                     string `json:"id"`
	PermissionLimit        string `json:"permission_limit,omitempty"`
	NoInteractiveDecisions bool   `json:"no_interactive_decisions,omitempty"`
	Revision               int64  `json:"revision"`
	// ActivationRevision is the first revision of the current run. Editing a
	// budget advances Revision without giving an earlier run a new mandate.
	ActivationRevision int64     `json:"activation_revision,omitempty"`
	Objective          string    `json:"objective"`
	Status             Status    `json:"status"`
	TokenBudget        *int64    `json:"token_budget,omitempty"`
	TokensUsed         int64     `json:"tokens_used"`
	CachedTokens       int64     `json:"cached_tokens"`
	Estimated          bool      `json:"estimated,omitempty"`
	RunMilliseconds    int64     `json:"run_milliseconds"`
	StopReason         string    `json:"stop_reason,omitempty"`
	EmptyTurns         int       `json:"empty_turns,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// EventPayload is the JSON payload emitted for goal updated/cleared events.
type EventPayload struct {
	Goal     *Goal  `json:"goal,omitempty"`
	GoalID   string `json:"goalId,omitempty"`
	Revision int64  `json:"revision,omitempty"`
}

// DecodeEvent decodes a goal extension event payload.
func DecodeEvent(extName, eventType string, payload json.RawMessage) (EventPayload, string, bool) {
	if extName != ExtensionName || (eventType != EventUpdated && eventType != EventCleared) {
		return EventPayload{}, "", false
	}
	var out EventPayload
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &out); err != nil {
			return EventPayload{}, "", false
		}
	}
	return out, eventType, true
}

// ErrStaleGoal indicates the caller attempted to mutate a superseded goal revision.
var ErrStaleGoal = errors.New("goal revision is stale")

// Store persists session goals through storage.DocumentStore with atomic events.
type Store struct {
	mu   sync.RWMutex
	docs storage.DocumentStore
}

// NewStore creates a goal store backed by docs.
func NewStore(docs storage.DocumentStore) *Store {
	return &Store{docs: docs}
}

// SetDocs replaces the backing DocumentStore in place so existing tool and
// ContextContributor holders share the updated store.
func (s *Store) SetDocs(docs storage.DocumentStore) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.docs = docs
	s.mu.Unlock()
}

func (s *Store) docStore() storage.DocumentStore {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.docs
}

func (s *Store) Get(ctx context.Context, sessionID string) (*Goal, error) {
	g, err := s.load(ctx, sessionID)
	if g != nil && g.Status == statusCleared {
		return nil, nil
	}
	return g, err
}

func (s *Store) load(ctx context.Context, sessionID string) (*Goal, error) {
	docs := s.docStore()
	if docs == nil {
		return nil, errors.New("goal document store is unavailable")
	}
	doc, ok, err := docs.GetDocument(ctx, sessionID, Namespace, ActiveKey)
	if err != nil || !ok {
		return nil, err
	}
	var g Goal
	if err := json.Unmarshal(doc.Data, &g); err != nil {
		return nil, err
	}
	return &g, nil
}

// Mutate applies fn inside a transactional DocumentStore.MutateDocument call
// with optional idempotency receiptKey and atomic EventExtension emission.
func (s *Store) Mutate(ctx context.Context, sessionID, receiptKey string, fn func(*Goal) (*Goal, error)) (*Goal, error) {
	docs := s.docStore()
	if docs == nil {
		return nil, errors.New("goal document store is unavailable")
	}
	var out *Goal
	change := goalMutation(sessionID, func(cur *Goal) (*Goal, error) {
		next, err := fn(cur)
		out = next
		return next, err
	})
	_, _, err := docs.MutateDocument(ctx, sessionID, Namespace, ActiveKey, receiptKey, change.Mutate, change.Event)
	return out, err
}

func goalMutation(sessionID string, fn func(*Goal) (*Goal, error)) storage.DocumentMutation {
	return storage.DocumentMutation{Namespace: Namespace, Key: ActiveKey,
		Mutate: func(current *storage.Document) (*storage.Document, error) {
			var cur *Goal
			var cleared *Goal
			if current != nil && len(current.Data) > 0 {
				var g Goal
				if err := json.Unmarshal(current.Data, &g); err != nil {
					return nil, err
				}
				if g.Status == statusCleared {
					cleared = &g
				} else {
					cur = &g
				}
			}
			next, err := fn(cur)
			if err != nil {
				return nil, err
			}
			if next == nil {
				// A retried clear can stop the retired activation without retaining
				// the objective or accidentally targeting a replacement goal.
				if cur != nil {
					cleared = &Goal{ID: cur.ID, ActivationRevision: cur.ActivationRevision, Revision: cur.Revision + 1, Status: statusCleared}
				}
				if cleared == nil {
					return nil, nil
				}
				next = cleared
			}
			data, err := json.Marshal(next)
			if err != nil {
				return nil, err
			}
			version := int64(1)
			if current != nil {
				version = current.Version + 1
			}
			return &storage.Document{
				SessionID: sessionID,
				Namespace: Namespace,
				Key:       ActiveKey,
				Version:   version,
				Data:      data,
			}, nil
		},
		Event: func(next *storage.Document) json.RawMessage {
			eventType := EventCleared
			var ev EventPayload
			if next != nil && len(next.Data) > 0 {
				var g Goal
				if json.Unmarshal(next.Data, &g) == nil && g.Status != statusCleared {
					eventType = EventUpdated
					ev = EventPayload{Goal: &g, GoalID: g.ID, Revision: g.Revision}
				}
			}
			payload, _ := json.Marshal(ev)
			raw, _ := json.Marshal(map[string]any{
				"kind":      "extension",
				"sessionId": sessionID,
				"extension": map[string]any{
					"extension": ExtensionName,
					"type":      eventType,
					"payload":   json.RawMessage(payload),
				},
			})
			return raw
		},
	}
}

// Registration exposes the lead agent's goal update operation.
func (s *Store) Registration() publictool.Registration {
	return publictool.Registration{
		Tool: goalTool{store: s},
		Metadata: publictool.Metadata{
			Category:        publictool.Category{Name: "goal", Description: "Mark the active user goal complete or blocked."},
			PermissionClass: publictool.PermissionSessionControl,
		},
	}
}

type goalTool struct {
	store *Store
}

func (t goalTool) Definition() publictool.Definition {
	return publictool.Definition{
		Name:        "update_goal",
		Description: "Only the lead agent can mark the active goal complete after verifying the entire objective, or blocked when progress requires user input or an external change. A concrete reason is required.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"status":{"type":"string","enum":["complete","blocked"]},"reason":{"type":"string"}},"required":["status","reason"],"additionalProperties":false}`),
	}
}

func (t goalTool) Run(ctx context.Context, arguments json.RawMessage) publictool.Result {
	identity := publictool.CallIdentityFromContext(ctx)
	if identity.SessionID == "" {
		return publictool.Result{Err: errors.New("update_goal requires a session identity")}
	}
	if identity.AgentID != "lead" {
		return publictool.Result{Err: errors.New("only the lead agent may update the goal")}
	}
	var input struct {
		Status Status `json:"status"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(arguments, &input); err != nil {
		return publictool.Result{Err: err}
	}
	if (input.Status != StatusComplete && input.Status != StatusBlocked) || strings.TrimSpace(input.Reason) == "" {
		return publictool.Result{Err: errors.New("status complete or blocked and a concrete reason are required")}
	}
	ref, err := decodeReference(ext.TurnState(ctx, ExtensionName))
	if err != nil || ref.ID == "" || ref.SessionID != identity.SessionID {
		return publictool.Result{Err: ErrStaleGoal}
	}
	goal, err := t.store.Mutate(ctx, identity.SessionID, "", func(cur *Goal) (*Goal, error) {
		if cur == nil || cur.Status != StatusActive {
			return nil, ErrStaleGoal
		}
		if cur.ID != ref.ID || cur.Revision != ref.Revision {
			return nil, ErrStaleGoal
		}
		cur.Status = input.Status
		cur.Revision++
		cur.StopReason = input.Reason
		cur.UpdatedAt = time.Now().UTC()
		return cur, nil
	})
	if err != nil {
		return publictool.Result{Err: err}
	}
	data, err := json.Marshal(struct {
		Goal *Goal `json:"goal"`
	}{goal})
	return publictool.Result{Output: string(data), Err: err}
}

// Contributor supplies the current session goal state via ext.ContextContributor.
type Contributor struct {
	Store *Store
}

func (c Contributor) Name() string { return ExtensionName }

func (c Contributor) ContributeContext(ctx context.Context, req ext.ContextRequest) (ext.ContextContribution, error) {
	if c.Store == nil || req.SessionID == "" {
		return ext.ContextContribution{}, nil
	}
	ref, err := decodeReference(req.State[ExtensionName])
	if err != nil {
		return ext.ContextContribution{}, err
	}
	g, err := c.Store.Get(ctx, req.SessionID)
	if err != nil {
		return ext.ContextContribution{}, err
	}
	if ref.Owned && (!ref.belongsTo(req.SessionID, g) || g.Status == StatusPaused) {
		return ext.ContextContribution{}, ErrStaleGoal
	}
	if g == nil {
		return ext.ContextContribution{}, nil
	}
	var updates map[string]json.RawMessage
	if g.Status == StatusActive && (ref.ID == "" || ref.belongsTo(req.SessionID, g) && ref.Revision != g.Revision) {
		updates = referenceState(req.SessionID, g, ref.Owned)
	}
	var section strings.Builder
	if g.Status == StatusActive {
		fmt.Fprintf(&section, "Active goal: %s", g.Objective)
	} else {
		fmt.Fprintf(&section, "Goal status: %s (inactive, do not continue)\nObjective: %q", g.Status, g.Objective)
	}
	if g.TokenBudget != nil {
		fmt.Fprintf(&section, "\nToken budget: %d", *g.TokenBudget)
	}
	if g.TokensUsed == 0 && g.CachedTokens == 0 && !g.Estimated {
		section.WriteString("\nToken usage: unavailable")
	} else {
		fmt.Fprintf(&section, "\nToken usage: %d uncached, %d cached", g.TokensUsed, g.CachedTokens)
		if g.Estimated {
			section.WriteString(" (estimated)")
		}
	}
	if g.StopReason != "" {
		fmt.Fprintf(&section, "\nStop reason: %q", g.StopReason)
	}
	return ext.ContextContribution{RuntimeSection: section.String(), StateUpdates: updates}, nil
}

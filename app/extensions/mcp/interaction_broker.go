package mcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/afterlune/lune/app/internal/host/tool"
)

// ErrInteractionUnsupported indicates the session client does not support
// live MCP user interaction callbacks.
var ErrInteractionUnsupported = errors.New("session client cannot display MCP user interaction")

// Live-only extension event types emitted by InteractionBroker when an emitter
// is configured.
const (
	EventInteractionRequired  = "interaction_required"
	EventInteractionCancelled = "interaction_cancelled"
)

// InteractionRequest is a live-only, explicitly non-durable MCP elicitation
// request awaiting a human response. It is never persisted in core's recovery
// state or durable event log.
type InteractionRequest struct {
	ID         string          `json:"id"`
	SessionID  string          `json:"sessionId,omitempty"`
	AgentID    string          `json:"agentId"`
	ServerName string          `json:"serverName"`
	Request    json.RawMessage `json:"request"`
}

// InteractionEventFunc receives live-only notifications when an MCP user
// interaction is created or cancelled. Implementations must not persist raw
// request payloads without review.
type InteractionEventFunc func(ctx context.Context, sessionID, eventType string, payload json.RawMessage)

type interactionResult struct {
	response json.RawMessage
	err      error
}

type pendingInteraction struct {
	request  InteractionRequest
	response chan interactionResult
}

// InteractionBroker manages in-memory, live-only MCP user interactions scoped
// per session. It is explicitly excluded from core's durable recovery contract:
// pending requests are lost if the host process exits or Close is called.
type InteractionBroker struct {
	mu        sync.RWMutex
	available map[string]bool
	pending   map[string]pendingInteraction
	closed    bool
	emit      InteractionEventFunc
}

// NewInteractionBroker constructs a live-only MCP interaction broker. The
// optional emit callback receives live required/cancelled notifications.
func NewInteractionBroker(emit InteractionEventFunc) *InteractionBroker {
	return &InteractionBroker{
		available: make(map[string]bool),
		pending:   make(map[string]pendingInteraction),
		emit:      emit,
	}
}

// SetSessionAvailable marks whether the host client connected to sessionID can
// display and resolve live MCP user interactions.
func (b *InteractionBroker) SetSessionAvailable(sessionID string, available bool) {
	if b == nil || sessionID == "" {
		return
	}
	b.mu.Lock()
	if available {
		b.available[sessionID] = true
	} else {
		delete(b.available, sessionID)
	}
	b.mu.Unlock()
}

// Request blocks until the host resolves the interaction, ctx is canceled, or
// the broker closes. It fails fast with ErrInteractionUnsupported when the
// session client has not declared interactive support.
func (b *InteractionBroker) Request(ctx context.Context, agentID, serverName string, request json.RawMessage) (json.RawMessage, error) {
	if b == nil {
		return nil, ErrInteractionUnsupported
	}
	identity := tool.CallIdentityFromContext(ctx)
	b.mu.RLock()
	closed := b.closed
	available := b.available[identity.SessionID]
	b.mu.RUnlock()
	if closed {
		return nil, errors.New("MCP interaction broker is closed")
	}
	if !available {
		return nil, ErrInteractionUnsupported
	}
	id, err := newInteractionID()
	if err != nil {
		return nil, fmt.Errorf("create MCP user interaction ID: %w", err)
	}
	entry := pendingInteraction{
		request: InteractionRequest{
			ID:         id,
			SessionID:  identity.SessionID,
			AgentID:    agentID,
			ServerName: serverName,
			Request:    append(json.RawMessage(nil), request...),
		},
		response: make(chan interactionResult, 1),
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, errors.New("MCP interaction broker is closed")
	}
	b.pending[id] = entry
	b.mu.Unlock()

	if b.emit != nil {
		safe := entry.request
		safe.Request = json.RawMessage("null")
		if payload, err := json.Marshal(safe); err == nil {
			b.emit(ctx, identity.SessionID, EventInteractionRequired, payload)
		}
	}

	select {
	case result := <-entry.response:
		return result.response, result.err
	case <-ctx.Done():
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
		if b.emit != nil {
			if payload, err := json.Marshal(struct {
				ID        string `json:"id"`
				SessionID string `json:"sessionId,omitempty"`
				AgentID   string `json:"agentId,omitempty"`
			}{ID: id, SessionID: identity.SessionID, AgentID: agentID}); err == nil {
				b.emit(ctx, identity.SessionID, EventInteractionCancelled, payload)
			}
		}
		return nil, ctx.Err()
	}
}

// Pending returns a snapshot of live pending interactions for sessionID sorted
// by ID.
func (b *InteractionBroker) Pending(sessionID string) []InteractionRequest {
	if b == nil || sessionID == "" {
		return nil
	}
	b.mu.RLock()
	var out []InteractionRequest
	for _, entry := range b.pending {
		if entry.request.SessionID != sessionID {
			continue
		}
		copied := entry.request
		copied.Request = append(json.RawMessage(nil), entry.request.Request...)
		out = append(out, copied)
	}
	b.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}

// Resolve delivers a valid JSON response to a pending live interaction owned
// by sessionID.
func (b *InteractionBroker) Resolve(sessionID, id string, response json.RawMessage) error {
	if b == nil || sessionID == "" || id == "" {
		return errors.New("interaction broker, session id, and interaction id are required")
	}
	if len(response) == 0 || !json.Valid(response) {
		return errors.New("user interaction response must be valid JSON")
	}
	b.mu.Lock()
	entry, ok := b.pending[id]
	if ok && entry.request.SessionID == sessionID {
		delete(b.pending, id)
	} else {
		ok = false
	}
	b.mu.Unlock()
	if !ok {
		return fmt.Errorf("user interaction %q is no longer pending in this session", id)
	}
	entry.response <- interactionResult{response: append(json.RawMessage(nil), response...)}
	return nil
}

// Close rejects new requests and unblocks all pending waiters.
func (b *InteractionBroker) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	pending := b.pending
	b.pending = make(map[string]pendingInteraction)
	b.mu.Unlock()
	err := errors.New("MCP interaction broker is closing")
	for _, entry := range pending {
		select {
		case entry.response <- interactionResult{err: err}:
		default:
		}
	}
}

func newInteractionID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "mcp-int-" + hex.EncodeToString(raw[:]), nil
}

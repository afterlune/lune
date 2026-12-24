package core

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
)

type sessionEventHub struct {
	mu       sync.Mutex
	changed  chan struct{}
	live     map[uint64]eventSubscriber
	nextID   uint64
	closed   bool
	drainErr error
	draft    AnswerDraft
	text     strings.Builder
}

type eventSubscriber struct {
	channel chan Event
}

func newSessionEventHub() *sessionEventHub {
	return &sessionEventHub{changed: make(chan struct{}), live: make(map[uint64]eventSubscriber)}
}

func (h *sessionEventHub) subscribeLive() (<-chan Event, func()) {
	h.mu.Lock()
	h.nextID++
	id := h.nextID
	channel := make(chan Event, 64)
	h.live[id] = eventSubscriber{channel: channel}
	h.mu.Unlock()
	return channel, func() { h.mu.Lock(); delete(h.live, id); h.mu.Unlock() }
}

func (h *sessionEventHub) changeChannel() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.changed
}

func (h *sessionEventHub) notifyDurable() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	close(h.changed)
	h.changed = make(chan struct{})
	h.mu.Unlock()
}

// A drain error is transient host state, never a durable execution outcome.
func (h *sessionEventHub) setDrainError(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.drainErr = err
	if err != nil && !h.closed {
		close(h.changed)
		h.changed = make(chan struct{})
	}
}
func (h *sessionEventHub) drainError() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.drainErr
}

func (h *sessionEventHub) isClosed() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.closed }

func (h *sessionEventHub) close() {
	h.mu.Lock()
	if !h.closed {
		h.closed = true
		close(h.changed)
	}
	h.mu.Unlock()
}

func (h *sessionEventHub) publishLive(event Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	if stream := event.Stream; stream != nil && (event.AgentID == "" || event.AgentID == "lead") && (stream.Purpose == "" || stream.Purpose == "main") && stream.RequestID != "" && event.ExecutionID != "" {
		copy := *stream
		copy.StreamID = streamIdentity(event.ExecutionID, copy.RequestID, copy.RequestAttempt)
		if h.draft.ID != copy.StreamID {
			h.text.Reset()
			h.draft = AnswerDraft{ID: copy.StreamID, ExecutionID: event.ExecutionID, TaskID: event.TaskID}
		}
		if (copy.Type == "text_delta" || copy.Type == "") && copy.Delta != "" {
			h.draft.Sequence++
			copy.Sequence = h.draft.Sequence
			if !h.draft.Truncated && h.text.Len()+len(copy.Delta) <= model.MaxStreamBytes {
				h.text.WriteString(copy.Delta)
			} else {
				h.draft.Truncated = true
			}
		}
		event.Stream = &copy
	}
	for _, subscriber := range h.live {
		select {
		case subscriber.channel <- event:
		default: // Model deltas are best effort and must not stall execution.
		}
	}
}

func (c *Core) eventHub(sessionID string) *sessionEventHub {
	c.eventHubMu.Lock()
	defer c.eventHubMu.Unlock()
	if c.eventHubs == nil {
		c.eventHubs = make(map[string]*sessionEventHub)
	}
	hub := c.eventHubs[sessionID]
	if hub == nil {
		hub = newSessionEventHub()
		c.eventHubs[sessionID] = hub
	}
	return hub
}

func (c *Core) existingEventHub(sessionID string) *sessionEventHub {
	c.eventHubMu.Lock()
	defer c.eventHubMu.Unlock()
	return c.eventHubs[sessionID]
}

func (c *Core) removeEventHub(sessionID string, expected *sessionEventHub) *sessionEventHub {
	c.eventHubMu.Lock()
	defer c.eventHubMu.Unlock()
	hub := c.eventHubs[sessionID]
	if hub != nil && (expected == nil || hub == expected) {
		delete(c.eventHubs, sessionID)
		return hub
	}
	return nil
}

func (c *Core) notifyEventHub(sessionID string) {
	if hub := c.existingEventHub(sessionID); hub != nil {
		hub.notifyDurable()
	}
}

func (c *Core) publishLiveEvent(event Event) {
	c.eventHub(event.SessionID).publishLive(event)
}

func (c *Core) publishLiveAll(event Event) {
	c.eventHubMu.Lock()
	type target struct {
		sessionID string
		hub       *sessionEventHub
	}
	targets := make([]target, 0, len(c.eventHubs))
	for sid, hub := range c.eventHubs {
		targets = append(targets, target{sessionID: sid, hub: hub})
	}
	c.eventHubMu.Unlock()
	for _, t := range targets {
		ev := event
		ev.SessionID = t.sessionID
		t.hub.publishLive(ev)
	}
}

func (c *Core) emit(event Event) {
	c.emitWithContext(context.Background(), event)
}

func (c *Core) emitWithContext(ctx context.Context, event Event) {
	if ctx == nil {
		ctx = context.Background()
	}
	if event.SessionID == "" {
		return
	}
	if event.Kind == EventModelStream || event.Kind == EventToolDetails {
		c.publishLiveEvent(event)
		return
	}
	if event.Kind == EventToolSkipped || event.Kind == EventToolStarted || event.Kind == EventToolFinished {
		detail := event
		detail.Kind = EventToolDetails
		c.publishLiveEvent(detail)
	}
	encoded, err := json.Marshal(safeEventProjection(event))
	if err != nil {
		c.logger.Warn("encode runtime event", "error", err)
		return
	}
	if _, err := c.events.AppendRuntimeEvent(context.WithoutCancel(ctx), event.SessionID, encoded); err != nil {
		c.logger.Warn("persist runtime event", "error", err, "kind", event.Kind)
		return
	}
	c.notifyEventHub(event.SessionID)
}

func safeEventProjection(event Event) Event {
	safeErr := ""
	event.Cursor, event.OccurredAt, event.Err = 0, time.Time{}, safeErr
	event.Tool.Arguments = json.RawMessage("null")
	event.Tool.Details = nil
	if event.Approval != nil {
		copy := cloneApproval(*event.Approval)
		copy.Arguments = json.RawMessage("null")
		event.Approval = &copy
	}
	if event.Compaction != nil {
		copy := *event.Compaction
		copy.Err = ""
		event.Compaction = &copy
	}
	if event.ToolRecovery != nil {
		copy := *event.ToolRecovery
		copy.Arguments = json.RawMessage("null")
		event.ToolRecovery = &copy
	}
	event.Stream = nil
	return event
}

func mustMarshalEvent(event Event) json.RawMessage {
	encoded, _ := json.Marshal(safeEventProjection(event))
	return encoded
}

func cloneApproval(request ApprovalRequest) ApprovalRequest {
	request.Arguments = append(json.RawMessage(nil), request.Arguments...)
	if request.PathGrant != nil {
		grant := *request.PathGrant
		request.PathGrant = &grant
	}
	return request
}

// AnswerDraft is the live main reply through Sequence inclusive. A subscriber
// may discard duplicate frames or read View again after a sequence gap.
type AnswerDraft struct {
	Truncated   bool   `json:"truncated,omitempty"`
	ID          string `json:"id"`
	ExecutionID string `json:"executionId"`
	TaskID      string `json:"taskId"`
	Sequence    uint64 `json:"sequence"`
	Text        string `json:"text"`
}

func (h *sessionEventHub) answer(task TaskState) *AnswerDraft {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.draft.ExecutionID != task.ExecutionID || h.draft.TaskID != task.TaskID || h.draft.Sequence == 0 {
		return nil
	}
	draft := h.draft
	draft.Text = h.text.String()
	if draft.Truncated {
		draft.Text += "\n[Live preview truncated]\n"
	}
	return &draft
}
func (h *sessionEventHub) clearAnswer(executionID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.draft.ExecutionID == executionID {
		h.draft = AnswerDraft{}
		h.text.Reset()
	}
}

package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/storage"
)

// LatestRuntimeEventCursor returns the durable boundary for a live-only
// subscription without loading or decoding any earlier event.
func (r *SessionRuntime) LatestRuntimeEventCursor(ctx context.Context) (int64, error) {
	if r == nil || r.core == nil || ctx == nil {
		return 0, errors.New("session runtime and context are required")
	}
	return r.core.events.LatestRuntimeEventCursor(ctx, r.sessionID)
}

// RecentRuntimeEvents returns up to limit durable events for this session,
// oldest first, without subscribing to the live stream or scheduling queued work.
func (r *SessionRuntime) RecentRuntimeEvents(ctx context.Context, limit int) ([]Event, error) {
	if r == nil || r.core == nil || ctx == nil || limit <= 0 || limit > storage.MaxRuntimeEvents {
		return nil, fmt.Errorf("session runtime, context, and a limit from 1 to %d are required", storage.MaxRuntimeEvents)
	}
	return decodeEvents(r.core.events.RecentRuntimeEvents(ctx, r.sessionID, limit))
}

func decodeEvents(stored []storage.RuntimeEvent, err error) ([]Event, error) {
	if err != nil {
		return nil, err
	}
	events := make([]Event, 0, len(stored))
	for _, item := range stored {
		var event Event
		if err := json.Unmarshal(item.Payload, &event); err != nil {
			return nil, err
		}
		event.Cursor = item.Cursor
		event.OccurredAt = item.CreatedAt
		events = append(events, event)
	}
	return events, nil
}

// SubscribeEvents replays durable events after afterCursor, then follows new
// events. Model stream deltas are live-only and may be dropped if a consumer is slow.
func (r *SessionRuntime) SubscribeEvents(ctx context.Context, afterCursor int64) (<-chan Event, error) {
	return r.subscribeEvents(ctx, afterCursor, true, false)
}

// SubscribeEventsWithReplayComplete behaves like SubscribeEvents and emits one
// transient EventRuntimeReplayComplete after durable replay catches up. The marker
// is sent before events observed after that replay boundary and is never persisted.
func (r *SessionRuntime) SubscribeEventsWithReplayComplete(ctx context.Context, afterCursor int64) (<-chan Event, error) {
	return r.subscribeEvents(ctx, afterCursor, true, true)
}

func (r *SessionRuntime) subscribeEvents(ctx context.Context, afterCursor int64, schedule, includeReplayComplete bool) (<-chan Event, error) {
	if r == nil || r.core == nil || ctx == nil || afterCursor < 0 {
		return nil, errors.New("session runtime, context, and a non-negative event cursor are required")
	}
	if _, err := r.core.sessionHeader(ctx, r.sessionID); err != nil {
		return nil, err
	}
	hub := r.core.eventHub(r.sessionID)
	live, unsubscribe := hub.subscribeLive()
	if _, err := r.core.sessionHeader(ctx, r.sessionID); err != nil {
		unsubscribe()
		return nil, err
	}
	output := make(chan Event, 128)
	go func() {
		defer close(output)
		defer unsubscribe()
		cursor := afterCursor
		replayCompleteSent := !includeReplayComplete
		for {
			if hub.isClosed() {
				return
			}
			changed := hub.changeChannel()
			events, err := decodeEvents(r.core.events.RuntimeEventsAfter(ctx, r.sessionID, cursor, 200))
			if err != nil {
				select {
				case output <- Event{Kind: EventRuntimeStreamFailed, SessionID: r.sessionID, Err: err.Error()}:
				case <-ctx.Done():
				}
				return
			}
			for _, event := range events {
				select {
				case output <- event:
					cursor = event.Cursor
				case <-ctx.Done():
					return
				}
			}
			if len(events) == 200 {
				continue
			}
			if hub.isClosed() {
				return
			}
			if !replayCompleteSent {
				select {
				case output <- Event{Kind: EventRuntimeReplayComplete, SessionID: r.sessionID}:
					replayCompleteSent = true
				case <-ctx.Done():
					return
				}
			}
			select {
			case event := <-live:
				select {
				case output <- event:
				case <-ctx.Done():
					return
				}
			case <-changed:
			case <-ctx.Done():
				return
			}
		}
	}()
	if schedule {
		r.core.scheduleQueueDrain(r.sessionID)
	}
	return output, nil
}

package core

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

// EmitExtensionEvent publishes a namespaced extension event. When sessionID is
// empty it broadcasts live to all subscribers; otherwise it appends durably to
// the session event stream and wakes subscribers.
func (c *Core) EmitExtensionEvent(ctx context.Context, sessionID, extension, eventType string, payload json.RawMessage) error {
	if c == nil {
		return errors.New("core is unavailable")
	}
	event := Event{
		Kind:      EventExtension,
		SessionID: sessionID,
		Extension: &ExtensionEvent{
			Extension: extension,
			Type:      eventType,
			Payload:   payload,
		},
	}
	if sessionID == "" {
		c.publishLiveAll(event)
		return nil
	}
	_, err := c.events.AppendRuntimeEvent(ctx, sessionID, mustMarshalEvent(event))
	if err != nil {
		return err
	}
	c.notifyEventHub(sessionID)
	return nil
}

func (s *extensionSet) shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	var firstErr error
	for i := len(s.shutdownHooks) - 1; i >= 0; i-- {
		hook := s.shutdownHooks[i]
		if hook.Close == nil {
			continue
		}
		if err := hook.Close(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.shutdownHooks = nil
	return firstErr
}

func (s *extensionSet) notify(ctx context.Context, event ext.TurnLifecycleEvent) {
	if s == nil {
		return
	}
	for _, observer := range s.turnObservers {
		if observer != nil {
			observer.OnTurnEvent(ctx, event)
		}
	}
}

func (c *Core) notifyCommitted(ctx context.Context, queued storage.QueuedTurn, outcome runOutcome) {
	kind := ext.TurnFinished
	if outcome.Status == TaskPaused {
		kind = ext.TurnPaused
	}
	ctx = publictool.WithPermissionMode(context.WithoutCancel(ctx), outcome.permissionMode)
	ctx = publictool.WithNoInteractiveDecisions(ctx, outcome.noInteractive)
	c.extensions.notify(ctx, ext.TurnLifecycleEvent{
		Kind: kind, SessionID: queued.SessionID, ExecutionID: queued.ExecutionID, Status: string(outcome.Status),
	})
}

func (s *extensionSet) checkTurn(ctx context.Context, sessionID string, state map[string]json.RawMessage) error {
	for _, scope := range s.turnScopes {
		if raw, ok := state[scope.Key]; ok {
			if err := scope.Check(ctx, sessionID, raw); err != nil {
				return err
			}
		}
	}
	return nil
}

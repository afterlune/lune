package runtime

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/afterlune/lune/app/internal/host/ext"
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
	_, err := c.sessions.AppendRuntimeEvent(ctx, sessionID, mustMarshalEvent(event))
	if err != nil {
		return err
	}
	c.notifyEventHub(sessionID)
	return nil
}

func (c *Core) runShutdownHooks(ctx context.Context) error {
	var firstErr error
	for i := len(c.shutdownHooks) - 1; i >= 0; i-- {
		hook := c.shutdownHooks[i]
		if hook.Close == nil {
			continue
		}
		if err := hook.Close(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	c.shutdownHooks = nil
	return firstErr
}

func (c *Core) notifyTurnObservers(ctx context.Context, event ext.TurnLifecycleEvent) {
	for _, observer := range c.turnObservers {
		if observer != nil {
			observer.OnTurnEvent(ctx, event)
		}
	}
}

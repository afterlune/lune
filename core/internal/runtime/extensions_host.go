package runtime

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/afterlune/lune/core/ext"
)

type coreExtensionHost struct {
	core *Core
}

func (h coreExtensionHost) Workspace() string { return h.core.workspace }
func (h coreExtensionHost) StateDir() string  { return h.core.stateDir }

func (h coreExtensionHost) EmitExtensionEvent(ctx context.Context, sessionID, extension, eventType string, payload json.RawMessage) error {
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
		h.core.publishLiveAll(event)
		return nil
	}
	_, err := h.core.sessions.AppendRuntimeEvent(ctx, sessionID, mustMarshalEvent(event))
	if err != nil {
		return err
	}
	h.core.notifyEventHub(sessionID)
	return nil
}

func (c *Core) installExtensions(extensions []ext.Extension) error {
	host := coreExtensionHost{core: c}
	for _, extension := range extensions {
		if extension == nil {
			continue
		}
		if err := extension.Install(host); err != nil {
			c.closeInstalledExtensions(context.Background())
			return fmt.Errorf("install extension %q: %w", extension.Name(), err)
		}
		c.installedExtensions = append(c.installedExtensions, extension)
	}
	return nil
}

func (c *Core) closeInstalledExtensions(ctx context.Context) error {
	var firstErr error
	for i := len(c.installedExtensions) - 1; i >= 0; i-- {
		if err := c.installedExtensions[i].Close(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	c.installedExtensions = nil
	return firstErr
}

func (c *Core) notifyTurnObservers(ctx context.Context, event ext.TurnLifecycleEvent) {
	for _, observer := range c.turnObservers {
		if observer != nil {
			observer.OnTurnEvent(ctx, event)
		}
	}
}

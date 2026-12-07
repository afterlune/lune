package storage

import (
	"context"
	"encoding/json"
)

// EventSubscription delivers live transient payloads and durable wakeup
// notifications for one session across process boundaries.
type EventSubscription interface {
	Live() <-chan json.RawMessage
	Changed() <-chan struct{}
	Close() error
}

// EventBroker distributes transient stream events and durable event wakeups.
type EventBroker interface {
	PublishLive(ctx context.Context, sessionID string, payload json.RawMessage) error
	NotifyDurable(ctx context.Context, sessionID string) error
	Subscribe(ctx context.Context, sessionID string) (EventSubscription, error)
	Close() error
}

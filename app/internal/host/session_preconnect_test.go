package core

import (
	"context"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

type handshakeProvider struct {
	stubProtocolProvider
	received chan model.PromptCacheHint
}

func (p handshakeProvider) Preconnect(ctx context.Context, hint model.PromptCacheHint) {
	select {
	case p.received <- hint:
	case <-ctx.Done():
	}
}

func TestInteractiveSessionPreconnect(t *testing.T) {
	p := handshakeProvider{stubProtocolProvider{name: "host"}, make(chan model.PromptCacheHint, 1)}
	c := newProgrammaticCore(t, p)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := c.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	if _, err := rt.SubscribeEventsWithReplayComplete(ctx, 0); err != nil {
		t.Fatal(err)
	}
	select {
	case hint := <-p.received:
		want := agentloop.SessionAffinity(storage.SessionRunID(saved.ID), "lead")
		if hint != want || hint.ThreadID == "" || hint.Key == "" {
			t.Fatal("wrong connection affinity")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("catalog did not forward preconnect")
	}
}

package core

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

func TestIndependentInboxAdmissionAndCancellation(t *testing.T) {
	var m inboxes
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	leave, err := m.enter(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	other, err := m.enter(ctx, "b")
	if err != nil {
		t.Fatal("another session was blocked", err)
	}
	other()
	waiting, stop := context.WithTimeout(ctx, 10*time.Millisecond)
	defer stop()
	if _, err = m.enter(waiting, "a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("same session was not serialized: %v", err)
	}
	leave()
	leave, err = m.enter(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	leave()
	if len(m.active) != 0 {
		t.Fatal("inbox retained after last release")
	}
}

type blockedClaimStore struct {
	storage.TurnStore
	session string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockedClaimStore) ClaimNextQueuedTurn(ctx context.Context, id string) (storage.QueuedTurn, bool, error) {
	if id == s.session {
		s.once.Do(func() { close(s.entered); <-s.release })
	}
	return s.TurnStore.ClaimNextQueuedTurn(ctx, id)
}

func TestBlockedStorageClaimDoesNotBlockAnotherSession(t *testing.T) {
	c := newProgrammaticCore(t, &scriptedHostProvider{responses: []*publicmodel.ModelResponse{hostTextResponse("done")}})
	ctx := t.Context()
	session, err := c.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	blocked := &blockedClaimStore{TurnStore: c.queue.store, session: session.ID, entered: make(chan struct{}), release: make(chan struct{})}
	c.queue.store = blocked
	unblock := sync.OnceFunc(func() { close(blocked.release) })
	defer unblock()
	rt, err := c.OpenSessionRuntime(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	select {
	case <-blocked.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("claim did not begin")
	}
	complete := make(chan error, 1)
	go func() { _, err := c.CreateSession(ctx, json.RawMessage("null")); complete <- err }()
	select {
	case err := <-complete:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		unblock()
		<-complete
		t.Fatal("unrelated session blocked by claim")
	}
	unblock()
}

package core

import (
	"context"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

type blockedSession struct {
	storage.SessionData
	storage.LeaseGuard
	SessionResources
	id              string
	entered, resume chan struct{}
}

func (b *blockedSession) block(id string) {
	if id == b.id {
		close(b.entered)
		<-b.resume
	}
}
func (b *blockedSession) AcquireSession(ctx context.Context, id string) (storage.Lease, error) {
	b.block(id)
	return b.LeaseGuard.AcquireSession(ctx, id)
}
func (b *blockedSession) Header(ctx context.Context, id, w string) (*storage.Snapshot, error) {
	b.block(id)
	return b.SessionData.Header(ctx, id, w)
}
func (b *blockedSession) RequireIdle(ctx context.Context, id string) error { b.block(id); return nil }
func TestSessionIsolation(t *testing.T) {
	for _, kind := range []string{"lease", "storage", "extension"} {
		t.Run(kind, func(t *testing.T) {
			c := newProgrammaticCore(t, &scriptedHostProvider{})
			ctx := context.Background()
			a, err := c.CreateSession(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			b, err := c.CreateSession(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			x := &blockedSession{SessionData: c.sessions, LeaseGuard: c.leaseGuard, id: a.ID, entered: make(chan struct{}), resume: make(chan struct{})}
			switch kind {
			case "lease":
				c.leaseGuard = x
			case "storage":
				c.sessions = x
			case "extension":
				c.resources = []SessionResources{x}
			}
			done := make(chan error, 1)
			go func() { done <- c.DeleteSession(ctx, a.ID) }()
			select {
			case <-x.entered:
			case err := <-done:
				t.Fatalf("did not block %v", err)
			case <-time.After(3 * time.Second):
				t.Fatal("never entered")
			}
			other := make(chan error, 1)
			go func() {
				r, err := c.OpenSessionRuntimeReadOnly(ctx, b.ID)
				if err == nil {
					err = r.Close(ctx)
				}
				other <- err
			}()
			select {
			case err := <-other:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(time.Second):
				t.Error("blocked unrelated session")
			}
			close(x.resume)
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
	}
}

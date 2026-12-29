package tool

import (
	"context"
	"sync"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

type sessionPathGrantStoreKey struct{}

// SessionPathGrantStore is shared by every agent in one task. New approvals
// become visible immediately and are also persisted by the runtime.
type SessionPathGrantStore struct {
	mu     sync.RWMutex
	grants []publictool.PathGrant
}

func NewSessionPathGrantStore(grants []publictool.PathGrant) *SessionPathGrantStore {
	return &SessionPathGrantStore{grants: append([]publictool.PathGrant(nil), grants...)}
}

func (s *SessionPathGrantStore) Allows(request publictool.PathGrant) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return publictool.PathGrantAllows(s.grants, request)
}

func (s *SessionPathGrantStore) Add(grant publictool.PathGrant) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if publictool.PathGrantAllows(s.grants, grant) {
		return
	}
	// Replace a narrower grant when this grant subsumes it.
	kept := s.grants[:0]
	for _, existing := range s.grants {
		if grant.Covers(existing) {
			continue
		}
		kept = append(kept, existing)
	}
	s.grants = append(kept, grant)
}

func (s *SessionPathGrantStore) Snapshot() []publictool.PathGrant {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]publictool.PathGrant(nil), s.grants...)
}

func WithSessionPathGrantStore(ctx context.Context, store *SessionPathGrantStore) context.Context {
	if ctx == nil || store == nil {
		return ctx
	}
	return context.WithValue(ctx, sessionPathGrantStoreKey{}, store)
}

func SessionPathGrantStoreFromContext(ctx context.Context) *SessionPathGrantStore {
	if ctx == nil {
		return nil
	}
	store, _ := ctx.Value(sessionPathGrantStoreKey{}).(*SessionPathGrantStore)
	return store
}

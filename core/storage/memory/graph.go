// Package memory provides zero-dependency in-memory implementations of
// storage.SessionStore and storage.GraphStore for tests and embedded hosts.
package memory

import (
	"encoding/json"

	"github.com/afterlune/lune/core/storage"
	graphmemory "github.com/afterlune/luneGraph/checkpoint/memory"
)

// GraphStore wraps luneGraph's in-memory checkpoint store to satisfy storage.GraphStore.
type GraphStore struct {
	*graphmemory.Store[json.RawMessage]
}

var _ storage.GraphStore = (*GraphStore)(nil)

// NewGraphStore returns a new empty in-memory GraphStore.
func NewGraphStore() *GraphStore {
	store, err := graphmemory.New[json.RawMessage](func(state json.RawMessage) (json.RawMessage, error) {
		if state == nil {
			return nil, nil
		}
		return append(json.RawMessage(nil), state...), nil
	})
	if err != nil {
		panic(err)
	}
	return &GraphStore{Store: store}
}

// Close is a no-op for the in-memory store.
func (s *GraphStore) Close() error { return nil }

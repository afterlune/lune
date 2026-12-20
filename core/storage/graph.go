package storage

import (
	"encoding/json"
	"errors"

	graph "github.com/afterlune/luneGraph"
)

// ErrGraphUpgradeRequired reports a durable execution checkpoint written in a
// format that the current runtime cannot recover. Stored work must be finished
// or discarded with its matching runtime before this store can use it.
var ErrGraphUpgradeRequired = errors.New("execution checkpoints require the matching previous Lune version; finish or discard them before resuming")

// GraphStore persists luneGraph checkpoints with opaque JSON execution state
// so cluster backends need not depend on internal runtime state types.
type GraphStore interface {
	graph.Store[json.RawMessage]
	Close() error
}

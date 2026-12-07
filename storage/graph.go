package storage

import (
	"encoding/json"

	graph "github.com/afterlune/luneGraph"
)

// GraphStore persists luneGraph checkpoints with opaque JSON execution state
// so cluster backends need not depend on internal runtime state types.
type GraphStore interface {
	graph.Store[json.RawMessage]
	Close() error
}

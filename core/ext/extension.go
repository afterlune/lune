package ext

import (
	"context"
	"encoding/json"
)

// Extension is an optional lifecycle bundle mounted onto a Core instance.
type Extension interface {
	Name() string
	Install(host Host) error
	Close(ctx context.Context) error
}

// Host exposes the narrow runtime surface passed to Extension.Install.
type Host interface {
	Workspace() string
	StateDir() string
	EmitExtensionEvent(ctx context.Context, sessionID, extension, eventType string, payload json.RawMessage) error
}

// GraphBuilder is passed to GraphExtension.ConfigureGraph when compiling the
// underlying luneGraph workflow. Implementations type-assert to the graph
// builder exposed by the runtime without widening core/ext dependencies.
type GraphBuilder interface {
	Workflow() any
}

// GraphExtension augments the compiled luneGraph workflow (for example,
// mounting parallel branch nodes/joins via MountSubgraph or AddNode/AddJoin).
type GraphExtension interface {
	Name() string
	ConfigureGraph(builder GraphBuilder) error
}

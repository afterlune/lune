package ext

import "context"

// ShutdownHook is a named cleanup callback invoked in LIFO order when Core closes.
type ShutdownHook struct {
	Name  string
	Close func(ctx context.Context) error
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

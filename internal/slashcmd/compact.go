package slashcmd

import "context"

// CompactContext carries the local client's current role for manual /compact.
// Core defaults to the execution role when this optional hint is absent.
type CompactContext struct {
	context.Context
	Planning bool
}

func (c CompactContext) PlanningCompaction() bool { return c.Planning }

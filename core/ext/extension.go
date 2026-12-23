package ext

import "context"

// ShutdownHook is a named cleanup callback invoked in LIFO order when Core closes.
type ShutdownHook struct {
	Name  string
	Close func(ctx context.Context) error
}

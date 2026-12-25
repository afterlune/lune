package ext

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ShutdownHook is a named cleanup callback invoked in LIFO order when Core closes.
type ShutdownHook struct {
	Name  string
	Close func(ctx context.Context) error
}

func ValidateShutdownHooks(hooks []ShutdownHook) error {
	seen := make(map[string]bool, len(hooks))
	for _, h := range hooks {
		if h.Name == "" || h.Name != strings.TrimSpace(h.Name) || seen[h.Name] || h.Close == nil {
			return fmt.Errorf("invalid or duplicate shutdown hook %q", h.Name)
		}
		seen[h.Name] = true
	}
	return nil
}

// CloseHooks releases acquired resources in reverse construction order.
// Always visit the entire stack, even if a later resource failed to close.
func CloseHooks(ctx context.Context, hooks []ShutdownHook) error {
	var result error
	for i := len(hooks) - 1; i >= 0; i-- {
		if err := closeHook(ctx, hooks[i]); err != nil {
			result = errors.Join(result, fmt.Errorf("close %s: %w", hooks[i].Name, err))
		}
	}
	return result
}

func closeHook(ctx context.Context, h ShutdownHook) (err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("shutdown hook panicked")
		}
	}()
	return h.Close(ctx)
}

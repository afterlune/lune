package modeltransport

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
)

type progressKey struct{}

var errStalled = errors.New("model response stalled")

// WatchStream replaces the default HTTP wall clock only while the model
// adapter is emitting progress. A caller's deadline always wins.
func WatchStream(parent context.Context, send func(context.Context, func(model.ModelStreamEvent) error) (*model.ModelResponse, error), emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	ctx, cancel := context.WithCancelCause(context.WithValue(parent, progressKey{}, true))
	var mu sync.Mutex
	deadline := time.Now().Add(requestTimeout)
	var timer *time.Timer
	mu.Lock()
	timer = time.AfterFunc(requestTimeout, func() {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		if left := time.Until(deadline); left > 0 {
			timer.Reset(left)
			return
		}
		cancel(errStalled)
	})
	mu.Unlock()
	defer func() { mu.Lock(); cancel(nil); timer.Stop(); mu.Unlock() }()
	response, err := send(ctx, func(event model.ModelStreamEvent) error {
		if event.Delta != "" || event.ToolCall != nil || event.Type == model.ModelStreamGenerationStarted {
			mu.Lock()
			deadline = time.Now().Add(3 * time.Minute)
			mu.Unlock()
		}
		return emit(event)
	})
	if err != nil && errors.Is(context.Cause(ctx), errStalled) {
		return response, &model.RequestError{Category: model.ErrorTimeout, Code: "stream_stalled", Cause: context.DeadlineExceeded}
	}
	return response, err
}

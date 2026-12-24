package agentloop

import (
	"context"
	"errors"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
)

func TestProtocolFailureRemainsTerminalAfterStreamingStarts(t *testing.T) {
	for _, started := range []bool{false, true} {
		a, waits := retryTestAgent()
		r := &retryRequester{
			failures: 2,
			err:      &model.RequestError{Category: model.ErrorProtocol, Code: "invalid_json"},
			stream:   started,
		}
		_, err := a.sendModel(context.Background(), State{}, r, model.ModelRequest{}, func(model.ModelStreamEvent) error { return nil })
		var requestErr *model.RequestError
		if !errors.As(err, &requestErr) || requestErr.Category != model.ErrorProtocol || r.calls != 1 || len(*waits) != 0 {
			t.Fatalf("started=%t error=%v calls=%d waits=%v", started, err, r.calls, *waits)
		}
	}
}

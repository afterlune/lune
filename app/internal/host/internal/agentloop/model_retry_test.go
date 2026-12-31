package agentloop

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
)

type retryRequester struct {
	calls    int
	failures int
	err      error
	stream   bool
}

func (r *retryRequester) CreateResponse(context.Context, model.ModelRequest) (*model.ModelResponse, error) {
	r.calls++
	if r.calls <= r.failures {
		return nil, r.err
	}
	return &model.ModelResponse{Status: "completed"}, nil
}

func (r *retryRequester) StreamResponse(ctx context.Context, request model.ModelRequest, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	if r.stream {
		if err := emit(model.ModelStreamEvent{Type: model.ModelStreamToolStarted}); err != nil {
			return nil, err
		}
	}
	return r.CreateResponse(ctx, request)
}

func retryTestAgent() (*Agent, *[]time.Duration) {
	now := time.Now()
	delays := []time.Duration{}
	return &Agent{options: AgentOptions{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), retry: &retryTiming{
		now: func() time.Time { return now }, jitter: func() time.Duration { return 0 },
		wait: func(_ context.Context, delay time.Duration) error {
			delays = append(delays, delay)
			now = now.Add(delay)
			return nil
		},
	}}}, &delays
}

func TestModelRetryPolicy(t *testing.T) {
	for _, test := range []struct {
		name                           string
		max, failures, attempts, waits int
		err                            error
		paused                         bool
	}{
		{"default success", 0, 2, 3, 2, &model.RequestError{Category: model.ErrorUnavailable}, false},
		{"exhausted", 0, 9, 3, 2, &model.RequestError{Category: model.ErrorNetwork}, true},
		{"disabled", 1, 9, 1, 0, &model.RequestError{Category: model.ErrorTimeout}, true},
		{"quota", 0, 9, 1, 0, &model.RequestError{Category: model.ErrorQuota}, false},
		{"unknown", 0, 9, 1, 0, errors.New("unclassified failure"), false},
		{"long retry after", 0, 9, 1, 0, &model.RequestError{Category: model.ErrorRateLimit, RetryAfter: time.Minute}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, waits := retryTestAgent()
			r := &retryRequester{failures: test.failures, err: test.err}
			response, err := a.sendModel(context.Background(), State{Execution: ExecutionOptions{ModelMaxAttempts: test.max}}, r, model.ModelRequest{}, nil)
			var paused *attemptFailure
			if errors.As(err, &paused) != test.paused || r.calls != test.attempts || len(*waits) != test.waits {
				t.Fatalf("response=%v error=%v calls=%d waits=%v", response, err, r.calls, *waits)
			}
			if test.name == "default success" && ((*waits)[0] != time.Second || (*waits)[1] != 2*time.Second) {
				t.Fatalf("backoff=%v", *waits)
			}
			if paused != nil && paused.failure.Attempts != test.attempts {
				t.Fatalf("failure=%+v", paused.failure)
			}
		})
	}
}

func TestModelRetryDeadlineAndCancellation(t *testing.T) {
	a, waits := retryTestAgent()
	r := &retryRequester{failures: 10, err: &model.RequestError{Category: model.ErrorRateLimit}}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := a.sendModel(ctx, State{}, r, model.ModelRequest{}, nil)
	var failure *attemptFailure
	if !errors.As(err, &failure) || r.calls != 1 || len(*waits) != 0 {
		t.Fatalf("error=%v calls=%d waits=%v", err, r.calls, *waits)
	}
	ctx, cancelWait := context.WithCancel(context.Background())
	a.options.retry.wait = func(ctx context.Context, _ time.Duration) error { cancelWait(); return ctx.Err() }
	r.calls = 0
	_, err = a.sendModel(ctx, State{}, r, model.ModelRequest{}, nil)
	if !errors.Is(err, context.Canceled) || r.calls != 1 {
		t.Fatalf("error=%v calls=%d", err, r.calls)
	}
}

func TestModelRetryStreamingBoundary(t *testing.T) {
	for _, started := range []bool{false, true} {
		a, _ := retryTestAgent()
		r := &retryRequester{failures: 2, err: &model.RequestError{Category: model.ErrorNetwork}, stream: started}
		_, err := a.sendModel(context.Background(), State{}, r, model.ModelRequest{}, func(model.ModelStreamEvent) error { return nil })
		if !started && (err != nil || r.calls != 3) {
			t.Fatalf("before stream: error=%v calls=%d", err, r.calls)
		}
		var failure *attemptFailure
		if started && (!errors.As(err, &failure) || r.calls != 1 || !failure.failure.StreamStarted) {
			t.Fatalf("after stream: error=%v calls=%d", err, r.calls)
		}
	}
}

func TestModelRetryAfterMinimumAndBackoffCap(t *testing.T) {
	a, waits := retryTestAgent()
	r := &retryRequester{failures: 10, err: &model.RequestError{Category: model.ErrorRateLimit, RetryAfter: 3 * time.Second}}
	_, _ = a.sendModel(context.Background(), State{Execution: ExecutionOptions{ModelMaxAttempts: 6}}, r, model.ModelRequest{}, nil)
	want := []time.Duration{3 * time.Second, 3 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second}
	for i, delay := range *waits {
		if delay != want[i] {
			t.Fatalf("backoff=%v", *waits)
		}
	}
}

func TestModelRetryCompactionUsesSharedPolicy(t *testing.T) {
	a, _ := retryTestAgent()
	r := &retryRequester{failures: 9, err: &model.RequestError{Category: model.ErrorUnavailable}}
	a.requester = r
	_, err := a.summarizeHistoryPrefix(context.Background(), model.ModelRequest{}, nil, false, State{})
	var failure *attemptFailure
	if !errors.As(err, &failure) || r.calls != 3 {
		t.Fatalf("automatic compaction calls=%d error=%v", r.calls, err)
	}
	r.calls = 0
	a.options.Execution.ModelMaxAttempts = 1
	_, err = a.RetryResponse(context.Background(), r, model.ModelRequest{})
	if !errors.As(err, &failure) || r.calls != 1 {
		t.Fatalf("manual compaction calls=%d error=%v", r.calls, err)
	}
}

func TestDurableRetryLimits(t *testing.T) {
	for _, tc := range []struct {
		mode            string
		unsent          bool
		prior, attempts int
		automatic       bool
	}{
		{"safe", false, 0, 1, false}, {"auto", false, 0, 3, false}, {"auto", false, 2, 1, false},
		{"safe", true, 0, 3, true}, {"auto", true, 8, 1, true}, {"persistent", false, 8, 1, true}, {"off", false, 0, 3, false},
	} {
		a, _ := retryTestAgent()
		r := &retryRequester{failures: 9, err: &model.RequestError{Category: model.ErrorTimeout, Unsent: tc.unsent}}
		s := State{Execution: ExecutionOptions{Recovery: tc.mode}, RetryAttempts: tc.prior}
		if !tc.unsent {
			s.RetryUncertain = tc.prior
		}
		_, err := a.sendModel(t.Context(), s, r, model.ModelRequest{}, nil)
		var failure *attemptFailure
		if !errors.As(err, &failure) || failure.failure.Automatic != tc.automatic || r.calls != tc.attempts {
			t.Errorf("%+v calls=%d failure=%+v", tc, r.calls, failure)
		}
	}
}

func TestDayOfflineKeepsWaiting(t *testing.T) {
	a, _ := retryTestAgent()
	now := time.Now()
	a.options.retry.now = func() time.Time { return now }
	r := &retryRequester{failures: 1000, err: &model.RequestError{Category: model.ErrorNetwork, Unsent: true}}
	s := State{Execution: ExecutionOptions{Recovery: "auto"}, RetryAttempts: 3}
	for end := now.Add(24 * time.Hour); now.Before(end); {
		_, err := a.sendModel(t.Context(), s, r, model.ModelRequest{}, nil)
		var failure *attemptFailure
		if !errors.As(err, &failure) || !failure.failure.Automatic || failure.failure.Uncertain != 0 {
			t.Fatal("unexpected pause", err)
		}
		next := failure.failure.RetryNotBefore
		if delta := next.Sub(now); delta < 5*time.Second || delta > 5*time.Minute {
			t.Fatal("invalid backoff", delta)
		}
		now = next
		s.RetryAttempts = failure.failure.Attempts
	}
	r.failures = 0
	if _, err := a.sendModel(t.Context(), s, r, model.ModelRequest{}, nil); err != nil {
		t.Fatal(err)
	}
}

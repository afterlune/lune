package core

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/modelruntime"
	"github.com/afterlune/lune/app/internal/host/model"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type scriptedTimingRequester struct {
	clock  *fakeClock
	stream func(ctx context.Context, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error)
	create func(ctx context.Context) (*model.ModelResponse, error)
}

func (s *scriptedTimingRequester) CreateResponse(ctx context.Context, _ model.ModelRequest) (*model.ModelResponse, error) {
	return s.create(ctx)
}

func (s *scriptedTimingRequester) StreamResponse(ctx context.Context, _ model.ModelRequest, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	return s.stream(ctx, emit)
}

func TestUsageTrackingRequesterMeasuresRequestDuration(t *testing.T) {
	t.Run("streaming text includes full request duration", func(t *testing.T) {
		clock := &fakeClock{now: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
		inner := &scriptedTimingRequester{
			clock: clock,
			stream: func(_ context.Context, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
				// 5s prompt / hidden reasoning before first visible token
				clock.Advance(5 * time.Second)
				if err := emit(model.ModelStreamEvent{Type: model.ModelStreamTextDelta, Delta: "Hello"}); err != nil {
					return nil, err
				}
				// 400ms visible decode duration
				clock.Advance(400 * time.Millisecond)
				if err := emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted}); err != nil {
					return nil, err
				}
				return &model.ModelResponse{
					Status: "completed",
					Usage:  model.ResponseUsage{InputTokens: 20, OutputTokens: 100, TotalTokens: 120},
				}, nil
			},
		}
		req := NewUsageTrackingRequester(inner, "lead", "p", "prov", "m")
		req.now = clock.Now

		var gotTiming modelruntime.UsageTiming
		req.SetContextAgentUsageObserver(func(ctx context.Context, _ model.ResponseUsage, _, _, _, _ string, _ int64) {
			gotTiming = modelruntime.UsageTimingFromContext(ctx)
			clock.Advance(10 * time.Second)
		})

		_, err := req.StreamResponse(context.Background(), model.ModelRequest{Model: "m"}, func(model.ModelStreamEvent) error { return nil })
		if err != nil {
			t.Fatalf("StreamResponse: %v", err)
		}
		if gotTiming.RequestDuration != 5400*time.Millisecond {
			t.Fatalf("RequestDuration = %v, want 5.4s", gotTiming.RequestDuration)
		}
	})

	t.Run("streaming tool calls include pre-buffer overhead", func(t *testing.T) {
		clock := &fakeClock{now: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
		inner := &scriptedTimingRequester{
			clock: clock,
			stream: func(_ context.Context, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
				// 3s hidden reasoning / tool template buffering before tool_started
				clock.Advance(3 * time.Second)
				if err := emit(model.ModelStreamEvent{Type: model.ModelStreamToolStarted}); err != nil {
					return nil, err
				}
				clock.Advance(500 * time.Millisecond)
				if err := emit(model.ModelStreamEvent{Type: model.ModelStreamToolDelta, Delta: `{"path":"a.go"}`}); err != nil {
					return nil, err
				}
				return &model.ModelResponse{
					Status: "completed",
					Usage:  model.ResponseUsage{InputTokens: 10, OutputTokens: 40, TotalTokens: 50},
				}, nil
			},
		}
		req := NewUsageTrackingRequester(inner, "lead/worker", "p", "prov", "m")
		req.now = clock.Now

		var gotTiming modelruntime.UsageTiming
		req.SetContextAgentUsageObserver(func(ctx context.Context, _ model.ResponseUsage, _, _, _, _ string, _ int64) {
			gotTiming = modelruntime.UsageTimingFromContext(ctx)
		})

		_, err := req.StreamResponse(context.Background(), model.ModelRequest{Model: "m"}, func(model.ModelStreamEvent) error { return nil })
		if err != nil {
			t.Fatalf("StreamResponse: %v", err)
		}
		if gotTiming.RequestDuration != 3500*time.Millisecond {
			t.Fatalf("RequestDuration = %v, want 3.5s", gotTiming.RequestDuration)
		}
	})

	t.Run("non-streaming uses full request duration", func(t *testing.T) {
		clock := &fakeClock{now: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
		inner := &scriptedTimingRequester{
			clock: clock,
			create: func(context.Context) (*model.ModelResponse, error) {
				clock.Advance(800 * time.Millisecond)
				return &model.ModelResponse{
					Status: "completed",
					Usage:  model.ResponseUsage{InputTokens: 10, OutputTokens: 50, TotalTokens: 60},
				}, nil
			},
		}
		req := NewUsageTrackingRequester(inner, "lead", "p", "prov", "m")
		req.now = clock.Now

		var gotTiming modelruntime.UsageTiming
		req.SetContextAgentUsageObserver(func(ctx context.Context, _ model.ResponseUsage, _, _, _, _ string, _ int64) {
			gotTiming = modelruntime.UsageTimingFromContext(ctx)
		})

		_, err := req.CreateResponse(context.Background(), model.ModelRequest{Model: "m"})
		if err != nil {
			t.Fatalf("CreateResponse: %v", err)
		}
		if gotTiming.RequestDuration != 800*time.Millisecond {
			t.Fatalf("RequestDuration = %v, want 800ms", gotTiming.RequestDuration)
		}
	})
}

package core

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/modelruntime"
	"github.com/afterlune/lune/app/internal/host/model"
)

func TestGenerationTiming(t *testing.T) {
	start := time.Unix(100, 0)
	clock := &fakeClock{now: start}
	var got modelruntime.UsageTiming
	inner := &scriptedTimingRequester{stream: func(ctx context.Context, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
		emit(model.ModelStreamEvent{Type: model.ModelStreamTextDelta})
		clock.Advance(2 * time.Second)
		emit(model.ModelStreamEvent{Type: model.ModelStreamTextDelta, Delta: "A"})
		clock.Advance(4 * time.Second)
		emit(model.ModelStreamEvent{Type: model.ModelStreamTextDelta, Delta: strings.Repeat("a", 80)})
		clock.Advance(time.Second)
		emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted})
		response := &model.ModelResponse{Usage: model.ResponseUsage{OutputTokens: 1301}}
		response.Usage.OutputTokensDetails.ReasoningTokens = 100
		return response, nil
	}}
	req := NewUsageTrackingRequester(inner, "lead", "p", "provider", "m")
	req.now = clock.Now
	req.SetContextAgentUsageObserver(func(ctx context.Context, _ model.ResponseUsage, _, _, _, _ string, _ int64) {
		got = modelruntime.UsageTimingFromContext(ctx)
	})
	if _, err := req.StreamResponse(context.Background(), model.ModelRequest{}, func(model.ModelStreamEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if !got.HasFirstOutput || got.TimeToFirstToken != 2*time.Second || got.GenerationDuration != 5*time.Second || got.RequestDuration != 7*time.Second || got.GenerationTokens != 1201 {
		t.Fatalf("%+v", got)
	}
}

func TestGenerationSampleQuality(t *testing.T) {
	start := time.Unix(100, 0)
	response := &model.ModelResponse{Usage: model.ResponseUsage{OutputTokens: 300}}
	response.Usage.OutputTokensDetails.ReasoningTokens = 200
	text := model.ModelStreamEvent{Type: model.ModelStreamTextDelta, Delta: "hello"}
	tool := model.ModelStreamEvent{Type: model.ModelStreamToolDelta, Delta: "{}"}
	reason := model.ModelStreamEvent{Type: model.ModelStreamReasoningDelta, Delta: "why"}
	for _, tc := range []struct {
		name        string
		first, last model.ModelStreamEvent
		span        time.Duration
		want        float64
	}{
		{"hidden", text, text, time.Second, 100},
		{"visible", reason, text, time.Second, 300},
		{"mixed", text, tool, time.Second, 100},
		{"tools", tool, tool, time.Second, 100},
		{"marked", model.ModelStreamEvent{Type: model.ModelStreamGenerationStarted}, tool, time.Second, 300},
		{"short", text, text, 50 * time.Millisecond, 0},
		{"single", text, text, 0, 0},
		{"buffered", model.ModelStreamEvent{Type: model.ModelStreamTextDelta, Delta: strings.Repeat("a", 65)}, text, time.Second, 100},
	} {
		var m generationMeter
		m.observe(start, model.ModelStreamEvent{Raw: []byte("{}"), Delta: "summary"})
		m.observe(start.Add(time.Second), tc.first)
		m.observe(start.Add(time.Second+tc.span), tc.last)
		got := m.timing(start, start.Add(time.Second+tc.span), response)
		if got.TimeToFirstToken != time.Second || got.GenerationTokens != tc.want {
			t.Errorf("%s: %+v", tc.name, got)
		}
		if m.timing(start, start.Add(3*time.Second), nil).GenerationTokens != 0 {
			t.Fatal("missing usage")
		}
	}
}

func TestGenerationBoundaries(t *testing.T) {
	start := time.Unix(10, 0)
	var meter generationMeter
	meter.observe(start, model.ModelStreamEvent{Type: model.ModelStreamGenerationStarted})
	for _, tc := range []struct {
		tokens, ms int64
		valid      bool
	}{
		{0, 1000, false}, {13, 1033, true}, {36, 298, true}, {99, 1000, true}, {100, 99, false}, {100, 100, true}, {1000, 100, true}, {1001, 100, false},
	} {
		response := &model.ModelResponse{Usage: model.ResponseUsage{OutputTokens: tc.tokens}}
		got := meter.timing(start, start.Add(time.Duration(tc.ms)*time.Millisecond), response)
		if (got.GenerationTokens > 0) != tc.valid {
			t.Errorf("%+v: %+v", tc, got)
		}
	}
}

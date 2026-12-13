package agentruntime

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/core/internal/model"
)

func TestEstimateDeltaTokens(t *testing.T) {
	if got := estimateDeltaTokens(""); got != 0 {
		t.Fatalf("expected 0 tokens for empty, got %v", got)
	}

	// ASCII English: "Hello world" (11 chars * 0.25 = 2.75)
	if got := estimateDeltaTokens("Hello world"); got < 2.5 || got > 3.0 {
		t.Fatalf("expected ~2.75 tokens for 'Hello world', got %v", got)
	}

	// Chinese: "你好世界" (4 chars * 0.85 = 3.4)
	if got := estimateDeltaTokens("你好世界"); got < 3.0 || got > 4.0 {
		t.Fatalf("expected ~3.4 tokens for '你好世界', got %v", got)
	}

	// Chunk-splitting invariance: splitting 1 rune per SSE chunk must equal whole string.
	sample := "你好Hello，世界!"
	var chunked float64
	for _, r := range sample {
		chunked += estimateDeltaTokens(string(r))
	}
	whole := estimateDeltaTokens(sample)
	if diff := chunked - whole; diff < -1e-9 || diff > 1e-9 {
		t.Fatalf("chunked estimate %v != whole %v", chunked, whole)
	}
}

func TestGenerationTiming(t *testing.T) {
	start := time.Unix(100, 0)
	clock := &fakeClock{now: start}
	var got model.UsageTiming
	inner := &scriptedTimingRequester{stream: func(ctx context.Context, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
		emit(model.ModelStreamEvent{Type: model.ModelStreamToolStarted, Delta: "unused"})
		clock.Advance(2 * time.Second)
		emit(model.ModelStreamEvent{Type: model.ModelStreamTextDelta, Delta: "A"})
		clock.Advance(4 * time.Second)
		emit(model.ModelStreamEvent{Type: model.ModelStreamToolDelta, Delta: strings.Repeat("a", 80)})
		clock.Advance(time.Second)
		emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted})
		response := &model.ModelResponse{Usage: model.ResponseUsage{OutputTokens: 1301}}
		response.Usage.OutputTokensDetails.ReasoningTokens = 100
		return response, nil
	}}
	req := NewUsageTrackingRequester(inner, "lead", "p", "provider", "m")
	req.now = clock.Now
	req.SetContextAgentUsageObserver(func(ctx context.Context, _ model.ResponseUsage, _, _, _, _ string, _ int64) {
		got = model.UsageTimingFromContext(ctx)
	})
	if _, err := req.StreamResponse(context.Background(), model.ModelRequest{}, func(model.ModelStreamEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if !got.HasFirstOutput || got.TimeToFirstToken != 2*time.Second || got.GenerationDuration != 4*time.Second || got.RequestDuration != 7*time.Second || got.GenerationTokens != 1200 {
		t.Fatalf("%+v", got)
	}
}

func TestGenerationWindowAndBoundaries(t *testing.T) {
	var m generationMeter
	start := time.Unix(100, 0)
	delta := model.ModelStreamEvent{Type: model.ModelStreamReasoningDelta, Delta: strings.Repeat("a", 40)}
	if m.observe(start, delta) != 0 || m.timing(start, start.Add(time.Second), nil).GenerationTokens != 0 {
		t.Fatal("single chunk has no rate")
	}
	if m.observe(start.Add(100*time.Millisecond), delta) != 0 {
		t.Fatal("short burst")
	}
	if rate := m.observe(start.Add(500*time.Millisecond), delta); rate != 40 {
		t.Fatalf("rate=%v", rate)
	}
	if rate := m.observe(start.Add(3*time.Second), delta); rate != 0 {
		t.Fatalf("stale rate=%v", rate)
	}
	if got := m.timing(start, start.Add(3*time.Second), nil); !got.Estimated || got.GenerationTokens != 30 {
		t.Fatalf("estimate %+v", got)
	}
	resp := &model.ModelResponse{Usage: model.ResponseUsage{OutputTokens: 80}}
	resp.Usage.OutputTokensDetails.ReasoningTokens = 80
	if got := m.timing(start, start.Add(3*time.Second), resp); !got.Estimated || got.GenerationTokens != 60 {
		t.Fatalf("first block correction %+v", got)
	}
}

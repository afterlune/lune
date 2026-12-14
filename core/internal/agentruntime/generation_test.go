package agentruntime

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/core/internal/model"
)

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
	if !got.HasFirstOutput || got.TimeToFirstToken != 2*time.Second || got.GenerationDuration != 5*time.Second || got.RequestDuration != 7*time.Second || got.GenerationTokens != 1301 {
		t.Fatalf("%+v", got)
	}
}

func TestSettlementIgnoresChunking(t *testing.T) {
	start := time.Unix(100, 0)
	resp := &model.ModelResponse{Usage: model.ResponseUsage{OutputTokens: 2700}}
	for _, chunks := range []int{1, 10, 2700} {
		var m generationMeter
		for i := 0; i < chunks; i++ {
			m.observe(start.Add(time.Duration(i)*10*time.Second/time.Duration(chunks)), model.ModelStreamEvent{Type: model.ModelStreamReasoningDelta, Delta: strings.Repeat("中", 2700/chunks)})
		}
		end := start.Add(10 * time.Second)
		got := m.timing(start, end, resp)
		if got.GenerationTokens/got.GenerationDuration.Seconds() != 270 || got.Estimated {
			t.Fatal(got)
		}
		if m.timing(start, end, nil).GenerationTokens != 0 || m.timing(start, start, resp).GenerationTokens != 0 {
			t.Fatal("invalid sample counted")
		}
	}
}

func TestToolNameStartsShortGeneration(t *testing.T) {
	var m generationMeter
	start := time.Unix(100, 0)
	m.observe(start, model.ModelStreamEvent{Type: model.ModelStreamToolStarted, ToolCall: &model.OutputFunctionCall{Name: "read_file"}})
	got := m.timing(start, start.Add(20*time.Millisecond), &model.ModelResponse{Usage: model.ResponseUsage{OutputTokens: 5}})
	if got.GenerationTokens != 5 || got.GenerationDuration != 20*time.Millisecond {
		t.Fatal(got)
	}
}

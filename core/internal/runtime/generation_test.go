package runtime

import (
	"context"
	"testing"
)

func TestGenerationMetricsRecoverAndIsolateAttempts(t *testing.T) {
	ctx := context.Background()
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), &scriptedHostProvider{})
	c, err := newRuntimeTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	ttft := int64(2000)
	record := UsageRecord{ExecutionID: "work", RequestID: "r1", RequestAttempt: 1, AgentID: "lead", Purpose: UsagePurposeMain,
		Usage: Usage{OutputTokens: 1200}, Timing: RequestTiming{RequestDurationMs: 6000, TTFTMs: &ttft, GenerationDurationMs: 4000, GenerationTokens: 1200}}
	save := func(r UsageRecord) GenerationMetrics {
		t.Helper()
		s, err := c.saveUsage(ctx, saved.ID, r)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	first := save(record)
	if first.GenerationTPS != 300 || first.ThroughputTPS != 200 || first.AverageTTFTMs != 2000 {
		t.Fatalf("rates: %+v", first)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
	c, err = newRuntimeTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if duplicate := save(record); duplicate != first {
		t.Fatalf("duplicate counted: %+v", duplicate)
	}
	worker := record
	worker.AgentID = "lead/sub"
	worker.Purpose = UsagePurposeTeam
	if got := save(worker); got.Requests != 1 {
		t.Fatalf("worker: %+v", got)
	}
	aux := record
	aux.RequestID = "internal"
	aux.Purpose = UsagePurposeCompaction
	if got := save(aux); got.Requests != 0 {
		t.Fatalf("auxiliary call: %+v", got)
	}
	record.RequestAttempt++
	record.Usage.OutputTokens = 50
	record.Timing = RequestTiming{RequestDurationMs: 500, GenerationDurationMs: 500, GenerationTokens: 50, TTFTMs: new(int64)}
	got := save(record)
	if got.Requests != 2 || got.TTFTSamples != 2 || got.GenerationTPS != 1250.0/4.5 || got.ThroughputTPS != 1250.0/6.5 || got.Estimated {
		t.Fatalf("resume: %+v", got)
	}
	record.ExecutionID = "next"
	record.Timing = RequestTiming{RequestDurationMs: 500}
	if got := save(record); got.GenerationTPS != 1250.0/4.5 || got.ThroughputTPS != 1300.0/7 || got.Requests != 3 || got.TTFTSamples != 2 {
		t.Fatalf("non-streaming: %+v", got)
	}
}

func TestGenerationAcrossExecutionsDropsLegacyEstimate(t *testing.T) {
	s := GenerationMetrics{GenerationTokens: 600, GenerationDurationMs: 1000, Estimated: true}
	record := UsageRecord{ExecutionID: "one", Usage: Usage{OutputTokens: 2700}, Timing: RequestTiming{TTFTMs: new(int64), GenerationDurationMs: 10000}}
	s.add(record)
	if s.GenerationTPS != 270 || s.Estimated || s.Version != 1 {
		t.Fatal(s)
	}
	record.ExecutionID = "two"
	record.Usage.OutputTokens = 50
	record.Timing.GenerationDurationMs = 1000
	s.add(record)
	if s.GenerationTPS != 250 || s.Requests != 2 {
		t.Fatal(s)
	}
}

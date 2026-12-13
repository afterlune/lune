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
	record.Timing = RequestTiming{RequestDurationMs: 500, GenerationDurationMs: 500, GenerationTokens: 50, Estimated: true}
	got := save(record)
	if got.Requests != 2 || got.TTFTSamples != 1 || got.GenerationTPS != 1250.0/4.5 || got.ThroughputTPS != 1250.0/6.5 || !got.Estimated {
		t.Fatalf("resume: %+v", got)
	}
	record.ExecutionID = "next"
	record.Timing = RequestTiming{RequestDurationMs: 500}
	if got := save(record); got.GenerationTPS != 0 || got.ThroughputTPS != 100 || got.Requests != 1 || got.TTFTSamples != 0 {
		t.Fatalf("non-streaming: %+v", got)
	}
}

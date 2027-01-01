package core

import "github.com/afterlune/lune/app/internal/modelruntime"

// RequestTiming describes one provider attempt. A missing TTFT means the
// provider did not stream a nonempty content delta.
type RequestTiming struct {
	StartedAtMs          int64   `json:"startedAtMs,omitempty"`
	RequestDurationMs    int64   `json:"requestDurationMs,omitempty"`
	TTFTMs               *int64  `json:"ttftMs,omitempty"`
	GenerationDurationMs int64   `json:"generationDurationMs,omitempty"`
	GenerationTokens     float64 `json:"generationTokens,omitempty"`
	Estimated            bool    `json:"estimated,omitempty"`
}

func requestTiming(t modelruntime.UsageTiming) RequestTiming {
	out := RequestTiming{RequestDurationMs: max(0, t.RequestDuration.Milliseconds()), GenerationDurationMs: max(0, t.GenerationDuration.Milliseconds()), GenerationTokens: t.GenerationTokens, Estimated: t.Estimated}
	if !t.StartedAt.IsZero() {
		out.StartedAtMs = t.StartedAt.UnixMilli()
	}
	if t.HasFirstOutput {
		ms := max(0, t.TimeToFirstToken.Milliseconds())
		out.TTFTMs = &ms
	}
	return out
}

// GenerationMetrics accumulates settled requests for one agent and model.
type GenerationMetrics struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Valid    int64  `json:"valid,omitempty"`
	Skipped  int64  `json:"skipped,omitempty"`

	Version              int     `json:"version,omitempty"`
	ExecutionID          string  `json:"executionId"`
	Requests             int64   `json:"requests"`
	OutputTokens         int64   `json:"outputTokens"`
	ReasoningTokens      int64   `json:"reasoningTokens"`
	TimedOutputTokens    int64   `json:"timedOutputTokens,omitempty"`
	RequestDurationMs    int64   `json:"requestDurationMs,omitempty"`
	GenerationTokens     float64 `json:"generationTokens,omitempty"`
	GenerationDurationMs int64   `json:"generationDurationMs,omitempty"`
	TTFTSamples          int64   `json:"ttftSamples,omitempty"`
	TotalTTFTMs          int64   `json:"totalTTFTMs,omitempty"`
	AverageTTFTMs        float64 `json:"averageTTFTMs,omitempty"`
	GenerationTPS        float64 `json:"generationTPS,omitempty"`
	ThroughputTPS        float64 `json:"throughputTPS,omitempty"`
	Estimated            bool    `json:"estimated,omitempty"`
}

func (s *GenerationMetrics) add(r UsageRecord) {
	if s.Version != 3 || s.Provider != r.Provider || s.Model != r.Model {
		*s = GenerationMetrics{Version: 3, Provider: r.Provider, Model: r.Model}
	}
	s.ExecutionID = r.ExecutionID
	s.Requests++
	s.OutputTokens += r.Usage.OutputTokens
	s.ReasoningTokens += r.Usage.OutputTokensDetails.ReasoningTokens
	t := r.Timing
	if t.TTFTMs != nil {
		s.TTFTSamples++
		s.TotalTTFTMs += *t.TTFTMs
		s.AverageTTFTMs = float64(s.TotalTTFTMs) / float64(s.TTFTSamples)
	}
	if t.RequestDurationMs > 0 && r.Usage.OutputTokens > 0 {
		s.RequestDurationMs += t.RequestDurationMs
		s.TimedOutputTokens += r.Usage.OutputTokens
		s.ThroughputTPS = float64(s.TimedOutputTokens) * 1000 / float64(s.RequestDurationMs)
	}
	if t.TTFTMs == nil || t.GenerationDurationMs <= 0 || t.GenerationTokens <= 0 || t.GenerationTokens > float64(r.Usage.OutputTokens) || t.Estimated {
		s.Skipped++
		return
	}
	s.Valid++
	s.GenerationTokens += t.GenerationTokens
	s.GenerationDurationMs += t.GenerationDurationMs
	s.GenerationTPS = s.GenerationTokens * 1000 / float64(s.GenerationDurationMs)
}

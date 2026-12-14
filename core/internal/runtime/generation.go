package runtime

import "github.com/afterlune/lune/core/internal/model"

// RequestTiming describes one provider attempt. A missing TTFT means the
// provider did not stream a nonempty content delta.
type RequestTiming struct {
	RequestDurationMs    int64   `json:"requestDurationMs,omitempty"`
	TTFTMs               *int64  `json:"ttftMs,omitempty"`
	GenerationDurationMs int64   `json:"generationDurationMs,omitempty"`
	GenerationTokens     float64 `json:"generationTokens,omitempty"`
	Estimated            bool    `json:"estimated,omitempty"`
}

func requestTiming(t model.UsageTiming) RequestTiming {
	out := RequestTiming{RequestDurationMs: max(0, t.RequestDuration.Milliseconds()), GenerationDurationMs: max(0, t.GenerationDuration.Milliseconds()), GenerationTokens: t.GenerationTokens, Estimated: t.Estimated}
	if t.HasFirstOutput {
		ms := max(0, t.TimeToFirstToken.Milliseconds())
		out.TTFTMs = &ms
	}
	return out
}

// GenerationMetrics is a cumulative snapshot, not an incremental sample.
// Clients replace it on usage events, including when replaying a session.
type GenerationMetrics struct {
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
	if s.Version != 1 {
		*s = GenerationMetrics{Version: 1}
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
		if s.RequestDurationMs >= 50 {
			s.ThroughputTPS = float64(s.TimedOutputTokens) * 1000 / float64(s.RequestDurationMs)
		}
	}
	if t.TTFTMs != nil && t.GenerationDurationMs > 0 && r.Usage.OutputTokens > 0 && !t.Estimated {
		s.GenerationDurationMs += t.GenerationDurationMs
		s.GenerationTokens += float64(r.Usage.OutputTokens)
		s.GenerationTPS = s.GenerationTokens * 1000 / float64(s.GenerationDurationMs)
	}
}

package agentruntime

import (
	"time"

	"github.com/afterlune/lune/core/internal/model"
)

const (
	sampleInterval = 250 * time.Millisecond
	sampleWindow   = 2 * time.Second
	minimumTokens  = 8
)

// Each request attempt owns a meter. Samples contain cumulative weights so
// the first chunk in an interval never receives credit for time before it.
type outputSample struct {
	at     time.Time
	tokens float64
}

type generationMeter struct {
	first, last               outputSample
	reasoning, firstReasoning float64
	text, firstText           float64
	samples                   []outputSample
}

func estimateDeltaTokens(delta string) float64 {
	var count float64
	for _, r := range delta {
		switch {
		case r >= 0x4e00 && r <= 0x9fff || r >= 0x3400 && r <= 0x4dbf || r >= 0x20000 && r <= 0x2a6df:
			count += 0.85
		case r > 127:
			count++
		default:
			count += 0.25
		}
	}
	return count
}

func (m *generationMeter) observe(now time.Time, event model.ModelStreamEvent) float64 {
	switch event.Type {
	case model.ModelStreamReasoningDelta, model.ModelStreamTextDelta, model.ModelStreamToolDelta:
	case "":
		if len(event.Raw) != 0 {
			return 0
		}
	default:
		return 0
	}
	if event.Delta == "" {
		return 0
	}
	weight := estimateDeltaTokens(event.Delta)
	if event.Type == model.ModelStreamReasoningDelta {
		m.reasoning += weight
	} else {
		m.text += weight
	}
	m.last = outputSample{now, m.last.tokens + weight}
	if m.first.tokens == 0 || now.Equal(m.first.at) {
		m.first, m.firstReasoning, m.firstText = m.last, m.reasoning, m.text
	}
	n := len(m.samples)
	if n > 0 && now.Sub(m.samples[n-1].at) < sampleInterval {
		if now.Equal(m.samples[n-1].at) {
			m.samples[n-1] = m.last
		}
		return 0
	}
	for len(m.samples) > 0 && now.Sub(m.samples[0].at) > sampleWindow {
		m.samples = m.samples[1:]
	}
	m.samples = append(m.samples, m.last)
	start := m.samples[0]
	elapsed := now.Sub(start.at)
	tokens := m.last.tokens - start.tokens
	if elapsed < sampleInterval || tokens < minimumTokens {
		return 0
	}
	return tokens / elapsed.Seconds()
}

func (m *generationMeter) timing(start, end time.Time, response *model.ModelResponse) model.UsageTiming {
	t := model.UsageTiming{RequestDuration: max(0, end.Sub(start))}
	if m.first.tokens == 0 {
		return t
	}
	t.HasFirstOutput = true
	t.TimeToFirstToken = max(0, m.first.at.Sub(start))
	t.GenerationDuration = m.last.at.Sub(m.first.at)
	if t.GenerationDuration < sampleInterval {
		return t
	}
	// Provider usage includes reasoning. Calibrate each observable channel
	// separately when reasoning usage is reported, omitting hidden reasoning.
	var total, reasoning int64
	if response != nil {
		total = response.Usage.OutputTokens
		reasoning = min(total, max(0, response.Usage.OutputTokensDetails.ReasoningTokens))
	}
	if total <= 0 {
		t.GenerationTokens = m.last.tokens - m.first.tokens
		t.Estimated = true
	} else if reasoning > 0 {
		t.GenerationTokens = afterFirst(total-reasoning, m.text, m.firstText) + afterFirst(reasoning, m.reasoning, m.firstReasoning)
		t.Estimated = m.first.tokens > 1
	} else {
		t.GenerationTokens = afterFirst(total, m.last.tokens, m.first.tokens)
		t.Estimated = m.first.tokens > 1
	}
	if t.GenerationTokens < minimumTokens {
		t.GenerationTokens = 0
	}
	return t
}

// A small first delta is treated as one token. Larger buffered chunks
// require proportional allocation of the provider's final token count.
func afterFirst(total int64, weight, first float64) float64 {
	if total <= 0 || weight <= first {
		return 0
	}
	if first <= 0 {
		return float64(total)
	}
	if first <= 1 {
		return float64(total - 1)
	}
	return float64(total) * (weight - first) / weight
}

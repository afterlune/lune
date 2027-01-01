package core

import (
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

type generationMeter struct {
	first                   time.Time
	seen, includesReasoning bool
}

func (m *generationMeter) observe(now time.Time, event model.ModelStreamEvent) {
	switch event.Type {
	case model.ModelStreamGenerationStarted:
		m.includesReasoning = true
	case model.ModelStreamToolStarted, model.ModelStreamToolDelta:
		if event.Delta == "" && (event.ToolCall == nil || (event.ToolCall.Name == "" && event.ToolCall.Arguments == "")) {
			return
		}
	case model.ModelStreamTextDelta, model.ModelStreamReasoningDelta, "":
		if event.Delta == "" || (event.Type == "" && len(event.Raw) > 0) {
			return
		}
		if event.Type == model.ModelStreamReasoningDelta {
			m.includesReasoning = true
		}
	default:
		return
	}
	if !m.seen {
		m.first = now
		m.seen = true
	}
}

func (m *generationMeter) timing(start, end time.Time, response *model.ModelResponse) modelruntime.UsageTiming {
	t := modelruntime.UsageTiming{StartedAt: start, RequestDuration: max(0, end.Sub(start))}
	if !m.seen {
		return t
	}
	t.HasFirstOutput = true
	t.TimeToFirstToken = max(0, m.first.Sub(start))
	if response == nil {
		return t
	}
	tokens := response.Usage.OutputTokens
	reasoning := response.Usage.OutputTokensDetails.ReasoningTokens
	if reasoning < 0 || reasoning > tokens {
		return t
	}
	// Without a generation marker or streamed reasoning, the measured interval
	// only covers visible output and tool calls.
	if !m.includesReasoning {
		tokens -= reasoning
	}
	duration := end.Sub(m.first)
	// Short replies count when their timing is usable. Reject transport bursts.
	if tokens <= 0 || duration < 100*time.Millisecond || float64(tokens) > 10000*duration.Seconds() {
		return t
	}
	t.GenerationDuration = duration
	t.GenerationTokens = float64(tokens)
	return t
}

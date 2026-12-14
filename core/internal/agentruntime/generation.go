package agentruntime

import (
	"time"

	"github.com/afterlune/lune/core/internal/model"
)

type generationMeter struct {
	first time.Time
	seen  bool
}

func (m *generationMeter) observe(now time.Time, event model.ModelStreamEvent) {
	if m.seen {
		return
	}
	switch event.Type {
	case model.ModelStreamToolStarted, model.ModelStreamToolDelta:
		named := event.ToolCall != nil && (event.ToolCall.Name != "" || event.ToolCall.Arguments != "")
		if !named && (event.Type == model.ModelStreamToolStarted || event.Delta == "") {
			return
		}
	case model.ModelStreamTextDelta, model.ModelStreamReasoningDelta, "":
		if event.Delta == "" || (event.Type == "" && len(event.Raw) != 0) {
			return
		}
	default:
		return
	}
	m.first, m.seen = now, true
}

func (m *generationMeter) timing(start, end time.Time, response *model.ModelResponse) model.UsageTiming {
	t := model.UsageTiming{RequestDuration: max(0, end.Sub(start))}
	if !m.seen {
		return t
	}
	t.HasFirstOutput = true
	t.TimeToFirstToken = max(0, m.first.Sub(start))
	if response != nil && response.Usage.OutputTokens > 0 && end.After(m.first) {
		t.GenerationDuration = end.Sub(m.first)
		t.GenerationTokens = float64(response.Usage.OutputTokens)
	}
	return t
}

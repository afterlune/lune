package cachewire

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
)

func TestConcurrentTaskSummaries(t *testing.T) {
	var h History
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	first, second := h.NewTask("a", "one"), h.NewTask("b", "two")
	record := func(task *Task, purpose string, input int64) {
		ctx, attempt := task.WithAttempt(t.Context(), logger, task.taskID, 1, purpose, "lead")
		ObserveRequestHeaders(ctx, nil, map[string]json.RawMessage{"input": json.RawMessage("[]")})
		ObserveTransportHeaders(ctx, "websocket", true, 1, 100, "")
		attempt.LogUsage(ctx, &model.ModelResponse{Usage: model.ResponseUsage{InputTokens: input}})
	}
	record(first, "main", 100)
	record(second, "main", 200)
	record(first, "compaction", 800)
	second.RecordToolTruncation()
	logs.Reset()
	second.LogSummary(t.Context(), logger)
	first.LogSummary(t.Context(), logger)
	decoder := json.NewDecoder(&logs)
	for _, want := range []struct {
		id, task      string
		tokens, trims int
	}{{"b", "two", 200, 1}, {"a", "one", 100, 0}} {
		var line struct {
			ExecutionID string `json:"execution_id"`
			TaskID      string `json:"task_id"`
			Input       int    `json:"input_tokens"`
			Trims       int    `json:"truncated_tool_outputs"`
			Continued   int    `json:"continued"`
		}
		if err := decoder.Decode(&line); err != nil {
			t.Fatal(err)
		}
		if line.ExecutionID != want.id || line.TaskID != want.task || line.Input != want.tokens || line.Trims != want.trims || line.Continued != 1 {
			t.Fatalf("mixed task counters: %+v", line)
		}
	}
}

package cachewire

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
)

func TestWireTraceRecognizesRebuiltHistory(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	var shared History
	observe := func(id, thread, input string) {
		history := shared.NewTask(id, "attempt")
		t.Helper()
		ctx, _ := history.WithAttempt(context.Background(), logger, id, 1, "main", thread)
		request, err := http.NewRequestWithContext(ctx, "POST", "http://localhost/responses", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("thread-id", thread)
		ObserveRequest(request, map[string]json.RawMessage{"input": json.RawMessage(input)})
	}
	observe("original", "lead", `[{"type":"message","content":"fixed"},{"type":"message","content":"old"}]`)
	observe("child", "child", `[{"type":"message","content":"unrelated"}]`)
	observe("compacted", "lead", `[{"type":"message","content":"fixed"},{"type":"compaction","encrypted_content":"replacement"}]`)

	lines := bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n"))
	if len(lines) != 3 {
		t.Fatalf("got %d entries, want 3", len(lines))
	}
	var trace struct {
		ID       string `json:"request_id"`
		Compared bool   `json:"compared"`
		Previous int    `json:"previous_input_items"`
		Common   int    `json:"common_input_items"`
	}
	if err := json.Unmarshal(lines[2], &trace); err != nil {
		t.Fatal(err)
	}
	if trace.ID != "compacted" || !trace.Compared || trace.Previous != 2 || trace.Common != 1 {
		t.Fatalf("compaction did not show a shortened prefix: %+v", trace)
	}
}

func TestTaskSummaryAggregatesOneTask(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	var shared History
	history := shared.NewTask("execution", "attempt")
	ctx, attempt := history.WithAttempt(context.Background(), logger, "req-1", 1, "main", "lead")
	if attempt == nil {
		t.Fatal("attempt was not created")
	}
	request, err := http.NewRequestWithContext(ctx, "POST", "http://localhost/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("thread-id", "lead")
	ObserveRequest(request, map[string]json.RawMessage{"input": json.RawMessage(`[{"type":"message"}]`)})
	attempt.LogUsage(ctx, &model.ModelResponse{Usage: model.ResponseUsage{
		InputTokens: 1000, InputTokensDetails: model.TokenInputDetails{CachedTokens: 750},
	}})
	ObserveTransport(request, "websocket", true, 2, 4096)
	history.RecordToolTruncation()
	logs.Reset()

	history.LogSummary(context.Background(), logger)
	line := bytes.TrimSpace(logs.Bytes())
	var summary struct {
		Message   string  `json:"msg"`
		Requests  int     `json:"requests"`
		Input     int64   `json:"input_tokens"`
		Cached    int64   `json:"cached_tokens"`
		Miss      int64   `json:"miss_tokens"`
		Ratio     float64 `json:"hit_ratio"`
		Continued int     `json:"continued"`
		Trims     int     `json:"truncated_tool_outputs"`
		FirstMiss int64   `json:"first_request_miss_tokens"`
		MaxSent   int     `json:"max_sent_bytes"`
	}
	if err := json.Unmarshal(line, &summary); err != nil {
		t.Fatalf("summary line %q: %v", line, err)
	}
	if summary.Message != "task cache summary" || summary.Requests != 1 || summary.Input != 1000 ||
		summary.Cached != 750 || summary.Miss != 250 || summary.Ratio != 0.75 ||
		summary.Continued != 1 || summary.Trims != 1 || summary.MaxSent != 4096 || summary.FirstMiss != 250 {
		t.Fatalf("summary = %+v", summary)
	}

	logs.Reset()
	history.LogSummary(context.Background(), logger)
	if bytes.TrimSpace(logs.Bytes()) != nil {
		t.Fatalf("counters were not reset: %s", logs.Bytes())
	}
}

func TestTraceProviderWireShapes(t *testing.T) {
	for _, test := range []struct{ input, system string }{
		{"messages", "system"}, {"contents", "systemInstruction"}, {"input", "instructions"},
	} {
		var history History
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		for i := 1; i <= 2; i++ {
			ctx, attempt := history.NewTask("e", "t").WithAttempt(t.Context(), logger, "r", i, "main", "lead")
			attempt.SetIdentity("provider", "model", "protocol", "")
			req, err := http.NewRequestWithContext(ctx, "POST", "http://localhost", nil)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := json.Marshal(map[string]any{test.input: []string{"sensitive-body", "new-item"}[:i], test.system: i})
			logs.Reset()
			ObserveJSON(req, body)
			ObserveJSON(req, body)
		}
		if bytes.Contains(logs.Bytes(), []byte("sensitive-body")) || bytes.Count(logs.Bytes(), []byte("model cache wire request")) != 1 ||
			!bytes.Contains(logs.Bytes(), []byte(`"common_input_items":1`)) || !bytes.Contains(logs.Bytes(), []byte(`"changed":["instructions"]`)) {
			t.Errorf("invalid diagnostic for %s", test.input)
		}
	}
}

func TestCandidateBytesRequireStableFields(t *testing.T) {
	p := Prefix{CommonBytes: 53}
	if p.CandidateBytes() != 0 {
		t.Fatal("unknown comparison credited")
	}
	p.Compared = true
	p.Changed = []string{"x-client-request-id"}
	if p.CandidateBytes() != 53 {
		t.Fatal("per-attempt ID broke prefix")
	}
	for _, field := range []string{"instructions", "tool_choice", "tools", "prompt_cache_key", "x-codex-turn-state", "model", "reasoning"} {
		p.Changed = []string{"x-client-request-id", field}
		if p.CandidateBytes() != 0 {
			t.Fatal(field)
		}
	}
}

func TestCacheCandidatesAreNotProviderHits(t *testing.T) {
	var h History
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	task := h.NewTask("e", "t")
	for _, tc := range []struct {
		protocol, effort, purpose, tools string
		want                             int
	}{
		{"responses", "low", "main", "[]", 0},
		{"responses", "high", "main", "[]", 0},
		{"messages", "low", "main", "[]", 0},
		{"responses", "low", "compaction", "[]", 0},
		{"responses", "low", "main", "[]", 9},
		{"responses", "low", "main", "[{}]", 0},
	} {
		logs.Reset()
		ctx, a := task.WithAttempt(t.Context(), logger, "r", 1, tc.purpose, "thread")
		a.SetIdentity("p", "m", tc.protocol, tc.effort)
		ObserveRequestHeaders(ctx, nil, map[string]json.RawMessage{"tools": json.RawMessage(tc.tools), "input": json.RawMessage(`["private"]`)})
		var got struct {
			Bytes int `json:"candidate_input_bytes"`
		}
		if err := json.Unmarshal(logs.Bytes(), &got); err != nil || got.Bytes != tc.want || bytes.Contains(logs.Bytes(), []byte("private")) || bytes.Contains(logs.Bytes(), []byte("cached_tokens")) {
			t.Errorf("invalid prefix estimate %d %v", got.Bytes, err)
		}
	}
}

func TestWireEvidenceIndependentOfLogging(t *testing.T) {
	var h History
	for _, stage := range []int{1, 2, 3} {
		ctx, _ := h.NewTask("e", "t").WithAttempt(t.Context(), slog.New(slog.DiscardHandler), "r", stage, "main", "thread")
		req, err := http.NewRequestWithContext(ctx, "POST", "http://localhost", nil)
		if err != nil {
			t.Fatal(err)
		}
		encoded := []byte(`{"messages":["private"],"tools":["fixed"]}`)
		if stage > 1 {
			encoded = []byte(`{"messages":["private","next"],"tools":["different"]}`)
		}
		if stage == 3 {
			encoded = make([]byte, 5<<20)
		}
		ObserveJSON(req, encoded)
		p := FromContext(ctx)
		if p.SentBytes != len(encoded) || p.Limited != (stage == 3) || p.Compared != (stage == 2) {
			t.Fatal(stage, p)
		}
		if stage == 2 && (p.CommonItems != 1 || p.CommonBytes != len(`"private"`) || len(p.Changed) != 1 || p.Changed[0] != "tools") {
			t.Fatal(p)
		}
		body, _ := json.Marshal(p)
		if bytes.Contains(body, []byte("private")) || bytes.Contains(body, []byte("different")) {
			t.Fatal("payload leaked")
		}
	}
}

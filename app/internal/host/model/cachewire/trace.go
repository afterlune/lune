package cachewire

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"sync"

	"github.com/afterlune/lune/app/internal/host/model"
)

const (
	cacheTraceThreads = 32
	cacheTraceItems   = 4096
)

var cacheWireFields = []string{
	"model", "instructions", "tools", "tool_choice", "reasoning", "text",
	"service_tier", "parallel_tool_calls", "context_management", "prompt_cache_key", "prompt_cache_options",
	"reasoning_effort", "thinking", "generationConfig", "toolConfig", "cache_control", "cachedContent",
}

var cacheWireHeaders = []string{"session-id", "thread-id", "x-client-request-id", "x-codex-turn-state"}

type cacheDigest = [sha256.Size]byte

type cacheWireSnapshot struct {
	thread cacheDigest
	fields map[string]cacheDigest
	input  []cacheDigest
	count  int
}

// History keeps bounded fingerprints of recent agent threads.
type History struct {
	mu      sync.Mutex
	entries [cacheTraceThreads]cacheWireSnapshot
	next    int
}

// Task tracks one host attempt independently of concurrent tasks and
// subagents. Resumes share the execution ID and have distinct task IDs.
type Task struct {
	history             *History
	executionID, taskID string
	mu                  sync.Mutex
	totals              taskTotals
}

func (h *History) NewTask(executionID, taskID string) *Task {
	return &Task{history: h, executionID: executionID, taskID: taskID}
}

// taskTotals accumulates one task's cache usage so a run can be summarized in a
// single line instead of being reconstructed from individual requests.
type taskTotals struct {
	requests   int
	input      int64
	cached     int64
	miss       int64
	continued  int
	maxSent    int
	trims      int
	firstMiss  int64
	firstSeen  bool
	unknown    int64
	firstKnown bool
}

func (h *Task) recordUsage(input, cached int64, known bool) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.totals.requests++
	h.totals.input += input
	if !known || cached < 0 || cached > input {
		h.totals.unknown += input
		h.totals.firstSeen = true
		h.mu.Unlock()
		return
	}
	h.totals.cached += cached
	if input > cached {
		h.totals.miss += input - cached
	}
	if !h.totals.firstSeen {
		h.totals.firstSeen = true
		h.totals.firstKnown = true
		if input > cached {
			h.totals.firstMiss = input - cached
		}
	}
	h.mu.Unlock()
}

func (h *Task) recordTransport(continued bool, sent int) {
	if h == nil {
		return
	}
	h.mu.Lock()
	if continued {
		h.totals.continued++
	}
	if sent > h.totals.maxSent {
		h.totals.maxSent = sent
	}
	h.mu.Unlock()
}

// RecordToolTruncation counts one tool result that was shortened before it
// reached the model.
func (h *Task) RecordToolTruncation() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.totals.trims++
	h.mu.Unlock()
}

// LogSummary writes one line per task and resets the counters.
func (h *Task) LogSummary(ctx context.Context, logger *slog.Logger) {
	if h == nil || logger == nil {
		return
	}
	h.mu.Lock()
	totals := h.totals
	h.totals = taskTotals{}
	h.mu.Unlock()
	if totals.requests == 0 {
		return
	}
	var ratio, firstMiss any
	if observed := totals.input - totals.unknown; observed > 0 {
		ratio = math.Round(float64(totals.cached)/float64(observed)*1000) / 1000
	}
	if totals.firstKnown {
		firstMiss = totals.firstMiss
	}
	logger.InfoContext(ctx, "task cache summary",
		"execution_id", h.executionID, "task_id", h.taskID,
		"requests", totals.requests,
		"input_tokens", totals.input,
		"cached_tokens", totals.cached,
		"miss_tokens", totals.miss,
		"hit_ratio", ratio, "cache_unknown_input_tokens", totals.unknown,
		"continued", totals.continued,
		"truncated_tool_outputs", totals.trims,
		"first_request_miss_tokens", firstMiss,
		"max_sent_bytes", totals.maxSent,
	)
}

func (h *History) swap(snapshot cacheWireSnapshot) (cacheWireSnapshot, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, entry := range h.entries {
		if entry.fields != nil && entry.thread == snapshot.thread {
			h.entries[i] = snapshot
			return entry, true
		}
	}
	h.entries[h.next] = snapshot
	h.next = (h.next + 1) % len(h.entries)
	return cacheWireSnapshot{}, false
}

type cacheWireTraceKey struct{}

// Prefix is a bounded comparison of serialized input items. It never
// contains messages, routing keys or provider credentials. Matching bytes
// do not imply that the provider reused any input tokens.
type Prefix struct {
	Transport     string   `json:"transport,omitempty"`
	FullReason    string   `json:"full_reason,omitempty"`
	Preconnected  bool     `json:"preconnected,omitempty"`
	Observed      bool     `json:"observed,omitempty"`
	Compared      bool     `json:"compared,omitempty"`
	Items         int      `json:"items,omitempty"`
	PreviousItems int      `json:"previous_items,omitempty"`
	CommonItems   int      `json:"common_items,omitempty"`
	CommonBytes   int      `json:"common_bytes,omitempty"`
	Limited       bool     `json:"limited,omitempty"`
	Changed       []string `json:"changed,omitempty"`
	Continued     bool     `json:"continued,omitempty"`
	SentBytes     int      `json:"sent_bytes,omitempty"`
}

// CandidateBytes counts matching input items only when cache-sensitive
// fields agree. A per-request ID may change. This is not a provider hit.
func (p Prefix) CandidateBytes() int {
	if !p.Compared {
		return 0
	}
	for _, field := range p.Changed {
		if field != "x-client-request-id" {
			return 0
		}
	}
	return p.CommonBytes
}

// FromContext returns the completed transport observation for this attempt.
func FromContext(ctx context.Context) Prefix {
	a, _ := ctx.Value(cacheWireTraceKey{}).(*Attempt)
	if a == nil {
		return Prefix{}
	}
	return a.prefix
}

type Attempt struct {
	prefix                               Prefix
	logger                               *slog.Logger
	task                                 *Task
	id                                   string
	number                               int
	purpose                              string
	thread                               string
	provider, model, protocol, reasoning string
	items                                int
	seen, customTransport                bool
}

// SetIdentity records which provider and model produced this attempt so the
// usage line names them.
func (a *Attempt) SetIdentity(provider, model, protocol, reasoning string) {
	if a == nil {
		return
	}
	a.protocol = protocol
	a.reasoning = reasoning
	a.provider = provider
	a.model = model
}

func (h *Task) WithAttempt(ctx context.Context, logger *slog.Logger, id string, number int, purpose, thread string) (context.Context, *Attempt) {
	if h == nil || logger == nil {
		return ctx, nil
	}
	attempt := &Attempt{logger: logger, task: h, id: id, number: number, purpose: purpose, thread: thread}
	return context.WithValue(ctx, cacheWireTraceKey{}, attempt), attempt
}

// UseCustomTransport defers observation until the adapter has selected its
// actual transport and applied the final wire transformations.
func UseCustomTransport(ctx context.Context) {
	if a, _ := ctx.Value(cacheWireTraceKey{}).(*Attempt); a != nil {
		a.customTransport = true
	}
}

// ObserveJSON inspects the serialized body once for transports that do not
// supply a specialized trace. Large media requests only report byte counts.
func ObserveJSON(request *http.Request, encoded []byte) {
	attempt, _ := request.Context().Value(cacheWireTraceKey{}).(*Attempt)
	if attempt == nil || attempt.seen || attempt.customTransport {
		return
	}
	transport := "http"
	if request.Header.Get("Accept") == "text/event-stream" {
		transport = "sse"
	}
	if len(encoded) > 4<<20 {
		attempt.prefix.Limited = true
		ObserveTransport(request, transport, false, -1, len(encoded))
		return
	}
	var body map[string]json.RawMessage
	if json.Unmarshal(encoded, &body) != nil || body == nil {
		return
	}
	for _, name := range []string{"messages", "contents"} {
		if len(body["input"]) == 0 {
			body["input"] = body[name]
		}
	}
	for _, name := range []string{"system", "systemInstruction", "system_instruction"} {
		if len(body["instructions"]) == 0 {
			body["instructions"] = body[name]
		}
	}
	ObserveRequest(request, body)
	ObservePayload(request, len(body["input"]), len(body["tools"]), len(body["instructions"]))
	ObserveTransport(request, transport, false, attempt.items, len(encoded))
}

func ObserveRequest(request *http.Request, body map[string]json.RawMessage) {
	ObserveRequestHeaders(request.Context(), request.Header, body)
}

// ObserveRequestHeaders traces a request from its context, headers, and JSON
// body, so a provider can be observed without holding the transport request.
func ObserveRequestHeaders(ctx context.Context, headers http.Header, body map[string]json.RawMessage) {
	attempt, _ := ctx.Value(cacheWireTraceKey{}).(*Attempt)
	if attempt == nil || attempt.seen {
		return
	}
	thread := headers.Get("thread-id")
	if thread == "" {
		thread = attempt.thread
	}
	if thread == "" {
		return
	}
	snapshot := cacheWireSnapshot{
		thread: sha256.Sum256([]byte(thread + "\x00" + attempt.purpose + "\x00" + attempt.provider + "\x00" + attempt.model + "\x00" + attempt.protocol + "\x00" + attempt.reasoning)),
		fields: make(map[string]cacheDigest, len(cacheWireFields)+len(cacheWireHeaders)),
	}
	for _, field := range cacheWireFields {
		snapshot.fields[field] = sha256.Sum256(body[field])
	}
	for _, header := range cacheWireHeaders {
		snapshot.fields[header] = sha256.Sum256([]byte(headers.Get(header)))
	}
	var items []json.RawMessage
	if input := body["input"]; len(input) > 0 && input[0] == '[' {
		if json.Unmarshal(input, &items) != nil {
			return
		}
	} else if len(input) > 0 && string(input) != "null" {
		items = []json.RawMessage{input}
	}
	snapshot.count = len(items)
	attempt.items = snapshot.count
	snapshot.input = make([]cacheDigest, 0, min(len(items), cacheTraceItems))
	for _, item := range items[:min(len(items), cacheTraceItems)] {
		snapshot.input = append(snapshot.input, sha256.Sum256(item))
	}
	previous, compared := attempt.task.history.swap(snapshot)
	var changes []string
	common, commonBytes := 0, 0
	if compared {
		for _, fields := range [][]string{cacheWireFields, cacheWireHeaders} {
			for _, field := range fields {
				if previous.fields[field] != snapshot.fields[field] {
					changes = append(changes, field)
				}
			}
		}
		for common < min(len(previous.input), len(snapshot.input)) &&
			previous.input[common] == snapshot.input[common] {
			commonBytes += len(items[common])
			common++
		}
	}
	attempt.seen = true
	// WebSocket transport may have already recorded the actual delta size.
	prefix := &attempt.prefix
	prefix.Observed, prefix.Compared = true, compared
	prefix.Items, prefix.PreviousItems = snapshot.count, previous.count
	prefix.CommonItems, prefix.CommonBytes = common, commonBytes
	prefix.Changed = changes
	prefix.Limited = common == cacheTraceItems && min(previous.count, snapshot.count) > cacheTraceItems
	attempt.logger.InfoContext(ctx, "model cache wire request",
		"request_id", attempt.id, "attempt", attempt.number,
		"purpose", attempt.purpose, "provider", attempt.provider, "model", attempt.model, "protocol", attempt.protocol, "reasoning", attempt.reasoning,
		"candidate_input_bytes", prefix.CandidateBytes(),
		"compared", compared, "changed", changes, "input_items", snapshot.count,
		"previous_input_items", previous.count, "common_input_items", common,
		"turn_state", shortDigest(snapshot.fields["x-codex-turn-state"]),
		"cache_key", shortDigest(snapshot.fields["prompt_cache_key"]),
		"prefix_comparison_limited", attempt.prefix.Limited)
}

// shortDigest renders a stable short fingerprint so transport evidence can be
// correlated without logging header values.
func shortDigest(digest cacheDigest) string {
	return hex.EncodeToString(digest[:4])
}

func (a *Attempt) LogUsage(ctx context.Context, response *model.ModelResponse) {
	if a == nil || response == nil || response.Usage.InputTokens <= 0 {
		return
	}
	usage := response.Usage
	if a.purpose != "compaction" {
		a.task.recordUsage(usage.InputTokens, usage.InputTokensDetails.CachedTokens, usage.InputTokensDetails.HasCacheRead())
	}
	a.logger.InfoContext(ctx, "model cache wire usage",
		"request_id", a.id, "attempt", a.number, "purpose", a.purpose,
		"provider", a.provider, "model", a.model, "protocol", a.protocol, "reasoning", a.reasoning,
		"input_tokens", usage.InputTokens, "cached_tokens", usage.InputTokensDetails.CachedTokens, "cache_reported", usage.InputTokensDetails.HasCacheRead(),
		"cache_write_tokens", usage.InputTokensDetails.CacheWriteTokens,
		"cache_creation_tokens", usage.InputTokensDetails.CacheCreationTokens,
		// input_items is the history size of this one request. input_tokens is a
		// per-request value too, not the session's current context.
		"input_items", a.items)
}

// ObservePayload records the size of the request components so an oversized
// body can be attributed to the input, the tool declarations, or the prompt.
func ObservePayload(request *http.Request, inputBytes, toolsBytes, instructionsBytes int) {
	ObservePayloadHeaders(request.Context(), inputBytes, toolsBytes, instructionsBytes)
}

// ObservePayloadHeaders reports component sizes without holding the transport
// request.
func ObservePayloadHeaders(ctx context.Context, inputBytes, toolsBytes, instructionsBytes int) {
	attempt, _ := ctx.Value(cacheWireTraceKey{}).(*Attempt)
	if attempt == nil {
		return
	}
	attempt.logger.InfoContext(ctx, "model cache payload",
		"request_id", attempt.id, "attempt", attempt.number,
		"input_bytes", inputBytes, "tools_bytes", toolsBytes, "instructions_bytes", instructionsBytes)
}

// ObserveConnection records only local classifications, never upstream error text.
func ObserveConnection(ctx context.Context, reason string, preconnected bool) {
	if a, _ := ctx.Value(cacheWireTraceKey{}).(*Attempt); a != nil {
		a.prefix.FullReason, a.prefix.Preconnected = reason, preconnected
	}
}

func ObserveTransport(request *http.Request, transport string, continued bool, items, bytes int) {
	ObserveTransportHeaders(request.Context(), transport, continued, items, bytes,
		request.Header.Get("x-codex-turn-state"))
}

// ObserveTransportHeaders records the transport without holding the request.
func ObserveTransportHeaders(ctx context.Context, transport string, continued bool, items, bytes int, turnState string) {
	attempt, _ := ctx.Value(cacheWireTraceKey{}).(*Attempt)
	if attempt == nil {
		return
	}
	attempt.prefix.Transport, attempt.prefix.Continued = transport, continued
	attempt.prefix.SentBytes += bytes
	if attempt.purpose != "compaction" {
		attempt.task.recordTransport(continued, attempt.prefix.SentBytes)
	}
	attrs := []slog.Attr{
		slog.String("request_id", attempt.id), slog.Int("attempt", attempt.number),
		slog.String("protocol", attempt.protocol), slog.String("purpose", attempt.purpose), slog.String("model", attempt.model), slog.String("provider", attempt.provider), slog.String("reasoning", attempt.reasoning), slog.String("transport", transport), slog.String("full_reason", attempt.prefix.FullReason), slog.Bool("preconnected", attempt.prefix.Preconnected), slog.Bool("continued", continued), slog.Int("sent_bytes", bytes),
		slog.String("turn_state", shortDigest(sha256.Sum256([]byte(turnState)))),
	}
	if items >= 0 {
		attrs = append(attrs, slog.Int("sent_items", items))
	}
	attempt.logger.LogAttrs(ctx, slog.LevelInfo, "model cache transport", attrs...)
}

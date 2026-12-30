package modelruntime

import "context"

// CompactionSnapshot binds the installed window to the usage watermark.
// The next measured main request supersedes this estimate.
type CompactionSnapshot struct {
	Execution string `json:"execution"`
	Through   int    `json:"through"`
	Tokens    int64  `json:"tokens"`
	Backend   string `json:"backend"`
	Strategy  string `json:"strategy"`
}

// RequestTrace binds the last successful input measurement to its request.
// A rewritten prefix or model switch invalidates both size and overhead.
// Changes describe local mutations, not provider cache eviction reasons.
type RequestTrace struct {
	Compaction *CompactionSnapshot `json:"compaction,omitempty"`
	// ReservationFloor belongs to this outbound attempt, never its receipt.
	ReservationFloor int64    `json:"-"`
	Compacted        bool     `json:"compacted,omitempty"`
	InputTokens      int64    `json:"input_tokens,omitempty"`
	InputOverhead    int64    `json:"input_overhead,omitempty"`
	Format           string   `json:"format,omitempty"`
	Binding          string   `json:"binding,omitempty"`
	Reasoning        string   `json:"reasoning,omitempty"`
	ID               string   `json:"id,omitempty"`
	Attempt          int      `json:"attempt,omitempty"`
	Changes          []string `json:"changes,omitempty"`
	Instructions     string   `json:"instructions,omitempty"`
	Tools            string   `json:"tools,omitempty"`
	History          string   `json:"history,omitempty"`
	Items            int      `json:"items,omitempty"`
	Context          string   `json:"context,omitempty"`
	Provider         string   `json:"provider,omitempty"`
	Mode             string   `json:"mode,omitempty"`
	Model            string   `json:"model,omitempty"`
	Protocol         string   `json:"protocol,omitempty"`
}
type requestTraceKey struct{}

func WithRequestTrace(ctx context.Context, trace RequestTrace) context.Context {
	return context.WithValue(ctx, requestTraceKey{}, trace)
}
func RequestTraceFromContext(ctx context.Context) RequestTrace {
	value, _ := ctx.Value(requestTraceKey{}).(RequestTrace)
	return value
}

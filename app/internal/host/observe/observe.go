// Package observe defines a zero-dependency, vendor-neutral telemetry contract
// for the Lune microkernel.
//
// Implementations must only record identifiers, phases, timings, outcomes, and
// aggregate metrics. Never pass prompt text, messages, tool arguments, tool
// outputs, or secrets as span attributes or events.
package observe

import "context"

// Status represents a span completion outcome.
type Status string

const (
	StatusUnset Status = ""
	StatusOK    Status = "ok"
	StatusError Status = "error"
)

// Attribute is a structured, non-sensitive key/value fact on a span or event.
type Attribute struct {
	Key   string
	Value any
}

// String constructs a string Attribute.
func String(key, value string) Attribute { return Attribute{Key: key, Value: value} }

// Int64 constructs an int64 Attribute.
func Int64(key string, value int64) Attribute { return Attribute{Key: key, Value: value} }

// Bool constructs a bool Attribute.
func Bool(key string, value bool) Attribute { return Attribute{Key: key, Value: value} }

// SpanOptions configures a newly started span.
type SpanOptions struct {
	Attributes []Attribute
}

// Span represents one timed kernel operation.
type Span interface {
	SetAttributes(attrs ...Attribute)
	AddEvent(name string, attrs ...Attribute)
	SetStatus(status Status, category string)
	End()
}

// Meter records low-cardinality aggregate counters and histograms.
type Meter interface {
	AddCounter(ctx context.Context, name string, delta int64, attrs ...Attribute)
	RecordHistogram(ctx context.Context, name string, value float64, attrs ...Attribute)
}

// Tracer starts spans around kernel boundaries. It may optionally implement
// Meter; callers use RecordCounter/RecordHistogram which no-op otherwise.
type Tracer interface {
	StartSpan(ctx context.Context, name string, opts SpanOptions) (context.Context, Span)
}

type noopSpan struct{}

func (noopSpan) SetAttributes(...Attribute)    {}
func (noopSpan) AddEvent(string, ...Attribute) {}
func (noopSpan) SetStatus(Status, string)      {}
func (noopSpan) End()                          {}

// NoopTracer is the default tracer when no host adapter is registered.
type NoopTracer struct{}

// StartSpan returns ctx unchanged and a shared no-op span.
func (NoopTracer) StartSpan(ctx context.Context, _ string, _ SpanOptions) (context.Context, Span) {
	return ctx, noopSpan{}
}

// ExtensionType returns a short diagnostic label for ext.Slot entries.
func (NoopTracer) ExtensionType() string { return "noop" }

type spanContextKey struct{}

// WithSpan attaches span to ctx.
func WithSpan(ctx context.Context, span Span) context.Context {
	if ctx == nil || span == nil {
		return ctx
	}
	return context.WithValue(ctx, spanContextKey{}, span)
}

// SpanFromContext returns the active span on ctx, or a no-op span.
func SpanFromContext(ctx context.Context) Span {
	if ctx == nil {
		return noopSpan{}
	}
	if span, ok := ctx.Value(spanContextKey{}).(Span); ok && span != nil {
		return span
	}
	return noopSpan{}
}

// Start begins a span on tracer (defaulting to NoopTracer when nil) and stores
// it on the returned context.
func Start(ctx context.Context, tracer Tracer, name string, attrs ...Attribute) (context.Context, Span) {
	if tracer == nil {
		return ctx, noopSpan{}
	}
	next, span := tracer.StartSpan(ctx, name, SpanOptions{Attributes: attrs})
	if span == nil {
		return next, noopSpan{}
	}
	return WithSpan(next, span), span
}

// RecordCounter increments a counter when tracer also implements Meter.
func RecordCounter(ctx context.Context, tracer Tracer, name string, delta int64, attrs ...Attribute) {
	if meter, ok := tracer.(Meter); ok {
		meter.AddCounter(ctx, name, delta, attrs...)
	}
}

// RecordHistogram records a value when tracer also implements Meter.
func RecordHistogram(ctx context.Context, tracer Tracer, name string, value float64, attrs ...Attribute) {
	if meter, ok := tracer.(Meter); ok {
		meter.RecordHistogram(ctx, name, value, attrs...)
	}
}

// Canonical kernel span names.
const (
	SpanTurn         = "lune.turn"
	SpanAgentRun     = "lune.agent.run"
	SpanAgentResume  = "lune.agent.resume"
	SpanModelRequest = "lune.model.request"
	SpanToolExecute  = "lune.tool.execute"
)

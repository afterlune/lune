package observe

import (
	"context"
	"sync"
	"testing"
)

type recordedSpan struct {
	name     string
	attrs    []Attribute
	events   []string
	status   Status
	category string
	ended    bool
}

type memoryTracer struct {
	mu      sync.Mutex
	spans   []*recordedSpan
	metrics []string
}

type memorySpan struct {
	tracer *memoryTracer
	rec    *recordedSpan
}

func (m *memoryTracer) StartSpan(ctx context.Context, name string, opts SpanOptions) (context.Context, Span) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := &recordedSpan{name: name, attrs: append([]Attribute(nil), opts.Attributes...)}
	m.spans = append(m.spans, rec)
	return ctx, &memorySpan{tracer: m, rec: rec}
}

func (m *memoryTracer) AddCounter(_ context.Context, name string, _ int64, _ ...Attribute) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.metrics = append(m.metrics, name)
}

func (m *memoryTracer) RecordHistogram(_ context.Context, name string, _ float64, _ ...Attribute) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.metrics = append(m.metrics, name)
}

func (s *memorySpan) SetAttributes(attrs ...Attribute) {
	s.tracer.mu.Lock()
	defer s.tracer.mu.Unlock()
	s.rec.attrs = append(s.rec.attrs, attrs...)
}

func (s *memorySpan) AddEvent(name string, _ ...Attribute) {
	s.tracer.mu.Lock()
	defer s.tracer.mu.Unlock()
	s.rec.events = append(s.rec.events, name)
}

func (s *memorySpan) SetStatus(status Status, category string) {
	s.tracer.mu.Lock()
	defer s.tracer.mu.Unlock()
	s.rec.status = status
	s.rec.category = category
}

func (s *memorySpan) End() {
	s.tracer.mu.Lock()
	defer s.tracer.mu.Unlock()
	s.rec.ended = true
}

func TestNoopSafety(t *testing.T) {
	ctx, span := Start(context.Background(), nil, SpanTurn, String("session_id", "s1"))
	span.SetAttributes(Int64("tokens", 42))
	span.AddEvent("tick")
	span.SetStatus(StatusOK, "")
	span.End()
	if got := SpanFromContext(ctx); got == nil {
		t.Fatal("expected non-nil noop span")
	}
	RecordCounter(ctx, NoopTracer{}, "lune.test.count", 1)
	RecordHistogram(ctx, NoopTracer{}, "lune.test.ms", 1.5)
	if _, sp := Start(ctx, NoopTracer{}, SpanToolExecute, Bool("failed", false)); sp == nil {
		t.Fatal("expected non-nil noop span")
	}
}

func TestMemoryTracerRecordsSpansAndMetrics(t *testing.T) {
	tracer := &memoryTracer{}
	for _, name := range []string{SpanTurn, SpanGraphStep, SpanGraphRecover, SpanModelRequest, SpanToolExecute} {
		ctx, span := Start(context.Background(), tracer, name, String("session_id", "s1"))
		if got := SpanFromContext(ctx); got != span {
			t.Fatalf("SpanFromContext did not return started span for %s", name)
		}
		span.SetAttributes(Bool("resumed", name == SpanGraphRecover))
		span.AddEvent("checkpoint")
		span.SetStatus(StatusOK, "")
		span.End()
		RecordCounter(ctx, tracer, name+".count", 1)
		RecordHistogram(ctx, tracer, name+".duration_ms", 12.5)
	}
	if len(tracer.spans) != 5 {
		t.Fatalf("got %d spans, want 5", len(tracer.spans))
	}
	if len(tracer.metrics) != 10 {
		t.Fatalf("got %d metrics, want 10", len(tracer.metrics))
	}
	for _, sp := range tracer.spans {
		if !sp.ended || sp.status != StatusOK || len(sp.events) != 1 {
			t.Fatalf("unexpected span state: %+v", sp)
		}
	}
}

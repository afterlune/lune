package model

import (
	"context"
	"time"
)

type UsagePurpose string

const (
	UsagePurposeMain       UsagePurpose = "main"
	UsagePurposeCompaction UsagePurpose = "compaction"
	UsagePurposeTeam       UsagePurpose = "team"
	UsagePurposeValidation UsagePurpose = "validation"
)

type usagePurposeContextKey struct{}

func WithUsagePurpose(ctx context.Context, purpose UsagePurpose) context.Context {
	return context.WithValue(ctx, usagePurposeContextKey{}, purpose)
}

func UsagePurposeFromContext(ctx context.Context) UsagePurpose {
	if ctx == nil {
		return ""
	}
	purpose, _ := ctx.Value(usagePurposeContextKey{}).(UsagePurpose)
	return purpose
}

// UsageTiming records measured full request execution timing for a single model call,
// excluding tool execution, approval waits, and persistence overhead.
type UsageTiming struct {
	RequestDuration    time.Duration
	HasFirstOutput     bool
	TimeToFirstToken   time.Duration
	GenerationDuration time.Duration
	GenerationTokens   float64
	Estimated          bool
}

type usageTimingContextKey struct{}

// WithUsageTiming attaches model call generation timing to ctx.
func WithUsageTiming(ctx context.Context, timing UsageTiming) context.Context {
	return context.WithValue(ctx, usageTimingContextKey{}, timing)
}

// UsageTimingFromContext retrieves model call generation timing from ctx.
func UsageTimingFromContext(ctx context.Context) UsageTiming {
	if ctx == nil {
		return UsageTiming{}
	}
	timing, _ := ctx.Value(usageTimingContextKey{}).(UsageTiming)
	return timing
}

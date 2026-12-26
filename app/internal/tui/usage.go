package tui

import (
	"fmt"
	"time"

	core "github.com/afterlune/lune/app/internal/host"
)

// sessionUsage owns every token counter and context-window number the footer,
// /status, /context, the exports and the agents panel read. Session switches,
// live usage events and compaction all write through this type, so a session
// never ends up with a half-updated footer.
type sessionUsage struct {
	// Cumulative usage of the whole session, including subagents.
	totalInputTokens   int64
	totalOutputTokens  int64
	cachedTokens       int64
	cacheInput         int64
	reasoningTokens    int64
	seededSessionUsage bool

	// Numbers of the latest main-agent request plus the window it ran against.
	contextWindow        int64
	lastInputTokens      int64
	lastCachedTokens     int64
	lastCacheReported    bool
	lastRequestID        string
	lastRequestAttempt   int
	lastRequestChanges   []string
	estimatedInputTokens int64

	// Compaction markers.
	compacting          bool
	compactionStartedAt time.Time
}

// reset clears per-session accounting before another session is bound.
func (u *sessionUsage) reset() {
	*u = sessionUsage{}
}

// applyTotals installs the persisted session counters and marks them seeded so
// live events keep accumulating from the stored baseline.
func (u *sessionUsage) applyTotals(usage core.UsageTotals) {
	u.totalInputTokens = usage.Input
	u.totalOutputTokens = usage.Output
	u.cachedTokens = usage.Cached
	u.cacheInput = usage.CacheInput
	u.reasoningTokens = usage.Reasoning
	u.seededSessionUsage = usage.Input > 0 || usage.Output > 0 || usage.Cached > 0 || usage.Reasoning > 0
}

// clearLastRequest drops the measured numbers of the previous main-agent request.
func (u *sessionUsage) clearLastRequest() {
	u.lastInputTokens, u.lastCachedTokens, u.lastCacheReported = 0, 0, false
	u.lastRequestID, u.lastRequestAttempt, u.lastRequestChanges = "", 0, nil
	u.estimatedInputTokens = 0
}

// applyLeadRequest records one authoritative main-agent request. A zero window
// keeps the current budget, mirroring Core's optional ContextWindow field.
func (u *sessionUsage) applyLeadRequest(usage core.Usage, estimated, window int64, requestID string, attempt int, changes []string) {
	if window > 0 {
		u.contextWindow = window
	}
	u.lastInputTokens = usage.InputTokens
	u.lastCachedTokens = usage.InputTokensDetails.CachedTokens
	u.lastCacheReported = usage.CacheInput() > 0 || u.lastCachedTokens > 0
	u.lastRequestID, u.lastRequestAttempt = requestID, attempt
	u.lastRequestChanges = append([]string(nil), changes...)
	u.estimatedInputTokens = estimated
}

// addEventUsage accumulates one live usage event into the session totals.
func (u *sessionUsage) addEventUsage(usage core.Usage) {
	u.totalInputTokens += usage.InputTokens
	u.totalOutputTokens += usage.OutputTokens
	u.cachedTokens += usage.InputTokensDetails.CachedTokens
	u.cacheInput += usage.CacheInput()
	u.reasoningTokens += usage.OutputTokensDetails.ReasoningTokens
}

// beginCompaction marks a compaction pass as running so the footer can say so.
func (u *sessionUsage) beginCompaction() {
	u.compacting = true
	u.compactionStartedAt = time.Now()
}

// finishCompaction ends the pass. A reported after-token estimate replaces the
// measured input of the previous request; zero means Core reported no count.
func (u *sessionUsage) finishCompaction(afterTokens int64) {
	u.compacting = false
	if afterTokens > 0 {
		u.estimatedInputTokens = afterTokens
		u.lastInputTokens, u.lastCachedTokens, u.lastCacheReported = 0, 0, false
	}
}

// setContextWindow records the context window the next request runs against.
func (u *sessionUsage) setContextWindow(window int64) {
	u.contextWindow = window
}

// resetCompaction clears the compaction markers without touching the counters.
func (u *sessionUsage) resetCompaction() {
	u.compacting = false
	u.compactionStartedAt = time.Time{}
}

// applyCompactResult installs the compacted estimate and forgets the measured
// input of the request that the compaction replaced.
func (u *sessionUsage) applyCompactResult(afterTokens int64) {
	u.compacting = false
	u.lastInputTokens, u.lastCachedTokens, u.lastCacheReported = 0, 0, false
	u.estimatedInputTokens = afterTokens
}

func cacheRate(input, covered, cached int64) string {
	if input <= 0 || covered != input || cached < 0 || cached > input {
		return "—"
	}
	return fmt.Sprintf("%.0f%%", float64(cached)*100/float64(input))
}

func (u *sessionUsage) lastCacheLabel() string {
	if !u.lastCacheReported && u.lastCachedTokens == 0 {
		return "unavailable"
	}
	return formatPromptCacheBreakdown(u.lastInputTokens, u.lastCachedTokens)
}

func (u *sessionUsage) cachedLabel() string {
	if u.totalInputTokens != u.cacheInput {
		return "—"
	}
	return formatTokens(u.cachedTokens)
}

// totalTokens counts everything the session has billed so far.
func (u *sessionUsage) totalTokens() int64 {
	return u.totalInputTokens + u.totalOutputTokens
}

// usedContext is the current occupancy of the context window: the measured input
// of the latest request, or its local estimate when nothing was measured yet.
func (u *sessionUsage) usedContext() int64 {
	if u.lastInputTokens > 0 {
		return u.lastInputTokens
	}
	return u.estimatedInputTokens
}

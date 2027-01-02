package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model/cachewire"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Deliberately exclude account, session, request and execution IDs, tool
// arguments, raw responses, and provider error text from portable reports.
type attemptReport struct {
	OutputLimit   int64              `json:"maxOutputTokens,omitempty"`
	Turn          int                `json:"turn"`
	Phase         string             `json:"phase"`
	Attempt       int                `json:"attempt"`
	Failed        bool               `json:"failed,omitempty"`
	Changes       []string           `json:"changes,omitempty"`
	Prefix        cachewire.Prefix   `json:"prefix,omitzero"`
	Usage         core.Usage         `json:"usage"`
	Measured      bool               `json:"measured"`
	CacheMeasured bool               `json:"cacheMeasured"`
	Timing        core.RequestTiming `json:"timing,omitzero"`
}

func readJournal(ctx context.Context, stateDir string) (cacheSession, error) {
	var result cacheSession
	n := 0
	err := session.ReadUsage(ctx, filepath.Join(stateDir, sqlite.DatabaseFile), func(raw json.RawMessage) error {
		n++
		return json.Unmarshal(raw, &result)
	})
	if err == nil && n != 1 {
		return cacheSession{}, errors.New("expected exactly one benchmark session")
	}
	return result, err
}

// A rolling UI projection cannot identify every attempt across restarts.
// Rebuild from the beginning each time, never summing a previous snapshot.
func (c *caseReport) observeJournal(j cacheSession, turns map[string]int) error {
	if len(j.Requests) != j.Totals.Requests {
		return errors.New("missing usage attempts")
	}
	c.Attempts = nil
	c.PurposeUsage = nil
	c.CacheMeasured, c.Measured = len(j.Requests) > 0, len(j.Requests) > 0
	seen := make(map[storage.UsageKey]bool)
	var totals core.UsageTotals
	for i, r := range j.Requests {
		key := storage.UsageKey{ExecutionID: r.ExecutionID, AgentID: r.AgentID, RequestID: r.RequestID, Attempt: r.RequestAttempt}
		if r.Request != i+1 || r.RequestID == "" || seen[key] || turns[r.ExecutionID] == 0 {
			return errors.New("inconsistent usage attempt identity")
		}
		seen[key] = true
		if r.Provider != c.Provider || r.Model != c.Model {
			return errors.New("model changed during benchmark")
		}
		c.PurposeUsage.add(r)
		_, reason := measuredCache(r)
		measured := r.Available && r.EstimatedInputTokens == 0 && r.Usage.InputTokens > 0 && r.Usage.TotalTokens > 0
		c.Attempts = append(c.Attempts, attemptReport{Turn: turns[r.ExecutionID], Phase: cachePhase(r), Attempt: r.RequestAttempt, Failed: r.Failed, Changes: r.RequestChanges, Prefix: r.Prefix, Usage: r.Usage, Measured: measured, CacheMeasured: reason == "", Timing: r.Timing, OutputLimit: r.MaxOutputTokens})
		c.Measured = c.Measured && measured
		c.CacheMeasured = c.CacheMeasured && reason == ""
		totals.AddRequest(r)
	}
	u := j.Totals
	if !sameCosts(totals, u) {
		return errors.New("usage journal and totals disagree")
	}
	u.Speed = core.GenerationMetrics{}
	u.Speeds = nil
	c.Usage, c.RequestCount, c.EstimatedInput = u, len(j.Requests), u.EstimatedInput
	return nil
}

// Generation speeds and execution IDs are not accounting counters.
func sameCosts(a, b core.UsageTotals) bool {
	return a.Requests == b.Requests && a.Measured == b.Measured && a.Unconfirmed == b.Unconfirmed &&
		a.EstimatedInput == b.EstimatedInput && a.Input == b.Input && a.Output == b.Output &&
		a.Total == b.Total && a.Reasoning == b.Reasoning && a.CacheInput == b.CacheInput &&
		a.Cached == b.Cached && a.CacheCreation == b.CacheCreation && a.CacheWrite == b.CacheWrite
}

// The fixture suite is text only. On an unmeasured request (including a
// summary) reserve the full ASCII byte allowance instead of assuming four
// bytes per token. A warm request already reserves its measured input and
// the new text by byte. Leave room for provider-specific framing in both
// cases. Only actual reported usage is charged after a successful call.
type labStore struct{ storage.SessionStore }

const reservationMargin = 1024

var errSummaryNotReserved = fmt.Errorf("summary not sent: %w", modelruntime.ErrTokenBudgetExceeded)

func (labStore) Capabilities() []string { return []string{"durable", "shared"} }
func (s labStore) ReserveExecutionTokens(ctx context.Context, id string, input, output int64) (storage.TokenReservation, bool, error) {
	if modelruntime.RequestTraceFromContext(ctx).ReservationFloor == 0 {
		input *= 4
	}
	r, allowed, err := s.SessionStore.ReserveExecutionTokens(ctx, id, input+reservationMargin, output)
	if err == nil && !allowed && modelruntime.UsagePurposeFromContext(ctx) == modelruntime.UsagePurposeCompaction {
		err = errSummaryNotReserved
	}
	return r, allowed, err
}

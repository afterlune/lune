package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	core "github.com/afterlune/lune/app/internal/host"
)

type cacheSession struct {
	Requests []core.UsageRecord `json:"usage_requests"`
	Totals   core.UsageTotals   `json:"session_usage"`
}

type cacheModel struct{ provider, model string }

type cacheCounts struct{ input, hit, creation, write int64 }

func (c *cacheCounts) add(other cacheCounts) {
	c.input += other.input
	c.hit += other.hit
	c.creation += other.creation
	c.write += other.write
}

// Cache accounting is independent of input accounting. A recorded zero
// means a miss only when the adapter saw a provider cache counter.
func measuredCache(r core.UsageRecord) (cacheCounts, string) {
	u, d := r.Usage, r.Usage.InputTokensDetails
	if !r.Available || u.InputTokens <= 0 || r.EstimatedInputTokens != 0 {
		return cacheCounts{}, "unmeasured"
	}
	if r.RequestAttempt < 0 || d.CachedTokens < 0 || d.CachedTokens > u.InputTokens ||
		d.CacheCreationTokens < 0 || d.CacheCreationTokens > u.InputTokens-d.CachedTokens ||
		d.CacheWriteTokens < 0 || d.CacheWriteTokens > u.InputTokens {
		return cacheCounts{}, "invalid"
	}
	if !d.CacheReported && d.CachedTokens == 0 {
		return cacheCounts{}, "cache-unknown"
	}
	return cacheCounts{u.InputTokens, d.CachedTokens, d.CacheCreationTokens, d.CacheWriteTokens}, ""
}

type cacheWindow struct {
	samples int
	cacheCounts
}

// Window zero is the entire session. Each other window starts at request one.
// Stop at the first gap or ineligible request instead of renumbering the tail.
var cacheWindows = [...]int{1, 4, 6, 8, 0}

type cacheReport map[cacheModel]map[int]cacheWindow

func (report cacheReport) observe(s cacheSession) string {
	if len(s.Requests) == 0 || s.Totals.Requests <= 0 || s.Requests[0].Request != 1 {
		return "incomplete"
	}
	first := s.Requests[0]
	if first.Provider == "" || first.Model == "" {
		return "unattributed"
	}
	key := cacheModel{first.Provider, first.Model}
	var sum cacheCounts
	record := func(n int) {
		if report[key] == nil {
			report[key] = make(map[int]cacheWindow)
		}
		window := report[key][n]
		window.samples++
		window.add(sum)
		report[key][n] = window
	}
	// A failed attempt can itself have measured usage. Exclude it even
	// when the retry lands immediately beyond a window boundary.
	retried := make(map[string]bool)
	for _, r := range s.Requests {
		if r.RequestAttempt > 1 && r.RequestID != "" {
			retried[r.RequestID] = true
		}
	}
	for i, r := range s.Requests {
		if r.Request != i+1 || r.Request > s.Totals.Requests {
			return "incomplete"
		}
		if r.Provider != key.provider || r.Model != key.model {
			return "mixed"
		}
		if (r.AgentID != "" && r.AgentID != "lead") || (r.Purpose != "" && r.Purpose != core.UsagePurposeMain) {
			return "auxiliary"
		}
		if r.RequestAttempt > 1 || retried[r.RequestID] {
			return "retry"
		}
		if r.Failed {
			return "failed"
		}
		counts, reason := measuredCache(r)
		if reason != "" {
			return reason
		}
		sum.add(counts)
		if slices.Contains(cacheWindows[:], r.Request) {
			record(r.Request)
		}
	}
	t := s.Totals
	if len(s.Requests) != t.Requests || t.Measured != t.Requests || t.EstimatedInput != 0 ||
		sum != (cacheCounts{t.Input, t.Cached, t.CacheCreation, t.CacheWrite}) {
		return "incomplete"
	}
	record(0)
	return ""
}

func displayProvider(provider string) string {
	if kind, _, ok := strings.Cut(provider, ":"); ok {
		hash := sha256.Sum256([]byte(provider))
		return fmt.Sprintf("%s#%x", kind, hash[:4])
	}
	return provider
}

// Each attempt contributes once, including failures, compaction and work
// beyond the first gap. Do not infer that a background summary was applied.
func cachePhase(r core.UsageRecord) string {
	switch {
	case r.Purpose == core.UsagePurposeCompaction:
		return "summary"
	case (r.AgentID != "" && r.AgentID != "lead") || r.Purpose != "" && r.Purpose != core.UsagePurposeMain:
		return "auxiliary"
	case slices.Contains(r.RequestChanges, "after_compaction"):
		return "after-compaction"
	case slices.Contains(r.RequestChanges, "model_changed") || slices.Contains(r.RequestChanges, "binding_changed"):
		return "model-change"
	case slices.Contains(r.RequestChanges, "history_rebuilt"):
		return "rebuilt"
	default:
		return "main"
	}
}

// Compare adjacent lead requests only. Recovery is observable when the same
// execution continues in a different task. A missing wire comparison alone
// says nothing about service restarts or provider cache eviction.
type cacheTimeline struct{ last *core.UsageRecord }

func (t *cacheTimeline) phase(r *core.UsageRecord) string {
	phase := cachePhase(*r)
	if phase == "auxiliary" || phase == "summary" {
		return phase
	}
	prev := t.last
	t.last = r
	switch {
	case phase != "main":
		return phase
	case r.RequestAttempt > 1:
		return "retry"
	case prev == nil && r.Request == 1:
		return "first"
	case prev == nil || r.ExecutionID == "" || prev.ExecutionID == "":
		return "unknown"
	case prev.Model != r.Model || prev.Provider != r.Provider:
		return "model-change"
	case prev.ExecutionID != r.ExecutionID:
		return "cross-turn"
	case prev.TaskID != "" && r.TaskID != "" && prev.TaskID != r.TaskID:
		return "resumed"
	default:
		return "same-turn"
	}
}

type segmentKey struct{ provider, model, phase string }
type cacheSegment struct {
	cacheCounts
	Requests, Unknown, Failures, Retries, Compared, Limited      int
	Continued, Preconnected                                      int
	UnknownInput, CommonBytes, CandidateBytes, SentBytes, Millis int64
}

func (s *cacheSegment) addRequest(r core.UsageRecord) {
	s.Requests++
	if r.Prefix.Continued {
		s.Continued++
	}
	if r.Prefix.Preconnected {
		s.Preconnected++
	}
	if r.Failed {
		s.Failures++
	}
	if r.RequestAttempt > 1 {
		s.Retries++
	}
	if r.Prefix.Compared {
		s.Compared++
		s.CommonBytes += int64(r.Prefix.CommonBytes)
		s.CandidateBytes += int64(r.Prefix.CandidateBytes())
	}
	if r.Prefix.Limited {
		s.Limited++
	}
	s.SentBytes += int64(r.Prefix.SentBytes)
	s.Millis += r.Timing.RequestDurationMs
	if counts, reason := measuredCache(r); reason == "" {
		s.add(counts)
	} else {
		s.Unknown++
		if r.Available && r.Usage.InputTokens > 0 {
			s.UnknownInput += r.Usage.InputTokens
		}
	}
}

func reportCache(ctx context.Context, path string, out io.Writer) error {
	report := make(cacheReport)
	segments := make(map[segmentKey]*cacheSegment)
	skipped := make(map[string]int)
	var sessions, complete int
	err := session.ReadUsage(ctx, path, func(raw json.RawMessage) error {
		sessions++
		var s cacheSession
		if err := json.Unmarshal(raw, &s); err != nil {
			skipped["invalid"]++
			return nil
		}
		var timeline cacheTimeline
		for _, r := range s.Requests {
			phase := timeline.phase(&r)
			if r.Provider == "" || r.Model == "" {
				continue
			}
			k := segmentKey{r.Provider, r.Model, phase}
			if segments[k] == nil {
				segments[k] = &cacheSegment{}
			}
			segments[k].addRequest(r)
		}
		if reason := report.observe(s); reason != "" {
			skipped[reason]++
		} else {
			complete++
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("read session usage: %w", err)
	}
	keys := slices.SortedFunc(maps.Keys(report), func(a, b cacheModel) int {
		return cmp.Or(strings.Compare(a.provider, b.provider), strings.Compare(a.model, b.model))
	})
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "provider\tmodel\twindow\tsamples\tinput\thit\tmiss\thit%\tcreation\twrite")
	for _, key := range keys {
		provider := displayProvider(key.provider)
		for _, n := range cacheWindows {
			v := report[key][n]
			if v.samples == 0 {
				continue
			}
			label := "session"
			if n != 0 {
				label = "first-" + strconv.Itoa(n)
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d\t%d\t%d\t%.2f%%\t%d\t%d\n",
				provider, key.model, label, v.samples, v.input, v.hit, v.input-v.hit, 100*float64(v.hit)/float64(v.input), v.creation, v.write)
		}
	}
	fmt.Fprintf(w, "sessions=%d complete=%d skipped=%d", sessions, complete, sessions-complete)
	for _, reason := range slices.Sorted(maps.Keys(skipped)) {
		fmt.Fprintf(w, " %s=%d", reason, skipped[reason])
	}
	fmt.Fprintln(w)
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Fprintln(w, "provider\tmodel\tphase\trequests\tfailed\tretried\tunknown\tunknown-in\tmeasured-in\thit\tmiss\tcreation\twrite\tcompared\tlimited\tcommon-B\tcandidate-B\tsent-B\tms\tcontinued\tpreconnected\thit%")
	for _, k := range slices.SortedFunc(maps.Keys(segments), func(a, b segmentKey) int {
		return cmp.Or(strings.Compare(a.provider, b.provider), strings.Compare(a.model, b.model), strings.Compare(a.phase, b.phase))
	}) {
		s := segments[k]
		ratio := "-"
		if s.input > 0 {
			ratio = fmt.Sprintf("%.2f%%", 100*float64(s.hit)/float64(s.input))
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%s\n", displayProvider(k.provider), k.model, k.phase, s.Requests, s.Failures, s.Retries, s.Unknown, s.UnknownInput, s.input, s.hit, s.input-s.hit, s.creation, s.write, s.Compared, s.Limited, s.CommonBytes, s.CandidateBytes, s.SentBytes, s.Millis, s.Continued, s.Preconnected, ratio)
	}
	return w.Flush()
}

// A diagnostic timeline uses local ordinals rather than session, account,
// invocation or request IDs. Retain the original request numbers even at gaps.
func reportRequests(ctx context.Context, path string, out io.Writer) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "session\trequest\tprovider\tmodel\tphase\tattempt\tfailed\tinput\thit\tmiss\tttft-ms\tms\tcommon-B\tcandidate-B\tsent-B\tchanges")
	ordinal := 0
	err := session.ReadUsage(ctx, path, func(raw json.RawMessage) error {
		var s cacheSession
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("decode session usage: %w", err)
		}
		ordinal++
		var timeline cacheTimeline
		for _, r := range s.Requests {
			var input, hit, miss, ttft, common, candidate, sent any = "-", "-", "-", "-", "-", "-", "-"
			if r.Available && r.Usage.InputTokens > 0 {
				input = r.Usage.InputTokens
			}
			if c, reason := measuredCache(r); reason == "" {
				hit, miss = c.hit, c.input-c.hit
			}
			if r.Timing.TTFTMs != nil {
				ttft = *r.Timing.TTFTMs
			}
			if r.Prefix.SentBytes > 0 {
				sent = r.Prefix.SentBytes
			}
			if r.Prefix.Compared {
				common, candidate = r.Prefix.CommonBytes, r.Prefix.CandidateBytes()
			}
			changes := slices.Clone(r.RequestChanges)
			for _, field := range r.Prefix.Changed {
				changes = append(changes, "wire."+field)
			}
			if r.Prefix.Limited {
				changes = append(changes, "limited")
			}
			if r.Prefix.Transport != "" {
				changes = append(changes, r.Prefix.Transport)
			}
			if r.Prefix.Preconnected {
				changes = append(changes, "preconnected")
			}
			if r.Prefix.FullReason != "" {
				changes = append(changes, "full."+r.Prefix.FullReason)
			}
			if r.Prefix.Continued {
				changes = append(changes, "continued")
			}
			fmt.Fprintf(w, "%d\t%d\t%s\t%s\t%s\t%d\t%t\t%v\t%v\t%v\t%v\t%d\t%v\t%v\t%v\t%s\n", ordinal, r.Request, displayProvider(r.Provider), r.Model, timeline.phase(&r), r.RequestAttempt, r.Failed, input, hit, miss, ttft, r.Timing.RequestDurationMs, common, candidate, sent, strings.Join(changes, ","))
		}
		return nil
	})
	if err != nil {
		return err
	}
	return w.Flush()
}

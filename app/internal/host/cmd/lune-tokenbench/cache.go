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
		u, d := r.Usage, r.Usage.InputTokensDetails
		if !r.Available || u.InputTokens <= 0 || r.EstimatedInputTokens != 0 {
			return "unmeasured"
		}
		if r.RequestAttempt < 0 || d.CachedTokens < 0 || d.CachedTokens > u.InputTokens ||
			d.CacheCreationTokens < 0 || d.CacheCreationTokens > u.InputTokens-d.CachedTokens ||
			d.CacheWriteTokens < 0 || d.CacheWriteTokens > u.InputTokens {
			return "invalid"
		}
		sum.add(cacheCounts{u.InputTokens, d.CachedTokens, d.CacheCreationTokens, d.CacheWriteTokens})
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

func reportCache(ctx context.Context, path string, out io.Writer) error {
	report := make(cacheReport)
	skipped := make(map[string]int)
	var sessions, complete int
	err := session.ReadUsage(ctx, path, func(raw json.RawMessage) error {
		sessions++
		var s cacheSession
		if err := json.Unmarshal(raw, &s); err != nil {
			skipped["invalid"]++
		} else if reason := report.observe(s); reason != "" {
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
		provider := key.provider
		// Login providers include a local account identifier. Keep accounts
		// distinct without printing their identifiers.
		if kind, _, ok := strings.Cut(provider, ":"); ok {
			hash := sha256.Sum256([]byte(provider))
			provider = fmt.Sprintf("%s#%x", kind, hash[:4])
		}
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
	return w.Flush()
}

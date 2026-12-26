package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	core "github.com/afterlune/lune/app/internal/host"
)

func decisionReport(prune bool) benchmarkReport {
	r := benchmarkReport{Version: reportVersion, Suite: "long", Strategy: "baseline", Paired: true, Live: true, Repeats: 4, Contract: "synthetic-comparison-test", Profile: "test", Protocol: "responses", Provider: "test", Model: "model", TokenBudget: caseBudget, TimeoutSeconds: int64(caseTimeout / time.Second)}
	if prune {
		r.Strategy = "prune"
	}
	for n := 1; n <= 4; n++ {
		for _, task := range longScenarios() {
			c := caseReport{Runner: "synthetic", Admission: "same", ID: task.ID, Repeat: n, Group: "daily", Contract: fingerprint(task), Provider: r.Provider, Protocol: r.Protocol, Model: r.Model, Status: "completed", CacheMeasured: true, Measured: true, Turns: 3, Commands: 3, CommandsOK: 3, Restarted: task.Restart, DurationMillis: 1000}
			for i := 1; i <= 3; i++ {
				c.Checks = append(c.Checks, checkResult{fmt.Sprintf("turn %d fixture integrity", i), true}, checkResult{fmt.Sprintf("turn %d hidden CLI cases", i), true})
			}
			c.Checks = append(c.Checks, checkResult{"independent verification and successful command", true})
			if task.pressure() {
				c.Group = "pressure"
				c.Compactions = 1
				if prune {
					c.Pruned = 1
				}
				c.Checks = append(c.Checks, checkResult{"exercised assigned compaction strategy", true})
			}
			setAttempts(&c, prune)
			r.Cases = append(r.Cases, c)
		}
	}
	return r
}

func setAttempts(c *caseReport, prune bool) {
	c.RequestCount = 3
	if prune {
		c.RequestCount = 4
		c.DurationMillis = 1050
	}
	c.Usage = core.UsageTotals{Requests: c.RequestCount, Measured: c.RequestCount, Input: 1200, Total: 1200}
	if prune {
		c.Usage.Cached = 120
	}
	for i := 1; i <= c.RequestCount; i++ {
		n := int64(c.RequestCount)
		u := core.Usage{InputTokens: 1200 / n, TotalTokens: 1200 / n, InputTokensDetails: core.TokenInputDetails{CacheReported: true, CachedTokens: c.Usage.Cached / n}}
		a := attemptReport{Turn: min(i, 3), Phase: "main", Usage: u, CacheMeasured: true, Measured: true, Attempt: 1}
		if c.Group == "pressure" && i == 1 {
			a.Phase = "after-compaction"
			if !prune {
				a.Phase = "summary"
			}
		}
		if c.Group == "pressure" && i == 2 && !prune {
			a.Phase = "after-compaction"
		}
		c.Attempts = append(c.Attempts, a)
	}
}

func TestLongDecisionIncludesAllCosts(t *testing.T) {
	a, b := decisionReport(false), decisionReport(true)
	// Both thresholds are inclusive. More requests are acceptable when the
	// entire workload has the same token cost and 10% less uncached input.
	var buf bytes.Buffer
	if err := compareLong(a, b, &buf); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"daily", "pressure", "all", "24/24", "live comparison passed"} {
		if !strings.Contains(buf.String(), label) {
			t.Fatal("missing", label)
		}
	}
	for _, tc := range []struct {
		name  string
		alter func(r *benchmarkReport)
	}{
		{"unmeasured", func(r *benchmarkReport) { r.Cases[0].Attempts[1].Usage.InputTokensDetails = core.TokenInputDetails{} }},
		{"missing", func(r *benchmarkReport) { r.Cases = r.Cases[:23] }},
		{"replay", func(r *benchmarkReport) { r.Live = false }},
		{"changed-check", func(r *benchmarkReport) { r.Cases[0].Checks[1].Description = "other" }},
		{"weaker", func(r *benchmarkReport) { r.Cases[0].Checks[1].Passed = false }},
		{"changed-spec", func(r *benchmarkReport) { r.Cases[0].Contract = "other" }},
		{"unverified", func(r *benchmarkReport) { r.Cases[0].Usage.Total++ }},
		{"inactive", func(r *benchmarkReport) { r.Cases[2].Pruned = 0 }},
		{"restart", func(r *benchmarkReport) { r.Cases[5].Restarted = false }},
		{"latency", func(r *benchmarkReport) {
			for i := range r.Cases {
				r.Cases[i].DurationMillis++
			}
		}},
		{"miss", func(r *benchmarkReport) {
			c := &r.Cases[0]
			c.Attempts[0].Usage.InputTokensDetails.CachedTokens--
			c.Usage.Cached--
		}},
		{"total", func(r *benchmarkReport) { c := &r.Cases[0]; c.Attempts[0].Usage.TotalTokens++; c.Usage.Total++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := decisionReport(true)
			tc.alter(&candidate)
			if err := compareLong(a, candidate, &buf); err == nil {
				t.Fatal("invalid promotion")
			}
		})
	}
	b.Cases[0].Checks[1].Passed = false
	var s score
	s.add(b.Cases[0])
	s.add(b.Cases[1])
	if s.success != 1 || s.failedTokens != 1200 || s.total != 2400 || s.misses != 2160 {
		t.Fatal("omitted failure cost")
	}
}

func TestLongDecisionPrintsCostsWithoutPromotingMixedData(t *testing.T) {
	a, b := decisionReport(false), decisionReport(true)
	a.Cases[0].Runner = "initial"
	b.Cases[0].Attempts[0].CacheMeasured = false
	b.Cases[0].CacheMeasured = false
	var output bytes.Buffer
	err := compareLong(a, b, &output)
	if err == nil || !strings.Contains(err.Error(), "missing provider counters") || !strings.Contains(output.String(), "same-build") || !strings.Contains(output.String(), "23/23") || strings.Contains(output.String(), "comparison passed") {
		t.Fatal(err, output.String())
	}
}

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
			c := caseReport{Runner: "synthetic", Admission: "same", ID: task.ID, Repeat: n, Group: "daily", Contract: fingerprint(task), Provider: r.Provider, Protocol: r.Protocol, Model: r.Model, Status: "completed", CacheMeasured: true, Measured: true, Turns: 3, Commands: 3, CommandsOK: 3, VerifiedTurns: 3, Restarted: task.Restart, DurationMillis: 1000}
			for i := 1; i <= 3; i++ {
				c.Checks = append(c.Checks, checkResult{Description: fmt.Sprintf("turn %d fixture integrity", i), Passed: true}, checkResult{Description: fmt.Sprintf("turn %d hidden CLI cases", i), Passed: true})
			}
			c.Checks = append(c.Checks, checkResult{Description: commandCheck, Passed: true})
			if task.pressure() {
				c.Group = "pressure"
				c.Compactions = 1
				if prune {
					c.Pruned = 1
				}
				c.Checks = append(c.Checks, checkResult{Description: "exercised assigned compaction strategy", Passed: true})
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
	c.Usage = core.UsageTotals{Requests: c.RequestCount, Measured: c.RequestCount, Input: 1200, CacheInput: 1200, Total: 1200}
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

func TestDiagnosticBudgetPauseBeforeRestart(t *testing.T) {
	tasks, err := selectedScenarios("rate-revision")
	if err != nil {
		t.Fatal(err)
	}
	task := tasks[0]
	pair := func(prune bool) benchmarkReport {
		r := decisionReport(prune)
		r.Scenario, r.Repeats = task.ID, 1
		for _, c := range r.Cases {
			if c.ID == task.ID {
				c.Diagnostics = []turnEvidence{{Turn: 1}, {Turn: 2, Reopened: true}, {Turn: 3}}
				r.Cases = []caseReport{c}
				return r
			}
		}
		t.Fatal("missing rate-revision fixture")
		return benchmarkReport{}
	}
	a, b := pair(false), pair(true)
	c := &a.Cases[0]
	c.Status, c.ErrorType, c.Turns, c.Restarted = "failed", string(core.BudgetMaxTokens), 1, false
	c.Diagnostics = []turnEvidence{{Turn: 1, Status: string(core.TaskPaused), Main: 2}}
	for i := range c.Attempts {
		c.Attempts[i].Turn = 1
	}
	c.Checks = []checkResult{{Description: commandCheck, Passed: false}, {Description: "exercised assigned compaction strategy", Passed: true}}
	var buf bytes.Buffer
	if err := diagnosePair(a, b, &buf); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"baseline #1 | passed=false | status=failed | tokens=1200", "turn 1 | paused | hidden=not_run", "prune #1 | passed=true"} {
		if !strings.Contains(buf.String(), expected) {
			t.Fatal("missing", expected)
		}
	}
	full := a
	full.Scenario = ""
	if full.verifyCase(*c, task) == nil {
		t.Fatal("first-turn pause qualified as restart coverage")
	}
	c.Restarted = true
	if diagnosePair(a, b, &buf) == nil {
		t.Fatal("credited a restart before turn two")
	}
	c.Restarted = false
	c.Usage.Total++
	if diagnosePair(a, b, &buf) == nil {
		t.Fatal("accepted unreconciled usage for a paused turn")
	}
	c.Usage.Total--
	measured := *c
	c.Attempts, c.RequestCount, c.Usage = nil, 0, core.UsageTotals{}
	if diagnosePair(a, b, &buf) == nil {
		t.Fatal("credited a measured pause without any requests")
	}
	*c = measured
	b.Cases[0].Diagnostics[1].Reopened = false
	if diagnosePair(a, b, &buf) == nil {
		t.Fatal("lost restart evidence on the second turn")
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
		{"missing-cache-coverage", func(r *benchmarkReport) { r.Cases[0].Usage.CacheInput-- }},
		{"cache-write", func(r *benchmarkReport) { r.Cases[0].Usage.CacheWrite++ }},
		{"reasoning", func(r *benchmarkReport) { r.Cases[0].Usage.Reasoning++ }},
		{"inactive", func(r *benchmarkReport) { r.Cases[2].Pruned = 0 }},
		{"unverified-turn", func(r *benchmarkReport) { r.Cases[0].VerifiedTurns-- }},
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

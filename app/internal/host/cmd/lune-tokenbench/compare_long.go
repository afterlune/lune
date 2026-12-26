package main

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	core "github.com/afterlune/lune/app/internal/host"
)

const repetitionsForDecision = 4

func (c caseReport) passed() bool {
	return c.Status == "completed" && c.ErrorType == "" && len(c.Checks) > 0 && !failedCheck(c.Checks)
}

// Validate coverage and reconcile every billed attempt, including retries
// and failed scenarios. Missing counters cannot be treated as misses or zeros.
func (r benchmarkReport) verifyCase(c caseReport, task scenario) error {
	group := "daily"
	if task.pressure() {
		group = "pressure"
	}
	if c.ID != task.ID || c.Group != group || c.Contract != fingerprint(task) || c.Provider != r.Provider || c.Protocol != r.Protocol || c.Model != r.Model {
		return errors.New("different fixture, model, or objective")
	}
	if c.Status == "interrupted" || c.Turns < 1 || c.Turns > len(task.Turns) || c.DurationMillis <= 0 || c.Restarted != task.Restart {
		return errors.New("incomplete run or missing restart")
	}
	if task.pressure() && (c.Compactions < 1 || (r.Strategy == "prune") != (c.Pruned > 0)) || !task.pressure() && c.Compactions > 0 {
		return errors.New("wrong compaction path")
	}
	if !c.Measured || !c.CacheMeasured || c.RequestCount != len(c.Attempts) || c.Usage.Requests != c.RequestCount || c.Usage.Measured != c.RequestCount || c.Usage.Unconfirmed != 0 || c.EstimatedInput != 0 {
		return errors.New("incomplete or unmeasured usage")
	}
	var input, output, cached, total int64
	turn := 0
	for _, a := range c.Attempts {
		if a.Turn < turn || a.Turn > turn+1 || a.Turn < 1 || a.Turn > c.Turns || !a.Measured || !a.CacheMeasured {
			return errors.New("missing turn or cache counter")
		}
		turn = a.Turn
		u := a.Usage
		_, reason := measuredCache(core.UsageRecord{Usage: u, Available: true, RequestAttempt: a.Attempt})
		if reason != "" || u.OutputTokens < 0 || u.TotalTokens <= 0 || u.TotalTokens > r.TokenBudget || u.InputTokens > u.TotalTokens || u.OutputTokens > u.TotalTokens-u.InputTokens {
			return errors.New("invalid attempt usage")
		}
		input += u.InputTokens
		output += u.OutputTokens
		cached += u.InputTokensDetails.CachedTokens
		total += u.TotalTokens
	}
	if turn != c.Turns || total != c.Usage.Total || input != c.Usage.Input || output != c.Usage.Output || cached != c.Usage.Cached || total > r.TokenBudget {
		return errors.New("attempts disagree with totals or exceed scenario budget")
	}
	if c.Status == "completed" {
		if c.Turns != len(task.Turns) || c.CommandsOK < 0 || c.CommandsOK > c.Commands {
			return errors.New("invalid scenario result")
		}
		want := 2*c.Turns + 1
		if task.pressure() {
			want++
		}
		if len(c.Checks) != want {
			return errors.New("missing objective checks")
		}
		for i := 1; i <= c.Turns; i++ {
			integrity, hidden := c.Checks[2*i-2], c.Checks[2*i-1]
			if !integrity.Passed || integrity.Description != fmt.Sprintf("turn %d fixture integrity", i) || hidden.Description != fmt.Sprintf("turn %d hidden CLI cases", i) {
				return errors.New("changed fixture or objective checks")
			}
		}
		command := c.Checks[2*c.Turns]
		if command.Description != "independent verification and successful command" || command.Passed != (c.CommandsOK > 0) {
			return errors.New("inconsistent command evidence")
		}
		if task.pressure() && (!c.Checks[want-1].Passed || c.Checks[want-1].Description != "exercised assigned compaction strategy") {
			return errors.New("incomplete strategy evidence")
		}
	} else if c.Status != "failed" || c.ErrorType == "" || c.ErrorType == "fixture_changed" {
		return errors.New("unverified status or fixture integrity")
	}
	return nil
}

type score struct {
	runs, success, requests, modelRetries, toolRetries, summaries int
	misses, total, summaryTokens, failedTokens                    int64
	durations, ttft                                               []int64
}

func (s *score) add(c caseReport) {
	s.runs++
	if c.passed() {
		s.success++
	} else {
		s.failedTokens += c.Usage.Total
	}
	s.misses += c.Usage.Input - c.Usage.Cached
	s.total += c.Usage.Total
	s.durations = append(s.durations, c.DurationMillis)
	s.requests += len(c.Attempts)
	s.toolRetries += c.ToolRetries
	for _, a := range c.Attempts {
		if a.Attempt > 1 {
			s.modelRetries++
		}
		if a.Phase == "summary" {
			s.summaries++
			s.summaryTokens += a.Usage.TotalTokens
		} else if a.Timing.TTFTMs != nil {
			s.ttft = append(s.ttft, *a.Timing.TTFTMs)
		}
	}
}

func (s score) print(w io.Writer, group, strategy string) {
	ttft, cost := "n/a", "n/a"
	if len(s.ttft) > 0 {
		ttft = fmt.Sprint(percentile95(s.ttft))
	}
	if s.success > 0 {
		cost = fmt.Sprintf("%.1f", float64(s.misses)/float64(s.success))
	}
	fmt.Fprintf(w, "%s\t%s\t%d/%d\t%d\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%s\t%d\n",
		group, strategy, s.success, s.runs, s.misses, cost, s.total, s.failedTokens, s.requests, s.modelRetries, s.toolRetries, s.summaries, s.summaryTokens, ttft, percentile95(s.durations))
}

func compareLong(a, b benchmarkReport, out io.Writer) error {
	tasks := longScenarios()
	if !a.matches(b) || !a.Paired || a.Suite != "long" || a.Strategy != "baseline" || b.Strategy != "prune" || !a.Live || a.Protocol == "replay" ||
		a.Repeats != repetitionsForDecision || len(a.Cases) != len(tasks)*a.Repeats || len(b.Cases) != len(a.Cases) || a.TokenBudget != caseBudget || a.TimeoutSeconds != int64(caseTimeout/time.Second) {
		return errors.New("decision requires four matched live pairs per built-in scenario")
	}
	groups := map[string]*[2]score{"daily": {}, "pressure": {}, "all": {}}
	passes := make(map[string][2]int)
	var failures []string
	for arm, r := range []benchmarkReport{a, b} {
		for i, c := range r.Cases {
			task := tasks[i%len(tasks)]
			if c.Repeat != i/len(tasks)+1 {
				return errors.New("missing or duplicated scenario repeat")
			}
			if err := r.verifyCase(c, task); err != nil {
				return fmt.Errorf("%s %s repeat %d: %w", r.Strategy, task.ID, c.Repeat, err)
			}
			groups[c.Group][arm].add(c)
			groups["all"][arm].add(c)
			n := passes[c.ID]
			if c.passed() {
				n[arm]++
			}
			passes[c.ID] = n
		}
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "group\tstrategy\tpass\tmiss\tmiss/pass\ttotal\tfailed-cost\trequests\tretries\ttool-retries\tsummaries\tsummary-cost\tttft-p95-ms\tp95-ms")
	for _, group := range []string{"daily", "pressure", "all"} {
		pair := groups[group]
		pair[0].print(w, group, a.Strategy)
		pair[1].print(w, group, b.Strategy)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	for _, task := range tasks {
		n := passes[task.ID]
		fmt.Fprintf(out, "%s pass %d -> %d of %d\n", task.ID, n[0], n[1], a.Repeats)
		if n[1] < n[0] {
			failures = append(failures, task.ID+" completion regressed")
		}
	}
	before, after := groups["all"][0], groups["all"][1]
	if before.success == 0 || after.success == 0 || before.misses <= 0 || 10*after.misses*int64(before.success) > 9*before.misses*int64(after.success) {
		failures = append(failures, "uncached input per success did not fall by 10%")
	}
	if after.total > before.total {
		failures = append(failures, "total tokens increased")
	}
	if percentile95(after.durations)*100 > percentile95(before.durations)*105 {
		failures = append(failures, "p95 latency increased by more than 5%")
	}
	if len(failures) > 0 {
		return errors.New(strings.Join(failures, ", "))
	}
	fmt.Fprintln(out, "live comparison passed")
	return nil
}

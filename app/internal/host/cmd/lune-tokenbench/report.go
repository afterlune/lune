package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	core "github.com/afterlune/lune/app/internal/host"
)

type benchmarkReport struct {
	Rows           []*replayRow `json:"rows,omitempty"`
	Scenario       string       `json:"scenario,omitempty"`
	PruneFirst     bool         `json:"pruneFirst,omitempty"`
	Paired         bool         `json:"paired,omitempty"`
	Suite          string       `json:"suite"`
	Strategy       string       `json:"strategy"`
	Live           bool         `json:"live"`
	Repeats        int          `json:"repeats"`
	Contract       string       `json:"contract"`
	Reasoning      string       `json:"reasoning"`
	TokenBudget    int64        `json:"tokenBudget"`
	TimeoutSeconds int64        `json:"timeoutSeconds"`
	Version        int          `json:"version"`
	Profile        string       `json:"profile"`
	Provider       string       `json:"provider"`
	Protocol       string       `json:"protocol"`
	Model          string       `json:"model"`
	CreatedAt      time.Time    `json:"createdAt"`
	Cases          []caseReport `json:"cases"`
}

type caseReport struct {
	ReplayContext     []replayContext  `json:"replayContext,omitempty"`
	Diagnostics       []turnEvidence   `json:"diagnostics,omitempty"`
	CompactionFailure string           `json:"compactionFailure,omitempty"`
	Runner            string           `json:"runner,omitempty"`
	HTTPStatus        int              `json:"httpStatus,omitempty"`
	Admission         string           `json:"admission,omitempty"`
	Group             string           `json:"group,omitempty"`
	Contract          string           `json:"contract"`
	Turns             int              `json:"turns,omitempty"`
	CacheMeasured     bool             `json:"cacheMeasured"`
	Attempts          []attemptReport  `json:"attempts,omitempty"`
	Restarted         bool             `json:"restarted,omitempty"`
	Commands          int              `json:"commands,omitempty"`
	VerifiedTurns     int              `json:"verifiedTurns,omitempty"`
	CommandsOK        int              `json:"commandsOK,omitempty"`
	Compactions       int              `json:"compactions,omitempty"`
	Pruned            int              `json:"pruned,omitempty"`
	ID                string           `json:"id"`
	Repeat            int              `json:"repeat"`
	Provider          string           `json:"provider"`
	Protocol          string           `json:"protocol"`
	Model             string           `json:"model"`
	Status            string           `json:"status"`
	ErrorType         string           `json:"errorType,omitempty"`
	DurationMillis    int64            `json:"durationMillis"`
	ToolCalls         int              `json:"toolCalls"`
	ToolFailures      int              `json:"toolFailures"`
	ToolRetries       int              `json:"toolRetries"`
	RequestCount      int              `json:"requestCount"`
	Measured          bool             `json:"measured"`
	EstimatedInput    int64            `json:"estimatedInput,omitempty"`
	Usage             core.UsageTotals `json:"usage"`
	PurposeUsage      purposeUsage     `json:"purposeUsage,omitempty"`
	Checks            []checkResult    `json:"checks,omitempty"`
}

type checkResult struct {
	Description  string `json:"description"`
	Passed       bool   `json:"passed"`
	Failure      string `json:"failure,omitempty"`
	MismatchLine int    `json:"mismatchLine,omitempty"`
}

type purposeUsage map[string]core.UsageTotals

func (usage *purposeUsage) add(record core.UsageRecord) {
	if *usage == nil {
		*usage = make(purposeUsage)
	}
	key := string(record.Purpose)
	totals := (*usage)[key]
	totals.AddRequest(record)
	(*usage)[key] = totals
}

func compareReports(baselinePath, candidatePath string, output io.Writer) error {
	baseline, err := readReport(baselinePath)
	if err != nil {
		return err
	}
	candidate, err := readReport(candidatePath)
	if err != nil {
		return err
	}
	if baseline.Version != reportVersion || candidate.Version != reportVersion {
		return errors.New("unsupported tokenbench report version")
	}
	if baseline.Scenario == "overview" || candidate.Scenario == "overview" || baseline.Scenario == "assessment" || candidate.Scenario == "assessment" {
		return compareOverview(baseline, candidate, output)
	}
	if baseline.Suite == "replay" && candidate.Suite == "replay" {
		return compareReplays(baseline, candidate, output)
	}
	if !baseline.matches(candidate) {
		return errors.New("baseline and candidate must share the same suite, fixtures, provider, model, settings and budget")
	}
	if baseline.Suite == "long" {
		if baseline.Scenario != "" {
			return diagnosePair(baseline, candidate, output)
		}
		return compareLong(baseline, candidate, output)
	}
	baseCases, err := indexCases(baseline.Cases)
	if err != nil {
		return err
	}
	candidateCases, err := indexCases(candidate.Cases)
	if err != nil {
		return err
	}
	if len(baseCases) != len(candidateCases) {
		return errors.New("baseline and candidate must contain the same number of case runs")
	}
	baseTokens, candidateTokens := int64(0), int64(0)
	var baseHit, candidateHit, baseMiss, candidateMiss int64
	var baseCalls, candidateCalls, baseRetries, candidateRetries, baseRequests, candidateRequests int
	baseLatency, candidateLatency := make([]int64, 0, len(baseCases)), make([]int64, 0, len(baseCases))
	for key, before := range baseCases {
		after, ok := candidateCases[key]
		if !ok {
			return fmt.Errorf("candidate report is missing case run %s", key)
		}
		if !before.Measured || !after.Measured || !before.CacheMeasured || !after.CacheMeasured {
			return fmt.Errorf("case run %s lacks measured usage; estimated tokens cannot be compared", key)
		}
		if before.RequestCount != after.RequestCount && after.RequestCount > before.RequestCount {
			return fmt.Errorf("case run %s increased model requests from %d to %d", key, before.RequestCount, after.RequestCount)
		}
		if before.Status != "completed" || after.Status != "completed" || before.ErrorType != "" || after.ErrorType != "" {
			return fmt.Errorf("case run %s changed task status (%s -> %s)", key, before.Status, after.Status)
		}
		if before.Contract == "" || before.Contract != after.Contract || len(before.Checks) == 0 || len(before.Checks) != len(after.Checks) {
			return fmt.Errorf("case run %s changed objective checks", key)
		}
		for i, check := range before.Checks {
			if check.Description != after.Checks[i].Description {
				return fmt.Errorf("case run %s changed objective checks", key)
			}
		}
		if failedCheck(before.Checks) {
			return fmt.Errorf("baseline case run %s failed an objective check and cannot establish a quality baseline", key)
		}
		if failedCheck(after.Checks) {
			return fmt.Errorf("case run %s failed an objective candidate check", key)
		}
		baseHit += before.Usage.Cached
		candidateHit += after.Usage.Cached
		baseMiss += before.Usage.Input - before.Usage.Cached
		candidateMiss += after.Usage.Input - after.Usage.Cached
		baseCalls += before.ToolCalls
		candidateCalls += after.ToolCalls
		baseRetries += before.ToolRetries
		candidateRetries += after.ToolRetries
		baseRequests += before.RequestCount
		candidateRequests += after.RequestCount
		baseTokens += before.Usage.Total
		candidateTokens += after.Usage.Total
		baseLatency = append(baseLatency, before.DurationMillis)
		candidateLatency = append(candidateLatency, after.DurationMillis)
	}
	baseP95, candidateP95 := percentile95(baseLatency), percentile95(candidateLatency)
	fmt.Fprintf(output, "profile: %s (%s / %s)\n", baseline.Profile, baseline.Provider, baseline.Model)
	fmt.Fprintf(output, "total tokens: %d -> %d\n", baseTokens, candidateTokens)
	fmt.Fprintf(output, "cached input: %d -> %d\nuncached input: %d -> %d\nrequests: %d -> %d\ntool calls: %d -> %d\nretries: %d -> %d\n", baseHit, candidateHit, baseMiss, candidateMiss, baseRequests, candidateRequests, baseCalls, candidateCalls, baseRetries, candidateRetries)
	fmt.Fprintf(output, "task p95: %d ms -> %d ms\n", baseP95, candidateP95)
	fmt.Fprintf(output, "runs compared: %d\n", len(baseCases))
	if candidateTokens >= baseTokens {
		return errors.New("candidate did not reduce measured total tokens")
	}
	if candidateP95 > baseP95 {
		return errors.New("candidate p95 task latency regressed")
	}
	fmt.Fprintln(output, "automated comparison passed")
	return nil
}

func readReport(path string) (benchmarkReport, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return benchmarkReport{}, err
	}
	var report benchmarkReport
	if err := json.Unmarshal(data, &report); err != nil {
		return benchmarkReport{}, fmt.Errorf("decode report %s: %w", path, err)
	}
	return report, nil
}

func indexCases(cases []caseReport) (map[string]caseReport, error) {
	result := make(map[string]caseReport, len(cases))
	for _, item := range cases {
		key := fmt.Sprintf("%s#%d", item.ID, item.Repeat)
		if _, exists := result[key]; exists {
			return nil, fmt.Errorf("duplicate case run %s", key)
		}
		result[key] = item
	}
	return result, nil
}

func failedCheck(checks []checkResult) bool {
	for _, check := range checks {
		if !check.Passed {
			return true
		}
	}
	return false
}

func percentile95(values []int64) int64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]int64(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	index := int(math.Ceil(float64(len(sorted))*0.95)) - 1
	return sorted[index]
}

func (r benchmarkReport) matches(other benchmarkReport) bool {
	return r.Version == reportVersion && other.Version == r.Version && r.Contract != "" && r.Contract == other.Contract &&
		r.Scenario == other.Scenario && r.PruneFirst == other.PruneFirst && r.Suite == other.Suite && r.Paired == other.Paired && r.Live == other.Live && r.Repeats == other.Repeats &&
		r.TokenBudget == other.TokenBudget && r.TimeoutSeconds == other.TimeoutSeconds &&
		r.Profile == other.Profile && r.Provider == other.Provider && r.Protocol == other.Protocol &&
		r.Model == other.Model && r.Reasoning == other.Reasoning
}

func saveReport(path string, r benchmarkReport) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".lune-report-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")
	if err = enc.Encode(r); err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if r.Suite == "long" {
		// Persist admission before a possibly billable request.
		return publishLongReport(file.Name(), path)
	}
	return os.Rename(file.Name(), path)
}

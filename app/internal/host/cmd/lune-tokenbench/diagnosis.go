package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/cachewire"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// The diagnostic report records what was observable, never prompt text,
// reasoning, file contents, command lines or account identifiers.
type turnEvidence struct {
	ReminderSkipped      bool                 `json:"verificationSkippedBudget,omitempty"`
	VerificationPrompted bool                 `json:"verificationPrompted,omitempty"`
	VerificationGap      string               `json:"verificationGap,omitempty"`
	InitialFailure       bool                 `json:"initialFailure,omitempty"`
	Answer               *answerScore         `json:"answer,omitempty"`
	NotObserved          []string             `json:"notObserved,omitempty"`
	RawHistory           bool                 `json:"rawHistory,omitempty"`
	SummarySeen          bool                 `json:"summarySeen,omitempty"`
	FactsPresent         int                  `json:"factsPresent,omitempty"`
	ToolBytes            int                  `json:"toolBytes,omitempty"`
	Turn                 int                  `json:"turn"`
	Reopened             bool                 `json:"reopened"`
	Status               string               `json:"status"`
	Millis               int64                `json:"millis"`
	Main                 int                  `json:"mainRequests"`
	WithInstruction      int                  `json:"withCurrentInstruction"`
	OldAtStart           bool                 `json:"oldFeeLiteralAtStart"`
	NewAtStart           bool                 `json:"newFeeLiteralAtStart"`
	NewSeen              bool                 `json:"newFeeLiteralSeen"`
	ToolCalls            int                  `json:"toolCalls"`
	ToolFailures         int                  `json:"toolFailures"`
	ToolRetries          int                  `json:"toolRetries"`
	SuccessfulRetries    int                  `json:"successfulRetries"`
	Reads                int                  `json:"readCalls"`
	RepeatedReads        int                  `json:"repeatedReads"`
	ChangedReads         int                  `json:"changedReads"`
	AuditReads           int                  `json:"latestAuditReads"`
	EvidenceReturned     bool                 `json:"newFeeReturnedByTool"`
	Commands             int                  `json:"commands"`
	FailedCommands       int                  `json:"failedCommands"`
	LastExit             *int                 `json:"lastExitCode,omitempty"`
	Tests                []testStatus         `json:"submittedTests,omitempty"`
	Verified             bool                 `json:"commandVerified"`
	Compactions          []compactionEvidence `json:"compactions,omitempty"`
}

type compactionEvidence struct {
	Strategy string `json:"strategy"`
	Before   int64  `json:"beforeTokens"`
	After    int64  `json:"afterTokens"`
}

// Selected trials use a single lead agent with a custom compactor. No
// background calls or delegated requests may race the per-turn observer.
type trialTrace struct {
	overview, recall bool
	evidence         map[string]bool
	live             bool
	blocked          *model.RequestError
	turn             *turnEvidence
	instruction      string
	reads            readHistory
	prefixes         map[string]cachewire.Prefix
}

func (t *trialTrace) begin(turn *turnEvidence, instruction string) {
	t.turn, t.instruction = turn, instruction
	if t.reads == nil {
		t.reads = make(readHistory)
	}
}

func (t *trialTrace) finish(ms int64, status core.TaskStatus) {
	t.turn.Millis = ms
	t.turn.Status = string(status)
}

func (t *trialTrace) recordInput(ctx context.Context, req model.ModelRequest) {
	if t.turn == nil || req.Input == nil || modelruntime.UsagePurposeFromContext(ctx) == modelruntime.UsagePurposeCompaction {
		return
	}
	d := t.turn
	d.Main++
	if items := req.Input.Items; len(items) > 0 {
		if last, ok := items[len(items)-1].(model.InputMessage); ok && last.Role == model.RoleDeveloper && last.Content.Text != nil && *last.Content.Text == verificationReminder {
			d.VerificationPrompted = true
		}
	}
	if t.recall && d.Main == 1 {
		raw, _ := json.Marshal(req.Input)
		text := string(raw)
		d.RawHistory = hasFixtureHistory(text)
		d.SummarySeen = strings.Contains(text, "Earlier conversation summary:")
		for _, part := range strings.Split(retentionFacts, "|") {
			if strings.Contains(text, part) {
				d.FactsPresent++
			}
		}
	}
	var current bool
	oldFee, newFee := false, false
	for _, item := range req.Input.Items {
		var text string
		switch v := item.(type) {
		case model.InputMessage:
			if v.Content.Text != nil {
				text = *v.Content.Text
			}
			for _, part := range v.Content.Parts {
				switch p := part.(type) {
				case model.InputText:
					text += p.Text
				case model.OutputText:
					text += p.Text
				}
			}
			if v.Role == model.RoleUser {
				current = strings.Contains(text, t.instruction)
			}
		case model.InputFunctionCallOutput:
			if v.Output.Text != nil {
				text = *v.Output.Text
			}
		}
		oldFee = oldFee || strings.Contains(text, oldFeeRule)
		newFee = newFee || strings.Contains(text, revisedFee)
	}
	if current {
		d.WithInstruction++
	}
	if d.Main == 1 {
		d.OldAtStart, d.NewAtStart = oldFee, newFee
	}
	d.NewSeen = d.NewSeen || newFee
}

// Compare only the returned text of successful reads of the same range.
// A match says nothing about other ranges or whether a new read is required
// for an edit. The digests are local diagnostics, never a tool result cache.
type readHistory map[string]string

func (h readHistory) observe(call model.InputFunctionCall, out model.InputFunctionCallOutput) (path string, repeated, changed bool) {
	var args struct {
		Path  string
		Start int `json:"start_line"`
		Limit int
	}
	if call.Name != "read_file" || json.Unmarshal([]byte(call.Arguments), &args) != nil || args.Path == "" {
		return "", false, false
	}
	args.Path = filepath.Clean(args.Path)
	if !completedRead(out) || out.Output.Text == nil || len(out.Output.Parts) != 0 {
		return args.Path, false, false
	}
	if args.Start == 0 {
		args.Start = 1
	}
	key, digest := fingerprint(args), fingerprint(*out.Output.Text)
	previous, seen := h[key]
	h[key] = digest
	return args.Path, seen && previous == digest, seen && previous != digest
}

// Only newly committed output pairs from this execution count as rereads.
// Imported history can contain the same provider call ID many times.
func (t *trialTrace) observeTranscript(saved core.Session, execution string) error {
	entries, err := saved.Timeline()
	if err != nil {
		return err
	}
	calls := map[string]model.InputFunctionCall{}
	for _, entry := range entries {
		if execution == "" || entry.ExecutionID != execution {
			continue
		}
		item, err := model.DecodeInputItem(entry.Item)
		if err != nil {
			return err
		}
		switch v := item.(type) {
		case model.InputFunctionCall:
			calls[entry.ID] = v
		case model.InputFunctionCallOutput:
			call, ok := calls[entry.CallEntryID]
			if !ok || v.Status == model.ToolCallSkipped {
				continue
			}
			if v.Output.Text != nil {
				t.turn.ToolBytes += len(*v.Output.Text)
				if t.overview {
					t.observeOverview(*v.Output.Text)
				}
			}
			v.Outcome = entry.Outcome
			if completedRead(v) && v.Output.Text != nil && strings.Contains(*v.Output.Text, revisedFee) {
				t.turn.EvidenceReturned = true
			}
			path, repeated, changed := t.reads.observe(call, v)
			if path == "" {
				continue
			}
			t.turn.Reads++
			if filepath.Base(path) == "audit-2.log" {
				t.turn.AuditReads++
			}
			if repeated {
				t.turn.RepeatedReads++
			}
			if changed {
				t.turn.ChangedReads++
			}
		}
	}
	return nil
}

type traceProvider struct {
	model.Provider
	trace *trialTrace
}

func (p traceProvider) PromptCacheCapabilities(m model.ModelProfile) model.PromptCacheCapabilities {
	if inner, ok := p.Provider.(model.PromptCacheProvider); ok {
		return inner.PromptCacheCapabilities(m)
	}
	return model.PromptCacheCapabilities{}
}

func (p traceProvider) CreateResponse(ctx context.Context, r model.ModelRequest, m model.ModelProfile) (*model.ModelResponse, error) {
	if p.trace.blocked != nil {
		return nil, p.trace.blocked
	}
	p.trace.recordInput(ctx, r)
	return p.trace.observeResponse(p.Provider.CreateResponse(ctx, r, m))
}

func (p traceProvider) StreamResponse(ctx context.Context, r model.ModelRequest, m model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	if p.trace.blocked != nil {
		return nil, p.trace.blocked
	}
	p.trace.recordInput(ctx, r)
	return p.trace.observeResponse(p.Provider.StreamResponse(ctx, r, m, emit))
}

// Reject uncertain usage at the provider boundary, including summaries.
// Waiting for the turn to finish could admit another billable request.
func (t *trialTrace) observeResponse(r *model.ModelResponse, err error) (*model.ModelResponse, error) {
	if !t.live {
		return r, err
	}
	if err != nil {
		t.blocked = &model.RequestError{Category: model.ErrorUnknown}
		var failure *model.RequestError
		if errors.As(err, &failure) {
			t.blocked.Category, t.blocked.StatusCode = failure.Category, failure.StatusCode
		}
		if t.blocked.Category == model.ErrorProtocol && r != nil && r.Status == "incomplete" {
			t.blocked.Code = "incomplete_response"
			if r.IncompleteDetails != nil && r.IncompleteDetails.Reason == "max_output_tokens" {
				t.blocked.Code = "max_output_tokens"
			}
		}
		return r, err
	}
	if r != nil {
		u := r.Usage
		if u.InputTokens > 0 && u.OutputTokens >= 0 && u.TotalTokens <= caseBudget && u.InputTokens <= u.TotalTokens && u.OutputTokens <= u.TotalTokens-u.InputTokens {
			return r, nil
		}
	}
	t.blocked = &model.RequestError{Category: model.ErrorProtocol, Code: "unverified_usage"}
	return r, t.blocked
}

func (t *trialTrace) attach(cfg *core.Config, name string) {
	if p := cfg.ModelProviders[name]; p != nil {
		if login, ok := p.(*loginProvider); ok {
			login.trace = t
		}
		cfg.ModelProviders[name] = traceProvider{p, t}
		return
	}
	protocol := cfg.ProjectConfig.Models.Providers[name].Protocol
	for i, adapter := range cfg.ProtocolAdapters {
		if adapter.Protocol != protocol {
			continue
		}
		create := adapter.NewProvider
		cfg.ProtocolAdapters[i].NewProvider = func(name string, c model.ProviderConfig) (model.Provider, error) {
			provider, err := create(name, c)
			if err != nil {
				return nil, err
			}
			traced := traceProvider{provider, t}
			// Keep both the adapter's optional compaction implementation and
			// the endpoint's narrower capability declaration intact.
			if compact, ok := provider.(model.CompactionProvider); ok {
				if caps, ok := provider.(model.ProtocolCapabilityProvider); ok {
					return struct {
						traceProvider
						model.CompactionProvider
						model.ProtocolCapabilityProvider
					}{traced, compact, caps}, nil
				}
				return struct {
					traceProvider
					model.CompactionProvider
				}{traced, compact}, nil
			}
			return traced, nil
		}
	}
}

func (t *trialTrace) recordPrefix(ctx context.Context, prefix cachewire.Prefix) {
	if t == nil || !prefix.Observed {
		return
	}
	if t.prefixes == nil {
		t.prefixes = make(map[string]cachewire.Prefix)
	}
	t.prefixes[modelruntime.RequestTraceFromContext(ctx).ID] = prefix
}

func hiddenVerdict(checks []checkResult, turn int) string {
	i := 2*turn - 1
	if i < 1 || i >= len(checks) || !checks[i-1].Passed || checks[i].Description != fmt.Sprintf("turn %d hidden CLI cases", turn) {
		return "not_run"
	}
	if checks[i].Passed {
		return "passed"
	}
	switch checks[i].Failure {
	case "execution_failed", "output_truncated", "output_mismatch":
		return checks[i].Failure
	}
	return "failed"
}

func turnCosts(attempts []attemptReport, n int) (string, string) {
	var total, uncached int64
	knownCache := true
	for _, a := range attempts {
		if a.Turn != n {
			continue
		}
		if !a.Measured {
			return "unknown", "unknown"
		}
		total += a.Usage.TotalTokens
		knownCache = knownCache && a.CacheMeasured
		uncached += a.Usage.InputTokens - a.Usage.InputTokensDetails.CachedTokens
	}
	if total == 0 {
		return "unknown", "unknown"
	}
	if !knownCache {
		return fmt.Sprint(total), "unknown"
	}
	return fmt.Sprint(total), fmt.Sprint(uncached)
}

// A filtered comparison is descriptive. It cannot pass the full-suite
// decision gate, even when every individual check passes.
func diagnosePair(a, b benchmarkReport, out io.Writer) error {
	tasks, err := selectedScenarios(a.Scenario)
	if err != nil || a.Scenario == "" || !a.matches(b) || !a.Paired || a.Strategy != "baseline" || b.Strategy != "prune" ||
		a.Repeats < 1 || len(a.Cases) != a.Repeats || len(b.Cases) != a.Repeats || a.TokenBudget != caseBudget || a.TimeoutSeconds != int64(caseTimeout.Seconds()) {
		return errors.New("diagnosis requires a matching selected pair")
	}
	fmt.Fprintf(out, "Diagnostic only | %s | %s | live=%t\n", a.Scenario, a.Model, a.Live)
	var invalid []error
	for _, r := range []benchmarkReport{a, b} {
		for i, c := range r.Cases {
			if c.ID != r.Scenario || c.Repeat != i+1 || c.Contract != fingerprint(tasks[0]) || c.Runner == "" || c.Runner != a.Cases[0].Runner || c.Admission != a.Cases[0].Admission {
				return errors.New("mismatched trial or build")
			}
			if r.Live {
				if err := r.verifyCase(c, tasks[0]); err != nil {
					invalid = append(invalid, fmt.Errorf("%s: %w", r.Strategy, err))
				}
			}
			if len(c.Diagnostics) != c.Turns || c.Turns == 0 {
				return errors.New("missing per-turn evidence")
			}
			total, uncached := "unknown", "unknown"
			if c.Measured {
				total = fmt.Sprint(c.Usage.Total)
			}
			if c.Measured && c.CacheMeasured {
				uncached = fmt.Sprint(c.Usage.Input - c.Usage.Cached)
			}
			fmt.Fprintf(out, "%s #%d | passed=%t | status=%s | tokens=%s | uncached=%s | %d ms\n", r.Strategy, c.Repeat, c.passed(), c.Status, total, uncached, c.DurationMillis)
			if c.ErrorType != "" {
				fmt.Fprintf(out, "  stopped | reason=%q | compaction=%q\n", c.ErrorType, c.CompactionFailure)
			}
			for j, d := range c.Diagnostics {
				if d.Turn != j+1 || d.Reopened != (tasks[0].Restart && j == 1) {
					return errors.New("inconsistent turn evidence")
				}
				total, uncached := turnCosts(c.Attempts, d.Turn)
				fmt.Fprintf(out, "  turn %d | %s | hidden=%s | verified=%t | reopened=%t | tokens=%s | uncached=%s | %d ms\n", d.Turn, d.Status, hiddenVerdict(c.Checks, d.Turn), d.Verified, d.Reopened, total, uncached, d.Millis)
				if d.VerificationPrompted || d.ReminderSkipped || d.VerificationGap != "" {
					fmt.Fprintf(out, "    verification reminder=%t | skipped for budget=%t | remaining gap=%q\n", d.VerificationPrompted, d.ReminderSkipped, d.VerificationGap)
				}
				if k := 2*d.Turn - 1; k < len(c.Checks) && c.Checks[k].MismatchLine > 0 {
					fmt.Fprintf(out, "    first mismatching output line=%d\n", c.Checks[k].MismatchLine)
				}
				fmt.Fprintf(out, "    instruction %d/%d | old/new at start=%t/%t | audit reads %d | evidence returned=%t | repeated reads %d | changed reads %d | successful retries %d/%d | commands %d\n", d.WithInstruction, d.Main, d.OldAtStart, d.NewAtStart, d.AuditReads, d.EvidenceReturned, d.RepeatedReads, d.ChangedReads, d.SuccessfulRetries, d.ToolRetries, d.Commands)
				for _, compaction := range d.Compactions {
					fmt.Fprintf(out, "    %s | %d -> %d context tokens\n", compaction.Strategy, compaction.Before, compaction.After)
				}
			}
		}
	}
	return errors.Join(invalid...)
}

func hasFixtureHistory(text string) bool {
	return strings.Contains(text, historyMarker+"094") && strings.Contains(text, historyMarker+"096")
}

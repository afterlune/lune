package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/afterlune/lune/app/internal/host/internal/contextengine"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

const (
	compactSummaryMaxTokens = int64(8192)
	compactSummaryAttempts  = 2
)

// CompactionOptions configures one compaction pass. Force compacts even when the
// request is below the threshold (manual /compact and overflow recovery).
type CompactionOptions struct {
	ContextWindow       int64
	ReserveOutputTokens int64
	Ratio               float64
	MeasuredInputTokens int64
	Force               bool
	Reason              string
}

// CompactionResult describes what one compaction pass changed.
type CompactionResult struct {
	Items          []model.InputItem `json:"-"`
	Turns          int               `json:"turns"`
	Before         int64             `json:"before_tokens"`
	After          int64             `json:"after_tokens"`
	Threshold      int64             `json:"threshold_tokens"`
	Backend        string            `json:"backend,omitempty"`
	Strategy       string            `json:"strategy"`
	Fallback       string            `json:"fallback,omitempty"`
	FallbackReason string            `json:"-"`
	Compacted      bool              `json:"compacted"`
}

// SummarizeFunc executes a prepared summary request. Automatic compaction wraps
// agent sendModel; manual compaction wraps the responder's retry path.
type SummarizeFunc func(ctx context.Context, request model.ModelRequest) (string, error)

// CompactHistory applies the shared local compaction engine to one request: keep
// the recent working tail, summarize oversized completed tool outputs in place,
// and replace older history with a structured handoff. Callers own events and
// history commit.
func CompactHistory(ctx context.Context, request model.ModelRequest, opts CompactionOptions, summarize SummarizeFunc) (CompactionResult, error) {
	before := modelruntime.EstimateInputTokens(request)
	if opts.MeasuredInputTokens > before {
		before = opts.MeasuredInputTokens
	}
	threshold := contextengine.Threshold(opts.ContextWindow, opts.ReserveOutputTokens, opts.Ratio, before, opts.Force)
	if threshold == 0 {
		return CompactionResult{}, errors.New("context compaction has no available input-token budget")
	}
	result := CompactionResult{Before: before, Threshold: threshold, Backend: "local"}
	if !opts.Force && before < threshold {
		return result, nil
	}
	usable := opts.ContextWindow - opts.ReserveOutputTokens
	if usable <= 0 {
		usable = threshold
	}
	plan, err := contextengine.PlanLocal(request, usable, before)
	if err != nil {
		return result, err
	}
	compacted, after, summaryErr := summarizeCandidate(ctx, request, plan, opts, summarize)
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if len(compacted) > 0 && after <= plan.Hard && after < plan.Before {
		result.Items = compacted
		result.After = after
		result.Turns = plan.Turns
		result.Strategy = "summary"
		result.Compacted = true
		if after > plan.Target {
			result.Fallback = "above_target"
			result.FallbackReason = fmt.Sprintf("local compaction reached %d tokens, above the %d-token target", after, plan.Target)
		}
		if summaryErr != nil {
			result.Fallback = "above_target"
			result.FallbackReason = summaryErr.Error()
		}
		return result, nil
	}
	if summaryErr == nil {
		summaryErr = fmt.Errorf("context compaction did not reduce the request below its hard budget (%d/%d tokens)", after, plan.Hard)
	}
	result.After = after
	return result, summaryErr
}

func summarizeCandidate(ctx context.Context, request model.ModelRequest, plan contextengine.Plan, opts CompactionOptions, summarize SummarizeFunc) ([]model.InputItem, int64, error) {
	offset := len(plan.Prefix) + len(plan.Head)
	targets := contextengine.SummaryTargets(plan.Tail, offset, contextengine.LargeToolOutputTokens)
	if len(plan.Head) == 0 && len(targets) == 0 {
		targets = contextengine.SummaryTargets(plan.Tail, offset, 1024)
	}
	working := make([]model.InputItem, 0, len(plan.Prefix)+len(plan.Head)+len(plan.Tail))
	working = append(working, plan.Prefix...)
	working = append(working, plan.Head...)
	retained := missingHostMessages(plan.Head, plan.Tail)
	if len(targets) > 0 {
		working = append(working, plan.Tail...)
	}
	var bestItems []model.InputItem
	bestEstimate := plan.Before
	summary, err := summarizeBatches(ctx, request, working, opts, targets, summarize)
	if err != nil {
		return nil, bestEstimate, err
	}
	for attempt := 0; attempt < compactSummaryAttempts; attempt++ {
		tail := applyToolOutputSummaries(plan.Tail, offset, summary.ToolResults)
		candidate := make([]model.InputItem, 0, len(plan.Prefix)+2+len(retained)+len(plan.Tail))
		candidate = append(candidate, plan.Prefix...)
		candidate = append(candidate, model.InputMessage{
			Role:    model.RoleAssistant,
			Content: model.NewMessageText("Earlier conversation summary:\n" + summary.Handoff),
		})
		candidate = append(candidate, retained...)
		candidate = append(candidate, tail...)
		after := modelruntime.EstimateInputTokens(withInput(request, candidate))
		if after < bestEstimate {
			bestItems = candidate
			bestEstimate = after
		}
		if after <= plan.Target {
			return candidate, after, nil
		}
		if contextengine.RangeTokens(tail) >= plan.Target {
			break
		}
		if attempt+1 < compactSummaryAttempts {
			raw := summary.Handoff
			var keys []string
			if len(summary.ToolResults) > 0 {
				data, err := json.Marshal(summary)
				if err != nil {
					return nil, bestEstimate, err
				}
				raw = string(data)
				for key := range summary.ToolResults {
					keys = append(keys, key)
				}
			}
			prior := []model.InputItem{model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(raw)}}
			followup := buildSummaryRequest(request, prior, true, opts.ContextWindow, opts.ReserveOutputTokens, keys)
			if limit := summaryInputLimit(opts.ContextWindow, opts.ReserveOutputTokens); limit > 0 && modelruntime.EstimateInputTokens(followup) > limit {
				break
			}
			condensed, err := summarize(ctx, followup)
			if err != nil {
				return nil, bestEstimate, err
			}
			summary, err = decodeCompactionSummary(condensed, keys)
			if err != nil {
				return nil, bestEstimate, err
			}
		}
	}
	if len(bestItems) == 0 {
		return nil, bestEstimate, errors.New("summary did not reduce the estimated context")
	}
	return bestItems, bestEstimate, fmt.Errorf("context remains above the %d-token target after %d summary passes (%d tokens)", plan.Target, compactSummaryAttempts, bestEstimate)
}

// normalizeCompactionResult populates default metrics and backend metadata on
// results returned by custom ContextCompactor implementations.
func normalizeCompactionResult(request model.ModelRequest, before, threshold int64, result CompactionResult) CompactionResult {
	if result.Backend == "" {
		result.Backend = "custom"
	}
	if result.Before == 0 {
		result.Before = before
	}
	if result.Threshold == 0 {
		result.Threshold = threshold
	}
	if result.Compacted && result.After == 0 && len(result.Items) > 0 {
		result.After = modelruntime.EstimateInputTokens(withInput(request, result.Items))
	}
	return result
}

func (a *Agent) prepareCompaction(ctx context.Context, state State, request model.ModelRequest, reason string, force bool) (State, model.ModelRequest, bool, error) {
	if !state.AutoCompact && !force {
		return state, request, false, nil
	}
	if _, ok := a.options.Compactor.(ContextCompactionTrigger); state.ContextWindow <= 0 && !force && !ok {
		if !state.CompactionWarningEmitted {
			a.notifyCompaction(ContextCompactionEvent{Stage: "skipped", Backend: "local", Reason: reason, Error: errors.New("contextWindow is unset or disabled; automatic compaction is waiting for a positive window")})
			state.CompactionWarningEmitted = true
		}
		return state, request, false, nil
	}
	req := ContextCompactionRequest{
		Request: request, ContextWindow: state.ContextWindow, ReserveOutputTokens: state.ReserveOutputTokens,
		Ratio: contextengine.Ratio(state.AutoCompactThreshold), MeasuredInputTokens: state.LastRequest.InputTokens,
		HostContext: state.HostContext, Force: force, Reason: reason,
		Summarize: func(ctx context.Context, r model.ModelRequest) (string, error) {
			return a.sendSummaryRequest(ctx, state, r)
		},
	}
	policy := compactionPolicy(req, state.Compaction, state.LastRequest.InputOverhead, a.options.Compactor != nil)
	policy.FirstRound = state.ToolRounds == 0
	if minimum := policy.Support.InlineMinimum; !policy.Custom && !force && policy.Threshold < minimum {
		policy.Support.InlineMinimum = 0
		state.Compaction = policy.Support
		a.notifyCompaction(ContextCompactionEvent{Stage: "fallback", Backend: "server", Threshold: policy.Threshold, Error: fmt.Errorf("server compaction requires a threshold of at least %d tokens", minimum)})
	}
	decision := policy.Decide(request)
	if decision.Inline {
		request.ContextManagement = model.ServerCompaction(policy.Threshold)
		return state, request, false, nil
	}
	if candidate, ok := a.takeBackgroundCompaction(ctx, state, request, policy.Before, policy.Threshold, force); ok {
		a.notifyCompaction(ContextCompactionEvent{Stage: "started", Backend: "local", Reason: "background", BeforeTokens: policy.Before, Threshold: policy.Threshold})
		return a.applyCompactionResult(ctx, state, request, "background", candidate)
	}
	if !force {
		if trigger, ok := a.options.Compactor.(ContextCompactionTrigger); ok {
			if !trigger.ShouldCompact(req) {
				return state, request, false, nil
			}
		} else if policy.Before < policy.Threshold {
			return state, request, false, nil
		}
	}
	result, err := a.runCompaction(ctx, state.RunID, req, policy, decision)
	if result.Fallback == FallbackUnsupported {
		state.Compaction.Explicit = false
	}
	if err != nil {
		a.notifyCompaction(ContextCompactionEvent{Stage: "failed", Backend: result.Backend, Reason: reason, BeforeTokens: policy.Before, Threshold: policy.Threshold, Error: err})
		return state, request, false, err
	}
	return a.applyCompactionResult(ctx, state, request, reason, result)
}

// The runtime commits this candidate and publishes the terminal event only
// after the conversation write succeeds.
func (a *Agent) CompactManual(ctx context.Context, runID string, opts TaskOptions, base model.ModelRequest) (CompactionResult, error) {
	view := a.requestView()
	request, state := view.manualCompactionRequest(ctx, runID, opts, base)
	req := ContextCompactionRequest{
		Request: request, ContextWindow: opts.ContextWindow, ReserveOutputTokens: opts.ReserveOutputTokens,
		Ratio: opts.AutoCompactThreshold, HostContext: opts.Conversation.HostContext, Force: true, Reason: "manual",
	}
	req.Summarize = func(ctx context.Context, r model.ModelRequest) (string, error) {
		if err := PrepareSummary(&r, opts.ContextWindow, opts.ReserveOutputTokens); err != nil {
			return "", err
		}
		response, err := a.RetryResponse(modelruntime.WithUsagePurpose(ctx, modelruntime.UsagePurposeCompaction), a.requester, r)
		if err != nil {
			return "", err
		}
		return SummaryText(response)
	}
	policy := compactionPolicy(req, a.options.Compaction, 0, a.options.Compactor != nil)
	decision := policy.Decide(request)
	if request.Input == nil || len(request.Input.Items) == 0 || !policy.Custom && (len(request.Input.Items) < 2 || decision.Head == nil && contextengine.UserTurns(request.Input) <= 1) {
		return CompactionResult{Backend: decision.Backend}, nil
	}
	result, err := view.runCompaction(ctx, runID, req, policy, decision)
	if err != nil || !result.Compacted {
		return result, err
	}
	_, err = view.restoreCompaction(ctx, state, request, &result)
	return result, err
}

func compactionPolicy(req ContextCompactionRequest, support model.CompactionSupport, overhead int64, custom bool) contextengine.Policy {
	before := max(req.MeasuredInputTokens, modelruntime.EstimateInputTokens(req.Request)+overhead)
	return contextengine.Policy{
		Support: support, Custom: custom, Manual: req.Reason == "manual", Overflow: req.Reason == "overflow",
		Before: before, Overhead: overhead, Usable: req.ContextWindow - req.ReserveOutputTokens,
		Threshold: contextengine.Threshold(req.ContextWindow, req.ReserveOutputTokens, req.Ratio, before, req.Force),
	}
}

const FallbackUnsupported = "server_unsupported"

func (r CompactionResult) FallbackBackend() string {
	if r.Fallback == "" {
		return ""
	}
	if r.Fallback == FallbackUnsupported {
		return "server"
	}
	return r.Backend
}

func (a *Agent) runCompaction(ctx context.Context, runID string, req ContextCompactionRequest, p contextengine.Policy, d contextengine.Decision) (CompactionResult, error) {
	if err := ctx.Err(); err != nil {
		return CompactionResult{Backend: d.Backend}, err
	}
	started := time.Now()
	a.notifyCompaction(ContextCompactionEvent{Stage: "started", Backend: d.Backend, Reason: req.Reason, BeforeTokens: p.Before, Threshold: p.Threshold})
	var result CompactionResult
	var err error
	switch {
	case p.Custom:
		result, err = a.options.Compactor.Compact(ctx, req)
		result = normalizeCompactionResult(req.Request, p.Before, p.Threshold, result)
	case d.Head != nil:
		callCtx := ctx
		if p.Manual {
			var cancel context.CancelFunc
			callCtx, cancel = a.manualRequestContext(ctx)
			defer cancel()
		}
		result, err = a.compactWindow(callCtx, runID, req.Request, d, p.Before)
		result.Threshold = p.Threshold
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	unsupported := d.Head != nil && errors.Is(err, model.ErrCompactionUnsupported)
	if d.Backend == "local" || unsupported {
		cause := err
		result, err = CompactHistory(ctx, req.Request, CompactionOptions{
			ContextWindow: req.ContextWindow, ReserveOutputTokens: req.ReserveOutputTokens,
			Ratio: req.Ratio, MeasuredInputTokens: p.Before, Force: req.Force, Reason: req.Reason,
		}, req.Summarize)
		if unsupported {
			result.Fallback = FallbackUnsupported
			result.FallbackReason = strings.TrimSpace(cause.Error() + " " + result.FallbackReason)
		}
	}
	if err != nil && a.options.Logger != nil {
		a.options.Logger.Warn("context compaction failed", "backend", result.Backend, "reason", req.Reason, "before_tokens", p.Before, "threshold", p.Threshold, "failure", model.CompactionFailureReason(err), "duration", time.Since(started))
	}
	return result, err
}

// Assemble on a private slice. Declarations and host instructions can
// outweigh the savings of a checkpoint. Only publish the finalized size.
func (a *Agent) restoreCompaction(ctx context.Context, state State, request model.ModelRequest, result *CompactionResult) (model.ModelRequest, error) {
	result.Compacted = false

	if result.Backend != "local" {
		result.Items = append(missingHostMessages(state.History.Items, result.Items), result.Items...)
	}

	state.History = *model.NewResponseInputItems(result.Items...)
	state.LastRequest.Compacted = true
	if state.AppendOnlyTools {
		mode := a.permissionMode(state)
		a.ensureToolAdditions(ctx, &state, mode)
		tools, names, err := a.requestTools(ctx, state, mode, true)
		if err != nil {
			return request, err
		}
		if request.Tools == nil {
			request.Tools = tools
		}
		request.ToolChoice = appendOnlyToolChoice(&state.History, names)
	}
	request.Input = &state.History
	result.Items = state.History.Items
	result.After = modelruntime.EstimateInputTokens(request)
	if state.ContextWindow > 0 {
		if err := contextengine.CheckBudget(request.Model, result.After, state.ContextWindow, state.ReserveOutputTokens); err != nil {
			return request, err
		}
	}
	if result.After >= result.Before && (result.Backend == "server" || result.Backend == "local" && result.Before > 0) {
		return request, errors.New("restored context did not reduce the request")
	}
	result.Compacted = true
	return request, nil
}

func (a *Agent) applyCompactionResult(ctx context.Context, state State, request model.ModelRequest, reason string, result CompactionResult) (State, model.ModelRequest, bool, error) {
	if !result.Compacted {
		a.notifyCompaction(ContextCompactionEvent{Stage: "skipped", Backend: result.Backend, Reason: reason, BeforeTokens: result.Before})
		return state, request, false, nil
	}
	updated, err := a.restoreCompaction(ctx, state, request, &result)
	if err != nil {
		a.notifyCompaction(ContextCompactionEvent{Stage: "failed", Backend: result.Backend, Reason: reason, BeforeTokens: result.Before, AfterTokens: result.After, Threshold: result.Threshold, Error: err})
		return state, request, false, err
	}
	if result.Fallback != "" {
		a.notifyCompaction(ContextCompactionEvent{
			Stage: "fallback", Backend: result.FallbackBackend(), Reason: reason,
			BeforeTokens: result.Before, AfterTokens: result.After, Threshold: result.Threshold,
			Turns: result.Turns, Error: errors.New(result.FallbackReason),
		})
	}
	// A rewritten window cannot attest that the last tool batch survived.
	if result.Backend != "local" {
		state.Private.Pending = nil
	}
	state.prefix.Context.Count = 0
	request = updated
	state.History = *request.Input
	state.LastRequest.Compacted = true
	state.LastRequest.Compaction = nil
	state.LastRequest.InputTokens = 0
	state.LastRequest.InputOverhead = 0
	a.notifyCompaction(ContextCompactionEvent{
		Stage: "completed", Backend: result.Backend, Reason: reason, Strategy: result.Strategy,
		BeforeTokens: result.Before, AfterTokens: result.After, Threshold: result.Threshold, Turns: result.Turns,
	})
	if a.options.Logger != nil {
		// Without this line a log reader cannot tell that the larger input_tokens
		// seen earlier belongs to a request from before this compaction.
		a.options.Logger.Info("context compacted",
			"backend", result.Backend, "reason", reason, "strategy", result.Strategy,
			"before_tokens", result.Before, "after_tokens", result.After,
			"threshold", result.Threshold, "turns", result.Turns, "fallback", result.Fallback)
	}
	return state, request, true, nil
}

func withInput(request model.ModelRequest, items []model.InputItem) model.ModelRequest {
	request.Input = model.NewResponseInputItems(items...)
	return request
}

type compactionSummary struct {
	Handoff     string            `json:"handoff"`
	ToolResults map[string]string `json:"tool_results,omitempty"`
}

func buildSummaryRequest(request model.ModelRequest, prefix []model.InputItem, condense bool, contextWindow, reserve int64, toolOutputIDs []string) model.ModelRequest {
	directive := "Write only a concise handoff summary. Preserve goals, user constraints and preferences, progress, decisions, files, commands, test results, and key IDs."
	if condense {
		directive = "Further condense the earlier conversation summary below. Preserve the user's requests, goals, constraints, decisions, unresolved work, and key code facts. Output only a concise factual summary."
	}
	if len(toolOutputIDs) > 0 {
		ids, _ := json.Marshal(toolOutputIDs)
		if condense {
			directive = "Further condense the earlier JSON handoff summary below. Preserve its `handoff` and `tool_results` object, every supplied call ID, and each concise result summary. Output only valid JSON with string field `handoff` and string-map field `tool_results`."
		} else {
			directive += "\nFor large completed tool outputs, also provide one concise result summary per requested call ID. Output only valid JSON with string field `handoff` and string-map field `tool_results`; include every requested call ID and no others. The handoff should avoid repeating the detailed tool results. Requested call IDs: " + string(ids)
		}
	}
	directive += "\n" + model.HandoffRules
	// Reuse the routed request prefix and append the directive as a trailing user
	// message so providers with prefix caching can serve the warm prefix.
	summaryItems := make([]model.InputItem, 0, len(prefix)+1)
	summaryItems = append(summaryItems, prefix...)
	summaryItems = append(summaryItems, model.InputMessage{
		Role:    model.RoleUser,
		Content: model.NewMessageText(directive),
	})
	maxTokens := summaryOutputLimit(contextWindow, reserve)
	summaryRequest := model.ModelRequest{
		Model:           request.Model,
		Input:           model.NewResponseInputItems(summaryItems...),
		Instructions:    request.Instructions,
		Reasoning:       request.Reasoning,
		MaxOutputTokens: &maxTokens,
	}
	summaryRequest.Tools = request.Tools
	summaryRequest.ToolChoice = summaryToolChoice(request.Tools)
	if hint := request.PromptCache; hint != nil {
		// Share cache routing but never take over the main WebSocket continuation.
		cache := model.PromptCacheHint{Key: hint.Key}
		if hint.PrefixItems > 0 && request.Input != nil && len(prefix) <= len(request.Input.Items) &&
			requestFingerprint(prefix) == requestFingerprint(request.Input.Items[:len(prefix)]) {
			cache.PrefixItems = min(len(prefix), hint.PrefixItems)
		}
		if cache.Key != "" || cache.PrefixItems > 0 {
			summaryRequest.PromptCache = &cache
		}
	}
	return summaryRequest
}

func summaryToolChoice(tools []model.ResponseTool) *model.ToolChoice {
	if len(tools) == 0 {
		return nil
	}
	none := "none"
	return &model.ToolChoice{Mode: &none}
}

// PrepareSummary enforces the same limits on built-in and extension requests.
func PrepareSummary(req *model.ModelRequest, window, reserve int64) error {
	req.ToolChoice = summaryToolChoice(req.Tools)
	if hint := req.PromptCache; hint != nil {
		req.PromptCache = &model.PromptCacheHint{Key: hint.Key, PrefixItems: hint.PrefixItems}
	}
	req.ContextManagement = nil
	if window > 0 {
		maxTokens := summaryOutputLimit(window, reserve)
		if req.MaxOutputTokens == nil || *req.MaxOutputTokens <= 0 || *req.MaxOutputTokens > maxTokens {
			req.MaxOutputTokens = &maxTokens
		}
		if modelruntime.EstimateInputTokens(*req) > window-reserve-*req.MaxOutputTokens {
			return errors.New("compaction: summary exceeds context budget")
		}
	}
	return nil
}

func (a *Agent) summarizeHistoryPrefix(ctx context.Context, request model.ModelRequest, prefix []model.InputItem, condense bool, state State) (string, error) {
	return a.sendSummaryRequest(ctx, state, buildSummaryRequest(request, prefix, condense, state.ContextWindow, state.ReserveOutputTokens, nil))
}

func (a *Agent) sendSummaryRequest(ctx context.Context, state State, summaryRequest model.ModelRequest) (string, error) {
	if err := PrepareSummary(&summaryRequest, state.ContextWindow, state.ReserveOutputTokens); err != nil {
		return "", err
	}
	response, err := a.sendModel(modelruntime.WithUsagePurpose(ctx, modelruntime.UsagePurposeCompaction), state, a.requester, summaryRequest, nil)
	if err != nil {
		return "", fmt.Errorf("summarize conversation: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return SummaryText(response)
}

// SummaryText accepts completed text only. A model may ignore tool_choice.
func SummaryText(response *model.ModelResponse) (string, error) {
	if response == nil {
		return "", errors.New("summarize conversation: model returned no response")
	}
	if !response.Complete() {
		return "", errors.New("summarize conversation: incomplete model response")
	}
	for _, item := range response.Output {
		switch value := item.(type) {
		case model.OutputMessage:
			for _, part := range value.Content {
				if _, ok := part.(model.OutputText); !ok {
					return "", errors.New("summarize conversation: unexpected non-text content")
				}
			}
		case model.OutputReasoning:
		default:
			return "", errors.New("summarize conversation: unexpected tool call or non-text response")
		}
	}
	summary := strings.TrimSpace(modelruntime.ResponseText(response.Output))
	if summary == "" {
		return "", errors.New("summarize conversation: model returned an empty summary")
	}
	return summary, nil
}

func summaryOutputLimit(window, reserve int64) int64 {
	if window <= 0 {
		return compactSummaryMaxTokens
	}
	return min(compactSummaryMaxTokens, max(1, (window-reserve)/4))
}

func summaryInputLimit(contextWindow, reserve int64) int64 {
	if contextWindow <= 0 {
		return 0
	}
	return max(1, contextWindow-reserve-summaryOutputLimit(contextWindow, reserve))
}

func decodeCompactionSummary(raw string, toolOutputIDs []string) (compactionSummary, error) {
	raw = strings.TrimSpace(raw)
	if len(toolOutputIDs) == 0 {
		if raw == "" {
			return compactionSummary{}, errors.New("summary is empty")
		}
		return compactionSummary{Handoff: raw}, nil
	}
	if strings.HasPrefix(raw, "```") {
		if newline := strings.IndexByte(raw, '\n'); newline >= 0 {
			raw = strings.TrimSpace(raw[newline+1:])
		}
		raw = strings.TrimSuffix(raw, "```")
		raw = strings.TrimSpace(raw)
	}
	var summary compactionSummary
	if err := json.Unmarshal([]byte(raw), &summary); err != nil {
		return compactionSummary{}, fmt.Errorf("decode structured tool-result summary: %w", err)
	}
	if strings.TrimSpace(summary.Handoff) == "" {
		return compactionSummary{}, errors.New("structured compaction summary has no handoff")
	}
	for id, text := range summary.ToolResults {
		if !slices.Contains(toolOutputIDs, id) {
			return compactionSummary{}, errors.New("unexpected result key in compaction summary")
		}
		if strings.TrimSpace(text) == "" {
			delete(summary.ToolResults, id)
		}
	}
	return summary, nil
}

func applyToolOutputSummaries(items []model.InputItem, offset int, summaries map[string]string) []model.InputItem {
	if len(summaries) == 0 {
		return items
	}
	compacted := slices.Clone(items)
	for key, text := range summaries {
		pos, err := strconv.Atoi(key)
		if err != nil || pos < offset || pos-offset >= len(items) {
			continue
		}
		out := items[pos-offset].(model.InputFunctionCallOutput)
		out.Output = model.NewToolOutputText("[Tool result summary]\n" + strings.TrimSpace(text))
		compacted[pos-offset] = out
	}
	return compacted
}

func appendTranscriptOutput(transcript model.ResponseInput, output []model.ResponseOutputItem) (model.ResponseInput, error) {
	items := append([]model.InputItem(nil), transcript.Items...)
	for _, item := range output {
		switch item.(type) {
		case model.OutputCompaction, model.OutputReasoning, model.OutputCustomToolCall, model.UnknownOutputItem:
			// These items carry provider-specific state or have no portable
			// mapping. Keep them in ModelContext, but don't replay them after a
			// provider/protocol switch.
			continue
		}
		encoded, err := json.Marshal(item)
		if err != nil {
			return model.ResponseInput{}, fmt.Errorf("encode transcript response: %w", err)
		}
		items = append(items, model.UnknownInputItem{Raw: encoded})
	}
	return *model.NewResponseInputItems(items...), nil
}

func (a *Agent) notifyCompaction(event ContextCompactionEvent) {
	if a.options.CompactionObserver != nil {
		a.options.CompactionObserver(event)
	}
}

func responseContainsCompaction(output []model.ResponseOutputItem) bool {
	for _, item := range output {
		if _, ok := item.(model.OutputCompaction); ok {
			return true
		}
	}
	return false
}

// A fragment is only a view for a summary request. Each request still has
// one complete call/output pair. Never change the durable tool receipt.
const fragmentRule = "\nThis tool output is one contiguous fragment of a larger result. Summarize only the evidence in this fragment. Preserve earlier progress in the handoff. Do not infer that the output is complete."

func fragmentText(span []model.InputItem) (string, bool) {
	for len(span) > 0 && modelruntime.IsReasoningItem(span[0]) {
		span = span[1:]
	}
	if len(span) != 2 {
		return "", false
	}
	out, ok := span[1].(model.InputFunctionCallOutput)
	if !ok || out.CallID == "" || modelruntime.FunctionCallID(span[0]) != out.CallID ||
		out.Status != "" && out.Status != "completed" || out.Output.Text == nil || len(out.Output.Parts) != 0 {
		return "", false
	}
	text := *out.Output.Text
	return text, text != "" && utf8.ValidString(text)
}

// buildSummaryRequest owns its input slice. Price the full wire input again
// after every handoff, including the extra fragment instruction.
func fitFragment(batch model.ModelRequest, remaining string, limit int64) (model.ModelRequest, string, bool) {
	items := batch.Input.Items
	last := len(items) - 1
	directive := items[last].(model.InputMessage)
	directive.Content = model.NewMessageText(*directive.Content.Text + fragmentRule)
	items[last] = directive
	if batch.PromptCache != nil {
		batch.PromptCache.PrefixItems = 0
	}
	out := items[last-1].(model.InputFunctionCallOutput)
	set := func(n int) {
		out.Output = model.NewToolOutputText(remaining[:n])
		items[last-1] = out
	}
	// Search by byte offset, rounding down to a complete rune. At most
	// four bytes per estimated token are needed for the search window.
	boundary := func(n int) int {
		for n > 0 && n < len(remaining) && !utf8.RuneStart(remaining[n]) {
			n--
		}
		return n
	}
	hi := len(remaining)
	if limit < int64(hi) {
		hi = min(hi, 4*int(limit))
	}
	n := sort.Search(hi+1, func(i int) bool {
		set(boundary(i))
		return modelruntime.EstimateInputTokens(batch) > limit
	}) - 1
	if n <= 0 {
		return model.ModelRequest{}, remaining, false
	}
	n = boundary(n)
	if n == 0 {
		return model.ModelRequest{}, remaining, false
	}
	// Prefer whole lines when doing so still uses at least half the space.
	if n < len(remaining) {
		if newline := strings.LastIndexByte(remaining[:n], '\n') + 1; newline > n/2 {
			n = newline
		}
	}
	set(n)
	return batch, remaining[n:], true
}

// summarizeBatches rolls the previous handoff into each subsequent batch.
// Keep paired calls together. A batch asking about a reused ID must show
// exactly one instance, including when its previous use was in the head.
func summarizeBatches(ctx context.Context, request model.ModelRequest, items []model.InputItem, opts CompactionOptions, targets []contextengine.SummaryTarget, send SummarizeFunc) (compactionSummary, error) {
	if len(items) == 0 {
		return compactionSummary{}, errors.New("compaction: no history eligible for summary")
	}
	limit := summaryInputLimit(opts.ContextWindow, opts.ReserveOutputTokens)
	if limit > 0 {
		// Cross-provider token estimates can undercount large tool transcripts.
		limit = max(1, limit*7/10)
	}
	cuts, boundaries, err := contextengine.SummaryCuts(items, targets)
	if err != nil {
		return compactionSummary{}, err
	}
	var carry []model.InputItem
	view := contextengine.SummaryView{Items: items, Cuts: cuts}
	merged := compactionSummary{ToolResults: map[string]string{}}
	for start := 0; start < len(items); {
		if err := ctx.Err(); err != nil {
			return compactionSummary{}, err
		}
		build := func(from, end int) (model.ModelRequest, []string) {
			first, through := view.SourceEnd(from), view.SourceEnd(end)
			var keys []string
			for _, target := range targets {
				if target.Index < first {
					continue
				}
				if target.Index >= through {
					break
				}
				keys = append(keys, target.ID)
			}
			part := view.Items[from:end]
			if from == start && len(carry) > 0 {
				part = append(carry[:len(carry):len(carry)], part...)
			}
			return buildSummaryRequest(request, part, false, opts.ContextWindow, opts.ReserveOutputTokens, keys), keys
		}
		fits := func(from, to int) bool {
			candidate, _ := build(from, to)
			return modelruntime.EstimateInputTokens(candidate) <= limit
		}
		end := boundaries[0]
		batch, keys := build(start, end)
		oversized := limit > 0 && modelruntime.EstimateInputTokens(batch) > limit
		if start == 0 && limit > 0 && (oversized || len(boundaries) > 1) {
			tools := request.Tools
			request.Tools = nil
			err = view.Preflight(start, fits, func(from, to int) bool {
				text, ok := fragmentText(view.Items[from:to])
				if !ok {
					return false
				}
				candidate, _ := build(from, to)
				_, _, ok = fitFragment(candidate, text, limit)
				return ok
			})
			request.Tools = tools
			if err != nil {
				return compactionSummary{}, err
			}
		}
		var rest string
		fragmented := false
		if oversized {
			request.Tools = nil
			end, err = view.Fit(start, end, fits, func(from, to int) bool {
				// A fragment owns a single result. Other selected results
				// must finish in a separate, unambiguous batch.
				if len(targets) > 0 && targets[0].Index < view.SourceEnd(from) {
					return false
				}
				text, ok := fragmentText(view.Items[from:to])
				if !ok {
					return false
				}
				batch, keys = build(start, to)
				batch, rest, fragmented = fitFragment(batch, text, limit)
				return fragmented
			})
			if err != nil {
				return compactionSummary{}, err
			}
			if !fragmented {
				batch, keys = build(start, end)
			}
		}
		var pieces []string
		for {
			if err := ctx.Err(); err != nil {
				return compactionSummary{}, err
			}
			raw, err := send(ctx, batch)
			if err != nil {
				return compactionSummary{}, err
			}
			result, err := decodeCompactionSummary(raw, keys)
			if err != nil {
				return compactionSummary{}, err
			}
			merged.Handoff = result.Handoff
			carry = []model.InputItem{model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("Earlier conversation summary:\n" + result.Handoff)}}
			if fragmented && len(keys) > 0 {
				text := result.ToolResults[keys[0]]
				if text == "" {
					return compactionSummary{}, errors.New("missing tool result summary for fragment")
				}
				pieces = append(pieces, text)
				if rest == "" {
					result.ToolResults[keys[0]] = strings.Join(pieces, "\n")
				}
			}
			if rest != "" {
				// Only replay the call for this fragment. Earlier messages
				// and reasoning are already in the handoff.
				part := append(carry, view.Items[end-2:end]...)
				batch = buildSummaryRequest(request, part, false, opts.ContextWindow, opts.ReserveOutputTokens, keys)
				var ok bool
				batch, rest, ok = fitFragment(batch, rest, limit)
				if !ok {
					return compactionSummary{}, errors.New("compaction: single exchange exceeds summary budget")
				}
				continue
			}
			for _, target := range targets[:len(keys)] {
				if text := result.ToolResults[target.ID]; text != "" {
					merged.ToolResults[strconv.Itoa(target.Index)] = text
				}
			}
			break
		}
		targets = targets[len(keys):]
		start = end
		if end == boundaries[0] {
			boundaries = boundaries[1:]
		}
	}
	return merged, nil
}

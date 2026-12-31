package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/model/cachewire"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

type Usage struct {
	InputTokens         int64              `json:"input_tokens"`
	InputTokensDetails  TokenInputDetails  `json:"input_tokens_details"`
	OutputTokens        int64              `json:"output_tokens"`
	OutputTokensDetails TokenOutputDetails `json:"output_tokens_details"`
	TotalTokens         int64              `json:"total_tokens"`
}

type TokenInputDetails struct {
	CacheReported       bool  `json:"cache_reported,omitempty"`
	CachedTokens        int64 `json:"cached_tokens"`
	CacheCreationTokens int64 `json:"cache_creation_tokens,omitempty"`
	CacheWriteTokens    int64 `json:"cache_write_tokens,omitempty"`
}

// CacheInput counts only input for which the provider reported a valid
// cache counter. This preserves the distinction between missing and zero.
func (u Usage) CacheInput() int64 {
	d := u.InputTokensDetails
	if !d.CacheReported || d.CachedTokens < 0 || d.CachedTokens > u.InputTokens {
		return 0
	}
	return u.InputTokens
}

type TokenOutputDetails struct {
	ReasoningTokens int64 `json:"reasoning_tokens"`
}

type UsagePurpose = modelruntime.UsagePurpose

const (
	UsagePurposeMain       = modelruntime.UsagePurposeMain
	UsagePurposeCompaction = modelruntime.UsagePurposeCompaction
)

type UsageRecord struct {
	Unsent               bool             `json:"unsent,omitempty"`
	MaxOutputTokens      int64            `json:"max_output_tokens,omitempty"`
	ReasoningEffort      string           `json:"reasoning_effort,omitempty"`
	Prefix               cachewire.Prefix `json:"prefix,omitzero"`
	Failed               bool             `json:"failed,omitempty"`
	TaskID               string           `json:"task_id,omitempty"`
	ExecutionID          string           `json:"execution_id,omitempty"`
	Timing               RequestTiming    `json:"timing,omitzero"`
	RequestID            string           `json:"request_id,omitempty"`
	RequestAttempt       int              `json:"request_attempt,omitempty"`
	RequestChanges       []string         `json:"request_changes,omitempty"`
	Request              int              `json:"request"`
	Usage                Usage            `json:"usage"`
	EstimatedInputTokens int64            `json:"estimated_input_tokens,omitempty"`
	Available            bool             `json:"available"`
	ContextWindow        int64            `json:"context_window,omitempty"`
	AgentID              string           `json:"agent_id,omitempty"`
	Purpose              UsagePurpose     `json:"purpose,omitempty"`
	Provider             string           `json:"provider,omitempty"`
	ModelProfile         string           `json:"model_profile,omitempty"`
	Model                string           `json:"model,omitempty"`
}

type UsageTotals struct {
	CacheInput int64 `json:"cache_input,omitempty"`
	// An attempt without a response cannot prove the cost of another goal turn.
	Unconfirmed int `json:"unconfirmed,omitempty"`
	// ExecutionID identifies per-task totals across pause and recovery.
	// Session and per-agent aggregates have no single execution.
	ExecutionID string                       `json:"execution_id,omitempty"`
	Speeds      map[string]GenerationMetrics `json:"speeds,omitempty"`
	// Speed accumulates settled requests per agent across this session.
	Speed          GenerationMetrics `json:"speed,omitzero"`
	Requests       int               `json:"requests"`
	Measured       int               `json:"measured"`
	Input          int64             `json:"input"`
	EstimatedInput int64             `json:"estimated_input,omitempty"`
	Output         int64             `json:"output"`
	Reasoning      int64             `json:"reasoning"`
	Total          int64             `json:"total"`
	Cached         int64             `json:"cached"`
	CacheCreation  int64             `json:"cache_creation,omitempty"`
	CacheWrite     int64             `json:"cache_write,omitempty"`
}

// ExecutionUsage reads the current execution's totals before terminal cleanup.
// Complete means every reserved request has a usage record. Some providers
// omit measurements, so callers with a budget must also check Measured.
func (c *Core) ExecutionUsage(ctx context.Context, sessionID, executionID string) (usage UsageTotals, complete bool, err error) {
	saved, err := c.sessionHeader(ctx, sessionID)
	if err != nil {
		return usage, false, err
	}
	if executionID != "" && saved.TaskUsage.ExecutionID == executionID {
		usage = saved.TaskUsage
	}
	count, err := c.budgets.ExecutionRequestCount(ctx, executionID)
	if err != nil {
		// We can still charge the durable totals and commit the turn. The
		// missing cross-check must prevent automatic continuation.
		c.logger.WarnContext(ctx, "verify execution usage", "execution_id", executionID, "error", err)
		return usage, false, nil
	}
	if count == 0 || count != usage.Requests {
		return usage, false, nil
	}
	// A matching request count alone cannot prove the projected totals
	// used to admit another goal turn.
	snapshot, err := c.queue.store.RecoverySnapshot(ctx, sessionID)
	if err != nil {
		return UsageTotals{}, false, err
	}
	if err := CheckSession(snapshot); err != nil {
		return UsageTotals{}, false, err
	}
	var verified usageView
	if err := json.Unmarshal(snapshot.Projection, &verified); err != nil {
		return UsageTotals{}, false, err
	}
	if verified.TaskUsage.ExecutionID != executionID {
		return UsageTotals{}, false, nil
	}
	return verified.TaskUsage, verified.TaskUsage.Requests == count && verified.TaskUsage.Unconfirmed == 0, nil
}

func (c *Core) recordUsage(ctx context.Context, id string, usage Usage) error {
	return c.recordUsageForAgent(ctx, id, usage, "", "", "", "", 0, 0)
}

func (c *Core) recordUsageForAgent(ctx context.Context, id string, usage Usage, agentID, profile, provider, modelID string, contextWindow, estimatedInputTokens int64, purposes ...UsagePurpose) error {
	var purpose UsagePurpose
	if len(purposes) > 0 {
		purpose = purposes[0]
	}
	trace := modelruntime.RequestTraceFromContext(ctx)
	record := UsageRecord{
		RequestID: trace.ID, RequestAttempt: trace.Attempt, RequestChanges: trace.Changes,
		Usage:         usage,
		ContextWindow: contextWindow, EstimatedInputTokens: estimatedInputTokensIfMissing(usage.InputTokens, estimatedInputTokens),
		AgentID: agentID, Purpose: purpose, ModelProfile: profile, Provider: provider, Model: modelID,
	}
	_, err := saveUsage(ctx, c.sessions, c.workspace, id, record, 0)
	return err
}

const recentUsageLimit = 200

// UsageUpdate is the committed projection immediately after Record. Consumers
// replace totals and retain only the indicated suffix of recent records.
type UsageUpdate struct {
	Record      UsageRecord `json:"record"`
	Session     UsageTotals `json:"session"`
	Task        UsageTotals `json:"task"`
	Agent       UsageTotals `json:"agent"`
	RecentLimit int         `json:"recentLimit"`
}

type usageView struct {
	UsageRequests []UsageRecord          `json:"usage_requests"`
	AgentUsage    map[string]UsageTotals `json:"agent_usage"`
	TaskUsage     UsageTotals            `json:"task_usage"`
	SessionUsage  UsageTotals            `json:"session_usage"`
}

func (saved *usageView) append(record *UsageRecord) GenerationMetrics {
	var speed GenerationMetrics
	agentID := record.AgentID
	key := record.Provider + "\x00" + record.Model
	record.Request = saved.SessionUsage.Requests + 1
	saved.UsageRequests = append(saved.UsageRequests, *record)
	if len(saved.UsageRequests) > recentUsageLimit {
		saved.UsageRequests = saved.UsageRequests[len(saved.UsageRequests)-recentUsageLimit:]
	}
	if saved.AgentUsage == nil {
		saved.AgentUsage = make(map[string]UsageTotals)
	}
	agentTotals := saved.AgentUsage[agentID]
	if record.ExecutionID != "" && record.Purpose != UsagePurposeCompaction {
		if agentTotals.Speeds == nil {
			agentTotals.Speeds = make(map[string]GenerationMetrics)
		}
		speed = agentTotals.Speeds[key]
		speed.add(*record)
		agentTotals.Speeds[key] = speed
		agentTotals.Speed = speed
	}
	agentTotals.AddRequest(*record)
	saved.AgentUsage[agentID] = agentTotals
	saved.SessionUsage.AddRequest(*record)
	saved.TaskUsage.ExecutionID = record.ExecutionID
	saved.TaskUsage.AddRequest(*record)
	return speed
}

func replayUsage(records []json.RawMessage) (usageView, error) {
	return replayRequests(records, nil)
}
func replayRequests(records []json.RawMessage, keys []storage.UsageKey) (usageView, error) {
	var view usageView
	seen := map[storage.UsageKey]bool{}
	for i, raw := range records {
		if raw == nil {
			if keys != nil && keys[i] != (storage.UsageKey{}) {
				return usageView{}, fmt.Errorf("invalid reset at entry %d", i)
			}
			view.TaskUsage = UsageTotals{}
			continue
		}
		var r UsageRecord
		if err := json.Unmarshal(raw, &r); err != nil {
			return usageView{}, err
		}
		k := storage.UsageKey{ExecutionID: r.ExecutionID, AgentID: r.AgentID, RequestID: r.RequestID, Attempt: r.RequestAttempt}
		if r.Request != view.SessionUsage.Requests+1 || r.RequestID == "" || seen[k] || keys != nil && keys[i] != k || r.Usage.TotalTokens < 0 || r.Usage.InputTokens < 0 || r.Usage.OutputTokens < 0 {
			return usageView{}, fmt.Errorf("invalid usage record at request %d", view.SessionUsage.Requests+1)
		}
		seen[k] = true
		view.append(&r)
	}
	return view, nil
}

func saveUsage(ctx context.Context, store storage.UsageStore, workspace, id string, record UsageRecord, reservationID int64) (GenerationMetrics, error) {
	var speed GenerationMetrics
	if record.RequestID == "" {
		record.RequestID = rand.Text()
	}
	if record.Usage.TotalTokens <= 0 {
		record.Usage.TotalTokens = record.Usage.InputTokens + record.Usage.OutputTokens
	}
	if record.Usage.InputTokensDetails.CachedTokens > 0 {
		record.Usage.InputTokensDetails.CacheReported = true
	}
	record.Available = record.Usage.InputTokens > 0 || record.Usage.OutputTokens > 0 || record.Usage.TotalTokens > 0
	write := storage.UsageWrite{
		Key: storage.UsageKey{ExecutionID: record.ExecutionID, AgentID: record.AgentID, RequestID: record.RequestID, Attempt: record.RequestAttempt},
		Build: func(previous json.RawMessage, duplicate bool) (storage.UsageChange, error) {
			var change storage.UsageChange
			var view usageView
			if err := json.Unmarshal(previous, &view); err != nil {
				return change, err
			}
			if duplicate {
				speed = view.AgentUsage[record.AgentID].Speeds[record.Provider+"\x00"+record.Model]
				return change, nil
			}
			speed = view.append(&record)
			var err error
			change.Record, err = json.Marshal(record)
			if err != nil {
				return change, err
			}
			change.Projection, err = json.Marshal(view)
			if err != nil {
				return change, err
			}
			agent := view.AgentUsage[record.AgentID]
			// The unbounded speed index lives in the snapshot. Only one model can change.
			agent.Speeds = nil
			change.Event = mustMarshalEvent(Event{
				UsageUpdate: &UsageUpdate{Record: record, Session: view.SessionUsage, Task: view.TaskUsage, Agent: agent, RecentLimit: recentUsageLimit},
				Kind:        EventUsage, SessionID: id, TaskID: record.TaskID, ExecutionID: record.ExecutionID,
				RequestID: record.RequestID, RequestAttempt: record.RequestAttempt, RequestChanges: record.RequestChanges,
				AgentID: record.AgentID, ModelProfile: record.ModelProfile, Provider: record.Provider, Model: record.Model,
				Usage: record.Usage, UsagePurpose: record.Purpose, ContextWindow: record.ContextWindow,
				EstimatedInputTokens: record.EstimatedInputTokens, RequestDurationMs: record.Timing.RequestDurationMs,
				Timing: record.Timing, Speed: speed,
			})
			return change, nil
		}}
	if reservationID != 0 {
		write.ReservationID, write.ActualTokens = reservationID, record.Usage.TotalTokens
		write.Unsent = record.Unsent
	}
	if err := store.CommitUsage(ctx, id, workspace, write); err != nil {
		return GenerationMetrics{}, err
	}
	return speed, nil
}

func estimatedInputTokensIfMissing(inputTokens, estimatedInputTokens int64) int64 {
	if inputTokens > 0 || estimatedInputTokens <= 0 {
		return 0
	}
	return estimatedInputTokens
}

// AddRequest accumulates one journal entry, including unconfirmed attempts
// and estimates. The caller owns grouping, execution IDs and timing metrics.
func (totals *UsageTotals) AddRequest(record UsageRecord) {
	totals.Requests++
	totals.EstimatedInput += record.EstimatedInputTokens
	if !record.Available {
		if record.Failed && !record.Unsent {
			totals.Unconfirmed++
		}
		return
	}
	usage := record.Usage
	totals.Measured++
	totals.Input += usage.InputTokens
	totals.Output += usage.OutputTokens
	totals.Reasoning += usage.OutputTokensDetails.ReasoningTokens
	totals.Total += usage.TotalTokens
	totals.CacheInput += usage.CacheInput()
	totals.Cached += usage.InputTokensDetails.CachedTokens
	totals.CacheCreation += usage.InputTokensDetails.CacheCreationTokens
	totals.CacheWrite += usage.InputTokensDetails.CacheWriteTokens
}

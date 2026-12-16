package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/afterlune/lune/core/internal/agentgraph"
	"github.com/afterlune/lune/core/internal/agentruntime"
	"github.com/afterlune/lune/core/internal/model"
	publicmodel "github.com/afterlune/lune/core/model"
	publictool "github.com/afterlune/lune/core/tool"
)

func (c *Core) hasPending(ctx context.Context, sessionID string) (bool, error) {
	if c == nil || ctx == nil || sessionID == "" {
		return false, errors.New("core, context, and session id are required")
	}
	return c.runtime.HasPendingFor(sessionID, ctx)
}

// CompactionResult describes one manual compaction pass for hosts.
type CompactionResult = agentgraph.CompactionResult

func (c *Core) Compact(ctx context.Context, sessionID string) (agentgraph.CompactionResult, error) {
	if c == nil || ctx == nil || sessionID == "" {
		return agentgraph.CompactionResult{}, errors.New("core, context, and session id are required")
	}
	started := time.Now()
	var compacted agentgraph.CompactionResult
	err := c.withSessionLock(sessionID, func() error {
		var err error
		role, ok := ctx.(interface{ PlanningCompaction() bool })
		compacted, err = c.compactOwned(c.withSessionLeaseContext(ctx, sessionID), sessionID, ok && role.PlanningCompaction())
		return err
	})
	if c.logger != nil {
		c.logger.Info("manual context compaction",
			"mode", compacted.Backend, "duration", time.Since(started),
			"before_tokens", compacted.Before, "after_tokens", compacted.After,
			"fallback", compacted.Fallback, "failure", publicmodel.CompactionFailureReason(err))
	}
	return compacted, err
}

func (c *Core) compactOwned(ctx context.Context, sessionID string, planning bool) (agentgraph.CompactionResult, error) {

	c.runtimeConfigMu.RLock()
	defer c.runtimeConfigMu.RUnlock()
	c.mu.RLock()
	closed := c.closed || c.closing
	c.mu.RUnlock()
	if closed {
		return agentgraph.CompactionResult{}, errors.New("core is closed")
	}
	saved, err := c.getSession(ctx, sessionID)
	if err != nil {
		return agentgraph.CompactionResult{}, err
	}
	var transcript *model.ResponseInput
	if len(saved.History) > 0 {
		var decoded model.ResponseInput
		if err := json.Unmarshal(saved.History, &decoded); err != nil {
			return agentgraph.CompactionResult{}, err
		}
		transcript = &decoded
	}
	snap := c.currentConfig()
	if snap == nil || snap.models == nil {
		return agentgraph.CompactionResult{}, errors.New("core configuration snapshot is unavailable")
	}
	settings, err := normalizeSessionSettingsWithSnapshot(snap, saved.Settings)
	if err != nil {
		return agentgraph.CompactionResult{}, err
	}
	budgetSettings := settings
	if o := settings.Orchestrator; o.Enabled {
		lead := o.Lead(planning)
		settings.ModelProfile, settings.ReasoningEffort = lead.Profile, lead.Effort
		budgetSettings = roleBudgetSettings(settings, lead)
	}
	effective, err := resolveTaskSettingsFromDefaults(snap.taskDefaults, budgetSettings)
	if err != nil {
		return agentgraph.CompactionResult{}, err
	}
	profile, _ := snap.models.Profile(settings.ModelProfile)
	providerConfig, ok := snap.models.ProviderConfig(profile.Provider)
	if !ok {
		return agentgraph.CompactionResult{}, fmt.Errorf("provider %q is not configured", profile.Provider)
	}
	contextKey := modelContextKey(profile.Provider, profile.Model, providerConfig)
	modelContext, err := workingContext(saved, contextKey, transcript)
	if err != nil {
		return agentgraph.CompactionResult{}, err
	}
	compactOptions := agentgraph.TaskOptions{
		Execution:       agentExecutionOptions(snap.executionDefaults),
		ReasoningEffort: settings.ReasoningEffort, Goal: effective.Goal,
		ContextWindow: effective.ContextWindow, ReserveOutputTokens: effective.ReserveOutputTokens,
		AutoCompact: effective.AutoCompact, AutoCompactThreshold: effective.AutoCompactThreshold,
		Protocol: providerConfig.Protocol, ServerCompaction: providerConfig.ServerCompaction && !providerConfig.LocalCompactionOnly,
	}
	taskID, err := c.beginManualCompaction(ctx, sessionID, settings, profile, compactOptions, saved)
	if err != nil {
		return agentgraph.CompactionResult{}, err
	}
	defer func() {
		c.endTask(sessionID, taskID, nil)
		if queued, err := c.sessions.QueuedTurns(context.Background(), sessionID); err == nil && len(queued) > 0 {
			c.scheduleQueueDrain(sessionID)
		}
	}()
	taskState, _ := c.StateForSession(sessionID)
	ctx = publictool.WithCallIdentity(ctx, publictool.CallIdentity{
		SessionID: sessionID, TaskID: taskState.TaskID, RunID: c.runtime.CheckpointID(sessionID), AgentID: "lead",
	})
	taskRuntime, _, err := c.configureRuntimeWithSnapshot(snap, settings.ModelProfile, settings.ReasoningEffort, taskState)
	if err != nil {
		c.finishTaskState(sessionID, TaskFailed, err)
		return agentgraph.CompactionResult{}, err
	}
	if err := c.resetTaskUsage(ctx, sessionID); err != nil {
		c.finishTaskState(sessionID, TaskFailed, err)
		return agentgraph.CompactionResult{}, err
	}
	if len(saved.AgentContext) > 0 {
		if err := json.Unmarshal(saved.AgentContext, &compactOptions.Conversation); err != nil {
			return agentgraph.CompactionResult{}, err
		}
	}
	taskRuntime.SetTaskOptions(compactOptions)
	taskRuntime.SetSessionState(sessionID, transcript, modelContext, contextKey)
	startMode := "local"
	if compactOptions.ServerCompaction {
		startMode = "server"
	}
	c.emitWithContext(ctx, Event{Kind: EventContextCompaction, TaskID: taskID, SessionID: sessionID, Compaction: &ContextCompactionDetails{Stage: "started", Mode: startMode, Reason: "manual"}})
	compacted, err := taskRuntime.Compact(ctx)
	if err == nil && compacted.Compacted {
		if ctx.Err() != nil {
			err = ctx.Err()
		} else if saveErr := c.saveHistoryUsage(ctx, sessionID, taskRuntime); saveErr != nil {
			err = fmt.Errorf("save compacted context: %w", saveErr)
		}
	}
	status := TaskCompleted
	if err != nil {
		status = TaskFailed
		if ctx.Err() != nil {
			status = TaskPaused
		}
	}
	c.finishTaskState(sessionID, status, err)
	if err != nil {
		failedMode := compacted.Backend
		if failedMode == "" {
			failedMode = startMode
		}
		c.emitWithContext(ctx, Event{Kind: EventContextCompaction, TaskID: taskID, SessionID: sessionID, Err: err.Error(), Compaction: &ContextCompactionDetails{Stage: "failed", FailureReason: publicmodel.CompactionFailureReason(err), Mode: failedMode, Reason: "manual", Err: err.Error()}})
		return compacted, err
	}
	if compacted.Fallback {
		c.emitWithContext(ctx, Event{Kind: EventContextCompaction, TaskID: taskID, SessionID: sessionID, Compaction: &ContextCompactionDetails{
			Stage: "fallback", Mode: startMode, Reason: "manual", BeforeTokens: compacted.Before,
			AfterTokens: compacted.After, Threshold: compacted.Threshold, Turns: compacted.Turns,
			Err: compacted.FallbackReason,
		}})
	}
	if !compacted.Compacted {
		c.emitWithContext(ctx, Event{Kind: EventContextCompaction, TaskID: taskID, SessionID: sessionID, Compaction: &ContextCompactionDetails{Stage: "skipped", Mode: startMode, Reason: "manual"}})
	} else {
		c.emitWithContext(ctx, Event{Kind: EventContextCompaction, TaskID: taskID, SessionID: sessionID, Compaction: &ContextCompactionDetails{
			Stage: "completed", Mode: compacted.Backend, Reason: "manual", Strategy: compacted.Mode,
			BeforeTokens: compacted.Before, AfterTokens: compacted.After, Threshold: compacted.Threshold, Turns: compacted.Turns,
		}})
	}
	return compacted, nil
}

func (c *Core) resetTaskUsage(ctx context.Context, sessionID string) error {
	return c.sessions.ResetTaskUsage(ctx, sessionID, c.workspace)
}

func (c *Core) saveHistoryUsage(ctx context.Context, sessionID string, runtime *agentruntime.Responder) error {
	return c.setSessionConversation(ctx, sessionID, runtime.SessionHistory(), runtime.ModelContextHistory(), runtime.ContextKey(), runtime.ConversationState())
}

func (c *Core) beginManualCompaction(ctx context.Context, sessionID string, settings SessionSettings, profile model.ModelProfile, options agentgraph.TaskOptions, saved Session) (string, error) {
	pending, err := c.hasPending(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if pending {
		return "", errors.New("cannot compact a session while a task is paused")
	}
	return c.beginTask(ctx, sessionID, "", settings, profile, profile.Model, options, saved.UpdatedAt, nil)
}

// workingContext projects a persisted local handoff onto portable messages.
// A provider checkpoint alone is opaque and cannot replace the transcript.
func workingContext(saved Session, key string, transcript *model.ResponseInput) (*model.ResponseInput, error) {
	if !hasSessionHistory(saved.ModelContext) {
		return transcript, nil
	}
	var history model.ResponseInput
	if err := json.Unmarshal(saved.ModelContext, &history); err != nil {
		if saved.ModelContextKey != key {
			return transcript, nil
		}
		return nil, fmt.Errorf("decode provider model context: %w", err)
	}
	if saved.ModelContextKey == key {
		return &history, nil
	}
	portable := make([]model.InputItem, 0, len(history.Items))
	summary := false
	for _, item := range history.Items {
		switch v := item.(type) {
		case model.InputMessage:
			if v.Role == model.RoleAssistant && v.Content.Text != nil && strings.HasPrefix(*v.Content.Text, "Earlier conversation summary:\n") {
				summary = true
			}
			v.ID, v.Status = "", ""
			portable = append(portable, v)
		case model.InputFunctionCall:
			v.ID, v.Status = "", ""
			portable = append(portable, v)
		case model.InputFunctionCallOutput:
			v.ID, v.Status = "", ""
			portable = append(portable, v)
		case model.InputCustomToolCall:
			v.ID, v.Status = "", ""
			portable = append(portable, v)
		case model.InputCustomToolCallOutput:
			v.ID, v.Status = "", ""
			portable = append(portable, v)
		case model.InputReasoning, model.InputAdditionalTools:
		default:
			return transcript, nil
		}
	}
	if !summary {
		return transcript, nil
	}
	return model.NewResponseInputItems(portable...), nil
}

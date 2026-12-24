package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/internal/modelruntime"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func (c *Core) hasPending(ctx context.Context, sessionID string) (bool, error) {
	if c == nil || ctx == nil || sessionID == "" {
		return false, errors.New("core, context, and session id are required")
	}
	return c.checkpoints.HasPendingFor(sessionID, ctx)
}

// CompactionResult describes one manual compaction pass for hosts.
type CompactionResult = agentloop.CompactionResult

func (c *Core) Compact(ctx context.Context, sessionID string) (agentloop.CompactionResult, error) {
	if c == nil || ctx == nil || sessionID == "" {
		return agentloop.CompactionResult{}, errors.New("core, context, and session id are required")
	}
	started := time.Now()
	var compacted agentloop.CompactionResult
	err := c.withSessionLock(sessionID, func() error {
		var err error
		compacted, err = c.compactOwned(ctx, sessionID, ext.ExecutionRoleFromContext(ctx))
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

func (c *Core) compactOwned(ctx context.Context, sessionID, executionRole string) (agentloop.CompactionResult, error) {

	c.settings.lifecycle.RLock()
	defer c.settings.lifecycle.RUnlock()
	c.mu.RLock()
	closed := c.closed || c.closing
	c.mu.RUnlock()
	if closed {
		return agentloop.CompactionResult{}, errors.New("core is closed")
	}
	saved, err := c.getSession(ctx, sessionID)
	if err != nil {
		return agentloop.CompactionResult{}, err
	}
	var transcript *publicmodel.ResponseInput
	if len(saved.History) > 0 {
		var decoded publicmodel.ResponseInput
		if err := json.Unmarshal(saved.History, &decoded); err != nil {
			return agentloop.CompactionResult{}, err
		}
		transcript = &decoded
	}
	snap := c.currentConfig()
	if snap == nil || snap.models == nil {
		return agentloop.CompactionResult{}, errors.New("core configuration snapshot is unavailable")
	}
	settings, err := c.normalizeSessionSettingsWithSnapshot(snap, saved.Settings)
	if err != nil {
		return agentloop.CompactionResult{}, err
	}
	if c.settingsResolver != nil {
		resolved, resolveErr := c.settingsResolver.ResolveTurnSettings(
			settings, TurnSettingsIntent{ExecutionRole: executionRole},
			contextDefaultsFromSnapshot(snap), profileOptionsMap(snap.models),
		)
		err = resolveErr
		if err != nil {
			return agentloop.CompactionResult{}, err
		}
		settings = resolved.SessionSettings
	}
	profile, _ := snap.models.Profile(settings.ModelProfile)
	effective, err := modelBudget(snap.taskDefaults, settings, profile.ContextWindow)
	if err != nil {
		return agentloop.CompactionResult{}, err
	}
	providerConfig, ok := snap.models.ProviderConfig(profile.Provider)
	if !ok {
		return agentloop.CompactionResult{}, fmt.Errorf("provider %q is not configured", profile.Provider)
	}
	contextKey := modelContextKey(profile.Provider, profile.Model, providerConfig)
	modelContext, err := workingContext(saved, contextKey, transcript)
	if err != nil {
		return agentloop.CompactionResult{}, err
	}
	compactOptions := agentloop.TaskOptions{
		Execution:       agentloop.ExecutionOptions(snap.executionDefaults),
		ReasoningEffort: settings.ReasoningEffort, Goal: effective.Goal,
		ContextWindow: effective.ContextWindow, ReserveOutputTokens: effective.ReserveOutputTokens,
		AutoCompact: effective.AutoCompact, AutoCompactThreshold: effective.AutoCompactThreshold,
		Protocol: providerConfig.Protocol, ServerCompaction: providerConfig.ServerCompaction && !providerConfig.LocalCompactionOnly,
	}
	if compactOptions.ContextWindow > 0 && modelruntime.EstimateInputTokens(publicmodel.ModelRequest{Input: modelContext}) >= compactOptions.ContextWindow-compactOptions.ReserveOutputTokens {
		compactOptions.ServerCompaction = false
	}
	taskState, err := c.beginManualCompaction(ctx, sessionID, settings, profile, compactOptions, saved)
	if err != nil {
		return agentloop.CompactionResult{}, err
	}
	defer func() {
		c.endTask(sessionID, taskState.TaskID, nil)
		if queued, err := c.queue.store.QueuedTurns(context.Background(), sessionID); err == nil && len(queued) > 0 {
			c.scheduleQueueDrain(sessionID)
		}
	}()
	ctx = publictool.WithCallIdentity(ctx, publictool.CallIdentity{
		SessionID: sessionID, TaskID: taskState.TaskID, RunID: c.checkpoints.CheckpointID(sessionID), AgentID: "lead",
	})
	taskRuntime, err := c.newTurnContext(snap, settings.ModelProfile, taskState)
	if err != nil {
		c.finishManualCompaction(taskState, TaskFailed, err)
		return agentloop.CompactionResult{}, err
	}
	if err := c.resetTaskUsage(ctx, sessionID); err != nil {
		c.finishManualCompaction(taskState, TaskFailed, err)
		return agentloop.CompactionResult{}, err
	}
	if len(saved.AgentContext) > 0 {
		if err := json.Unmarshal(saved.AgentContext, &compactOptions.Conversation); err != nil {
			return agentloop.CompactionResult{}, err
		}
	}
	taskRuntime.taskOptions = compactOptions
	taskRuntime.SetSessionState(sessionID, transcript, modelContext, contextKey)
	startMode := "local"
	if compactOptions.ServerCompaction {
		startMode = "server"
	}
	c.emitWithContext(ctx, Event{Kind: EventContextCompaction, TaskID: taskState.TaskID, SessionID: sessionID, Compaction: &ContextCompactionDetails{Stage: "started", Mode: startMode, Reason: "manual"}})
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
	c.finishManualCompaction(taskState, status, err)
	if err != nil {
		failedMode := compacted.Backend
		if failedMode == "" {
			failedMode = startMode
		}
		c.emitWithContext(ctx, Event{Kind: EventContextCompaction, TaskID: taskState.TaskID, SessionID: sessionID, Err: err.Error(), Compaction: &ContextCompactionDetails{Stage: "failed", FailureReason: publicmodel.CompactionFailureReason(err), Mode: failedMode, Reason: "manual", Err: err.Error()}})
		return compacted, err
	}
	if compacted.Fallback {
		c.emitWithContext(ctx, Event{Kind: EventContextCompaction, TaskID: taskState.TaskID, SessionID: sessionID, Compaction: &ContextCompactionDetails{
			Stage: "fallback", Mode: startMode, Reason: "manual", BeforeTokens: compacted.Before,
			AfterTokens: compacted.After, Threshold: compacted.Threshold, Turns: compacted.Turns,
			Err: compacted.FallbackReason,
		}})
	}
	if !compacted.Compacted {
		c.emitWithContext(ctx, Event{Kind: EventContextCompaction, TaskID: taskState.TaskID, SessionID: sessionID, Compaction: &ContextCompactionDetails{Stage: "skipped", Mode: startMode, Reason: "manual"}})
	} else {
		c.emitWithContext(ctx, Event{Kind: EventContextCompaction, TaskID: taskState.TaskID, SessionID: sessionID, Compaction: &ContextCompactionDetails{
			Stage: "completed", Mode: compacted.Backend, Reason: "manual", Strategy: compacted.Mode,
			BeforeTokens: compacted.Before, AfterTokens: compacted.After, Threshold: compacted.Threshold, Turns: compacted.Turns,
		}})
	}
	return compacted, nil
}

func (c *Core) resetTaskUsage(ctx context.Context, sessionID string) error {
	return c.sessions.ResetTaskUsage(ctx, sessionID, c.workspace)
}

func (c *Core) saveHistoryUsage(ctx context.Context, sessionID string, runtime *turnContext) error {
	return c.setSessionConversation(ctx, sessionID, runtime.SessionHistory(), runtime.ModelContextHistory(), runtime.ContextKey(), runtime.ConversationState())
}

func (c *Core) finishManualCompaction(state TaskState, status TaskStatus, err error) {
	state.Status = status
	c.mu.Lock()
	c.tasks.record(state)
	c.mu.Unlock()
	c.emit(Event{Kind: EventTaskFinished, TaskID: state.TaskID, ExecutionID: state.ExecutionID, SessionID: state.SessionID, Status: status,
		BudgetReason: budgetReasonFromError(err), ContextWindow: state.ContextWindow, Err: errorString(err), ModelProfile: state.ModelProfile, Provider: state.Provider, Model: state.Model})
}

func (c *Core) beginManualCompaction(ctx context.Context, sessionID string, settings SessionSettings, profile publicmodel.ModelProfile, options agentloop.TaskOptions, saved Session) (TaskState, error) {
	pending, err := c.hasPending(ctx, sessionID)
	if err != nil {
		return TaskState{}, err
	}
	if pending {
		return TaskState{}, errors.New("cannot compact a session while a task is paused")
	}
	return c.beginTask(ctx, sessionID, "", settings, profile, profile.Model, options, saved.UpdatedAt, nil)
}

// workingContext projects a persisted local handoff onto portable messages.
// A provider checkpoint alone is opaque and cannot replace the transcript.
func workingContext(saved Session, key string, transcript *publicmodel.ResponseInput) (*publicmodel.ResponseInput, error) {
	if !hasSessionHistory(saved.ModelContext) {
		return transcript, nil
	}
	var history publicmodel.ResponseInput
	if err := json.Unmarshal(saved.ModelContext, &history); err != nil {
		if saved.ModelContextKey != key {
			return transcript, nil
		}
		return nil, fmt.Errorf("decode provider model context: %w", err)
	}
	if saved.ModelContextKey == key {
		return &history, nil
	}
	portable := make([]publicmodel.InputItem, 0, len(history.Items))
	summary := false
	for _, item := range history.Items {
		switch v := item.(type) {
		case publicmodel.InputMessage:
			if v.Role == publicmodel.RoleAssistant && v.Content.Text != nil && strings.HasPrefix(*v.Content.Text, "Earlier conversation summary:\n") {
				summary = true
			}
			v.ID, v.Status = "", ""
			portable = append(portable, v)
		case publicmodel.InputFunctionCall:
			v.ID, v.Status = "", ""
			portable = append(portable, v)
		case publicmodel.InputFunctionCallOutput:
			v.ID, v.Status = "", ""
			portable = append(portable, v)
		case publicmodel.InputCustomToolCall:
			v.ID, v.Status = "", ""
			portable = append(portable, v)
		case publicmodel.InputCustomToolCallOutput:
			v.ID, v.Status = "", ""
			portable = append(portable, v)
		case publicmodel.InputReasoning, publicmodel.InputAdditionalTools:
		default:
			return transcript, nil
		}
	}
	if !summary {
		return transcript, nil
	}
	return publicmodel.NewResponseInputItems(portable...), nil
}

// EstimateSessionContext estimates the history that will follow a profile switch.
// The model step adds the next message, tools and instructions before dispatch.
func (c *Core) EstimateSessionContext(saved Session, profileID string) (int64, error) {
	snap := c.currentConfig()
	if snap == nil {
		return 0, errors.New("missing configuration")
	}
	profile, ok := snap.models.Profile(profileID)
	if !ok {
		return 0, errors.New("unknown profile")
	}
	provider, ok := snap.models.ProviderConfig(profile.Provider)
	if !ok {
		return 0, errors.New("unknown provider")
	}
	var history publicmodel.ResponseInput
	if hasSessionHistory(saved.History) {
		if err := json.Unmarshal(saved.History, &history); err != nil {
			return 0, err
		}
	}
	input, err := workingContext(saved, modelContextKey(profile.Provider, profile.Model, provider), &history)
	if err != nil {
		return 0, err
	}
	return modelruntime.EstimateInputTokens(publicmodel.ModelRequest{Input: input}), nil
}

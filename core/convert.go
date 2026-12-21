package core

import (
	"context"
	"encoding/json"
	"errors"

	projectconfig "github.com/afterlune/lune/core/internal/config"
	coreruntime "github.com/afterlune/lune/core/internal/runtime"
)

func wrapError(err error) error {
	if err == nil {
		return nil
	}
	var paused *coreruntime.TaskPausedError
	if errors.As(err, &paused) {
		return &TaskPausedError{BudgetReason: BudgetReason(paused.BudgetReason)}
	}
	var recovery *coreruntime.ToolRecoveryRequiredError
	if errors.As(err, &recovery) {
		return &ToolRecoveryRequiredError{InvocationID: recovery.InvocationID}
	}
	return err
}

func cloneRaw(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	out := make(json.RawMessage, len(raw))
	copy(out, raw)
	return out
}

func cloneRawMap(src map[string]json.RawMessage) map[string]json.RawMessage {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]json.RawMessage, len(src))
	for k, v := range src {
		out[k] = cloneRaw(v)
	}
	return out
}

func toInternalAttachmentLimits(l ProjectAttachmentLimits) projectconfig.AttachmentLimits {
	return projectconfig.AttachmentLimits{
		MaxFiles:      l.MaxFiles,
		MaxFileBytes:  l.MaxFileBytes,
		MaxTotalBytes: l.MaxTotalBytes,
	}
}

func toInternalProjectConfig(c ProjectConfig) projectconfig.ProjectConfig {
	return projectconfig.ProjectConfig{
		Models: c.Models,
		Runtime: projectconfig.RuntimeConfig{
			Permissions:          c.Runtime.Permissions,
			MaxParallelAgents:    c.Runtime.MaxParallelAgents,
			ContextWindow:        c.Runtime.ContextWindow,
			AutoCompact:          c.Runtime.AutoCompact,
			AutoCompactThreshold: c.Runtime.AutoCompactThreshold,
			ReserveOutputTokens:  c.Runtime.ReserveOutputTokens,
		},
		Attachments: toInternalAttachmentLimits(c.Attachments),
		Extensions:  cloneRawMap(c.Extensions),
	}
}

func fromInternalProjectConfig(c projectconfig.ProjectConfig) ProjectConfig {
	return ProjectConfig{
		Models: c.Models,
		Runtime: RuntimeConfig{
			Permissions:          c.Runtime.Permissions,
			MaxParallelAgents:    c.Runtime.MaxParallelAgents,
			ContextWindow:        c.Runtime.ContextWindow,
			AutoCompact:          c.Runtime.AutoCompact,
			AutoCompactThreshold: c.Runtime.AutoCompactThreshold,
			ReserveOutputTokens:  c.Runtime.ReserveOutputTokens,
		},
		Attachments: ProjectAttachmentLimits{
			MaxFiles:      c.Attachments.MaxFiles,
			MaxFileBytes:  c.Attachments.MaxFileBytes,
			MaxTotalBytes: c.Attachments.MaxTotalBytes,
		},
		Extensions: cloneRawMap(c.Extensions),
	}
}

func toInternalExecutionOptions(o ExecutionOptions) coreruntime.ExecutionOptions {
	return coreruntime.ExecutionOptions{
		ModelMaxAttempts: o.ModelMaxAttempts,
		MaxSteps:         o.MaxSteps,
		MaxInvocations:   o.MaxInvocations,
		MaxConcurrency:   o.MaxConcurrency,
		ModelTimeout:     o.ModelTimeout,
		ToolTimeout:      o.ToolTimeout,
		JoinTimeout:      o.JoinTimeout,
		TokenBudget:      o.TokenBudget,
	}
}

func fromInternalExecutionOptions(o coreruntime.ExecutionOptions) ExecutionOptions {
	return ExecutionOptions{
		ModelMaxAttempts: o.ModelMaxAttempts,
		MaxSteps:         o.MaxSteps,
		MaxInvocations:   o.MaxInvocations,
		MaxConcurrency:   o.MaxConcurrency,
		ModelTimeout:     o.ModelTimeout,
		ToolTimeout:      o.ToolTimeout,
		JoinTimeout:      o.JoinTimeout,
		TokenBudget:      o.TokenBudget,
	}
}

func toInternalExecutionOptionsSlice(opts []ExecutionOptions) []coreruntime.ExecutionOptions {
	if len(opts) == 0 {
		return nil
	}
	out := make([]coreruntime.ExecutionOptions, len(opts))
	for i, o := range opts {
		out[i] = toInternalExecutionOptions(o)
	}
	return out
}

func toInternalSessionSettings(s SessionSettings) coreruntime.SessionSettings {
	return coreruntime.SessionSettings{
		ModelProfile:         s.ModelProfile,
		ReasoningEffort:      s.ReasoningEffort,
		FastMode:             s.FastMode,
		PermissionMode:       s.PermissionMode,
		ContextWindow:        s.ContextWindow,
		ReserveOutputTokens:  s.ReserveOutputTokens,
		AutoCompact:          s.AutoCompact,
		AutoCompactThreshold: s.AutoCompactThreshold,
		Extensions:           cloneRawMap(s.Extensions),
	}
}

func fromInternalSessionSettings(s coreruntime.SessionSettings) SessionSettings {
	return SessionSettings{
		ModelProfile:         s.ModelProfile,
		ReasoningEffort:      s.ReasoningEffort,
		FastMode:             s.FastMode,
		PermissionMode:       s.PermissionMode,
		ContextWindow:        s.ContextWindow,
		ReserveOutputTokens:  s.ReserveOutputTokens,
		AutoCompact:          s.AutoCompact,
		AutoCompactThreshold: s.AutoCompactThreshold,
		Extensions:           cloneRawMap(s.Extensions),
	}
}

func fromInternalContextDefaults(d coreruntime.ContextDefaults) ContextDefaults {
	return ContextDefaults{
		ContextWindow:        d.ContextWindow,
		ReserveOutputTokens:  d.ReserveOutputTokens,
		AutoCompact:          d.AutoCompact,
		AutoCompactThreshold: d.AutoCompactThreshold,
	}
}

func fromInternalAttachmentLimits(l coreruntime.AttachmentLimits) AttachmentLimits {
	return AttachmentLimits{
		MaxFiles:      l.MaxFiles,
		MaxFileBytes:  l.MaxFileBytes,
		MaxTotalBytes: l.MaxTotalBytes,
	}
}

func fromInternalModelOption(o coreruntime.ModelOption) ModelOption {
	return ModelOption{
		CatalogOrder:        o.CatalogOrder,
		Profile:             o.Profile,
		Provider:            o.Provider,
		Model:               o.Model,
		DisplayName:         o.DisplayName,
		ContextWindow:       o.ContextWindow,
		SupportsInputImages: o.SupportsInputImages,
		SupportsFastMode:    o.SupportsFastMode,
	}
}

func fromInternalModelOptions(list []coreruntime.ModelOption) []ModelOption {
	if list == nil {
		return nil
	}
	out := make([]ModelOption, len(list))
	for i, item := range list {
		out[i] = fromInternalModelOption(item)
	}
	return out
}

func fromInternalModelOptionsMap(src map[string]coreruntime.ModelOption) map[string]ModelOption {
	if src == nil {
		return nil
	}
	out := make(map[string]ModelOption, len(src))
	for k, v := range src {
		out[k] = fromInternalModelOption(v)
	}
	return out
}

func fromInternalRequestTiming(t coreruntime.RequestTiming) RequestTiming {
	return RequestTiming{
		RequestDurationMs:    t.RequestDurationMs,
		TTFTMs:               t.TTFTMs,
		GenerationDurationMs: t.GenerationDurationMs,
		GenerationTokens:     t.GenerationTokens,
		Estimated:            t.Estimated,
	}
}

func fromInternalGenerationMetrics(m coreruntime.GenerationMetrics) GenerationMetrics {
	return GenerationMetrics{
		Provider:             m.Provider,
		Model:                m.Model,
		Valid:                m.Valid,
		Skipped:              m.Skipped,
		Version:              m.Version,
		ExecutionID:          m.ExecutionID,
		Requests:             m.Requests,
		OutputTokens:         m.OutputTokens,
		ReasoningTokens:      m.ReasoningTokens,
		TimedOutputTokens:    m.TimedOutputTokens,
		RequestDurationMs:    m.RequestDurationMs,
		GenerationTokens:     m.GenerationTokens,
		GenerationDurationMs: m.GenerationDurationMs,
		TTFTSamples:          m.TTFTSamples,
		TotalTTFTMs:          m.TotalTTFTMs,
		AverageTTFTMs:        m.AverageTTFTMs,
		GenerationTPS:        m.GenerationTPS,
		ThroughputTPS:        m.ThroughputTPS,
		Estimated:            m.Estimated,
	}
}

func fromInternalUsage(u coreruntime.Usage) Usage {
	return Usage{
		InputTokens: u.InputTokens,
		InputTokensDetails: TokenInputDetails{
			CachedTokens:        u.InputTokensDetails.CachedTokens,
			CacheCreationTokens: u.InputTokensDetails.CacheCreationTokens,
			CacheWriteTokens:    u.InputTokensDetails.CacheWriteTokens,
		},
		OutputTokens: u.OutputTokens,
		OutputTokensDetails: TokenOutputDetails{
			ReasoningTokens: u.OutputTokensDetails.ReasoningTokens,
		},
		TotalTokens: u.TotalTokens,
	}
}

func fromInternalUsageRecord(r coreruntime.UsageRecord) UsageRecord {
	return UsageRecord{
		ExecutionID:          r.ExecutionID,
		Timing:               fromInternalRequestTiming(r.Timing),
		RequestID:            r.RequestID,
		RequestAttempt:       r.RequestAttempt,
		RequestChanges:       r.RequestChanges,
		Request:              r.Request,
		Usage:                fromInternalUsage(r.Usage),
		EstimatedInputTokens: r.EstimatedInputTokens,
		Available:            r.Available,
		ContextWindow:        r.ContextWindow,
		AgentID:              r.AgentID,
		Purpose:              UsagePurpose(r.Purpose),
		Provider:             r.Provider,
		ModelProfile:         r.ModelProfile,
		Model:                r.Model,
	}
}

func fromInternalUsageTotals(t coreruntime.UsageTotals) UsageTotals {
	var speeds map[string]GenerationMetrics
	if len(t.Speeds) > 0 {
		speeds = make(map[string]GenerationMetrics, len(t.Speeds))
		for k, v := range t.Speeds {
			speeds[k] = fromInternalGenerationMetrics(v)
		}
	}
	return UsageTotals{
		Speeds:         speeds,
		Speed:          fromInternalGenerationMetrics(t.Speed),
		Requests:       t.Requests,
		Measured:       t.Measured,
		Input:          t.Input,
		EstimatedInput: t.EstimatedInput,
		Output:         t.Output,
		Reasoning:      t.Reasoning,
		Total:          t.Total,
		Cached:         t.Cached,
		CacheCreation:  t.CacheCreation,
		CacheWrite:     t.CacheWrite,
	}
}

func toInternalAnalysisMetadata(m AnalysisMetadata) coreruntime.AnalysisMetadata {
	return coreruntime.AnalysisMetadata{
		Kind:              m.Kind,
		SourceSessionID:   m.SourceSessionID,
		SourceExecutionID: m.SourceExecutionID,
		ExecutionID:       m.ExecutionID,
		EvidenceDigest:    m.EvidenceDigest,
		Path:              m.Path,
	}
}

func fromInternalAnalysisMetadata(m *coreruntime.AnalysisMetadata) *AnalysisMetadata {
	if m == nil {
		return nil
	}
	return &AnalysisMetadata{
		Kind:              m.Kind,
		SourceSessionID:   m.SourceSessionID,
		SourceExecutionID: m.SourceExecutionID,
		ExecutionID:       m.ExecutionID,
		EvidenceDigest:    m.EvidenceDigest,
		Path:              m.Path,
	}
}

func fromInternalSession(s coreruntime.Session) Session {
	var usages []UsageRecord
	if s.UsageRequests != nil {
		usages = make([]UsageRecord, len(s.UsageRequests))
		for i, u := range s.UsageRequests {
			usages[i] = fromInternalUsageRecord(u)
		}
	}
	var agentUsage map[string]UsageTotals
	if s.AgentUsage != nil {
		agentUsage = make(map[string]UsageTotals, len(s.AgentUsage))
		for k, v := range s.AgentUsage {
			agentUsage[k] = fromInternalUsageTotals(v)
		}
	}
	return Session{
		ID:                 s.ID,
		Workspace:          s.Workspace,
		WorkspaceIdentity:  s.WorkspaceIdentity,
		RequiresRebind:     s.RequiresRebind,
		UpdatedAt:          s.UpdatedAt,
		DataVersion:        s.DataVersion,
		Title:              s.Title,
		Archived:           s.Archived,
		Settings:           fromInternalSessionSettings(s.Settings),
		Analysis:           fromInternalAnalysisMetadata(s.Analysis),
		PathGrants:         s.PathGrants,
		Approvals:          s.Approvals,
		History:            s.History,
		ModelContext:       s.ModelContext,
		AgentContext:       s.AgentContext,
		ModelContextKey:    s.ModelContextKey,
		UsageRequests:      usages,
		AgentUsage:         agentUsage,
		AgentUsageComplete: s.AgentUsageComplete,
		TaskUsage:          fromInternalUsageTotals(s.TaskUsage),
		SessionUsage:       fromInternalUsageTotals(s.SessionUsage),
	}
}

func toInternalSession(s Session) coreruntime.Session {
	var usages []coreruntime.UsageRecord
	if s.UsageRequests != nil {
		usages = make([]coreruntime.UsageRecord, len(s.UsageRequests))
		for i, u := range s.UsageRequests {
			usages[i] = coreruntime.UsageRecord{
				ExecutionID: u.ExecutionID,
				Timing: coreruntime.RequestTiming{
					RequestDurationMs:    u.Timing.RequestDurationMs,
					TTFTMs:               u.Timing.TTFTMs,
					GenerationDurationMs: u.Timing.GenerationDurationMs,
					GenerationTokens:     u.Timing.GenerationTokens,
					Estimated:            u.Timing.Estimated,
				},
				RequestID:      u.RequestID,
				RequestAttempt: u.RequestAttempt,
				RequestChanges: u.RequestChanges,
				Request:        u.Request,
				Usage: coreruntime.Usage{
					InputTokens: u.Usage.InputTokens,
					InputTokensDetails: coreruntime.TokenInputDetails{
						CachedTokens:        u.Usage.InputTokensDetails.CachedTokens,
						CacheCreationTokens: u.Usage.InputTokensDetails.CacheCreationTokens,
						CacheWriteTokens:    u.Usage.InputTokensDetails.CacheWriteTokens,
					},
					OutputTokens: u.Usage.OutputTokens,
					OutputTokensDetails: coreruntime.TokenOutputDetails{
						ReasoningTokens: u.Usage.OutputTokensDetails.ReasoningTokens,
					},
					TotalTokens: u.Usage.TotalTokens,
				},
				EstimatedInputTokens: u.EstimatedInputTokens,
				Available:            u.Available,
				ContextWindow:        u.ContextWindow,
				AgentID:              u.AgentID,
				Purpose:              coreruntime.UsagePurpose(u.Purpose),
				Provider:             u.Provider,
				ModelProfile:         u.ModelProfile,
				Model:                u.Model,
			}
		}
	}
	var analysis *coreruntime.AnalysisMetadata
	if s.Analysis != nil {
		a := toInternalAnalysisMetadata(*s.Analysis)
		analysis = &a
	}
	return coreruntime.Session{
		ID:                 s.ID,
		Workspace:          s.Workspace,
		UpdatedAt:          s.UpdatedAt,
		DataVersion:        s.DataVersion,
		Title:              s.Title,
		Archived:           s.Archived,
		Settings:           toInternalSessionSettings(s.Settings),
		Analysis:           analysis,
		PathGrants:         s.PathGrants,
		Approvals:          s.Approvals,
		History:            s.History,
		ModelContext:       s.ModelContext,
		AgentContext:       s.AgentContext,
		ModelContextKey:    s.ModelContextKey,
		UsageRequests:      usages,
		AgentUsageComplete: s.AgentUsageComplete,
	}
}

func fromInternalSessions(list []coreruntime.Session) []Session {
	if list == nil {
		return nil
	}
	out := make([]Session, len(list))
	for i, s := range list {
		out[i] = fromInternalSession(s)
	}
	return out
}

func fromInternalTaskState(s coreruntime.TaskState) TaskState {
	return TaskState{
		Status:               TaskStatus(s.Status),
		SessionID:            s.SessionID,
		TaskID:               s.TaskID,
		ExecutionID:          s.ExecutionID,
		QueueID:              s.QueueID,
		ContextWindow:        s.ContextWindow,
		ReserveOutputTokens:  s.ReserveOutputTokens,
		AutoCompact:          s.AutoCompact,
		AutoCompactThreshold: s.AutoCompactThreshold,
		Goal:                 s.Goal,
		MaxToolRounds:        s.MaxToolRounds,
		ModelOverride:        s.ModelOverride,
		ModelProfile:         s.ModelProfile,
		Provider:             s.Provider,
		Model:                s.Model,
		ReasoningEffort:      s.ReasoningEffort,
		Execution:            fromInternalExecutionOptions(s.Execution),
	}
}

func fromInternalTaskResult(r coreruntime.TaskResult) TaskResult {
	return TaskResult{
		ModelFailure: r.ModelFailure,
		ExecutionID:  r.ExecutionID,
		Status:       TaskStatus(r.Status),
		Response:     r.Response,
		BudgetReason: BudgetReason(r.BudgetReason),
	}
}

func toInternalTurnRequest(r TurnRequest) coreruntime.TurnRequest {
	return coreruntime.TurnRequest{
		PermissionMode:         coreruntime.PermissionMode(r.PermissionMode),
		PermissionLimit:        coreruntime.PermissionMode(r.PermissionLimit),
		Input:                  coreruntime.TaskInput{Raw: r.Input.Raw},
		RequireImageProfile:    r.RequireImageProfile,
		Model:                  r.Model,
		MaxToolRounds:          r.MaxToolRounds,
		Execution:              toInternalExecutionOptions(r.Execution),
		Extensions:             cloneRawMap(r.Extensions),
		NoInteractiveDecisions: r.NoInteractiveDecisions,
		SubmissionID:           r.SubmissionID,
		SubmissionDigest:       r.SubmissionDigest,
		ResponseText:           r.ResponseText,
	}
}

func fromInternalTurnSubmission(s coreruntime.TurnSubmission) TurnSubmission {
	return TurnSubmission{
		Status:            SubmissionStatus(s.Status),
		QueueID:           s.QueueID,
		ExecutionID:       s.ExecutionID,
		ParentExecutionID: s.ParentExecutionID,
		Position:          s.Position,
		ReplacedUserTurns: s.ReplacedUserTurns,
	}
}

func fromInternalRuntimeState(s coreruntime.RuntimeState) RuntimeState {
	var queue []QueuedTurnState
	if s.Queue != nil {
		queue = make([]QueuedTurnState, len(s.Queue))
		for i, q := range s.Queue {
			queue[i] = QueuedTurnState{
				QueueID:     q.QueueID,
				Position:    q.Position,
				ExecutionID: q.ExecutionID,
				Status:      q.Status,
				CreatedAt:   q.CreatedAt,
			}
		}
	}
	return RuntimeState{Task: fromInternalTaskState(s.Task), Queue: queue}
}

func fromInternalApprovalRequest(a *coreruntime.ApprovalRequest) *ApprovalRequest {
	if a == nil {
		return nil
	}
	return &ApprovalRequest{
		TurnPermission:              PermissionMode(a.TurnPermission),
		ID:                          a.ID,
		AgentID:                     a.AgentID,
		Tool:                        a.Tool,
		Arguments:                   a.Arguments,
		PathGrant:                   a.PathGrant,
		Reason:                      a.Reason,
		Fingerprint:                 a.Fingerprint,
		RequireExplicitConfirmation: a.RequireExplicitConfirmation,
	}
}

func fromInternalToolRecoveryRequest(t *coreruntime.ToolRecoveryRequest) *ToolRecoveryRequest {
	if t == nil {
		return nil
	}
	return &ToolRecoveryRequest{
		InvocationID: t.InvocationID,
		CallID:       t.CallID,
		AgentID:      t.AgentID,
		Tool:         t.Tool,
		Arguments:    t.Arguments,
		RetryAllowed: t.RetryAllowed,
	}
}

func fromInternalPendingModelRecovery(m *coreruntime.PendingModelRecovery) *PendingModelRecovery {
	if m == nil {
		return nil
	}
	return &PendingModelRecovery{
		RunID:        m.RunID,
		InvocationID: m.InvocationID,
		CallID:       m.CallID,
		ExecutionID:  m.ExecutionID,
		Failure:      m.Failure,
	}
}

func fromInternalExternalWaitInfo(w coreruntime.ExternalWaitInfo) ExternalWaitInfo {
	return ExternalWaitInfo{
		ID:           w.ID,
		WaitID:       w.WaitID,
		RunID:        w.RunID,
		InvocationID: w.InvocationID,
		ExecutionID:  w.ExecutionID,
		CallID:       w.CallID,
		AgentID:      w.AgentID,
		Tool:         w.Tool,
		Kind:         w.Kind,
		Reason:       w.Reason,
		ResumeAt:     w.ResumeAt,
		Metadata:     w.Metadata,
		PauseTurn:    w.PauseTurn,
	}
}

func fromInternalExternalWaitInfoPtr(w *coreruntime.ExternalWaitInfo) *ExternalWaitInfo {
	if w == nil {
		return nil
	}
	info := fromInternalExternalWaitInfo(*w)
	return &info
}

func fromInternalExternalWaitInfos(list []coreruntime.ExternalWaitInfo) []ExternalWaitInfo {
	if list == nil {
		return nil
	}
	out := make([]ExternalWaitInfo, len(list))
	for i, w := range list {
		out[i] = fromInternalExternalWaitInfo(w)
	}
	return out
}

func toInternalExternalWaitResult(r ExternalWaitResult) coreruntime.ExternalWaitResult {
	return coreruntime.ExternalWaitResult{
		Output:      r.Output,
		ModelOutput: r.ModelOutput,
		Err:         r.Err,
	}
}

func fromInternalPendingRequest(p coreruntime.PendingRequest) PendingRequest {
	return PendingRequest{
		Kind:          PendingRequestKind(p.Kind),
		ModelRecovery: fromInternalPendingModelRecovery(p.ModelRecovery),
		Approval:      fromInternalApprovalRequest(p.Approval),
		ToolRecovery:  fromInternalToolRecoveryRequest(p.ToolRecovery),
		ExternalWait:  fromInternalExternalWaitInfoPtr(p.ExternalWait),
	}
}

func fromInternalEvent(e coreruntime.Event) Event {
	var stream *ModelStreamEvent
	if e.Stream != nil {
		stream = &ModelStreamEvent{
			LiveTokensPerSecond: e.Stream.LiveTokensPerSecond,
			RequestAttempt:      e.Stream.RequestAttempt,
			RequestID:           e.Stream.RequestID,
			Purpose:             e.Stream.Purpose,
			Type:                e.Stream.Type,
			ItemID:              e.Stream.ItemID,
			OutputIndex:         e.Stream.OutputIndex,
			Delta:               e.Stream.Delta,
			ToolCallID:          e.Stream.ToolCallID,
			ToolName:            e.Stream.ToolName,
			ToolArguments:       e.Stream.ToolArguments,
		}
	}
	var compaction *ContextCompactionDetails
	if e.Compaction != nil {
		compaction = &ContextCompactionDetails{
			FailureReason: e.Compaction.FailureReason,
			Stage:         e.Compaction.Stage,
			Mode:          e.Compaction.Mode,
			Reason:        e.Compaction.Reason,
			Strategy:      e.Compaction.Strategy,
			BeforeTokens:  e.Compaction.BeforeTokens,
			AfterTokens:   e.Compaction.AfterTokens,
			Threshold:     e.Compaction.Threshold,
			Turns:         e.Compaction.Turns,
			Err:           e.Compaction.Err,
		}
	}
	var extEvent *ExtensionEvent
	if e.Extension != nil {
		extEvent = &ExtensionEvent{
			Extension: e.Extension.Extension,
			Type:      e.Extension.Type,
			Payload:   e.Extension.Payload,
		}
	}
	return Event{
		RequestID:            e.RequestID,
		RequestAttempt:       e.RequestAttempt,
		RequestChanges:       e.RequestChanges,
		Kind:                 EventKind(e.Kind),
		CommandID:            e.CommandID,
		CommandStatus:        e.CommandStatus,
		CommandExitCode:      e.CommandExitCode,
		ModelFailure:         e.ModelFailure,
		Cursor:               e.Cursor,
		OccurredAt:           e.OccurredAt,
		QueueID:              e.QueueID,
		TaskID:               e.TaskID,
		InputExecutionID:     e.InputExecutionID,
		ParentExecutionID:    e.ParentExecutionID,
		ExecutionID:          e.ExecutionID,
		SessionID:            e.SessionID,
		Status:               TaskStatus(e.Status),
		BudgetReason:         BudgetReason(e.BudgetReason),
		ContextWindow:        e.ContextWindow,
		EstimatedInputTokens: e.EstimatedInputTokens,
		RequestDurationMs:    e.RequestDurationMs,
		Timing:               fromInternalRequestTiming(e.Timing),
		Speed:                fromInternalGenerationMetrics(e.Speed),
		Tool: ToolCall{
			ExecutionID:  e.Tool.ExecutionID,
			Details:      e.Tool.Details,
			ID:           e.Tool.ID,
			InvocationID: e.Tool.InvocationID,
			AttemptID:    e.Tool.AttemptID,
			AgentID:      e.Tool.AgentID,
			Name:         e.Tool.Name,
			Arguments:    e.Tool.Arguments,
			Duration:     e.Tool.Duration,
			Started:      e.Tool.Started,
			Recovered:    e.Tool.Recovered,
			Failed:       e.Tool.Failed,
			Canceled:     e.Tool.Canceled,
		},
		Usage:        fromInternalUsage(e.Usage),
		UsagePurpose: UsagePurpose(e.UsagePurpose),
		Approval:     fromInternalApprovalRequest(e.Approval),
		ApprovalID:   e.ApprovalID,
		Err:          e.Err,
		AgentID:      e.AgentID,
		AgentName:    e.AgentName,
		AgentRole:    e.AgentRole,
		AgentTask:    e.AgentTask,
		Provider:     e.Provider,
		ModelProfile: e.ModelProfile,
		Model:        e.Model,
		Stream:       stream,
		Compaction:   compaction,
		ToolRecovery: fromInternalToolRecoveryRequest(e.ToolRecovery),
		ExternalWait: fromInternalExternalWaitInfoPtr(e.ExternalWait),
		Extension:    extEvent,
		MemoryStatus: e.MemoryStatus,
		MemoryIDs:    e.MemoryIDs,
	}
}

func fromInternalCompactionResult(r coreruntime.CompactionResult) CompactionResult {
	return CompactionResult{
		Turns:          r.Turns,
		Before:         r.Before,
		After:          r.After,
		Threshold:      r.Threshold,
		Backend:        r.Backend,
		Mode:           r.Mode,
		Fallback:       r.Fallback,
		FallbackReason: r.FallbackReason,
		Compacted:      r.Compacted,
	}
}

func fromInternalProjectInstructions(list []coreruntime.ProjectInstruction) []ProjectInstruction {
	if list == nil {
		return nil
	}
	out := make([]ProjectInstruction, len(list))
	for i, item := range list {
		out[i] = ProjectInstruction{Path: item.Path, Content: item.Content}
	}
	return out
}

func toInternalProjectInstructions(list []ProjectInstruction) []coreruntime.ProjectInstruction {
	if list == nil {
		return nil
	}
	out := make([]coreruntime.ProjectInstruction, len(list))
	for i, item := range list {
		out[i] = coreruntime.ProjectInstruction{Path: item.Path, Content: item.Content}
	}
	return out
}

// Interface adapters bridging package core contracts to core/internal/runtime.

type compactorAdapter struct{ inner ContextCompactor }

func (a compactorAdapter) Compact(ctx context.Context, req coreruntime.ContextCompactionRequest) (coreruntime.CompactionResult, error) {
	res, err := a.inner.Compact(ctx, ContextCompactionRequest{
		Request:             req.Request,
		ContextWindow:       req.ContextWindow,
		ReserveOutputTokens: req.ReserveOutputTokens,
		Ratio:               req.Ratio,
		MeasuredInputTokens: req.MeasuredInputTokens,
		HostContext:         req.HostContext,
		Force:               req.Force,
		Reason:              req.Reason,
		Summarize:           req.Summarize,
	})
	return coreruntime.CompactionResult{
		Turns:          res.Turns,
		Before:         res.Before,
		After:          res.After,
		Threshold:      res.Threshold,
		Backend:        res.Backend,
		Mode:           res.Mode,
		Fallback:       res.Fallback,
		FallbackReason: res.FallbackReason,
		Compacted:      res.Compacted,
	}, err
}

func (a compactorAdapter) Capabilities() []Capability {
	if r, ok := a.inner.(interface{ Capabilities() []Capability }); ok {
		return r.Capabilities()
	}
	return nil
}

type compactorTriggerAdapter struct {
	compactorAdapter
	trigger ContextCompactionTrigger
}

func (a compactorTriggerAdapter) ShouldCompact(req coreruntime.ContextCompactionRequest) bool {
	return a.trigger.ShouldCompact(ContextCompactionRequest{
		Request:             req.Request,
		ContextWindow:       req.ContextWindow,
		ReserveOutputTokens: req.ReserveOutputTokens,
		Ratio:               req.Ratio,
		MeasuredInputTokens: req.MeasuredInputTokens,
		HostContext:         req.HostContext,
		Force:               req.Force,
		Reason:              req.Reason,
		Summarize:           req.Summarize,
	})
}

func adaptCompactor(c ContextCompactor) coreruntime.ContextCompactor {
	if c == nil {
		return nil
	}
	base := compactorAdapter{inner: c}
	if trig, ok := c.(ContextCompactionTrigger); ok {
		return compactorTriggerAdapter{compactorAdapter: base, trigger: trig}
	}
	return base
}

type instructionProviderAdapter struct{ inner InstructionProvider }

func (a instructionProviderAdapter) LoadInstructions(ctx context.Context, req coreruntime.InstructionLoadRequest) ([]coreruntime.ProjectInstruction, error) {
	items, err := a.inner.LoadInstructions(ctx, InstructionLoadRequest{
		SessionID:   req.SessionID,
		ExecutionID: req.ExecutionID,
		AgentID:     req.AgentID,
		ToolName:    req.ToolName,
		ToolArgs:    req.ToolArgs,
		Existing:    fromInternalProjectInstructions(req.Existing),
	})
	return toInternalProjectInstructions(items), err
}

func (a instructionProviderAdapter) Capabilities() []Capability {
	if r, ok := a.inner.(interface{ Capabilities() []Capability }); ok {
		return r.Capabilities()
	}
	return nil
}

func adaptInstructionProvider(p InstructionProvider) coreruntime.InstructionProvider {
	if p == nil {
		return nil
	}
	return instructionProviderAdapter{inner: p}
}

type runtimeContextBuilderAdapter struct{ inner RuntimeContextBuilder }

func (a runtimeContextBuilderAdapter) BuildContext(ctx context.Context, input coreruntime.RuntimeContextInput) (coreruntime.RuntimeContextOutput, error) {
	out, err := a.inner.BuildContext(ctx, RuntimeContextInput{
		SessionID:              input.SessionID,
		ExecutionID:            input.ExecutionID,
		AgentID:                input.AgentID,
		PermissionMode:         input.PermissionMode,
		NoInteractiveDecisions: input.NoInteractiveDecisions,
		Goal:                   input.Goal,
		PersonalInstructions:   input.PersonalInstructions,
		ProjectInstructions:    fromInternalProjectInstructions(input.ProjectInstructions),
		VisibleTools:           input.VisibleTools,
		DefaultSystemPrompt:    input.DefaultSystemPrompt,
		DefaultRuntimeContext:  input.DefaultRuntimeContext,
	})
	return coreruntime.RuntimeContextOutput{
		SystemPrompt:   out.SystemPrompt,
		RuntimeContext: out.RuntimeContext,
	}, err
}

func (a runtimeContextBuilderAdapter) Capabilities() []Capability {
	if r, ok := a.inner.(interface{ Capabilities() []Capability }); ok {
		return r.Capabilities()
	}
	return nil
}

func adaptRuntimeContextBuilder(b RuntimeContextBuilder) coreruntime.RuntimeContextBuilder {
	if b == nil {
		return nil
	}
	return runtimeContextBuilderAdapter{inner: b}
}

type modelRetryPolicyAdapter struct{ inner ModelRetryPolicy }

func (a modelRetryPolicyAdapter) EvaluateRetry(ctx context.Context, input coreruntime.ModelRetryInput) coreruntime.ModelRetryDecision {
	decision := a.inner.EvaluateRetry(ctx, ModelRetryInput{
		SessionID:     input.SessionID,
		ExecutionID:   input.ExecutionID,
		AgentID:       input.AgentID,
		Model:         input.Model,
		Provider:      input.Provider,
		Attempt:       input.Attempt,
		MaxAttempts:   input.MaxAttempts,
		StreamStarted: input.StreamStarted,
		Deadline:      input.Deadline,
		HasDeadline:   input.HasDeadline,
		Err:           input.Err,
		RequestErr:    input.RequestErr,
		DefaultDecision: ModelRetryDecision{
			Action:   ModelRetryAction(input.DefaultDecision.Action),
			Delay:    input.DefaultDecision.Delay,
			Category: input.DefaultDecision.Category,
		},
	})
	return coreruntime.ModelRetryDecision{
		Action:   coreruntime.ModelRetryAction(decision.Action),
		Delay:    decision.Delay,
		Category: decision.Category,
	}
}

func (a modelRetryPolicyAdapter) Capabilities() []Capability {
	if r, ok := a.inner.(interface{ Capabilities() []Capability }); ok {
		return r.Capabilities()
	}
	return nil
}

func adaptModelRetryPolicy(p ModelRetryPolicy) coreruntime.ModelRetryPolicy {
	if p == nil {
		return nil
	}
	return modelRetryPolicyAdapter{inner: p}
}

type sessionSettingsResolverAdapter struct{ inner SessionSettingsResolver }

func (a sessionSettingsResolverAdapter) ValidateSessionSettings(settings coreruntime.SessionSettings, defaults coreruntime.ContextDefaults, profiles map[string]coreruntime.ModelOption) error {
	return a.inner.ValidateSessionSettings(
		fromInternalSessionSettings(settings),
		fromInternalContextDefaults(defaults),
		fromInternalModelOptionsMap(profiles),
	)
}

func (a sessionSettingsResolverAdapter) ResolveTurnSettings(settings coreruntime.SessionSettings, intent coreruntime.TurnSettingsIntent, defaults coreruntime.ContextDefaults, profiles map[string]coreruntime.ModelOption) (coreruntime.ResolvedTurnSettings, error) {
	resolved, err := a.inner.ResolveTurnSettings(
		fromInternalSessionSettings(settings),
		TurnSettingsIntent{ModelOverride: intent.ModelOverride, ExecutionRole: intent.ExecutionRole, Extensions: cloneRawMap(intent.Extensions)},
		fromInternalContextDefaults(defaults),
		fromInternalModelOptionsMap(profiles),
	)
	return coreruntime.ResolvedTurnSettings{
		SessionSettings:      toInternalSessionSettings(resolved.SessionSettings),
		EnforceContextBudget: resolved.EnforceContextBudget,
		Extensions:           cloneRawMap(resolved.Extensions),
	}, err
}

func adaptSessionSettingsResolver(r SessionSettingsResolver) coreruntime.SessionSettingsResolver {
	if r == nil {
		return nil
	}
	return sessionSettingsResolverAdapter{inner: r}
}

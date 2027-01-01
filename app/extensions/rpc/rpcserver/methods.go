package rpcserver

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/afterlune/lune/app/extensions/workflow/analysis"
	"strings"
	"time"

	"github.com/afterlune/lune/app/extensions/mcp"
	"github.com/afterlune/lune/app/extensions/subagent"
	"github.com/afterlune/lune/app/extensions/workflow/askuser"
	"github.com/afterlune/lune/app/extensions/workflow/plan"
	core "github.com/afterlune/lune/app/internal/host"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/taskdiff"
)

type helloParams struct {
	ClientName    string `json:"clientName,omitempty"`
	ClientVersion string `json:"clientVersion,omitempty"`
}

type sessionSummary struct {
	RecoverySource     string                         `json:"recoverySource,omitempty"`
	RecoveryDefault    string                         `json:"recoveryDefault,omitempty"`
	Roles              *subagent.OrchestratorSettings `json:"roles,omitempty"`
	Notice             string                         `json:"notice,omitempty"`
	ID                 string                         `json:"id"`
	UpdatedAt          time.Time                      `json:"updatedAt"`
	DataVersion        int                            `json:"dataVersion"`
	Title              string                         `json:"title"`
	Archived           bool                           `json:"archived"`
	RequiresRebind     bool                           `json:"requiresRebind,omitempty"`
	Settings           sessionSettings                `json:"settings"`
	Analysis           *core.AnalysisMetadata         `json:"analysis,omitempty"`
	ContextEstimate    int64                          `json:"contextEstimate,omitempty"`
	UsageRequests      []core.UsageRecord             `json:"usageRequests,omitempty"`
	AgentUsage         map[string]core.UsageTotals    `json:"agentUsage,omitempty"`
	AgentUsageComplete bool                           `json:"agentUsageComplete"`
	TaskUsage          core.UsageTotals               `json:"taskUsage"`
	SessionUsage       core.UsageTotals               `json:"sessionUsage"`
}

type sessionSettings struct {
	Recovery             string   `json:"recovery,omitempty"`
	MaxOutputTokens      *int64   `json:"maxOutputTokens,omitempty"`
	ModelProfile         string   `json:"modelProfile"`
	ReasoningEffort      string   `json:"reasoningEffort,omitempty"`
	PermissionMode       *string  `json:"permissionMode,omitempty"`
	ContextWindow        *int64   `json:"contextWindow,omitempty"`
	ReserveOutputTokens  *int64   `json:"reserveOutputTokens,omitempty"`
	AutoCompact          *bool    `json:"autoCompact,omitempty"`
	AutoCompactThreshold *float64 `json:"autoCompactThreshold,omitempty"`
}

// An omitted field leaves its owner untouched. Null clears an optional
// context override; an empty reasoning effort explicitly selects Auto.
type settingsChange struct {
	Recovery             *string         `json:"recovery"`
	ModelProfile         *string         `json:"modelProfile"`
	ReasoningEffort      *string         `json:"reasoningEffort"`
	PermissionMode       *string         `json:"permissionMode"`
	ContextWindow        json.RawMessage `json:"contextWindow"`
	MaxOutputTokens      json.RawMessage `json:"maxOutputTokens"`
	ReserveOutputTokens  json.RawMessage `json:"reserveOutputTokens"`
	AutoCompact          json.RawMessage `json:"autoCompact"`
	AutoCompactThreshold json.RawMessage `json:"autoCompactThreshold"`
}

func (p settingsChange) apply(s *core.SessionSettings) error {
	if p.Recovery != nil {
		s.Recovery = *p.Recovery
	}
	if p.ModelProfile != nil {
		if err := subagent.SelectModel(s, *p.ModelProfile); err != nil {
			return err
		}
	}
	if p.ReasoningEffort != nil {
		s.ReasoningEffort = *p.ReasoningEffort
	}
	if p.PermissionMode != nil {
		s.PermissionMode = *p.PermissionMode
	}
	if len(p.ContextWindow) > 0 {
		if err := json.Unmarshal(p.ContextWindow, &s.ContextWindow); err != nil {
			return err
		}
	}
	if len(p.MaxOutputTokens) > 0 {
		if err := json.Unmarshal(p.MaxOutputTokens, &s.MaxOutputTokens); err != nil {
			return err
		}
	}
	if len(p.ReserveOutputTokens) > 0 {
		if err := json.Unmarshal(p.ReserveOutputTokens, &s.ReserveOutputTokens); err != nil {
			return err
		}
	}
	if len(p.AutoCompact) > 0 {
		if err := json.Unmarshal(p.AutoCompact, &s.AutoCompact); err != nil {
			return err
		}
	}
	if len(p.AutoCompactThreshold) > 0 {
		if err := json.Unmarshal(p.AutoCompactThreshold, &s.AutoCompactThreshold); err != nil {
			return err
		}
	}
	return nil
}

func summarizeSession(session core.Session) sessionSummary {
	var roles *subagent.OrchestratorSettings
	if o, err := subagent.OrchestratorFromSession(session.Settings); err == nil && o.Enabled {
		roles = &o
	}
	return sessionSummary{Roles: roles,
		ID: session.ID, UpdatedAt: session.UpdatedAt, DataVersion: session.DataVersion,
		Title: session.Title, Archived: session.Archived, RequiresRebind: session.RequiresRebind,
		Analysis: session.Analysis,
		Settings: sessionSettings{Recovery: session.Settings.Recovery,
			ModelProfile: session.Settings.ModelProfile, ReasoningEffort: session.Settings.ReasoningEffort,
			PermissionMode:  optionalString(session.Settings.PermissionMode),
			MaxOutputTokens: session.Settings.MaxOutputTokens, ContextWindow: session.Settings.ContextWindow, ReserveOutputTokens: session.Settings.ReserveOutputTokens,
			AutoCompact: session.Settings.AutoCompact, AutoCompactThreshold: session.Settings.AutoCompactThreshold,
		},
		ContextEstimate: session.ContextEstimate, UsageRequests: session.UsageRequests, AgentUsage: session.AgentUsage,
		AgentUsageComplete: session.AgentUsageComplete, TaskUsage: session.TaskUsage,
		SessionUsage: session.SessionUsage,
	}
}

func (c *connection) dispatch(method string, raw json.RawMessage) (any, *rpcError) {
	switch method {
	case "workspace.info", "workspace.listDirectory", "workspace.readFile":
		return c.workspaceFiles(method, raw)
	case "turn.lookupSubmission":
		var p struct {
			FromDraft       bool   `json:"fromDraft"`
			SourceSessionID string `json:"sourceSessionId"`
			SubmissionID    string `json:"submissionId"`
		}
		if err := c.readParams(raw, &p); err != nil {
			return nil, err
		}
		p.SourceSessionID = strings.TrimSpace(p.SourceSessionID)
		if p.FromDraft == (p.SourceSessionID != "") || strings.TrimSpace(p.SubmissionID) == "" || len(p.SubmissionID) > 128 {
			return nil, &rpcError{Code: -32602, Message: "choose sourceSessionId or fromDraft and supply a valid submissionId"}
		}
		out, err := c.server.core.InspectSubmission(c.ctx, p.SourceSessionID, p.SubmissionID)
		if err != nil {
			return nil, applicationError(err)
		}
		return out, nil
	case "analysis.apply":
		var p struct {
			SessionID    string `json:"sessionId"`
			SubmissionID string `json:"submissionId"`
		}
		if err := c.readParams(raw, &p); err != nil {
			return nil, err
		}
		if p.SessionID == "" || strings.TrimSpace(p.SubmissionID) == "" || len(p.SubmissionID) > 128 {
			return nil, &rpcError{Code: -32602, Message: "sessionId and valid submissionId required"}
		}
		sub, err := c.analysisService().Apply(c.ctx, p.SessionID, p.SubmissionID)
		if err != nil {
			return nil, applicationError(err)
		}
		return sub, nil
	case "review.start":
		return c.startAnalysis(raw, "review")
	case "review.get":
		return c.getWorkspaceReview(raw)
	case "diagnosis.start":
		return c.startAnalysis(raw, "diagnosis")
	case "diagnosis.get":
		return c.getTaskDiagnosis(raw)
	case "turn.changes":
		var params struct {
			SessionID   string `json:"sessionId"`
			ExecutionID string `json:"executionId"`
			After       string `json:"after"`
			Limit       int    `json:"limit"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		if params.SessionID == "" || params.Limit < 0 || params.Limit > taskdiff.MaxPage || params.After != "" && params.ExecutionID == "" {
			return nil, &rpcError{Code: -32602, Message: "invalid session, cursor or limit"}
		}
		page, err := c.server.core.TaskChanges(c.ctx, params.SessionID, params.ExecutionID, params.After, params.Limit)
		return page, applicationError(err)
	case "session.trajectory":
		return c.trajectory(raw)
	case "session.view":
		return c.sessionView(raw)
	case "session.historyPage":
		return c.historyPage(raw)
	case "session.search":
		return c.searchSessions(raw)
	case "session.fork", "session.rebind", "session.rewindPreview", "session.rewind", "session.compact", "turn.cancelQueued", "turn.cancelWaiting", "turn.cancelPending", "turn.queuedInput", "turn.replaceQueued", "turn.implementPlan":
		return c.manageSession(method, raw)
	case "goal.get", "goal.create", "goal.pause", "goal.resume", "goal.edit", "goal.setBudget", "goal.clear":
		return c.manageGoal(method, raw)
	case "question.saveDraft":
		return c.saveQuestionDraft(raw)
	case "command.list", "command.read", "command.stop", "command.resolve", "command.stopMatching":
		return c.manageCommand(method, raw)
	case "mcp.servers", "mcp.enable", "mcp.disable", "mcp.listPrompts", "mcp.getPrompt", "mcp.listResources", "mcp.listResourceTemplates", "mcp.readResource", "mcp.pendingInteractions":
		return c.manageMCP(method, raw)
	case "session.permission.get":
		var params struct {
			SessionID string `json:"sessionId"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		mode, modeErr := c.server.sessionPermissionMode(c.ctx, params.SessionID)
		if modeErr != nil {
			return nil, modeErr
		}
		return map[string]any{
			"mode": string(mode), "defaultMode": string(c.server.initialPermissionMode),
			"modes": c.server.allowedPermissionModes(c.server.maxPermissionMode), "maxMode": string(c.server.maxPermissionMode),
		}, nil
	case "session.permission.set":
		var params struct {
			SessionID string `json:"sessionId"`
			Mode      string `json:"mode"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		mode, err := c.server.checkedPermissionMode(params.Mode, c.server.maxPermissionMode)
		if err != nil {
			return nil, err
		}
		if err := c.server.core.SetSessionPermissionMode(c.ctx, params.SessionID, mode); err != nil {
			return nil, applicationError(err)
		}
		return map[string]string{"mode": string(mode)}, nil
	case "permission.get":
		return map[string]any{
			"mode":    string(c.server.core.PermissionMode()),
			"modes":   c.server.allowedPermissionModes(c.server.maxPermissionMode),
			"maxMode": string(c.server.maxPermissionMode),
		}, nil
	case "permission.set":
		var params struct {
			Mode string `json:"mode"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		mode := core.PermissionMode(strings.TrimSpace(params.Mode))
		mode, modeErr := c.server.checkedPermissionMode(string(mode), c.server.maxPermissionMode)
		if modeErr != nil {
			return nil, modeErr
		}
		if err := c.server.core.SetPermissionMode(mode); err != nil {
			return nil, applicationError(err)
		}
		return map[string]any{"mode": string(c.server.core.PermissionMode())}, nil

	case "runtime.hello":
		var params helloParams
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		caps := []string{
			"session.defaults", "session.search", "session.fork", "session.rebind", "session.rewind", "session.compact",
			"turn.cancelQueued", "turn.cancelWaiting", "turn.cancelPending", "turn.queuedInput", "turn.replaceQueued", "turn.replaceHistory",
			"agent.interrupt", "turn.plan", "turn.lookupSubmission", "turn.implementPlan", "turn.attachments", "session.historyPage", "session.view", "session.trajectory",
			"goal.manage", "question.draft", "command.control", "turn.pause", "command.resolve", "command.stopMatching", "mcp.inspect", "workspace.files",
			"permission.manage", "session.permission",
			"review.workspace", "review.draft",
			"task.diagnose", "turn.changes", "session.draft",
		}
		if c.server.core.HasTurnScope(analysis.ApplyCapability) {
			caps = append(caps, analysis.ApplyCapability)
		}
		return map[string]any{
			// The logical key locates durable receipts. A separate binding
			// detects a replaced directory at the same address on reconnect.
			"protocolVersion": "1", "workspaceKey": fmt.Sprintf("%x", sha256.Sum256([]byte(c.server.core.Workspace()))),
			"workspaceBinding": fmt.Sprintf("%x", sha256.Sum256([]byte(c.server.core.WorkspaceIdentity()))),
			"client":           map[string]string{"name": params.ClientName, "version": params.ClientVersion},
			"transports":       []string{"stdio", "wss"},
			"maxMessageBytes":  MaxMessageBytes,
			"permissionMode":   string(c.server.initialPermissionMode),
			"capabilities":     caps,
		}, nil
	case "session.defaults":
		var params struct {
			Settings *settingsChange `json:"settings"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		draft := core.SessionSettings{PermissionMode: string(c.server.initialPermissionMode)}
		notice, err := c.applyPreferences(&draft, true)
		if err != nil {
			return nil, applicationError(err)
		}
		if p := params.Settings; p != nil {
			if optErr := c.checkSettings(p); optErr != nil {
				return nil, optErr
			}
			if err := p.apply(&draft); err != nil {
				return nil, applicationError(err)
			}
		}
		resolved, err := c.server.core.ResolveSessionSettings(draft)
		if err != nil {
			return nil, applicationError(err)
		}
		summary := summarizeSession(core.Session{Settings: resolved})
		return map[string]any{"settings": summary.Settings, "roles": summary.Roles, "notice": notice,
			"recoveryDefault": c.server.core.RecoveryMode(resolved),
			"recoverySource":  c.server.core.RecoverySource(resolved)}, nil
	case "session.create":
		var params struct {
			History         json.RawMessage `json:"history"`
			Interactive     bool            `json:"interactive"`
			ModelProfile    string          `json:"modelProfile"`
			ReasoningEffort string          `json:"reasoningEffort"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		draft := core.SessionSettings{ModelProfile: params.ModelProfile, ReasoningEffort: params.ReasoningEffort, PermissionMode: string(c.server.initialPermissionMode)}
		notice, err := c.applyPreferences(&draft, params.Interactive)
		if err != nil {
			return nil, applicationError(err)
		}
		session, err := c.server.core.CreateSessionWithSettings(c.ctx, params.History, draft)
		if err != nil {
			return nil, applicationError(err)
		}
		summary := summarizeSession(session)
		summary.Notice = notice
		return summary, nil
	case "session.list":
		var params struct {
			Offset          int  `json:"offset"`
			Limit           int  `json:"limit"`
			IncludeArchived bool `json:"includeArchived"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		if params.Offset < 0 || params.Limit < 0 || params.Limit > 500 {
			return nil, &rpcError{Code: -32602, Message: "offset must be non-negative and limit must be between 0 and 500"}
		}
		if params.Limit == 0 {
			params.Limit = 50
		}
		sessions, err := c.server.core.ListSessionPage(c.ctx, params.Offset, params.Limit, params.IncludeArchived)
		if err != nil {
			return nil, applicationError(err)
		}
		result := make([]sessionSummary, 0, len(sessions))
		for _, session := range sessions {
			result = append(result, summarizeSession(session))
		}
		return result, nil
	case "session.get":
		var params struct {
			SessionID string `json:"sessionId"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		session, err := c.server.core.GetSession(c.ctx, params.SessionID)
		if err != nil {
			return nil, applicationError(err)
		}
		return summarizeSession(session), nil
	case "session.history":
		var params struct {
			SessionID string `json:"sessionId"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		session, err := c.server.core.GetSession(c.ctx, params.SessionID)
		if err != nil {
			return nil, applicationError(err)
		}
		return session.History, nil
	case "session.setTitle":
		var params struct {
			SessionID string `json:"sessionId"`
			Title     string `json:"title"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		if err := c.server.core.SetSessionTitle(c.ctx, params.SessionID, params.Title); err != nil {
			return nil, applicationError(err)
		}
		return map[string]bool{"updated": true}, nil
	case "session.setSettings":
		var params struct {
			SessionID      string          `json:"sessionId"`
			Settings       *settingsChange `json:"settings"`
			RememberModel  bool            `json:"rememberModel"`
			RememberEffort bool            `json:"rememberEffort"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		patch := params.Settings
		if patch == nil || params.RememberModel && patch.ModelProfile == nil || params.RememberEffort && patch.ReasoningEffort == nil {
			return nil, &rpcError{Code: -32602, Message: "missing settings change"}
		}
		if err := c.checkSettings(patch); err != nil {
			return nil, err
		}
		saved, err := c.server.core.ModifySessionSettings(c.ctx, params.SessionID, patch.apply)
		if err != nil {
			return nil, applicationError(err)
		}
		summary := summarizeSession(core.Session{Settings: saved})
		result := map[string]any{"updated": true, "settings": summary.Settings, "roles": summary.Roles}
		if p := c.server.preferences; p != nil {
			// A workspace preference is a separate commit. Failure cannot undo
			// the session update or justify restoring a stale local snapshot.
			var prefErr error
			if params.RememberModel {
				prefErr = p.SelectModel(saved.ModelProfile)
			}
			if params.RememberEffort {
				prefErr = errors.Join(prefErr, p.SetEffort(saved.ReasoningEffort))
			}
			if prefErr != nil {
				result["notice"] = "Session updated, but the workspace preference could not be saved."
			}
		}
		return result, nil
	case "session.setArchived":
		var params struct {
			SessionID string `json:"sessionId"`
			Archived  bool   `json:"archived"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		if err := c.server.core.SetSessionArchived(c.ctx, params.SessionID, params.Archived); err != nil {
			return nil, applicationError(err)
		}
		return map[string]bool{"updated": true}, nil
	case "session.delete":
		var params struct {
			SessionID string `json:"sessionId"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		if err := c.server.core.DeleteSession(c.ctx, params.SessionID); err != nil {
			return nil, applicationError(err)
		}
		return map[string]bool{"deleted": true}, nil
	case "model.list":
		return c.server.core.ListModelProfiles(), nil
	case "runtime.state":
		var params struct {
			SessionID string `json:"sessionId"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		return c.withDormantRuntime(c.ctx, params.SessionID, func(runtime *core.SessionRuntime) (any, error) {
			return runtime.State(c.ctx)
		})
	case "runtime.pending":
		var params struct {
			SessionID string `json:"sessionId"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		return c.withDormantRuntime(c.ctx, params.SessionID, func(runtime *core.SessionRuntime) (any, error) {
			pending, err := runtime.PendingRequests(c.ctx)
			if err != nil {
				return nil, err
			}
			return c.server.enrichPendingRequests(c.ctx, params.SessionID, pending), nil
		})
	case "turn.submit":
		return c.submitTurn(raw)
	case "turn.replaceHistory":
		return c.replaceHistoryAndSubmitTurn(raw)
	case "turn.wait":
		var params struct {
			SessionID   string `json:"sessionId"`
			ExecutionID string `json:"executionId"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		return c.withRuntime(c.ctx, params.SessionID, func(runtime *core.SessionRuntime) (any, error) {
			res, err := runtime.WaitTurn(c.ctx, params.ExecutionID)
			if err != nil {
				return res, err
			}
			var proposed *plan.ProposedPlan
			if res.Status == core.TaskCompleted {
				proposed = plan.Extract(res.Response)
			}
			return struct {
				core.TurnResult
				ProposedPlan *plan.ProposedPlan `json:"proposedPlan,omitempty"`
			}{TurnResult: res, ProposedPlan: proposed}, nil
		})
	case "agent.interrupt":
		var p struct {
			SessionID   string `json:"sessionId"`
			ExecutionID string `json:"executionId"`
			AgentID     string `json:"agentId"`
		}
		if err := c.readParams(raw, &p); err != nil {
			return nil, err
		}
		return c.withDormantRuntime(c.ctx, p.SessionID, func(rt *core.SessionRuntime) (any, error) {
			stopped, err := rt.InterruptAgent(c.ctx, p.ExecutionID, p.AgentID)
			return map[string]bool{"interrupted": stopped}, err
		})
	case "turn.interrupt", "turn.pause":
		var params struct {
			SessionID   string `json:"sessionId"`
			ExecutionID string `json:"executionId"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		return c.withDormantRuntime(c.ctx, params.SessionID, func(runtime *core.SessionRuntime) (any, error) {
			if method == "turn.pause" {
				requested, err := runtime.PauseRunning(c.ctx, params.ExecutionID)
				return map[string]bool{"requested": requested}, err
			}
			interrupted, err := runtime.Interrupt(c.ctx, params.ExecutionID)
			return map[string]bool{"interrupted": interrupted}, err
		})
	case "turn.pauseRecovery":
		var params struct {
			SessionID   string `json:"sessionId"`
			ExecutionID string `json:"executionId"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		return c.withRuntime(c.ctx, params.SessionID, func(runtime *core.SessionRuntime) (any, error) {
			err := runtime.PauseRecovery(c.ctx, params.ExecutionID)
			return map[string]bool{"paused": err == nil}, err
		})
	case "turn.recover":
		var params struct {
			ExecutionID string                 `json:"executionId"`
			CallID      string                 `json:"callId"`
			Recovery    string                 `json:"recovery"`
			SessionID   string                 `json:"sessionId"`
			Execution   *core.ExecutionOptions `json:"execution"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		return c.withRuntime(c.ctx, params.SessionID, func(runtime *core.SessionRuntime) (any, error) {
			if params.ExecutionID != "" || params.CallID != "" || params.Recovery != "" {
				if params.Execution != nil {
					return nil, errors.New("cannot replace execution limits in a model retry")
				}
				return runtime.RetryModel(c.ctx, params.ExecutionID, params.CallID, params.Recovery, c.server.maxPermissionMode)
			}
			if params.Execution == nil {
				return runtime.RecoverWithPermissionLimit(c.ctx, c.server.maxPermissionMode)
			}
			return runtime.RecoverWithPermissionLimit(c.ctx, c.server.maxPermissionMode, *params.Execution)
		})
	case "turn.discardPaused":
		var params struct {
			SessionID string `json:"sessionId"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		return c.withRuntime(c.ctx, params.SessionID, func(runtime *core.SessionRuntime) (any, error) {
			discarded, err := runtime.DiscardPaused(c.ctx)
			return map[string]bool{"discarded": discarded}, err
		})
	case "approval.resolve":
		var params struct {
			SessionID string                      `json:"sessionId"`
			ID        string                      `json:"id"`
			Decision  publictool.ApprovalDecision `json:"decision"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		return c.withRuntime(c.ctx, params.SessionID, func(runtime *core.SessionRuntime) (any, error) {
			return map[string]bool{"resolved": true}, runtime.ResolveApprovalWithPermissionLimit(c.ctx, params.ID, params.Decision, c.server.maxPermissionMode)
		})
	case "question.resolve":
		var params struct {
			SessionID string         `json:"sessionId"`
			Answer    askuser.Answer `json:"answer"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		return c.withRuntime(c.ctx, params.SessionID, func(_ *core.SessionRuntime) (any, error) {
			if c.server.askUser == nil {
				return nil, errors.New("ask_user controller is unavailable")
			}
			return map[string]bool{"resolved": true}, c.server.askUser.ResolveUserQuestionWithPermissionLimit(c.ctx, params.SessionID, params.Answer, c.server.maxPermissionMode)
		})
	case "interaction.resolve":
		var params struct {
			SessionID string          `json:"sessionId"`
			ID        string          `json:"id"`
			Response  json.RawMessage `json:"response"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		if c.server.mcpInteractions == nil {
			return nil, applicationError(mcp.ErrInteractionUnsupported)
		}
		if err := c.server.mcpInteractions.ResolveMCPInteraction(params.SessionID, params.ID, params.Response); err != nil {
			return nil, applicationError(err)
		}
		return map[string]bool{"resolved": true}, nil
	case "toolRecovery.resolve":
		var params struct {
			SessionID    string `json:"sessionId"`
			InvocationID string `json:"invocationId"`
			core.ToolRecoveryResolution
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		return c.withRuntime(c.ctx, params.SessionID, func(runtime *core.SessionRuntime) (any, error) {
			return map[string]bool{"resolved": true}, runtime.ResolveToolRecovery(c.ctx, params.InvocationID, params.ToolRecoveryResolution)
		})
	case "externalWait.complete":
		var params struct {
			SessionID   string                  `json:"sessionId"`
			RequestID   string                  `json:"requestId"`
			Output      string                  `json:"output,omitempty"`
			ModelOutput *publicmodel.ToolOutput `json:"modelOutput,omitempty"`
			Error       string                  `json:"error,omitempty"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		if strings.TrimSpace(params.SessionID) == "" || strings.TrimSpace(params.RequestID) == "" {
			return nil, &rpcError{Code: -32602, Message: "sessionId and requestId are required"}
		}
		return c.withRuntime(c.ctx, params.SessionID, func(runtime *core.SessionRuntime) (any, error) {
			return map[string]bool{"completed": true}, runtime.CompleteExternalWaitWithPermissionLimit(c.ctx, params.RequestID, core.ExternalWaitResult{
				Output:      params.Output,
				ModelOutput: params.ModelOutput,
				Err:         params.Error,
			}, c.server.maxPermissionMode)
		})
	case "runtime.subscribe":
		return c.subscribe(raw)
	case "runtime.unsubscribe":
		var params struct {
			SubscriptionID string `json:"subscriptionId"`
		}
		if err := c.readParams(raw, &params); err != nil {
			return nil, err
		}
		return map[string]bool{"unsubscribed": c.unsubscribe(params.SubscriptionID)}, nil
	default:
		return nil, &rpcError{Code: -32601, Message: "method not found", Data: method}
	}
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	copy := value
	return &copy
}

type submitParams struct {
	SessionID     string                `json:"sessionId"`
	SubmissionID  string                `json:"submissionId"`
	Input         json.RawMessage       `json:"input"`
	Mode          core.SubmissionMode   `json:"mode"`
	PlanMode      bool                  `json:"planMode,omitempty"`
	Attachments   []attachment          `json:"attachments,omitempty"`
	Model         string                `json:"model,omitempty"`
	MaxToolRounds int                   `json:"maxToolRounds,omitempty"`
	Execution     core.ExecutionOptions `json:"execution,omitempty"`
	ResponseText  *core.ResponseText    `json:"responseText,omitempty"`
}

func (c *connection) submitTurn(raw json.RawMessage) (any, *rpcError) {
	var params submitParams
	if err := c.readParams(raw, &params); err != nil {
		return nil, err
	}
	if strings.TrimSpace(params.SubmissionID) == "" || len(params.SubmissionID) > 128 {
		return nil, &rpcError{Code: -32602, Message: "submissionId is required and must be at most 128 characters"}
	}
	if len(params.Input) == 0 || !json.Valid(params.Input) {
		return nil, &rpcError{Code: -32602, Message: "input must be valid JSON"}
	}
	if params.PlanMode && params.Mode == core.SteerInput {
		return nil, &rpcError{Code: -32602, Message: "a Plan turn must run separately from the current task"}
	}
	if params.Mode == "" {
		params.Mode = core.StartIfIdle
	}
	digestInput, err := json.Marshal(params)
	if err != nil {
		return nil, applicationError(err)
	}
	digest := sha256.Sum256(digestInput)
	input, err := submittedInput(params.Input, params.Attachments)
	if err != nil {
		return nil, &rpcError{Code: -32602, Message: err.Error()}
	}
	request := core.TurnRequest{
		Input: input, Model: params.Model, Extensions: plan.TurnExtensions(params.PlanMode),
		MaxToolRounds: params.MaxToolRounds, Execution: params.Execution, ResponseText: params.ResponseText,
	}
	mode, modeErr := c.server.sessionPermissionMode(c.ctx, params.SessionID)
	if modeErr != nil {
		return nil, modeErr
	}
	request.PermissionMode = mode
	request.PermissionLimit = c.server.maxPermissionMode
	return c.withRuntime(c.ctx, params.SessionID, func(runtime *core.SessionRuntime) (any, error) {
		return runtime.SubmitTurnWithID(c.ctx, request, params.Mode, params.SubmissionID, digest[:])
	})
}

func (c *connection) replaceHistoryAndSubmitTurn(raw json.RawMessage) (any, *rpcError) {
	var params struct {
		SessionID     string                `json:"sessionId"`
		SubmissionID  string                `json:"submissionId"`
		Turns         int                   `json:"turns"`
		HistoryDigest string                `json:"historyDigest"`
		Input         json.RawMessage       `json:"input"`
		Mode          core.SubmissionMode   `json:"mode,omitempty"`
		PlanMode      bool                  `json:"planMode,omitempty"`
		Attachments   []attachment          `json:"attachments,omitempty"`
		Model         string                `json:"model,omitempty"`
		MaxToolRounds int                   `json:"maxToolRounds,omitempty"`
		Execution     core.ExecutionOptions `json:"execution,omitempty"`
		ResponseText  *core.ResponseText    `json:"responseText,omitempty"`
	}
	if err := c.readParams(raw, &params); err != nil {
		return nil, err
	}
	if strings.TrimSpace(params.SubmissionID) == "" || len(params.SubmissionID) > 128 || params.Turns <= 0 || len(params.HistoryDigest) != 64 {
		return nil, &rpcError{Code: -32602, Message: "submissionId, positive turns, and a history preview digest are required"}
	}
	if len(params.Input) == 0 || !json.Valid(params.Input) {
		return nil, &rpcError{Code: -32602, Message: "input must be valid JSON"}
	}
	if params.Mode == "" {
		params.Mode = core.StartIfIdle
	}
	if params.Mode != core.StartIfIdle {
		return nil, &rpcError{Code: -32602, Message: "history replacement must start only when the session is idle"}
	}
	digestInput, err := json.Marshal(params)
	if err != nil {
		return nil, applicationError(err)
	}
	digest := sha256.Sum256(digestInput)
	input, err := submittedInput(params.Input, params.Attachments)
	if err != nil {
		return nil, &rpcError{Code: -32602, Message: err.Error()}
	}
	request := core.TurnRequest{
		Input: input, Model: params.Model, Extensions: plan.TurnExtensions(params.PlanMode),
		MaxToolRounds: params.MaxToolRounds, Execution: params.Execution, ResponseText: params.ResponseText,
	}
	mode, modeErr := c.server.sessionPermissionMode(c.ctx, params.SessionID)
	if modeErr != nil {
		return nil, modeErr
	}
	request.PermissionMode = mode
	request.PermissionLimit = c.server.maxPermissionMode
	return c.withRuntime(c.ctx, params.SessionID, func(runtime *core.SessionRuntime) (any, error) {
		return runtime.ReplaceHistoryAndSubmitTurnWithID(c.ctx, params.Turns, params.HistoryDigest, request, params.SubmissionID, digest[:])
	})
}

func (c *connection) subscribe(raw json.RawMessage) (any, *rpcError) {
	var params struct {
		SessionID      string `json:"sessionId"`
		SubscriptionID string `json:"subscriptionId"`
		AfterCursor    *int64 `json:"afterCursor"`
		FromNow        bool   `json:"fromNow"`
	}
	if err := c.readParams(raw, &params); err != nil {
		return nil, err
	}
	var cursor int64
	if params.AfterCursor != nil {
		if params.FromNow {
			return nil, &rpcError{Code: -32602, Message: "specify either afterCursor or fromNow"}
		}
		cursor = *params.AfterCursor
	}
	if params.SubscriptionID == "" || len(params.SubscriptionID) > 128 || cursor < 0 {
		return nil, &rpcError{Code: -32602, Message: "subscriptionId (up to 128 characters) and a non-negative afterCursor are required"}
	}
	c.mu.Lock()
	if _, exists := c.subscriptions[params.SubscriptionID]; exists || len(c.subscriptions) >= maxSubscriptionsPerConnection {
		c.mu.Unlock()
		return nil, &rpcError{Code: -32001, Message: "subscription id is already in use or the connection subscription limit was reached"}
	}
	c.mu.Unlock()
	runtime, err := c.server.core.OpenSessionRuntime(c.ctx, params.SessionID)
	if err != nil {
		return nil, applicationError(err)
	}
	if params.FromNow {
		cursor, err = runtime.LatestRuntimeEventCursor(c.ctx)
		if err != nil {
			_ = runtime.Close(context.Background())
			return nil, applicationError(err)
		}
	}
	ctx, cancel := context.WithCancel(c.ctx)
	events, err := runtime.SubscribeEventsWithReplayComplete(ctx, cursor)
	if err != nil {
		cancel()
		_ = runtime.Close(context.Background())
		return nil, applicationError(err)
	}
	sub := &subscription{cancel: cancel, runtime: runtime, ready: make(chan struct{}), done: make(chan struct{})}
	c.mu.Lock()
	if _, exists := c.subscriptions[params.SubscriptionID]; exists || len(c.subscriptions) >= maxSubscriptionsPerConnection {
		c.mu.Unlock()
		cancel()
		_ = runtime.Close(context.Background())
		return nil, &rpcError{Code: -32001, Message: "subscription id is already in use or the connection subscription limit was reached"}
	}
	c.subscriptions[params.SubscriptionID] = sub
	c.mu.Unlock()
	c.server.retainInteractiveSession(params.SessionID)
	c.eventWG.Add(1)
	go func() {
		defer c.eventWG.Done()
		defer close(sub.done)
		defer func() {
			c.server.releaseInteractiveSession(params.SessionID)
			_ = runtime.Close(context.Background())
		}()
		select {
		case <-sub.ready:
		case <-ctx.Done():
			return
		}
		c.forwardEvents(ctx, params.SubscriptionID, params.SessionID, events)
		cancel()
		c.mu.Lock()
		if c.subscriptions[params.SubscriptionID] == sub {
			delete(c.subscriptions, params.SubscriptionID)
		}
		c.mu.Unlock()
	}()
	return subscriptionReady{
		result: map[string]string{"subscriptionId": params.SubscriptionID},
		ready:  sub.ready,
	}, nil
}

// A closed session stream need not close its transport. Notify the subscriber
// once on an unexpected end, including a Core failure followed by EOF.
func (c *connection) forwardEvents(ctx context.Context, id, sessionID string, events <-chan core.Event) {
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-events:
			if ctx.Err() != nil {
				return
			}
			if !ok {
				event = core.Event{Kind: core.EventRuntimeStreamFailed, SessionID: sessionID}
			}
			if err := c.notify("runtime.event", map[string]any{"subscriptionId": id, "event": event}); err != nil || event.Kind == core.EventRuntimeStreamFailed {
				return
			}
		}
	}
}

func (c *connection) unsubscribe(id string) bool {
	c.mu.Lock()
	sub := c.subscriptions[id]
	if sub != nil {
		delete(c.subscriptions, id)
		sub.cancel()
	}
	c.mu.Unlock()
	if sub == nil {
		return false
	}
	<-sub.done
	return true
}

func (s *Server) checkedPermissionMode(raw string, maxMode core.PermissionMode) (core.PermissionMode, *rpcError) {
	p := s.core.PermissionProvider()
	name := strings.TrimSpace(raw)
	if _, ok := p.Resolve(name); !ok {
		name = strings.ToLower(name)
		if _, ok := p.Resolve(name); !ok {
			return "", &rpcError{Code: -32602, Message: "unknown permission mode"}
		}
	}
	if maxMode != "" {
		if v, err := p.Restrict(name, string(maxMode)); err != nil || v != name {
			return "", &rpcError{Code: -32001, Message: "permission mode exceeds server maximum"}
		}
	}
	return core.PermissionMode(name), nil
}

func (s *Server) sessionPermissionMode(ctx context.Context, sessionID string) (core.PermissionMode, *rpcError) {
	if strings.TrimSpace(sessionID) == "" {
		return "", &rpcError{Code: -32602, Message: "sessionId is required"}
	}
	saved, err := s.core.SessionMetadata(ctx, sessionID)
	if err != nil {
		return "", applicationError(err)
	}
	mode := s.initialPermissionMode
	if saved.Settings.PermissionMode != "" {
		mode = core.PermissionMode(saved.Settings.PermissionMode)
	}
	capped, err := s.core.PermissionProvider().Restrict(string(mode), string(s.maxPermissionMode))
	if err != nil {
		return "", applicationError(err)
	}
	return core.PermissionMode(capped), nil
}

func (s *Server) allowedPermissionModes(maxMode core.PermissionMode) []string {
	var modes []string
	for _, m := range s.core.PermissionProvider().Modes() {
		if _, err := s.checkedPermissionMode(m.Name, maxMode); err == nil {
			modes = append(modes, m.Name)
		}
	}
	return modes
}

func (c *connection) applyPreferences(draft *core.SessionSettings, interactive bool) (string, error) {
	var notice string
	if p := c.server.preferences; interactive && p != nil {
		choice, note, err := p.Load()
		if err != nil {
			return "", err
		}
		notice = note
		draft.ModelProfile, draft.ReasoningEffort, draft.FastMode = choice.ModelProfile, choice.ReasoningEffort, choice.FastMode
		if o, err := subagent.OrchestratorFromSession(choice); err != nil {
			return "", err
		} else if err = subagent.SetOrchestratorOnSession(draft, o); err != nil {
			return "", err
		}
	}
	return notice, nil
}

func (c *connection) checkSettings(patch *settingsChange) *rpcError {
	if patch.PermissionMode == nil {
		return nil
	}
	mode, err := c.server.checkedPermissionMode(*patch.PermissionMode, c.server.maxPermissionMode)
	if err != nil {
		return err
	}
	value := string(mode)
	patch.PermissionMode = &value
	return nil
}

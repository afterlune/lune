package rpcserver

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/afterlune/lune/app/extensions/mcp"
	"github.com/afterlune/lune/app/extensions/workflow/askuser"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	"github.com/afterlune/lune/app/extensions/workflow/plan"
	"github.com/afterlune/lune/app/internal/assistanttext"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/logcmd"
)

func historyDigest(raw json.RawMessage) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }

func chatText(content json.RawMessage) string {
	var text string
	if json.Unmarshal(content, &text) == nil {
		return text
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &parts) != nil {
		return ""
	}
	var builder strings.Builder
	for _, part := range parts {
		if part.Text != "" {
			builder.WriteString(part.Text)
			builder.WriteByte('\n')
		}
	}
	return strings.TrimSpace(builder.String())
}

func containsChatText(session core.Session, term string) bool {
	if strings.Contains(strings.ToLower(session.Title), term) || strings.Contains(strings.ToLower(session.ID), term) {
		return true
	}
	for _, item := range assistanttext.Transcript(session.History) {
		if item.Type == "message" && (item.Role == "assistant" || item.Role == "user") &&
			strings.Contains(strings.ToLower(chatText(item.Content)), term) {
			return true
		}
	}
	return false
}

func (c *connection) searchSessions(raw json.RawMessage) (any, *rpcError) {
	var params struct {
		Query           string `json:"query"`
		Offset          int    `json:"offset"`
		Limit           int    `json:"limit"`
		IncludeArchived bool   `json:"includeArchived"`
	}
	if err := c.readParams(raw, &params); err != nil {
		return nil, err
	}
	term := strings.ToLower(strings.TrimSpace(params.Query))
	if term == "" || len(term) > 512 || params.Offset < 0 || params.Limit < 0 || params.Limit > 100 {
		return nil, &rpcError{Code: -32602, Message: "query, non-negative offset, and limit up to 100 are required"}
	}
	if params.Limit == 0 {
		params.Limit = 50
	}
	const pageSize = 100
	matches := make([]sessionSummary, 0, params.Limit)
	skipped := 0
	for offset := 0; ; offset += pageSize {
		page, err := c.server.core.ListSessionPage(c.ctx, offset, pageSize, params.IncludeArchived)
		if err != nil {
			return nil, applicationError(err)
		}
		for _, saved := range page {
			if !containsChatText(saved, term) {
				continue
			}
			if skipped < params.Offset {
				skipped++
				continue
			}
			matches = append(matches, summarizeSession(saved))
			if len(matches) == params.Limit {
				return matches, nil
			}
		}
		if len(page) < pageSize {
			return matches, nil
		}
	}
}

func (c *connection) manageSession(method string, raw json.RawMessage) (any, *rpcError) {
	if method == "turn.cancelWaiting" {
		var p struct {
			SessionID    string   `json:"sessionId"`
			ExecutionIDs []string `json:"executionIds"`
		}
		if err := c.readParams(raw, &p); err != nil {
			return nil, err
		}
		if len(p.ExecutionIDs) == 0 {
			return nil, &rpcError{Code: -32602, Message: "executionIds required"}
		}
		return c.withDormantRuntime(c.ctx, p.SessionID, func(rt *core.SessionRuntime) (any, error) {
			ids, err := rt.CancelWaitingTurns(c.ctx, p.ExecutionIDs)
			return map[string][]string{"cancelledExecutionIds": ids}, err
		})
	}
	var params struct {
		SessionID   string `json:"sessionId"`
		ExecutionID string `json:"executionId"`
		Turns       int    `json:"turns"`
		Digest      string `json:"digest"`
	}
	if err := c.readParams(raw, &params); err != nil {
		return nil, err
	}
	switch method {
	case "session.fork":
		saved, err := c.server.core.ForkSession(c.ctx, params.SessionID)
		if err != nil {
			return nil, applicationError(err)
		}
		return summarizeSession(saved), nil
	case "session.rebind":
		saved, err := c.server.core.RebindSession(c.ctx, params.SessionID)
		if err != nil {
			return nil, applicationError(err)
		}
		return summarizeSession(saved), nil
	case "session.compact":
		result, err := c.server.core.Compact(c.ctx, params.SessionID)
		return result, applicationError(err)
	case "session.rewindPreview":
		if params.Turns <= 0 {
			return nil, &rpcError{Code: -32602, Message: "turns must be positive"}
		}
		saved, err := c.server.core.GetSession(c.ctx, params.SessionID)
		if err != nil {
			return nil, applicationError(err)
		}
		var turns []string
		for _, item := range assistanttext.Transcript(saved.History) {
			if item.Type != "message" || item.Role != "user" {
				continue
			}
			text := chatText(item.Content)
			runes := []rune(text)
			if len(runes) > 120 {
				text = string(runes[:120]) + "…"
			}
			if text == "" {
				text = "(attachment)"
			}
			turns = append(turns, text)
		}
		count := min(len(turns), params.Turns)
		excerpts := turns[len(turns)-min(count, 10):]
		return map[string]any{"removed": count, "digest": historyDigest(saved.History), "excerpts": excerpts}, nil
	case "session.rewind":
		if params.Turns <= 0 || len(params.Digest) != 64 {
			return nil, &rpcError{Code: -32602, Message: "turns and a preview digest are required"}
		}
		removed, err := c.server.core.RewindSessionIfCurrent(c.ctx, params.SessionID, params.Turns, params.Digest)
		return map[string]int{"removed": removed}, applicationError(err)
	case "turn.cancelQueued":
		return c.withDormantRuntime(c.ctx, params.SessionID, func(runtime *core.SessionRuntime) (any, error) {
			err := runtime.CancelQueuedTurn(c.ctx, params.ExecutionID)
			return map[string]bool{"cancelled": err == nil}, err
		})
	case "turn.cancelPending":
		return c.withDormantRuntime(c.ctx, params.SessionID, func(runtime *core.SessionRuntime) (any, error) {
			cancelled, err := runtime.CancelPendingTurns(c.ctx)
			if cancelled == nil {
				cancelled = []string{}
			}
			return map[string]any{"cancelledExecutionIds": cancelled}, err
		})
	case "turn.queuedInput":
		if params.ExecutionID == "" {
			return nil, &rpcError{Code: -32602, Message: "executionId is required"}
		}
		return c.withDormantRuntime(c.ctx, params.SessionID, func(rt *core.SessionRuntime) (any, error) {
			return rt.QueuedInput(c.ctx, params.ExecutionID)
		})
	case "turn.replaceQueued":
		var replaceParams struct {
			SessionID   string          `json:"sessionId"`
			ExecutionID string          `json:"executionId"`
			Input       json.RawMessage `json:"input"`
			Version     string          `json:"version"`
			Attachments []attachment    `json:"attachments,omitempty"`
		}
		if err := c.readParams(raw, &replaceParams); err != nil {
			return nil, err
		}
		if strings.TrimSpace(replaceParams.ExecutionID) == "" {
			return nil, &rpcError{Code: -32602, Message: "executionId is required"}
		}
		if len(replaceParams.Version) != 64 {
			return nil, &rpcError{Code: -32602, Message: "queued input version is required"}
		}
		var prompt *string
		if json.Unmarshal(replaceParams.Input, &prompt) != nil || prompt == nil || len(*prompt) > maxAttachmentTextBytes {
			return nil, &rpcError{Code: -32602, Message: "queued input must be plain text of at most 128 KiB"}
		}
		input, err := submittedInput(replaceParams.Input, replaceParams.Attachments)
		if err != nil {
			return nil, &rpcError{Code: -32602, Message: err.Error()}
		}
		limit, modeErr := c.server.sessionPermissionMode(c.ctx, replaceParams.SessionID)
		if modeErr != nil {
			return nil, modeErr
		}
		return c.withDormantRuntime(c.ctx, replaceParams.SessionID, func(runtime *core.SessionRuntime) (any, error) {
			submission, cancelled, err := runtime.ReplaceQueuedTurnInput(c.ctx, replaceParams.ExecutionID, core.QueuedEdit{Version: replaceParams.Version, Input: input, PermissionLimit: limit, ClearAttachments: replaceParams.Attachments != nil && len(replaceParams.Attachments) == 0})
			if cancelled == nil {
				cancelled = []string{}
			}
			return map[string]any{"submission": submission, "cancelledExecutionIds": cancelled}, err
		})
	case "turn.implementPlan":
		var planParams struct {
			SubmissionID      string                  `json:"submissionId"`
			SessionID         string                  `json:"sessionId"`
			SourceExecutionID string                  `json:"sourceExecutionId"`
			Mode              plan.ImplementationMode `json:"mode,omitempty"`
		}
		if err := c.readParams(raw, &planParams); err != nil {
			return nil, err
		}
		if strings.TrimSpace(planParams.SubmissionID) == "" || len(planParams.SubmissionID) > 128 {
			return nil, &rpcError{Code: -32602, Message: "valid submissionId is required"}
		}
		if strings.TrimSpace(planParams.SourceExecutionID) == "" {
			return nil, &rpcError{Code: -32602, Message: "sourceExecutionId is required"}
		}
		if planParams.Mode == "" {
			planParams.Mode = plan.ImplementSameContext
		}
		if planParams.Mode != plan.ImplementSameContext && planParams.Mode != plan.ImplementNewContext {
			return nil, &rpcError{Code: -32602, Message: "mode must be same_context or new_context"}
		}
		permissionMode, modeErr := c.server.sessionPermissionMode(c.ctx, planParams.SessionID)
		if modeErr != nil {
			return nil, modeErr
		}
		return c.withRuntime(c.ctx, planParams.SessionID, func(_ *core.SessionRuntime) (any, error) {
			return plan.ImplementPlan(c.ctx, c.server.core, planParams.SessionID, planParams.SourceExecutionID, plan.ImplementationOptions{
				SubmissionID: planParams.SubmissionID, Mode: planParams.Mode, PermissionMode: permissionMode, PermissionLimit: c.server.maxPermissionMode,
			})
		})
	}
	return nil, &rpcError{Code: -32601, Message: "method not found"}
}

func (c *connection) manageGoal(method string, raw json.RawMessage) (any, *rpcError) {
	var params struct {
		SessionID              string `json:"sessionId"`
		Objective              string `json:"objective,omitempty"`
		TokenBudget            *int64 `json:"tokenBudget,omitempty"`
		NoInteractiveDecisions *bool  `json:"noInteractiveDecisions,omitempty"`
	}
	if err := c.readParams(raw, &params); err != nil {
		return nil, err
	}
	var permission core.PermissionMode
	if method == "goal.create" || method == "goal.resume" {
		var modeErr *rpcError
		permission, modeErr = c.server.sessionPermissionMode(c.ctx, params.SessionID)
		if modeErr != nil {
			return nil, modeErr
		}
	}
	return c.withDormantRuntime(c.ctx, params.SessionID, func(_ *core.SessionRuntime) (any, error) {
		if c.server.goals == nil {
			return nil, errors.New("goal controller is unavailable")
		}
		switch method {
		case "goal.get":
			goal, err := c.server.goals.GetGoal(c.ctx, params.SessionID)
			return map[string]any{"goal": goal}, err
		case "goal.create":
			noInteractive := false
			if params.NoInteractiveDecisions != nil {
				noInteractive = *params.NoInteractiveDecisions
			}
			return c.server.goals.CreateGoal(c.ctx, params.SessionID, goals.CreateOptions{
				PermissionMode:         permission,
				Objective:              params.Objective,
				TokenBudget:            params.TokenBudget,
				NoInteractiveDecisions: noInteractive,
			})
		case "goal.pause":
			return c.server.goals.PauseGoal(c.ctx, params.SessionID)
		case "goal.resume":
			opts := goals.ResumeOptions{PermissionMode: permission}
			if params.NoInteractiveDecisions != nil {
				opts.NoInteractiveDecisions = *params.NoInteractiveDecisions
			}
			return c.server.goals.ResumeGoal(c.ctx, params.SessionID, opts)
		case "goal.edit":
			return c.server.goals.EditGoal(c.ctx, params.SessionID, params.Objective)
		case "goal.setBudget":
			return c.server.goals.SetGoalBudget(c.ctx, params.SessionID, params.TokenBudget)
		case "goal.clear":
			err := c.server.goals.ClearGoal(c.ctx, params.SessionID)
			return map[string]bool{"cleared": err == nil}, err
		default:
			return nil, fmt.Errorf("unknown goal method %q", method)
		}
	})
}

func (s *Server) enrichPendingRequests(ctx context.Context, sessionID string, pending []core.PendingRequest) []any {
	out := make([]any, 0, len(pending))
	for _, item := range pending {
		if item.Kind == core.PendingExternalWaitRequest && item.ExternalWait != nil {
			if q, ok := askuser.RequestFromExternalWait(*item.ExternalWait); ok {
				if s.askUser != nil {
					q = s.askUser.WithQuestionDraft(ctx, sessionID, q)
				}
				out = append(out, struct {
					Kind         string          `json:"kind"`
					UserQuestion askuser.Request `json:"userQuestion"`
				}{Kind: askuser.WaitKind, UserQuestion: q})
				continue
			}
		}
		out = append(out, item)
	}
	return out
}

func (c *connection) saveQuestionDraft(raw json.RawMessage) (any, *rpcError) {
	var params struct {
		SessionID string          `json:"sessionId"`
		Wait      askuser.Answer  `json:"wait"`
		Draft     *askuser.Draft  `json:"draft,omitempty"`
		Payload   json.RawMessage `json:"payload,omitempty"`
	}
	if err := c.readParams(raw, &params); err != nil {
		return nil, err
	}
	if params.Draft != nil && len(params.Payload) > 0 {
		return nil, &rpcError{Code: -32602, Message: "specify either draft or payload, not both"}
	}
	if params.Draft == nil && (len(params.Payload) == 0 || !json.Valid(params.Payload)) {
		return nil, &rpcError{Code: -32602, Message: "draft or valid JSON payload is required"}
	}
	return c.withDormantRuntime(c.ctx, params.SessionID, func(_ *core.SessionRuntime) (any, error) {
		if c.server.askUser == nil {
			return nil, errors.New("ask_user controller is unavailable")
		}
		if params.Draft != nil {
			err := c.server.askUser.SaveUserQuestionDraft(c.ctx, params.SessionID, params.Wait, *params.Draft)
			return map[string]bool{"saved": err == nil}, err
		}
		err := c.server.askUser.SaveUserQuestionDraftPayload(c.ctx, params.SessionID, params.Wait, params.Payload)
		return map[string]bool{"saved": err == nil}, err
	})
}

func (c *connection) manageCommand(method string, raw json.RawMessage) (any, *rpcError) {
	if method == "command.resolve" || method == "command.stopMatching" {
		var p struct {
			SessionID string `json:"sessionId"`
			Target    string `json:"target"`
		}
		if err := c.readParams(raw, &p); err != nil {
			return nil, err
		}
		args := strings.Fields(p.Target)
		if len(args) == 0 || method == "command.stopMatching" && len(args) != 1 {
			return nil, &rpcError{Code: -32602, Message: "invalid command target"}
		}
		return c.withDormantRuntime(c.ctx, p.SessionID, func(_ *core.SessionRuntime) (any, error) {
			commands := c.server.commands
			if commands == nil {
				return nil, errors.New("command manager is unavailable")
			}
			list, err := commands.ListCommands(c.ctx, p.SessionID)
			if err != nil {
				return nil, err
			}
			if method == "command.resolve" {
				return logcmd.Resolve(args, list)
			}
			return logcmd.Stop(args[0], list, func(id string) (core.CommandOutput, error) { return commands.StopCommand(c.ctx, p.SessionID, id) })
		})
	}
	var params struct {
		SessionID string `json:"sessionId"`
		CommandID string `json:"commandId,omitempty"`
		Cursor    int64  `json:"cursor,omitempty"`
		Tail      bool   `json:"tail,omitempty"`
		TailLines int    `json:"tailLines,omitempty"`
		WaitMs    int64  `json:"waitMs,omitempty"`
	}
	if err := c.readParams(raw, &params); err != nil {
		return nil, err
	}
	if method != "command.list" && strings.TrimSpace(params.CommandID) == "" {
		return nil, &rpcError{Code: -32602, Message: "commandId is required"}
	}
	if params.TailLines < 0 || params.TailLines > 0 && !params.Tail {
		return nil, &rpcError{Code: -32602, Message: "tailLines requires tail"}
	}
	if params.Tail && (params.Cursor != 0 || method != "command.read") {
		return nil, &rpcError{Code: -32602, Message: "tail requires command.read without a cursor"}
	}
	if params.Cursor < 0 || params.WaitMs < 0 || params.WaitMs > 5000 {
		return nil, &rpcError{Code: -32602, Message: "cursor must be non-negative and waitMs must be between 0 and 5000"}
	}
	return c.withDormantRuntime(c.ctx, params.SessionID, func(_ *core.SessionRuntime) (any, error) {
		if c.server.commands == nil {
			if method == "command.list" {
				return []core.CommandInfo{}, nil
			}
			return nil, errors.New("command manager is unavailable")
		}
		switch method {
		case "command.list":
			commands, err := c.server.commands.ListCommands(c.ctx, params.SessionID)
			if commands == nil {
				commands = []core.CommandInfo{}
			}
			return commands, err
		case "command.read":
			return c.server.commands.ReadCommand(c.ctx, params.SessionID, params.CommandID, core.CommandReadOptions{
				Cursor: params.Cursor,
				Tail:   params.Tail, TailLines: params.TailLines,
				Wait: time.Duration(params.WaitMs) * time.Millisecond,
			})
		case "command.stop":
			return c.server.commands.StopCommand(c.ctx, params.SessionID, params.CommandID)
		default:
			return nil, fmt.Errorf("unknown command method %q", method)
		}
	})
}

func (c *connection) manageMCP(method string, raw json.RawMessage) (any, *rpcError) {
	var params struct {
		SessionID  string            `json:"sessionId,omitempty"`
		ServerName string            `json:"serverName,omitempty"`
		PromptName string            `json:"promptName,omitempty"`
		Arguments  map[string]string `json:"arguments,omitempty"`
		URI        string            `json:"uri,omitempty"`
	}
	if err := c.readParams(raw, &params); err != nil {
		return nil, err
	}
	switch method {
	case "mcp.servers":
		if c.server.mcp == nil {
			return []mcp.ServerStatus{}, nil
		}
		servers := c.server.mcp.MCPServers()
		if servers == nil {
			servers = []mcp.ServerStatus{}
		}
		return servers, nil
	case "mcp.enable":
		if strings.TrimSpace(params.ServerName) == "" {
			return nil, &rpcError{Code: -32602, Message: "serverName is required"}
		}
		if c.server.mcp == nil {
			return nil, applicationError(errors.New("MCP manager is unavailable"))
		}
		if err := c.server.mcp.EnableMCPServer(params.ServerName); err != nil {
			return nil, applicationError(err)
		}
		return map[string]bool{"enabled": true}, nil
	case "mcp.pendingInteractions":
		if strings.TrimSpace(params.SessionID) == "" {
			return nil, &rpcError{Code: -32602, Message: "sessionId is required"}
		}
		if c.server.mcpInteractions == nil {
			return []mcp.InteractionRequest{}, nil
		}
		pending := c.server.mcpInteractions.PendingMCPInteractions(params.SessionID)
		if pending == nil {
			pending = []mcp.InteractionRequest{}
		}
		return pending, nil
	case "mcp.disable":
		if strings.TrimSpace(params.ServerName) == "" {
			return nil, &rpcError{Code: -32602, Message: "serverName is required"}
		}
		if c.server.mcp == nil {
			return nil, applicationError(errors.New("MCP manager is unavailable"))
		}
		if err := c.server.mcp.DisableMCPServer(params.ServerName); err != nil {
			return nil, applicationError(err)
		}
		return map[string]bool{"enabled": false}, nil
	}
	if strings.TrimSpace(params.ServerName) == "" {
		return nil, &rpcError{Code: -32602, Message: "serverName is required"}
	}
	if c.server.mcp == nil {
		return nil, applicationError(errors.New("MCP manager is unavailable"))
	}
	if method == "mcp.getPrompt" && strings.TrimSpace(params.PromptName) == "" {
		return nil, &rpcError{Code: -32602, Message: "promptName is required"}
	}
	if method == "mcp.readResource" && strings.TrimSpace(params.URI) == "" {
		return nil, &rpcError{Code: -32602, Message: "uri is required"}
	}
	return c.withDormantRuntime(c.ctx, params.SessionID, func(runtime *core.SessionRuntime) (any, error) {
		switch method {
		case "mcp.listPrompts":
			prompts, err := c.server.mcp.ListMCPPrompts(c.ctx, runtime, params.ServerName)
			if prompts == nil {
				prompts = []mcp.Prompt{}
			}
			return prompts, err
		case "mcp.getPrompt":
			return c.server.mcp.GetMCPPrompt(c.ctx, runtime, params.ServerName, params.PromptName, params.Arguments)
		case "mcp.listResources":
			resources, err := c.server.mcp.ListMCPResources(c.ctx, runtime, params.ServerName)
			if resources == nil {
				resources = []mcp.Resource{}
			}
			return resources, err
		case "mcp.listResourceTemplates":
			templates, err := c.server.mcp.ListMCPResourceTemplates(c.ctx, runtime, params.ServerName)
			if templates == nil {
				templates = []mcp.ResourceTemplate{}
			}
			return templates, err
		case "mcp.readResource":
			return c.server.mcp.ReadMCPResource(c.ctx, runtime, params.ServerName, params.URI)
		default:
			return nil, fmt.Errorf("unknown MCP method %q", method)
		}
	})
}

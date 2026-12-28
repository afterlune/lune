package rpcserver

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"

	"github.com/afterlune/lune/app/extensions/workspacereview"
	core "github.com/afterlune/lune/app/internal/host"
	coremodel "github.com/afterlune/lune/app/internal/host/model"
)

type workspaceReviewStartParams struct {
	SubmissionID      string `json:"submissionId"`
	SourceSessionID   string `json:"sourceSessionId"`
	SourceExecutionID string `json:"sourceExecutionId,omitempty"`
	Path              string `json:"path,omitempty"`
}

type workspaceReviewStartResult struct {
	Changed           bool           `json:"changed"`
	Session           sessionSummary `json:"session,omitempty"`
	ExecutionID       string         `json:"executionId,omitempty"`
	SourceSessionID   string         `json:"sourceSessionId"`
	SourceExecutionID string         `json:"sourceExecutionId,omitempty"`
	Path              string         `json:"path,omitempty"`
	MaterialsDigest   string         `json:"materialsDigest,omitempty"`
}

func (c *connection) startWorkspaceReview(raw json.RawMessage) (any, *rpcError) {
	var params workspaceReviewStartParams
	if err := c.readParams(raw, &params); err != nil {
		return nil, err
	}
	params.SourceSessionID = strings.TrimSpace(params.SourceSessionID)
	params.SourceExecutionID = strings.TrimSpace(params.SourceExecutionID)
	if params.SourceSessionID == "" {
		return nil, &rpcError{Code: -32602, Message: "sourceSessionId is required"}
	}

	action := analysisAction{"review", params.SourceSessionID, params.SourceExecutionID, params.Path, params.SubmissionID}
	if prior, found, err := c.previousAnalysis(action); err != nil {
		return nil, err
	} else if found {
		return reviewStarted(prior), nil
	}
	source, err := c.server.core.SessionMetadata(c.ctx, params.SourceSessionID)
	if err != nil {
		return nil, applicationError(err)
	}
	materials, err := workspacereview.CollectMaterialsSnapshotContext(c.ctx, c.server.core.Workspace(), params.Path)
	if err != nil {
		return nil, applicationError(err)
	}
	if !materials.Changed {
		return workspaceReviewStartResult{Changed: false, SourceSessionID: source.ID, SourceExecutionID: params.SourceExecutionID, Path: params.Path}, nil
	}

	prompt := workspacereview.Prompt(materials.Text, params.Path)
	link := "\n\nReview source conversation ID: `" + source.ID + "`."
	if params.SourceExecutionID != "" {
		link += " Source execution ID: `" + params.SourceExecutionID + "`."
	}
	prompt += link + " This is an independent review; do not continue or alter the source conversation."

	metadata := core.AnalysisMetadata{
		Kind: "review", SourceSessionID: source.ID, SourceExecutionID: params.SourceExecutionID,
		EvidenceDigest: materials.Digest, Path: params.Path,
	}
	target, err := c.startReadOnlyAnalysis(source, "Review · ", prompt, metadata, action)
	if err != nil {
		return nil, applicationError(err)
	}
	return reviewStarted(target), nil
}

func reviewStarted(s sessionSummary) workspaceReviewStartResult {
	a := s.Analysis
	return workspaceReviewStartResult{Changed: true, Session: s, ExecutionID: a.ExecutionID, SourceSessionID: a.SourceSessionID, SourceExecutionID: a.SourceExecutionID, Path: a.Path, MaterialsDigest: a.EvidenceDigest}
}

type analysisAction struct{ kind, source, execution, path, id string }

func (a analysisAction) digest() []byte {
	raw, _ := json.Marshal([4]string{a.kind, a.source, a.execution, a.path})
	digest := sha256.Sum256(raw)
	return digest[:]
}

func (c *connection) previousAnalysis(a analysisAction) (sessionSummary, bool, *rpcError) {
	if strings.TrimSpace(a.id) == "" || len(a.id) > 128 {
		return sessionSummary{}, false, &rpcError{Code: -32602, Message: "valid submissionId is required"}
	}
	sub, found, err := c.server.core.LookupSubmission(c.ctx, a.source, a.id, a.digest())
	if err != nil {
		return sessionSummary{}, false, applicationError(err)
	}
	if !found {
		return sessionSummary{}, false, nil
	}
	target, err := c.analysisTarget(sub, a)
	if err != nil {
		return sessionSummary{}, false, applicationError(err)
	}
	return target, true, nil
}

func (c *connection) analysisTarget(sub core.TurnSubmission, a analysisAction) (sessionSummary, error) {
	target, err := c.server.core.SessionMetadata(c.ctx, sub.SessionID)
	if err != nil {
		return sessionSummary{}, err
	}
	link := target.Analysis
	if link == nil || link.Kind != a.kind || link.SourceSessionID != a.source || link.SourceExecutionID != a.execution || link.Path != a.path || link.ExecutionID != sub.ExecutionID {
		return sessionSummary{}, errors.New("analysis receipt does not match target")
	}
	return summarizeSession(target), nil
}

func (c *connection) startReadOnlyAnalysis(source core.Session, titlePrefix, prompt string, analysis core.AnalysisMetadata, action analysisAction) (sessionSummary, error) {
	var readMode core.PermissionMode
	for _, m := range c.server.core.PermissionProvider().Modes() {
		if m.WriteWorkspace || m.Unrestricted {
			continue
		}
		if allowed, err := c.server.checkedPermissionMode(m.Name, c.server.maxPermissionMode); err == nil {
			readMode = allowed
			break
		}
	}
	if readMode == "" {
		return sessionSummary{}, errors.New("workspace review requires a read-only permission profile")
	}
	titleSource := strings.TrimSpace(source.Title)
	if titleSource == "" {
		titleSource = source.ID
	}
	if len([]rune(titleSource)) > 100 {
		titleSource = string([]rune(titleSource)[:100])
	}
	input, err := json.Marshal(prompt)
	if err != nil {
		return sessionSummary{}, err
	}
	sub, err := c.server.core.SubmitDerivedTurn(c.ctx, source, core.TurnRequest{
		Input: core.TaskInput{Raw: input}, PermissionMode: readMode, PermissionLimit: readMode, SubmissionID: action.id, SubmissionDigest: action.digest(),
	}, core.DerivedTurn{NewSession: true, Title: titlePrefix + titleSource, Analysis: &analysis})
	if err != nil {
		return sessionSummary{}, err
	}
	return c.analysisTarget(sub, action)
}

func (c *connection) getWorkspaceReview(raw json.RawMessage) (any, *rpcError) {
	var params struct {
		SessionID         string `json:"sessionId"`
		SourceSessionID   string `json:"sourceSessionId"`
		SourceExecutionID string `json:"sourceExecutionId,omitempty"`
		ExecutionID       string `json:"executionId,omitempty"`
		Path              string `json:"path,omitempty"`
		MaterialsDigest   string `json:"materialsDigest"`
	}
	if err := c.readParams(raw, &params); err != nil {
		return nil, err
	}
	if strings.TrimSpace(params.SessionID) == "" {
		return nil, &rpcError{Code: -32602, Message: "sessionId is required"}
	}
	view, err := c.server.core.AnalysisView(c.ctx, params.SessionID)
	saved := view.Session
	if err != nil {
		return nil, applicationError(err)
	}
	metadata, evidenceVerified, rpcErr := resolveAnalysisMetadata(saved, "review", core.AnalysisMetadata{
		SourceSessionID:   strings.TrimSpace(params.SourceSessionID),
		SourceExecutionID: strings.TrimSpace(params.SourceExecutionID), ExecutionID: strings.TrimSpace(params.ExecutionID),
		EvidenceDigest: strings.TrimSpace(params.MaterialsDigest), Path: params.Path,
	})
	if rpcErr != nil {
		return nil, rpcErr
	}
	materials, err := workspacereview.CollectMaterialsSnapshotContext(c.ctx, c.server.core.Workspace(), metadata.Path)
	if err != nil {
		return nil, applicationError(err)
	}
	currentDigest := materials.Digest
	var sourceTitle string
	sourceAvailable := true
	if source, sourceErr := c.server.core.GetSession(c.ctx, metadata.SourceSessionID); sourceErr == nil {
		sourceTitle = source.Title
	} else if errors.Is(sourceErr, core.ErrSessionNotFound) {
		sourceAvailable = false
	} else {
		return nil, applicationError(sourceErr)
	}
	state, turnResult := view.State, view.AnalysisResult
	return map[string]any{
		"session": summarizeSession(saved), "runtime": state, "history": saved.History,
		"turnResult":      turnResult,
		"report":          analysisReport(turnResult),
		"sourceSessionId": metadata.SourceSessionID, "sourceExecutionId": metadata.SourceExecutionID,
		"sourceTitle": sourceTitle, "sourceAvailable": sourceAvailable,
		"executionId": metadata.ExecutionID, "path": metadata.Path,
		"evidenceVerified": evidenceVerified,
		"materialsDigest":  verifiedDigest(evidenceVerified, metadata.EvidenceDigest), "currentMaterialsDigest": currentDigest,
		"stale": !evidenceVerified || !sourceAvailable || currentDigest != metadata.EvidenceDigest,
	}, nil
}

func analysisReport(result *core.TurnResult) string {
	if result == nil || result.Status != core.TaskCompleted || len(result.Response) == 0 {
		return ""
	}
	var response coremodel.ModelResponse
	if err := json.Unmarshal(result.Response, &response); err != nil {
		return ""
	}
	var report strings.Builder
	for _, item := range response.Output {
		message, ok := item.(coremodel.OutputMessage)
		if !ok || message.Role != coremodel.RoleAssistant {
			continue
		}
		for _, part := range message.Content {
			if text, ok := part.(coremodel.OutputText); ok && strings.TrimSpace(text.Text) != "" {
				if report.Len() > 0 {
					report.WriteString("\n")
				}
				report.WriteString(text.Text)
			}
		}
	}
	return strings.TrimSpace(report.String())
}

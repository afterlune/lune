package rpcserver

import (
	"encoding/json"

	"strings"

	"github.com/afterlune/lune/app/extensions/workflow/analysis"
	core "github.com/afterlune/lune/app/internal/host"
)

type workspaceReviewStartResult struct {
	Changed           bool           `json:"changed"`
	Session           sessionSummary `json:"session,omitempty"`
	ExecutionID       string         `json:"executionId,omitempty"`
	SourceSessionID   string         `json:"sourceSessionId"`
	SourceExecutionID string         `json:"sourceExecutionId,omitempty"`
	Path              string         `json:"path,omitempty"`
	MaterialsDigest   string         `json:"materialsDigest,omitempty"`
}

func reviewStarted(s sessionSummary) workspaceReviewStartResult {
	a := s.Analysis
	return workspaceReviewStartResult{Changed: true, Session: s, ExecutionID: a.ExecutionID, SourceSessionID: a.SourceSessionID, SourceExecutionID: a.SourceExecutionID, Path: a.Path, MaterialsDigest: a.EvidenceDigest}
}

type taskDiagnosisStartResult struct {
	Session           sessionSummary `json:"session"`
	ExecutionID       string         `json:"executionId"`
	SourceSessionID   string         `json:"sourceSessionId"`
	SourceExecutionID string         `json:"sourceExecutionId,omitempty"`
	EvidenceDigest    string         `json:"evidenceDigest"`
}

func diagnosisStarted(s sessionSummary) taskDiagnosisStartResult {
	a := s.Analysis
	return taskDiagnosisStartResult{Session: s, ExecutionID: a.ExecutionID, SourceSessionID: a.SourceSessionID, SourceExecutionID: a.SourceExecutionID, EvidenceDigest: a.EvidenceDigest}
}

func (c *connection) analysisService() analysis.Service {
	return analysis.Service{Default: c.server.initialPermissionMode, Core: c.server.core, Commands: c.server.commands, Limit: c.server.maxPermissionMode}
}
func (c *connection) startAnalysis(raw json.RawMessage, kind string) (any, *rpcError) {
	var params struct {
		analysis.Request
		DraftSettings *settingsChange `json:"draftSettings"`
		FromDraft     bool            `json:"fromDraft"`
	}
	if err := c.readParams(raw, &params); err != nil {
		return nil, err
	}
	a := params.Request
	a.Kind = kind
	a.SourceSessionID = strings.TrimSpace(a.SourceSessionID)
	a.SourceExecutionID = strings.TrimSpace(a.SourceExecutionID)
	validSource := a.SourceSessionID != "" && params.DraftSettings == nil
	if params.FromDraft {
		validSource = kind == "review" && a.SourceSessionID == "" && a.SourceExecutionID == ""
	}
	if !validSource || strings.TrimSpace(a.SubmissionID) == "" || len(a.SubmissionID) > 128 {
		return nil, &rpcError{Code: -32602, Message: "invalid analysis source or submissionId"}
	}
	if params.FromDraft {
		if _, err := c.applyPreferences(&a.Draft, true); err != nil {
			return nil, applicationError(err)
		}
		if p := params.DraftSettings; p != nil {
			// Read-only access is selected by analysis.Service on every host.
			p.PermissionMode = nil
			if err := p.apply(&a.Draft); err != nil {
				return nil, applicationError(err)
			}
		}
	}
	target, err := c.analysisService().Start(c.ctx, a)
	if err != nil {
		return nil, applicationError(err)
	}
	if kind == "diagnosis" {
		return diagnosisStarted(summarizeSession(target)), nil
	}
	if target.ID == "" {
		return workspaceReviewStartResult{SourceSessionID: a.SourceSessionID, SourceExecutionID: a.SourceExecutionID, Path: a.Path}, nil
	}
	return reviewStarted(summarizeSession(target)), nil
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
	inspection, err := c.analysisService().Inspect(c.ctx, params.SessionID)
	view := inspection.View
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
	currentDigest := inspection.CurrentDigest
	sourceAvailable := inspection.Source.ID != ""
	state, turnResult := view.State, view.AnalysisResult
	return map[string]any{
		"session": summarizeSession(saved), "runtime": state, "history": saved.History,
		"turnResult":      turnResult,
		"report":          inspection.Report,
		"sourceSessionId": metadata.SourceSessionID, "sourceExecutionId": metadata.SourceExecutionID,
		"sourceTitle": inspection.Source.Title, "sourceAvailable": sourceAvailable,
		"executionId": metadata.ExecutionID, "path": metadata.Path,
		"evidenceVerified": evidenceVerified,
		"materialsDigest":  verifiedDigest(evidenceVerified, metadata.EvidenceDigest), "currentMaterialsDigest": currentDigest,
		"stale": inspection.Stale,
	}, nil
}

func (c *connection) getTaskDiagnosis(raw json.RawMessage) (any, *rpcError) {
	var params struct {
		SessionID         string `json:"sessionId"`
		SourceSessionID   string `json:"sourceSessionId"`
		ExecutionID       string `json:"executionId,omitempty"`
		SourceExecutionID string `json:"sourceExecutionId,omitempty"`
		EvidenceDigest    string `json:"evidenceDigest"`
	}
	if err := c.readParams(raw, &params); err != nil {
		return nil, err
	}
	if strings.TrimSpace(params.SessionID) == "" {
		return nil, &rpcError{Code: -32602, Message: "sessionId is required"}
	}
	inspection, err := c.analysisService().Inspect(c.ctx, params.SessionID)
	view := inspection.View
	diagnosis := view.Session
	if err != nil {
		return nil, applicationError(err)
	}
	metadata, evidenceVerified, rpcErr := resolveAnalysisMetadata(diagnosis, "diagnosis", core.AnalysisMetadata{
		SourceSessionID: strings.TrimSpace(params.SourceSessionID), SourceExecutionID: strings.TrimSpace(params.SourceExecutionID),
		ExecutionID: strings.TrimSpace(params.ExecutionID), EvidenceDigest: strings.TrimSpace(params.EvidenceDigest),
	})
	if rpcErr != nil {
		return nil, rpcErr
	}
	currentDigest := inspection.CurrentDigest
	sourceAvailable := inspection.Source.ID != ""
	state, turnResult := view.State, view.AnalysisResult
	return map[string]any{
		"session": summarizeSession(diagnosis), "runtime": state, "history": diagnosis.History,
		"turnResult": turnResult, "report": inspection.Report,
		"sourceSessionId": metadata.SourceSessionID, "sourceTitle": inspection.Source.Title,
		"sourceAvailable": sourceAvailable, "executionId": metadata.ExecutionID,
		"sourceExecutionId": metadata.SourceExecutionID, "evidenceDigest": verifiedDigest(evidenceVerified, metadata.EvidenceDigest),
		"evidenceVerified":      evidenceVerified,
		"currentEvidenceDigest": currentDigest,
		"stale":                 inspection.Stale,
	}, nil
}

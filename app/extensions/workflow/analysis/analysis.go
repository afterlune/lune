package analysis

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/afterlune/lune/app/extensions/workspacereview"
	core "github.com/afterlune/lune/app/internal/host"
	coremodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

// Service shares the review and diagnosis workflow across interactive hosts.
type Service struct {
	NoInteractive bool
	Default       core.PermissionMode
	Core          *core.Core
	Commands      Commands
	Limit         core.PermissionMode
}

type Request struct {
	Kind              string               `json:"-"`
	SourceSessionID   string               `json:"sourceSessionId"`
	SourceExecutionID string               `json:"sourceExecutionId,omitempty"`
	Path              string               `json:"path,omitempty"`
	SubmissionID      string               `json:"submissionId"`
	Draft             core.SessionSettings `json:"-"`
}

func (a Request) Digest() []byte {
	raw, _ := json.Marshal([4]string{a.Kind, a.SourceSessionID, a.SourceExecutionID, a.Path})
	digest := sha256.Sum256(raw)
	return digest[:]
}

func (a Request) Owner(c *core.Core) string {
	if a.SourceSessionID == "" {
		return storage.DraftScope(c.Workspace())
	}
	return a.SourceSessionID
}

func (s Service) readMode() (core.PermissionMode, error) {
	provider := s.Core.PermissionProvider()
	for _, mode := range provider.Modes() {
		if mode.WriteWorkspace || mode.Unrestricted {
			continue
		}
		if s.Limit != "" {
			allowed, err := provider.Restrict(mode.Name, string(s.Limit))
			if err != nil {
				return "", err
			}
			if allowed != mode.Name {
				continue
			}
		}
		return core.PermissionMode(mode.Name), nil
	}
	return "", errors.New("analysis requires a read-only permission profile")
}

// Start returns an empty session when the workspace has no reviewable changes.
// A replay resolves the original report even when the evidence has since changed.
func (s Service) Start(ctx context.Context, a Request) (core.Session, error) {
	if strings.TrimSpace(a.SubmissionID) == "" || len(a.SubmissionID) > 128 {
		return core.Session{}, errors.New("valid submissionId required")
	}
	if a.Kind != "review" && a.Kind != "diagnosis" || a.Kind == "diagnosis" && (a.SourceSessionID == "" || a.Path != "") || a.SourceSessionID == "" && a.SourceExecutionID != "" {
		return core.Session{}, errors.New("invalid analysis source")
	}
	readMode, err := s.readMode()
	if err != nil {
		return core.Session{}, err
	}
	sub, found, err := s.Core.LookupSubmission(ctx, a.Owner(s.Core), a.SubmissionID, a.Digest())
	if err != nil {
		return core.Session{}, err
	}
	if !found {
		sub, err = s.submit(ctx, a, readMode)
		if err != nil || sub.SessionID == "" {
			return core.Session{}, err
		}
	}
	target, err := s.Core.SessionMetadata(ctx, sub.SessionID)
	if err != nil {
		return core.Session{}, err
	}
	link := target.Analysis
	if link == nil || link.Kind != a.Kind || link.SourceSessionID != a.SourceSessionID || link.ExecutionID != sub.ExecutionID || a.SourceExecutionID != "" && link.SourceExecutionID != a.SourceExecutionID || link.Path != a.Path {
		return core.Session{}, errors.New("analysis receipt does not match target")
	}
	return target, nil
}

func (s Service) submit(ctx context.Context, a Request, readMode core.PermissionMode) (core.TurnSubmission, error) {
	source := core.Session{Settings: a.Draft}
	meta := core.AnalysisMetadata{Kind: a.Kind, SourceSessionID: a.SourceSessionID, SourceExecutionID: a.SourceExecutionID, Path: a.Path}
	var titlePrefix, prompt string
	if a.Kind == "review" {
		if a.SourceSessionID != "" {
			var err error
			source, err = s.Core.SessionMetadata(ctx, a.SourceSessionID)
			if err != nil {
				return core.TurnSubmission{}, err
			}
		}
		materials, err := workspacereview.CollectMaterialsSnapshotContext(ctx, s.Core.Workspace(), a.Path)
		if err != nil || !materials.Changed {
			return core.TurnSubmission{}, err
		}
		titlePrefix = "Review · "
		meta.EvidenceDigest = materials.Digest
		prompt = workspacereview.Prompt(materials.Text, a.Path)
		if source.ID != "" {
			link := "\n\nReview source conversation ID: `" + source.ID + "`."
			if a.SourceExecutionID != "" {
				link += " Source execution ID: `" + a.SourceExecutionID + "`."
			}
			prompt += link + " This is an independent review; do not continue or alter the source conversation."

		}
	} else {
		titlePrefix = "Diagnosis · "
		if a.SourceExecutionID == "" {
			rt, err := s.Core.OpenSessionRuntimeReadOnly(ctx, a.SourceSessionID)
			if err != nil {
				return core.TurnSubmission{}, err
			}
			view, err := rt.ControlView(ctx)
			if err = errors.Join(err, rt.Close(context.WithoutCancel(ctx))); err != nil {
				return core.TurnSubmission{}, err
			}
			meta.SourceExecutionID = view.State.Task.ExecutionID
			if meta.SourceExecutionID == "" && view.LastResult != nil {
				meta.SourceExecutionID = view.LastResult.ExecutionID
			}
		}
		var encoded []byte
		var err error
		source, encoded, err = s.CollectDiagnosis(ctx, a.SourceSessionID, meta.SourceExecutionID)
		if err != nil {
			return core.TurnSubmission{}, err
		}
		meta.EvidenceDigest = fmt.Sprintf("%x", sha256.Sum256(encoded))
		prompt = taskDiagnosisPrompt(encoded, source.ID, meta.SourceExecutionID)
	}
	titleSource := strings.TrimSpace(source.Title)
	if titleSource == "" {
		titleSource = source.ID
	}
	if titleSource == "" {
		titleSource = "Workspace"
	}
	if len([]rune(titleSource)) > 100 {
		titleSource = string([]rune(titleSource)[:100])
	}
	input, err := core.NewTaskInput(prompt)
	if err != nil {
		return core.TurnSubmission{}, err
	}
	return s.Core.SubmitDerivedTurn(ctx, source, core.TurnRequest{Input: input, NoInteractiveDecisions: s.NoInteractive, PermissionMode: readMode, PermissionLimit: readMode, SubmissionID: a.SubmissionID, SubmissionDigest: a.Digest()}, core.DerivedTurn{NewSession: true, Title: titlePrefix + titleSource, Analysis: &meta})
}

type Inspection struct {
	View                  core.SessionView
	Source                core.Session
	CurrentDigest, Report string
	Stale                 bool
	commandDigest         string
}

func (s Service) Inspect(ctx context.Context, id string) (Inspection, error) {
	view, err := s.Core.AnalysisView(ctx, id)
	if err != nil {
		return Inspection{}, err
	}
	a := view.Session.Analysis
	if a == nil || a.ExecutionID == "" || len(a.EvidenceDigest) != 64 {
		return Inspection{}, errors.New("session has no valid analysis link")
	}
	out := Inspection{View: view, Report: analysisReport(view.AnalysisResult)}
	switch a.Kind {
	case "review":
		if a.SourceSessionID != "" {
			out.Source, err = s.Core.SessionMetadata(ctx, a.SourceSessionID)
		}
		if err == nil {
			var materials workspacereview.MaterialsSnapshot
			materials, err = workspacereview.CollectMaterialsSnapshotContext(ctx, s.Core.Workspace(), a.Path)
			out.CurrentDigest = materials.Digest
		}
	case "diagnosis":
		var data []byte
		out.Source, data, err = s.CollectDiagnosis(ctx, a.SourceSessionID, a.SourceExecutionID)
		if err == nil {
			out.CurrentDigest = fmt.Sprintf("%x", sha256.Sum256(data))
			var evidence struct {
				CommandLogs json.RawMessage `json:"commandLogs"`
			}
			if err := json.Unmarshal(data, &evidence); err != nil {
				return Inspection{}, err
			}
			out.commandDigest = fmt.Sprintf("%x", sha256.Sum256(evidence.CommandLogs))
		}
	default:
		return Inspection{}, errors.New("unknown analysis kind")
	}
	if err != nil && !errors.Is(err, core.ErrSessionNotFound) {
		return Inspection{}, err
	}
	out.Stale = err != nil || out.CurrentDigest != a.EvidenceDigest
	return out, nil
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

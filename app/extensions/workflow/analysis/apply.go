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
	"github.com/afterlune/lune/app/internal/host/ext"
)

const ApplyCapability = "analysis.apply"

var ErrStale = errors.New("analysis evidence changed; run a fresh analysis before applying it")

type Commands interface {
	CommandEvidence(ctx context.Context, session, execution string, limit int) ([]core.CommandOutput, error)
}

func commandDigest(logs []diagnosisCommandLog) (string, error) {
	data, err := json.Marshal(logs)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

type evidenceCheck struct {
	Kind        string `json:"kind"`
	Path        string `json:"path,omitempty"`
	ExecutionID string `json:"executionId,omitempty"`
	Digest      string `json:"digest"`
}

// Scope verifies externally mutable evidence immediately before first dispatch.
// The source version fences conversation edits. Re-hashing the live queue would
// incorrectly count the handoff itself as a change to diagnostic evidence.
func Scope(workspace string, commands Commands) ext.TurnScope {
	return ext.TurnScope{Key: ApplyCapability, CheckFork: func(json.RawMessage) error { return errors.New("a handoff condition cannot be forked") }, Check: func(ctx context.Context, sessionID string, raw json.RawMessage) error {
		var e evidenceCheck
		if err := json.Unmarshal(raw, &e); err != nil {
			return err
		}
		var current string
		switch e.Kind {
		case "review":
			materials, err := workspacereview.CollectMaterialsSnapshotContext(ctx, workspace, e.Path)
			if err != nil {
				return err
			}
			current = materials.Digest
		case "diagnosis":
			logs, err := (Service{Commands: commands}).commandLogs(ctx, sessionID, e.ExecutionID)
			if err != nil {
				return err
			}
			current, err = commandDigest(logs)
			if err != nil {
				return err
			}
		default:
			return ErrStale
		}
		if e.Digest != current {
			return ErrStale
		}
		return nil
	}}
}

func ApplyDigest(id string, a core.AnalysisMetadata) []byte {
	raw, _ := json.Marshal([4]string{ApplyCapability, id, a.ExecutionID, a.SourceSessionID})
	digest := sha256.Sum256(raw)
	return digest[:]
}

func handoffText(kind, id, report string) string {
	if kind == "diagnosis" {
		return "Independent diagnosis from session " + id + ":\n\n" + report + "\n\nUse the observed facts and useful next steps that still apply to this task. Continue the work, verify any changes, and report what you did. Treat unresolved hypotheses as questions, not established facts."
	}
	return "Review findings from independent session " + id + ":\n\n" + report + "\n\nAddress the confirmed findings that still apply. Recheck the relevant code and report the changes and validation results. Treat unverified items as questions, not defects."
}

// Apply is an explicit user action. Only the saved link and original receipt
// select the destination and report. It never queues behind existing work.
func (s Service) Apply(ctx context.Context, id, submissionID string) (core.TurnSubmission, error) {
	var zero core.TurnSubmission
	if id == "" || strings.TrimSpace(submissionID) == "" || len(submissionID) > 128 {
		return zero, errors.New("analysis session and submission ID required")
	}
	saved, err := s.Core.SessionMetadata(ctx, id)
	if err != nil {
		return zero, err
	}
	a := saved.Analysis
	if a == nil || a.SourceSessionID == "" || a.SourceSessionID == id {
		return zero, errors.New("no source session to receive this report")
	}
	digest := ApplyDigest(id, *a)
	if sub, found, err := s.Core.LookupSubmission(ctx, a.SourceSessionID, submissionID, digest); err != nil || found {
		return sub, err
	}
	source, _, err := s.Core.IdleTurnSource(ctx, a.SourceSessionID)
	if err != nil {
		return zero, err
	}
	if source.Analysis != nil {
		return zero, errors.New("cannot apply to a read-only analysis session")
	}
	inspection, err := s.Inspect(ctx, id)
	if err != nil {
		return zero, err
	}
	if inspection.Stale || inspection.Source.ID != source.ID || !source.UpdatedAt.Equal(inspection.Source.UpdatedAt) || inspection.View.Session.Analysis == nil || *inspection.View.Session.Analysis != *a {
		return zero, ErrStale
	}
	if inspection.Report == "" {
		return zero, errors.New("no completed analysis report is available")
	}
	input, err := core.NewTaskInput(handoffText(a.Kind, id, inspection.Report))
	if err != nil {
		return zero, err
	}
	mode := core.PermissionMode(source.Settings.PermissionMode)
	if mode == "" {
		mode = s.Default
	}
	evidence := evidenceCheck{Kind: a.Kind, Path: a.Path, ExecutionID: a.SourceExecutionID, Digest: a.EvidenceDigest}
	if a.Kind == "diagnosis" {
		evidence.Digest = inspection.commandDigest
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return zero, err
	}
	return s.Core.SubmitDerivedTurn(ctx, source, core.TurnRequest{
		Input: input, PermissionMode: mode, PermissionLimit: s.Limit, SubmissionID: submissionID, SubmissionDigest: digest, NoInteractiveDecisions: s.NoInteractive,
	}, core.DerivedTurn{Check: &core.StartCondition{Scope: ApplyCapability, Data: raw}})
}

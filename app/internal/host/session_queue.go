package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/internal/modelruntime"
	"github.com/afterlune/lune/app/internal/host/storage"
)

type submitOptions struct {
	mode                  SubmissionMode
	wait                  bool
	analysis              *AnalysisMetadata
	replacementHistory    json.RawMessage
	expectedHistoryDigest string
	replacedUserTurns     int
}

func (c *Core) submitTurn(ctx context.Context, sessionID string, request TurnRequest, opts submitOptions) (TurnSubmission, <-chan error, error) {
	if c == nil || ctx == nil {
		return TurnSubmission{}, nil, errors.New("core and context are required")
	}
	if err := lockContext(ctx, &c.queue.mutation); err != nil {
		return TurnSubmission{}, nil, err
	}
	defer c.queue.mutation.Unlock()
	return c.submitTurnLocked(ctx, sessionID, request, opts)
}

// prepareTurnRequest validates and freezes the same limits, permissions and
// extension settings for user submissions and automatic continuations.
func (c *Core) prepareTurnRequest(ctx context.Context, sessionID string, request TurnRequest) (storedTurnRequest, Session, error) {
	if len(request.Input.Raw) == 0 || !json.Valid(request.Input.Raw) {
		return storedTurnRequest{}, Session{}, errors.New("task input must be valid JSON")
	}
	input, err := modelruntime.NewResponseInput(request.Input.Raw)
	if err != nil {
		return storedTurnRequest{}, Session{}, err
	}
	snap := c.currentConfig()
	if snap == nil || snap.models == nil {
		return storedTurnRequest{}, Session{}, errors.New("core configuration snapshot is unavailable")
	}
	if err := modelruntime.ValidateInputAttachments(input, snap.attachmentLimits.Resolved()); err != nil {
		return storedTurnRequest{}, Session{}, err
	}
	if request.MaxToolRounds < 0 {
		return storedTurnRequest{}, Session{}, errors.New("maximum tool rounds must not be negative")
	}
	if err := validateExecutionOptions(request.Execution); err != nil {
		return storedTurnRequest{}, Session{}, err
	}
	if err := validateResponseText(request.ResponseText); err != nil {
		return storedTurnRequest{}, Session{}, err
	}
	permissionOverride := string(request.PermissionMode)
	if err := c.validatePermissionOverride(permissionOverride); err != nil {
		return storedTurnRequest{}, Session{}, err
	}
	if request.PermissionLimit != "" {
		if err := c.validatePermissionOverride(string(request.PermissionLimit)); err != nil {
			return storedTurnRequest{}, Session{}, err
		}
	}
	saved, err := c.getSession(ctx, sessionID)
	if err != nil {
		return storedTurnRequest{}, Session{}, err
	}
	if err := c.verifySessionWorkspaceIdentity(saved); err != nil {
		return storedTurnRequest{}, Session{}, err
	}
	if request.PermissionMode == "" {
		if saved.Settings.PermissionMode != "" {
			request.PermissionMode = PermissionMode(saved.Settings.PermissionMode)
		} else {
			request.PermissionMode = c.PermissionMode()
		}
	}
	permissionOverride = string(request.PermissionMode)
	if err := c.validatePermissionOverride(permissionOverride); err != nil {
		return storedTurnRequest{}, Session{}, err
	}
	if request.PermissionLimit != "" {
		request.PermissionMode, err = c.capPermissionMode(request.PermissionMode, request.PermissionLimit)
		if err != nil {
			return storedTurnRequest{}, Session{}, err
		}
		permissionOverride = string(request.PermissionMode)
	}
	resolvedTurn, err := c.resolveTurnSettings(saved.Settings, TurnSettingsIntent{ModelOverride: request.Model, Extensions: request.Extensions}, snap)
	if err != nil {
		return storedTurnRequest{}, Session{}, err
	}
	if request.RequireImageProfile && len(modelruntime.TaskInputImages(input)) != 0 {
		profileID := resolvedTurn.SessionSettings.ModelProfile
		profile, ok := snap.models.Profile(profileID)
		if !ok || !profile.SupportsInputImages || (request.Model != "" && request.Model != profile.Model) {
			return storedTurnRequest{}, Session{}, fmt.Errorf("model profile %q is not configured for this image input", profileID)
		}
	}
	stored := storedTurnRequest{
		Input: append(json.RawMessage(nil), request.Input.Raw...),
		Model: request.Model, MaxToolRounds: request.MaxToolRounds, Execution: mergeExecutionOptions(snap.executionDefaults, request.Execution),
		PermissionOverride: permissionOverride, PermissionLimit: string(request.PermissionLimit), Extensions: cloneRawJSONMap(resolvedTurn.Extensions),
		NoInteractiveDecisions: request.NoInteractiveDecisions, ResponseText: clonePublicResponseText(request.ResponseText),
	}
	return stored, saved, nil
}

// submitTurnLocked requires queue.mutation, including during history edits.
func (c *Core) submitTurnLocked(ctx context.Context, sessionID string, request TurnRequest, opts submitOptions) (TurnSubmission, <-chan error, error) {
	mode := opts.mode
	if c == nil || ctx == nil || sessionID == "" {
		return TurnSubmission{}, nil, errors.New("core, context, and session id are required")
	}
	submissionID, digest := request.SubmissionID, request.SubmissionDigest
	if request.Document != nil && (submissionID != "" || mode == SteerInput || len(opts.replacementHistory) > 0 || opts.analysis != nil) {
		return TurnSubmission{}, nil, errors.New("document mutation requires a plain start or queue submission")
	}
	if submissionID != "" {
		saved, found, err := c.turns.TurnSubmission(ctx, sessionID, submissionID, digest)
		if err != nil {
			return TurnSubmission{}, nil, err
		}
		if found {
			var submission TurnSubmission
			if err := json.Unmarshal(saved, &submission); err != nil {
				return TurnSubmission{}, nil, fmt.Errorf("decode saved turn submission: %w", err)
			}
			return submission, nil, nil
		}
	}
	if mode != StartIfIdle && mode != QueueInput && mode != SteerInput {
		return TurnSubmission{}, nil, fmt.Errorf("unsupported submission mode %q", mode)
	}
	if len(opts.replacementHistory) > 0 && (mode != StartIfIdle || opts.expectedHistoryDigest == "" || opts.replacedUserTurns <= 0) {
		return TurnSubmission{}, nil, errors.New("history replacement requires an idle start and a current history preview")
	}
	stored, saved, err := c.prepareTurnRequest(ctx, sessionID, request)
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	stored.SteerInput = mode == SteerInput
	executionID, err := newID()
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	if link := saved.Delegation; link != nil {
		if ctx.Value(childKey{}) != *link {
			return TurnSubmission{}, nil, errManagedChild
		}
		executionID = link.ExecutionID
	}
	var analysisJSON json.RawMessage
	if opts.analysis != nil {
		if (opts.analysis.Kind != "review" && opts.analysis.Kind != "diagnosis") || opts.analysis.SourceSessionID == "" || len(opts.analysis.EvidenceDigest) != 64 {
			return TurnSubmission{}, nil, errors.New("analysis kind, source session, and evidence digest are required")
		}
		persistedAnalysis := *opts.analysis
		persistedAnalysis.ExecutionID = executionID
		analysisJSON, err = json.Marshal(persistedAnalysis)
		if err != nil {
			return TurnSubmission{}, nil, fmt.Errorf("encode analysis metadata: %w", err)
		}
	}
	queueID, err := newID()
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	status := SubmissionQueued
	if mode == StartIfIdle {
		status = SubmissionAccepted
	}
	var waiter chan error
	if opts.wait {
		waiter = make(chan error, 1)
	}
	c.mu.Lock()
	unlock := c.mu.Unlock
	if c.closed || c.closing {
		unlock()
		return TurnSubmission{}, nil, errors.New("core is closed")
	}
	if _, err := c.sessions.Get(ctx, sessionID, c.workspace); err != nil {
		unlock()
		return TurnSubmission{}, nil, err
	}
	steeringParentID := ""
	if mode == SteerInput {
		steeringParentID, _ = c.tasks.steeringParent(sessionID)
		if steeringParentID == "" {
			if activeQueued, queueErr := c.turns.QueuedTurns(ctx, sessionID); queueErr == nil {
				for _, item := range activeQueued {
					if item.Status == storage.QueuedTurnActive && !c.tasks.finishing(item.ExecutionID) {
						steeringParentID = item.ExecutionID
						break
					}
				}
			}
		}
		stored.SteerParentExecutionID = steeringParentID
	}
	storedRequest, err := json.Marshal(stored)
	if err != nil {
		unlock()
		return TurnSubmission{}, nil, fmt.Errorf("encode queued turn: %w", err)
	}
	if mode == StartIfIdle {
		if c.tasks.running(sessionID) {
			unlock()
			return TurnSubmission{}, nil, ErrSessionBusy
		}
		pending, pendingErr := c.checkpoints.HasPendingFor(sessionID, ctx)
		if pendingErr != nil {
			unlock()
			return TurnSubmission{}, nil, pendingErr
		}
		if pending {
			unlock()
			return TurnSubmission{}, nil, ErrTaskPaused
		}
		queued, queueErr := c.turns.QueuedTurns(ctx, sessionID)
		if queueErr != nil {
			unlock()
			return TurnSubmission{}, nil, queueErr
		}
		if len(queued) > 0 {
			unlock()
			for _, item := range queued {
				if item.Status == storage.QueuedTurnPaused {
					return TurnSubmission{}, nil, ErrTaskPaused
				}
			}
			return TurnSubmission{}, nil, ErrSessionBusy
		}
	}
	queuedTurn := storage.QueuedTurn{
		SessionID: sessionID, QueueID: queueID, ExecutionID: executionID, Request: storedRequest, Status: storage.QueuedTurnQueued,
	}
	event := mustMarshalEvent(Event{Kind: EventTaskQueued, SessionID: sessionID, ExecutionID: executionID, QueueID: queueID, ParentExecutionID: steeringParentID, Status: TaskQueued})
	var queued storage.QueuedTurn
	var duplicateResult []byte
	var duplicate bool
	if len(opts.replacementHistory) > 0 {
		queued, _, duplicateResult, duplicate, err = c.turns.ReplaceHistoryAndEnqueueTurn(ctx, queuedTurn, c.workspace, event, submissionID, digest, opts.expectedHistoryDigest, opts.replacementHistory, func(saved storage.QueuedTurn) ([]byte, error) {
			return json.Marshal(TurnSubmission{Status: status, QueueID: saved.QueueID, ExecutionID: executionID, ParentExecutionID: steeringParentID, Position: saved.Position, ReplacedUserTurns: opts.replacedUserTurns})
		})
	} else if request.Document != nil {
		queued, _, err = c.turns.EnqueueTurnWithDocument(ctx, queuedTurn, event, *request.Document)
	} else if submissionID == "" {
		queued, _, err = c.turns.EnqueueTurn(ctx, queuedTurn, event)
	} else if len(analysisJSON) > 0 {
		queued, _, duplicateResult, duplicate, err = c.turns.EnqueueTurnIdempotentWithAnalysis(ctx, queuedTurn, event, submissionID, digest, func(saved storage.QueuedTurn) ([]byte, error) {
			return json.Marshal(TurnSubmission{Status: status, QueueID: saved.QueueID, ExecutionID: executionID, ParentExecutionID: steeringParentID, Position: saved.Position})
		}, analysisJSON)
	} else {
		queued, _, duplicateResult, duplicate, err = c.turns.EnqueueTurnIdempotent(ctx, queuedTurn, event, submissionID, digest, func(saved storage.QueuedTurn) ([]byte, error) {
			return json.Marshal(TurnSubmission{Status: status, QueueID: saved.QueueID, ExecutionID: executionID, ParentExecutionID: steeringParentID, Position: saved.Position})
		})
	}
	if err != nil {
		unlock()
		return TurnSubmission{}, nil, err
	}
	if duplicate {
		var submission TurnSubmission
		if err := json.Unmarshal(duplicateResult, &submission); err != nil {
			unlock()
			return TurnSubmission{}, nil, fmt.Errorf("decode saved turn submission: %w", err)
		}
		unlock()
		return submission, nil, nil
	}
	if waiter != nil {
		c.tasks.registerWaiter(executionID, waiter)
	}
	unlock()
	c.eventHub(sessionID).notifyDurable()
	c.scheduleQueueDrain(sessionID)
	return TurnSubmission{Status: status, QueueID: queued.QueueID, ExecutionID: executionID, ParentExecutionID: steeringParentID, Position: queued.Position, ReplacedUserTurns: opts.replacedUserTurns}, waiter, nil
}

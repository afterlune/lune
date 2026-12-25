package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/modelruntime"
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
	leave, lockErr := c.queue.inboxes.enter(ctx, sessionID)
	if lockErr != nil {
		return TurnSubmission{}, nil, lockErr
	}
	defer leave()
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
	saved, err := c.sessionHeader(ctx, sessionID)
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
	settings, err := c.normalizeSessionSettingsWithSnapshot(snap, resolvedTurn.SessionSettings)
	if err != nil {
		return storedTurnRequest{}, Session{}, err
	}
	profile, _ := snap.models.Profile(settings.ModelProfile)
	provider, ok := snap.models.ProviderConfig(profile.Provider)
	if !ok {
		return storedTurnRequest{}, Session{}, fmt.Errorf("provider %q is not configured", profile.Provider)
	}
	request.Model = strings.TrimSpace(request.Model)
	stored := storedTurnRequest{
		Settings: settings, EnforceBudget: resolvedTurn.EnforceContextBudget, ModelBinding: modelBinding(profile, provider, request.Model),
		Input: append(json.RawMessage(nil), request.Input.Raw...),
		Model: request.Model, MaxToolRounds: request.MaxToolRounds, Execution: mergeExecutionOptions(snap.executionDefaults, request.Execution),
		PermissionOverride: permissionOverride, PermissionLimit: string(request.PermissionLimit), Extensions: cloneRawJSONMap(resolvedTurn.Extensions),
		NoInteractiveDecisions: request.NoInteractiveDecisions, ResponseText: clonePublicResponseText(request.ResponseText),
	}
	return stored, saved, nil
}

// submitTurnLocked requires the session inbox, including during history edits.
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
		saved, found, err := c.queue.store.TurnSubmission(ctx, sessionID, submissionID, digest)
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
	queueID, err := newID()
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	var waiter chan error
	if opts.wait {
		waiter = make(chan error, 1)
	}
	if err := c.beginOperation(); err != nil {
		return TurnSubmission{}, nil, err
	}
	defer c.sessionOps.Done()
	if _, err := c.sessions.Header(ctx, sessionID, c.workspace); err != nil {
		return TurnSubmission{}, nil, err
	}
	steeringParentID := ""
	if mode == SteerInput {
		c.mu.RLock()
		steeringParentID, _ = c.tasks.steeringParent(sessionID)
		c.mu.RUnlock()
		if steeringParentID == "" {
			if activeQueued, queueErr := c.queue.store.QueuedTurns(ctx, sessionID); queueErr == nil {
				for _, item := range activeQueued {
					c.mu.RLock()
					finishing := c.tasks.byID[sessionID].finishing(item.ExecutionID)
					c.mu.RUnlock()
					if item.Status == storage.QueuedTurnActive && !finishing {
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
		return TurnSubmission{}, nil, fmt.Errorf("encode queued turn: %w", err)
	}
	if mode == StartIfIdle {
		if _, running, _ := c.sessionActivity(sessionID); running {
			return TurnSubmission{}, nil, ErrSessionBusy
		}
		pending, pendingErr := c.checkpoints.HasPendingFor(sessionID, ctx)
		if pendingErr != nil {
			return TurnSubmission{}, nil, pendingErr
		}
		if pending {
			return TurnSubmission{}, nil, ErrTaskPaused
		}
		queued, queueErr := c.queue.store.QueuedTurns(ctx, sessionID)
		if queueErr != nil {
			return TurnSubmission{}, nil, queueErr
		}
		if len(queued) > 0 {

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
	submission, duplicate, err := c.queue.admit(ctx, c.workspace, queuedTurn, steeringParentID, request, opts)
	if err != nil || duplicate {
		return submission, nil, err
	}

	if waiter != nil {
		c.registerWaiter(sessionID, executionID, waiter)
	}

	c.eventHub(sessionID).notifyDurable()
	c.scheduleQueueDrain(sessionID)
	return submission, waiter, nil
}

// admit persists the same submission shape for all admission paths. Callers
// register waiters and wake the drain only for newly accepted submissions.
func (q *sessionQueue) admit(ctx context.Context, workspace string, turn storage.QueuedTurn, parent string, request TurnRequest, opts submitOptions) (TurnSubmission, bool, error) {
	var err error
	var analysis json.RawMessage
	if opts.analysis != nil {
		if (opts.analysis.Kind != "review" && opts.analysis.Kind != "diagnosis") || opts.analysis.SourceSessionID == "" || len(opts.analysis.EvidenceDigest) != 64 {
			return TurnSubmission{}, false, errors.New("analysis kind, source session, and evidence digest are required")
		}
		persistedAnalysis := *opts.analysis
		persistedAnalysis.ExecutionID = turn.ExecutionID
		analysis, err = json.Marshal(persistedAnalysis)
		if err != nil {
			return TurnSubmission{}, false, fmt.Errorf("encode analysis metadata: %w", err)
		}
	}
	status := SubmissionQueued
	if opts.mode == StartIfIdle {
		status = SubmissionAccepted
	}
	event := queuedEvent(turn, parent)
	submission := TurnSubmission{Status: status, QueueID: turn.QueueID, ExecutionID: turn.ExecutionID, ParentExecutionID: parent, ReplacedUserTurns: opts.replacedUserTurns}
	encode := func(saved storage.QueuedTurn) ([]byte, error) {
		submission.Position = saved.Position
		return json.Marshal(submission)
	}
	var saved storage.QueuedTurn
	var data []byte
	var duplicate bool
	id, digest := request.SubmissionID, request.SubmissionDigest
	switch {
	case len(opts.replacementHistory) > 0:
		saved, _, data, duplicate, err = q.store.ReplaceHistoryAndEnqueueTurn(ctx, turn, workspace, event, id, digest, opts.expectedHistoryDigest, opts.replacementHistory, encode)
	case request.Document != nil:
		saved, _, err = q.store.EnqueueTurnWithDocument(ctx, turn, event, *request.Document)
	case id == "":
		saved, _, err = q.store.EnqueueTurn(ctx, turn, event)
	case len(analysis) > 0:
		saved, _, data, duplicate, err = q.store.EnqueueTurnIdempotentWithAnalysis(ctx, turn, event, id, digest, encode, analysis)
	default:
		saved, _, data, duplicate, err = q.store.EnqueueTurnIdempotent(ctx, turn, event, id, digest, encode)
	}
	if err != nil {
		return TurnSubmission{}, false, err
	}
	if duplicate {
		var original TurnSubmission
		if err := json.Unmarshal(data, &original); err != nil {
			return TurnSubmission{}, true, fmt.Errorf("decode saved turn submission: %w", err)
		}
		return original, true, nil
	}
	submission.Position = saved.Position
	return submission, false, nil
}

func queuedEvent(turn storage.QueuedTurn, parent string) json.RawMessage {
	return mustMarshalEvent(Event{Kind: EventTaskQueued, SessionID: turn.SessionID, ExecutionID: turn.ExecutionID, QueueID: turn.QueueID, ParentExecutionID: parent, Status: TaskQueued})
}

// The caller holds the inbox until the waiter is visible to the next claim.
func (c *Core) registerWaiter(sessionID, id string, w chan error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.closing {
		notifyTurnWaiter(w, errCoreClosed)
		return
	}
	c.tasks.ensure(sessionID).registerWaiter(id, w)
}

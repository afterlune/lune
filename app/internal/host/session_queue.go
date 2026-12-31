package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// IdleTurnSource reads the settings version and retained completion without
// restoring the transcript. Admission rechecks the observed source version.
func (c *Core) IdleTurnSource(ctx context.Context, id string) (Session, string, error) {
	source, err := c.SessionMetadata(ctx, id)
	if err != nil {
		return Session{}, "", err
	}
	view, err := c.readSession(ctx, id, false, storage.ViewQuery{LastOrigin: true})
	if err != nil {
		return Session{}, "", err
	}
	if view.State.Task.Status != TaskIdle || len(view.State.Queue) != 0 {
		return Session{}, "", ErrSessionBusy
	}
	return source, view.CompletedSourceID(), nil
}

// DerivedTurn starts work from a versioned source session. A new session
// inherits settings only, never grants, history, or approval decisions.
// StartCondition selects a registered scope for a one-time check on the
// initial claim. A recovered checkpoint has already passed this check.
type StartCondition struct {
	Scope string          `json:"scope"`
	Data  json.RawMessage `json:"data"`
}

type DerivedTurn struct {
	ExpectedModelBinding string
	Check                *StartCondition
	NewSession           bool
	Title                string
	Analysis             *AnalysisMetadata
}

// SubmitDerivedTurn commits the target snapshot, first turn, queued event
// and source-scoped receipt together. Only new admissions start a worker.
func (c *Core) SubmitDerivedTurn(ctx context.Context, source Session, request TurnRequest, opts DerivedTurn) (TurnSubmission, error) {
	if c == nil || ctx == nil || request.SubmissionID == "" || len(request.SubmissionDigest) == 0 {
		return TurnSubmission{}, errors.New("source and submission identity required")
	}
	admission := submitOptions{mode: StartIfIdle, source: &storage.TurnSource{SessionID: source.ID, Workspace: c.workspace, UpdatedAt: source.UpdatedAt, RequireIdle: opts.Analysis == nil}}
	if opts.Check != nil {
		if opts.NewSession || !json.Valid(opts.Check.Data) || c.startScope(opts.Check.Scope) == nil {
			return TurnSubmission{}, errors.New("unavailable start condition")
		}
		admission.check = opts.Check
	}
	if source.ID == "" {
		if !opts.NewSession || opts.Analysis == nil || opts.Analysis.Kind != "review" || opts.Analysis.SourceSessionID != "" || opts.Analysis.SourceExecutionID != "" {
			return TurnSubmission{}, errors.New("a source session is required")
		}
		admission.draft = &source.Settings
		admission.source.Draft = true
		source.ID = storage.DraftScope(c.workspace)
		admission.source.SessionID = source.ID
	}
	if opts.NewSession {
		admission.target = &opts
	} else if opts.Analysis != nil {
		return TurnSubmission{}, errors.New("analysis requires an independent session")
	}
	sub, _, err := c.submitTurn(ctx, source.ID, request, admission)
	return sub, err
}

// LookupSubmission only reads a durable receipt. It never starts a task.
func (c *Core) LookupSubmission(ctx context.Context, source, id string, digest []byte) (TurnSubmission, bool, error) {
	var sub TurnSubmission
	if c == nil || ctx == nil || source == "" || id == "" || len(digest) == 0 {
		return sub, false, errors.New("source and submission identity required")
	}
	rec, found, err := c.queue.store.SubmissionReceipt(ctx, source, id)
	if err != nil || !found {
		return sub, false, err
	}
	if !bytes.Equal(rec.Digest, digest) {
		return sub, false, storage.ErrSubmissionConflict
	}
	if err := json.Unmarshal(rec.Result, &sub); err != nil {
		return TurnSubmission{}, false, fmt.Errorf("decode saved turn submission: %w", err)
	}
	if sub.ExecutionID == "" || sub.QueueID == "" {
		return TurnSubmission{}, false, errors.New("invalid submission receipt")
	}
	if sub.SessionID != "" && sub.SessionID != source {
		if _, err := c.sessions.Header(ctx, sub.SessionID, c.workspace); err != nil {
			return TurnSubmission{}, false, fmt.Errorf("original target session unavailable: %w", err)
		}
	}
	return sub, true, nil
}

// SubmissionStatusView contains no request data, history or authorization.
type SubmissionStatusView struct {
	Status      string `json:"status"`
	SessionID   string `json:"sessionId,omitempty"`
	ExecutionID string `json:"executionId,omitempty"`
}

// InspectSubmission never opens a runtime. Absence of a receipt does not
// prove that a request still in flight was rejected. An empty source selects
// the current workspace's draft reviews. The target must still be visible.
func (c *Core) InspectSubmission(ctx context.Context, source, id string) (SubmissionStatusView, error) {
	var out SubmissionStatusView
	if c == nil || ctx == nil || strings.TrimSpace(id) == "" || len(id) > 128 {
		return out, errors.New("a valid submission ID is required")
	}
	visible := func(sessionID string) (bool, error) {
		saved, err := c.sessionHeader(ctx, sessionID)
		if errors.Is(err, storage.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return saved.Delegation == nil && !saved.RequiresRebind, nil
	}
	draft := source == ""
	if draft {
		source = storage.DraftScope(c.workspace)
	} else if ok, err := visible(source); err != nil || !ok {
		return SubmissionStatusView{Status: "unavailable"}, err
	}
	rec, found, err := c.queue.store.SubmissionReceipt(ctx, source, id)
	if err != nil {
		return out, err
	}
	if !found {
		return SubmissionStatusView{Status: "unknown"}, nil
	}
	var sub TurnSubmission
	if err := json.Unmarshal(rec.Result, &sub); err != nil || sub.ExecutionID == "" || sub.QueueID == "" || len(rec.Digest) == 0 {
		return out, errors.New("invalid submission receipt")
	}
	if sub.SessionID == "" {
		sub.SessionID = source
	}
	if draft || sub.SessionID != source {
		if ok, err := visible(sub.SessionID); err != nil || !ok {
			return SubmissionStatusView{Status: "unavailable"}, err
		}
	}
	return SubmissionStatusView{Status: "accepted", SessionID: sub.SessionID, ExecutionID: sub.ExecutionID}, nil
}

type submitOptions struct {
	mode                  SubmissionMode
	wait                  bool
	source                *storage.TurnSource
	check                 *StartCondition
	target                *DerivedTurn
	draft                 *SessionSettings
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

func (snap *runtimeSnapshot) validateImageProfile(input *model.ResponseInput, profileID, override string) error {
	if len(modelruntime.TaskInputImages(input)) == 0 {
		return nil
	}
	profile, ok := snap.models.Profile(profileID)
	if !ok || !profile.SupportsInputImages || (override != "" && override != profile.Model) {
		return fmt.Errorf("model profile %q is not configured for this image input", profileID)
	}
	return nil
}

// prepareTurnRequest validates and freezes the same limits, permissions and
// extension settings for user submissions and automatic continuations.
func (c *Core) prepareTurnRequest(ctx context.Context, sessionID string, request TurnRequest) (storedTurnRequest, Session, error) {
	saved, err := c.sessionHeader(ctx, sessionID)
	if err != nil {
		return storedTurnRequest{}, Session{}, err
	}
	stored, err := c.prepareSessionTurn(saved, request)
	return stored, saved, err
}

func (c *Core) sessionPermission(saved Session) PermissionMode {
	if saved.Settings.PermissionMode != "" {
		return PermissionMode(saved.Settings.PermissionMode)
	}
	return c.PermissionMode()
}

func (c *Core) prepareSessionTurn(saved Session, request TurnRequest) (storedTurnRequest, error) {
	if len(request.Input.Raw) == 0 || !json.Valid(request.Input.Raw) {
		return storedTurnRequest{}, errors.New("task input must be valid JSON")
	}
	input, err := modelruntime.NewResponseInput(request.Input.Raw)
	if err != nil {
		return storedTurnRequest{}, err
	}
	snap := c.currentConfig()
	if snap == nil || snap.models == nil {
		return storedTurnRequest{}, errors.New("core configuration snapshot is unavailable")
	}
	if err := modelruntime.ValidateInputAttachments(input, snap.attachmentLimits.Resolved()); err != nil {
		return storedTurnRequest{}, err
	}
	if request.MaxToolRounds < 0 {
		return storedTurnRequest{}, errors.New("maximum tool rounds must not be negative")
	}
	if err := validateExecutionOptions(request.Execution); err != nil {
		return storedTurnRequest{}, err
	}
	if err := validateResponseText(request.ResponseText); err != nil {
		return storedTurnRequest{}, err
	}
	if err := c.verifySessionWorkspaceIdentity(saved); err != nil {
		return storedTurnRequest{}, err
	}
	if request.PermissionMode == "" {
		request.PermissionMode = c.sessionPermission(saved)
	}
	request.PermissionLimit, err = c.limitAnalysis(saved, request.PermissionLimit)
	if err != nil {
		return storedTurnRequest{}, err
	}
	mode, err := c.restrictPermissions(request.PermissionLimit, string(request.PermissionMode))
	if err != nil {
		return storedTurnRequest{}, err
	}
	resolvedTurn, err := c.resolveTurnModel(snap, saved.Settings, TurnSettingsIntent{ModelOverride: request.Model, Extensions: request.Extensions})
	if err != nil {
		return storedTurnRequest{}, err
	}
	if request.Input.attachments != nil {
		if err := snap.validateImageProfile(input, resolvedTurn.SessionSettings.ModelProfile, request.Model); err != nil {
			return storedTurnRequest{}, err
		}
	}
	// Pin effective limits only on the queued turn. Session Auto remains unset.
	budget, err := contextDefaultsFromSnapshot(snap).Resolve(resolvedTurn.SessionSettings, ModelOption{ContextWindow: resolvedTurn.profile.ContextWindow, MaxOutputTokens: resolvedTurn.profile.MaxOutputTokens})
	if err != nil {
		return storedTurnRequest{}, err
	}
	resolvedTurn.SessionSettings.ContextWindow = &budget.ContextWindow
	resolvedTurn.SessionSettings.MaxOutputTokens = &budget.MaxOutputTokens
	resolvedTurn.SessionSettings.ReserveOutputTokens = &budget.ReserveOutputTokens
	resolvedTurn.SessionSettings.AutoCompact = &budget.AutoCompact
	if budget.AutoCompactThreshold > 0 {
		resolvedTurn.SessionSettings.AutoCompactThreshold = &budget.AutoCompactThreshold
	}
	request.Model = strings.TrimSpace(request.Model)
	stored := storedTurnRequest{
		Settings: resolvedTurn.SessionSettings, EnforceBudget: resolvedTurn.EnforceContextBudget,
		ModelBinding: modelBinding(resolvedTurn.profile, resolvedTurn.provider, request.Model),
		Input:        append(json.RawMessage(nil), request.Input.Raw...), Attachments: request.Input.attachments,
		Model: request.Model, MaxToolRounds: request.MaxToolRounds, Execution: mergeExecutionOptions(snap.executionDefaults, request.Execution),
		PermissionOverride: string(mode), PermissionLimit: string(request.PermissionLimit), Extensions: cloneRawJSONMap(resolvedTurn.Extensions),
		NoInteractiveDecisions: request.NoInteractiveDecisions, ResponseText: clonePublicResponseText(request.ResponseText),
	}
	if c.durableRecovery {
		stored.Execution.Recovery = c.RecoveryMode(saved.Settings)
		stored.Execution.RecoverySource = c.RecoverySource(saved.Settings)
	}
	return stored, nil
}

// submitTurnLocked requires the session inbox, including during history edits.
func (c *Core) submitTurnLocked(ctx context.Context, sessionID string, request TurnRequest, opts submitOptions) (TurnSubmission, <-chan error, error) {
	mode := opts.mode
	if c == nil || ctx == nil || sessionID == "" {
		return TurnSubmission{}, nil, errors.New("core, context, and session id are required")
	}
	submissionID, digest := request.SubmissionID, request.SubmissionDigest
	if request.Document != nil && (submissionID != "" || mode == SteerInput || len(opts.replacementHistory) > 0 || opts.source != nil) {
		return TurnSubmission{}, nil, errors.New("document mutation requires a plain start or queue submission")
	}
	if submissionID != "" {
		sub, ok, err := c.LookupSubmission(ctx, sessionID, submissionID, digest)
		if err != nil || ok {
			return sub, nil, err
		}
	}
	if mode != StartIfIdle && mode != QueueInput && mode != SteerInput {
		return TurnSubmission{}, nil, fmt.Errorf("unsupported submission mode %q", mode)
	}
	if len(opts.replacementHistory) > 0 && (mode != StartIfIdle || opts.expectedHistoryDigest == "" || opts.replacedUserTurns <= 0) {
		return TurnSubmission{}, nil, errors.New("history replacement requires an idle start and a current history preview")
	}
	saved, err := c.admissionSession(ctx, sessionID, request, opts)
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	stored, err := c.prepareSessionTurn(saved, request)
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	if spec := opts.target; spec != nil && spec.ExpectedModelBinding != "" && spec.ExpectedModelBinding != stored.ModelBinding {
		return TurnSubmission{}, nil, storage.ErrSourceChanged
	}
	if opts.check != nil {
		stored.Check = opts.check
		stored.SourceVersion = saved.UpdatedAt.UnixNano()
	}
	request.PermissionMode = PermissionMode(stored.PermissionOverride)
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
	if opts.draft == nil {
		if !c.IsSessionRunning(sessionID) {
			if err := c.requireSettledCompaction(ctx, sessionID); err != nil {
				return TurnSubmission{}, nil, err
			}
		}
		if _, err := c.sessions.Header(ctx, sessionID, c.workspace); err != nil {
			return TurnSubmission{}, nil, err
		}
	}
	if mode == SteerInput {
		stored.SteerParentExecutionID, err = c.steeringTarget(ctx, sessionID, stored)
		if err != nil {
			return TurnSubmission{}, nil, err
		}
		if stored.SteerParentExecutionID == "" {
			opts.mode = QueueInput
		}
	}
	storedRequest, err := json.Marshal(stored)
	if err != nil {
		return TurnSubmission{}, nil, fmt.Errorf("encode queued turn: %w", err)
	}
	if mode == StartIfIdle && (opts.source == nil || opts.source.RequireIdle) {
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
	if opts.target != nil {
		sessionID = saved.ID
		if saved.Analysis != nil {
			saved.Analysis.ExecutionID = executionID
		}
		snapshot, err := sessionSnapshot(saved)
		if err != nil {
			return TurnSubmission{}, nil, err
		}
		opts.source.Target = &snapshot
	}
	queuedTurn := storage.QueuedTurn{
		SessionID: sessionID, QueueID: queueID, ExecutionID: executionID, Request: storedRequest, Status: storage.QueuedTurnQueued,
	}
	submission, duplicate, err := c.queue.admit(ctx, c.workspace, queuedTurn, stored.SteerParentExecutionID, request, opts)
	if err != nil && submissionID != "" {
		// Commit can succeed without returning an acknowledgement. Reconcile
		// by receipt before reporting failure or allowing a caller to retry.
		owner := sessionID
		if opts.source != nil {
			owner = opts.source.SessionID
		}
		prior, found, readErr := c.LookupSubmission(context.WithoutCancel(ctx), owner, submissionID, digest)
		if readErr != nil {
			return TurnSubmission{}, nil, errors.Join(err, readErr)
		}
		if found {
			if prior.ExecutionID != executionID {
				return prior, nil, nil
			}
			submission, err = prior, nil
		}
	}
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
	status := SubmissionQueued
	if opts.mode == StartIfIdle {
		status = SubmissionAccepted
	}
	event := queuedEvent(turn, parent)
	submission := TurnSubmission{Mode: opts.mode, PermissionMode: request.PermissionMode, Status: status, QueueID: turn.QueueID, ExecutionID: turn.ExecutionID, ParentExecutionID: parent, ReplacedUserTurns: opts.replacedUserTurns}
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
	case opts.source != nil:
		submission.SessionID = turn.SessionID
		saved, _, data, duplicate, err = q.store.EnqueueDerivedTurn(ctx, turn, event, id, digest, encode, *opts.source)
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

func (c *Core) admissionSession(ctx context.Context, id string, req TurnRequest, opts submitOptions) (Session, error) {
	var source Session
	var err error
	if opts.draft != nil {
		source.Settings, err = c.normalizeSessionSettings(*opts.draft)
	} else {
		source, err = c.sessionHeader(ctx, id)
	}
	if err != nil {
		return Session{}, err
	}
	if opts.source == nil {
		return source, nil
	}
	if !opts.source.Draft {
		if !source.UpdatedAt.Equal(opts.source.UpdatedAt) {
			return Session{}, storage.ErrSourceChanged
		}
		if source.Delegation != nil {
			return Session{}, errManagedChild
		}
		if err := c.verifySessionWorkspaceIdentity(source); err != nil {
			return Session{}, err
		}
	}
	spec := opts.target
	if spec == nil {
		return source, nil
	}
	settings := source.Settings
	if a := spec.Analysis; a != nil {
		if (a.Kind != "review" && a.Kind != "diagnosis") || a.SourceSessionID != source.ID || len(a.EvidenceDigest) != 64 {
			return Session{}, errors.New("invalid analysis metadata")
		}
		settings.PermissionMode = string(req.PermissionMode)
		if err := c.checkAnalysisPermission(settings.PermissionMode); err != nil {
			return Session{}, err
		}
	}
	target, err := c.prepareSession(nil, settings, nil)
	if err != nil {
		return Session{}, err
	}
	target.Title = spec.Title
	if spec.Analysis != nil {
		a := *spec.Analysis
		target.Analysis = &a
	}
	return target, nil
}

func (c *Core) checkAnalysisPermission(name string) error {
	mode, ok := c.PermissionProvider().Resolve(name)
	if !ok || mode.WriteWorkspace || mode.Unrestricted {
		return errors.New("analysis sessions require read-only permissions")
	}
	return nil
}

func (c *Core) limitAnalysis(saved Session, limit PermissionMode) (PermissionMode, error) {
	if saved.Analysis == nil {
		return limit, nil
	}
	mode := saved.Settings.PermissionMode
	if err := c.checkAnalysisPermission(mode); err != nil {
		return "", err
	}
	return c.restrictPermissions(limit, mode)
}

package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

var (
	ErrSessionBusy               = errors.New("session already has active or queued work")
	ErrSessionNotFound           = storage.ErrNotFound
	ErrTurnNotFound              = errors.New("execution id does not exist in this session")
	ErrQueuedTurnStarted         = errors.New("queued turn has already started")
	ErrWorkspaceIdentityMismatch = errors.New("workspace directory was replaced; rebind the session to clear previous approvals, path grants, and cached context before continuing")
)

// TaskPausedError identifies a resumable task pause and its optional budget cause.

func budgetReasonFromError(err error) BudgetReason {
	var paused *TaskPausedError
	if errors.As(err, &paused) {
		return paused.BudgetReason
	}
	return ""
}

type SubmissionMode string

const (
	StartIfIdle SubmissionMode = "start_if_idle"
	QueueInput  SubmissionMode = "queue_input"
	SteerInput  SubmissionMode = "steer_input"
)

type SubmissionStatus string

const (
	SubmissionAccepted SubmissionStatus = "accepted"
	SubmissionQueued   SubmissionStatus = "queued"
)

type TurnRequest struct {
	// PermissionMode pins this turn to a host-selected mode. Empty uses Core defaults.
	PermissionMode PermissionMode
	// PermissionLimit is an optional host-enforced upper bound that remains in
	// the durable queue request for any later continuation of this turn.
	PermissionLimit        PermissionMode
	Input                  TaskInput
	Model                  string
	MaxToolRounds          int
	Execution              ExecutionOptions
	Extensions             map[string]json.RawMessage
	NoInteractiveDecisions bool
	// Document is committed with the queue entry. Only plain submissions
	// without a submission ID support a document mutation.
	Document *storage.DocumentMutation `json:"-"`
	// SubmissionID enables optional idempotent turn submission deduplication.
	SubmissionID string
	// SubmissionDigest optionally binds SubmissionID to a specific payload digest.
	SubmissionDigest []byte
	ResponseText     *publicmodel.ResponseText
}

type TurnSubmission struct {
	SessionID string `json:"sessionId,omitempty"`
	// Mode is the admitted schedule. Only EventTaskInputInjected confirms consumption.
	Mode              SubmissionMode   `json:"mode,omitempty"`
	PermissionMode    PermissionMode   `json:"permissionMode,omitempty"`
	Status            SubmissionStatus `json:"status"`
	QueueID           string           `json:"queueId"`
	ExecutionID       string           `json:"executionId"`
	ParentExecutionID string           `json:"parentExecutionId,omitempty"`
	Position          int64            `json:"position"`
	ReplacedUserTurns int              `json:"replacedUserTurns,omitempty"`
}

type QueuedTurnState struct {
	Resuming    bool      `json:"resuming,omitempty"`
	QueueID     string    `json:"queueId"`
	Position    int64     `json:"position"`
	ExecutionID string    `json:"executionId"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"createdAt"`
}

type RuntimeState struct {
	Task  TaskState         `json:"task"`
	Queue []QueuedTurnState `json:"queue"`
}

// TaskResult is the shared synchronous and asynchronous outcome shape.
type TaskResult struct {
	ModelFailure *ModelFailure   `json:"modelFailure,omitempty"`
	ExecutionID  string          `json:"executionId"`
	Status       TaskStatus      `json:"status"`
	Response     json.RawMessage `json:"response,omitempty"`
	BudgetReason BudgetReason    `json:"budgetReason,omitempty"`
}

type TurnResult = TaskResult

type PendingRequestKind string

const (
	PendingModelRecoveryRequest PendingRequestKind = "model_recovery"
	PendingApproval             PendingRequestKind = "approval"
	PendingToolRecovery         PendingRequestKind = "tool_recovery"
	PendingExternalWaitRequest  PendingRequestKind = "external_wait"
)

type PendingRequest struct {
	Kind          PendingRequestKind    `json:"kind"`
	ModelRecovery *PendingModelRecovery `json:"modelRecovery,omitempty"`
	Approval      *ApprovalRequest      `json:"approval,omitempty"`
	ToolRecovery  *ToolRecoveryRequest  `json:"toolRecovery,omitempty"`
	ExternalWait  *ExternalWaitInfo     `json:"externalWait,omitempty"`
}

// SessionRuntime is a handle to one session's turns, event log and pending
// requests. Accepted turns outlive the context used to submit them.
type SessionRuntime struct {
	core      *Core
	sessionID string
	closeMu   sync.Mutex
	closed    bool
}

type storedTurnRequest struct {
	NetworkBinding         string                     `json:"network_binding,omitempty"`
	RetryAt                time.Time                  `json:"retry_at,omitzero"`
	Check                  *StartCondition            `json:"start_check,omitempty"`
	SourceVersion          int64                      `json:"source_version,omitempty"`
	Settings               SessionSettings            `json:"settings,omitzero"`
	EnforceBudget          bool                       `json:"enforce_budget,omitempty"`
	ModelBinding           string                     `json:"model_binding,omitempty"`
	Injected               []agentloop.SteeringInput  `json:"injected,omitempty"`
	Input                  json.RawMessage            `json:"input"`
	Attachments            *attachmentLayout          `json:"attachments,omitempty"`
	Model                  string                     `json:"model,omitempty"`
	MaxToolRounds          int                        `json:"max_tool_rounds,omitempty"`
	Execution              ExecutionOptions           `json:"execution,omitempty"`
	PermissionOverride     string                     `json:"permission_override,omitempty"`
	PermissionLimit        string                     `json:"permission_limit,omitempty"`
	Extensions             map[string]json.RawMessage `json:"extensions,omitempty"`
	NoInteractiveDecisions bool                       `json:"no_interactive_decisions,omitempty"`
	ResponseText           *publicmodel.ResponseText  `json:"response_text,omitempty"`
	SteerParentExecutionID string                     `json:"steer_parent_execution_id,omitempty"`
	Resume                 bool                       `json:"resume,omitempty"`
}

func (r *storedTurnRequest) prepareResume(saved agentloop.ExecutionOptions) {
	// An admitted resume can be newer than the last successful checkpoint.
	if !r.Resume {
		r.Execution = ExecutionOptions(saved)
		r.Resume = true
	}
}

// QueuedTurnExtension reads a submission marker without exposing the host's
// internal request format. Runtime checkpoint updates do not change its origin.
func QueuedTurnExtension(turn storage.QueuedTurn, key string) (json.RawMessage, error) {
	req, err := decodeStoredTurnRequest(turn.Request)
	return req.Extensions[key], err
}

func decodeStoredTurnRequest(raw json.RawMessage) (storedTurnRequest, error) {
	var request storedTurnRequest
	if err := json.Unmarshal(raw, &request); err != nil {
		return storedTurnRequest{}, err
	}
	return request, nil
}

func (c *Core) OpenSessionRuntime(ctx context.Context, sessionID string) (_ *SessionRuntime, err error) {
	return c.openSessionRuntime(ctx, sessionID, openAndDrain)
}

// OpenSessionRuntimeReadOnly opens a runtime handle for snapshots and
// inspection without reconciling or starting queued turns.
func (c *Core) OpenSessionRuntimeReadOnly(ctx context.Context, sessionID string) (_ *SessionRuntime, err error) {
	return c.openSessionRuntime(ctx, sessionID, openReadOnly)
}

type openMode int

const (
	openReadOnly openMode = iota
	openForResume
	openAndDrain
)

func (c *Core) openSessionRuntime(ctx context.Context, sessionID string, mode openMode) (_ *SessionRuntime, err error) {
	if c == nil || ctx == nil || sessionID == "" {
		return nil, errors.New("core, context, and session id are required")
	}
	if err := c.beginSessionOpen(ctx, sessionID, mode); err != nil {
		return nil, err
	}
	defer c.sessionOps.Done()
	keepSessionLock := false
	defer func() {
		if !keepSessionLock {
			if releaseErr := c.releaseSessionLock(context.WithoutCancel(ctx), sessionID); releaseErr != nil {
				err = errors.Join(err, fmt.Errorf("release session lock after open failure: %w", releaseErr))
			}
		}
	}()
	saved, err := c.sessionHeader(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if saved.Delegation != nil && ctx.Value(childKey{}) != *saved.Delegation {
		return nil, errManagedChild
	}
	requiresRebind := false
	if err := c.verifySessionWorkspaceIdentity(saved); err != nil {
		if !errors.Is(err, ErrWorkspaceIdentityMismatch) {
			return nil, err
		}
		requiresRebind = true
	}
	reconcile := mode != openReadOnly && !requiresRebind
	if reconcile {
		if err := c.reconcileOwnedQueue(ctx, sessionID, true); err != nil {
			return nil, err
		}
	}
	c.mu.RLock()
	closing := c.closed || c.closing
	c.mu.RUnlock()
	if closing {
		return nil, errors.New("core is closed")
	}
	if mode == openAndDrain && !requiresRebind {
		c.scheduleQueueDrain(sessionID)
	}
	keepSessionLock = true
	return &SessionRuntime{core: c, sessionID: sessionID}, nil
}

// Close releases this runtime's session ownership. Do not use the runtime
// after Close. Active or queued work keeps the session locked until it drains.
func (r *SessionRuntime) Close(ctx context.Context) error {
	if r == nil || r.core == nil {
		return nil
	}
	if ctx == nil {
		return errors.New("context is required")
	}
	if err := lockContext(ctx, &r.closeMu); err != nil {
		return err
	}
	defer r.closeMu.Unlock()
	if r.closed {
		return nil
	}
	if err := r.core.releaseSessionLock(ctx, r.sessionID); err != nil {
		return err
	}
	r.closed = true
	return nil
}

func (c *Core) pendingState(ctx context.Context, sessionID string) (agentloop.State, bool, error) {
	cp, found, err := c.checkpoints.pendingSummary(ctx, sessionID)
	return cp.State.State, found, err
}

func (r *SessionRuntime) SessionID() string {
	if r == nil {
		return ""
	}
	return r.sessionID
}

// Model returns the configured model for this session.
func (r *SessionRuntime) Model(ctx context.Context) string {
	if r == nil || r.core == nil {
		return ""
	}
	return r.core.ModelForSession(ctx, r.sessionID)
}

func (r *SessionRuntime) SubmitTurn(ctx context.Context, request TurnRequest, mode SubmissionMode) (TurnSubmission, error) {
	if r == nil || r.core == nil {
		return TurnSubmission{}, errors.New("session runtime is nil")
	}
	submission, _, err := r.core.submitTurn(ctx, r.sessionID, request, submitOptions{mode: mode})
	return submission, err
}

// SubmitTurnWithID provides durable idempotency for requests crossing a
// transport where the response may be lost after the turn was accepted.
func (r *SessionRuntime) SubmitTurnWithID(ctx context.Context, request TurnRequest, mode SubmissionMode, submissionID string, digest []byte) (TurnSubmission, error) {
	if r == nil || r.core == nil || ctx == nil || submissionID == "" || len(digest) == 0 {
		return TurnSubmission{}, errors.New("session runtime, context, submission id, and digest are required")
	}
	request.SubmissionID, request.SubmissionDigest = submissionID, digest
	submission, _, err := r.core.submitTurn(ctx, r.sessionID, request, submitOptions{mode: mode})
	return submission, err
}

// ReplaceHistoryAndSubmitTurnWithID atomically removes the requested number
// of most recent user turns and accepts their replacement turn. The preview
// digest protects edits made against stale conversation history.
func (r *SessionRuntime) ReplaceHistoryAndSubmitTurnWithID(ctx context.Context, userTurns int, historyDigest string, request TurnRequest, submissionID string, digest []byte) (TurnSubmission, error) {
	if r == nil || r.core == nil || ctx == nil || userTurns <= 0 || len(historyDigest) != 64 || submissionID == "" || len(digest) == 0 {
		return TurnSubmission{}, errors.New("session runtime, context, positive turn count, history digest, submission id, and submission digest are required")
	}
	c := r.core
	leave, lockErr := c.queue.inboxes.enter(ctx, r.sessionID)
	if lockErr != nil {
		return TurnSubmission{}, lockErr
	}
	defer leave()

	if sub, found, err := c.LookupSubmission(ctx, r.sessionID, submissionID, digest); err != nil || found {
		return sub, err
	}
	saved, err := c.GetSession(ctx, r.sessionID)
	if err != nil {
		return TurnSubmission{}, err
	}
	currentDigest := fmt.Sprintf("%x", sha256.Sum256(saved.History))
	if currentDigest != historyDigest {
		return TurnSubmission{}, errors.New("session history changed; preview the edit again")
	}
	replacementHistory, removed, err := rewoundHistory(saved.History, userTurns)
	if err != nil {
		return TurnSubmission{}, err
	}
	if removed == 0 {
		return TurnSubmission{}, errors.New("there are no user turns to replace")
	}
	request.SubmissionID, request.SubmissionDigest = submissionID, digest
	submission, _, err := c.submitTurnLocked(ctx, r.sessionID, request, submitOptions{mode: StartIfIdle, replacementHistory: replacementHistory, expectedHistoryDigest: historyDigest, replacedUserTurns: removed})
	return submission, err
}

// CancelPendingTurns interrupts the active turn and atomically cancels every
// turn still waiting in this session's queue. It waits for active cleanup
// before returning so callers can safely rewind and submit a replacement.
func (r *SessionRuntime) CancelPendingTurns(ctx context.Context) ([]string, error) {
	if r == nil || r.core == nil || ctx == nil {
		return nil, errors.New("session runtime, core, and context are required")
	}
	c := r.core
	cancelled, activeExecutionID, err := r.cancelPending(ctx)

	affected := make([]string, 0, len(cancelled)+1)
	for _, item := range cancelled {
		affected = append(affected, item.ExecutionID)
		c.resolveTurnWaiter(r.sessionID, item.ExecutionID, context.Canceled)
	}
	if len(cancelled) > 0 {
		c.eventHub(r.sessionID).notifyDurable()
	}
	if err != nil {
		return affected, err
	}
	if activeExecutionID != "" {
		affected = append(affected, activeExecutionID)
		result, err := r.WaitTurn(ctx, activeExecutionID)
		if err != nil {
			return affected, fmt.Errorf("wait for interrupted turn cleanup: %w", err)
		}
		if result.Status == TaskPaused {
			discarded, err := r.DiscardPaused(ctx)
			if err != nil {
				return affected, fmt.Errorf("discard interrupted task checkpoint: %w", err)
			}
			if !discarded {
				return affected, errors.New("interrupted task checkpoint could not be discarded")
			}
		}
	}
	return affected, nil
}

func (r *SessionRuntime) cancelPending(ctx context.Context) ([]storage.QueuedTurn, string, error) {
	c := r.core
	c.mu.RLock()
	entry := c.tasks.lease(r.sessionID)
	c.mu.RUnlock()
	if entry == nil {
		return nil, "", errors.New("session runtime is closed")
	}
	// Prevent the worker claiming a continuation while waiting for a
	// concurrent completion or recovery to publish the new queue.
	leave, lockErr := c.queue.inboxes.enter(ctx, r.sessionID)
	if lockErr != nil {
		return nil, "", lockErr
	}
	defer leave()
	if err := lockContext(ctx, &entry.transition); err != nil {
		return nil, "", err
	}
	defer entry.transition.Unlock()

	state, err := r.State(ctx)
	if err != nil {
		return nil, "", err
	}
	if state.Task.Status == TaskPaused {
		return nil, "", ErrTaskPaused
	}
	if state.Task.Status == TaskQueued {
		pending, err := c.hasPending(ctx, r.sessionID)
		if err != nil {
			return nil, "", err
		}
		if pending {
			return nil, "", ErrTaskPaused
		}
	}
	activeExecutionID := ""
	if state.Task.Status == TaskRunning {
		activeExecutionID = state.Task.ExecutionID
	}
	for _, item := range state.Queue {
		if item.Status == storage.QueuedTurnPaused {
			return nil, "", ErrTaskPaused
		}
		if item.Status == storage.QueuedTurnActive {
			activeExecutionID = item.ExecutionID
			c.mu.RLock()
			live := c.tasks.byID[r.sessionID].runDone(activeExecutionID) != nil && !c.tasks.byID[r.sessionID].finishing(activeExecutionID)
			c.mu.RUnlock()
			if !live {
				return nil, "", errUnownedAttempt
			}
		}
	}
	if state.Task.Status == TaskRunning && activeExecutionID == "" {
		return nil, "", errors.New("running task has no execution id")
	}

	cancelled, err := c.queue.store.CancelQueuedTurns(ctx, r.sessionID, string(TaskCancelled), func(item storage.QueuedTurn) (json.RawMessage, error) {
		return mustMarshalEvent(Event{
			Kind: EventTaskFinished, SessionID: r.sessionID, QueueID: item.QueueID,
			ExecutionID: item.ExecutionID, Status: TaskCancelled, Err: "cancelled because the conversation was edited",
		}), nil
	})
	if err != nil {
		return nil, "", err
	}
	if activeExecutionID != "" {
		accepted, err := c.interruptExecution(ctx, r.sessionID, activeExecutionID)
		if err != nil {
			return cancelled, "", err
		}
		if !accepted {
			return cancelled, "", ErrSessionBusy
		}
	}
	return cancelled, activeExecutionID, nil
}

// A queued resume already owns a checkpoint. Its original input cannot
// be replaced or removed through the controls for unstarted turns.
func editableTurn(item storage.QueuedTurn) (storedTurnRequest, error) {
	if item.Status != storage.QueuedTurnQueued {
		return storedTurnRequest{}, ErrQueuedTurnStarted
	}
	request, err := decodeStoredTurnRequest(item.Request)
	if err != nil {
		return storedTurnRequest{}, fmt.Errorf("decode queued turn request: %w", err)
	}
	if request.Resume {
		return storedTurnRequest{}, ErrQueuedTurnStarted
	}
	return request, nil
}

// CancelWaitingTurns cancels only unstarted inputs from an observed queue.
// A concurrent claim, a pending recovery or a later submission stays intact.
func (r *SessionRuntime) CancelWaitingTurns(ctx context.Context, ids []string) ([]string, error) {
	if r == nil || r.core == nil || ctx == nil || len(ids) == 0 {
		return nil, errors.New("session and queued execution IDs required")
	}
	targets := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || targets[id] {
			return nil, errors.New("queued execution IDs must be nonempty and unique")
		}
		targets[id] = true
	}
	c := r.core
	leave, err := c.queue.inboxes.enter(ctx, r.sessionID)
	if err != nil {
		return nil, err
	}
	cancelled, err := c.queue.store.CancelQueuedTurns(ctx, r.sessionID, string(TaskCancelled), func(q storage.QueuedTurn) (json.RawMessage, error) {
		if !targets[q.ExecutionID] {
			return nil, nil
		}
		if _, err := editableTurn(q); errors.Is(err, ErrQueuedTurnStarted) {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
		return cancelledByUser(q), nil
	})
	leave()
	if err != nil {
		return nil, err
	}
	affected := make([]string, 0, len(cancelled))
	for _, item := range cancelled {
		affected = append(affected, item.ExecutionID)
		c.resolveTurnWaiter(r.sessionID, item.ExecutionID, context.Canceled)
	}
	if len(affected) > 0 {
		c.eventHub(r.sessionID).notifyDurable()
		c.scheduleQueueDrain(r.sessionID)
	}
	return affected, nil
}

func cancelledByUser(item storage.QueuedTurn) json.RawMessage {
	return mustMarshalEvent(Event{Kind: EventTaskFinished, SessionID: item.SessionID, QueueID: item.QueueID, ExecutionID: item.ExecutionID, Status: TaskCancelled, Err: "cancelled by user"})
}

// CancelQueuedTurn removes one turn that has not started without interrupting
// the active turn or changing the order of the remaining queue.
func (r *SessionRuntime) CancelQueuedTurn(ctx context.Context, executionID string) error {
	if r == nil || r.core == nil || ctx == nil || executionID == "" {
		return errors.New("session runtime, core, context, and execution id are required")
	}
	c := r.core
	leave, lockErr := c.queue.inboxes.enter(ctx, r.sessionID)
	if lockErr != nil {
		return lockErr
	}
	locked := true
	defer func() {
		if locked {
			leave()
		}
	}()

	item, found, err := c.queue.store.QueuedTurnByExecutionID(ctx, r.sessionID, executionID)
	if err != nil {
		return err
	}
	if !found {
		return ErrTurnNotFound
	}
	if _, err := editableTurn(item); err != nil {
		return err
	}

	_, cancelled, err := c.queue.store.CancelQueuedTurn(ctx, r.sessionID, executionID, string(TaskCancelled), cancelledByUser)
	if err != nil {
		return err
	}
	if !cancelled {
		return ErrQueuedTurnStarted
	}
	leave()
	locked = false
	c.resolveTurnWaiter(r.sessionID, executionID, context.Canceled)
	c.eventHub(r.sessionID).notifyDurable()
	c.scheduleQueueDrain(r.sessionID)
	return nil
}

// QueuedEdit preserves the execution identity and frozen model. The editor
// may only narrow the permissions of an existing turn.
type QueuedEdit struct {
	Version         string
	Input           TaskInput
	PermissionLimit PermissionMode
	// Without a replacement bundle, omit this to retain the original attachments.
	ClearAttachments bool
}

// ReplaceQueuedTurnInput replaces a turn that has not started, keeping its
// queue position and cancelling later queued turns atomically. If the target
// has already been claimed, callers should use the active-turn edit path.
func (r *SessionRuntime) ReplaceQueuedTurnInput(ctx context.Context, executionID string, edit QueuedEdit) (TurnSubmission, []string, error) {
	if r == nil || r.core == nil || ctx == nil || executionID == "" {
		return TurnSubmission{}, nil, errors.New("session runtime, core, context, and execution id are required")
	}
	c := r.core
	leave, lockErr := c.queue.inboxes.enter(ctx, r.sessionID)
	if lockErr != nil {
		return TurnSubmission{}, nil, lockErr
	}
	state, err := r.State(ctx)
	if err != nil {
		leave()
		return TurnSubmission{}, nil, err
	}
	if state.Task.Status == TaskPaused {
		leave()
		return TurnSubmission{}, nil, ErrTaskPaused
	}
	queued, found, err := c.queue.store.QueuedTurnByExecutionID(ctx, r.sessionID, executionID)
	if err != nil {
		leave()
		return TurnSubmission{}, nil, err
	}
	if !found {
		leave()
		return TurnSubmission{}, nil, ErrTurnNotFound
	}
	stored, err := editableTurn(queued)
	if err != nil {
		leave()
		return TurnSubmission{}, nil, err
	}
	mode, err := c.restrictPermissions(edit.PermissionLimit, stored.PermissionOverride, stored.PermissionLimit)
	if err != nil {
		leave()
		return TurnSubmission{}, nil, err
	}
	if edit.Version != queuedInputVersion(queued) {
		leave()
		return TurnSubmission{}, nil, storage.ErrQueuedInputChanged
	}
	input, err := stored.editedInput(edit)
	if err != nil {
		leave()
		return TurnSubmission{}, nil, err
	}
	responseInput, err := modelruntime.NewResponseInput(input.Raw)
	if err == nil {
		err = modelruntime.ValidateInputAttachments(responseInput, c.resolvedAttachmentLimits())
	}
	if err == nil {
		err = c.currentConfig().validateImageProfile(responseInput, stored.Settings.ModelProfile, stored.Model)
	}
	if err != nil {
		leave()
		return TurnSubmission{}, nil, err
	}
	stored.PermissionOverride, stored.PermissionLimit = string(mode), string(mode)
	dispatch := QueueInput
	if stored.SteerParentExecutionID != "" {
		parent, err := c.steeringTarget(ctx, r.sessionID, stored)
		if err != nil {
			leave()
			return TurnSubmission{}, nil, err
		}
		if parent == stored.SteerParentExecutionID {
			dispatch = SteerInput
		} else {
			stored.SteerParentExecutionID = ""
		}
	}
	stored.Input = append(json.RawMessage(nil), input.Raw...)
	stored.Attachments = input.attachments
	encoded, err := json.Marshal(stored)
	if err != nil {
		leave()
		return TurnSubmission{}, nil, fmt.Errorf("encode replacement queued turn: %w", err)
	}
	updatedEvent := mustMarshalEvent(Event{
		Kind: EventTaskQueued, SessionID: r.sessionID, QueueID: queued.QueueID,
		ExecutionID: executionID, Status: TaskQueued, ParentExecutionID: stored.SteerParentExecutionID,
	})
	updated, cancelled, replaced, err := c.queue.store.ReplaceQueuedTurnAndCancelAfter(
		ctx, queued, encoded, updatedEvent, string(TaskCancelled),
		func(item storage.QueuedTurn) json.RawMessage {
			return mustMarshalEvent(Event{
				Kind: EventTaskFinished, SessionID: r.sessionID, QueueID: item.QueueID,
				ExecutionID: item.ExecutionID, Status: TaskCancelled, Err: "cancelled because an earlier queued message was edited",
			})
		},
	)
	leave()
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	if !replaced {
		if updated.Status == storage.QueuedTurnActive {
			return TurnSubmission{}, nil, ErrQueuedTurnStarted
		}
		return TurnSubmission{}, nil, ErrTurnNotFound
	}
	for _, item := range cancelled {
		c.resolveTurnWaiter(r.sessionID, item.ExecutionID, context.Canceled)
	}
	c.eventHub(r.sessionID).notifyDurable()
	c.scheduleQueueDrain(r.sessionID)
	cancelledIDs := make([]string, 0, len(cancelled))
	for _, item := range cancelled {
		cancelledIDs = append(cancelledIDs, item.ExecutionID)
	}
	return TurnSubmission{Mode: dispatch, PermissionMode: mode, ParentExecutionID: stored.SteerParentExecutionID, Status: SubmissionQueued, QueueID: updated.QueueID, ExecutionID: updated.ExecutionID, Position: updated.Position}, cancelledIDs, nil
}

// WaitTurn returns the durable outcome for an accepted execution. A local
// cleanup failure can accompany a committed result. Canceling ctx stops this
// wait only and does not interrupt the turn.
func (r *SessionRuntime) WaitTurn(ctx context.Context, executionID string) (TurnResult, error) {
	if r == nil || r.core == nil || ctx == nil || executionID == "" {
		return TurnResult{}, errors.New("session runtime, context, and execution id are required")
	}
	if _, err := r.core.sessionHeader(ctx, r.sessionID); err != nil {
		return TurnResult{}, err
	}
	hub := r.core.eventHub(r.sessionID)
	scheduled := false
	for {
		changed := hub.changeChannel()
		if hub.isClosed() {
			if _, err := r.core.sessionHeader(ctx, r.sessionID); err != nil {
				return TurnResult{}, err
			}
			return TurnResult{}, errCoreClosed
		}
		// Read the error before the receipt: a failure published during the
		// lookup wakes the next iteration after the commit is visible.
		drainErr := hub.drainError()
		stored, found, err := r.core.queue.store.TurnResult(ctx, r.sessionID, executionID)
		if err != nil {
			return TurnResult{}, err
		}
		if found {
			r.core.mu.RLock()
			runDone := r.core.tasks.byID[r.sessionID].runDone(executionID)
			r.core.mu.RUnlock()
			if runDone != nil {
				select {
				case <-runDone:
					continue
				case <-ctx.Done():
					return TurnResult{}, ctx.Err()
				}
			}
			result, err := decodeTurnResult(stored)
			var cleanup *executionCleanupError
			if errors.As(hub.drainError(), &cleanup) && cleanup.executionID == executionID {
				return result, errors.Join(err, cleanup)
			}
			return result, err
		}
		_, queued, err := r.core.queue.store.QueuedTurnByExecutionID(ctx, r.sessionID, executionID)
		if err != nil {
			return TurnResult{}, err
		}
		if !queued {
			// Completion removes the queue row and creates the result in one
			// transaction, which may commit between the two reads above.
			if _, completed, err := r.core.queue.store.TurnResult(ctx, r.sessionID, executionID); err != nil {
				return TurnResult{}, err
			} else if completed {
				continue
			}
			if _, err := r.core.sessionHeader(ctx, r.sessionID); err != nil {
				return TurnResult{}, err
			}
			return TurnResult{}, ErrTurnNotFound
		}
		if drainErr != nil {
			return TurnResult{}, drainErr
		}
		if !scheduled {
			// Only an explicit operation may restart a failed drain.
			// A concurrent failure also closes changed, waking this waiter.
			r.core.mu.Lock()
			if hub.drainError() == nil {
				r.core.startQueueDrainLocked(r.sessionID)
			}
			r.core.mu.Unlock()
			scheduled = true
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return TurnResult{}, ctx.Err()
		}
	}
}

// GetTurnResult reads a durable turn outcome without waiting or scheduling
// queued work. It is safe for inspection endpoints and restored clients.
func (r *SessionRuntime) GetTurnResult(ctx context.Context, executionID string) (TurnResult, bool, error) {
	if r == nil || r.core == nil || ctx == nil || executionID == "" {
		return TurnResult{}, false, errors.New("session runtime, context, and execution id are required")
	}
	stored, found, err := r.core.queue.store.TurnResult(ctx, r.sessionID, executionID)
	if err != nil || !found {
		return TurnResult{}, found, err
	}
	result, err := decodeTurnResult(stored)
	return result, err == nil, err
}

func decodeTurnResult(stored storage.TurnResult) (TurnResult, error) {
	result := TurnResult{
		ExecutionID:  stored.ExecutionID,
		Status:       TaskStatus(stored.Status),
		Response:     append(json.RawMessage(nil), stored.Response...),
		BudgetReason: BudgetReason(stored.BudgetReason),
	}
	if len(stored.ModelFailure) > 0 {
		if err := json.Unmarshal(stored.ModelFailure, &result.ModelFailure); err != nil {
			return TurnResult{}, fmt.Errorf("decode model failure: %w", err)
		}
	}
	return result, nil
}

func (c *Core) sessionHeader(ctx context.Context, id string) (Session, error) {
	snap, err := c.sessions.Header(ctx, id, c.workspace)
	if err != nil {
		return Session{}, err
	}
	return c.decodeSession(ctx, *snap)
}

// Package storage defines public pluggable persistence, event-distribution,
// and local process locking contracts.
package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/afterlune/lune/app/internal/taskdiff"
)

var (
	// ErrNotFound reports a missing persisted session record.
	ErrNotFound = errors.New("session not found")
	// ErrSubmissionConflict reports a reused submission ID with differing content.
	ErrSubmissionConflict = errors.New("submission id was reused with different content")
	ErrQueuedInputChanged = errors.New("queued input changed, reopen the editor")
	// ErrSessionInUse indicates that another Core instance currently owns a session.
	ErrSessionInUse = errors.New("session is already in use by another Core instance")
)

const (
	QueuedTurnQueued = "queued"
	QueuedTurnActive = "active"
	QueuedTurnPaused = "paused"
)

const (
	ToolInvocationRunning   = "running"
	ToolInvocationUnknown   = "unknown"
	ToolInvocationRetry     = "retry"
	ToolInvocationWaiting   = "waiting"
	ToolInvocationCompleted = "completed"
	ToolInvocationResolved  = "resolved"
	ToolInvocationSkipped   = "skipped"
)

// Snapshot is the persisted state for one workspace session.
type Snapshot struct {
	Prefix    ConversationPrefix `json:"-"`
	ID        string
	Workspace string
	UpdatedAt time.Time
	Data      json.RawMessage
}

// IndexEntry contains metadata needed to enumerate sessions without loading payloads.
type IndexEntry struct {
	ID                string
	UpdatedAt         time.Time
	Title             string
	Archived          bool
	WorkspaceIdentity string
}

type QueuedTurn struct {
	SessionID   string
	QueueID     string
	Position    int64
	ExecutionID string
	Request     json.RawMessage
	Status      string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type RuntimeEvent struct {
	Cursor    int64
	SessionID string
	Payload   json.RawMessage
	CreatedAt time.Time
}

// TokenReservation is one model request's durable share of an execution budget.
type TokenReservation struct {
	ID               int64
	OutputLimit      int64
	OutputWasLimited bool
}

type ToolInvocation struct {
	RunID        string
	InvocationID string
	SessionID    string
	ExecutionID  string
	AgentID      string
	CallID       string
	Name         string
	Arguments    json.RawMessage
	// Admission evidence is immutable. A changed registration cannot make
	// a previous action retryable or prevent replay of its settled output.
	TargetFingerprint string
	RetryAllowed      bool
	Status            string
	Output            json.RawMessage
	UpdatedAt         time.Time
}

// Matches checks the logical call identity before a stored outcome can be reused.
// A call ID alone may be reused by a different execution.
func (r ToolInvocation) Matches(expected ToolInvocation) bool {
	return r.RunID == expected.RunID && r.InvocationID == expected.InvocationID &&
		r.SessionID == expected.SessionID && r.ExecutionID == expected.ExecutionID && r.AgentID == expected.AgentID &&
		r.CallID == expected.CallID && r.Name == expected.Name && bytes.Equal(r.Arguments, expected.Arguments)
}

// FollowUp is an automatic continuation. Stores enqueue it only if removing
// the completed turn leaves no other accepted work in the session.
type FollowUp struct {
	Turn  QueuedTurn
	Event json.RawMessage
}

// ErrDocumentConflict tells the host to recompute a conditional completion
// against the current document. No part of the completion was committed.
var ErrDocumentConflict = errors.New("completion document changed")

// TurnCompletion commits the result, conversation, queue removal and event
// together with release of this execution's receipts and budget.
type TurnCompletion struct {
	// Conversation promotes an exact completed checkpoint in place of inline histories.
	Conversation *CheckpointRef
	// Only a discard with no queue entry may use a checkpoint identity instead.
	RunID                           string
	Revision                        uint64
	SessionID, QueueID, ExecutionID string
	Status                          string
	Response, History, ModelContext json.RawMessage
	Origins                         []Origin
	ContextKey                      string
	Event, AgentContext             json.RawMessage
	ModelFailure                    json.RawMessage
	Document                        *DocumentMutation
	FollowUp                        *FollowUp
}

func IsTerminal(status string) bool {
	switch status {
	case "completed", "cancelled", "failed", "discarded":
		return true
	}
	return false
}

func (turn TurnCompletion) Validate() error {
	if ref := turn.Conversation; ref != nil {
		if !ref.Valid() || turn.SessionID != ref.SessionID || turn.ExecutionID != ref.ExecutionID || ref.RunID != SessionRunID(turn.SessionID) || turn.QueueID == "" || len(turn.History)+len(turn.ModelContext)+len(turn.Origins) != 0 {
			return errors.New("invalid terminal conversation reference")
		}
	}
	if turn.QueueID == "" {
		if turn.Status != "discarded" || turn.RunID == "" || turn.Revision == 0 {
			return errors.New("missing queue or discard checkpoint identity")
		}
	} else if turn.RunID != "" || turn.Revision != 0 {
		return errors.New("ambiguous turn identity")
	}
	if turn.SessionID == "" || turn.ExecutionID == "" || !IsTerminal(turn.Status) || !json.Valid(turn.Event) {
		return errors.New("turn identity, terminal status and valid event JSON are required")
	}
	if d := turn.Document; d != nil && (d.Namespace == "" || d.Key == "" || d.Mutate == nil) {
		return errors.New("invalid completion document")
	}
	if next := turn.FollowUp; next != nil {
		q := next.Turn
		if turn.Status != "completed" || turn.Document == nil || q.SessionID != turn.SessionID || q.QueueID == "" || q.QueueID == turn.QueueID ||
			q.ExecutionID == "" || q.ExecutionID == turn.ExecutionID || q.Status != QueuedTurnQueued || q.Position != 0 ||
			!json.Valid(q.Request) || !json.Valid(next.Event) {
			return errors.New("invalid automatic continuation")
		}
	}
	if len(turn.ModelFailure) > 0 && (turn.Status != "failed" || !json.Valid(turn.ModelFailure)) {
		return errors.New("model failure requires a failed turn and valid JSON")
	}
	for _, raw := range []json.RawMessage{turn.Response, turn.History, turn.ModelContext, turn.AgentContext} {
		if len(raw) > 0 && !json.Valid(raw) {
			return errors.New("turn response and conversation must be valid JSON")
		}
	}
	return nil
}

type TurnResult struct {
	SessionID    string
	ExecutionID  string
	Status       string
	Response     json.RawMessage
	ModelFailure json.RawMessage
	BudgetReason string
	UpdatedAt    time.Time
}

// Document is a namespaced, versioned JSON document scoped to one session.
type Document struct {
	SessionID string          `json:"sessionId"`
	Namespace string          `json:"namespace"`
	Key       string          `json:"key"`
	Version   int64           `json:"version"`
	Data      json.RawMessage `json:"data"`
	UpdatedAt time.Time       `json:"updatedAt"`
}

// DocumentMutation runs inside a store transaction. Callbacks must not
// perform side effects or call back into the store.
type DocumentMutation struct {
	Namespace, Key string
	Mutate         func(*Document) (*Document, error)
	Event          func(*Document) json.RawMessage
}

// DocumentStore provides transactional CAS, optional idempotent receipt
// deduplication, and atomic runtime event emission for extensions.
type DocumentStore interface {
	GetDocument(ctx context.Context, sessionID, namespace, key string) (*Document, bool, error)
	MutateDocument(
		ctx context.Context,
		sessionID, namespace, key, receiptKey string,
		mutate func(current *Document) (next *Document, err error),
		event func(next *Document) json.RawMessage,
	) (doc *Document, changed bool, err error)
}

// SessionStore persists sessions, queues, resume inputs, tool idempotency
// records, durable events, token budgets, and extension documents.
// Latest and list queries exclude managed child snapshots (a non-null
// delegation field). Get still resolves them by ID for the queue owner.
type SessionStore interface {
	SessionData
	CheckpointStore
	TurnStore
	ResumeStore
	InvocationStore
	TokenBudgetStore
	EventStore
	DocumentStore
	CommandIndex
}

const ChildrenNamespace = "core.children"
const ActiveChildren = "active"

// SessionDeletion fences the relationship and checkpoint observed while the
// owner checked for active work. Empty fields expect absent records.
type SessionDeletion struct {
	ID                   string
	Delegation, Children json.RawMessage
	ExecutionID          string
	Revision             uint64
}

func (d SessionDeletion) Matches(delegation, children []byte, execution string, revision uint64) bool {
	return d.ID != "" && d.ExecutionID == execution && d.Revision == revision && bytes.Equal(d.Delegation, delegation) && bytes.Equal(d.Children, children)
}

// SessionData owns session content, metadata and usage. Delete checks every
// target and removes the entire set, including checkpoints, in one commit.
type SessionData interface {
	ViewReader
	Close() error
	UsageStore
	Create(ctx context.Context, snapshot Snapshot) error
	ReplaceDataIfUnchanged(ctx context.Context, id, workspace string, expected, replacement json.RawMessage) (bool, error)
	UpdateTitle(ctx context.Context, id, workspace, title string) error
	SetArchived(ctx context.Context, id, workspace string, archived bool) error
	Delete(ctx context.Context, workspace string, targets ...SessionDeletion) (bool, error)
	UpdateHistory(ctx context.Context, id, workspace string, history json.RawMessage) error
	UpdateConversation(ctx context.Context, id, workspace string, history, modelContext json.RawMessage, contextKey string, agentContext json.RawMessage) error
	Latest(ctx context.Context, workspace string) (*Snapshot, error)
	Get(ctx context.Context, id, workspace string) (*Snapshot, error)
	List(ctx context.Context, workspace string, limit int, includeArchived bool) ([]Snapshot, error)
	ListPage(ctx context.Context, workspace string, offset, limit int, includeArchived bool) ([]Snapshot, error)
	ListIndex(ctx context.Context, workspace string, includeArchived bool) ([]IndexEntry, error)

	// ModifySettings serializes a pure update of the settings field with every other session writer.
	ModifySettings(ctx context.Context, id, workspace string, mutate func(json.RawMessage) (json.RawMessage, error)) error

	ResetTaskUsage(ctx context.Context, id, workspace string) error

	ModifyApprovals(ctx context.Context, id, workspace string, mutate func(json.RawMessage) (json.RawMessage, error)) error
	ModifyPathGrants(ctx context.Context, id, workspace string, mutate func(json.RawMessage) (json.RawMessage, error)) error
}

// CheckpointRef identifies the exact nonterminal state observed by the caller.
type CheckpointRef struct {
	SessionID, RunID, ExecutionID string
	Revision                      uint64
}

func (r CheckpointRef) Valid() bool {
	return r.SessionID != "" && r.RunID != "" && r.ExecutionID != "" && r.Revision > 0
}

// PausedFork copies the checkpoint and receipts only while the source is
// paused. A matching external reply queues the new turn in the same commit.
// Approvals are never inherited.
type PausedFork struct {
	Source                                     CheckpointRef
	Session                                    Snapshot
	Checkpoint                                 Checkpoint
	TokenBudget                                int64
	QueueID, ExternalWaitID, ExternalWaitOwner string
	AnsweredEvent                              json.RawMessage
	Request, Event                             json.RawMessage
}

func (f PausedFork) AnsweredTurn() QueuedTurn {
	return QueuedTurn{SessionID: f.Session.ID, QueueID: f.QueueID, ExecutionID: f.Checkpoint.ExecutionID, Request: f.Request, Status: QueuedTurnQueued}
}

func (f PausedFork) Validate() error {
	if f.ExternalWaitID != "" && (f.ExternalWaitOwner == "" || !json.Valid(f.AnsweredEvent) || !f.AnsweredTurn().AcceptsApproval()) {
		return errors.New("invalid external wait fork")
	}
	cp := f.Checkpoint
	if !f.Source.Valid() || f.Session.ID == "" || f.Session.ID == f.Source.SessionID || f.Session.Workspace == "" || !json.Valid(f.Session.Data) ||
		cp.RunID == "" || cp.RunID == f.Source.RunID || cp.ExecutionID == "" || cp.ExecutionID == f.Source.ExecutionID || cp.Revision != 1 || cp.PreviousExecutionID != "" || !json.Valid(cp.Payload) ||
		f.TokenBudget < 0 || f.QueueID == "" || !json.Valid(f.Request) || !json.Valid(f.Event) {
		return errors.New("invalid paused fork")
	}
	return nil
}

// ResumeStore admits replies. Only the checkpoint driver may consume one.
type ResumeStore interface {
	// AmendPausedTurn changes an exact paused request and its owning document
	// without consuming a reply, clearing a receipt, or scheduling a turn.
	AmendPausedTurn(context.Context, QueuedTurn, json.RawMessage, DocumentMutation) error
	// AdmitResume atomically validates the checkpoint and queue, stores the
	// optional answer and grants, and publishes the queued request and event.
	AdmitResume(context.Context, ResumeAdmission) (QueuedTurn, error)
	// PutResumeInput verifies the observed checkpoint and absence of a terminal
	// receipt in the same transaction as the reply. A fork may inherit a wait
	// whose invocation ID differs from the execution ID.
	PutResumeInput(ctx context.Context, expected CheckpointRef, input ResumeInput) (bool, error)
	ResumeInputs(ctx context.Context, sessionID, runID string) ([]ResumeInput, error)
	DeleteResumeInputs(ctx context.Context, sessionID, runID string) error
}

// TurnPause commits the waiting state and every associated notification
// together. An interactive wait keeps WaitTurn open until the next outcome.
type TurnPause struct {
	Previous                        *QueuedTurn
	Request                         json.RawMessage
	SessionID, QueueID, ExecutionID string
	Interactive                     bool
	BudgetReason                    string
	ModelFailure                    json.RawMessage
	Events                          []json.RawMessage
}

func (p TurnPause) Validate() error {
	if p.SessionID == "" || p.QueueID == "" || p.ExecutionID == "" || len(p.Events) == 0 || len(p.ModelFailure) > 0 && !json.Valid(p.ModelFailure) {
		return errors.New("invalid turn pause")
	}
	if (p.Previous != nil || p.Request != nil) && (p.Previous == nil || !json.Valid(p.Request)) {
		return ErrCheckpointConflict
	}
	if p.Interactive && (len(p.ModelFailure) != 0 || p.BudgetReason != "") {
		return errors.New("interactive wait cannot publish a pause receipt")
	}
	for _, e := range p.Events {
		if !json.Valid(e) {
			return errors.New("invalid pause event")
		}
	}
	return nil
}

// TurnSource fences the session used to prepare a submission. Its receipt
// stays on the source even if the new session is later deleted.
type TurnSource struct {
	SessionID, Workspace string
	UpdatedAt            time.Time
	RequireIdle          bool
	Draft                bool
	Target               *Snapshot
}

// DraftScope is a receipt namespace, never a session. Real IDs are random hex.
func DraftScope(workspace string) string { return "draft:" + workspace }

var ErrSourceChanged = errors.New("source session changed before submission")

func (s TurnSource) Validate(q QueuedTurn) error {
	if s.SessionID == "" || s.Workspace == "" || !s.Draft && s.UpdatedAt.IsZero() || s.Draft && (s.Target == nil || s.RequireIdle || s.SessionID != DraftScope(s.Workspace)) {
		return errors.New("missing turn source version")
	}
	if s.Target == nil {
		if s.SessionID != q.SessionID {
			return errors.New("target session is required")
		}
	} else if s.Target.ID == s.SessionID || s.Target.ID != q.SessionID || s.Target.Workspace != s.Workspace || !json.Valid(s.Target.Data) {
		return errors.New("invalid derived session")
	}
	return nil
}

// SubmissionReceipt is private store evidence. Only the host checks the
// digest on replay or projects an acknowledgement for a client.
type SubmissionReceipt struct{ Digest, Result []byte }

// TurnStore owns queue transitions and their atomic events and results.
type TurnStore interface {
	RecoverySnapshot(ctx context.Context, sessionID string) (RecoverySnapshot, error)
	TaskSnapshotReader
	TurnResultReader
	ForkPausedTask(ctx context.Context, fork PausedFork) error
	EnqueueTurn(ctx context.Context, queued QueuedTurn, event json.RawMessage) (QueuedTurn, int64, error)
	EnqueueTurnWithDocument(ctx context.Context, queued QueuedTurn, event json.RawMessage, update DocumentMutation) (QueuedTurn, int64, error)
	SubmissionReceipt(ctx context.Context, sessionID, submissionID string) (SubmissionReceipt, bool, error)
	EnqueueTurnIdempotent(ctx context.Context, queued QueuedTurn, event json.RawMessage, submissionID string, digest []byte, encodeResult func(QueuedTurn) ([]byte, error)) (QueuedTurn, int64, []byte, bool, error)
	EnqueueDerivedTurn(ctx context.Context, queued QueuedTurn, event json.RawMessage, submissionID string, digest []byte, encodeResult func(QueuedTurn) ([]byte, error), source TurnSource) (QueuedTurn, int64, []byte, bool, error)
	ReplaceHistoryAndEnqueueTurn(ctx context.Context, queued QueuedTurn, workspace string, event json.RawMessage, submissionID string, submissionDigest []byte, expectedHistoryDigest string, history json.RawMessage, encodeResult func(QueuedTurn) ([]byte, error)) (QueuedTurn, int64, []byte, bool, error)
	ClaimNextQueuedTurn(ctx context.Context, sessionID string) (QueuedTurn, bool, error)
	QueuedTurnByExecutionID(ctx context.Context, sessionID, executionID string) (QueuedTurn, bool, error)
	SetQueuedTurnStatus(ctx context.Context, sessionID, queueID, status string) error
	SetQueuedTurnWithEvent(ctx context.Context, sessionID, queueID, status string, request, event json.RawMessage) (int64, error)
	PauseQueuedTurn(ctx context.Context, pause TurnPause) error
	// InjectQueuedTurn atomically records the accepted input on its active parent,
	// removes the unchanged child and commits its receipt and event.
	InjectQueuedTurn(ctx context.Context, parent, child QueuedTurn, updatedParent, event json.RawMessage) error
	CompleteQueuedTurn(ctx context.Context, turn TurnCompletion) (int64, error)
	// CancelQueuedTurns stages the selected receipts and events atomically.
	// A nil event keeps that row. An error aborts the whole batch.
	CancelQueuedTurns(ctx context.Context, sessionID, status string, event func(QueuedTurn) (json.RawMessage, error)) ([]QueuedTurn, error)
	CancelQueuedTurn(ctx context.Context, sessionID, executionID, status string, event func(QueuedTurn) json.RawMessage) (QueuedTurn, bool, error)
	ReplaceQueuedTurnAndCancelAfter(ctx context.Context, expected QueuedTurn, request, updatedEvent json.RawMessage, cancelledStatus string, cancelledEvent func(QueuedTurn) json.RawMessage) (QueuedTurn, []QueuedTurn, bool, error)
}

const MaxRuntimeEvents = 2000

type EventStore interface {
	EventReader
	AppendRuntimeEvent(ctx context.Context, sessionID string, payload json.RawMessage) (int64, error)
	LatestRuntimeEventCursor(ctx context.Context, sessionID string) (int64, error)
	// RecentRuntimeEvents returns the last limit records of this session in
	// ascending cursor order. Events in other sessions can leave gaps in this sequence.
	RecentRuntimeEvents(ctx context.Context, sessionID string, limit int) ([]RuntimeEvent, error)
}

// Manual compaction has no queued turn to own its pending model receipts.
const CompactionNamespace = "lune.compaction"
const PendingCompaction = "pending"

type TokenBudgetStore interface {
	// FinishManualCompaction atomically releases the private journal and its
	// reservations. A different operation must never be cleaned up by a retry.
	FinishManualCompaction(ctx context.Context, sessionID, executionID string, version int64) error
	ReserveExecutionTokens(ctx context.Context, executionID string, inputEstimate, requestedOutput int64) (TokenReservation, bool, error)
	// ExecutionRequestCount counts reservations, including child requests,
	// until the terminal receipt releases this execution's ledger.
	ExecutionRequestCount(ctx context.Context, executionID string) (int, error)
	SetExecutionTokenBudget(ctx context.Context, sessionID, executionID string, limit int64) error
}

func ValidInvocationOutput(status string, output, event json.RawMessage) bool {
	if !json.Valid(output) {
		return false
	}
	switch status {
	case ToolInvocationWaiting:
		return len(event) == 0
	case ToolInvocationCompleted, ToolInvocationSkipped:
		return json.Valid(event)
	}
	return false
}

// ToolReply ties the final receipt to the original invocation. ResumeInput
// addresses a checkpoint wait and may carry a different owner after a fork.
type ToolReply struct {
	InvocationID            string
	Previous, Output, Event json.RawMessage
}

func (r ToolReply) Valid() bool {
	return r.InvocationID != "" && json.Valid(r.Previous) && json.Valid(r.Output) && json.Valid(r.Event)
}

type InvocationStore interface {
	SaveToolReplyCheckpoint(context.Context, Checkpoint, *ConversationDelta, ResumeInput, ToolReply) error
	TaskChanges(ctx context.Context, sessionID, executionID, after string, limit int) (taskdiff.Page, error)
	InvocationOutputStore
	StartToolInvocation(ctx context.Context, invocation ToolInvocation) (ToolInvocation, bool, error)
	GetToolInvocationForSession(ctx context.Context, sessionID, invocationID string) (ToolInvocation, error)
	PendingToolInvocations(ctx context.Context, sessionID, executionID string) ([]ToolInvocation, error)
	MarkToolInvocationUnknown(ctx context.Context, runID, invocationID string) error
	ClaimToolInvocationRetry(ctx context.Context, runID, invocationID string) error
	ResolveToolInvocation(ctx context.Context, sessionID, runID, invocationID, resolution string, output, event json.RawMessage) error
}

// UsageKey identifies one model attempt across acknowledgement loss, retries
// and recovery. The owner session is part of the storage key.
type UsageKey struct {
	ExecutionID, AgentID, RequestID string
	Attempt                         int
}

type UsageChange struct {
	Record, Projection, Event json.RawMessage
}

// Build receives only usage fields. A duplicate can read the existing
// projection, but must never append a record or publish a second event.
type UsageWrite struct {
	Key UsageKey
	// Set both fields only for a confirmed measurement on a reserved
	// attempt or a proven unsent attempt. Commit the charge with the journal, projection and event.
	ReservationID, ActualTokens int64
	Unsent                      bool
	Build                       func(previous json.RawMessage, duplicate bool) (UsageChange, error)
}

func (w UsageWrite) Validate() error {
	if w.Key.RequestID == "" || w.Build == nil {
		return errors.New("usage request identity and projection are required")
	}
	if w.ReservationID == 0 && w.ActualTokens == 0 {
		return nil
	}
	if w.Key.ExecutionID == "" || w.ReservationID <= 0 || w.ActualTokens < 0 || (w.ActualTokens == 0) != w.Unsent {
		return errors.New("invalid usage settlement")
	}
	return nil
}

type UsageStore interface {
	CommitUsage(ctx context.Context, id, workspace string, write UsageWrite) error
}

type EventReader interface {
	RuntimeEventsAfter(ctx context.Context, sessionID string, cursor int64, limit int) ([]RuntimeEvent, error)
}

type InvocationOutputStore interface {
	SaveToolInvocationOutput(ctx context.Context, runID, invocationID, status string, output json.RawMessage, write *taskdiff.Write, event json.RawMessage) error
}

const SessionRunPrefix = "lune-session-"
const ActiveRunID = "lune-cli-active"

func SessionRunID(id string) string {
	if id == "" || id == ActiveRunID {
		return ActiveRunID
	}
	return SessionRunPrefix + id
}

// TaskHeader excludes request bodies, conversation pages and terminal checkpoints.
type TaskHeader struct {
	SessionID, CheckpointExecution string
	Completed                      bool
	Queue                          []QueuedTurn
}

// TaskSnapshotReader lists sessions and their queued work without claiming it.
type TaskSnapshotReader interface {
	TaskHeaders(ctx context.Context, workspace string) ([]TaskHeader, error)
	QueuedTurns(ctx context.Context, sessionID string) ([]QueuedTurn, error)
}

type TurnResultReader interface {
	TurnResult(ctx context.Context, sessionID, executionID string) (TurnResult, bool, error)
}

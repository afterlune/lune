package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/taskdiff"
)

type resumeKey struct{ sessionID, runID, invocationID, callID string }
type invocationKey struct{ runID, invocationID string }
type commandKey struct{ sessionID, id string }
type submissionKey struct{ sessionID, submissionID string }
type resumeEntry struct {
	input    storage.ResumeInput
	digest   [32]byte
	consumed bool
}
type submissionEntry struct {
	digest []byte
	result []byte
}
type budgetEntry struct {
	sessionID string
	limit     int64
	nextID    int64
	actual    map[int64]int64
	reserved  map[int64]int64
}

// SessionStore is a thread-safe in-memory implementation of storage.SessionStore.
type SessionStore struct {
	mu             sync.Mutex
	usage          map[string]*usageLog
	checkpoints    map[string]storage.Checkpoint
	sessions       map[string]storage.Snapshot
	docs           map[docKey]*storage.Document
	commandHeaders map[docKey]storage.CommandHeader
	docReceipts    map[receiptKey]bool
	resume         map[resumeKey]*resumeEntry
	queue          map[string][]storage.QueuedTurn
	records        map[string][]storage.ExecutionRecord
	submissions    map[submissionKey]submissionEntry
	events         map[string][]storage.RuntimeEvent
	eventSeq       int64
	budgets        map[string]*budgetEntry
	invocations    map[invocationKey]storage.ToolInvocation
	changes        map[commandKey]map[string]taskdiff.Entry
	turnResults    map[commandKey]storage.TurnResult
}

var _ storage.SessionStore = (*SessionStore)(nil)

// NewSessionStore creates a new empty in-memory SessionStore.
func NewSessionStore() *SessionStore {
	return &SessionStore{
		usage:          make(map[string]*usageLog),
		checkpoints:    make(map[string]storage.Checkpoint),
		sessions:       make(map[string]storage.Snapshot),
		docs:           make(map[docKey]*storage.Document),
		commandHeaders: make(map[docKey]storage.CommandHeader),
		docReceipts:    make(map[receiptKey]bool),
		resume:         make(map[resumeKey]*resumeEntry),
		queue:          make(map[string][]storage.QueuedTurn),
		records:        make(map[string][]storage.ExecutionRecord),
		submissions:    make(map[submissionKey]submissionEntry),
		events:         make(map[string][]storage.RuntimeEvent),
		budgets:        make(map[string]*budgetEntry),
		invocations:    make(map[invocationKey]storage.ToolInvocation),
		changes:        make(map[commandKey]map[string]taskdiff.Entry),
		turnResults:    make(map[commandKey]storage.TurnResult),
	}
}

func (s *SessionStore) Close() error { return nil }

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	return append([]byte(nil), b...)
}

func cloneRaw(r json.RawMessage) json.RawMessage {
	if r == nil {
		return nil
	}
	return append(json.RawMessage(nil), r...)
}

func cloneSnap(sn storage.Snapshot) storage.Snapshot {
	sn.Data = cloneRaw(sn.Data)
	return sn
}

func (s *SessionStore) appendEventLocked(sessionID string, payload json.RawMessage, now time.Time) int64 {
	s.eventSeq++
	s.events[sessionID] = append(s.events[sessionID], storage.RuntimeEvent{
		Cursor: s.eventSeq, SessionID: sessionID, Payload: cloneRaw(payload), CreatedAt: now,
	})
	return s.eventSeq
}

func (s *SessionStore) Create(_ context.Context, snapshot storage.Snapshot) error {
	if snapshot.ID == "" || snapshot.Workspace == "" || !json.Valid(snapshot.Data) {
		return errors.New("session id, workspace, and valid data are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.createLocked(snapshot)
}
func (s *SessionStore) createLocked(snapshot storage.Snapshot) error {
	if _, exists := s.sessions[snapshot.ID]; exists {
		return fmt.Errorf("create session %q: already exists", snapshot.ID)
	}
	if snapshot.UpdatedAt.IsZero() {
		snapshot.UpdatedAt = time.Now()
	}
	s.sessions[snapshot.ID] = cloneSnap(snapshot)
	return nil
}

func (s *SessionStore) ReplaceDataIfUnchanged(_ context.Context, id, workspace string, expected, replacement json.RawMessage) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sn, ok := s.sessions[id]
	if !ok || sn.Workspace != workspace || !bytes.Equal(sn.Data, expected) {
		return false, nil
	}
	sn.Data = cloneRaw(replacement)
	s.sessions[id] = sn
	return true, nil
}

func (s *SessionStore) mutateSessionMapLocked(id, workspace string, touch bool, fn func(map[string]json.RawMessage) error) error {
	sn, ok := s.sessions[id]
	if !ok || sn.Workspace != workspace {
		return storage.ErrNotFound
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(sn.Data, &m); err != nil {
		return err
	}
	if m == nil {
		m = make(map[string]json.RawMessage)
	}
	if err := fn(m); err != nil {
		return err
	}
	encoded, err := json.Marshal(m)
	if err != nil {
		return err
	}
	sn.Data = encoded
	if touch {
		sn.UpdatedAt = time.Now()
	}
	s.sessions[id] = sn
	return nil
}

func (s *SessionStore) UpdateTitle(_ context.Context, id, workspace, title string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := json.Marshal(title)
	if err != nil {
		return err
	}
	return s.mutateSessionMapLocked(id, workspace, true, func(m map[string]json.RawMessage) error { m[storage.FieldTitle] = raw; return nil })
}

func (s *SessionStore) SetArchived(_ context.Context, id, workspace string, archived bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := json.Marshal(archived)
	if err != nil {
		return err
	}
	return s.mutateSessionMapLocked(id, workspace, true, func(m map[string]json.RawMessage) error { m[storage.FieldArchived] = raw; return nil })
}

func (s *SessionStore) Delete(ctx context.Context, workspace string, targets ...storage.SessionDeletion) (bool, error) {
	if workspace == "" || len(targets) == 0 {
		return false, errors.New("workspace and deletion targets are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := make(map[string]bool, len(targets))
	for _, target := range targets {
		sn, ok := s.sessions[target.ID]
		if !ok || sn.Workspace != workspace {
			return false, nil
		}
		var meta storage.SnapshotMetadata
		if err := json.Unmarshal(sn.Data, &meta); err != nil {
			return false, err
		}
		var children []byte
		if doc := s.docs[docKey{target.ID, storage.ChildrenNamespace, storage.ActiveChildren}]; doc != nil {
			children = doc.Data
		}
		cp := s.checkpoints[storage.SessionRunID(target.ID)]
		if seen[target.ID] || !target.Matches(meta.Delegation, children, cp.ExecutionID, cp.Revision) {
			return false, storage.ErrCheckpointConflict
		}
		seen[target.ID] = true
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	for id := range seen {
		s.deleteLocked(id)
	}
	return true, nil
}

func (s *SessionStore) deleteLocked(id string) {
	delete(s.checkpoints, storage.SessionRunID(id))
	delete(s.sessions, id)
	delete(s.queue, id)
	delete(s.records, id)
	delete(s.usage, id)
	delete(s.events, id)
	for k := range s.docs {
		if k.sessionID == id {
			delete(s.docs, k)
			delete(s.commandHeaders, k)
		}
	}
	for k := range s.docReceipts {
		if k.sessionID == id {
			delete(s.docReceipts, k)
		}
	}
	for k := range s.resume {
		if k.sessionID == id {
			delete(s.resume, k)
		}
	}
	for k := range s.submissions {
		if k.sessionID == id {
			delete(s.submissions, k)
		}
	}
	for k, b := range s.budgets {
		if b.sessionID == id {
			delete(s.budgets, k)
		}
	}
	for k, inv := range s.invocations {
		if inv.SessionID == id {
			delete(s.invocations, k)
		}
	}
	for k := range s.changes {
		if k.sessionID == id {
			delete(s.changes, k)
		}
	}
	for k := range s.turnResults {
		if k.sessionID == id {
			delete(s.turnResults, k)
		}
	}
}

func (s *SessionStore) UpdateHistory(ctx context.Context, id, workspace string, history json.RawMessage) error {
	return s.UpdateConversation(ctx, id, workspace, history, json.RawMessage("null"), "", nil)
}

func (s *SessionStore) UpdateConversation(_ context.Context, id, workspace string, history, modelContext json.RawMessage, contextKey string, agentContext json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	keyRaw, err := json.Marshal(contextKey)
	if err != nil {
		return err
	}
	return s.mutateSessionMapLocked(id, workspace, true, func(m map[string]json.RawMessage) error {
		if !json.Valid(history) {
			return errors.New("history must be valid JSON")
		}
		origins, err := storage.RetainedOrigins(m[storage.FieldOrigins], m[storage.FieldHistory], history)
		if err != nil {
			return err
		}
		m[storage.FieldOrigins] = origins
		m[storage.FieldHistory] = cloneRaw(history)
		if len(modelContext) > 0 && json.Valid(modelContext) {
			m[storage.FieldModelContext] = cloneRaw(modelContext)
		} else {
			m[storage.FieldModelContext] = json.RawMessage("null")
		}
		m[storage.FieldModelContextKey] = keyRaw
		if len(agentContext) > 0 && json.Valid(agentContext) {
			m[storage.FieldAgentContext] = cloneRaw(agentContext)
		} else {
			m[storage.FieldAgentContext] = json.RawMessage("null")
		}
		return nil
	})
}

func (s *SessionStore) listLocked(workspace string, includeArchived bool) []storage.Snapshot {
	var out []storage.Snapshot
	for _, sn := range s.sessions {
		if sn.Workspace != workspace {
			continue
		}
		var meta storage.SnapshotMetadata
		_ = json.Unmarshal(sn.Data, &meta)
		if len(meta.Delegation) != 0 || (!includeArchived && meta.Archived) {
			continue
		}
		out = append(out, cloneSnap(sn))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ID > out[j].ID
	})
	return out
}

func (s *SessionStore) Latest(_ context.Context, workspace string) (*storage.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.listLocked(workspace, false)
	if len(list) == 0 {
		return nil, nil
	}
	return &list[0], nil
}

func (s *SessionStore) Get(_ context.Context, id, workspace string) (*storage.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sn, ok := s.sessions[id]
	if !ok || sn.Workspace != workspace {
		return nil, storage.ErrNotFound
	}
	cp := cloneSnap(sn)
	return &cp, nil
}

func (s *SessionStore) List(_ context.Context, workspace string, limit int, includeArchived bool) ([]storage.Snapshot, error) {
	return s.ListPage(context.Background(), workspace, 0, limit, includeArchived)
}

func (s *SessionStore) ListPage(_ context.Context, workspace string, offset, limit int, includeArchived bool) ([]storage.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.listLocked(workspace, includeArchived)
	if offset >= len(list) {
		return nil, nil
	}
	list = list[offset:]
	if limit > 0 && limit < len(list) {
		list = list[:limit]
	}
	return list, nil
}

func (s *SessionStore) ListIndex(_ context.Context, workspace string, includeArchived bool) ([]storage.IndexEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.listLocked(workspace, includeArchived)
	out := make([]storage.IndexEntry, 0, len(list))
	for _, sn := range list {
		var meta storage.SnapshotMetadata
		_ = json.Unmarshal(sn.Data, &meta)
		out = append(out, storage.IndexEntry{ID: sn.ID, UpdatedAt: sn.UpdatedAt, Title: meta.Title, Archived: meta.Archived, WorkspaceIdentity: meta.WorkspaceIdentity})
	}
	return out, nil
}

func (s *SessionStore) TaskHeaders(ctx context.Context, workspace string) ([]storage.TaskHeader, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.TaskHeader
	for id, sn := range s.sessions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if sn.Workspace != workspace {
			continue
		}
		var meta storage.SnapshotMetadata
		if err := json.Unmarshal(sn.Data, &meta); err != nil {
			return nil, err
		}
		if len(meta.Delegation) != 0 {
			continue
		}
		h := storage.TaskHeader{SessionID: id}
		if cp, ok := s.checkpoints[storage.SessionRunID(id)]; ok && !storage.IsTerminal(s.turnResults[commandKey{id, cp.ExecutionID}].Status) {
			var status struct{ Completed bool }
			if err := json.Unmarshal(cp.Payload, &status); err != nil {
				return nil, err
			}
			h.CheckpointExecution, h.Completed = cp.ExecutionID, status.Completed
		}
		for _, q := range s.queue[id] {
			if q.Status == storage.QueuedTurnPaused {
				var marker struct {
					RetryAt time.Time `json:"retry_at,omitzero"`
				}
				if err := json.Unmarshal(q.Request, &marker); err != nil {
					return nil, err
				}
				q.Request, _ = json.Marshal(marker)
			} else {
				q.Request = nil
			}
			h.Queue = append(h.Queue, q)
		}
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := s.sessions[out[i].SessionID], s.sessions[out[j].SessionID]
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			return a.UpdatedAt.After(b.UpdatedAt)
		}
		return a.ID > b.ID
	})
	return out, nil
}

func (s *SessionStore) ModifySettings(ctx context.Context, id, workspace string, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.mutateSessionMapLocked(id, workspace, true, func(fields map[string]json.RawMessage) error {
		return mutateFieldsInMap(fields, []string{storage.FieldSettings}, mutate)
	})
}

var (
	usageFieldGroup         = storage.UsageFields()
	taskUsageFieldGroup     = []string{storage.FieldTaskUsage}
	approvalFieldGroup      = []string{storage.FieldApprovals}
	pathGrantFieldGroup     = []string{storage.FieldPathGrants}
	approvalGrantFieldGroup = storage.ApprovalGrantFields()
)

func mutateFieldsInMap(m map[string]json.RawMessage, fields []string, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	subset := make(map[string]json.RawMessage, len(fields))
	for _, f := range fields {
		if v, ok := m[f]; ok && len(v) > 0 {
			subset[f] = cloneRaw(v)
		} else {
			subset[f] = json.RawMessage("null")
		}
	}
	raw, err := json.Marshal(subset)
	if err != nil {
		return err
	}
	next, err := mutate(raw)
	if err != nil {
		return err
	}
	var updated map[string]json.RawMessage
	if err := json.Unmarshal(next, &updated); err != nil {
		return err
	}
	for _, f := range fields {
		if v, ok := updated[f]; ok && len(v) > 0 {
			m[f] = cloneRaw(v)
		} else {
			m[f] = json.RawMessage("null")
		}
	}
	return nil
}

func (s *SessionStore) mutateFields(id, workspace string, fields []string, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mutateSessionMapLocked(id, workspace, false, func(m map[string]json.RawMessage) error {
		return mutateFieldsInMap(m, fields, mutate)
	})
}

func (s *SessionStore) ModifyApprovals(_ context.Context, id, workspace string, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	return s.mutateFields(id, workspace, approvalFieldGroup, mutate)
}

func (s *SessionStore) ModifyPathGrants(_ context.Context, id, workspace string, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	return s.mutateFields(id, workspace, pathGrantFieldGroup, mutate)
}

func (s *SessionStore) liveCheckpointLocked(ref storage.CheckpointRef) bool {
	cp := s.checkpoints[ref.RunID]
	result, ok := s.turnResults[commandKey{ref.SessionID, ref.ExecutionID}]
	return cp.ExecutionID == ref.ExecutionID && cp.Revision == ref.Revision && (!ok || result.Status == "paused")
}

func (s *SessionStore) ForkPausedTask(ctx context.Context, f storage.PausedFork) error {
	if err := f.Validate(); err != nil {
		return err
	}
	sourceSessionID, sourceRunID, sourceExecutionID := f.Source.SessionID, f.Source.RunID, f.Source.ExecutionID
	forkSessionID, forkRunID, forkExecutionID := f.Session.ID, f.Checkpoint.RunID, f.Checkpoint.ExecutionID
	forkQueueID, externalWaitID, request, event := f.QueueID, f.ExternalWaitID, f.Request, f.Event
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	paused := false
	for _, q := range s.queue[sourceSessionID] {
		if q.ExecutionID == sourceExecutionID && q.Status == storage.QueuedTurnPaused {
			paused = true
			break
		}
	}
	if !paused || !s.liveCheckpointLocked(f.Source) || s.budgets[forkExecutionID] != nil || s.checkpoints[forkRunID].Revision != 0 {
		return storage.ErrCheckpointConflict
	}
	if err := s.createLocked(f.Session); err != nil {
		return err
	}
	cp := f.Checkpoint
	cp.Payload = cloneBytes(cp.Payload)
	s.checkpoints[forkRunID] = cp
	s.setBudgetLocked(forkSessionID, forkExecutionID, f.TokenBudget)
	now := time.Now()
	var copiedInv []storage.ToolInvocation
	for _, inv := range s.invocations {
		if inv.SessionID == sourceSessionID && inv.RunID == sourceRunID && inv.ExecutionID == sourceExecutionID {
			cp := inv
			cp.SessionID = forkSessionID
			cp.RunID = forkRunID
			cp.ExecutionID = forkExecutionID
			cp.Arguments = cloneRaw(inv.Arguments)
			cp.Output = cloneRaw(inv.Output)
			copiedInv = append(copiedInv, cp)
		}
	}
	for _, inv := range copiedInv {
		s.invocations[invocationKey{inv.RunID, inv.InvocationID}] = inv
	}
	key := resumeKey{sourceSessionID, sourceRunID, f.ExternalWaitOwner, externalWaitID}
	if e := s.resume[key]; externalWaitID != "" && e != nil && !e.consumed {
		reply := *e
		reply.input.SessionID, reply.input.RunID = forkSessionID, forkRunID
		reply.input.Payload = cloneBytes(e.input.Payload)
		s.resume[resumeKey{forkSessionID, forkRunID, f.ExternalWaitOwner, externalWaitID}] = &reply
		s.enqueueLocked(f.AnsweredTurn(), f.AnsweredEvent)
		return nil
	}
	var modelFailure json.RawMessage
	var budgetReason string
	if result, ok := s.turnResults[commandKey{sourceSessionID, sourceExecutionID}]; ok {
		modelFailure = cloneRaw(result.ModelFailure)
		budgetReason = result.BudgetReason
	}
	s.recordLocked(forkSessionID, forkExecutionID, storage.QueuedTurnPaused, now)
	s.queue[forkSessionID] = append(s.queue[forkSessionID], storage.QueuedTurn{
		SessionID: forkSessionID, QueueID: forkQueueID, Position: 0, ExecutionID: forkExecutionID,
		Request: cloneRaw(request), Status: storage.QueuedTurnPaused, CreatedAt: now, UpdatedAt: now,
	})
	s.saveTurnResultLocked(storage.TurnResult{
		SessionID: forkSessionID, ExecutionID: forkExecutionID, Status: "paused",
		ModelFailure: modelFailure, BudgetReason: budgetReason, UpdatedAt: now,
	})
	if len(event) > 0 {
		s.appendEventLocked(forkSessionID, event, now)
	}
	return nil
}

func (s *SessionStore) PutResumeInput(ctx context.Context, expected storage.CheckpointRef, input storage.ResumeInput) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !expected.Valid() || expected.RunID != input.RunID || !s.liveCheckpointLocked(expected) {
		return false, storage.ErrCheckpointConflict
	}
	if input.InvocationID == "" || input.CallID == "" || len(input.Payload) == 0 {
		return false, errors.New("missing wait identity or payload")
	}
	return s.admitReplyLocked(expected.SessionID, "", input, nil)
}

func (s *SessionStore) admitReplyLocked(sessionID, workspace string, input storage.ResumeInput, mutate func(json.RawMessage) (json.RawMessage, error)) (bool, error) {
	k := resumeKey{sessionID, input.RunID, input.InvocationID, input.CallID}
	d := sha256.Sum256(input.Payload)
	if existing, ok := s.resume[k]; ok {
		if existing.digest != d {
			return false, storage.ErrSubmissionConflict
		}
		return false, nil
	}
	var (
		hasSession bool
		sn         storage.Snapshot
		encoded    []byte
	)
	if mutate != nil {
		sn, hasSession = s.sessions[sessionID]
		if !hasSession || sn.Workspace != workspace {
			return false, storage.ErrNotFound
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(sn.Data, &m); err != nil {
			return false, err
		}
		if m == nil {
			m = make(map[string]json.RawMessage)
		}
		if err := mutateFieldsInMap(m, approvalGrantFieldGroup, mutate); err != nil {
			return false, err
		}
		var err error
		encoded, err = json.Marshal(m)
		if err != nil {
			return false, err
		}
	}
	input.Payload = cloneBytes(input.Payload)
	s.resume[k] = &resumeEntry{input: input, digest: d}
	if hasSession {
		sn.Data = encoded
		sn.UpdatedAt = time.Now()
		s.sessions[sessionID] = sn
	}
	return true, nil
}

func (s *SessionStore) AdmitResume(ctx context.Context, a storage.ResumeAdmission) (storage.QueuedTurn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var zero storage.QueuedTurn
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	ref, q := a.Expected, a.Turn
	sn, ok := s.sessions[ref.SessionID]
	if !ok || sn.Workspace != a.Workspace || !s.liveCheckpointLocked(ref) {
		return zero, storage.ErrCheckpointConflict
	}
	var old *storage.QueuedTurn
	for i, item := range s.queue[ref.SessionID] {
		if item.ExecutionID == ref.ExecutionID {
			old = &s.queue[ref.SessionID][i]
		} else if item.QueueID == q.QueueID {
			return zero, storage.ErrCheckpointConflict
		}
	}
	if err := a.Validate(s.checkpoints[ref.RunID].Payload, old); err != nil {
		return zero, err
	}
	if r := a.Reply; r != nil {
		inserted, err := s.admitReplyLocked(ref.SessionID, a.Workspace, *r, a.Grant)
		if err != nil {
			return zero, err
		}
		if !inserted {
			return zero, storage.ErrSubmissionConflict
		}
	}
	delete(s.turnResults, commandKey{q.SessionID, q.ExecutionID})
	if old == nil {
		q.Position = -1
		q, _ = s.enqueueLocked(q, a.Event)
	} else {
		now := time.Now()
		q.Position = old.Position
		old.Request = cloneRaw(q.Request)
		s.transitionLocked(old, q.Status, now)
		s.appendEventLocked(q.SessionID, a.Event, now)
	}
	return q, nil
}

func (s *SessionStore) ResumeInputs(_ context.Context, sessionID, runID string) ([]storage.ResumeInput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.ResumeInput
	for k, e := range s.resume {
		if k.sessionID == sessionID && k.runID == runID && !e.consumed {
			cp := e.input
			cp.SessionID = sessionID
			cp.Payload = cloneBytes(cp.Payload)
			out = append(out, cp)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].InvocationID != out[j].InvocationID {
			return out[i].InvocationID < out[j].InvocationID
		}
		return out[i].CallID < out[j].CallID
	})
	return out, nil
}

func (s *SessionStore) DeleteResumeInput(_ context.Context, sessionID string, input storage.ResumeInput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.resume, resumeKey{sessionID, input.RunID, input.InvocationID, input.CallID})
	return nil
}

func (s *SessionStore) DeleteResumeInputs(_ context.Context, sessionID, runID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.resume {
		if k.sessionID == sessionID && k.runID == runID {
			delete(s.resume, k)
		}
	}
	return nil
}

func (s *SessionStore) HasResumeInput(_ context.Context, sessionID, runID, invocationID, callID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.resume[resumeKey{sessionID, runID, invocationID, callID}]
	return ok, nil
}

func (s *SessionStore) RecoverySnapshot(ctx context.Context, id string) (storage.RecoverySnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recoveryLocked(ctx, id)
}
func (s *SessionStore) recoveryLocked(ctx context.Context, id string) (storage.RecoverySnapshot, error) {
	out := storage.RecoverySnapshot{Queue: s.queueLocked(id), Records: append([]storage.ExecutionRecord(nil), s.records[id]...), Terminal: make(map[string]string)}
	for key, result := range s.turnResults {
		if key.sessionID == id && result.Status != "paused" {
			out.Terminal[key.id] = result.Status
		}
	}
	if log := s.usage[id]; log != nil {
		out.UsageKeys = append([]storage.UsageKey(nil), log.ordered...)
		for _, item := range log.entries {
			out.Usage = append(out.Usage, cloneRaw(item))
		}
	}
	sn, ok := s.sessions[id]
	if !ok {
		return out, storage.ErrNotFound
	}
	out.Workspace = sn.Workspace
	var meta struct {
		Version int `json:"data_version"`
	}
	if err := json.Unmarshal(sn.Data, &meta); err != nil {
		return out, err
	}
	out.DataVersion = meta.Version
	out.Reservations = map[string]storage.ReservationCounts{}
	for exec, b := range s.budgets {
		if b.sessionID == id {
			var tokens int64
			for _, n := range b.actual {
				tokens += n
			}
			out.Reservations[exec] = storage.ReservationCounts{Reserved: len(b.reserved), Settled: len(b.actual), Tokens: tokens}
		}
	}
	out.Projection = cloneRaw(sn.Data)
	return out, ctx.Err()
}

func (s *SessionStore) recordLocked(id, exec, status string, at time.Time) {
	s.records[id] = append(s.records[id], storage.ExecutionRecord{Sequence: int64(len(s.records[id])) + 1, ExecutionID: exec, Status: status, At: at})
}
func (s *SessionStore) transitionLocked(q *storage.QueuedTurn, status string, at time.Time) {
	if q.Status != status {
		s.recordLocked(q.SessionID, q.ExecutionID, status, at)
	}
	q.Status, q.UpdatedAt = status, at
}
func (s *SessionStore) prepareLocked(q storage.QueuedTurn) storage.QueuedTurn {
	list := s.queue[q.SessionID]
	if q.Position < 0 {
		q.Position = -1
		for _, other := range list {
			q.Position = min(q.Position, other.Position-1)
		}
	} else {
		q.Position = 1
		for _, other := range list {
			q.Position = max(q.Position, other.Position+1)
		}
	}
	if q.Status == "" {
		q.Status = storage.QueuedTurnQueued
	}
	q.CreatedAt = time.Now()
	q.UpdatedAt = q.CreatedAt
	q.Request = cloneRaw(q.Request)
	return q
}
func (s *SessionStore) publishLocked(q storage.QueuedTurn, event json.RawMessage) int64 {
	if q.Position < 0 {
		s.queue[q.SessionID] = append([]storage.QueuedTurn{q}, s.queue[q.SessionID]...)
	} else {
		s.queue[q.SessionID] = append(s.queue[q.SessionID], q)
	}

	s.recordLocked(q.SessionID, q.ExecutionID, q.Status, q.UpdatedAt)
	if len(event) > 0 {
		return s.appendEventLocked(q.SessionID, event, q.UpdatedAt)
	}
	return 0
}
func (s *SessionStore) enqueueLocked(queued storage.QueuedTurn, event json.RawMessage) (storage.QueuedTurn, int64) {
	q := s.prepareLocked(queued)
	return q, s.publishLocked(q, event)
}

func (s *SessionStore) EnqueueTurn(_ context.Context, queued storage.QueuedTurn, event json.RawMessage) (storage.QueuedTurn, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q, c := s.enqueueLocked(queued, event)
	return q, c, nil
}

func (s *SessionStore) EnqueueTurnWithDocument(ctx context.Context, queued storage.QueuedTurn, event json.RawMessage, update storage.DocumentMutation) (storage.QueuedTurn, int64, error) {
	if queued.SessionID == "" || queued.QueueID == "" || queued.ExecutionID == "" ||
		(queued.Status != "" && queued.Status != storage.QueuedTurnQueued) ||
		!json.Valid(queued.Request) || !json.Valid(event) ||
		update.Namespace == "" || update.Key == "" || update.Mutate == nil {
		return storage.QueuedTurn{}, 0, errors.New("invalid queue entry or document mutation")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return storage.QueuedTurn{}, 0, err
	}
	if _, _, err := s.mutateDocumentLocked(queued.SessionID, update.Namespace, update.Key, "", update.Mutate, update.Event); err != nil {
		return storage.QueuedTurn{}, 0, err
	}
	q, c := s.enqueueLocked(queued, event)
	return q, c, nil
}

func (s *SessionStore) SubmissionReceipt(ctx context.Context, sessionID, submissionID string) (storage.SubmissionReceipt, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return storage.SubmissionReceipt{}, false, err
	}
	e, ok := s.submissions[submissionKey{sessionID, submissionID}]
	return storage.SubmissionReceipt{Digest: cloneBytes(e.digest), Result: cloneBytes(e.result)}, ok, nil
}

func (s *SessionStore) EnqueueTurnIdempotent(ctx context.Context, queued storage.QueuedTurn, event json.RawMessage, submissionID string, digest []byte, encodeResult func(storage.QueuedTurn) ([]byte, error)) (storage.QueuedTurn, int64, []byte, bool, error) {
	return s.enqueueSubmission(ctx, queued, event, submissionID, digest, encodeResult, nil)
}

func (s *SessionStore) EnqueueDerivedTurn(ctx context.Context, queued storage.QueuedTurn, event json.RawMessage, submissionID string, digest []byte, encodeResult func(storage.QueuedTurn) ([]byte, error), source storage.TurnSource) (storage.QueuedTurn, int64, []byte, bool, error) {
	if submissionID == "" {
		return storage.QueuedTurn{}, 0, nil, false, errors.New("submission ID is required")
	}
	if err := source.Validate(queued); err != nil {
		return storage.QueuedTurn{}, 0, nil, false, err
	}
	return s.enqueueSubmission(ctx, queued, event, submissionID, digest, encodeResult, &source)
}

func (s *SessionStore) enqueueSubmission(ctx context.Context, queued storage.QueuedTurn, event json.RawMessage, submissionID string, digest []byte, encodeResult func(storage.QueuedTurn) ([]byte, error), source *storage.TurnSource) (storage.QueuedTurn, int64, []byte, bool, error) {
	if len(digest) == 0 || queued.SessionID == "" || queued.ExecutionID == "" || queued.QueueID == "" || !json.Valid(queued.Request) || !json.Valid(event) || queued.Status != "" && queued.Status != storage.QueuedTurnQueued {
		return storage.QueuedTurn{}, 0, nil, false, errors.New("invalid submission")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return storage.QueuedTurn{}, 0, nil, false, err
	}
	sk := submissionKey{queued.SessionID, submissionID}
	if source != nil {
		sk = submissionKey{source.SessionID, submissionID}
	}
	if existing, ok := s.submissions[sk]; ok {
		if !bytes.Equal(existing.digest, digest) {
			return storage.QueuedTurn{}, 0, nil, false, storage.ErrSubmissionConflict
		}
		return storage.QueuedTurn{}, 0, cloneBytes(existing.result), true, nil
	}
	q := s.prepareLocked(queued)
	if encodeResult == nil {
		return storage.QueuedTurn{}, 0, nil, false, errors.New("missing result encoder")
	}
	encoded, err := encodeResult(q)
	if err != nil {
		return storage.QueuedTurn{}, 0, nil, false, err
	}
	if !json.Valid(encoded) {
		return storage.QueuedTurn{}, 0, nil, false, errors.New("submission result encoder returned invalid JSON")
	}
	if source != nil {
		if !source.Draft {
			current, ok := s.sessions[source.SessionID]
			if !ok || current.Workspace != source.Workspace || !current.UpdatedAt.Equal(source.UpdatedAt) || source.RequireIdle && len(s.queue[source.SessionID]) > 0 {
				return storage.QueuedTurn{}, 0, nil, false, storage.ErrSourceChanged
			}
		}
		if source.Target != nil {
			if err := s.createLocked(*source.Target); err != nil {
				return storage.QueuedTurn{}, 0, nil, false, err
			}
		}
	}
	c := s.publishLocked(q, event)
	s.submissions[sk] = submissionEntry{digest: cloneBytes(digest), result: cloneBytes(encoded)}
	return q, c, cloneBytes(encoded), false, nil
}

// ReplaceHistoryAndEnqueueTurn applies the history replacement, queue entry,
// event, and submission receipt under one lock. Like the SQL stores, a replay
// of an accepted submission returns the recorded result without touching the
// session again, and a stale history preview is rejected before any mutation.
func (s *SessionStore) ReplaceHistoryAndEnqueueTurn(_ context.Context, queued storage.QueuedTurn, workspace string, event json.RawMessage, submissionID string, submissionDigest []byte, expectedHistoryDigest string, history json.RawMessage, encodeResult func(storage.QueuedTurn) ([]byte, error)) (storage.QueuedTurn, int64, []byte, bool, error) {
	if s == nil || queued.SessionID == "" || workspace == "" || queued.QueueID == "" || queued.ExecutionID == "" ||
		!json.Valid(queued.Request) || !json.Valid(event) || !json.Valid(history) {
		return storage.QueuedTurn{}, 0, nil, false, errors.New("session identity, valid turn/event JSON, and valid replacement history are required")
	}
	if submissionID == "" || len(submissionDigest) == 0 || expectedHistoryDigest == "" || encodeResult == nil {
		return storage.QueuedTurn{}, 0, nil, false, errors.New("submission identity, digests, and result encoder are required")
	}
	if queued.Status == "" {
		queued.Status = storage.QueuedTurnQueued
	}
	if queued.Status != storage.QueuedTurnQueued {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("new queued turn status must be %q", storage.QueuedTurnQueued)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	sk := submissionKey{queued.SessionID, submissionID}
	if existing, ok := s.submissions[sk]; ok {
		if !bytes.Equal(existing.digest, submissionDigest) {
			return storage.QueuedTurn{}, 0, nil, false, storage.ErrSubmissionConflict
		}
		return storage.QueuedTurn{}, 0, cloneBytes(existing.result), true, nil
	}
	sn, ok := s.sessions[queued.SessionID]
	if !ok || sn.Workspace != workspace {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("session %q does not exist in workspace", queued.SessionID)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(sn.Data, &m); err != nil {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("decode session history for replacement: %w", err)
	}
	if m == nil {
		m = make(map[string]json.RawMessage)
	}
	savedHistory := m[storage.FieldHistory]
	if len(savedHistory) == 0 {
		savedHistory = json.RawMessage("null")
	}
	if current := fmt.Sprintf("%x", sha256.Sum256(savedHistory)); current != expectedHistoryDigest {
		return storage.QueuedTurn{}, 0, nil, false, errors.New("session history changed; preview the edit again")
	}
	now := time.Now()
	origins, err := storage.RetainedOrigins(m[storage.FieldOrigins], savedHistory, history)
	if err != nil {
		return storage.QueuedTurn{}, 0, nil, false, err
	}
	m[storage.FieldOrigins] = origins
	m[storage.FieldHistory] = cloneRaw(history)
	m[storage.FieldModelContext] = json.RawMessage("null")
	m[storage.FieldModelContextKey] = json.RawMessage(`""`)
	m[storage.FieldAgentContext] = json.RawMessage("null")
	encoded, err := json.Marshal(m)
	if err != nil {
		return storage.QueuedTurn{}, 0, nil, false, err
	}

	nextPosition := int64(1)
	for _, item := range s.queue[queued.SessionID] {
		if item.Position >= nextPosition {
			nextPosition = item.Position + 1
		}
	}
	queued.Position = nextPosition
	queued.CreatedAt, queued.UpdatedAt = now, now
	queued.Request = cloneRaw(queued.Request)
	result, err := encodeResult(queued)
	if err != nil {
		return storage.QueuedTurn{}, 0, nil, false, err
	}
	if !json.Valid(result) {
		return storage.QueuedTurn{}, 0, nil, false, errors.New("submission result encoder returned invalid JSON")
	}

	// Publish only after every fallible step has succeeded.
	sn.Data = encoded
	sn.UpdatedAt = now
	s.sessions[queued.SessionID] = sn
	cursor := s.publishLocked(queued, event)
	s.submissions[sk] = submissionEntry{digest: cloneBytes(submissionDigest), result: cloneBytes(result)}
	return queued, cursor, cloneBytes(result), false, nil
}

func (s *SessionStore) ClaimNextQueuedTurn(_ context.Context, sessionID string) (storage.QueuedTurn, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.queue[sessionID]
	for i := range list {
		if list[i].Status == storage.QueuedTurnActive || list[i].Status == storage.QueuedTurnPaused {
			return storage.QueuedTurn{}, false, nil
		}
	}
	for i := range list {
		if list[i].Status == storage.QueuedTurnQueued {
			s.transitionLocked(&list[i], storage.QueuedTurnActive, time.Now())
			cp := list[i]
			cp.Request = cloneRaw(cp.Request)
			return cp, true, nil
		}
	}
	return storage.QueuedTurn{}, false, nil
}

func (s *SessionStore) QueuedTurns(_ context.Context, sessionID string) ([]storage.QueuedTurn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.queueLocked(sessionID), nil
}
func (s *SessionStore) queueLocked(sessionID string) []storage.QueuedTurn {
	list := s.queue[sessionID]
	out := make([]storage.QueuedTurn, len(list))
	for i, q := range list {
		q.Request = cloneRaw(q.Request)
		out[i] = q
	}
	return out
}

func (s *SessionStore) QueuedTurnByExecutionID(_ context.Context, sessionID, executionID string) (storage.QueuedTurn, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, q := range s.queue[sessionID] {
		if q.ExecutionID == executionID {
			q.Request = cloneRaw(q.Request)
			return q, true, nil
		}
	}
	return storage.QueuedTurn{}, false, nil
}

func (s *SessionStore) SetQueuedTurnStatus(_ context.Context, sessionID, queueID, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.queue[sessionID]
	for i := range list {
		if list[i].QueueID == queueID {
			if status == storage.QueuedTurnQueued || status == storage.QueuedTurnActive {
				delete(s.turnResults, commandKey{sessionID, list[i].ExecutionID})
			}
			s.transitionLocked(&list[i], status, time.Now())
			return nil
		}
	}
	return nil
}

func (s *SessionStore) SetQueuedTurnWithEvent(_ context.Context, sessionID, queueID, status string, request, event json.RawMessage) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	list := s.queue[sessionID]
	for i := range list {
		if list[i].QueueID == queueID {
			if status == storage.QueuedTurnQueued || status == storage.QueuedTurnActive {
				delete(s.turnResults, commandKey{sessionID, list[i].ExecutionID})
			}
			s.transitionLocked(&list[i], status, now)
			if len(request) > 0 {
				list[i].Request = cloneRaw(request)
			}
			list[i].UpdatedAt = now
		}
	}
	if len(event) > 0 {
		return s.appendEventLocked(sessionID, event, now), nil
	}
	return 0, nil
}

func (s *SessionStore) PauseQueuedTurn(ctx context.Context, p storage.TurnPause) error {
	if err := p.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	list := s.queue[p.SessionID]
	for i, q := range list {
		if q.QueueID != p.QueueID || q.ExecutionID != p.ExecutionID {
			continue
		}
		now := time.Now()
		if p.Previous != nil {
			if q.Status != p.Previous.Status || !bytes.Equal(q.Request, p.Previous.Request) {
				return storage.ErrCheckpointConflict
			}
			list[i].Request = cloneRaw(p.Request)
		}
		s.transitionLocked(&list[i], storage.QueuedTurnPaused, now)
		if !p.Interactive {
			s.saveTurnResultLocked(storage.TurnResult{SessionID: p.SessionID, ExecutionID: p.ExecutionID, Status: storage.QueuedTurnPaused, ModelFailure: cloneRaw(p.ModelFailure), BudgetReason: p.BudgetReason, UpdatedAt: now})
		}
		for _, event := range p.Events {
			s.appendEventLocked(p.SessionID, event, now)
		}
		return nil
	}
	return storage.ErrCheckpointConflict
}

func (s *SessionStore) InjectQueuedTurn(_ context.Context, parent, child storage.QueuedTurn, updatedParent, event json.RawMessage) error {
	if parent.SessionID == "" || parent.SessionID != child.SessionID || !json.Valid(updatedParent) || !json.Valid(event) {
		return errors.New("invalid steering input")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	list := s.queue[parent.SessionID]
	parentFound := false
	childFound := false
	for _, q := range list {
		if q.ExecutionID == parent.ExecutionID && q.Status == storage.QueuedTurnActive && bytes.Equal(q.Request, parent.Request) {
			parentFound = true
		}
		if q.QueueID == child.QueueID && q.ExecutionID == child.ExecutionID && q.Status == storage.QueuedTurnQueued && bytes.Equal(q.Request, child.Request) {
			childFound = true
		}
	}
	if !parentFound {
		return errors.New("steering parent changed")
	}
	if !childFound {
		return errors.New("steering input changed")
	}
	next := list[:0]
	for _, q := range list {
		if q.QueueID == child.QueueID && q.ExecutionID == child.ExecutionID {
			continue
		}
		if q.ExecutionID == parent.ExecutionID {
			q.Request = cloneRaw(updatedParent)
			q.UpdatedAt = now
		}
		next = append(next, q)
	}
	s.queue[parent.SessionID] = next
	s.saveTurnResultLocked(storage.TurnResult{
		SessionID: child.SessionID, ExecutionID: child.ExecutionID, Status: "completed", UpdatedAt: now,
	})
	if len(event) > 0 {
		s.appendEventLocked(parent.SessionID, event, now)
	}
	return nil
}

func (s *SessionStore) CompleteQueuedTurn(ctx context.Context, turn storage.TurnCompletion) (int64, error) {
	if turn.Conversation != nil {
		return 0, storage.ErrCheckpointConflict
	}
	if err := turn.Validate(); err != nil {
		return 0, err
	}
	sessionID, queueID, executionID, status := turn.SessionID, turn.QueueID, turn.ExecutionID, turn.Status
	response, history, modelContext, contextKey, event, agentContext := turn.Response, turn.History, turn.ModelContext, turn.ContextKey, turn.Event, turn.AgentContext
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.queue[sessionID]
	matchIdx := -1
	for i, q := range list {
		if q.QueueID == queueID && q.ExecutionID == executionID && (status != "discarded" || q.Status == storage.QueuedTurnPaused) {
			matchIdx = i
			break
		}
	}
	if queueID == "" {
		cp := s.checkpoints[turn.RunID]
		if cp.ExecutionID != executionID || cp.Revision != turn.Revision {
			return 0, storage.ErrCheckpointConflict
		}
		for _, q := range list {
			if q.ExecutionID == executionID || q.Status == storage.QueuedTurnActive {
				return 0, storage.ErrCheckpointConflict
			}
		}
		if prev, ok := s.turnResults[commandKey{sessionID, executionID}]; ok && prev.Status != "paused" {
			return 0, storage.ErrCheckpointConflict
		}
	} else if matchIdx < 0 {
		return 0, fmt.Errorf("queued turn %q does not exist in session %q", queueID, sessionID)
	}
	now := time.Now()
	var (
		hasUpdate bool
		sn        storage.Snapshot
		encoded   []byte
	)
	if len(history) > 0 {
		var ok bool
		sn, ok = s.sessions[sessionID]
		if !ok {
			return 0, fmt.Errorf("session %q does not exist", sessionID)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(sn.Data, &m); err != nil {
			return 0, err
		}
		if m == nil {
			m = make(map[string]json.RawMessage)
		}
		if len(agentContext) == 0 {
			agentContext = json.RawMessage("null")
		}
		if len(modelContext) == 0 {
			modelContext = json.RawMessage("null")
		}
		if bytes.Equal(history, modelContext) {
			modelContext = json.RawMessage("null")
			contextKey = ""
		}
		keyRaw, err := json.Marshal(contextKey)
		if err != nil {
			return 0, err
		}
		origins, err := json.Marshal(turn.Origins)
		if err != nil {
			return 0, err
		}
		m[storage.FieldOrigins] = origins
		m[storage.FieldHistory] = cloneRaw(history)
		m[storage.FieldModelContext] = cloneRaw(modelContext)
		m[storage.FieldModelContextKey] = keyRaw
		m[storage.FieldAgentContext] = cloneRaw(agentContext)
		encoded, err = json.Marshal(m)
		if err != nil {
			return 0, err
		}
		hasUpdate = true
	}
	// Stage all fallible conversation work first. mutateDocumentLocked
	// validates the event before publishing anything under this same lock.
	if d := turn.Document; d != nil {
		if _, _, err := s.mutateDocumentLocked(sessionID, d.Namespace, d.Key, "", d.Mutate, d.Event); err != nil {
			return 0, err
		}
	}
	if queueID != "" {
		s.queue[sessionID] = append(list[:matchIdx], list[matchIdx+1:]...)
	}
	if hasUpdate {
		sn.Data = encoded
		sn.UpdatedAt = now
		s.sessions[sessionID] = sn
	}
	s.saveTurnResultLocked(storage.TurnResult{
		SessionID: sessionID, ExecutionID: executionID, Status: status, Response: cloneRaw(response), ModelFailure: cloneRaw(turn.ModelFailure), UpdatedAt: now,
	})
	cursor := s.appendEventLocked(sessionID, event, now)
	if next := turn.FollowUp; next != nil && len(s.queue[sessionID]) == 0 {
		s.enqueueLocked(next.Turn, next.Event)
	}
	return cursor, nil
}

func (s *SessionStore) CancelQueuedTurns(ctx context.Context, sessionID, status string, event func(storage.QueuedTurn) (json.RawMessage, error)) ([]storage.QueuedTurn, error) {
	if sessionID == "" || status == "" || event == nil {
		return nil, errors.New("session id, status and event factory required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var cancelled, kept []storage.QueuedTurn
	var events []json.RawMessage
	for _, q := range s.queue[sessionID] {
		if q.Status == storage.QueuedTurnQueued {
			payload, err := event(q)
			if err != nil {
				return nil, err
			}
			if payload != nil {
				if !json.Valid(payload) {
					return nil, errors.New("invalid queued cancellation event")
				}
				cancelled = append(cancelled, q)
				events = append(events, payload)
				continue
			}
		}
		kept = append(kept, q)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := time.Now()
	for i, q := range cancelled {
		s.saveTurnResultLocked(storage.TurnResult{SessionID: sessionID, ExecutionID: q.ExecutionID, Status: status, UpdatedAt: now})
		s.appendEventLocked(sessionID, events[i], now)
	}
	s.queue[sessionID] = kept
	return cancelled, nil
}

func (s *SessionStore) CancelQueuedTurn(_ context.Context, sessionID, executionID, status string, event func(storage.QueuedTurn) json.RawMessage) (storage.QueuedTurn, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	list := s.queue[sessionID]
	for i, q := range list {
		if q.ExecutionID == executionID && q.Status == storage.QueuedTurnQueued {
			s.queue[sessionID] = append(list[:i], list[i+1:]...)
			s.saveTurnResultLocked(storage.TurnResult{SessionID: sessionID, ExecutionID: executionID, Status: status, UpdatedAt: now})
			if event != nil {
				if p := event(q); len(p) > 0 {
					s.appendEventLocked(sessionID, p, now)
				}
			}
			return q, true, nil
		}
	}
	return storage.QueuedTurn{}, false, nil
}

func (s *SessionStore) ReplaceQueuedTurnAndCancelAfter(_ context.Context, expected storage.QueuedTurn, request, updatedEvent json.RawMessage, cancelledStatus string, cancelledEvent func(storage.QueuedTurn) json.RawMessage) (storage.QueuedTurn, []storage.QueuedTurn, bool, error) {
	sessionID, queueID, executionID := expected.SessionID, expected.QueueID, expected.ExecutionID
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	list := s.queue[sessionID]
	idx := -1
	for i, q := range list {
		if q.QueueID == queueID && q.ExecutionID == executionID && q.Status == storage.QueuedTurnQueued {
			idx = i
			break
		}
	}
	if idx < 0 {
		return storage.QueuedTurn{}, nil, false, nil
	}
	if !bytes.Equal(list[idx].Request, expected.Request) || !list[idx].UpdatedAt.Equal(expected.UpdatedAt) {
		return storage.QueuedTurn{}, nil, false, storage.ErrQueuedInputChanged
	}
	list[idx].Request = cloneRaw(request)
	list[idx].UpdatedAt = now
	if len(updatedEvent) > 0 {
		s.appendEventLocked(sessionID, updatedEvent, now)
	}
	var cancelled []storage.QueuedTurn
	for _, q := range list[idx+1:] {
		cancelled = append(cancelled, q)
		s.saveTurnResultLocked(storage.TurnResult{SessionID: sessionID, ExecutionID: q.ExecutionID, Status: cancelledStatus, UpdatedAt: now})
		if cancelledEvent != nil {
			if p := cancelledEvent(q); len(p) > 0 {
				s.appendEventLocked(sessionID, p, now)
			}
		}
	}
	s.queue[sessionID] = list[:idx+1]
	return list[idx], cancelled, true, nil
}

func (s *SessionStore) AppendRuntimeEvent(_ context.Context, sessionID string, payload json.RawMessage) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendEventLocked(sessionID, payload, time.Now()), nil
}

func (s *SessionStore) RuntimeEventsAfter(_ context.Context, sessionID string, cursor int64, limit int) ([]storage.RuntimeEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.RuntimeEvent
	for _, ev := range s.events[sessionID] {
		if ev.Cursor > cursor {
			ev.Payload = cloneRaw(ev.Payload)
			out = append(out, ev)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (s *SessionStore) RecentRuntimeEvents(ctx context.Context, sessionID string, limit int) ([]storage.RuntimeEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if sessionID == "" || limit <= 0 || limit > storage.MaxRuntimeEvents {
		return nil, errors.New("session id and valid runtime event limit are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	events := s.events[sessionID]
	tail := events[max(0, len(events)-limit):]
	out := make([]storage.RuntimeEvent, len(tail))
	for i, ev := range tail {
		ev.Payload = cloneRaw(ev.Payload)
		out[i] = ev
	}
	return out, nil
}

func (s *SessionStore) LatestRuntimeEventCursor(_ context.Context, sessionID string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	evs := s.events[sessionID]
	if len(evs) == 0 {
		return 0, nil
	}
	return evs[len(evs)-1].Cursor, nil
}

func (s *SessionStore) SetExecutionTokenBudget(_ context.Context, sessionID, executionID string, limit int64) error {
	if sessionID == "" || executionID == "" || limit < 0 {
		return errors.New("session id, execution id, and a non-negative token limit are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.budgets[executionID]; b != nil && b.sessionID != sessionID {
		return storage.ErrCheckpointConflict
	}
	s.setBudgetLocked(sessionID, executionID, limit)
	return nil
}
func (s *SessionStore) setBudgetLocked(sessionID, executionID string, limit int64) {
	b, ok := s.budgets[executionID]
	if !ok {
		b = &budgetEntry{sessionID: sessionID, actual: make(map[int64]int64), reserved: make(map[int64]int64)}
		s.budgets[executionID] = b
	}
	b.limit = limit
}

func (s *SessionStore) ReserveExecutionTokens(_ context.Context, executionID string, inputEstimate, requestedOutput int64) (storage.TokenReservation, bool, error) {
	if executionID == "" || inputEstimate < 0 || requestedOutput < 0 {
		return storage.TokenReservation{}, false, errors.New("execution id and non-negative token estimates are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.budgets[executionID]
	if !ok {
		return storage.TokenReservation{}, false, storage.ErrNotFound
	}
	out := requestedOutput
	limited := false
	if b.limit > 0 {
		var used int64
		for id, r := range b.reserved {
			if a, settled := b.actual[id]; settled {
				used += a
			} else {
				used += r
			}
		}
		rem := b.limit - used
		if rem <= inputEstimate {
			return storage.TokenReservation{}, false, nil
		}
		avail := rem - inputEstimate
		if out <= 0 || out > avail {
			out = avail
			limited = true
		}
	}
	b.nextID++
	id := b.nextID
	b.reserved[id] = inputEstimate + out
	return storage.TokenReservation{ID: id, OutputLimit: out, OutputWasLimited: limited}, true, nil
}

func (s *SessionStore) ExecutionRequestCount(_ context.Context, executionID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.budgets[executionID]; b != nil {
		return len(b.reserved), nil
	}
	return 0, nil
}

func (s *SessionStore) StartToolInvocation(_ context.Context, invocation storage.ToolInvocation) (storage.ToolInvocation, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := invocationKey{invocation.RunID, invocation.InvocationID}
	if existing, ok := s.invocations[k]; ok {
		if !existing.Matches(invocation) {
			return storage.ToolInvocation{}, false, errors.New("tool invocation ID conflicts with a previously recorded operation")
		}
		return existing, false, nil
	}
	if invocation.Status == "" {
		invocation.Status = storage.ToolInvocationRunning
	}
	invocation.UpdatedAt = time.Now()
	invocation.Arguments = cloneRaw(invocation.Arguments)
	invocation.Output = cloneRaw(invocation.Output)
	s.invocations[k] = invocation
	return invocation, true, nil
}

func (s *SessionStore) GetToolInvocation(_ context.Context, runID, invocationID string) (storage.ToolInvocation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inv, ok := s.invocations[invocationKey{runID, invocationID}]
	if !ok {
		return storage.ToolInvocation{}, storage.ErrNotFound
	}
	return inv, nil
}

func (s *SessionStore) GetToolInvocationForSession(_ context.Context, sessionID, invocationID string) (storage.ToolInvocation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, inv := range s.invocations {
		if inv.SessionID == sessionID && inv.InvocationID == invocationID {
			return inv, nil
		}
	}
	return storage.ToolInvocation{}, storage.ErrNotFound
}

func (s *SessionStore) PendingToolInvocations(_ context.Context, sessionID, executionID string) ([]storage.ToolInvocation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingInvocationsLocked(sessionID, executionID), nil
}
func (s *SessionStore) pendingInvocationsLocked(sessionID, executionID string) []storage.ToolInvocation {
	var out []storage.ToolInvocation
	for _, inv := range s.invocations {
		if inv.SessionID == sessionID && (executionID == "" || inv.ExecutionID == executionID) &&
			(inv.Status == storage.ToolInvocationRunning || inv.Status == storage.ToolInvocationUnknown) {
			inv.Arguments = cloneRaw(inv.Arguments)
			inv.Output = cloneRaw(inv.Output)
			out = append(out, inv)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.Before(out[j].UpdatedAt)
		}
		if out[i].RunID != out[j].RunID {
			return out[i].RunID < out[j].RunID
		}
		return out[i].InvocationID < out[j].InvocationID
	})
	return out
}

func (s *SessionStore) MarkToolInvocationUnknown(_ context.Context, runID, invocationID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := invocationKey{runID, invocationID}
	if inv, ok := s.invocations[k]; ok {
		inv.Status = storage.ToolInvocationUnknown
		s.invocations[k] = inv
	}
	return nil
}

func (s *SessionStore) ClaimToolInvocationRetry(_ context.Context, runID, invocationID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := invocationKey{runID, invocationID}
	if inv, ok := s.invocations[k]; ok {
		inv.Status = storage.ToolInvocationRunning
		s.invocations[k] = inv
	}
	return nil
}

func (s *SessionStore) SaveToolInvocationOutput(_ context.Context, runID, invocationID, status string, output json.RawMessage, write *taskdiff.Write, event json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !storage.ValidInvocationOutput(status, output, event) {
		return errors.New("invalid invocation receipt or event")
	}
	k := invocationKey{runID, invocationID}
	inv, ok := s.invocations[k]
	if !ok || (inv.Status != storage.ToolInvocationRunning && inv.Status != storage.ToolInvocationRetry && inv.Status != storage.ToolInvocationUnknown) {
		return errors.New("tool invocation is no longer in a writable state")
	}
	if write != nil {
		k := commandKey{inv.SessionID, inv.ExecutionID}
		files := s.changeSet(k)
		remaining := taskdiff.MaxBaselineBytes
		for _, e := range files {
			remaining -= len(e.Baseline)
		}
		files[write.Path] = taskdiff.Fold(files[write.Path], *write, remaining)
	}
	inv.Status = status
	inv.Output = cloneRaw(output)
	inv.UpdatedAt = time.Now()
	if status != storage.ToolInvocationWaiting {
		s.appendEventLocked(inv.SessionID, event, inv.UpdatedAt)
	}
	s.invocations[k] = inv
	return nil
}

func (s *SessionStore) ResolveToolInvocation(_ context.Context, sessionID, runID, invocationID, resolution string, output, event json.RawMessage) error {
	if resolution != storage.ToolInvocationRetry && resolution != storage.ToolInvocationSkipped && resolution != storage.ToolInvocationResolved {
		return fmt.Errorf("unsupported tool invocation resolution %q", resolution)
	}
	if resolution != storage.ToolInvocationRetry && (!json.Valid(output) || !json.Valid(event)) {
		return errors.New("resolved tool invocation output must be valid JSON")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := invocationKey{runID, invocationID}
	inv, ok := s.invocations[k]
	if !ok || inv.SessionID != sessionID || inv.Status != storage.ToolInvocationUnknown {
		return errors.New("tool invocation is not awaiting recovery")
	}
	inv.Status = resolution
	if resolution != storage.ToolInvocationRetry {
		s.appendEventLocked(inv.SessionID, event, time.Now())
	}
	if len(output) > 0 {
		inv.Output = cloneRaw(output)
	}
	inv.UpdatedAt = time.Now()
	s.invocations[k] = inv
	return nil
}

func (s *SessionStore) TurnResult(_ context.Context, sessionID, executionID string) (storage.TurnResult, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.turnResults[commandKey{sessionID, executionID}]
	return r, ok, nil
}

func (s *SessionStore) saveTurnResultLocked(result storage.TurnResult) {
	s.turnResults[commandKey{result.SessionID, result.ExecutionID}] = result
	if !storage.IsTerminal(result.Status) {
		return
	}
	s.recordLocked(result.SessionID, result.ExecutionID, result.Status, result.UpdatedAt)
	key := commandKey{result.SessionID, result.ExecutionID}
	for path, e := range s.changes[key] {
		if !e.Visible() {
			delete(s.changes[key], path)
			continue
		}
		e.Baseline = ""
		s.changes[key][path] = e
	}
	for k, inv := range s.invocations {
		if inv.SessionID == result.SessionID && inv.ExecutionID == result.ExecutionID {
			if uncertain(inv) {
				s.changeSet(key)[""] = taskdiff.Entry{}
			}
			delete(s.invocations, k)
		}
	}
	if b := s.budgets[result.ExecutionID]; b != nil && b.sessionID == result.SessionID {
		delete(s.budgets, result.ExecutionID)
	}
}

func (s *SessionStore) AmendPausedTurn(ctx context.Context, expected storage.QueuedTurn, request json.RawMessage, d storage.DocumentMutation) error {
	if expected.Status != storage.QueuedTurnPaused || !json.Valid(request) || d.Mutate == nil || d.Namespace == "" || d.Key == "" {
		return storage.ErrCheckpointConflict
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	list := s.queue[expected.SessionID]
	for i, row := range list {
		if row.QueueID != expected.QueueID || row.ExecutionID != expected.ExecutionID || row.Status != expected.Status || !row.UpdatedAt.Equal(expected.UpdatedAt) || !bytes.Equal(row.Request, expected.Request) {
			continue
		}
		if _, _, err := s.mutateDocumentLocked(expected.SessionID, d.Namespace, d.Key, "", d.Mutate, d.Event); err != nil {
			return err
		}
		list[i].Request = cloneRaw(request)
		list[i].UpdatedAt = time.Now()
		return nil
	}
	return storage.ErrCheckpointConflict
}

func (s *SessionStore) FinishManualCompaction(ctx context.Context, id, execution string, version int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	k := docKey{id, storage.CompactionNamespace, storage.PendingCompaction}
	doc := s.docs[k]
	var owner struct {
		ExecutionID string `json:"execution_id"`
	}
	if doc == nil || doc.Version != version || json.Unmarshal(doc.Data, &owner) != nil || owner.ExecutionID != execution {
		return storage.ErrDocumentConflict
	}
	if b := s.budgets[execution]; b != nil && b.sessionID != id {
		return storage.ErrCheckpointConflict
	}
	delete(s.docs, k)
	delete(s.budgets, execution)
	return nil
}

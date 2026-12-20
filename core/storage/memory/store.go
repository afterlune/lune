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

	"github.com/afterlune/lune/core/storage"
)

type resumeKey struct{ sessionID, runID, invocationID, callID string }
type invocationKey struct{ runID, invocationID string }
type commandKey struct{ sessionID, id string }
type submissionKey struct{ sessionID, submissionID string }
type resumeEntry struct {
	input    storage.GraphResumeInput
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
	res       map[int64]*storage.TokenReservation
	actual    map[int64]int64
	reserved  map[int64]int64
}

// SessionStore is a thread-safe in-memory implementation of storage.SessionStore.
type SessionStore struct {
	mu          sync.Mutex
	sessions    map[string]storage.Snapshot
	docs        map[docKey]*storage.Document
	docReceipts map[receiptKey]bool
	goals       map[string]*storage.Goal
	goalUsage   map[string]bool
	resume      map[resumeKey]*resumeEntry
	drafts      map[resumeKey][]byte
	queue       map[string][]storage.QueuedTurn
	submissions map[submissionKey]submissionEntry
	events      map[string][]storage.RuntimeEvent
	eventSeq    int64
	budgets     map[string]*budgetEntry
	invocations map[invocationKey]storage.ToolInvocation
	turnResults map[commandKey]storage.TurnResult
	commands    map[commandKey]storage.CommandRecord
}

var _ storage.SessionStore = (*SessionStore)(nil)

// NewSessionStore creates a new empty in-memory SessionStore.
func NewSessionStore() *SessionStore {
	return &SessionStore{
		sessions:    make(map[string]storage.Snapshot),
		docs:        make(map[docKey]*storage.Document),
		docReceipts: make(map[receiptKey]bool),
		goals:       make(map[string]*storage.Goal),
		goalUsage:   make(map[string]bool),
		resume:      make(map[resumeKey]*resumeEntry),
		drafts:      make(map[resumeKey][]byte),
		queue:       make(map[string][]storage.QueuedTurn),
		submissions: make(map[submissionKey]submissionEntry),
		events:      make(map[string][]storage.RuntimeEvent),
		budgets:     make(map[string]*budgetEntry),
		invocations: make(map[invocationKey]storage.ToolInvocation),
		turnResults: make(map[commandKey]storage.TurnResult),
		commands:    make(map[commandKey]storage.CommandRecord),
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

func (s *SessionStore) mutateSessionMapLocked(id, workspace string, touch bool, fn func(map[string]any) error) error {
	sn, ok := s.sessions[id]
	if !ok || sn.Workspace != workspace {
		return storage.ErrNotFound
	}
	var m map[string]any
	if err := json.Unmarshal(sn.Data, &m); err != nil {
		return err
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
	return s.mutateSessionMapLocked(id, workspace, true, func(m map[string]any) error { m["title"] = title; return nil })
}

func (s *SessionStore) SetArchived(_ context.Context, id, workspace string, archived bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mutateSessionMapLocked(id, workspace, true, func(m map[string]any) error { m["archived"] = archived; return nil })
}

func (s *SessionStore) Delete(_ context.Context, id, workspace string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sn, ok := s.sessions[id]
	if !ok || sn.Workspace != workspace {
		return false, nil
	}
	delete(s.sessions, id)
	delete(s.queue, id)
	delete(s.events, id)
	delete(s.goals, id)
	for k := range s.docs {
		if k.sessionID == id {
			delete(s.docs, k)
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
	for k := range s.drafts {
		if k.sessionID == id {
			delete(s.drafts, k)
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
	for k := range s.turnResults {
		if k.sessionID == id {
			delete(s.turnResults, k)
		}
	}
	for k := range s.commands {
		if k.sessionID == id {
			delete(s.commands, k)
		}
	}
	return true, nil
}

func (s *SessionStore) UpdateHistory(ctx context.Context, id, workspace string, history json.RawMessage) error {
	return s.UpdateConversation(ctx, id, workspace, history, json.RawMessage("null"), "", nil)
}

func (s *SessionStore) UpdateConversation(_ context.Context, id, workspace string, history, modelContext json.RawMessage, contextKey string, agentContext json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mutateSessionMapLocked(id, workspace, true, func(m map[string]any) error {
		var h any
		if err := json.Unmarshal(history, &h); err != nil {
			return err
		}
		m["history"] = h
		var mc any
		if len(modelContext) > 0 && json.Valid(modelContext) {
			_ = json.Unmarshal(modelContext, &mc)
		}
		m["modelContext"] = mc
		m["modelContextKey"] = contextKey
		if len(agentContext) > 0 && json.Valid(agentContext) {
			var ac any
			if err := json.Unmarshal(agentContext, &ac); err == nil {
				m["agentContext"] = ac
			}
		} else {
			delete(m, "agentContext")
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
		if !includeArchived {
			var meta struct{ Archived bool }
			_ = json.Unmarshal(sn.Data, &meta)
			if meta.Archived {
				continue
			}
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
		var meta struct {
			Title    string
			Archived bool
		}
		_ = json.Unmarshal(sn.Data, &meta)
		out = append(out, storage.IndexEntry{ID: sn.ID, UpdatedAt: sn.UpdatedAt, Title: meta.Title, Archived: meta.Archived})
	}
	return out, nil
}

func (s *SessionStore) ListIDsPage(_ context.Context, workspace string, offset, limit int, includeArchived bool) ([]string, error) {
	list, err := s.ListPage(context.Background(), workspace, offset, limit, includeArchived)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(list))
	for i, sn := range list {
		ids[i] = sn.ID
	}
	return ids, nil
}

func (s *SessionStore) UpdateSettings(_ context.Context, id, workspace string, settings json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mutateSessionMapLocked(id, workspace, true, func(m map[string]any) error {
		var v any
		if err := json.Unmarshal(settings, &v); err != nil {
			return err
		}
		m["settings"] = v
		return nil
	})
}

func (s *SessionStore) mutateField(id, workspace, field string, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mutateSessionMapLocked(id, workspace, false, func(m map[string]any) error {
		var raw json.RawMessage
		if existing, ok := m[field]; ok {
			b, err := json.Marshal(existing)
			if err != nil {
				return err
			}
			raw = b
		} else {
			raw = json.RawMessage("null")
		}
		next, err := mutate(raw)
		if err != nil {
			return err
		}
		var v any
		if err := json.Unmarshal(next, &v); err != nil {
			return err
		}
		m[field] = v
		return nil
	})
}

func (s *SessionStore) ModifyUsage(_ context.Context, id, workspace string, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	return s.mutateField(id, workspace, "usage", mutate)
}

func (s *SessionStore) ResetTaskUsage(_ context.Context, id, workspace string) error {
	return s.mutateField(id, workspace, "usage", func(raw json.RawMessage) (json.RawMessage, error) {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil || m == nil {
			return json.RawMessage(`{"task":{"inputTokens":0,"outputTokens":0,"totalTokens":0}}`), nil
		}
		m["task"] = map[string]any{"inputTokens": 0, "outputTokens": 0, "totalTokens": 0}
		return json.Marshal(m)
	})
}

func (s *SessionStore) ModifyApprovals(_ context.Context, id, workspace string, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	return s.mutateField(id, workspace, "approvals", mutate)
}

func (s *SessionStore) ModifyPathGrants(_ context.Context, id, workspace string, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	return s.mutateField(id, workspace, "pathGrants", mutate)
}

func (s *SessionStore) ForkPausedTask(_ context.Context, _, _, _, forkSessionID, _, forkExecutionID, forkQueueID string, request, event json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.queue[forkSessionID] = append(s.queue[forkSessionID], storage.QueuedTurn{
		SessionID: forkSessionID, QueueID: forkQueueID, Position: 1, ExecutionID: forkExecutionID,
		Request: cloneRaw(request), Status: storage.QueuedTurnQueued, CreatedAt: now, UpdatedAt: now,
	})
	if len(event) > 0 {
		s.appendEventLocked(forkSessionID, event, now)
	}
	return nil
}

func (s *SessionStore) Goal(_ context.Context, sessionID string) (*storage.Goal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.goals[sessionID]
	if g == nil {
		return nil, nil
	}
	cp := *g
	return &cp, nil
}

func (s *SessionStore) ModifyGoal(_ context.Context, sessionID, requestKey string, mutate func(*storage.Goal) (*storage.Goal, error), event func(*storage.Goal) json.RawMessage) (*storage.Goal, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.goals[sessionID]
	if requestKey != "" {
		if prev == nil {
			return nil, false, nil
		}
		uk := prev.ID + "\x00" + requestKey
		if s.goalUsage[uk] {
			cp := *prev
			return &cp, false, nil
		}
		s.goalUsage[uk] = true
	}
	var prevCopy *storage.Goal
	if prev != nil {
		cp := *prev
		prevCopy = &cp
	}
	next, err := mutate(prevCopy)
	if err != nil {
		return nil, false, err
	}
	if next == nil {
		delete(s.goals, sessionID)
	} else {
		cp := *next
		s.goals[sessionID] = &cp
	}
	if event != nil {
		if payload := event(next); len(payload) > 0 {
			s.appendEventLocked(sessionID, payload, time.Now())
		}
	}
	return next, true, nil
}

func (s *SessionStore) PutGraphResumeInput(_ context.Context, sessionID string, input storage.GraphResumeInput) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := resumeKey{sessionID, input.RunID, input.InvocationID, input.CallID}
	d := sha256.Sum256(input.Payload)
	if existing, ok := s.resume[k]; ok {
		if existing.digest != d {
			return false, storage.ErrSubmissionConflict
		}
		return false, nil
	}
	input.Payload = cloneBytes(input.Payload)
	s.resume[k] = &resumeEntry{input: input, digest: d}
	return true, nil
}

func (s *SessionStore) AdmitToolApproval(ctx context.Context, sessionID, workspace, _ string, input storage.GraphResumeInput, mutate func(json.RawMessage) (json.RawMessage, error)) (bool, error) {
	inserted, err := s.PutGraphResumeInput(ctx, sessionID, input)
	if err != nil || !inserted || mutate == nil {
		return inserted, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.mutateSessionMapLocked(sessionID, workspace, false, func(m map[string]any) error {
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		next, err := mutate(b)
		if err != nil {
			return err
		}
		var nm map[string]any
		if err := json.Unmarshal(next, &nm); err != nil {
			return err
		}
		for k := range m {
			delete(m, k)
		}
		for k, v := range nm {
			m[k] = v
		}
		return nil
	})
	return inserted, err
}

func (s *SessionStore) GraphResumeInputs(_ context.Context, sessionID, runID string) ([]storage.GraphResumeInput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.GraphResumeInput
	for k, e := range s.resume {
		if k.sessionID == sessionID && k.runID == runID && !e.consumed {
			cp := e.input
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

func (s *SessionStore) MarkGraphResumeInputConsumed(_ context.Context, sessionID string, input storage.GraphResumeInput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.resume[resumeKey{sessionID, input.RunID, input.InvocationID, input.CallID}]; ok {
		e.consumed = true
	}
	return nil
}

func (s *SessionStore) DeleteGraphResumeInput(_ context.Context, sessionID string, input storage.GraphResumeInput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.resume, resumeKey{sessionID, input.RunID, input.InvocationID, input.CallID})
	return nil
}

func (s *SessionStore) DeleteGraphResumeInputs(_ context.Context, sessionID, runID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.resume {
		if k.sessionID == sessionID && k.runID == runID {
			delete(s.resume, k)
		}
	}
	return nil
}

func (s *SessionStore) HasGraphResumeInput(_ context.Context, sessionID, runID, invocationID, callID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.resume[resumeKey{sessionID, runID, invocationID, callID}]
	return ok, nil
}

func (s *SessionStore) SaveUserQuestionDraft(_ context.Context, sessionID, runID, invocationID, callID string, payload []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drafts[resumeKey{sessionID, runID, invocationID, callID}] = cloneBytes(payload)
	return nil
}

func (s *SessionStore) UserQuestionDraft(_ context.Context, sessionID, runID, invocationID, callID string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneBytes(s.drafts[resumeKey{sessionID, runID, invocationID, callID}]), nil
}

func (s *SessionStore) DeleteUserQuestionDraft(_ context.Context, sessionID, runID, invocationID, callID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.drafts, resumeKey{sessionID, runID, invocationID, callID})
	return nil
}

func (s *SessionStore) enqueueLocked(queued storage.QueuedTurn, event json.RawMessage) (storage.QueuedTurn, int64) {
	now := time.Now()
	list := s.queue[queued.SessionID]
	var maxPos int64
	for _, q := range list {
		if q.Position > maxPos {
			maxPos = q.Position
		}
	}
	queued.Position = maxPos + 1
	if queued.Status == "" {
		queued.Status = storage.QueuedTurnQueued
	}
	queued.CreatedAt, queued.UpdatedAt = now, now
	queued.Request = cloneRaw(queued.Request)
	s.queue[queued.SessionID] = append(list, queued)
	var cursor int64
	if len(event) > 0 {
		cursor = s.appendEventLocked(queued.SessionID, event, now)
	}
	return queued, cursor
}

func (s *SessionStore) EnqueueTurn(_ context.Context, queued storage.QueuedTurn, event json.RawMessage) (storage.QueuedTurn, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q, c := s.enqueueLocked(queued, event)
	return q, c, nil
}

func (s *SessionStore) TurnSubmission(_ context.Context, sessionID, submissionID string, digest []byte) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.submissions[submissionKey{sessionID, submissionID}]
	if !ok {
		return nil, false, nil
	}
	if !bytes.Equal(e.digest, digest) {
		return nil, false, storage.ErrSubmissionConflict
	}
	return cloneBytes(e.result), true, nil
}

func (s *SessionStore) EnqueueTurnIdempotent(_ context.Context, queued storage.QueuedTurn, event json.RawMessage, submissionID string, digest []byte, encodeResult func(storage.QueuedTurn) ([]byte, error)) (storage.QueuedTurn, int64, []byte, bool, error) {
	return s.EnqueueTurnIdempotentWithAnalysis(context.Background(), queued, event, submissionID, digest, encodeResult, nil)
}

func (s *SessionStore) EnqueueTurnIdempotentWithAnalysis(_ context.Context, queued storage.QueuedTurn, event json.RawMessage, submissionID string, digest []byte, encodeResult func(storage.QueuedTurn) ([]byte, error), analysis json.RawMessage) (storage.QueuedTurn, int64, []byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sk := submissionKey{queued.SessionID, submissionID}
	if existing, ok := s.submissions[sk]; ok {
		if !bytes.Equal(existing.digest, digest) {
			return storage.QueuedTurn{}, 0, nil, false, storage.ErrSubmissionConflict
		}
		return storage.QueuedTurn{}, 0, cloneBytes(existing.result), true, nil
	}
	if len(analysis) > 0 && json.Valid(analysis) {
		if sn, ok := s.sessions[queued.SessionID]; ok {
			var m map[string]any
			if json.Unmarshal(sn.Data, &m) == nil {
				var a any
				if json.Unmarshal(analysis, &a) == nil {
					m["analysis"] = a
					if b, err := json.Marshal(m); err == nil {
						sn.Data = b
						s.sessions[queued.SessionID] = sn
					}
				}
			}
		}
	}
	q, c := s.enqueueLocked(queued, event)
	var encoded []byte
	if encodeResult != nil {
		var err error
		encoded, err = encodeResult(q)
		if err != nil {
			return storage.QueuedTurn{}, 0, nil, false, err
		}
	}
	s.submissions[sk] = submissionEntry{digest: cloneBytes(digest), result: cloneBytes(encoded)}
	return q, c, cloneBytes(encoded), false, nil
}

func (s *SessionStore) ReplaceHistoryAndEnqueueTurn(ctx context.Context, queued storage.QueuedTurn, workspace string, event json.RawMessage, submissionID string, submissionDigest []byte, _ string, history json.RawMessage, encodeResult func(storage.QueuedTurn) ([]byte, error)) (storage.QueuedTurn, int64, []byte, bool, error) {
	if err := s.UpdateHistory(ctx, queued.SessionID, workspace, history); err != nil {
		return storage.QueuedTurn{}, 0, nil, false, err
	}
	return s.EnqueueTurnIdempotent(ctx, queued, event, submissionID, submissionDigest, encodeResult)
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
			list[i].Status = storage.QueuedTurnActive
			list[i].UpdatedAt = time.Now()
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
	list := s.queue[sessionID]
	out := make([]storage.QueuedTurn, len(list))
	for i, q := range list {
		q.Request = cloneRaw(q.Request)
		out[i] = q
	}
	return out, nil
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
			list[i].Status = status
			list[i].UpdatedAt = time.Now()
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
			list[i].Status = status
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

func (s *SessionStore) PauseQueuedTurn(ctx context.Context, sessionID, queueID, executionID, status string, event json.RawMessage) (int64, error) {
	return s.PauseQueuedTurnWithReason(ctx, sessionID, queueID, executionID, status, "", event, nil)
}

func (s *SessionStore) PauseQueuedTurnWithReason(_ context.Context, sessionID, queueID, executionID, status, budgetReason string, event, modelFailure json.RawMessage) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	list := s.queue[sessionID]
	for i := range list {
		if list[i].QueueID == queueID {
			list[i].Status = storage.QueuedTurnPaused
			list[i].UpdatedAt = now
		}
	}
	s.turnResults[commandKey{sessionID, executionID}] = storage.TurnResult{
		SessionID: sessionID, ExecutionID: executionID, Status: status,
		ModelFailure: cloneRaw(modelFailure), BudgetReason: budgetReason, UpdatedAt: now,
	}
	if len(event) > 0 {
		return s.appendEventLocked(sessionID, event, now), nil
	}
	return 0, nil
}

func (s *SessionStore) InjectQueuedTurn(_ context.Context, parent, child storage.QueuedTurn, updatedParent, event json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	list := s.queue[parent.SessionID]
	next := list[:0]
	for _, q := range list {
		if q.QueueID == child.QueueID {
			continue
		}
		if q.QueueID == parent.QueueID {
			q.Request = cloneRaw(updatedParent)
			q.UpdatedAt = now
		}
		next = append(next, q)
	}
	s.queue[parent.SessionID] = next
	if len(event) > 0 {
		s.appendEventLocked(parent.SessionID, event, now)
	}
	return nil
}

func (s *SessionStore) CompleteQueuedTurn(_ context.Context, sessionID, queueID, executionID, status string, response, history, modelContext json.RawMessage, contextKey string, event, agentContext json.RawMessage) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	list := s.queue[sessionID]
	next := list[:0]
	for _, q := range list {
		if q.QueueID != queueID {
			next = append(next, q)
		}
	}
	s.queue[sessionID] = next
	if sn, ok := s.sessions[sessionID]; ok {
		var m map[string]any
		if json.Unmarshal(sn.Data, &m) == nil {
			if len(history) > 0 && json.Valid(history) {
				var h any
				_ = json.Unmarshal(history, &h)
				m["history"] = h
			}
			if len(modelContext) > 0 && json.Valid(modelContext) {
				var mc any
				_ = json.Unmarshal(modelContext, &mc)
				m["modelContext"] = mc
			}
			m["modelContextKey"] = contextKey
			if len(agentContext) > 0 && json.Valid(agentContext) {
				var ac any
				_ = json.Unmarshal(agentContext, &ac)
				m["agentContext"] = ac
			}
			if b, err := json.Marshal(m); err == nil {
				sn.Data = b
				sn.UpdatedAt = now
				s.sessions[sessionID] = sn
			}
		}
	}
	s.turnResults[commandKey{sessionID, executionID}] = storage.TurnResult{
		SessionID: sessionID, ExecutionID: executionID, Status: status, Response: cloneRaw(response), UpdatedAt: now,
	}
	if len(event) > 0 {
		return s.appendEventLocked(sessionID, event, now), nil
	}
	return 0, nil
}

func (s *SessionStore) DiscardQueuedTurn(_ context.Context, sessionID, queueID, executionID, status string, event json.RawMessage) (bool, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	list := s.queue[sessionID]
	found := false
	next := list[:0]
	for _, q := range list {
		if q.QueueID == queueID {
			found = true
			continue
		}
		next = append(next, q)
	}
	s.queue[sessionID] = next
	if !found {
		return false, 0, nil
	}
	s.turnResults[commandKey{sessionID, executionID}] = storage.TurnResult{
		SessionID: sessionID, ExecutionID: executionID, Status: status, UpdatedAt: now,
	}
	var c int64
	if len(event) > 0 {
		c = s.appendEventLocked(sessionID, event, now)
	}
	return true, c, nil
}

func (s *SessionStore) SetQueuedTurnStatusWithEvent(_ context.Context, sessionID, queueID, status string, event json.RawMessage) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for i := range s.queue[sessionID] {
		if s.queue[sessionID][i].QueueID == queueID {
			s.queue[sessionID][i].Status = status
			s.queue[sessionID][i].UpdatedAt = now
		}
	}
	if len(event) > 0 {
		return s.appendEventLocked(sessionID, event, now), nil
	}
	return 0, nil
}

func (s *SessionStore) CancelQueuedTurns(_ context.Context, sessionID, status string, event func(storage.QueuedTurn) json.RawMessage) ([]storage.QueuedTurn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var cancelled, kept []storage.QueuedTurn
	for _, q := range s.queue[sessionID] {
		if q.Status == storage.QueuedTurnQueued {
			cancelled = append(cancelled, q)
			s.turnResults[commandKey{sessionID, q.ExecutionID}] = storage.TurnResult{SessionID: sessionID, ExecutionID: q.ExecutionID, Status: status, UpdatedAt: now}
			if event != nil {
				if p := event(q); len(p) > 0 {
					s.appendEventLocked(sessionID, p, now)
				}
			}
		} else {
			kept = append(kept, q)
		}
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
			s.turnResults[commandKey{sessionID, executionID}] = storage.TurnResult{SessionID: sessionID, ExecutionID: executionID, Status: status, UpdatedAt: now}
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

func (s *SessionStore) ReplaceQueuedTurnAndCancelAfter(_ context.Context, sessionID, queueID, executionID string, request, updatedEvent json.RawMessage, cancelledStatus string, cancelledEvent func(storage.QueuedTurn) json.RawMessage) (storage.QueuedTurn, []storage.QueuedTurn, bool, error) {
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
	list[idx].Request = cloneRaw(request)
	list[idx].UpdatedAt = now
	if len(updatedEvent) > 0 {
		s.appendEventLocked(sessionID, updatedEvent, now)
	}
	var cancelled []storage.QueuedTurn
	for _, q := range list[idx+1:] {
		cancelled = append(cancelled, q)
		s.turnResults[commandKey{sessionID, q.ExecutionID}] = storage.TurnResult{SessionID: sessionID, ExecutionID: q.ExecutionID, Status: cancelledStatus, UpdatedAt: now}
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
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.budgets[executionID]
	if !ok {
		b = &budgetEntry{sessionID: sessionID, res: make(map[int64]*storage.TokenReservation), actual: make(map[int64]int64), reserved: make(map[int64]int64)}
		s.budgets[executionID] = b
	}
	b.limit = limit
	return nil
}

func (s *SessionStore) ReserveExecutionTokens(_ context.Context, executionID string, inputEstimate, requestedOutput int64) (storage.TokenReservation, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.budgets[executionID]
	if !ok || b.limit <= 0 {
		return storage.TokenReservation{OutputLimit: requestedOutput}, true, nil
	}
	var used int64
	for id, r := range b.reserved {
		if a, settled := b.actual[id]; settled {
			used += a
		} else {
			used += r
		}
	}
	rem := b.limit - used
	if rem < inputEstimate {
		return storage.TokenReservation{}, false, nil
	}
	avail := rem - inputEstimate
	out := requestedOutput
	limited := false
	if out <= 0 || out > avail {
		out = avail
		limited = requestedOutput > avail
	}
	b.nextID++
	id := b.nextID
	b.reserved[id] = inputEstimate + out
	return storage.TokenReservation{ID: id, OutputLimit: out, OutputWasLimited: limited}, true, nil
}

func (s *SessionStore) SettleExecutionTokens(_ context.Context, executionID string, reservationID, actualTokens int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.budgets[executionID]; ok {
		b.actual[reservationID] = actualTokens
	}
	return nil
}

func (s *SessionStore) DeleteExecutionTokenBudget(_ context.Context, executionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.budgets, executionID)
	return nil
}

func (s *SessionStore) StartToolInvocation(_ context.Context, invocation storage.ToolInvocation) (storage.ToolInvocation, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := invocationKey{invocation.RunID, invocation.InvocationID}
	if existing, ok := s.invocations[k]; ok {
		return existing, false, nil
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
	var out []storage.ToolInvocation
	for _, inv := range s.invocations {
		if inv.SessionID == sessionID && (executionID == "" || inv.ExecutionID == executionID) &&
			(inv.Status == storage.ToolInvocationRunning || inv.Status == storage.ToolInvocationUnknown || inv.Status == storage.ToolInvocationRetry) {
			out = append(out, inv)
		}
	}
	return out, nil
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

func (s *SessionStore) SaveToolInvocationOutput(_ context.Context, runID, invocationID, status string, output json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := invocationKey{runID, invocationID}
	if inv, ok := s.invocations[k]; ok {
		inv.Status = status
		inv.Output = cloneRaw(output)
		inv.UpdatedAt = time.Now()
		s.invocations[k] = inv
	}
	return nil
}

func (s *SessionStore) ResolveToolInvocation(_ context.Context, sessionID, runID, invocationID, resolution string, output json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := invocationKey{runID, invocationID}
	inv, ok := s.invocations[k]
	if !ok || inv.SessionID != sessionID {
		return storage.ErrNotFound
	}
	inv.Status = resolution
	if len(output) > 0 {
		inv.Output = cloneRaw(output)
	}
	s.invocations[k] = inv
	return nil
}

func (s *SessionStore) DeleteToolInvocationsForSession(_ context.Context, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, inv := range s.invocations {
		if inv.SessionID == sessionID {
			delete(s.invocations, k)
		}
	}
	return nil
}

func (s *SessionStore) TurnResult(_ context.Context, sessionID, executionID string) (storage.TurnResult, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.turnResults[commandKey{sessionID, executionID}]
	return r, ok, nil
}

func (s *SessionStore) SaveCommand(_ context.Context, record storage.CommandRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commands[commandKey{record.Info.SessionID, record.Info.ID}] = record
	return nil
}

func (s *SessionStore) GetCommand(_ context.Context, sessionID, id string) (storage.CommandRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.commands[commandKey{sessionID, id}]
	if !ok {
		return storage.CommandRecord{}, storage.ErrNotFound
	}
	return r, nil
}

func (s *SessionStore) ListCommands(_ context.Context, sessionID, executionID string) ([]storage.CommandRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.CommandRecord
	for _, r := range s.commands {
		if r.Info.SessionID == sessionID && (executionID == "" || r.Info.ExecutionID == executionID) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *SessionStore) InterruptCommands(context.Context) error { return nil }

func (s *SessionStore) DeleteCommands(_ context.Context, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.commands {
		if k.sessionID == sessionID {
			delete(s.commands, k)
		}
	}
	return nil
}

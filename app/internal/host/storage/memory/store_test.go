package memory

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func TestSessionAndDocumentStore(t *testing.T) {
	ctx := context.Background()
	s := NewSessionStore()
	defer s.Close()

	if err := s.Create(ctx, storage.Snapshot{ID: "s1", Workspace: "ws", Data: json.RawMessage(`{"title":"hello"}`)}); err != nil {
		t.Fatal(err)
	}
	doc, changed, err := s.MutateDocument(ctx, "s1", "ext.test", "k1", "rc1",
		func(*storage.Document) (*storage.Document, error) {
			return &storage.Document{Data: json.RawMessage(`{"v":1}`)}, nil
		},
		func(*storage.Document) json.RawMessage {
			return json.RawMessage(`{"kind":"extension"}`)
		},
	)
	if err != nil || !changed || doc.Version != 1 {
		t.Fatalf("mutate failed: doc=%+v changed=%v err=%v", doc, changed, err)
	}
	_, changed, err = s.MutateDocument(ctx, "s1", "ext.test", "k1", "rc1",
		func(*storage.Document) (*storage.Document, error) {
			t.Fatal("duplicate receipt must not re-run mutate")
			return nil, nil
		}, nil,
	)
	if err != nil || changed {
		t.Fatalf("expected idempotent no-op, got changed=%v err=%v", changed, err)
	}
	if deleted, err := s.Delete(ctx, "s1", "ws"); err != nil || !deleted {
		t.Fatalf("delete failed: deleted=%v err=%v", deleted, err)
	}
	if docs, err := s.ListDocuments(ctx, "s1", "ext.test"); err != nil || len(docs) != 0 {
		t.Fatalf("expected empty docs after delete, got %+v err=%v", docs, err)
	}
}

func TestSessionSnakeCaseFieldsAndOwnershipGroups(t *testing.T) {
	ctx := context.Background()
	s := NewSessionStore()
	defer s.Close()

	if err := s.Create(ctx, storage.Snapshot{ID: "s2", Workspace: "ws", Data: json.RawMessage(`{"title":"keep","usage_requests":[{"id":"r0"}],"settings":{"model_profile":"main"},"history":[{"role":"user"}]}`)}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateConversation(ctx, "s2", "ws", json.RawMessage(`[{"role":"user"},{"role":"assistant"}]`), json.RawMessage(`[{"mc":1}]`), "ctx-key", json.RawMessage(`{"ac":1}`)); err != nil {
		t.Fatal(err)
	}
	sn, err := s.Get(ctx, "s2", "ws")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(sn.Data, &m); err != nil {
		t.Fatal(err)
	}
	if m["model_context_key"] != "ctx-key" || m["model_context"] == nil || m["agent_context"] == nil {
		t.Fatalf("expected snake_case conversation fields, got %s", sn.Data)
	}
	if _, bad := m["modelContext"]; bad {
		t.Fatalf("unexpected camelCase field in %s", sn.Data)
	}
	if _, bad := m["agentContext"]; bad {
		t.Fatalf("unexpected camelCase field in %s", sn.Data)
	}

	// Whole-group replacement: omitted usage_requests becomes null, title preserved.
	if err := s.ModifyUsage(ctx, "s2", "ws", func(json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"task_usage":{"total_tokens":5},"session_usage":{"total_tokens":10},"title":"must-ignore"}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ResetTaskUsage(ctx, "s2", "ws"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.EnqueueTurn(ctx, storage.QueuedTurn{
		SessionID: "s2", QueueID: "q1", ExecutionID: "exec-1", Status: storage.QueuedTurnPaused,
		Request: json.RawMessage(`{}`),
	}, json.RawMessage(`{"kind":"task_queued"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AdmitToolApproval(ctx, "s2", "ws", "exec-1", storage.ResumeInput{
		RunID: "r1", InvocationID: "i1", CallID: "c1", Payload: []byte(`"allow"`),
	}, func(json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"approvals":[{"tool":"echo"}],"path_grants":[{"path":"/ext","access":"read"}],"title":"must-ignore"}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	sn, err = s.Get(ctx, "s2", "ws")
	if err != nil {
		t.Fatal(err)
	}
	m = nil
	if err := json.Unmarshal(sn.Data, &m); err != nil {
		t.Fatal(err)
	}
	if m["title"] != "keep" {
		t.Fatalf("ownership group mutation clobbered title: %s", sn.Data)
	}
	if ur, exists := m["usage_requests"]; !exists || ur != nil {
		t.Fatalf("omitted usage_requests should be written as null, got exists=%t val=%#v (%s)", exists, ur, sn.Data)
	}
	if su, _ := m["session_usage"].(map[string]any); su["total_tokens"] != float64(10) {
		t.Fatalf("session_usage missing or altered: %s", sn.Data)
	}
	if tu, _ := m["task_usage"].(map[string]any); len(tu) != 0 {
		t.Fatalf("task_usage not reset: %s", sn.Data)
	}
	if ap, _ := m["approvals"].([]any); len(ap) != 1 {
		t.Fatalf("approvals missing: %s", sn.Data)
	}
	if pg, _ := m["path_grants"].([]any); len(pg) != 1 {
		t.Fatalf("path_grants missing: %s", sn.Data)
	}
}

func TestAdmitToolApprovalAtomicRollbackAndRetry(t *testing.T) {
	ctx := context.Background()
	s := NewSessionStore()
	defer s.Close()

	if err := s.Create(ctx, storage.Snapshot{ID: "s1", Workspace: "ws", Data: json.RawMessage(`{"title":"keep"}`)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.EnqueueTurn(ctx, storage.QueuedTurn{
		SessionID: "s1", QueueID: "q1", ExecutionID: "exec-1", Status: storage.QueuedTurnPaused,
		Request: json.RawMessage(`{}`),
	}, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	in := storage.ResumeInput{RunID: "r1", InvocationID: "i1", CallID: "c1", Payload: []byte(`"allow"`)}

	// Wrong workspace must not persist the approval input.
	if inserted, err := s.AdmitToolApproval(ctx, "s1", "other-ws", "exec-1", in, func(json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"approvals":[{"tool":"bad"}]}`), nil
	}); err == nil || inserted {
		t.Fatalf("wrong workspace = (%t, %v), want (false, err)", inserted, err)
	}
	if has, err := s.HasResumeInput(ctx, "s1", "r1", "i1", "c1"); err != nil || has {
		t.Fatalf("approval input leaked on wrong workspace: has=%t err=%v", has, err)
	}

	// Callback error must roll back both the approval input and session mutation.
	boom := errors.New("grant boom")
	if inserted, err := s.AdmitToolApproval(ctx, "s1", "ws", "exec-1", in, func(json.RawMessage) (json.RawMessage, error) {
		return nil, boom
	}); !errors.Is(err, boom) || inserted {
		t.Fatalf("callback error = (%t, %v), want (false, boom)", inserted, err)
	}
	if has, err := s.HasResumeInput(ctx, "s1", "r1", "i1", "c1"); err != nil || has {
		t.Fatalf("approval input leaked on callback error: has=%t err=%v", has, err)
	}

	// Retrying with the exact same payload must succeed and run mutate.
	calls := 0
	inserted, err := s.AdmitToolApproval(ctx, "s1", "ws", "exec-1", in, func(json.RawMessage) (json.RawMessage, error) {
		calls++
		return json.RawMessage(`{"approvals":[{"tool":"echo"}],"path_grants":null}`), nil
	})
	if err != nil || !inserted || calls != 1 {
		t.Fatalf("retry = (%t, %v) calls=%d, want (true, nil) calls=1", inserted, err, calls)
	}
	// Duplicate retry after commit is an idempotent no-op.
	inserted, err = s.AdmitToolApproval(ctx, "s1", "ws", "exec-1", in, func(json.RawMessage) (json.RawMessage, error) {
		calls++
		return json.RawMessage(`{}`), nil
	})
	if err != nil || inserted || calls != 1 {
		t.Fatalf("idempotent retry = (%t, %v) calls=%d, want (false, nil) calls=1", inserted, err, calls)
	}
}

func TestAdmitToolApprovalRejectsStaleExecution(t *testing.T) {
	ctx := context.Background()
	s := NewSessionStore()
	defer s.Close()

	if err := s.Create(ctx, storage.Snapshot{ID: "s1", Workspace: "ws", Data: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	in := storage.ResumeInput{RunID: "r1", InvocationID: "i1", CallID: "c1", Payload: []byte(`"allow"`)}
	called := false
	mutate := func(json.RawMessage) (json.RawMessage, error) {
		called = true
		return json.RawMessage(`{"approvals":[{"tool":"echo"}]}`), nil
	}

	// Missing execution.
	if _, err := s.AdmitToolApproval(ctx, "s1", "ws", "missing", in, mutate); err == nil || called {
		t.Fatalf("missing execution allowed: err=%v called=%t", err, called)
	}
	// Non-resume queued turn is not pending for approval.
	if _, _, err := s.EnqueueTurn(ctx, storage.QueuedTurn{
		SessionID: "s1", QueueID: "q1", ExecutionID: "non-resume", Status: storage.QueuedTurnQueued,
		Request: json.RawMessage(`{"resume":false}`),
	}, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AdmitToolApproval(ctx, "s1", "ws", "non-resume", in, mutate); err == nil || called {
		t.Fatalf("non-resume queued turn allowed: err=%v called=%t", err, called)
	}
	if has, err := s.HasResumeInput(ctx, "s1", "r1", "i1", "c1"); err != nil || has {
		t.Fatalf("stale approval persisted resume input: has=%t err=%v", has, err)
	}

	// Queued turn with resume=true is accepted.
	if _, _, err := s.EnqueueTurn(ctx, storage.QueuedTurn{
		SessionID: "s1", QueueID: "q2", ExecutionID: "resume-ok", Status: storage.QueuedTurnQueued,
		Request: json.RawMessage(`{"resume":true}`),
	}, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if inserted, err := s.AdmitToolApproval(ctx, "s1", "ws", "resume-ok", in, mutate); err != nil || !inserted || !called {
		t.Fatalf("resume queued turn rejected: inserted=%t err=%v called=%t", inserted, err, called)
	}
}

func TestCompleteQueuedTurnClearsStaleAndDuplicateContext(t *testing.T) {
	ctx := context.Background()
	s := NewSessionStore()
	defer s.Close()

	if err := s.Create(ctx, storage.Snapshot{
		ID: "s1", Workspace: "ws",
		Data: json.RawMessage(`{"history":["old"],"model_context":["stale-mc"],"model_context_key":"old-key","agent_context":{"stale":true}}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.EnqueueTurn(ctx, storage.QueuedTurn{
		SessionID: "s1", QueueID: "q1", ExecutionID: "e1", Status: storage.QueuedTurnActive, Request: json.RawMessage(`{}`),
	}, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	// Empty modelContext and agentContext must overwrite stale values with null.
	if _, err := s.CompleteQueuedTurn(ctx, storage.TurnCompletion{
		SessionID:   "s1",
		QueueID:     "q1",
		ExecutionID: "e1",
		Status:      "completed",
		History:     json.RawMessage(`["new"]`),
		ContextKey:  "stale-key",
		Event:       json.RawMessage(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	sn, err := s.Get(ctx, "s1", "ws")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(sn.Data, &m); err != nil {
		t.Fatal(err)
	}
	if mc, ok := m["model_context"]; !ok || mc != nil {
		t.Fatalf("expected null model_context, got ok=%t val=%#v (%s)", ok, mc, sn.Data)
	}
	if ac, ok := m["agent_context"]; !ok || ac != nil {
		t.Fatalf("expected null agent_context, got ok=%t val=%#v (%s)", ok, ac, sn.Data)
	}

	// modelContext identical to history must clear model_context and model_context_key.
	if _, _, err := s.EnqueueTurn(ctx, storage.QueuedTurn{
		SessionID: "s1", QueueID: "q2", ExecutionID: "e2", Status: storage.QueuedTurnActive, Request: json.RawMessage(`{}`),
	}, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	same := json.RawMessage(`["same"]`)
	if _, err := s.CompleteQueuedTurn(ctx, storage.TurnCompletion{
		SessionID:    "s1",
		QueueID:      "q2",
		ExecutionID:  "e2",
		Status:       "completed",
		History:      same,
		ModelContext: same,
		ContextKey:   "should-clear",
		Event:        json.RawMessage(`{}`),
		AgentContext: json.RawMessage(`{"keep":1}`),
	}); err != nil {
		t.Fatal(err)
	}
	sn, err = s.Get(ctx, "s1", "ws")
	if err != nil {
		t.Fatal(err)
	}
	m = nil
	if err := json.Unmarshal(sn.Data, &m); err != nil {
		t.Fatal(err)
	}
	if mc, ok := m["model_context"]; !ok || mc != nil {
		t.Fatalf("expected duplicate model_context cleared to null, got ok=%t val=%#v", ok, mc)
	}
	if m["model_context_key"] != "" {
		t.Fatalf("expected empty model_context_key, got %#v", m["model_context_key"])
	}
}

func TestLeaseGuardExclusivityAndRelease(t *testing.T) {
	ctx := context.Background()
	g := NewLeaseGuard()
	l1, err := g.AcquireSession(ctx, "s1")
	if err != nil {
		t.Fatalf("AcquireSession s1: %v", err)
	}
	if _, err := g.AcquireSession(ctx, "s1"); !errors.Is(err, storage.ErrSessionInUse) {
		t.Fatalf("re-acquire held session = %v, want ErrSessionInUse", err)
	}
	l2, err := g.AcquireSession(ctx, "s2")
	if err != nil {
		t.Fatalf("AcquireSession s2: %v", err)
	}
	if err := l1.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := l2.Release(ctx); err != nil {
		t.Fatal(err)
	}
	l3, err := g.AcquireSession(ctx, "s1")
	if err != nil || l3 == nil || l3 == l1 {
		t.Fatalf("re-acquire after release = (%v, %v)", l3, err)
	}
	_ = l3.Release(ctx)
}

func TestStartToolInvocationDefaultsToRunningAndForkCopiesReceipts(t *testing.T) {
	ctx := context.Background()
	s := NewSessionStore()
	defer s.Close()

	inv, inserted, err := s.StartToolInvocation(ctx, storage.ToolInvocation{
		RunID: "r1", InvocationID: "inv1", SessionID: "s1", ExecutionID: "e1", AgentID: "lead", CallID: "c1", Name: "echo",
	})
	if err != nil || !inserted || inv.Status != storage.ToolInvocationRunning {
		t.Fatalf("StartToolInvocation = (%#v, %t, %v)", inv, inserted, err)
	}
	if _, err := s.PutResumeInput(ctx, "s1", storage.ResumeInput{
		RunID: "r1", InvocationID: "inv1", CallID: "c1", Payload: []byte(`"ok"`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ForkPausedTask(ctx, "s1", "r1", "e1", "s2", "r2", "e2", "q2", "", json.RawMessage(`{}`), json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	forkedInv, err := s.GetToolInvocation(ctx, "r2", "inv1")
	if err != nil || forkedInv.SessionID != "s2" || forkedInv.ExecutionID != "e2" {
		t.Fatalf("forked invocation = (%#v, %v)", forkedInv, err)
	}
	forkedInputs, err := s.ResumeInputs(ctx, "s2", "r2")
	if err != nil || len(forkedInputs) != 0 {
		t.Fatalf("forked resume inputs = (%#v, %v)", forkedInputs, err)
	}
}

func TestPendingToolInvocationsExcludesRetryAndInjectRecordsResult(t *testing.T) {
	ctx := context.Background()
	s := NewSessionStore()
	defer s.Close()

	if _, _, err := s.StartToolInvocation(ctx, storage.ToolInvocation{
		RunID: "r1", InvocationID: "inv-retry", SessionID: "s1", ExecutionID: "e1", AgentID: "lead", CallID: "c1", Name: "echo",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkToolInvocationUnknown(ctx, "r1", "inv-retry"); err != nil {
		t.Fatal(err)
	}
	pending, err := s.PendingToolInvocations(ctx, "s1", "e1")
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending unknown = (%#v, %v), want 1", pending, err)
	}
	if err := s.ResolveToolInvocation(ctx, "s1", "r1", "inv-retry", storage.ToolInvocationRetry, nil); err != nil {
		t.Fatalf("ResolveToolInvocation retry: %v", err)
	}
	pending, err = s.PendingToolInvocations(ctx, "s1", "e1")
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending after retry resolution = (%#v, %v), want 0", pending, err)
	}

	parent := storage.QueuedTurn{
		SessionID: "s1", QueueID: "qp", ExecutionID: "ep", Status: storage.QueuedTurnActive, Request: json.RawMessage(`{"input":"p"}`),
	}
	child := storage.QueuedTurn{
		SessionID: "s1", QueueID: "qc", ExecutionID: "ec", Status: storage.QueuedTurnQueued, Request: json.RawMessage(`{"input":"c"}`),
	}
	if _, _, err := s.EnqueueTurn(ctx, parent, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.EnqueueTurn(ctx, child, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.InjectQueuedTurn(ctx, parent, child, json.RawMessage(`{"input":"p","injected":["c"]}`), json.RawMessage(`{"kind":"injected"}`)); err != nil {
		t.Fatalf("InjectQueuedTurn: %v", err)
	}
	res, ok, err := s.TurnResult(ctx, "s1", "ec")
	if err != nil || !ok || res.Status != "completed" {
		t.Fatalf("TurnResult for injected child = (%#v, %t, %v), want completed", res, ok, err)
	}
}

func TestCompleteQueuedTurnRejectsMismatchedOrMissingTurn(t *testing.T) {
	ctx := context.Background()
	s := NewSessionStore()
	defer s.Close()

	if err := s.Create(ctx, storage.Snapshot{
		ID: "s1", Workspace: "ws",
		Data: json.RawMessage(`{"history":["orig"]}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.EnqueueTurn(ctx, storage.QueuedTurn{
		SessionID: "s1", QueueID: "q1", ExecutionID: "e1", Status: storage.QueuedTurnActive, Request: json.RawMessage(`{}`),
	}, json.RawMessage(`{"kind":"queued"}`)); err != nil {
		t.Fatal(err)
	}
	cursorBefore, err := s.LatestRuntimeEventCursor(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}

	assertNoSideEffects := func(label, badExecID string) {
		t.Helper()
		sn, err := s.Get(ctx, "s1", "ws")
		if err != nil {
			t.Fatal(err)
		}
		if string(sn.Data) != `{"history":["orig"]}` {
			t.Fatalf("%s mutated session data: %s", label, sn.Data)
		}
		turns, err := s.QueuedTurns(ctx, "s1")
		if err != nil || len(turns) != 1 || turns[0].QueueID != "q1" || turns[0].ExecutionID != "e1" {
			t.Fatalf("%s mutated queue: %#v err=%v", label, turns, err)
		}
		if res, ok, err := s.TurnResult(ctx, "s1", badExecID); err != nil || ok {
			t.Fatalf("%s wrote turn result: (%#v, %t, %v)", label, res, ok, err)
		}
		cursorAfter, err := s.LatestRuntimeEventCursor(ctx, "s1")
		if err != nil || cursorAfter != cursorBefore {
			t.Fatalf("%s appended event: before=%d after=%d err=%v", label, cursorBefore, cursorAfter, err)
		}
	}

	// Wrong executionID for an existing queueID must fail with no side effects.
	if _, err := s.CompleteQueuedTurn(ctx, storage.TurnCompletion{
		SessionID:   "s1",
		QueueID:     "q1",
		ExecutionID: "wrong-exec",
		Status:      "completed",
		History:     json.RawMessage(`["bad"]`),
		Event:       json.RawMessage(`{"kind":"bad"}`),
	}); err == nil {
		t.Fatal("expected error for mismatched executionID")
	}
	assertNoSideEffects("mismatched executionID", "wrong-exec")

	// Missing queueID must fail with no side effects.
	if _, err := s.CompleteQueuedTurn(ctx, storage.TurnCompletion{
		SessionID:   "s1",
		QueueID:     "missing-q",
		ExecutionID: "e1",
		Status:      "completed",
		History:     json.RawMessage(`["bad"]`),
		Event:       json.RawMessage(`{"kind":"bad"}`),
	}); err == nil {
		t.Fatal("expected error for missing queueID")
	}
	assertNoSideEffects("missing queueID", "e1")

	// status="discarded" on an active (non-paused) turn must fail with no side effects.
	if _, err := s.CompleteQueuedTurn(ctx, storage.TurnCompletion{
		SessionID:   "s1",
		QueueID:     "q1",
		ExecutionID: "e1",
		Status:      "discarded",
		History:     json.RawMessage(`["bad"]`),
		Event:       json.RawMessage(`{"kind":"bad"}`),
	}); err == nil {
		t.Fatal("expected error when discarding active turn via CompleteQueuedTurn")
	}
	assertNoSideEffects("discard active via CompleteQueuedTurn", "e1")

	// DiscardQueuedTurn must reject active turn and mismatched executionID without side effects.
	if deleted, _, err := s.DiscardQueuedTurn(ctx, "s1", "q1", "e1", "discarded", json.RawMessage(`{"kind":"bad"}`)); err != nil || deleted {
		t.Fatalf("DiscardQueuedTurn active = (%t, %v), want (false, nil)", deleted, err)
	}
	assertNoSideEffects("DiscardQueuedTurn active", "e1")
	if deleted, _, err := s.DiscardQueuedTurn(ctx, "s1", "q1", "wrong-exec", "discarded", json.RawMessage(`{"kind":"bad"}`)); err != nil || deleted {
		t.Fatalf("DiscardQueuedTurn mismatched = (%t, %v), want (false, nil)", deleted, err)
	}
	assertNoSideEffects("DiscardQueuedTurn mismatched", "wrong-exec")

	// Transition to paused, then DiscardQueuedTurn with mismatched executionID still fails.
	if err := s.SetQueuedTurnStatus(ctx, "s1", "q1", storage.QueuedTurnPaused); err != nil {
		t.Fatal(err)
	}
	if deleted, _, err := s.DiscardQueuedTurn(ctx, "s1", "q1", "wrong-exec", "discarded", json.RawMessage(`{"kind":"bad"}`)); err != nil || deleted {
		t.Fatalf("DiscardQueuedTurn paused mismatched = (%t, %v), want (false, nil)", deleted, err)
	}
	assertNoSideEffects("DiscardQueuedTurn paused mismatched", "wrong-exec")

	// status="discarded" on a paused turn succeeds.
	if _, err := s.CompleteQueuedTurn(ctx, storage.TurnCompletion{
		SessionID:   "s1",
		QueueID:     "q1",
		ExecutionID: "e1",
		Status:      "discarded",
		Event:       json.RawMessage(`{"kind":"discarded"}`),
	}); err != nil {
		t.Fatalf("CompleteQueuedTurn discarded paused turn: %v", err)
	}
	if turns, err := s.QueuedTurns(ctx, "s1"); err != nil || len(turns) != 0 {
		t.Fatalf("expected empty queue after discarding paused turn, got %#v err=%v", turns, err)
	}
	if res, ok, err := s.TurnResult(ctx, "s1", "e1"); err != nil || !ok || res.Status != "discarded" {
		t.Fatalf("TurnResult after discarding paused turn = (%#v, %t, %v)", res, ok, err)
	}
}

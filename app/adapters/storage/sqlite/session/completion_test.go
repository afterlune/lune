package session

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
)

func seedCompletion(t *testing.T, s storage.SessionStore) storage.TurnCompletion {
	t.Helper()
	ctx := t.Context()
	data := json.RawMessage("{}")
	if err := s.Create(ctx, storage.Snapshot{ID: "s", Workspace: "ws", Data: data}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.EnqueueTurn(ctx, storage.QueuedTurn{SessionID: "s", QueueID: "q", ExecutionID: "e", Request: data}, data); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"e", "other"} {
		if _, ok, err := s.StartToolInvocation(ctx, storage.ToolInvocation{SessionID: "s", RunID: "run", ExecutionID: id, InvocationID: id, Name: "tool", CallID: id, Arguments: data}); err != nil || !ok {
			t.Fatal(err)
		}
		if err := s.SetExecutionTokenBudget(ctx, "s", id, 10); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.ReserveExecutionTokens(ctx, id, 1, 9); err != nil || !ok {
			t.Fatal(err)
		}
	}
	return storage.TurnCompletion{SessionID: "s", QueueID: "q", ExecutionID: "e", Status: "completed", History: json.RawMessage("[]"), Event: data}
}

func TestTerminalResourceContract(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, status := range []string{"completed", "failed", "cancelled", "discarded"} {
			t.Run(backend+"/"+status, func(t *testing.T) {
				ctx := t.Context()
				s := completionStore(t, backend)
				turn := seedCompletion(t, s)
				if err := s.PauseQueuedTurn(ctx, storage.TurnPause{SessionID: "s", QueueID: "q", ExecutionID: "other", BudgetReason: "", Events: []json.RawMessage{turn.Event}, ModelFailure: nil}); err == nil {
					t.Fatal("paused mismatched execution")
				}
				if _, ok, err := s.TurnResult(ctx, "s", "other"); err != nil || ok {
					t.Fatal("incorrect pause receipt", err)
				}
				if err := s.PauseQueuedTurn(ctx, storage.TurnPause{SessionID: "s", QueueID: "q", ExecutionID: "e", BudgetReason: "", Events: []json.RawMessage{turn.Event}, ModelFailure: json.RawMessage(`{"kind":"paused"}`)}); err != nil {
					t.Fatal(err)
				}
				if _, err := s.GetToolInvocationForSession(ctx, "s", "e"); err != nil {
					t.Fatal(err)
				}
				if _, ok, err := s.ReserveExecutionTokens(ctx, "e", 1, 1); err != nil || ok {
					t.Fatalf("pause released reservation: %v", err)
				}
				turn.Status = status
				turn.Event = json.RawMessage(`{"modelFailure":{"kind":"event"}}`)
				var want string
				if status == "failed" {
					want = `{"kind":"receipt"}`
					turn.ModelFailure = json.RawMessage(want)
				}
				if _, err := s.CompleteQueuedTurn(ctx, turn); err != nil {
					t.Fatal(err)
				}
				snapshot, err := s.RecoverySnapshot(ctx, "s")
				if err != nil || snapshot.Terminal["e"] != status {
					t.Fatalf("terminal receipt projection %v: %v", snapshot.Terminal, err)
				}
				clear(turn.ModelFailure)
				turn.ModelFailure = json.RawMessage(want)
				receipt, ok, err := s.TurnResult(ctx, "s", "e")
				if err != nil || !ok || string(receipt.ModelFailure) != want {
					t.Fatalf("failure=%s want %s: %v", receipt.ModelFailure, want, err)
				}
				if _, err := s.CompleteQueuedTurn(ctx, turn); err == nil {
					t.Fatal("second commit succeeded")
				}
				if _, err := s.GetToolInvocationForSession(ctx, "s", "e"); !errors.Is(err, storage.ErrNotFound) {
					t.Fatalf("stale receipt: %v", err)
				}
				if _, err := s.GetToolInvocationForSession(ctx, "s", "other"); err != nil {
					t.Fatal(err)
				}
				if _, ok, err := s.ReserveExecutionTokens(ctx, "other", 1, 1); err != nil || ok {
					t.Fatalf("unrelated budget changed: %v", err)
				}
				if err := s.SetExecutionTokenBudget(ctx, "s", "e", 10); err != nil {
					t.Fatal(err)
				}
				if _, ok, err := s.ReserveExecutionTokens(ctx, "e", 1, 9); err != nil || !ok {
					t.Fatalf("reservation survived: %v", err)
				}
			})
		}
	}
}

func TestCompletionRollback(t *testing.T) {
	for _, op := range []string{"INSERT ON turn_results", "INSERT ON turn_results WHEN NEW.model_failure IS NOT NULL", "DELETE ON tool_invocations", "DELETE ON execution_token_reservations", "DELETE ON execution_token_budgets", "INSERT ON runtime_events"} {
		t.Run(op, func(t *testing.T) {
			ctx := t.Context()
			s, _ := openTestStore(t)
			turn := seedCompletion(t, s)
			turn.Status = "failed"
			turn.ModelFailure = json.RawMessage(`{"kind":"failure"}`)
			if _, err := s.db.Exec("CREATE TRIGGER fail_completion BEFORE " + op + " BEGIN SELECT RAISE(ABORT,'injected'); END"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.CompleteQueuedTurn(ctx, turn); err == nil {
				t.Fatal("unexpected success")
			}
			for table, want := range map[string]int{"turn_results": 0, "queued_turn_inputs": 1, "tool_invocations": 2, "execution_token_budgets": 2, "execution_token_reservations": 2, "runtime_events": 1} {
				var n int
				if err := s.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != want {
					t.Fatalf("%s got %d want %d: %v", table, n, want, err)
				}
			}
			if snap, err := s.Get(ctx, "s", "ws"); err != nil || string(snap.Data) != "{}" {
				t.Fatalf("changed history: %v %v", snap, err)
			}
		})
	}
}

func completionStore(t *testing.T, backend string) storage.SessionStore {
	t.Helper()
	if backend == "sqlite" {
		s, _ := openTestStore(t)
		return s
	}
	s := memory.NewSessionStore()
	t.Cleanup(func() { s.Close() })
	return s
}

func TestDeleteSessionReleasesExecutionResources(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			s := completionStore(t, backend)
			seedCompletion(t, s)
			input := storage.ResumeInput{RunID: "run", InvocationID: "e", CallID: "c", Payload: json.RawMessage("{}")}
			if err := s.SaveCheckpoint(ctx, storage.Checkpoint{RunID: "run", ExecutionID: "e", Revision: 1, Payload: []byte("{}")}, nil); err != nil {
				t.Fatal(err)
			}
			if ok, err := s.PutResumeInput(ctx, storage.CheckpointRef{SessionID: "s", RunID: "run", ExecutionID: "e", Revision: 1}, input); err != nil || !ok {
				t.Fatalf("save reply: %v", err)
			}
			if ok, err := s.Delete(ctx, "ws", storage.SessionDeletion{ID: "s"}); err != nil || !ok {
				t.Fatalf("delete session: %v", err)
			}
			if inputs, err := s.ResumeInputs(ctx, "s", "run"); err != nil || len(inputs) != 0 {
				t.Fatalf("remaining replies: %d, %v", len(inputs), err)
			}
			// Reusing both execution IDs must allow fresh invocations and reservations.
			seedCompletion(t, s)
		})
	}
}

func seedPausedFork(t *testing.T, s storage.SessionStore) storage.PausedFork {
	t.Helper()
	ctx := t.Context()
	turn := seedCompletion(t, s)
	if err := s.PauseQueuedTurn(ctx, storage.TurnPause{SessionID: "s", QueueID: "q", ExecutionID: "e", BudgetReason: "", Events: []json.RawMessage{turn.Event}, ModelFailure: json.RawMessage(`{"kind":"paused"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCheckpoint(ctx, storage.Checkpoint{RunID: "run", ExecutionID: "e", Revision: 1, Payload: []byte("{}")}, nil); err != nil {
		t.Fatal(err)
	}
	return storage.PausedFork{
		Source:      storage.CheckpointRef{SessionID: "s", RunID: "run", ExecutionID: "e", Revision: 1},
		Session:     storage.Snapshot{ID: "fork", Workspace: "ws", Data: []byte("{}")},
		Checkpoint:  storage.Checkpoint{RunID: "fork-run", ExecutionID: "fork-exec", Revision: 1, Payload: []byte("{}")},
		TokenBudget: 17, QueueID: "fork-queue", Request: []byte(`{"resume":true}`), Event: turn.Event, ExternalWaitID: "wait", ExternalWaitOwner: "e", AnsweredEvent: turn.Event,
	}
}

func TestPausedForkRollback(t *testing.T) {
	for _, table := range []string{"execution_token_budgets", "runtime_events"} {
		t.Run(table, func(t *testing.T) {
			ctx := t.Context()
			s, _ := openTestStore(t)
			f := seedPausedFork(t, s)
			if ok, err := s.PutResumeInput(ctx, f.Source, storage.ResumeInput{RunID: "run", InvocationID: "e", CallID: "wait", Payload: []byte("true")}); err != nil || !ok {
				t.Fatalf("source reply: %v", err)
			}
			if _, err := s.db.Exec("CREATE TRIGGER reject_fork BEFORE INSERT ON " + table + " BEGIN SELECT RAISE(ABORT,'injected'); END"); err != nil {
				t.Fatal(err)
			}
			if err := s.ForkPausedTask(ctx, f); err == nil {
				t.Fatal("expected fork failure")
			}
			if _, err := s.Get(ctx, "fork", "ws"); !errors.Is(err, storage.ErrNotFound) {
				t.Fatalf("fork session after rollback: %v", err)
			}
			if _, err := s.LoadCheckpoint(ctx, "fork-run"); !errors.Is(err, storage.ErrNotFound) {
				t.Fatalf("fork checkpoint after rollback: %v", err)
			}
			for _, name := range []string{"execution_token_budgets", "tool_invocations", "resume_inputs", "queued_turn_inputs", "turn_results", "runtime_events"} {
				var n int
				if err := s.db.QueryRow("SELECT COUNT(*) FROM " + name + " WHERE session_id='fork'").Scan(&n); err != nil || n != 0 {
					t.Fatalf("%s after rollback: %d, %v", name, n, err)
				}
			}
			if _, err := s.db.Exec("DROP TRIGGER reject_fork"); err != nil {
				t.Fatal(err)
			}
			if err := s.ForkPausedTask(ctx, f); err != nil {
				t.Fatalf("retry fork: %v", err)
			}
			if row, ok, err := s.QueuedTurnByExecutionID(ctx, "fork", "fork-exec"); err != nil || !ok || row.Status != storage.QueuedTurnQueued {
				t.Fatalf("answered fork was not queued: %v", err)
			}
			if _, ok, err := s.TurnResult(ctx, "fork", "fork-exec"); err != nil || ok {
				t.Fatalf("unexpected pause receipt: %v", err)
			}
			if replies, err := s.ResumeInputs(ctx, "fork", "fork-run"); err != nil || len(replies) != 1 {
				t.Fatalf("forked replies: %d, %v", len(replies), err)
			}
		})
	}
}

func TestRejectStaleReplyAndFork(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			s := completionStore(t, backend)
			f := seedPausedFork(t, s)
			reply := storage.ResumeInput{RunID: "run", InvocationID: "e", CallID: "wait", Payload: []byte("true")}
			reject := func() {
				t.Helper()
				if ok, err := s.PutResumeInput(ctx, f.Source, reply); ok || !errors.Is(err, storage.ErrCheckpointConflict) {
					t.Fatalf("stale reply: %v %v", ok, err)
				}
				if err := s.ForkPausedTask(ctx, f); !errors.Is(err, storage.ErrCheckpointConflict) {
					t.Fatalf("stale fork: %v", err)
				}
				if inputs, err := s.ResumeInputs(ctx, "s", "run"); err != nil || len(inputs) != 0 {
					t.Fatalf("remaining replies: %d %v", len(inputs), err)
				}
				if _, err := s.Get(ctx, "fork", "ws"); !errors.Is(err, storage.ErrNotFound) {
					t.Fatalf("fork session: %v", err)
				}
			}
			if err := s.SaveCheckpoint(ctx, storage.Checkpoint{RunID: "run", ExecutionID: "e", Revision: 2, Payload: []byte("{}")}, nil); err != nil {
				t.Fatal(err)
			}
			reject()
			f.Source.Revision = 2
			if _, err := s.CompleteQueuedTurn(ctx, storage.TurnCompletion{SessionID: "s", QueueID: "q", ExecutionID: "e", Status: "discarded", Event: f.Event}); err != nil {
				t.Fatal(err)
			}
			reject()
			if err := s.DeleteCheckpoint(ctx, "run", "e", 2); err != nil {
				t.Fatal(err)
			}
			reject()
		})
	}
}

func TestInvalidTerminalModelFailure(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			s := completionStore(t, backend)
			turn := seedCompletion(t, s)
			turn.ModelFailure = json.RawMessage("{}")
			if _, err := s.CompleteQueuedTurn(t.Context(), turn); err == nil {
				t.Fatal("completed with failure")
			}
			turn.Status = "failed"
			turn.ModelFailure = json.RawMessage("{")
			if _, err := s.CompleteQueuedTurn(t.Context(), turn); err == nil {
				t.Fatal("accepted invalid JSON")
			}
			turn.ModelFailure = nil
			turn.Event = json.RawMessage(`{"modelFailure":{"kind":"ignored"}}`)
			if _, err := s.CompleteQueuedTurn(t.Context(), turn); err != nil {
				t.Fatal(err)
			}
			receipt, ok, err := s.TurnResult(t.Context(), "s", "e")
			if err != nil || !ok || len(receipt.ModelFailure) != 0 {
				t.Fatal(receipt, err)
			}
		})
	}
}

func TestDocumentAndTurnAdmission(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			s := completionStore(t, backend)
			data := json.RawMessage("{}")
			if err := s.Create(ctx, storage.Snapshot{ID: "s", Workspace: "ws", Data: data}); err != nil {
				t.Fatal(err)
			}
			q := storage.QueuedTurn{SessionID: "s", QueueID: "q", ExecutionID: "e", Request: data}
			stale := errors.New("stale")
			change := storage.DocumentMutation{Namespace: "test", Key: "goal", Mutate: func(cur *storage.Document) (*storage.Document, error) {
				if cur != nil {
					return nil, stale
				}
				return &storage.Document{Data: data}, nil
			}, Event: func(*storage.Document) json.RawMessage { return json.RawMessage("{") }}
			if _, _, err := s.EnqueueTurnWithDocument(ctx, q, data, change); err == nil {
				t.Fatal("accepted invalid document event")
			}
			if _, ok, err := s.GetDocument(ctx, "s", "test", "goal"); err != nil || ok {
				t.Fatal("failed admission changed document", err)
			}
			change.Event = func(*storage.Document) json.RawMessage { return json.RawMessage(`"document"`) }
			if _, _, err := s.EnqueueTurnWithDocument(ctx, q, data, change); err != nil {
				t.Fatal(err)
			}
			q.QueueID, q.ExecutionID = "q2", "e2"
			if _, _, err := s.EnqueueTurnWithDocument(ctx, q, data, change); !errors.Is(err, stale) {
				t.Fatal(err)
			}
			turns, err := s.QueuedTurns(ctx, "s")
			if err != nil || len(turns) != 1 || turns[0].ExecutionID != "e" {
				t.Fatal("unexpected queue", turns, err)
			}
			events, err := s.RuntimeEventsAfter(ctx, "s", 0, 10)
			if err != nil || len(events) != 2 || string(events[0].Payload) != `"document"` || string(events[1].Payload) != "{}" {
				t.Fatal("unexpected events", events, err)
			}
		})
	}
}

func TestEnqueueFailureRollsBackDocumentAndEvent(t *testing.T) {
	ctx := t.Context()
	s, _ := openTestStore(t)
	q := seedCompletion(t, s)
	if _, err := s.db.Exec("CREATE TRIGGER reject_turn BEFORE INSERT ON queued_turn_inputs BEGIN SELECT RAISE(ABORT,'injected'); END"); err != nil {
		t.Fatal(err)
	}
	change := storage.DocumentMutation{Namespace: "test", Key: "goal", Mutate: func(*storage.Document) (*storage.Document, error) { return &storage.Document{Data: q.Event}, nil }, Event: func(*storage.Document) json.RawMessage { return q.Event }}
	if _, _, err := s.EnqueueTurnWithDocument(ctx, storage.QueuedTurn{SessionID: "s", QueueID: "q2", ExecutionID: "e2", Request: q.Event}, q.Event, change); err == nil {
		t.Fatal("injected failure ignored")
	}
	if _, ok, err := s.GetDocument(ctx, "s", "test", "goal"); err != nil || ok {
		t.Fatal("document survived rollback", err)
	}
	if events, err := s.RuntimeEventsAfter(ctx, "s", 0, 10); err != nil || len(events) != 1 {
		t.Fatal("document event survived rollback", err)
	}
}

func withFollowUp(turn storage.TurnCompletion) storage.TurnCompletion {
	turn.Event = json.RawMessage("\"finished\"")
	turn.Document = &storage.DocumentMutation{
		Namespace: "test", Key: "goal",
		Mutate: func(d *storage.Document) (*storage.Document, error) {
			if d != nil {
				return nil, storage.ErrDocumentConflict
			}
			return &storage.Document{Data: json.RawMessage("1")}, nil
		},
		Event: func(*storage.Document) json.RawMessage { return json.RawMessage("\"updated\"") },
	}
	turn.FollowUp = &storage.FollowUp{Turn: storage.QueuedTurn{SessionID: "s", QueueID: "next", ExecutionID: "next", Status: storage.QueuedTurnQueued, Request: json.RawMessage("{}")}, Event: json.RawMessage("\"queued\"")}
	return turn
}

func TestConditionalCompletion(t *testing.T) {
	for _, backend := range []string{"sqlite", "memory"} {
		for _, pending := range []bool{false, true} {
			t.Run(backend+"/pending="+map[bool]string{false: "no", true: "yes"}[pending], func(t *testing.T) {
				ctx := t.Context()
				s := completionStore(t, backend)
				turn := withFollowUp(seedCompletion(t, s))
				want := "next"
				if pending {
					want = "user"
					if _, _, err := s.EnqueueTurn(ctx, storage.QueuedTurn{SessionID: "s", QueueID: "user", ExecutionID: "user", Request: json.RawMessage("{}")}, json.RawMessage("{}")); err != nil {
						t.Fatal(err)
					}
				}
				conflict := *turn.Document
				conflict.Mutate = func(*storage.Document) (*storage.Document, error) { return nil, storage.ErrDocumentConflict }
				failed := turn
				failed.Document = &conflict
				if _, err := s.CompleteQueuedTurn(ctx, failed); !errors.Is(err, storage.ErrDocumentConflict) {
					t.Fatal("missed conflict", err)
				}
				if _, ok, err := s.TurnResult(ctx, "s", "e"); err != nil || ok {
					t.Fatal("uncommitted receipt visible", err)
				}
				if _, err := s.GetToolInvocationForSession(ctx, "s", "e"); err != nil {
					t.Fatal("lost receipt", err)
				}
				after, err := s.LatestRuntimeEventCursor(ctx, "s")
				if err != nil {
					t.Fatal(err)
				}
				if _, err = s.CompleteQueuedTurn(ctx, turn); err != nil {
					t.Fatal(err)
				}
				if _, err = s.CompleteQueuedTurn(ctx, turn); err == nil {
					t.Fatal("duplicate completion accepted")
				}
				doc, ok, err := s.GetDocument(ctx, "s", "test", "goal")
				if err != nil || !ok || doc.Version != 1 {
					t.Fatal(doc, err)
				}
				queue, err := s.QueuedTurns(ctx, "s")
				if err != nil || len(queue) != 1 || queue[0].ExecutionID != want {
					t.Fatal(queue, err)
				}
				events, err := s.RuntimeEventsAfter(ctx, "s", after, 10)
				n := 3
				if pending {
					n = 2
				}
				if err != nil || len(events) != n {
					t.Fatal(events, err)
				}
				for i, want := range []string{"\"updated\"", "\"finished\"", "\"queued\""}[:n] {
					if string(events[i].Payload) != want {
						t.Fatalf("event %d: %s", i, events[i].Payload)
					}
				}
			})
		}
	}
}

func TestCompletionQueueWriteFailureRollsBackDocumentAndReceipt(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := t.Context()
	turn := withFollowUp(seedCompletion(t, s))
	if _, err := s.db.Exec("CREATE TRIGGER reject_followup BEFORE INSERT ON queued_turn_inputs BEGIN SELECT RAISE(ABORT,'injected'); END"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteQueuedTurn(ctx, turn); err == nil {
		t.Fatal("ignored queue failure")
	}
	if _, ok, err := s.GetDocument(ctx, "s", "test", "goal"); err != nil || ok {
		t.Fatal("document survived rollback", err)
	}
	if _, ok, err := s.TurnResult(ctx, "s", "e"); err != nil || ok {
		t.Fatal("receipt survived rollback", err)
	}
	if queue, err := s.QueuedTurns(ctx, "s"); err != nil || len(queue) != 1 || queue[0].ExecutionID != "e" {
		t.Fatal(queue, err)
	}
	if events, err := s.RuntimeEventsAfter(ctx, "s", 0, 10); err != nil || len(events) != 1 {
		t.Fatal("events survived rollback", err)
	}
	if _, err := s.GetToolInvocationForSession(ctx, "s", "e"); err != nil {
		t.Fatal(err)
	}
}

func TestAdmissionEncodingFailurePublishesNothing(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			s := completionStore(t, backend)
			data := json.RawMessage("{}")
			if err := s.Create(ctx, storage.Snapshot{ID: "s", Workspace: "ws", Data: data}); err != nil {
				t.Fatal(err)
			}
			q := storage.QueuedTurn{SessionID: "s", QueueID: "q", ExecutionID: "e", Request: data}
			_, _, _, _, err := s.EnqueueTurnIdempotent(ctx, q, data, "token", []byte("digest"), func(storage.QueuedTurn) ([]byte, error) { return nil, errors.New("reject") })
			if err == nil {
				t.Fatal("missing failure")
			}
			if rows, e := s.QueuedTurns(ctx, "s"); e != nil || len(rows) != 0 {
				t.Fatal("published failed admission", rows, e)
			}
			if n, e := s.LatestRuntimeEventCursor(ctx, "s"); e != nil || n != 0 {
				t.Fatal(n, e)
			}
		})
	}
}

func TestExecutionProjectionContract(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			s := completionStore(t, backend)
			turn := seedCompletion(t, s)
			claim := func() {
				t.Helper()
				if _, ok, err := s.ClaimNextQueuedTurn(ctx, "s"); err != nil || !ok {
					t.Fatal(ok, err)
				}
			}
			claim()
			if err := s.PauseQueuedTurn(ctx, storage.TurnPause{SessionID: "s", QueueID: "q", ExecutionID: "e", BudgetReason: "", Events: []json.RawMessage{turn.Event}, ModelFailure: nil}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.SetQueuedTurnWithEvent(ctx, "s", "q", "queued", turn.Event, turn.Event); err != nil {
				t.Fatal(err)
			}
			claim()
			turn.Document = &storage.DocumentMutation{Namespace: "goal", Key: "g", Mutate: func(*storage.Document) (*storage.Document, error) { return nil, storage.ErrDocumentConflict }}
			if _, err := s.CompleteQueuedTurn(ctx, turn); !errors.Is(err, storage.ErrDocumentConflict) {
				t.Fatal(err)
			}
			turn.Document = nil
			if _, err := s.CompleteQueuedTurn(ctx, turn); err != nil {
				t.Fatal(err)
			}
			snapshot, err := s.RecoverySnapshot(ctx, "s")
			records := snapshot.Records
			if err != nil {
				t.Fatal(err)
			}
			if len(records) != 6 {
				t.Fatalf("wrong number of commits: %+v", records)
			}
			for i, want := range []string{"queued", "active", "paused", "queued", "active", "completed"} {
				if i >= len(records) {
					t.Fatal("missing record", want)
				}
				projection, err := storage.ProjectExecutions(records[:i+1])
				if err != nil || projection["e"] != want {
					t.Fatal(projection, err)
				}
			}
			if _, err := storage.ProjectExecutions(append(records, records[0])); err == nil {
				t.Fatal("out-of-order replay")
			}
			if _, err := s.Delete(ctx, "ws", storage.SessionDeletion{ID: "s"}); err != nil {
				t.Fatal(err)
			}
			if snap, err := s.RecoverySnapshot(ctx, "s"); !errors.Is(err, storage.ErrNotFound) || len(snap.Records) != 0 {
				t.Fatal(records, err)
			}
		})
	}
}

func TestDeleteChecksWholeSet(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			s := completionStore(t, backend)
			a, b := storage.SessionDeletion{ID: "first"}, storage.SessionDeletion{ID: "second"}
			for _, target := range []storage.SessionDeletion{a, b} {
				if err := s.Create(ctx, storage.Snapshot{ID: target.ID, Workspace: "ws", Data: json.RawMessage("{}")}); err != nil {
					t.Fatal(err)
				}
			}
			cp := storage.Checkpoint{RunID: storage.SessionRunID(b.ID), ExecutionID: "new", Revision: 1, Payload: json.RawMessage("{}")}
			if err := s.SaveCheckpoint(ctx, cp, nil); err != nil {
				t.Fatal(err)
			}
			stale := func() {
				t.Helper()
				if ok, err := s.Delete(ctx, "ws", a, b); ok || !errors.Is(err, storage.ErrCheckpointConflict) {
					t.Fatal("deleted stale set", ok, err)
				}
				if _, err := s.Get(ctx, a.ID, "ws"); err != nil {
					t.Fatal(err)
				}
			}
			stale()
			b.ExecutionID, b.Revision = cp.ExecutionID, cp.Revision
			children := json.RawMessage(`{"new":{}}`)
			if _, _, err := s.MutateDocument(ctx, b.ID, storage.ChildrenNamespace, storage.ActiveChildren, "", func(*storage.Document) (*storage.Document, error) { return &storage.Document{Data: children}, nil }, nil); err != nil {
				t.Fatal(err)
			}
			stale()
			b.Children = children
			if ok, err := s.Delete(ctx, "ws", a, b); !ok || err != nil {
				t.Fatal(ok, err)
			}
			if _, err := s.LoadCheckpoint(ctx, cp.RunID); !errors.Is(err, storage.ErrCheckpointNotFound) {
				t.Fatal(err)
			}
		})
	}
}

func TestQueuedEditCompareAndSwap(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			s := completionStore(t, backend)
			data := json.RawMessage("{}")
			if err := s.Create(ctx, storage.Snapshot{ID: "s", Workspace: "ws", Data: data}); err != nil {
				t.Fatal(err)
			}
			queue := func(id string) storage.QueuedTurn {
				v, _, err := s.EnqueueTurn(ctx, storage.QueuedTurn{SessionID: "s", QueueID: id, ExecutionID: id, Request: data}, data)
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
			old := queue("original")
			edit := func(expected storage.QueuedTurn) (storage.QueuedTurn, error) {
				item, _, _, err := s.ReplaceQueuedTurnAndCancelAfter(ctx, expected, json.RawMessage(`{"input":"new"}`), data, "cancelled", func(storage.QueuedTurn) json.RawMessage { return data })
				return item, err
			}
			current, err := edit(old)
			if err != nil {
				t.Fatal(err)
			}
			later := queue("later")
			before, err := s.LatestRuntimeEventCursor(ctx, "s")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := edit(old); !errors.Is(err, storage.ErrQueuedInputChanged) {
				t.Fatal("stale edit", err)
			}
			list, err := s.QueuedTurns(ctx, "s")
			if err != nil || len(list) != 2 || string(list[0].Request) != string(current.Request) || list[1].ExecutionID != later.ExecutionID {
				t.Fatal("queue changed", err)
			}
			if after, err := s.LatestRuntimeEventCursor(ctx, "s"); err != nil || after != before {
				t.Fatal("published stale event", err)
			}
		})
	}
}

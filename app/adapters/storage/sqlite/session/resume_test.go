package session

import (
	"encoding/json"
	"errors"
	"github.com/afterlune/lune/app/internal/host/storage"
	"testing"
)

func TestAtomicResumeAdmission(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			s := completionStore(t, backend)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			run := storage.SessionRunID("s")
			data := json.RawMessage("{}")
			check(s.Create(ctx, storage.Snapshot{ID: "s", Workspace: "w", Data: data}))
			q, _, err := s.EnqueueTurn(ctx, storage.QueuedTurn{SessionID: "s", QueueID: "q", ExecutionID: "e", Request: data}, data)
			check(err)
			check(s.SaveCheckpoint(ctx, storage.Checkpoint{RunID: run, ExecutionID: "e", Revision: 1, Payload: json.RawMessage(`{"Wait":"approval","WaitOwner":"owner","Steps":3}`)}, nil))
			check(s.PauseQueuedTurn(ctx, storage.TurnPause{SessionID: "s", QueueID: "q", ExecutionID: "e", Events: []json.RawMessage{data}}))
			q.Status = storage.QueuedTurnPaused
			a := storage.ResumeAdmission{Wait: "approval", Expected: storage.CheckpointRef{SessionID: "s", RunID: run, ExecutionID: "e", Revision: 1}, Workspace: "w", Previous: &q, Turn: q, Event: data, Reply: &storage.ResumeInput{RunID: run, InvocationID: "owner", CallID: "owner:3", Payload: data}}
			a.Turn.Status = storage.QueuedTurnQueued
			a.Turn.Request = json.RawMessage(`{"resume":true,"permission_limit":"read-only"}`)
			cursor, err := s.LatestRuntimeEventCursor(ctx, "s")
			check(err)
			unchanged := func() {
				t.Helper()
				saved, err := s.Get(ctx, "s", "w")
				check(err)
				answers, err := s.ResumeInputs(ctx, "s", run)
				check(err)
				current, ok, err := s.QueuedTurnByExecutionID(ctx, "s", "e")
				check(err)
				seq, err := s.LatestRuntimeEventCursor(ctx, "s")
				check(err)
				receipt, found, err := s.TurnResult(ctx, "s", "e")
				check(err)
				if !found || receipt.Status != "paused" || seq != cursor || !ok || current.Status != q.Status || string(current.Request) != "{}" || len(answers) > 0 || string(saved.Data) != "{}" {
					t.Fatal("partial admission")
				}
			}
			a.Workspace = "other"
			if _, err = s.AdmitResume(ctx, a); !errors.Is(err, storage.ErrCheckpointConflict) {
				t.Fatalf("wrong workspace: %v", err)
			}
			a.Workspace = "w"
			a.Wait = "different"
			if _, err = s.AdmitResume(ctx, a); !errors.Is(err, storage.ErrCheckpointConflict) {
				t.Fatalf("wrong wait kind: %v", err)
			}
			a.Wait = "approval"
			a.Expected.Revision++
			if _, err = s.AdmitResume(ctx, a); !errors.Is(err, storage.ErrCheckpointConflict) {
				t.Fatalf("wrong revision %v", err)
			}
			a.Expected.Revision--
			a.Reply.CallID = "owner:4"
			if _, err = s.AdmitResume(ctx, a); !errors.Is(err, storage.ErrCheckpointConflict) {
				t.Fatalf("wrong wait %v", err)
			}
			a.Reply.CallID = "owner:3"
			a.Grant = func(json.RawMessage) (json.RawMessage, error) { return nil, errors.New("failed grant") }
			if _, err = s.AdmitResume(ctx, a); err == nil {
				t.Fatal("missing grant failure")
			}
			unchanged()
			a.Grant = func(json.RawMessage) (json.RawMessage, error) {
				return json.RawMessage(`{"approvals":[{"tool":"fixture"}]}`), nil
			}
			if db, ok := s.(*Store); ok {
				_, err = db.db.Exec("CREATE TRIGGER reject_resume BEFORE INSERT ON runtime_events BEGIN SELECT RAISE(ABORT,'fault'); END")
				check(err)
				if _, err = s.AdmitResume(ctx, a); err == nil {
					t.Fatal("missing journal failure")
				}
				unchanged()
				_, err = db.db.Exec("DROP TRIGGER reject_resume")
				check(err)
			}
			_, err = s.AdmitResume(ctx, a)
			check(err)
			if _, err = s.AdmitResume(ctx, a); !errors.Is(err, storage.ErrCheckpointConflict) {
				t.Fatalf("accepted stale queue %v", err)
			}
			current, ok, err := s.QueuedTurnByExecutionID(ctx, "s", "e")
			check(err)
			answers, err := s.ResumeInputs(ctx, "s", run)
			check(err)
			_, found, err := s.TurnResult(ctx, "s", "e")
			check(err)
			if !ok || found || len(answers) != 1 || current.Status != a.Turn.Status || string(current.Request) != string(a.Turn.Request) {
				t.Fatal("incomplete admission")
			}
		})
	}
}

func TestToolReplyAtomicSettlement(t *testing.T) {
	for _, backend := range []string{"sqlite", "memory"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			s := completionStore(t, backend)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			run := storage.SessionRunID("s")
			empty := json.RawMessage("{}")
			check(s.Create(ctx, storage.Snapshot{ID: "s", Workspace: "w", Data: empty}))
			cp := storage.Checkpoint{RunID: run, ExecutionID: "e", Revision: 1, Payload: json.RawMessage(`{"Wait":"external","WaitOwner":"parent","Steps":4}`)}
			check(s.SaveCheckpoint(ctx, cp, nil))
			inv := storage.ToolInvocation{RunID: run, ExecutionID: "e", SessionID: "s", InvocationID: "original", CallID: "call", AgentID: "lead", Name: "wait", Arguments: empty}
			_, _, err := s.StartToolInvocation(ctx, inv)
			check(err)
			initial := json.RawMessage(`{"suspend":{"wait_id":"job"}}`)
			check(s.SaveToolInvocationOutput(ctx, run, inv.InvocationID, storage.ToolInvocationWaiting, initial, nil, nil))
			reply := storage.ResumeInput{RunID: run, SessionID: "s", InvocationID: "parent", CallID: "parent:4", Payload: json.RawMessage(`{"wait_id":"job"}`)}
			_, err = s.PutResumeInput(ctx, storage.CheckpointRef{SessionID: "s", RunID: run, ExecutionID: "e", Revision: 1}, reply)
			check(err)
			cp.Revision++
			cp.Payload = empty
			finish := storage.ToolReply{InvocationID: inv.InvocationID, Previous: initial, Output: json.RawMessage(`{"output":"ok"}`), Event: json.RawMessage(`{"kind":"tool_finished"}`)}
			unchanged := func() {
				got, err := s.LoadCheckpoint(ctx, run)
				check(err)
				answers, err := s.ResumeInputs(ctx, "s", run)
				check(err)
				row, err := s.GetToolInvocationForSession(ctx, "s", inv.InvocationID)
				check(err)
				seq, err := s.LatestRuntimeEventCursor(ctx, "s")
				check(err)
				if got.Revision != 1 || len(answers) != 1 || row.Status != storage.ToolInvocationWaiting || seq != 0 {
					t.Fatal("partial tool reply commit")
				}
			}
			unchanged()
			wrong := finish
			wrong.Previous = empty
			if err = s.SaveToolReplyCheckpoint(ctx, cp, nil, reply, wrong); err == nil {
				t.Fatal("stale receipt accepted")
			}
			unchanged()
			if db, ok := s.(*Store); ok {
				_, err = db.db.Exec("CREATE TRIGGER fail_event BEFORE INSERT ON runtime_events BEGIN SELECT RAISE(ABORT,'injected'); END")
				check(err)
				if err = s.SaveToolReplyCheckpoint(ctx, cp, nil, reply, finish); err == nil {
					t.Fatal("lost finish event")
				}
				unchanged()
				_, err = db.db.Exec("DROP TRIGGER fail_event")
				check(err)
			}
			check(s.SaveToolReplyCheckpoint(ctx, cp, nil, reply, finish))
			if err = s.SaveToolReplyCheckpoint(ctx, cp, nil, reply, finish); err == nil {
				t.Fatal("duplicate answer accepted")
			}
			row, err := s.GetToolInvocationForSession(ctx, "s", inv.InvocationID)
			check(err)
			events, err := s.RecentRuntimeEvents(ctx, "s", 5)
			check(err)
			answers, err := s.ResumeInputs(ctx, "s", run)
			check(err)
			if len(events) != 1 || len(answers) != 0 || row.Status != storage.ToolInvocationCompleted || string(row.Output) != string(finish.Output) {
				t.Fatal("answer did not settle exactly once")
			}
		})
	}
}

func TestPausedOwnerAdmission(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			s := completionStore(t, backend)
			data := json.RawMessage("{}")
			if err := s.Create(ctx, storage.Snapshot{ID: "s", Workspace: "w", Data: data}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.EnqueueTurn(ctx, storage.QueuedTurn{SessionID: "s", QueueID: "q", ExecutionID: "e", Request: data}, data); err != nil {
				t.Fatal(err)
			}
			if err := s.PauseQueuedTurn(ctx, storage.TurnPause{SessionID: "s", QueueID: "q", ExecutionID: "e", Events: []json.RawMessage{data}}); err != nil {
				t.Fatal(err)
			}
			get := func() storage.QueuedTurn {
				q, ok, err := s.QueuedTurnByExecutionID(ctx, "s", "e")
				if err != nil || !ok {
					t.Fatal(ok, err)
				}
				return q
			}
			q := get()
			next := json.RawMessage(`{"permission_limit":"read-only"}`)
			fail := errors.New("stale goal")
			change := storage.DocumentMutation{Namespace: "workflow", Key: "active", Mutate: func(*storage.Document) (*storage.Document, error) { return nil, fail }}
			if err := s.AmendPausedTurn(ctx, q, next, change); !errors.Is(err, fail) {
				t.Fatal(err)
			}
			if string(get().Request) != string(data) {
				t.Fatal("partial update")
			}
			change.Mutate = func(*storage.Document) (*storage.Document, error) { return &storage.Document{Data: data}, nil }
			if err := s.AmendPausedTurn(ctx, q, next, change); err != nil {
				t.Fatal(err)
			}
			if err := s.AmendPausedTurn(ctx, q, data, change); err == nil {
				t.Fatal("stale write accepted")
			}
			if actual := get(); actual.Status != storage.QueuedTurnPaused || string(actual.Request) != string(next) {
				t.Fatal("paused row changed")
			}
			if doc, ok, err := s.GetDocument(ctx, "s", change.Namespace, change.Key); err != nil || !ok || doc.Version != 1 {
				t.Fatal("wrong document version", err)
			}
		})
	}
}

func TestWaitingCancellationAtomicity(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			db := completionStore(t, backend)
			data := json.RawMessage("{}")
			if err := db.Create(ctx, storage.Snapshot{ID: "s", Workspace: "w", Data: data}); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"a", "keep", "b"} {
				if _, _, err := db.EnqueueTurn(ctx, storage.QueuedTurn{SessionID: "s", QueueID: id, ExecutionID: id, Request: data}, data); err != nil {
					t.Fatal(err)
				}
			}
			before, err := db.LatestRuntimeEventCursor(ctx, "s")
			if err != nil {
				t.Fatal(err)
			}
			fail := true
			cancel := func(q storage.QueuedTurn) (json.RawMessage, error) {
				if q.ExecutionID == "keep" {
					return nil, nil
				}
				if q.ExecutionID == "b" && fail {
					return nil, errors.New("interrupted batch")
				}
				return data, nil
			}
			if _, err = db.CancelQueuedTurns(ctx, "s", "cancelled", cancel); err == nil {
				t.Fatal("expected aborted transaction")
			}
			if _, found, err := db.TurnResult(ctx, "s", "a"); found || err != nil {
				t.Fatal("partial receipt", err)
			}
			if cursor, err := db.LatestRuntimeEventCursor(ctx, "s"); err != nil || cursor != before {
				t.Fatal("partial events", err)
			}
			if rows, err := db.QueuedTurns(ctx, "s"); err != nil || len(rows) != 3 {
				t.Fatal("partial deletion", err)
			}
			fail = false
			removed, err := db.CancelQueuedTurns(ctx, "s", "cancelled", cancel)
			if err != nil || len(removed) != 2 || removed[0].ExecutionID != "a" || removed[1].ExecutionID != "b" {
				t.Fatal("incorrect batch", err)
			}
			rows, err := db.QueuedTurns(ctx, "s")
			if err != nil || len(rows) != 1 || rows[0].ExecutionID != "keep" {
				t.Fatal("unselected row removed", err)
			}
		})
	}
}

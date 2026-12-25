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

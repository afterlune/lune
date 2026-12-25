package session

import (
	"context"
	"encoding/json"
	"github.com/afterlune/lune/app/internal/filelock"
	"path/filepath"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func TestGoalsDraftsAndTurnResults(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC()
	saved := Snapshot{ID: "s-extra", Workspace: t.TempDir(), Data: json.RawMessage(`{}`), UpdatedAt: now}
	if err := store.Create(ctx, saved); err != nil {
		t.Fatal(err)
	}

	// Verify the current schema excludes obsolete tables.
	var version int
	if err := store.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != currentSchemaVersion {
		t.Fatalf("user_version = %d, err = %v; want %d", version, err, currentSchemaVersion)
	}
	for _, table := range []string{"session_goals", "goal_usage", "user_question_drafts", "commands"} {
		var count int
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("obsolete table %q still exists (count=%d, err=%v)", table, count, err)
		}
	}

	// TurnResult validation & not found
	if _, _, err := store.TurnResult(ctx, "", "e1"); err == nil {
		t.Fatal("expected error for empty session id")
	}
	if _, ok, err := store.TurnResult(ctx, saved.ID, "missing"); err != nil || ok {
		t.Fatalf("expected not found, got ok=%v err=%v", ok, err)
	}

	// ResumeInputs
	ref := storage.CheckpointRef{SessionID: saved.ID, RunID: "r1", ExecutionID: "ex-1", Revision: 1}
	if err := store.SaveCheckpoint(ctx, storage.Checkpoint{RunID: "r1", ExecutionID: "ex-1", Revision: 1, Payload: []byte("{}")}, nil); err != nil {
		t.Fatal(err)
	}
	in := ResumeInput{RunID: "r1", InvocationID: "i1", CallID: "c1", Payload: []byte(`"ok"`)}
	if inserted, err := store.PutResumeInput(ctx, ref, in); err != nil || !inserted {
		t.Fatalf("PutResumeInput = %v, %v", inserted, err)
	}
	if inserted, err := store.PutResumeInput(ctx, ref, in); err != nil || inserted {
		t.Fatalf("idempotent PutResumeInput = %v, %v", inserted, err)
	}
	if _, err := store.PutResumeInput(ctx, ref, ResumeInput{RunID: "r1", InvocationID: "i1", CallID: "c1", Payload: []byte(`"diff"`)}); err == nil {
		t.Fatal("expected conflict error for differing payload")
	}
	if has, err := store.HasResumeInput(ctx, saved.ID, "r1", "i1", "c1"); err != nil || !has {
		t.Fatalf("HasResumeInput = %v, %v", has, err)
	}
	if list, err := store.ResumeInputs(ctx, saved.ID, "r1"); err != nil || len(list) != 1 {
		t.Fatalf("ResumeInputs = %#v, %v", list, err)
	}
	if err := store.DeleteResumeInput(ctx, saved.ID, in); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteResumeInputs(ctx, saved.ID, "r1"); err != nil {
		t.Fatal(err)
	}

	// RuntimeEvents & TokenBudget delete
	if cursor, err := store.AppendRuntimeEvent(ctx, saved.ID, json.RawMessage(`{"type":"test"}`)); err != nil || cursor <= 0 {
		t.Fatalf("AppendRuntimeEvent = %d, %v", cursor, err)
	}
	if latest, err := store.LatestRuntimeEventCursor(ctx, saved.ID); err != nil || latest <= 0 {
		t.Fatalf("LatestRuntimeEventCursor = %d, %v", latest, err)
	}
	// FileLocks
	lockDir := t.TempDir()
	sl, err := AcquireSessionLock(lockDir, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	_ = sl.Close()
	fl, err := filelock.AcquireFileLock(filepath.Join(lockDir, "ex.lock"))
	if err != nil {
		t.Fatal(err)
	}
	_ = fl.Close()
	sh, err := filelock.AcquireSharedFileLock(filepath.Join(lockDir, "sh.lock"))
	if err != nil {
		t.Fatal(err)
	}
	_ = sh.Close()
	tl, err := filelock.AcquireFileLockWithTimeout(filepath.Join(lockDir, "to.lock"), 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	_ = tl.Close()

	// QueuedTurns lifecycle & ForkPausedTask
	q1, _, err := store.EnqueueTurn(ctx, QueuedTurn{
		SessionID: saved.ID, QueueID: "q1", ExecutionID: "ex-1",
		Request: json.RawMessage(`{"text":"hello"}`),
	}, json.RawMessage(`{"type":"queued"}`))
	if err != nil || q1.Status != QueuedTurnQueued {
		t.Fatalf("EnqueueTurn = %#v, %v", q1, err)
	}
	claimed, ok, err := store.ClaimNextQueuedTurn(ctx, saved.ID)
	if err != nil || !ok || claimed.QueueID != "q1" {
		t.Fatalf("ClaimNextQueuedTurn = %#v, %v, %v", claimed, ok, err)
	}
	if byExec, found, err := store.QueuedTurnByExecutionID(ctx, saved.ID, "ex-1"); err != nil || !found || byExec.QueueID != "q1" {
		t.Fatalf("QueuedTurnByExecutionID = %#v, %v, %v", byExec, found, err)
	}
	if err := store.PauseQueuedTurn(ctx, storage.TurnPause{SessionID: saved.ID, QueueID: "q1", ExecutionID: "ex-1", BudgetReason: "max_steps", Events: []json.RawMessage{json.RawMessage(`{"type":"paused"}`)}, ModelFailure: nil}); err != nil {
		t.Fatal(err)
	}
	forkSnap := Snapshot{ID: "s-fork", Workspace: saved.Workspace, Data: json.RawMessage(`{}`), UpdatedAt: now}
	if err := store.ForkPausedTask(ctx, storage.PausedFork{Source: ref, Session: forkSnap, Checkpoint: storage.Checkpoint{RunID: "r2", ExecutionID: "ex-2", Revision: 1, Payload: []byte("{}")}, QueueID: "q2", Request: []byte("{}"), Event: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompleteQueuedTurn(ctx, storage.TurnCompletion{SessionID: saved.ID, QueueID: "q1", ExecutionID: "ex-1", Status: "discarded", Event: json.RawMessage(`{"type":"discarded"}`)}); err != nil {
		t.Fatal(err)
	}
	_, _, err = store.EnqueueTurn(ctx, QueuedTurn{
		SessionID: saved.ID, QueueID: "q3", ExecutionID: "ex-3",
		Request: json.RawMessage(`{"text":"cancel me"}`),
	}, json.RawMessage(`{"type":"queued"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.CancelQueuedTurn(ctx, saved.ID, "q3", "cancelled", func(QueuedTurn) json.RawMessage {
		return json.RawMessage(`{"type":"cancelled"}`)
	}); err != nil {
		t.Fatal(err)
	}
}

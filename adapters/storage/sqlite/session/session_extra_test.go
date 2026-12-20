package session

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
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

	// Verify schema v18 drops obsolete tables.
	var version int
	if err := store.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 18 {
		t.Fatalf("user_version = %d, err = %v; want 18", version, err)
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

	// GraphResumeInputs
	in := GraphResumeInput{RunID: "r1", InvocationID: "i1", CallID: "c1", Payload: []byte(`"ok"`)}
	if inserted, err := store.PutGraphResumeInput(ctx, saved.ID, in); err != nil || !inserted {
		t.Fatalf("PutGraphResumeInput = %v, %v", inserted, err)
	}
	if inserted, err := store.PutGraphResumeInput(ctx, saved.ID, in); err != nil || inserted {
		t.Fatalf("idempotent PutGraphResumeInput = %v, %v", inserted, err)
	}
	if _, err := store.PutGraphResumeInput(ctx, saved.ID, GraphResumeInput{RunID: "r1", InvocationID: "i1", CallID: "c1", Payload: []byte(`"diff"`)}); err == nil {
		t.Fatal("expected conflict error for differing payload")
	}
	if has, err := store.HasGraphResumeInput(ctx, saved.ID, "r1", "i1", "c1"); err != nil || !has {
		t.Fatalf("HasGraphResumeInput = %v, %v", has, err)
	}
	if list, err := store.GraphResumeInputs(ctx, saved.ID, "r1"); err != nil || len(list) != 1 {
		t.Fatalf("GraphResumeInputs = %#v, %v", list, err)
	}
	if err := store.MarkGraphResumeInputConsumed(ctx, saved.ID, in); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteGraphResumeInput(ctx, saved.ID, in); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteGraphResumeInputs(ctx, saved.ID, "r1"); err != nil {
		t.Fatal(err)
	}

	// RuntimeEvents & TokenBudget delete
	if cursor, err := store.AppendRuntimeEvent(ctx, saved.ID, json.RawMessage(`{"type":"test"}`)); err != nil || cursor <= 0 {
		t.Fatalf("AppendRuntimeEvent = %d, %v", cursor, err)
	}
	if latest, err := store.LatestRuntimeEventCursor(ctx, saved.ID); err != nil || latest <= 0 {
		t.Fatalf("LatestRuntimeEventCursor = %d, %v", latest, err)
	}
	if err := store.DeleteExecutionTokenBudget(ctx, "exec-1"); err != nil {
		t.Fatal(err)
	}

	// FileLocks
	lockDir := t.TempDir()
	sl, err := AcquireSessionLock(lockDir, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	_ = sl.Close()
	fl, err := AcquireFileLock(filepath.Join(lockDir, "ex.lock"))
	if err != nil {
		t.Fatal(err)
	}
	_ = fl.Close()
	sh, err := AcquireSharedFileLock(filepath.Join(lockDir, "sh.lock"))
	if err != nil {
		t.Fatal(err)
	}
	_ = sh.Close()
	tl, err := AcquireFileLockWithTimeout(filepath.Join(lockDir, "to.lock"), 100*time.Millisecond)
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
	if _, err := store.PauseQueuedTurnWithReason(ctx, saved.ID, "q1", "ex-1", "paused", "max_steps", json.RawMessage(`{"type":"paused"}`), nil); err != nil {
		t.Fatal(err)
	}
	forkSnap := Snapshot{ID: "s-fork", Workspace: saved.Workspace, Data: json.RawMessage(`{}`), UpdatedAt: now}
	if err := store.Create(ctx, forkSnap); err != nil {
		t.Fatal(err)
	}
	if err := store.ForkPausedTask(ctx, saved.ID, "r1", "ex-1", forkSnap.ID, "r2", "ex-2", "q2", json.RawMessage(`{"text":"hello"}`), json.RawMessage(`{"type":"forked"}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.DiscardQueuedTurn(ctx, saved.ID, "q1", "ex-1", "discarded", json.RawMessage(`{"type":"discarded"}`)); err != nil {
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

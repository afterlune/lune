package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/taskdiff"
)

func startEdit(t *testing.T, s storage.SessionStore, id string) {
	t.Helper()
	_, created, err := s.StartToolInvocation(t.Context(), storage.ToolInvocation{RunID: "run", InvocationID: id, SessionID: "s", ExecutionID: "e", CallID: id, Name: "edit_file", Arguments: json.RawMessage("{}")})
	if err != nil || !created {
		t.Fatal(err)
	}
}

func TestTaskChanges(t *testing.T) {
	for _, backend := range []string{"sqlite", "memory"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			s := completionStore(t, backend)
			turn := seedCompletion(t, s)
			save := func(id string, w taskdiff.Write) {
				t.Helper()
				startEdit(t, s, id)
				if err := s.SaveToolInvocationOutput(ctx, "run", id, ToolInvocationCompleted, turn.Event, &w, []byte(`{}`)); err != nil {
					t.Fatal(err)
				}
				if err := s.SaveToolInvocationOutput(ctx, "run", id, ToolInvocationCompleted, turn.Event, &w, []byte(`{}`)); err == nil {
					t.Fatal("duplicate commit")
				}
			}
			w := taskdiff.Write{Path: "b", BeforeHash: "a", AfterHash: "b", BeforeVersion: "1", AfterVersion: "2", Before: "original", After: "intermediate", Captured: true}
			save("one", w)
			w.Path = "a"
			save("two", w)
			w.BeforeHash, w.BeforeVersion, w.Before = "b", "2", "intermediate"
			w.AfterHash, w.AfterVersion, w.After = "c", "3", "final"
			save("three", w)
			w.Path = "b"
			w.BeforeVersion = "external"
			save("four", w)
			startEdit(t, s, "unknown")
			if err := s.MarkToolInvocationUnknown(ctx, "run", "unknown"); err != nil {
				t.Fatal(err)
			}
			if err := s.PauseQueuedTurn(ctx, storage.TurnPause{SessionID: "s", QueueID: "q", ExecutionID: "e", Events: []json.RawMessage{turn.Event}}); err != nil {
				t.Fatal(err)
			}
			check := func(status string) {
				t.Helper()
				p, err := s.TaskChanges(ctx, "s", "", "", 1)
				if err != nil || p.Status != status || p.ExecutionID != "e" || !p.Unverified || len(p.Files) != 1 || p.Next != "a" || len(p.Files[0].Lines) != 2 || p.Files[0].Lines[0].Text != "original" || p.Files[0].Lines[1].Text != "final" {
					t.Fatalf("first %+v %v", p, err)
				}
				p.Files[0].Lines[0].Text = "mutated"
				p, err = s.TaskChanges(ctx, "s", p.ExecutionID, p.Next, 1)
				if err != nil || p.Next != "" || len(p.Files) != 1 || p.Files[0].Kind != "mixed" || len(p.Files[0].Lines) != 0 {
					t.Fatal(p, err)
				}
			}
			check("paused")
			if _, err := s.CompleteQueuedTurn(ctx, turn); err != nil {
				t.Fatal(err)
			}
			check("completed")
			if _, err := s.TaskChanges(ctx, "other", "e", "", 2); !errors.Is(err, storage.ErrNotFound) {
				t.Fatal("wrong session", err)
			}
			if ok, err := s.Delete(ctx, "ws", storage.SessionDeletion{ID: "s"}); err != nil || !ok {
				t.Fatal(err)
			}
			if _, err := s.TaskChanges(ctx, "s", "e", "", 1); !errors.Is(err, storage.ErrNotFound) {
				t.Fatal("deleted execution", err)
			}
			if sql, ok := s.(*Store); ok {
				var n int
				if err := sql.db.QueryRow("SELECT count(*) FROM task_changes").Scan(&n); err != nil || n != 0 {
					t.Fatal(n, err)
				}
			}
		})
	}
}

func TestTaskChangesRollback(t *testing.T) {
	ctx := t.Context()
	s, _ := openTestStore(t)
	turn := seedCompletion(t, s)
	startEdit(t, s, "edit")
	exec := func(q string) {
		t.Helper()
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	w := taskdiff.Write{Path: "a", BeforeHash: "a", AfterHash: "b", BeforeVersion: "1", AfterVersion: "2", Before: "baseline", After: "after", Captured: true}
	save := func() error {
		return s.SaveToolInvocationOutput(ctx, "run", "edit", ToolInvocationCompleted, turn.Event, &w, []byte(`{}`))
	}
	exec("CREATE TRIGGER fail_change BEFORE INSERT ON task_changes BEGIN SELECT RAISE(ABORT,'injected'); END")
	if save() == nil {
		t.Fatal("committed despite journal failure")
	}
	if row, err := s.GetToolInvocation(ctx, "run", "edit"); err != nil || row.Status != ToolInvocationRunning {
		t.Fatal(row.Status, err)
	}
	exec("DROP TRIGGER fail_change")
	exec("CREATE TRIGGER fail_finish BEFORE INSERT ON runtime_events BEGIN SELECT RAISE(ABORT,'injected'); END")
	if save() == nil {
		t.Fatal("receipt committed without event")
	}
	if row, err := s.GetToolInvocation(ctx, "run", "edit"); err != nil || row.Status != ToolInvocationRunning {
		t.Fatal(row.Status, err)
	}
	var changed int
	if err := s.db.QueryRow("SELECT count(*) FROM task_changes").Scan(&changed); err != nil || changed != 0 {
		t.Fatal(changed, err)
	}
	exec("DROP TRIGGER fail_finish")
	if err := save(); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		var b []byte
		if err := s.db.QueryRow("SELECT baseline FROM task_changes WHERE path='a'").Scan(&b); err != nil || string(b) != want {
			t.Fatal(len(b), err)
		}
	}
	exec("CREATE TRIGGER fail_cleanup BEFORE UPDATE ON task_changes BEGIN SELECT RAISE(ABORT,'injected'); END")
	if _, err := s.CompleteQueuedTurn(ctx, turn); err == nil {
		t.Fatal("committed despite cleanup failure")
	}
	if _, found, err := s.TurnResult(ctx, "s", "e"); err != nil || found {
		t.Fatal(found, err)
	}
	check("baseline")
	exec("DROP TRIGGER fail_cleanup")
	if _, err := s.CompleteQueuedTurn(ctx, turn); err != nil {
		t.Fatal(err)
	}
	check("")
}

func TestTaskChangesBudget(t *testing.T) {
	for _, backend := range []string{"sqlite", "memory"} {
		t.Run(backend, func(t *testing.T) {
			s := completionStore(t, backend)
			turn := seedCompletion(t, s)
			ctx := t.Context()
			original := strings.Repeat("a", taskdiff.MaxSourceBytes)
			capacity := taskdiff.MaxBaselineBytes / len(original)
			for i := 0; i <= capacity; i++ {
				path := fmt.Sprintf("file-%04d", i)
				w := taskdiff.Write{Path: path, BeforeHash: "one", AfterHash: "two", BeforeVersion: "v1", AfterVersion: "v2", Before: original, After: "short", Captured: true}
				startEdit(t, s, path)
				if err := s.SaveToolInvocationOutput(ctx, "run", path, ToolInvocationCompleted, turn.Event, &w, []byte(`{}`)); err != nil {
					t.Fatal(err)
				}
			}
			if db, ok := s.(*Store); ok {
				var bytes int
				if err := db.db.QueryRow("SELECT SUM(length(baseline)) FROM task_changes").Scan(&bytes); err != nil || bytes != taskdiff.MaxBaselineBytes {
					t.Fatal(bytes, err)
				}
			}
			if _, err := s.CompleteQueuedTurn(ctx, turn); err != nil {
				t.Fatal(err)
			}
			after, n := "", 0
			for {
				page, err := s.TaskChanges(ctx, "s", "e", after, 3)
				if err != nil || len(page.Files) > 3 {
					t.Fatal(err)
				}
				for _, f := range page.Files {
					if n < capacity && (!f.Truncated || f.Omitted != "") || n == capacity && (f.Omitted != "budget" || len(f.Lines) > 0) {
						t.Fatal(f.Path, "incorrect preview budget")
					}
					n++
				}
				if page.Next == "" {
					break
				}
				after = page.Next
			}
			if n != capacity+1 {
				t.Fatal(n)
			}
		})
	}
}

package sqlite

import (
	"errors"
	"testing"

	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
)

func TestCheckpointAndReplyCommitTogether(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), Options{Exclusive: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for name, store := range map[string]storage.SessionStore{"memory": memory.NewSessionStore(), "sqlite": db.Session()} {
		t.Run(name, func(t *testing.T) {
			if err := store.Create(ctx, storage.Snapshot{ID: "s", Workspace: "ws", Data: []byte("{}")}); err != nil {
				t.Fatal(err)
			}
			cp := storage.Checkpoint{RunID: "run", ExecutionID: "turn", Revision: 1, Payload: []byte("1")}
			if err := store.SaveCheckpoint(ctx, cp, nil); err != nil {
				t.Fatal(err)
			}
			conflict := func(err error) {
				t.Helper()
				if !errors.Is(err, storage.ErrCheckpointConflict) {
					t.Fatalf("expected conflict, got %v", err)
				}
			}
			conflict(store.SaveCheckpoint(ctx, cp, nil))
			answer := storage.ResumeInput{RunID: "run", InvocationID: "turn", CallID: "wait", Payload: []byte("true")}
			if _, err := store.PutResumeInput(ctx, "s", answer); err != nil {
				t.Fatal(err)
			}
			replies, err := store.ResumeInputs(ctx, "s", "run")
			if err != nil || len(replies) != 1 {
				t.Fatalf("replies %v, %v", replies, err)
			}
			cp.Revision = 2
			cp.Payload = []byte("2")
			wrong := replies[0]
			wrong.Payload = []byte("false")
			conflict(store.SaveCheckpoint(ctx, cp, &wrong))
			wrong = replies[0]
			wrong.SessionID = "other"
			conflict(store.SaveCheckpoint(ctx, cp, &wrong))
			stale := cp
			stale.ExecutionID = "other"
			conflict(store.SaveCheckpoint(ctx, stale, &replies[0]))
			got, err := store.LoadCheckpoint(ctx, "run")
			if err != nil || got.Revision != 1 || string(got.Payload) != "1" {
				t.Fatalf("partial save %+v %v", got, err)
			}
			if err := store.SaveCheckpoint(ctx, cp, &replies[0]); err != nil {
				t.Fatal(err)
			}
			cp.Revision++
			conflict(store.SaveCheckpoint(ctx, cp, &replies[0]))
			if pending, err := store.ResumeInputs(ctx, "s", "run"); err != nil || len(pending) != 0 {
				t.Fatalf("pending %v, %v", pending, err)
			}
			if added, err := store.PutResumeInput(ctx, "s", answer); err != nil || added {
				t.Fatalf("lost receipt %v %v", added, err)
			}
			conflict(store.DeleteCheckpoint(ctx, "run", "turn", 1))
			conflict(store.DeleteCheckpoint(ctx, "run", "other", 2))
			if err := store.DeleteCheckpoint(ctx, "run", "turn", 2); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLegacyCheckpointPreserved(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := Open(ctx, dir, Options{Exclusive: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, "CREATE TABLE checkpoints(run_id TEXT PRIMARY KEY); INSERT INTO checkpoints VALUES('pending')"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, dir, Options{Exclusive: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := reopened.Session().LoadCheckpoint(ctx, "pending"); !errors.Is(err, storage.ErrCheckpointUpgradeRequired) {
		t.Fatal(err)
	}
	if _, err := reopened.Session().LoadCheckpoint(ctx, "new"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatal(err)
	}
	var n int
	if err := reopened.DB().QueryRowContext(ctx, "SELECT count(*) FROM checkpoints").Scan(&n); err != nil || n != 1 {
		t.Fatalf("old data changed: %d %v", n, err)
	}
}

func TestSharedStoreDetectsLateLegacyCheckpoint(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	reader, err := Open(ctx, dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	writer, err := Open(ctx, dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	store := reader.Session()
	if _, err := store.LoadCheckpoint(ctx, "pending"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := writer.DB().ExecContext(ctx, "CREATE TABLE checkpoints(run_id TEXT PRIMARY KEY); INSERT INTO checkpoints VALUES('pending')"); err != nil {
		t.Fatal(err)
	}
	cp := storage.Checkpoint{RunID: "pending", ExecutionID: "turn", Revision: 1, Payload: []byte("{}")}
	if err := store.SaveCheckpoint(ctx, cp, nil); !errors.Is(err, storage.ErrCheckpointUpgradeRequired) {
		t.Fatalf("new execution shadowed an older checkpoint: %v", err)
	}
	if _, err := store.LoadCheckpoint(ctx, "pending"); !errors.Is(err, storage.ErrCheckpointUpgradeRequired) {
		t.Fatal(err)
	}
	cp.RunID = "other"
	if err := store.SaveCheckpoint(ctx, cp, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadCheckpoint(ctx, cp.RunID); err != nil {
		t.Fatal(err)
	}
}

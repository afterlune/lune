package sqlite

import (
	"context"
	"errors"
	"github.com/afterlune/lune"
	"os"
	"path/filepath"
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
			ref := storage.CheckpointRef{SessionID: "s", RunID: "run", ExecutionID: "turn", Revision: 1}
			answer := storage.ResumeInput{RunID: "run", InvocationID: "turn", CallID: "wait", Payload: []byte("true")}
			if _, err := store.PutResumeInput(ctx, ref, answer); err != nil {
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
			ref.Revision = 2
			if added, err := store.PutResumeInput(ctx, ref, answer); err != nil || added {
				t.Fatalf("lost receipt %v %v", added, err)
			}
			inherited := answer
			inherited.InvocationID = "original-owner"
			if added, err := store.PutResumeInput(ctx, ref, inherited); err != nil || !added {
				t.Fatalf("save inherited reply: %v", err)
			}
			conflict(store.DeleteCheckpoint(ctx, "run", "turn", 1))
			conflict(store.DeleteCheckpoint(ctx, "run", "other", 2))
			if replies, err := store.ResumeInputs(ctx, "s", "run"); err != nil || len(replies) != 1 {
				t.Fatalf("stale deletion lost reply: %v", err)
			}
			if err := store.DeleteCheckpoint(ctx, "run", "turn", 2); err != nil {
				t.Fatal(err)
			}
			if replies, err := store.ResumeInputs(ctx, "s", "run"); err != nil || len(replies) != 0 {
				t.Fatalf("remaining replies: %d, %v", len(replies), err)
			}
		})
	}
}

func TestStorageFormatIsolation(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"lune.db", "execution-format"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	db, err := Open(t.Context(), dir, Options{Exclusive: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, DatabaseFile)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"lune.db", "execution-format"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(data) != "original" {
			t.Fatalf("%s changed: %v", name, err)
		}
	}
}

func TestPortableSessionReopensForNextTurn(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	open := func() *Store {
		db, err := Open(ctx, dir, Options{Exclusive: true})
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	cfg := lune.Config{Store: db.Session(), Model: lune.ModelFunc(func(ctx context.Context, r lune.Request) (lune.Turn, error) {
		return lune.Turn{Text: r.Context[0].User.Display() + r.Context[len(r.Context)-1].User.Display()}, nil
	})}
	s, err := lune.NewSession(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Run(ctx, "first"); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer db.Close()
	cfg.Store = db.Session()
	s, err = lune.OpenSession(ctx, s.ID(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.Run(ctx, "second")
	if err != nil || result.Answer != "firstsecond" {
		t.Fatalf("second turn: %+v %v", result, err)
	}
}

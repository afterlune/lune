package sqlite

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func TestUnifiedLuneDBHostsSessionsDocumentsAndCheckpoints(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := Open(ctx, dir, Options{Exclusive: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	// Single database file exists; legacy dual files are NOT created.
	if _, err := os.Stat(filepath.Join(dir, DatabaseFile)); err != nil {
		t.Fatalf("expected %s: %v", DatabaseFile, err)
	}
	for _, legacy := range []string{"sessions.db", "executions-v3.db"} {
		if _, err := os.Stat(filepath.Join(dir, legacy)); !os.IsNotExist(err) {
			t.Fatalf("legacy file %s should not be created", legacy)
		}
	}

	// Verify session + document + loop tables all coexist in the same DB.
	tables := map[string]bool{}
	rows, err := store.DB().QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		tables[name] = true
	}
	rows.Close()
	for _, want := range []string{"sessions", "session_documents", "session_document_receipts", "tool_invocations", "execution_checkpoints"} {
		if !tables[want] {
			t.Fatalf("missing table %q in unified %s; got %v", want, DatabaseFile, tables)
		}
	}

	// SessionStore + DocumentStore + LeaseGuard + CheckpointStore all work over shared DB.
	sess := store.Session()
	if err := sess.Create(ctx, storage.Snapshot{ID: "s1", Workspace: "ws", Data: json.RawMessage(`{"title":"unified"}`)}); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := sess.MutateDocument(ctx, "s1", "lune.goal", "active", "r1",
		func(*storage.Document) (*storage.Document, error) {
			return &storage.Document{Data: json.RawMessage(`{"objective":"ship"}`)}, nil
		}, nil); err != nil || !changed {
		t.Fatalf("MutateDocument: changed=%v err=%v", changed, err)
	}
	lease, err := store.AcquireSession(ctx, "s1")
	if err != nil {
		t.Fatalf("AcquireSession: %v", err)
	}
	if err := lease.Release(ctx); err != nil {
		t.Fatalf("lease.Release: %v", err)
	}
	if err := sess.SaveCheckpoint(ctx, storage.Checkpoint{RunID: "run-1", ExecutionID: "exec", Revision: 1, Payload: json.RawMessage("{}")}, nil); err != nil {
		t.Fatal(err)
	}
	loaded, err := sess.LoadCheckpoint(ctx, "run-1")
	if err != nil || loaded.RunID != "run-1" {
		t.Fatalf("loop Load: %+v, %v", loaded, err)
	}
}

func TestFreshExecutionFormat(t *testing.T) {
	dir := t.TempDir()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.WriteFile(filepath.Join(dir, "lune-v5.db"+suffix), []byte("untouched"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	db, err := Open(t.Context(), dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if DatabaseFile != "lune-v6.db" {
		t.Fatal(DatabaseFile)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		b, err := os.ReadFile(filepath.Join(dir, "lune-v5.db"+suffix))
		if err != nil || string(b) != "untouched" {
			t.Fatal("previous database touched", err)
		}
	}
}

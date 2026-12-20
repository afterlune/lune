package sqlite

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/afterlune/lune/core/storage"
	graph "github.com/afterlune/luneGraph"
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

	// Verify session + document + graph tables all coexist in the same DB.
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
	for _, want := range []string{"sessions", "session_documents", "session_document_receipts", "tool_invocations", "checkpoints", "invocations", "groups"} {
		if !tables[want] {
			t.Fatalf("missing table %q in unified %s; got %v", want, DatabaseFile, tables)
		}
	}

	// SessionStore + DocumentStore + LeaseGuard + GraphStore all work over shared DB.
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
	gs := store.Graph()
	if err := gs.Create(ctx, graph.Checkpoint[json.RawMessage]{
		FormatVersion: graph.CheckpointFormatVersion,
		RunID:         "run-1", DefinitionID: "lune-v4", Revision: 1,
	}); err != nil {
		t.Fatalf("graph Create: %v", err)
	}
	loaded, err := gs.Load(ctx, "run-1")
	if err != nil || loaded.RunID != "run-1" {
		t.Fatalf("graph Load: %+v, %v", loaded.Header(), err)
	}
}

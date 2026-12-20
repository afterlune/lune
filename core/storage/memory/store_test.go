package memory

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/afterlune/lune/core/storage"
)

func TestSessionAndDocumentStore(t *testing.T) {
	ctx := context.Background()
	s := NewSessionStore()
	defer s.Close()
	gs := NewGraphStore()
	defer gs.Close()

	if err := s.Create(ctx, storage.Snapshot{ID: "s1", Workspace: "ws", Data: json.RawMessage(`{"title":"hello"}`)}); err != nil {
		t.Fatal(err)
	}
	doc, changed, err := s.MutateDocument(ctx, "s1", "ext.test", "k1", "rc1",
		func(*storage.Document) (*storage.Document, error) {
			return &storage.Document{Data: json.RawMessage(`{"v":1}`)}, nil
		},
		func(*storage.Document) json.RawMessage {
			return json.RawMessage(`{"kind":"extension"}`)
		},
	)
	if err != nil || !changed || doc.Version != 1 {
		t.Fatalf("mutate failed: doc=%+v changed=%v err=%v", doc, changed, err)
	}
	_, changed, err = s.MutateDocument(ctx, "s1", "ext.test", "k1", "rc1",
		func(*storage.Document) (*storage.Document, error) {
			t.Fatal("duplicate receipt must not re-run mutate")
			return nil, nil
		}, nil,
	)
	if err != nil || changed {
		t.Fatalf("expected idempotent no-op, got changed=%v err=%v", changed, err)
	}
	if deleted, err := s.Delete(ctx, "s1", "ws"); err != nil || !deleted {
		t.Fatalf("delete failed: deleted=%v err=%v", deleted, err)
	}
	if docs, err := s.ListDocuments(ctx, "s1", "ext.test"); err != nil || len(docs) != 0 {
		t.Fatalf("expected empty docs after delete, got %+v err=%v", docs, err)
	}
}

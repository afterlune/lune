package session

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func TestDocumentStoreCRUDReceiptsAndEvents(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.Create(ctx, Snapshot{ID: "s1", Workspace: "ws", UpdatedAt: time.Now(), Data: json.RawMessage(`{"title":"t"}`)}); err != nil {
		t.Fatal(err)
	}

	// Missing document returns false.
	if doc, found, err := store.GetDocument(ctx, "s1", "lune.goal", "active"); err != nil || found || doc != nil {
		t.Fatalf("expected missing document, got doc=%v found=%v err=%v", doc, found, err)
	}

	// Insert with event + receiptKey.
	doc, changed, err := store.MutateDocument(ctx, "s1", "lune.goal", "active", "r1",
		func(cur *storage.Document) (*storage.Document, error) {
			if cur != nil {
				t.Fatal("expected nil current doc")
			}
			return &storage.Document{Data: json.RawMessage(`{"count":1}`)}, nil
		},
		func(next *storage.Document) json.RawMessage {
			return json.RawMessage(`{"kind":"extension","extension":{"extension":"lune.goal","type":"updated"}}`)
		},
	)
	if err != nil || !changed || doc.Version != 1 {
		t.Fatalf("insert failed: doc=%+v changed=%v err=%v", doc, changed, err)
	}

	// Duplicate receiptKey is idempotent and does not bump version or emit another event.
	doc2, changed2, err := store.MutateDocument(ctx, "s1", "lune.goal", "active", "r1",
		func(cur *storage.Document) (*storage.Document, error) {
			t.Fatal("mutate should not be called on duplicate receipt")
			return nil, nil
		},
		func(next *storage.Document) json.RawMessage {
			t.Fatal("event should not be called on duplicate receipt")
			return nil
		},
	)
	if err != nil || changed2 || doc2 == nil || doc2.Version != 1 {
		t.Fatalf("duplicate receipt failed: doc=%+v changed=%v err=%v", doc2, changed2, err)
	}

	// Update with new receiptKey bumps version to 2.
	doc3, changed3, err := store.MutateDocument(ctx, "s1", "lune.goal", "active", "r2",
		func(cur *storage.Document) (*storage.Document, error) {
			if cur == nil || cur.Version != 1 {
				t.Fatalf("unexpected current doc: %+v", cur)
			}
			return &storage.Document{Data: json.RawMessage(`{"count":2}`)}, nil
		}, nil,
	)
	if err != nil || !changed3 || doc3.Version != 2 {
		t.Fatalf("update failed: doc=%+v changed=%v err=%v", doc3, changed3, err)
	}

	docs, err := store.ListDocuments(ctx, "s1", "lune.goal")
	if err != nil || len(docs) != 1 || string(docs[0].Data) != `{"count":2}` {
		t.Fatalf("list failed: docs=%+v err=%v", docs, err)
	}

	events, err := store.RuntimeEventsAfter(ctx, "s1", 0, 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("expected 1 event, got %d err=%v", len(events), err)
	}

	// Session deletion cascades documents and receipts.
	if deleted, err := store.Delete(ctx, "ws", storage.SessionDeletion{ID: "s1"}); err != nil || !deleted {
		t.Fatalf("delete session failed: deleted=%v err=%v", deleted, err)
	}
	docs, err = store.ListDocuments(ctx, "s1", "lune.goal")
	if err != nil || len(docs) != 0 {
		t.Fatalf("expected empty documents after session delete, got %+v err=%v", docs, err)
	}
}

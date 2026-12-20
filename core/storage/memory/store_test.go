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

func TestSessionSnakeCaseFieldsAndOwnershipGroups(t *testing.T) {
	ctx := context.Background()
	s := NewSessionStore()
	defer s.Close()

	if err := s.Create(ctx, storage.Snapshot{ID: "s2", Workspace: "ws", Data: json.RawMessage(`{"title":"keep","settings":{"model_profile":"main"},"history":[{"role":"user"}]}`)}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateConversation(ctx, "s2", "ws", json.RawMessage(`[{"role":"user"},{"role":"assistant"}]`), json.RawMessage(`[{"mc":1}]`), "ctx-key", json.RawMessage(`{"ac":1}`)); err != nil {
		t.Fatal(err)
	}
	sn, err := s.Get(ctx, "s2", "ws")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(sn.Data, &m); err != nil {
		t.Fatal(err)
	}
	if m["model_context_key"] != "ctx-key" || m["model_context"] == nil || m["agent_context"] == nil {
		t.Fatalf("expected snake_case conversation fields, got %s", sn.Data)
	}
	if _, bad := m["modelContext"]; bad {
		t.Fatalf("unexpected camelCase field in %s", sn.Data)
	}
	if _, bad := m["agentContext"]; bad {
		t.Fatalf("unexpected camelCase field in %s", sn.Data)
	}

	if err := s.ModifyUsage(ctx, "s2", "ws", func(json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"task_usage":{"total_tokens":5},"session_usage":{"total_tokens":10},"title":"must-ignore"}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ResetTaskUsage(ctx, "s2", "ws"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AdmitToolApproval(ctx, "s2", "ws", "exec-1", storage.GraphResumeInput{
		RunID: "r1", InvocationID: "i1", CallID: "c1", Payload: []byte(`"allow"`),
	}, func(json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"approvals":[{"tool":"echo"}],"path_grants":[{"path":"/ext","access":"read"}],"title":"must-ignore"}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	sn, err = s.Get(ctx, "s2", "ws")
	if err != nil {
		t.Fatal(err)
	}
	m = nil
	if err := json.Unmarshal(sn.Data, &m); err != nil {
		t.Fatal(err)
	}
	if m["title"] != "keep" {
		t.Fatalf("ownership group mutation clobbered title: %s", sn.Data)
	}
	if su, _ := m["session_usage"].(map[string]any); su["total_tokens"] != float64(10) {
		t.Fatalf("session_usage missing or altered: %s", sn.Data)
	}
	if tu, _ := m["task_usage"].(map[string]any); len(tu) != 0 {
		t.Fatalf("task_usage not reset: %s", sn.Data)
	}
	if ap, _ := m["approvals"].([]any); len(ap) != 1 {
		t.Fatalf("approvals missing: %s", sn.Data)
	}
	if pg, _ := m["path_grants"].([]any); len(pg) != 1 {
		t.Fatalf("path_grants missing: %s", sn.Data)
	}
}

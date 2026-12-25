package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/afterlune/lune/app/internal/host/storage"
	"testing"
)

func TestSharedHistorySurvivesRollbackAndOwnerDeletion(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := t.Context()
	items := make([]int, pageItems*2+1)
	for i := range items {
		items[i] = i
	}
	raw, _ := json.Marshal(items)
	data := json.RawMessage(fmt.Sprintf(`{"history":%s,"model_context":%s}`, raw, raw))
	count := func(n int) {
		t.Helper()
		var got int
		if err := s.db.QueryRow("SELECT count(*) FROM history_blocks").Scan(&got); err != nil || got != n {
			t.Fatalf("blocks=%d want %d: %v", got, n, err)
		}
	}
	for _, id := range []string{"parent", "fork"} {
		if err := s.Create(ctx, Snapshot{ID: id, Workspace: "w", Data: data}); err != nil {
			t.Fatal(err)
		}
		count(3)
	}
	cp := storage.Checkpoint{RunID: "parent", ExecutionID: "e", Revision: 1, Payload: json.RawMessage(fmt.Sprintf(`{"State":{"transcript":%s,"history":%s}}`, raw, raw))}
	if err := s.SaveCheckpoint(ctx, cp, nil); err != nil {
		t.Fatal(err)
	}
	count(3)
	bad := cp
	bad.Revision = 3
	bad.Payload = json.RawMessage(`{"State":{"transcript":["uncommitted"]}}`)
	if err := s.SaveCheckpoint(ctx, bad, nil); !errors.Is(err, storage.ErrCheckpointConflict) {
		t.Fatal(err)
	}
	count(3)
	for _, id := range []string{"parent", "fork"} {
		v, err := s.Get(ctx, id, "w")
		if err != nil || !bytes.Equal(v.Data, data) {
			t.Fatalf("snapshot %s: %v", id, err)
		}
		if ok, err := s.Delete(ctx, id, "w"); !ok || err != nil {
			t.Fatalf("delete: %v", err)
		}
		count(3)
	}
	got, err := s.LoadCheckpoint(ctx, cp.RunID)
	if err != nil || !bytes.Equal(got.Payload, cp.Payload) {
		t.Fatalf("checkpoint: %v", err)
	}
	if err = s.DeleteCheckpoint(ctx, cp.RunID, cp.ExecutionID, 1); err != nil {
		t.Fatal(err)
	}
	count(0)
}

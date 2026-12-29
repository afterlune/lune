package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/afterlune/lune/app/internal/host/storage"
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
		if ok, err := s.Delete(ctx, "w", storage.SessionDeletion{ID: id}); !ok || err != nil {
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

func TestTimelineResumptionValidatesSessionAndPrefix(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := t.Context()
	items := make([]json.RawMessage, pageItems*3+3)
	for i := range items {
		items[i] = json.RawMessage(`{"type":"message","role":"user","content":"go"}`)
	}
	read := func(id, token string, n int) *storage.TimelineSlice {
		t.Helper()
		b, err := json.Marshal(items[:n])
		if err != nil {
			t.Fatal(err)
		}
		if err = s.UpdateHistory(ctx, id, "w", b); err != nil {
			t.Fatal(err)
		}
		v, err := s.ReadView(ctx, id, "w", "run", storage.ViewQuery{Delta: true, Since: token})
		if err != nil || v.Timeline == nil {
			t.Fatal(err)
		}
		return v.Timeline
	}
	for _, id := range []string{"s", "fork"} {
		if err := s.Create(ctx, Snapshot{ID: id, Workspace: "w", Data: json.RawMessage("{}")}); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []int{1, pageItems - 1, pageItems, pageItems + 1, pageItems * 3} {
		base := read("s", "", n)
		delta := read("s", base.Revision, n+1)
		if delta.Start != n || len(delta.Items) != 1 {
			t.Fatalf("failed to resume at %d, start %d", n, delta.Start)
		}
		if read("fork", base.Revision, n+1).Start != 0 {
			t.Fatal("cross-session prefix")
		}
		if read("s", delta.Revision, n).Start != 0 {
			t.Fatal("rewind accepted future cursor")
		}
	}
	rewound := read("s", "", 1)
	v, err := s.ReadView(ctx, "s", "w", "run", storage.ViewQuery{Delta: true, Offset: pageItems})
	if err != nil || v.Timeline == nil || v.Timeline.Revision != rewound.Revision || v.Timeline.Start != 1 {
		t.Fatalf("missing replacement revision for stale offset: %v", err)
	}
	token := read("s", "", len(items)-1).Revision
	items[0] = json.RawMessage(`{"type":"message","role":"user","content":"changed"}`)
	if read("s", token, len(items)).Start != 0 {
		t.Fatal("edit accepted stale cursor")
	}
}

func TestTaskHeadersIgnoreConversationBodies(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := t.Context()
	if err := s.Create(ctx, Snapshot{ID: "s", Workspace: "w", Data: json.RawMessage(`{"archived":true,"history":[1]}`)}); err != nil {
		t.Fatal(err)
	}
	cp := storage.Checkpoint{RunID: storage.SessionRunID("s"), ExecutionID: "e", Revision: 1, Payload: json.RawMessage(`{"Completed":true,"State":{"transcript":[1]}}`)}
	if err := s.SaveCheckpoint(ctx, cp, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("ALTER TABLE history_blocks RENAME TO inaccessible_blocks"); err != nil {
		t.Fatal(err)
	}
	header, err := s.LoadCheckpointHeader(ctx, cp.RunID)
	if err != nil || header.ExecutionID != "e" || header.Revision != cp.Revision {
		t.Fatal(header.ExecutionID, header.Revision, err)
	}
	query := storage.ViewQuery{MetadataOnly: true}
	view, err := s.ReadView(ctx, "s", "w", cp.RunID, query)
	if err != nil || view.CheckpointHeader == nil || view.Checkpoint != nil || view.CheckpointHeader.ExecutionID != "e" {
		t.Fatal("missing checkpoint metadata", err)
	}
	if _, err = s.LoadCheckpoint(ctx, cp.RunID); err == nil {
		t.Fatal("full read ignored inaccessible history")
	}
	rows, err := s.TaskHeaders(ctx, "w")
	if err != nil || len(rows) != 1 || rows[0].CheckpointExecution != "e" || !rows[0].Completed {
		t.Fatal(rows, err)
	}
	if _, err := s.db.Exec("INSERT INTO turn_results(session_id,execution_id,status,updated_at) VALUES('s','e','completed',0)"); err != nil {
		t.Fatal(err)
	}
	view, err = s.ReadView(ctx, "s", "w", cp.RunID, query)
	if err != nil || view.CheckpointHeader != nil || view.Checkpoint != nil {
		t.Fatal("terminal receipt did not hide the checkpoint", err)
	}
	rows, err = s.TaskHeaders(ctx, "w")
	if err != nil || len(rows) != 1 || rows[0].CheckpointExecution != "" {
		t.Fatal(rows, err)
	}
}

func TestExecutionReadChecksBothStreams(t *testing.T) {
	for _, stream := range []string{"t", "m"} {
		t.Run(stream, func(t *testing.T) {
			s, _ := openTestStore(t)
			ctx := t.Context()
			data := json.RawMessage(`{"history":[1,2,3],"model_context":[3]}`)
			if err := s.Create(ctx, Snapshot{ID: "s", Workspace: "w", Data: data}); err != nil {
				t.Fatal(err)
			}
			sn, err := s.ExecutionSession(ctx, "s", "w")
			if err != nil || sn.Prefix.Transcript.Count != 3 || sn.Prefix.Context.Count != 1 || bytes.Contains(sn.Data, []byte("[1,2,3]")) {
				t.Fatal("incorrect partial read", err)
			}
			if _, err := s.db.Exec("UPDATE history_pages SET digest=zeroblob(32) WHERE owner=?", stream+":s:s"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.ExecutionSession(ctx, "s", "w"); !errors.Is(err, storage.ErrCheckpointConflict) {
				t.Fatal("bad digest accepted", err)
			}
		})
	}
}

func TestTranscriptForkSharesOnlyDisplayPages(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := t.Context()
	data := json.RawMessage(`{"history":[1,2],"model_context":[3],"history_origins":[{"start":0,"count":2}],"title":"private"}`)
	if err := s.Create(ctx, Snapshot{ID: "s", Workspace: "w", Data: data}); err != nil {
		t.Fatal(err)
	}
	source, err := s.Header(ctx, "s", "w")
	if err != nil {
		t.Fatal(err)
	}
	dst := Snapshot{ID: "fork", Workspace: "w", Data: json.RawMessage(`{"history":[]}`)}
	if _, _, err := s.ForkTranscript(ctx, "s", dst.UpdatedAt, dst); !errors.Is(err, storage.ErrCheckpointConflict) {
		t.Fatal("accepted stale version", err)
	}
	raw, origins, err := s.ForkTranscript(ctx, "s", source.UpdatedAt, dst)
	if err != nil || string(raw) != "[1,2]" || len(origins) != 1 {
		t.Fatal("bad fork", err)
	}
	if _, err := s.Delete(ctx, "w", storage.SessionDeletion{ID: "s"}); err != nil {
		t.Fatal(err)
	}
	saved, err := s.Get(ctx, "fork", "w")
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(saved.Data, &fields); err != nil || len(fields) != 2 || string(fields["history"]) != "[1,2]" || string(fields["history_origins"]) == "[]" {
		t.Fatal("fork did not preserve just the display data", err)
	}
}

func TestVisitTranscriptInvocations(t *testing.T) {
	db, _ := openTestStore(t)
	ctx := t.Context()
	items := make([]int, pageItems*2+1)
	origins := []storage.Origin{
		{Start: 0, Count: 1, ExecutionID: "first", InvocationID: "a"},
		{Start: pageItems, Count: 1, ExecutionID: "no-invocation", InputID: "i"},
		{Start: pageItems * 2, Count: 1, ExecutionID: "last", InvocationID: "b"},
	}
	data, _ := json.Marshal(map[string]any{storage.FieldHistory: items, storage.FieldOrigins: origins})
	if err := db.Create(ctx, Snapshot{ID: "session", Workspace: "workspace", Data: data}); err != nil {
		t.Fatal(err)
	}
	check := func(workspace string, stop bool, want string) {
		t.Helper()
		var seen string
		err := db.VisitTranscriptInvocations(ctx, "session", workspace, func(exec, inv string) bool {
			seen += exec + "/" + inv + " "
			return !stop
		})
		if err != nil || seen != want {
			t.Fatal(seen, err)
		}
	}
	check("foreign", false, "")
	check("workspace", true, "last/b ")
	check("workspace", false, "last/b first/a ")
	history, _ := json.Marshal(items[:pageItems])
	if err := db.UpdateHistory(ctx, "session", "workspace", history); err != nil {
		t.Fatal(err)
	}
	check("workspace", false, "first/a ")
}

package agentloop

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

type conversationFixture struct {
	db     *sqlite.Store
	store  storage.SessionStore
	writer Checkpoints
	cp     Checkpoint
}

func mustPersist(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func conversation(t testing.TB, n int) *conversationFixture {
	t.Helper()
	ctx := t.Context()
	db, err := sqlite.Open(ctx, t.TempDir(), sqlite.Options{})
	mustPersist(t, err)
	t.Cleanup(func() { db.Close() })
	s := db.Session()
	f := &conversationFixture{db: db, store: s}
	f.writer = SessionCheckpoints(Checkpoints{Store: s}, "s", nil)
	state := &f.cp.State
	state.RunID = storage.SessionRunID("s")
	state.ExecutionID = "e"
	for i := 0; i < n; i++ {
		f.append(fmt.Sprintf("message %d", i))
	}
	state.Origins = []storage.Origin{{Start: 0, Count: n, ExecutionID: "previous"}}
	data, err := json.Marshal(map[string]any{"history": state.Transcript, "model_context": state.History, "history_origins": state.Origins})
	mustPersist(t, err)
	mustPersist(t, s.Create(ctx, storage.Snapshot{ID: "s", Workspace: "w", Data: data}))
	saved, err := s.Get(ctx, "s", "w")
	mustPersist(t, err)
	state.prefix = saved.Prefix
	return f
}

func (f *conversationFixture) append(text string) {
	state := &f.cp.State
	msg := model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(text)}
	state.recordOrigin(len(state.Transcript.Items), 1, "user", "")
	state.Transcript.Items = append(state.Transcript.Items, msg)
	state.History.Items = append(state.History.Items, msg)
}

func (f *conversationFixture) queue(t testing.TB) storage.TurnCompletion {
	t.Helper()
	id := f.cp.State.ExecutionID
	data := json.RawMessage("{}")
	_, _, err := f.store.EnqueueTurn(t.Context(), storage.QueuedTurn{SessionID: "s", ExecutionID: id, QueueID: id, Request: data}, data)
	mustPersist(t, err)
	return storage.TurnCompletion{SessionID: "s", QueueID: id, ExecutionID: id, Event: data, Status: "completed", ContextKey: "profile",
		Conversation: &storage.CheckpointRef{RunID: f.cp.State.RunID, SessionID: "s", ExecutionID: id, Revision: f.cp.Revision}}
}

func TestConversationCheckpointTransaction(t *testing.T) {
	ctx := t.Context()
	for _, n := range []int{256, 257, 383} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f := conversation(t, n)
			cp := &f.cp
			run := cp.State.RunID
			view := func(since string) *storage.TimelineSlice {
				v, err := f.store.(storage.ViewReader).ReadView(ctx, "s", "w", run, storage.ViewQuery{Delta: true, Since: since})
				mustPersist(t, err)
				if v.Timeline == nil {
					t.Fatal("missing timeline")
				}
				return v.Timeline
			}
			before := view("")
			f.append("request")
			prefix := cp.State.prefix
			cp.State.prefix.Context.Digest = nil
			if err := f.writer.Save(ctx, cp); !errors.Is(err, storage.ErrCheckpointConflict) || cp.Revision != 0 {
				t.Fatalf("bad prefix: rev=%d err=%v", cp.Revision, err)
			}
			cp.State.prefix = prefix
			mustPersist(t, f.writer.Save(ctx, cp))
			var pages int
			mustPersist(t, f.db.DB().QueryRow("SELECT count(*) FROM history_pages WHERE owner IN (?,?)", "t:c:"+run, "m:c:"+run).Scan(&pages))
			if pages != 2 {
				t.Fatalf("copied prefix: %d pages", pages)
			}
			stale := *cp
			if v := view(before.Revision); v.Start != n || len(v.Items) != 1 {
				t.Fatalf("append since old cursor: start=%d len=%d", v.Start, len(v.Items))
			}
			verify := func(want Checkpoint) {
				t.Helper()
				got, err := f.store.LoadCheckpoint(ctx, run)
				mustPersist(t, err)
				body, err := json.Marshal(want)
				mustPersist(t, err)
				if !bytes.Equal(body, got.Payload) {
					t.Fatalf("reconstructed checkpoint differs from snapshot (%d vs %d bytes)", len(got.Payload), len(body))
				}
			}
			verify(stale)
			turn := f.queue(t)
			if _, err := f.store.CompleteQueuedTurn(ctx, turn); !errors.Is(err, storage.ErrCheckpointConflict) {
				t.Fatalf("incomplete promotion: %v", err)
			}
			reply := storage.ResumeInput{SessionID: "s", RunID: run, InvocationID: "i", CallID: "c", Payload: []byte("{}")}
			_, err := f.store.PutResumeInput(ctx, *turn.Conversation, reply)
			mustPersist(t, err)
			cp.State.markCommitted()
			f.append("reply")
			cp.Completed = true
			if n != 256 {
				cp.State.prefix.Context = storage.HistoryPrefix{}
				cp.State.History = *model.NewResponseInputItems(cp.State.History.Items[n:]...)
			}
			next := *cp
			next.Revision++
			record := storage.Checkpoint{RunID: run, ExecutionID: "e", Revision: next.Revision}
			bad := reply
			bad.Payload = []byte("false")
			if err := f.writer.Write(ctx, record, next, &bad); !errors.Is(err, storage.ErrCheckpointConflict) {
				t.Fatalf("wrong reply accepted: %v", err)
			}
			verify(stale)
			mustPersist(t, f.writer.Write(ctx, record, next, &reply))
			verify(next)
			if err := f.writer.Save(ctx, &stale); !errors.Is(err, storage.ErrCheckpointConflict) || stale.Revision != 1 {
				t.Fatalf("stale save: %v", err)
			}
			if _, err := f.store.CompleteQueuedTurn(ctx, turn); !errors.Is(err, storage.ErrCheckpointConflict) {
				t.Fatalf("stale promotion: %v", err)
			}
			turn.Conversation.Revision = next.Revision
			_, err = f.db.DB().Exec("CREATE TRIGGER fail_receipt BEFORE INSERT ON turn_results BEGIN SELECT RAISE(ABORT,'test'); END")
			mustPersist(t, err)
			if _, err = f.store.CompleteQueuedTurn(ctx, turn); err == nil {
				t.Fatal("missing fault")
			}
			verify(next)
			old, err := f.store.Get(ctx, "s", "w")
			mustPersist(t, err)
			if old.Prefix.Transcript.Count != n {
				t.Fatal("failed commit changed session")
			}
			_, err = f.db.DB().Exec("DROP TRIGGER fail_receipt")
			mustPersist(t, err)
			_, err = f.store.CompleteQueuedTurn(ctx, turn)
			mustPersist(t, err)
			if _, err = f.store.LoadCheckpoint(ctx, run); !errors.Is(err, storage.ErrCheckpointNotFound) {
				t.Fatalf("checkpoint not consumed: %v", err)
			}
			saved, err := f.store.Get(ctx, "s", "w")
			mustPersist(t, err)
			var fields map[string]json.RawMessage
			mustPersist(t, json.Unmarshal(saved.Data, &fields))
			history, _ := json.Marshal(cp.State.Transcript)
			origins, _ := json.Marshal(cp.State.Origins)
			provider, _ := json.Marshal(cp.State.History)
			if n == 256 {
				provider = []byte("null")
			}
			if !bytes.Equal(fields["history"], history) || !bytes.Equal(fields["history_origins"], origins) || !bytes.Equal(fields["model_context"], provider) || saved.Prefix.Context.Count != len(cp.State.History.Items) {
				t.Fatal("incorrect promoted history, attribution, or model context")
			}
			if v := view(before.Revision); v.Start != n || len(v.Items) != 2 {
				t.Fatalf("promoted cursor: %d/%d", v.Start, len(v.Items))
			}
			cp.State.prefix = saved.Prefix
			cp.State.ExecutionID = "next"
			cp.Completed = false
			cp.Revision = 0
			f.append("next")
			mustPersist(t, f.writer.Save(ctx, cp))
			verify(*cp)
		})
	}
}

// Measure persistence after the host has prepared the model input. Recovery
// includes both SQLite expansion and decoding the typed kernel checkpoint.
func BenchmarkConversationWrites(b *testing.B) {
	for _, n := range []int{1000, 10000, 100000} {
		for _, op := range []string{"snapshot", "checkpoint", "complete", "recover"} {
			b.Run(fmt.Sprintf("%d/%s", n, op), func(b *testing.B) {
				f := conversation(b, n)
				ctx := b.Context()
				cp := &f.cp
				if op == "snapshot" {
					f.writer.Write = nil
				}
				f.append("first")
				mustPersist(b, f.writer.Save(ctx, cp))
				changes := func() int64 {
					var rows int64
					mustPersist(b, f.db.DB().QueryRow("SELECT total_changes()").Scan(&rows))
					return rows
				}
				var rows int64
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					var turn storage.TurnCompletion
					if op != "recover" {
						cp.State.markCommitted()
						f.append("next")
					}
					if op == "complete" {
						if i > 0 {
							cp.State.ExecutionID = fmt.Sprint(i)
							cp.Revision = 0
							saved, err := f.store.Get(ctx, "s", "w")
							mustPersist(b, err)
							cp.State.prefix = saved.Prefix
						}
						cp.Completed = true
						mustPersist(b, f.writer.Save(ctx, cp))
						turn = f.queue(b)
					}
					start := changes()
					b.StartTimer()
					switch op {
					case "complete":
						_, err := f.store.CompleteQueuedTurn(ctx, turn)
						mustPersist(b, err)
					case "recover":
						recovered, err := f.writer.Load(ctx, cp.State.RunID)
						mustPersist(b, err)
						if len(recovered.State.Transcript.Items) != n+1 {
							b.Fatal("short recovery")
						}
					default:
						mustPersist(b, f.writer.Save(ctx, cp))
					}
					b.StopTimer()
					rows += changes() - start
				}
				b.ReportMetric(float64(rows)/float64(b.N), "rows/op")
			})
		}
	}
}

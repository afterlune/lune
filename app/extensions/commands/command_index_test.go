package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type countedCommands struct {
	Store
	reads []string
}

func (c *countedCommands) GetCommand(ctx context.Context, session, id string) (Record, error) {
	c.reads = append(c.reads, id)
	return c.Store.GetCommand(ctx, session, id)
}

func indexedStore(t testing.TB, backend string) (storage.SessionStore, *countedCommands, *Manager) {
	t.Helper()
	ctx := t.Context()
	var db storage.SessionStore
	if backend == "sqlite" {
		s, err := session.Open(filepath.Join(t.TempDir(), "commands.db"))
		if err != nil {
			t.Fatal(err)
		}
		db = s
	} else {
		db = memory.NewSessionStore()
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Create(ctx, storage.Snapshot{ID: "s", Workspace: "w", Data: json.RawMessage("{}")}); err != nil {
		t.Fatal(err)
	}
	docs := &countedCommands{Store: NewDocumentStore(db)}
	executor := immediateWorker{func(context.Context, tool.CommandRequest) (tool.CommandResult, error) { panic("unexpected launch") }}
	m, err := New(ctx, docs, executor, tool.CommandOptions{WorkerRoot: t.TempDir()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return db, docs, m
}

func recordForIndex(t testing.TB, docs Store, id string, background bool, n int) Record {
	t.Helper()
	ctx := t.Context()
	r := Record{Supervised: true, Info: tool.CommandInfo{ID: id, SessionID: "s", ExecutionID: "old", AgentID: "lead", InvocationID: id, Command: "fixture", Status: tool.CommandRunning, Background: background}, Request: tool.CommandRequest{Command: "fixture", InvocationID: id, Background: background}}
	if err := docs.SaveCommand(ctx, &r); err != nil {
		t.Fatal(err)
	}
	if n >= 0 {
		r.Info.Status = tool.CommandSucceeded
		r.Output = make([]byte, n)
		r.End = int64(n)
		if err := docs.SaveCommand(ctx, &r); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func TestCommandMetadataQueries(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			db, docs, m := indexedStore(t, backend)
			first := recordForIndex(t, docs, "a", false, 128<<10)
			recordForIndex(t, docs, "b", false, 10)
			if !m.HasReadable(ctx, "s", "old", "lead") || m.HasReadable(ctx, "s", "new", "lead") || m.HasReadable(ctx, "s", "old", "worker") {
				t.Fatal("wrong execution visibility")
			}
			if err := m.RestoreSession(ctx, "s"); err != nil {
				t.Fatal(err)
			}
			if err := m.RequireIdle(ctx, "s"); err != nil {
				t.Fatal(err)
			}
			if list, err := m.List(ctx, "s", ""); err != nil || len(list) != 2 || list[0].ID != "a" {
				t.Fatal(list, err)
			}
			if len(docs.reads) != 0 {
				t.Fatal("loaded historical bodies", docs.reads)
			}
			if _, ok, err := m.Recover(ctx, tool.CallIdentity{SessionID: "s", ExecutionID: "old", AgentID: "lead", InvocationID: "b"}, "fixture"); err != nil || !ok || len(docs.reads) != 1 || docs.reads[0] != "b" {
				t.Fatal(ok, err, docs.reads)
			}
			if page, err := m.Read(ctx, "s", first.Info.ID, "old", "lead", tool.CommandReadOptions{Cursor: 7}); err != nil || page.NextCursor != ReadLimit+7 {
				t.Fatal(page.NextCursor, err)
			}
			live := recordForIndex(t, docs, "c", true, -1)
			if !m.HasReadable(ctx, "s", "new", "other") || m.HasReadable(ctx, "another", "new", "other") {
				t.Fatal("wrong background service visibility")
			}
			q := storage.CommandQuery{SessionID: "s", ActiveOnly: true}
			headers, err := db.CommandHeaders(ctx, q)
			if err != nil || len(headers) != 1 || headers[0].Info.ID != "c" || !headers[0].Supervised {
				t.Fatal(headers, err)
			}
			if s, ok := db.(*session.Store); ok {
				if ids, err := s.ActiveCommandSessions(ctx, "w"); err != nil || len(ids) != 1 || ids[0] != "s" {
					t.Fatal(ids, err)
				}
				if ids, err := s.ActiveCommandSessions(ctx, "other"); err != nil || len(ids) != 0 {
					t.Fatal(ids, err)
				}
			}
			live.Info.Status = tool.CommandCancelled
			if err := docs.SaveCommand(ctx, &live); err != nil {
				t.Fatal(err)
			}
			if list, err := db.CommandHeaders(ctx, q); err != nil || len(list) != 0 {
				t.Fatal(list, err)
			}
			if ok, err := db.Delete(ctx, "w", storage.SessionDeletion{ID: "s"}); err != nil || !ok {
				t.Fatal(ok, err)
			}
			if m.HasReadable(ctx, "s", "old", "lead") {
				t.Fatal("orphan metadata")
			}
		})
	}
}

func BenchmarkCommandHistory(b *testing.B) {
	for _, backend := range []string{"memory", "sqlite"} {
		b.Run(backend, func(b *testing.B) {
			ctx := b.Context()
			_, docs, m := indexedStore(b, backend)
			for i := range 32 {
				recordForIndex(b, docs, fmt.Sprintf("%032x", i), false, 256<<10)
			}
			for name, query := range map[string]func() error{
				"visibility": func() error {
					if m.HasReadable(ctx, "s", "new", "lead") {
						b.Fatal("wrong scope")
					}
					return nil
				},
				"list":    func() error { _, err := m.List(ctx, "s", ""); return err },
				"restore": func() error { return m.RestoreSession(ctx, "s") },
				"idle":    func() error { return m.RequireIdle(ctx, "s") },
				"recover": func() error {
					_, _, err := m.Recover(ctx, tool.CallIdentity{SessionID: "s", ExecutionID: "old", AgentID: "lead", InvocationID: "missing"}, "fixture")
					return err
				},
			} {
				b.Run(name, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						if err := query(); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
			if len(docs.reads) != 0 {
				b.Fatal("metadata queries loaded output")
			}
		})
	}
}

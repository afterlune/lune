package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	info := tool.CommandInfo{ID: id, SessionID: "s", ExecutionID: "old", AgentID: "lead", InvocationID: id, Command: "fixture", Status: tool.CommandRunning, Background: background}
	r := Record{Supervised: true, Info: storage.CommandMetadata{CommandInfo: info}, Request: tool.CommandRequest{Command: "fixture", InvocationID: id, Background: background}}
	if !background {
		r.Info.HistoryBinding, r.Info.HistoryPermission = "fixture-binding", "workspace"
	}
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
			if !m.Manages(ctx, "s", "a") || m.Manages(ctx, "other", "a") || m.Manages(ctx, "s", "unknown") {
				t.Fatal("wrong dispatch owner")
			}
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
			owner := tool.CallIdentity{SessionID: "s", ExecutionID: "old", AgentID: "lead", PermissionMode: "workspace"}
			bound := tool.WithCallIdentity(referenceContext(ctx), owner)
			if page, err := m.Read(bound, "s", first.Info.ID, "old", "lead", tool.CommandReadOptions{Cursor: 7}); err != nil || page.NextCursor != ReadLimit+7 {
				t.Fatal(page.NextCursor, err)
			}
			owner.PermissionMode = "read-only"
			restricted := tool.WithCallIdentity(bound, owner)
			if _, err := m.ReadStatus(restricted, first.Info.ID, tool.CommandReadOptions{Find: "test"}); err == nil {
				t.Fatal("reduced ceiling lost on same-execution lookup")
			}
			if refs, _, err := m.References(restricted, "", 8); err != nil || len(refs) != 0 {
				t.Fatal("reduced ceiling lost on listing")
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
			refCtx := referenceContext(ctx)
			for name, query := range map[string]func() error{
				"visibility": func() error {
					if m.HasReadable(ctx, "s", "new", "lead") {
						b.Fatal("wrong scope")
					}
					return nil
				},
				"references": func() error { _, _, err := m.References(refCtx, "", 8); return err },
				"list":       func() error { _, err := m.List(ctx, "s", ""); return err },
				"restore":    func() error { return m.RestoreSession(ctx, "s") },
				"idle":       func() error { return m.RequireIdle(ctx, "s") },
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

func referenceContext(ctx context.Context) context.Context {
	ctx = tool.WithCallIdentity(ctx, tool.CallIdentity{SessionID: "s", ExecutionID: "current", AgentID: "lead", PermissionMode: "workspace"})
	return tool.WithInvocationHistory(ctx, tool.InvocationHistory{Binding: "fixture-binding", Retained: func(ctx context.Context, refs []tool.InvocationRef) ([]bool, error) {
		ok := make([]bool, len(refs))
		for i, ref := range refs {
			ok[i] = ref.ExecutionID == "old" && !strings.HasPrefix(ref.InvocationID, "deny") && ref.Permission == tool.CallIdentityFromContext(ctx).PermissionMode
		}
		return ok, nil
	}})
}

func TestCommandReferencesUseOnlyAuthorizedHeaders(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			_, docs, m := indexedStore(t, backend)
			ctx := referenceContext(t.Context())
			for _, id := range []string{"b", "a", "deny-1", "c"} {
				recordForIndex(t, docs, id, false, 128<<10)
			}
			recordForIndex(t, docs, "background", true, 0)
			recordForIndex(t, docs, "running", false, -1)
			r := Record{Info: storage.CommandMetadata{CommandInfo: tool.CommandInfo{ID: "latest", SessionID: "s", ExecutionID: "old", AgentID: "lead", InvocationID: "latest", Status: tool.CommandRunning, StartedAt: time.Now()}, HistoryBinding: "fixture-binding", HistoryPermission: "workspace"}}
			r.Request.Terminal = &tool.TerminalSize{Rows: 24, Cols: 80}
			if err := docs.SaveCommand(ctx, &r); err == nil {
				t.Fatal("terminal bound to ordinary history")
			}
			r.Request.Terminal = nil
			if err := docs.SaveCommand(ctx, &r); err != nil {
				t.Fatal(err)
			}
			r.Info.Status = tool.CommandFailed
			if err := docs.SaveCommand(ctx, &r); err != nil {
				t.Fatal(err)
			}
			h := tool.InvocationHistoryFromContext(ctx)
			check := h.Retained
			checks := 0
			h.Retained = func(ctx context.Context, refs []tool.InvocationRef) ([]bool, error) {
				checks++
				return check(ctx, refs)
			}
			ctx = tool.WithInvocationHistory(ctx, h)
			refs, more, err := m.References(ctx, "", 2)
			if checks != 1 {
				t.Fatalf("listing used %d origin checks", checks)
			}
			if err != nil || !more || len(refs) != 2 || refs[0].ID != "latest" || refs[1].ID != "a" {
				t.Fatal(refs, more, err)
			}
			refs, more, err = m.References(ctx, refs[1].ID, 2)
			if checks != 2 {
				t.Fatalf("two pages used %d origin checks", checks)
			}
			if err != nil || more || len(refs) != 2 || refs[0].ID != "b" || refs[1].ID != "c" {
				t.Fatal(refs, more, err)
			}
			for _, id := range []string{"missing", "deny-1", "running", "background"} {
				if _, _, err = m.References(ctx, id, 2); err == nil {
					t.Fatalf("invalid anchor %q accepted", id)
				}
			}
			if refs, _, err = m.References(tool.WithInvocationHistory(ctx, tool.InvocationHistory{}), "", 8); err != nil || len(refs) > 0 {
				t.Fatal("unbound listing", err)
			}
			if err := m.AuthorizeControl(ctx, "latest", false); err != nil {
				t.Fatal(err)
			}
			if err := m.AuthorizeControl(ctx, "deny-1", false); err == nil {
				t.Fatal("authorized denied command")
			}
			if err := m.AuthorizeControl(ctx, "latest", true); err == nil {
				t.Fatal("history allowed control")
			}
			if len(docs.reads) != 0 {
				t.Fatal("listing or authorization read log bodies", docs.reads)
			}
		})
	}
}

func TestCommandEvidenceLatestVisibleLogs(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			_, docs, m := indexedStore(t, backend)
			ctx := referenceContext(t.Context())
			for i := 1; i <= 12; i++ {
				id := fmt.Sprintf("%02d", 13-i)
				if i == 12 {
					id = "deny-12"
				}
				info := tool.CommandInfo{ID: id, SessionID: "s", ExecutionID: "old", AgentID: "lead",
					InvocationID: id, Status: tool.CommandRunning, StartedAt: time.Unix(int64(i), 0)}
				r := Record{Info: storage.CommandMetadata{CommandInfo: info, HistoryBinding: "fixture-binding", HistoryPermission: "workspace"}}
				if err := docs.SaveCommand(ctx, &r); err != nil {
					t.Fatal(err)
				}
				r.Info.Status = tool.CommandSucceeded
				if i == 11 {
					r.Info.Status = tool.CommandFailed
				}
				if err := docs.SaveCommand(ctx, &r); err != nil {
					t.Fatal(err)
				}
			}
			history := tool.InvocationHistoryFromContext(ctx)
			retained := history.Retained
			calls := 0
			history.Retained = func(ctx context.Context, refs []tool.InvocationRef) ([]bool, error) {
				calls++
				return retained(ctx, refs)
			}
			ctx = tool.WithInvocationHistory(ctx, history)
			logs, err := m.CommandEvidence(ctx, "s", "old", 10)
			if calls != 1 {
				t.Fatalf("origin checks: %d", calls)
			}
			list, listErr := m.List(ctx, "s", "old")
			if listErr != nil || len(list) != 12 || list[0].ID != "deny-12" || list[1].Status != tool.CommandFailed {
				t.Fatal("wrong host ordering", listErr)
			}
			if err != nil || len(logs) != 10 || logs[0].Command.ID != "11" || logs[9].Command.Status != tool.CommandFailed || len(docs.reads) != 10 {
				t.Fatalf("latest logs: %d reads %d error %v", len(logs), len(docs.reads), err)
			}
		})
	}
}

package rpcserver

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/internal/bootstrap"
	core "github.com/afterlune/lune/app/internal/host"
)

func TestDeltaIncludesChangedToolLinksAndNarration(t *testing.T) {
	v := core.SessionView{Revision: "first", Entries: []core.TimelineEntry{
		{ID: "input", InputID: "turn"},
		{ID: "answer", ExecutionID: "turn", Item: json.RawMessage(`{"type":"message","role":"assistant","content":"read file"}`)},
		{ID: "call", Item: json.RawMessage(`{"type":"function_call","call_id":"same"}`)},
	}}
	base, err := fingerprintTimeline(v)
	if err != nil {
		t.Fatal(err)
	}
	check := func(start, count int, done bool) {
		t.Helper()
		page := viewPage{Revision: v.Revision}
		next, err := page.fill(v, base, base.revision, true)
		if err != nil || page.ReplaceFrom != start || len(page.Entries) != count || page.NextOffset != start+count || page.Done != done {
			t.Fatalf("delta start=%d entries=%d end=%d done=%v err=%v", page.ReplaceFrom, len(page.Entries), page.NextOffset, page.Done, err)
		}
		if done {
			base = next
		}
	}
	v.Revision = "tool"
	v.Entries[1].Narration = true
	check(1, 2, true)
	v.Revision = "result"
	v.Entries[2].InvocationID = "inv"
	v.Entries = append(v.Entries, core.TimelineEntry{ID: "result", InvocationID: "inv", CallEntryID: "call"})
	check(2, 2, true)
	v.Revision = "edit"
	v.Entries[1].Item = json.RawMessage(`{"type":"message","role":"assistant","content":"edited"}`)
	check(1, 3, true)
	v.Revision = "more"
	v.Entries = append(v.Entries, make([]core.TimelineEntry, 101)...)
	check(4, 101, true)
	v.Revision = "empty"
	v.Entries = []core.TimelineEntry{}
	check(0, 0, true)
}

func TestViewPageByteBudget(t *testing.T) {
	view := core.SessionView{Revision: "first", Entries: make([]core.TimelineEntry, 10000)}
	for i := range view.Entries {
		view.Entries[i] = core.TimelineEntry{ID: fmt.Sprint(i), Item: json.RawMessage(`{"type":"message","role":"user","content":"sample"}`)}
	}
	page := viewPage{Revision: view.Revision}
	base, err := page.fill(view, timelineBase{}, "", true)
	if err != nil || !page.Done || len(page.Entries) != len(view.Entries) || len(base.hashes) != len(view.Entries) {
		t.Fatalf("small entries should fit in one page, got %d: %v", len(page.Entries), err)
	}
	view.Revision = "changed"
	// The escaped data exceeds the page target only when combined.
	big := core.TimelineEntry{ID: "big", Item: json.RawMessage(`"` + strings.Repeat("<", 600000) + `"`)}
	view.Entries = append(view.Entries, big, big)
	page = viewPage{Revision: view.Revision}
	if _, err := page.fill(view, base, base.revision, true); err != nil || page.ReplaceFrom != 10000 || page.NextOffset != 10001 || page.Done || len(page.Entries) != 1 {
		t.Fatalf("invalid first suffix page: start=%d end=%d done=%t err=%v", page.ReplaceFrom, page.NextOffset, page.Done, err)
	}
	if data, err := json.Marshal(page); err != nil || len(data) > viewPageTargetBytes {
		t.Fatalf("encoded page size=%d, err=%v", len(data), err)
	}
	last := viewPage{Revision: view.Revision, NextOffset: page.NextOffset}
	next, err := last.fill(view, base, "", true)
	if err != nil || !last.Done || last.NextOffset != 10002 || len(last.Entries) != 1 || len(next.hashes) != 10002 {
		t.Fatalf("invalid final suffix page: end=%d done=%t err=%v", last.NextOffset, last.Done, err)
	}
}

func TestSessionViewLargeEntryRequiresCompleteBaseline(t *testing.T) {
	ctx := t.Context()
	cfg := workspaceFixtureConfig(&scriptedRPCProvider{})
	cfg.Workspace = t.TempDir()
	host, err := core.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close(context.Background())
	server, err := New(host, rand.Text())
	if err != nil {
		t.Fatal(err)
	}
	history := json.RawMessage(`[{"type":"message","role":"user","content":"short"},{"type":"message","role":"assistant","content":"` + strings.Repeat("x", viewPageTargetBytes) + `"}]`)
	saved, err := host.CreateSession(ctx, history)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := host.OpenSessionRuntimeReadOnly(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close(context.Background())
	sub := &subscription{runtime: runtime}
	c := connection{ctx: ctx, server: server, subscriptions: map[string]*subscription{"s": sub}}
	read := func(offset int, revision string) viewPage {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"sessionId": saved.ID, "subscriptionId": "s", "offset": offset, "revision": revision})
		if err != nil {
			t.Fatal(err)
		}
		result, rpcErr := c.sessionView(raw)
		if rpcErr != nil {
			t.Fatal(rpcErr)
		}
		return result.(viewPage)
	}
	first := read(0, "")
	if first.Done || first.NextOffset != 1 || len(first.Entries) != 1 || sub.base.revision != "" {
		t.Fatal("the first page cannot establish a partial baseline")
	}
	last := read(first.NextOffset, first.Revision)
	if !last.Done || last.NextOffset != 2 || len(last.Entries) != 1 || len(last.Entries[0].Item) < viewPageTargetBytes ||
		last.Session != nil || last.State != nil || sub.base.revision != first.Revision || len(sub.base.hashes) != 2 {
		t.Fatal("the final page must deliver the large item and establish the full baseline")
	}
}

func TestViewPageRejectsOversizedEntry(t *testing.T) {
	view := core.SessionView{Revision: "oversize", Entries: []core.TimelineEntry{
		{ID: "too-big", Item: json.RawMessage(`"` + strings.Repeat("<", MaxMessageBytes/6+1) + `"`)},
	}}
	page := viewPage{Revision: view.Revision}
	if _, err := page.fill(view, timelineBase{}, "", true); err == nil || page.Done || page.NextOffset != 0 {
		t.Fatalf("an oversized item must fail without advancing: %v", err)
	}
}

// Measure the full RPC read path, including SQLite, projection and response
// encoding. Each iteration starts at the same previously installed revision.
func BenchmarkSessionViewRefresh(b *testing.B) {
	ctx := context.Background()
	config := workspaceFixtureConfig(&scriptedRPCProvider{})
	config.Workspace, config.StateDir = b.TempDir(), b.TempDir()
	db, err := sqlite.Open(ctx, config.StateDir, sqlite.Options{})
	if err != nil {
		b.Fatal(err)
	}
	config.SessionStore, config.LeaseGuard = db.Session(), db
	config.ShutdownHooks = append(config.ShutdownHooks, db.ShutdownHook())
	rt, err := bootstrap.New(bootstrap.Config{Config: config})
	if err != nil {
		b.Fatal(err)
	}
	defer rt.Close(ctx)
	server, err := New(rt.Core, rand.Text())
	if err != nil {
		b.Fatal(err)
	}
	for _, n := range []int{1000, 10000, 100000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			items := make([]map[string]string, n)
			for i := range items {
				items[i] = map[string]string{"type": "message", "role": "user", "content": fmt.Sprintf("sample message %d", i)}
			}
			raw, err := json.Marshal(items)
			if err != nil {
				b.Fatal(err)
			}
			prefix, err := json.Marshal(items[:n-1])
			if err != nil {
				b.Fatal(err)
			}
			session, err := rt.Core.CreateSession(ctx, prefix)
			if err != nil {
				b.Fatal(err)
			}
			runtime, err := rt.Core.OpenSessionRuntimeReadOnly(ctx, session.ID)
			if err != nil {
				b.Fatal(err)
			}
			defer runtime.Close(ctx)
			prev, err := runtime.TimelineSince(ctx, "", 0)
			if err != nil {
				b.Fatal(err)
			}
			if err = rt.Core.SetSessionHistory(ctx, session.ID, raw); err != nil {
				b.Fatal(err)
			}
			v, err := runtime.TimelineSince(ctx, "", 0)
			if err != nil {
				b.Fatal(err)
			}
			sub := &subscription{runtime: runtime}
			c := connection{server: server, ctx: ctx, subscriptions: map[string]*subscription{"s": sub}}
			for _, mode := range []string{"full", "initial", "unchanged", "append"} {
				before := v
				if mode == "append" {
					before = prev
				}
				base, err := fingerprintTimeline(before)
				if err != nil {
					b.Fatal(err)
				}
				b.Run(mode, func(b *testing.B) {
					b.ReportAllocs()
					var calls, size int
					for b.Loop() {
						sub.base = base
						params := map[string]any{"sessionId": session.ID}
						if mode != "full" {
							params["subscriptionId"] = "s"
							if mode == "initial" {
								sub.base = timelineBase{}
							} else {
								params["baseRevision"] = base.revision
							}
						}
						for {
							req, err := json.Marshal(params)
							if err != nil {
								b.Fatal(err)
							}
							result, rpcErr := c.sessionView(req)
							if rpcErr != nil {
								b.Fatal(rpcErr)
							}
							data, err := json.Marshal(result)
							if err != nil {
								b.Fatal(err)
							}
							calls++
							size += len(data)
							page := result.(viewPage)
							if mode == "append" && (page.ReplaceFrom != n-1 || len(page.Entries) != 1) {
								b.Fatal("expected one appended entry", page.ReplaceFrom, len(page.Entries))
							}
							if page.Done {
								break
							}
							delete(params, "baseRevision")
							params["revision"] = page.Revision
							params["offset"] = page.NextOffset
						}
					}
					b.ReportMetric(float64(size)/float64(b.N), "response-B/op")
					b.ReportMetric(float64(calls)/float64(b.N), "RPC/op")
				})
			}
		})
	}
}

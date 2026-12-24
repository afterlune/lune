package rpcserver

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"testing"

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
	check(4, 100, false)
	v.Revision = "empty"
	v.Entries = []core.TimelineEntry{}
	check(0, 0, true)
}

// Measure the full RPC read path, including SQLite, projection and response
// encoding. Each iteration starts at the same previously installed revision.
func BenchmarkSessionViewRefresh(b *testing.B) {
	ctx := context.Background()
	config := workspaceFixtureConfig(&scriptedRPCProvider{})
	config.Workspace, config.StateDir = b.TempDir(), b.TempDir()
	rt, err := bootstrap.New(bootstrap.Config{Config: config})
	if err != nil {
		b.Fatal(err)
	}
	defer rt.Close(ctx)
	server, err := New(rt.Core, rand.Text())
	if err != nil {
		b.Fatal(err)
	}
	for _, n := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			items := make([]map[string]string, n)
			for i := range items {
				items[i] = map[string]string{"type": "message", "role": "user", "content": fmt.Sprintf("sample message %d", i)}
			}
			raw, err := json.Marshal(items)
			if err != nil {
				b.Fatal(err)
			}
			session, err := rt.Core.CreateSession(ctx, raw)
			if err != nil {
				b.Fatal(err)
			}
			runtime, err := rt.Core.OpenSessionRuntimeReadOnly(ctx, session.ID)
			if err != nil {
				b.Fatal(err)
			}
			defer runtime.Close(ctx)
			v, err := runtime.View(ctx)
			if err != nil {
				b.Fatal(err)
			}
			sub := &subscription{runtime: runtime}
			c := connection{server: server, ctx: ctx, subscriptions: map[string]*subscription{"s": sub}}
			for _, mode := range []string{"full", "unchanged", "append"} {
				before := v
				if mode == "append" {
					before.Entries = v.Entries[:n-1]
					before.Revision = "previous"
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
							params["baseRevision"] = base.revision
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

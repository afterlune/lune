package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/coder/websocket"
)

type caller func(context.Context, string, any, any) error

func (f caller) Call(ctx context.Context, m string, p any, out any) error { return f(ctx, m, p, out) }

func TestSuffixIsAtomicAndRestartedOnRevisionChange(t *testing.T) {
	base := &View{Session: Session{ID: "s"}, Revision: "base", Entries: make([]Entry, 2, 4)}
	base.Entries[0].ID = "saved"
	base.Entries[1].ID = "original"
	page := 0
	v, err := LoadView(t.Context(), caller(func(_ context.Context, m string, params, out any) error {
		if m != "session.view" {
			t.Fatal(m)
		}
		p := params.(Params)
		if p["sessionId"] != "s" || p["subscriptionId"] != "sub" {
			t.Fatal(p)
		}
		page++
		switch page {
		case 1:
			if p["baseRevision"] != "base" {
				t.Fatal(p)
			}
			return json.Unmarshal([]byte(`{"session":{"id":"s"},"revision":"old","nextOffset":2,"replaceFrom":1,"entries":[{"id":"partial"}]}`), out)
		case 2:
			if p["offset"] != 2 || p["baseRevision"] != nil || p["revision"] != "old" {
				t.Fatal(p)
			}
			return json.Unmarshal([]byte(`{"revision":"new","done":true}`), out)
		case 3:
			if p["baseRevision"] != nil || p["offset"] != nil {
				t.Fatal(p)
			}
			return json.Unmarshal([]byte(`{"session":{"id":"s"},"revision":"final","nextOffset":1,"entries":[{"id":"one"}]}`), out)
		case 4:
			return json.Unmarshal([]byte(`{"revision":"final","done":true,"nextOffset":2,"entries":[{"id":"two"}]}`), out)
		default:
			t.Fatal("unexpected read")
		}
		return nil
	}), "s", "sub", base)
	if err != nil || len(v.Entries) != 2 || v.Entries[0].ID != "one" || v.Entries[1].ID != "two" || base.Entries[1].ID != "original" {
		t.Fatalf("%v, %v", v, err)
	}
}

func TestNoPartialViewOnInvalidPage(t *testing.T) {
	for _, page := range []string{
		`{"session":{"id":"other"},"revision":"a","done":true}`,
		`{"session":{"id":"s"},"revision":"a"}`,
		`{"session":{"id":"s"},"revision":"a","replaceFrom":1,"nextOffset":1,"done":true}`,
		`{"session":{"id":"s"},"revision":"a","nextOffset":-1,"done":true}`,
	} {
		v, err := LoadView(t.Context(), caller(func(_ context.Context, _ string, _, out any) error { return json.Unmarshal([]byte(page), out) }), "s", "sub", nil)
		if err == nil || v != nil {
			t.Fatalf("invalid view accepted %s", page)
		}
	}
}

func TestWSSReplayFailureReattach(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	for _, raw := range []string{"ws://example.org", "https://example.org", "wss://user@example.org", "wss://host?q", "wss://host/#x", "wss://"} {
		if _, err := platform.Address(raw); err == nil {
			t.Error(raw)
		}
	}
	token := rand.Text()
	var attempts, greetings atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/runtime" || r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(401)
			return
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		send := func(anyValue any) { b, _ := json.Marshal(anyValue); _ = ws.Write(ctx, websocket.MessageText, b) }
		event := func(sub, kind string, cursor int) {
			send(Params{"jsonrpc": "2.0", "method": "runtime.event", "params": Params{"subscriptionId": sub, "event": Params{"kind": kind, "cursor": cursor}}})
		}
		first := ""
		for {
			_, b, err := ws.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int
				Method string
				Params Params
			}
			if json.Unmarshal(b, &req) != nil {
				return
			}
			p := req.Params
			sub, _ := p["subscriptionId"].(string)
			response := func(v any) { send(Params{"jsonrpc": "2.0", "id": req.ID, "result": v}) }
			switch req.Method {
			case "runtime.hello":
				hello := Params{"protocolVersion": "1", "workspaceKey": "scope"}
				if greetings.Add(1) > 1 {
					hello["workspaceBinding"] = "current"
				}
				response(hello)
			case "runtime.subscribe":
				switch attempts.Add(1) {
				case 1:
					first = sub
					if p["fromNow"] != true {
						t.Error("missing fromNow")
					}
				case 2:
					if first == sub || p["afterCursor"] != float64(5) {
						t.Error("did not reset subscription and resume from cursor")
					}
				}
				response(Params{"subscriptionId": sub})
				event(sub, "runtime_replay_complete", 0)
				event(sub, "task_started", 5)
				event(sub, "command_finished", 5)
			case "session.view":
				response(Params{"session": Params{"id": "s"}, "revision": "A", "done": true, "cursor": 5})
				if sub == first {
					event(sub, "runtime_stream_failed", 0)
				} else {
					event(first, "obsolete", 9)
					event(sub, "task_finished", 6)
				}
			case "runtime.unsubscribe":
				response(true)
			default:
				t.Errorf("unexpected method %s", req.Method)
				return
			}
		}
	}))
	defer server.Close()
	addr := "wss" + strings.TrimPrefix(server.URL, "https")
	if _, err := dialRemote(ctx, server.Client().Transport, addr, "", "test"); err == nil {
		t.Fatal("empty credentials")
	}
	if unbound, err := dialRemote(ctx, server.Client().Transport, addr, token, "test"); err == nil {
		unbound.Close()
		t.Fatal("missing workspace binding accepted")
	}
	c, err := dialRemote(ctx, server.Client().Transport, addr, token, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	updates := make(chan Update, 32)
	c.Watch(ctx, "s", nil, func(u Update) { updates <- u })
	var view, ready, commands, finished bool
	for {
		select {
		case u := <-updates:
			if u.Err != nil {
				t.Fatal(u.Err)
			}
			if u.State == "syncing" {
				view, ready, commands, finished = false, false, false, false
			}
			if u.View != nil {
				view = true
			}
			if u.State == "ready" {
				if !view {
					t.Fatal("ready before snapshot")
				}
				ready = true
			}
			for _, event := range u.Events {
				switch event.Kind {
				case "command_finished":
					commands = true
				case "task_finished":
					if !view || !commands || attempts.Load() != 2 {
						t.Fatal("replay boundary not respected")
					}
					finished = true
				default:
					t.Fatal(event.Kind)
				}
			}
			if finished && ready {
				return
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestJournalStoresOnlyIdentityAndNeverBlindlyRetries(t *testing.T) {
	root := t.TempDir()
	j := NewJournal(root, "wss://example.org/v1/runtime", "abc")
	private := rand.Text()
	ref := Reference{Action: "turn.submit", ID: ID(), Source: "s"}
	calls := 0
	transport := caller(func(_ context.Context, method string, p, out any) error {
		calls++
		if calls == 1 {
			refs, err := j.Pending()
			if err != nil || len(refs) != 1 || refs[0] != ref {
				t.Fatal("must persist before submission")
			}
			raw, err := os.ReadFile(filepath.Join(j.dir, ref.ID+".json"))
			if err != nil || bytes.Contains(raw, []byte(private)) {
				t.Fatal("invalid receipt contents")
			}
			return ErrDisconnected
		}
		if method != "turn.lookupSubmission" || p.(Params)["submissionId"] != ref.ID {
			t.Fatal(method)
		}
		return json.Unmarshal([]byte(`{"status":"accepted","sessionId":"s","executionId":"exec"}`), out)
	})
	rec, err := j.Submit(t.Context(), transport, ref, Params{"input": private, "attachments": []string{private}})
	if err != nil || rec.ExecutionID != "exec" || calls != 2 {
		t.Fatal(rec, err)
	}
	if items, err := j.Pending(); err != nil || len(items) != 1 {
		t.Fatal("dropped reply before UI acknowledged")
	}
	if err := j.Forget(ref); err != nil {
		t.Fatal(err)
	}
	if items, err := j.Pending(); err != nil || len(items) != 0 {
		t.Fatal(err, items)
	}
	if err := j.Save(ref); err != nil {
		t.Fatal(err)
	}
	for _, other := range []Journal{NewJournal(root, "", "abc"), NewJournal(root, "wss://example.org/v1/runtime", "different")} {
		if items, err := other.Pending(); err != nil || len(items) != 0 {
			t.Fatal("receipt crossed workspace")
		}
	}
	var unavailable Journal
	if _, err = unavailable.Submit(t.Context(), transport, ref, nil); err == nil || calls != 2 {
		t.Fatal("submission proceeded before persistence")
	}
	if err = j.Forget(Reference{ID: "../../invalid", Source: "s", Action: "turn.submit"}); err == nil {
		t.Fatal("invalid reference")
	}
}

func TestInboxIsBounded(t *testing.T) {
	b := inbox{wake: make(chan struct{}, 1)}
	for i := 0; i <= 2048; i++ {
		b.push(Event{Kind: fmt.Sprint(i)}, 1)
	}
	if events, ok := b.take(); ok || len(events) > 0 {
		t.Fatal("buffer must fail instead of dropping an event")
	}
}

func TestSubmitRequiresMatchingAcceptance(t *testing.T) {
	j := NewJournal(t.TempDir(), "", "scope")
	for _, response := range []string{`{}`, `{"executionId":"exec","sessionId":"different"}`} {
		ref := Reference{Action: "turn.submit", ID: ID(), Source: "s"}
		var submits, checks int
		transport := caller(func(_ context.Context, method string, _ any, out any) error {
			if method == "turn.lookupSubmission" {
				checks++
				return json.Unmarshal([]byte(`{"status":"accepted","sessionId":"different","executionId":"exec"}`), out)
			}
			submits++
			return json.Unmarshal([]byte(response), out)
		})
		r, err := j.Submit(t.Context(), transport, ref, Params{"input": "original"})
		if err == nil || r.Status != "unknown" || r.Reference != ref || submits != 1 || checks != 1 {
			t.Fatal("unverified acceptance", r.Status, submits, checks)
		}
	}
	if pending, err := j.Pending(); err != nil || len(pending) != 2 {
		t.Fatal("missing identities", err)
	}
}

func TestRejectMixedSessionSuffix(t *testing.T) {
	pages := []string{
		`{"session":{"id":"current"},"revision":"r","nextOffset":1,"entries":[{"id":"message"}]}`,
		`{"session":{"id":"other"},"revision":"r","nextOffset":2,"done":true,"entries":[{"id":"wrong"}]}`,
	}
	got, err := LoadView(t.Context(), caller(func(_ context.Context, _ string, _ any, out any) error {
		head := pages[0]
		pages = pages[1:]
		return json.Unmarshal([]byte(head), out)
	}), "current", "", nil)
	if err == nil || got != nil {
		t.Fatal("installed another session's suffix")
	}
}

func TestSubmissionReplyContract(t *testing.T) {
	var cases []struct {
		Action, Source string
		Reply          json.RawMessage
		Accepted       bool
	}
	data, err := os.ReadFile("../../../scripts/testdata/submission-receipts.json")
	if err != nil || json.Unmarshal(data, &cases) != nil || len(cases) == 0 {
		t.Fatal("receipt cases", err)
	}
	journal := NewJournal(t.TempDir(), "", "test")
	for _, tc := range cases {
		t.Run(tc.Action, func(t *testing.T) {
			ref := Reference{Source: tc.Source, Action: tc.Action, ID: ID()}
			calls, lookups := 0, 0
			reply := caller(func(_ context.Context, method string, p, out any) error {
				if p.(Params)["submissionId"] != ref.ID {
					t.Fatal("wrong submission")
				}
				if method == "turn.lookupSubmission" {
					lookups++
					return ErrDisconnected
				}
				calls++
				return json.Unmarshal(tc.Reply, out)
			})
			r, err := journal.Submit(t.Context(), reply, ref, Params{})
			wantLookups := 0
			if !tc.Accepted {
				wantLookups = 1
			}
			if (err == nil) != tc.Accepted || calls != 1 || lookups != wantLookups {
				t.Fatal(r.Status, err, calls, lookups)
			}
			if tc.Accepted && r.Status != "unchanged" && r.ExecutionID != "e" {
				t.Fatal("missing execution")
			}
			if !tc.Accepted && r.Status != "unknown" {
				t.Fatal("unconfirmed reply settled")
			}
		})
	}
}

// Match the web backlog contract: an approval cancelled during replay must
// disappear from the installed snapshot before any controls become enabled.
func TestReplayWaitsForPendingRefresh(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	c := &Client{writes: make(chan []byte), done: make(chan struct{}), pending: make(map[uint64]chan packet), inboxes: make(map[string]*inbox)}
	defer close(c.done)
	s := &Subscription{refresh: make(chan struct{}, 1)}
	ready := make(chan bool, 1)
	var base *View
	go func() {
		pending := true
		_ = s.attach(ctx, c, "s", &base, func(u Update) {
			if u.View != nil {
				pending = len(u.View.Pending) != 0
			}
			for _, event := range u.Events {
				if event.Kind == "approval_cancelled" {
					s.Refresh()
				}
			}
			if u.State == "ready" {
				ready <- !pending
			}
		})
	}()
	reads := 0
	for {
		select {
		case ok := <-ready:
			if !ok || reads != 2 {
				t.Fatal("ready with stale approvals", reads)
			}
			return
		case data := <-c.writes:
			var req struct {
				ID     uint64
				Method string
				Params struct{ SubscriptionID string }
			}
			if err := json.Unmarshal(data, &req); err != nil {
				t.Fatal(err)
			}
			c.mu.Lock()
			ch, box := c.pending[req.ID], c.inboxes[req.Params.SubscriptionID]
			c.mu.Unlock()
			result := Params{}
			if req.Method == "session.view" {
				reads++
				result = Params{"session": Params{"id": "s"}, "revision": "rev", "cursor": 6, "done": true}
				if reads == 1 {
					box.push(Event{Kind: "runtime_replay_complete"}, 1)
					box.push(Event{Kind: "approval_cancelled", Cursor: 6}, 1)
					result["cursor"] = 5
					result["pending"] = []Params{{"kind": "approval"}}
				}
			}
			raw, _ := json.Marshal(result)
			ch <- packet{Result: raw}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

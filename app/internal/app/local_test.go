package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"errors"

	"github.com/afterlune/lune/app/internal/settings"
)

func TestEmbeddedHostRetainsTurnUntilReconnect(t *testing.T) {
	home, err := os.MkdirTemp("", "lune-embedded-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	store, err := settings.OpenUser()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.NotFound(w, r)
			return
		}
		if calls.Add(1) == 1 {
			close(entered)
		}
		select {
		case <-r.Context().Done():
			return
		case <-release:
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"r","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"after-reconnect"}]}],"usage":{"input_tokens":20,"output_tokens":5}}}`+"\n\ndata: [DONE]\n\n")
	}))
	defer provider.Close()
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	doc := map[string]any{"models": map[string]any{"providers": map[string]any{"local": map[string]any{"protocol": "responses", "baseURL": provider.URL + "/v1"}}, "profiles": map[string]any{"local": map[string]any{"provider": "local", "model": "local"}}, "defaultProfile": "local"}}
	if err = store.SaveWebConfig("", testConfigRevision(t, store, ""), doc, ""); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h, err := OpenLocal(exe, exe)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close(t.Context())
	workspace := t.TempDir()
	open := func() (*LocalSession, func(string, any) json.RawMessage) {
		conn, err := h.Connect(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		id := 0
		return conn, func(method string, params any) json.RawMessage {
			id++
			data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
			if err := conn.Send(data); err != nil {
				t.Fatal(err)
			}
			for {
				var result struct {
					ID            int
					Result, Error json.RawMessage
				}
				b, err := conn.Receive()
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(b, &result); err != nil {
					t.Fatal(err)
				}
				if result.ID != id {
					continue
				}
				if result.Error != nil {
					t.Fatalf("%s: %s", method, result.Error)
				}
				return result.Result
			}
		}
	}
	a, call := open()
	defer a.Close()
	var session struct{ ID string }
	if err := json.Unmarshal(call("session.create", map[string]any{}), &session); err != nil || session.ID == "" {
		t.Fatal("missing session")
	}
	record, ok, err := store.WorkspaceByPath(workspace)
	if err != nil || !ok {
		t.Fatal("no workspace record", err)
	}
	if err := store.RememberWorkspaceActiveSession(record.ID, session.ID); err != nil {
		t.Fatal(err)
	}
	call("turn.submit", map[string]any{"sessionId": session.ID, "input": "wait", "submissionId": "submitted"})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("provider did not start")
	}
	a.Close()
	deadline := time.Now().Add(4 * time.Second)
	select {
	case <-a.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("client did not detach")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	for _, entry := range h.spaces.entries {
		if err := waitForOwnedWork(ctx, entry.mcp); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("drained with active turn: %v", err)
		}
	}
	finish()
	b, again := open()
	defer b.Close()
	if b.LastSessionID != session.ID || a.LastSessionID != "" {
		t.Fatal("selection was not scoped to the connection")
	}
	for {
		history := again("session.history", map[string]any{"sessionId": session.ID})
		if bytes.Contains(history, []byte("after-reconnect")) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no result after reconnect")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() != 1 {
		t.Fatal("provider called more than once")
	}
}

func TestIndependentWebPreferences(t *testing.T) {
	home, ws := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	store, err := settings.OpenUser()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var doc map[string]any
	if err = json.Unmarshal([]byte(`{"models":{"providers":{"p":{"protocol":"responses","baseURL":"https://example.invalid"}},"profiles":{"a":{"provider":"p","model":"A"},"b":{"provider":"p","model":"B"}},"defaultProfile":"a"}}`), &doc); err != nil {
		t.Fatal(err)
	}
	if err = store.SaveWebConfig("", testConfigRevision(t, store, ""), doc, ""); err != nil {
		t.Fatal(err)
	}
	prefs, _ := store.WorkspaceDefaults(ws, false)
	if err := prefs.SetEffort("high"); err != nil {
		t.Fatal(err)
	}
	if err = prefs.SelectModel("a"); err != nil {
		t.Fatal(err)
	}
	spaces := &workspaceHost{store: store, token: rand.Text(), diagnostics: io.Discard}
	defer spaces.shutdown(context.Background())
	opened, err := spaces.open(ws)
	if err != nil {
		t.Fatal(err)
	}
	reader, in := io.Pipe()
	out, writer := io.Pipe()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	defer in.Close()
	defer out.Close()
	go spaces.entries[opened.ID].host.ServeStdio(ctx, reader, writer)
	enc, dec := json.NewEncoder(in), json.NewDecoder(out)
	call := func(method string, params any) json.RawMessage {
		t.Helper()
		if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}); err != nil {
			t.Fatal(err)
		}
		var r struct{ Result, Error json.RawMessage }
		if err := dec.Decode(&r); err != nil || len(r.Error) > 0 {
			t.Fatal("RPC", method, err)
		}
		return r.Result
	}
	create := func() string {
		var s struct {
			ID       string
			Settings struct{ ModelProfile, ReasoningEffort string }
		}
		if err := json.Unmarshal(call("session.create", map[string]bool{"interactive": true}), &s); err != nil {
			t.Fatal(err)
		}
		return s.ID
	}
	id := create()
	call("session.setSettings", map[string]any{"sessionId": id, "settings": map[string]string{"modelProfile": "b"}, "rememberModel": true})
	call("session.setSettings", map[string]any{"sessionId": id, "settings": map[string]string{"reasoningEffort": "low"}, "rememberEffort": true})
	next, err := spaces.entries[opened.ID].core.GetSession(ctx, create())
	if err != nil || next.Settings.ModelProfile != "b" || next.Settings.ReasoningEffort != "low" {
		t.Error("independent workspace forgot its model", err)
	}
	local, err := store.LastSessionSettings(ws)
	if err != nil || local.ModelProfile != "a" || local.ReasoningEffort != "high" {
		t.Error("overwrote terminal preference", err)
	}
}

func testConfigRevision(t *testing.T, store *settings.Store, scope string) string {
	t.Helper()
	v, err := store.WebConfig(scope)
	if err != nil {
		t.Fatal(err)
	}
	return v.Revision
}

func TestTypedWorkspaceIndex(t *testing.T) {
	writeUserProjectConfigForTest(t, "{}")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h, err := OpenLocal(exe, exe)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close(t.Context())
	store := h.spaces.store
	sp, err := store.EnsureWorkspace(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := h.Workspaces(t.Context())
	if err != nil || len(rows) != 1 || rows[0].ID != sp.ID || len(h.spaces.entries) != 0 {
		t.Fatal("reading the index opened a workspace", err)
	}
	rows[0].Name = "edited"
	fresh, err := h.Workspaces(t.Context())
	if err != nil || fresh[0].Name != sp.Name {
		t.Fatal("index not detached", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = h.Workspaces(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("ignored cancelled index call", err)
	}
	if err = h.Request(t.Context(), "index", nil, &fresh); !errors.Is(err, errUnknownMethod) {
		t.Fatal("unexpected second index path", err)
	}
	if _, err := localResponse([]settings.WorkspaceRecord{{Name: strings.Repeat("<", 2<<20)}}); err == nil {
		t.Fatal("escaped index exceeded response budget")
	}
	if err := h.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err = h.Workspaces(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatal("closed host served index", err)
	}
}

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
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/internal/modelauth"
	"github.com/afterlune/lune/app/internal/settings"
)

func TestLocalServiceRetainsTurnUntilReconnect(t *testing.T) {
	home, err := os.MkdirTemp("", "lune-service-")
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
	if err = store.SaveWebConfig("", doc, ""); err != nil {
		t.Fatal(err)
	}
	svc, waitForService := startTestLocalService(t, store, 500*time.Millisecond)
	workspace := t.TempDir()
	open := func() (io.ReadCloser, func(string, any) json.RawMessage) {
		raw, _ := json.Marshal(localSession{Workspace: workspace})
		conn, err := localPost("local/stdio", raw, true)
		if err != nil {
			t.Fatal(err)
		}
		enc, dec := json.NewEncoder(conn.(io.Writer)), json.NewDecoder(conn)
		id := 0
		return conn, func(method string, params any) json.RawMessage {
			id++
			if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
				t.Fatal(err)
			}
			for {
				var result struct {
					ID     int
					Result json.RawMessage
					Error  json.RawMessage
				}
				if err := dec.Decode(&result); err != nil {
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
	call("turn.submit", map[string]any{"sessionId": session.ID, "input": "wait", "submissionId": "submitted"})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("provider did not start")
	}
	a.Close()
	deadline := time.Now().Add(4 * time.Second)
	for {
		svc.mu.Lock()
		detached := svc.clients == 0
		svc.mu.Unlock()
		if detached {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("desktop did not detach")
		}
		time.Sleep(time.Millisecond)
	}
	if svc.tryDrain(time.Now().Add(time.Hour), time.Minute) {
		t.Fatal("drained with active turn")
	}
	finish()
	b, again := open()
	defer b.Close()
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
	// A stale handoff may not resolve to a different session by prefix.
	raw, _ := json.Marshal(localSession{Workspace: workspace, Flags: CLIFlags{Resume: true, SessionID: session.ID[:len(session.ID)-1]}})
	stale, err := localPost("local/tui", raw, true)
	if err != nil {
		t.Fatal(err)
	}
	var rejected terminalFrame
	err = json.NewDecoder(stale).Decode(&rejected)
	stale.Close()
	if err != nil || !rejected.Done || rejected.Error == "" {
		t.Fatalf("stale handoff accepted: %v %+v", err, rejected)
	}
	b.Close()
	// Two independent terminal streams can attach to the same host, and
	// losing both input pipes must release the host for idle shutdown.
	var terminals []io.ReadCloser
	for range 2 {
		raw, _ := json.Marshal(localSession{Workspace: workspace, Size: tea.WindowSizeMsg{Width: 90, Height: 24}})
		term, err := localPost("local/tui", raw, true)
		if err != nil {
			t.Fatal(err)
		}
		defer term.Close()
		terminals = append(terminals, term)
	}
	for _, term := range terminals {
		var f terminalFrame
		if err := json.NewDecoder(term).Decode(&f); err != nil || f.Done || len(f.Data) == 0 {
			t.Fatalf("terminal did not render: %v %s", err, f.Error)
		}
	}
	for _, term := range terminals {
		term.Close()
	}
	waitForService()
	if calls.Load() != 1 {
		t.Fatal("provider called more than once")
	}
}

func TestUnauthenticatedLocalRequestsNeverOpenWorkspace(t *testing.T) {
	svc := &localService{spaces: &webWorkspaces{token: rand.Text()}}
	for _, path := range []string{"/local/tui", "/local/stdio", "/local/web", "/_lune/config/get", "/v1/runtime"} {
		req := httptest.NewRequestWithContext(context.Background(), "POST", path, nil)
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: %d", path, rec.Code)
		}
	}
}

func startTestLocalService(t *testing.T, store *settings.Store, idle time.Duration) (*localService, func()) {
	t.Helper()
	dir, err := serviceDirectory()
	if err != nil {
		t.Fatal(err)
	}
	key := rand.Text()
	if err = os.WriteFile(filepath.Join(dir, "access"), []byte(key), 0600); err != nil {
		t.Fatal(err)
	}
	spaces := &webWorkspaces{sharedState: true, token: key, store: store, accounts: modelauth.New(store), diagnostics: io.Discard}
	svc := &localService{spaces: spaces}
	listener, err := listenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	done := make(chan error, 1)
	go func() { done <- svc.serve(listener, idle) }()
	return svc, func() {
		t.Helper()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2*idle + 5*time.Second):
			t.Fatal("service did not exit when idle")
		}
	}
}

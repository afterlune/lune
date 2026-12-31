package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Exercise the installed bridge, a real local service and a deliberately
// delayed provider. HOME and all platform-specific state roots are private.
func TestAcceptedTurnOutlivesClient(t *testing.T) {
	bin := os.Getenv("LUNE_TEST_BIN")
	if bin == "" {
		t.Skip("set LUNE_TEST_BIN to the directory of the built helpers")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	helper := filepath.Join(bin, "lune-core")
	tmp := "/tmp"
	if runtime.GOOS == "windows" {
		helper += ".exe"
		tmp = ""
	}
	home, err := os.MkdirTemp(tmp, "ln-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	for _, env := range []string{"HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME", "LOCALAPPDATA"} {
		t.Setenv(env, home)
	}
	workspace := filepath.Join(home, "test project")
	for _, p := range []string{workspace, filepath.Join(home, ".lune")} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	var calls atomic.Int32
	started := make(chan struct{}, 1)
	gate := make(chan struct{})
	resume := sync.OnceFunc(func() { close(gate) })
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		case <-ctx.Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: "+`{"type":"response.output_text.delta","delta":"Completed"}`+"\n\ndata: "+`{"type":"response.completed","response":{"id":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Completed"}]}],"usage":{"input_tokens":4,"output_tokens":1}}}`+"\n\ndata: [DONE]\n\n")
	}))
	defer provider.Close()
	defer resume()
	config := fmt.Sprintf(`{"models":{"providers":{"test":{"protocol":"responses","baseURL":%q}},"profiles":{"fixture":{"provider":"test","model":"fixture"}},"defaultProfile":"fixture"},"runtime":{},"extensions":{}}`, provider.URL)
	if err = os.WriteFile(filepath.Join(home, ".lune", "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, helper, "__local-service")
	cmd.Dir = workspace
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	endpoint := "service.sock"
	if runtime.GOOS == "windows" {
		endpoint = "access"
	}
	for {
		if _, err := os.Stat(filepath.Join(home, ".lune", "local", endpoint)); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
	dial := func() *Client {
		c, err := DialLocal(ctx, helper, workspace, "test")
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	first := dial()
	defer first.Close()
	var session Session
	if err = first.Call(ctx, "session.create", Params{"interactive": true}, &session); err != nil {
		t.Fatal(err)
	}
	ref := Reference{Source: session.ID, Action: "turn.submit", ID: ID()}
	j := NewJournal(home, "", first.Hello.WorkspaceKey)
	if err = j.Save(ref); err != nil {
		t.Fatal(err)
	}
	args := Params{"input": "Test background work", "submissionId": ref.ID, "sessionId": ref.Source, "mode": "start_if_idle"}
	// Abandon the response deliberately. Only a fresh lookup can settle it.
	sent := make(chan error, 1)
	go func() { sent <- first.Call(ctx, ref.Action, args, nil) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	first.Close()
	<-sent
	second := dial()
	defer second.Close()
	j = NewJournal(home, "", second.Hello.WorkspaceKey)
	refs, err := j.Pending()
	if err != nil || len(refs) != 1 || refs[0] != ref {
		t.Fatalf("lost pending identity %v", err)
	}
	result := Lookup(ctx, second, refs[0])
	if result.Status != "accepted" || result.SessionID != session.ID {
		t.Fatal(result)
	}
	resume()
	if err = second.Call(ctx, "turn.wait", Params{"executionId": result.ExecutionID, "sessionId": session.ID}, nil); err != nil {
		t.Fatal(err)
	}
	view, err := LoadView(ctx, second, session.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if view.LastResult.Status != "completed" || len(view.Entries) != 2 || calls.Load() != 1 {
		t.Fatalf("status %s · %d entries · %d requests", view.LastResult.Status, len(view.Entries), calls.Load())
	}
	var index []Workspace
	if err := Local(ctx, helper, "index", nil, &index); err != nil || len(index) != 1 || len(index[0].Sessions) != 1 || index[0].Sessions[0].SessionID != session.ID {
		t.Fatalf("index missing session: %v", err)
	}
	var settings json.RawMessage
	if err := Local(ctx, helper, "config/get", Params{"scope": ""}, &settings); err != nil || len(settings) == 0 {
		t.Fatal("no shared profile", err)
	}
}

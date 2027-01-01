package client

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/local"
	"github.com/afterlune/lune/desktop/internal/testservice"
	"github.com/coder/websocket"
)

// Connect two independent WSS clients to the same real protocol host. Only
// the fixture transport is replaceable; the runtime, leases and DB are real.
func TestRemoteHandoffAcrossHostRestart(t *testing.T) {
	var requests atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var item Params
		switch n := requests.Add(1); n {
		case 1:
			item = Params{"type": "function_call", "call_id": "ask", "name": "command", "arguments": `{"command":"echo waiting","sandbox_permissions":"network","justification":"test approval"}`}
		case 2:
			item = Params{"type": "message", "role": "assistant", "content": []Params{{"type": "output_text", "text": "denial acknowledged"}}}
		default:
			t.Error("host replayed previous request")
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		body, _ := json.Marshal(Params{"type": "response.completed", "response": Params{"status": "completed", "id": "mock", "output": []Params{item}, "usage": Params{"input_tokens": 2, "output_tokens": 3}}})
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", body)
	}))
	t.Cleanup(provider.Close)
	svc := testservice.Start(t, provider.URL)
	ctx := svc.Context
	var current atomic.Pointer[local.Host]
	var revoked atomic.Bool
	current.Store(svc.Core)
	token := rand.Text()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if revoked.Load() || r.URL.Path != "/v1/runtime" || r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h := current.Load()
		if h == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		session, err := h.Connect(ctx, svc.Workspace)
		if err != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		defer session.Close()
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ws.SetReadLimit(MaxFrame)
		go func() {
			defer ws.CloseNow()
			for {
				b, err := session.Receive()
				if err != nil || ws.Write(ctx, websocket.MessageText, b) != nil {
					return
				}
			}
		}()
		for {
			typ, data, err := ws.Read(ctx)
			if err != nil || typ != websocket.MessageText || session.Send(data) != nil {
				return
			}
		}
	}))
	defer server.Close()
	address := "wss" + strings.TrimPrefix(server.URL, "https")
	dial := func() *Client {
		t.Helper()
		c, err := dialRemote(ctx, server.Client().Transport, address, token, "test")
		if err != nil {
			t.Fatal(err)
		}
		if c.Local() != nil || c.Workspace() != nil {
			t.Fatal("remote peer gained local tools")
		}
		return c
	}
	first := dial()
	defer first.Close()
	var session Session
	if err := first.Call(ctx, "session.create", Params{"interactive": true}, &session); err != nil {
		t.Fatal(err)
	}
	ref := Reference{Source: session.ID, Action: "turn.submit", ID: ID()}
	journal := NewJournal(svc.Home, address, first.Hello.WorkspaceKey)
	admission, err := journal.Submit(ctx, first, ref, Params{"input": "request permission", "sessionId": session.ID, "mode": "start_if_idle"})
	if err != nil || admission.Status != "accepted" {
		t.Fatal("admission", err)
	}
	wait := func(c *Client) *Approval {
		t.Helper()
		for {
			v, err := LoadView(ctx, c, session.ID, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(v.Pending) == 1 && v.Pending[0].Approval != nil {
				if v.State.Task.ExecutionID != admission.ExecutionID {
					t.Fatal("different execution on second device")
				}
				return v.Pending[0].Approval
			}
			select {
			case <-ctx.Done():
				t.Fatal("approval did not survive disconnect")
			case <-time.After(15 * time.Millisecond):
			}
		}
	}
	original := wait(first)
	first.Close()
	second := dial()
	if wait(second).ID != original.ID || requests.Load() != 1 {
		t.Fatal("hand-off changed pending approval")
	}
	second.Close()
	current.Store(nil)
	closeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	err = svc.Core.Close(closeCtx)
	cancel()
	if err != nil {
		t.Fatal("close host while waiting", err)
	}
	if peer, err := dialRemote(ctx, server.Client().Transport, address, token, "test"); err == nil {
		peer.Close()
		t.Fatal("offline endpoint silently connected")
	}
	if pending, err := journal.Pending(); err != nil || len(pending) != 1 || pending[0] != ref {
		t.Fatal("lost identity on outage", err)
	}
	ext := filepath.Ext(svc.PTY)
	next, err := local.Open(filepath.Join(svc.Bin, "lune-sandbox"+ext), filepath.Join(svc.Bin, "engram"+ext))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := next.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	current.Store(next)
	resumed := dial()
	defer resumed.Close()
	if resumed.Hello.WorkspaceKey != first.Hello.WorkspaceKey || resumed.Hello.WorkspaceBinding == "" || resumed.Hello.WorkspaceBinding != first.Hello.WorkspaceBinding || wait(resumed).ID != original.ID {
		t.Fatal("restart changed pending work")
	}
	got := Lookup(ctx, resumed, ref)
	if got.ExecutionID != admission.ExecutionID || got.SessionID != session.ID {
		t.Fatal("lost original receipt")
	}
	if err := resumed.Call(ctx, "approval.resolve", Params{"sessionId": session.ID, "id": original.ID, "decision": "deny"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := resumed.Call(ctx, "turn.wait", Params{"sessionId": session.ID, "executionId": admission.ExecutionID}, nil); err != nil {
		t.Fatal(err)
	}
	v, err := LoadView(ctx, resumed, session.ID, "", nil)
	if err != nil || len(v.Pending) != 0 || v.LastResult.ExecutionID != admission.ExecutionID || v.LastResult.Status != "completed" || requests.Load() != 2 {
		t.Fatal("incorrect result after resuming", err, requests.Load())
	}
	resumed.Close()
	revoked.Store(true)
	if _, err := dialRemote(ctx, server.Client().Transport, address, token, "test"); !errors.Is(err, ErrRemoteAuthorization) {
		t.Fatal("authorization failure treated as a transient disconnect")
	}
}

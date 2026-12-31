package client

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/afterlune/lune/desktop/internal/testservice"
)

// Exercise the installed bridge, a real local service and a deliberately
// delayed provider. HOME and all platform-specific state roots are private.
func TestAcceptedTurnOutlivesClient(t *testing.T) {
	ctx := t.Context()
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
	svc := testservice.Start(t, provider.URL)
	home, workspace, helper := svc.Home, svc.Workspace, svc.Core
	testContext := svc.Context
	var err error
	dial := func() *Client {
		c, err := DialLocal(testContext, helper, workspace, "test")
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

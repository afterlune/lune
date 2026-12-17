package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	publicmodel "github.com/afterlune/lune/core/model"
)

type streamReadProvider struct {
	*scriptedHostProvider
	finished chan struct{}
}

func (p *streamReadProvider) StreamResponse(ctx context.Context, req publicmodel.ModelRequest, profile publicmodel.ModelProfile, emit func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	response, err := p.CreateResponse(ctx, req, profile)
	if err != nil {
		return nil, err
	}
	if c, ok := response.Output[0].(publicmodel.OutputFunctionCall); ok {
		i := 0
		if err := emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamToolCompleted, ToolCall: &c, OutputIndex: &i}); err != nil {
			return nil, err
		}
		select {
		case <-p.finished:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
			return nil, errors.New("read did not finish during stream")
		}
	}
	return response, emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamCompleted, Response: response})
}

func TestStreamReadDurableBeforeModelCompletion(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("file content"), 0600); err != nil {
		t.Fatal(err)
	}
	p := &streamReadProvider{scriptedHostProvider: &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		hostToolCallResponse("first", "read_file", `{"path":"a.txt"}`), hostTextResponse("done"),
	}}, finished: make(chan struct{})}
	client, err := New(testProtocolConfig(runtimeTestConfig(dir, t.TempDir(), p)))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	saved, err := client.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := client.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	events := subscribeTestEvents(t, client, saved.ID)
	sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "read a.txt"), PermissionMode: PermissionWorkspace}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	var id string
	for {
		select {
		case <-ctx.Done():
			t.Fatal("no early read")
		case e, ok := <-events:
			if !ok {
				t.Fatal("events closed")
			}
			if e.Kind == EventToolStarted {
				id = e.Tool.InvocationID
				rec, err := client.sessions.GetToolInvocationForSession(ctx, saved.ID, id)
				if err != nil || rec.CallID != "first" {
					t.Fatalf("missing durable invocation %q: %v", id, err)
				}
			}
			if e.Kind != EventToolFinished {
				continue
			}
			if id == "" || id != e.Tool.InvocationID || e.Tool.Failed {
				t.Fatalf("bad tool event %+v", e.Tool)
			}
			// EventToolFinished precedes the result write. Hold the model open until
			// that write completes, since successful turn cleanup deletes receipts.
			for {
				rec, err := client.sessions.GetToolInvocationForSession(ctx, saved.ID, id)
				if err != nil {
					t.Fatal(err)
				}
				if len(rec.Output) > 0 {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(time.Millisecond):
				}
			}
			close(p.finished)
			result, err := rt.WaitTurn(ctx, sub.ExecutionID)
			if err != nil || result.Status != TaskCompleted {
				t.Fatalf("turn %v %v", result.Status, err)
			}
			return
		}
	}
}

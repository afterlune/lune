package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

type viewProvider struct {
	scriptedHostProvider
	ready   chan struct{}
	release chan struct{}
}

func (p *viewProvider) StreamResponse(ctx context.Context, req model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	for _, part := range []string{"same ", "answer"} {
		if err := emit(model.ModelStreamEvent{Type: model.ModelStreamTextDelta, Delta: part}); err != nil {
			return nil, err
		}
	}
	select {
	case p.ready <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-p.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return p.CreateResponse(ctx, req, profile)
}

func TestSessionViewStableAcrossCommitForkAndRewind(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	p := &viewProvider{ready: make(chan struct{}, 1), release: make(chan struct{}, 1)}
	p.responses = []*model.ModelResponse{hostTextResponse("same answer"), hostTextResponse("same answer")}
	c := newProgrammaticCore(t, p)
	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := c.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	defer close(p.release)
	var ids []string
	for i := 0; i < 2; i++ {
		sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "same question")}, StartIfIdle)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-p.ready:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		live, err := rt.View(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if live.Draft == nil || live.Draft.Text != "same answer" || live.Draft.Sequence != 2 || live.Draft.ExecutionID != sub.ExecutionID || live.State.Task.Status != TaskRunning {
			t.Fatalf("bad live view: %+v %+v", live.Draft, live.State)
		}
		same, err := rt.ViewSince(ctx, live.Revision)
		if err != nil || same.Revision != live.Revision || same.Entries != nil || same.Draft == nil || same.Draft.ID != live.Draft.ID {
			t.Fatalf("unchanged view lost the live draft: %v", err)
		}
		id := live.Draft.ID
		if len(live.Entries) != i*2+1 || live.Entries[i*2].InputID != sub.ExecutionID {
			t.Fatalf("missing input origin: %+v", live.Entries)
		}
		p.release <- struct{}{}
		if result, err := rt.WaitTurn(ctx, sub.ExecutionID); err != nil || result.Status != TaskCompleted {
			t.Fatalf("turn: %v %v", result.Status, err)
		}
		final, err := rt.ViewSince(ctx, live.Revision)
		if err != nil {
			t.Fatal(err)
		}
		if final.LastResult == nil || final.LastResult.ExecutionID != sub.ExecutionID || final.LastResult.Status != TaskCompleted {
			t.Fatalf("wrong receipt: %+v", final.LastResult)
		}
		if final.Draft != nil || final.State.Task.Status != TaskIdle || final.Cursor <= live.Cursor || len(final.Entries) != 2*i+2 {
			t.Fatalf("incomplete view: %+v", final.State)
		}
		control, err := rt.ControlView(ctx)
		if err != nil || control.State.Task.Status != TaskIdle || control.LastResult == nil || control.LastResult.ExecutionID != sub.ExecutionID || len(control.Pending) != 0 || control.Entries != nil || len(control.Session.History) != 0 || control.Cursor < final.Cursor {
			t.Fatalf("control view is not the same lightweight snapshot: %+v, %v", control, err)
		}
		same, err = rt.ViewSince(ctx, final.Revision)
		if err != nil || same.Revision != final.Revision || same.Entries != nil || same.LastResult == nil || same.LastResult.ExecutionID != sub.ExecutionID {
			t.Fatalf("unchanged view lost the terminal receipt: %v", err)
		}
		last := final.Entries[2*i+1]
		if last.ID != id || last.ExecutionID != sub.ExecutionID || last.StreamID != id {
			t.Fatalf("lost stream identity %q: %+v", id, last)
		}
		if strings.Contains(string(final.Session.History), id) || strings.Contains(string(final.Session.ModelContext), id) {
			t.Fatal("presentation data entered model history")
		}
		ids = append(ids, id)
	}
	if ids[0] == ids[1] {
		t.Fatal("identical messages from different turns collided")
	}
	fork, err := c.ForkSession(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := fork.Timeline()
	if err != nil || len(entries) != 4 || entries[3].ID != ids[1] {
		t.Fatal("fork lost timeline", err)
	}
	if _, err = c.RewindSession(ctx, saved.ID, 1); err != nil {
		t.Fatal(err)
	}
	v, err := rt.View(ctx)
	if err != nil || len(v.Entries) != 2 || v.Entries[1].ID != ids[0] || len(v.Session.Origins) != 2 {
		t.Fatalf("rewound view: %+v %v", v.Session.Origins, err)
	}
}

func TestTimelineToolIDsScopedToExecution(t *testing.T) {
	var items []any
	var origins []storage.Origin
	for i := 0; i < 2; i++ {
		exec := fmt.Sprint("exec", i)
		origins = append(origins, storage.Origin{Start: len(items), Count: 2, ExecutionID: exec, RequestID: "request"}, storage.Origin{Start: len(items) + 2, Count: 1, ExecutionID: exec, InvocationID: "inv-" + exec})
		items = append(items, map[string]string{"type": "message", "role": "assistant", "content": "checking"}, map[string]string{"type": "function_call", "call_id": "id", "name": "tool"}, map[string]string{"type": "function_call_output", "call_id": "id", "output": "ok"})
	}
	raw, _ := json.Marshal(items)
	entries, err := projectTimeline("s", raw, origins)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i += 3 {
		if !entries[i].Narration || entries[i+2].CallEntryID != entries[i+1].ID || entries[i+1].InvocationID != entries[i+2].InvocationID {
			t.Fatal("wrong tool association", entries)
		}
	}
	if entries[1].ID == entries[4].ID {
		t.Fatal("same provider call ID merged across turns")
	}
}

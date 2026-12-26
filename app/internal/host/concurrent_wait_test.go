package core

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	m "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type reusedWaitTool struct {
	testPauseTool
	calls atomic.Int32
}

func (w *reusedWaitTool) Run(ctx context.Context, args json.RawMessage) tool.Result {
	w.calls.Add(1)
	return tool.Result{Err: &tool.SuspendError{WaitID: "reusable", Kind: testPauseToolName, PauseTurn: true, Metadata: args}}
}

func TestConcurrentExternalWaits(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	reg := pauseToolRegistration()
	reg.Metadata.ReadOnly = true
	waiter := &reusedWaitTool{}
	reg.Tool = waiter
	r := hostToolCallResponse("a", testPauseToolName, "{}")
	r.Output = append(r.Output, m.OutputFunctionCall{CallID: "b", Name: testPauseToolName, Arguments: "{}"})
	p := &scriptedHostProvider{responses: []*m.ModelResponse{r, hostTextResponse("ok")}}
	cfg := testProtocolConfig(runtimeTestConfig(t.TempDir(), t.TempDir(), p))
	cfg.Tools = []tool.Registration{reg}
	open := func() (*Core, func()) {
		db, err := sqlite.Open(ctx, cfg.StateDir, sqlite.Options{})
		if err != nil {
			t.Fatal(err)
		}
		cfg.SessionStore, cfg.LeaseGuard = db.Session(), db
		c, err := New(cfg)
		if err != nil {
			db.Close()
			t.Fatal(err)
		}
		return c, func() {
			if err := c.Close(context.Background()); err != nil {
				t.Error(err)
			}
			db.Close()
		}
	}
	c, closeCore := open()
	defer func() { closeCore() }()
	s, e := c.CreateSession(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	rt, e := c.OpenSessionRuntime(ctx, s.ID)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { rt.Close(context.Background()) }()
	a, e := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "test read only dependencies")}, StartIfIdle)
	if e != nil {
		t.Fatal(e)
	}
	_, e = rt.WaitTurn(ctx, a.ExecutionID)
	if e != nil {
		t.Fatal(e)
	}
	w := waitPendingPause(t, rt, a.ExecutionID)
	if waiter.calls.Load() != 2 {
		t.Fatal("expected simultaneous waits", waiter.calls.Load())
	}
	if err := rt.Close(ctx); err != nil {
		t.Fatal(err)
	}
	closeCore()
	c, closeCore = open()
	rt, e = c.OpenSessionRuntime(ctx, s.ID)
	if e != nil {
		t.Fatal(e)
	}
	if e = rt.CompleteExternalWait(ctx, w.ID, ExternalWaitResult{Output: "answered a"}); e != nil {
		t.Fatal(e)
	}
	res, e := rt.WaitTurn(ctx, a.ExecutionID)
	ws, e2 := rt.PendingExternalWaits(ctx)
	t.Logf("after a status %s wait count %d err %v / %v", res.Status, len(ws), e, e2)
	if e != nil || e2 != nil || res.Status != TaskPaused || len(ws) != 1 {
		t.Fatal("lost second wait")
	}
	if ws[0].ID == w.ID || ws[0].WaitID != w.WaitID {
		t.Fatal("repeated first wait")
	}
	if e = rt.CompleteExternalWait(ctx, w.ID, ExternalWaitResult{Output: "duplicate"}); e == nil {
		t.Fatal("stale answer completed another call")
	}
	if e = rt.CompleteExternalWait(ctx, ws[0].ID, ExternalWaitResult{Output: "answered b"}); e != nil {
		t.Fatal(e)
	}
	if res, e = rt.WaitTurn(ctx, a.ExecutionID); e != nil || res.Status != TaskCompleted {
		t.Fatal(res.Status, e)
	}
	if waiter.calls.Load() != 2 || len(p.seenRequests) != 2 {
		t.Fatal("unexpected dispatch", waiter.calls.Load(), len(p.seenRequests))
	}
	var answers []string
	for _, item := range p.seenRequests[1].Input.Items {
		if out, ok := item.(m.InputFunctionCallOutput); ok && out.Output.Text != nil {
			answers = append(answers, *out.Output.Text)
		}
	}
	if len(answers) != 2 || answers[0] != "answered a" || answers[1] != "answered b" {
		t.Fatal(answers)
	}
}

package core

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
)

type testResources struct {
	busy    bool
	stopped int
}

var errResourceBusy = errors.New("busy background process")

func (r *testResources) RequireIdle(context.Context, string) error {
	if r.busy {
		return errResourceBusy
	}
	return nil
}

func (r *testResources) FinishExecution(context.Context, string, string) error { return nil }

func (r *testResources) RestoreSession(context.Context, string) error { return nil }

func (r *testResources) StopSession(context.Context, string) error { r.stopped++; return nil }

func TestSessionResourcesBlockDeleteAndRebind(t *testing.T) {
	c := newProgrammaticCore(t, &scriptedHostProvider{})
	ctx := t.Context()
	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := &testResources{busy: true}
	c.resources = []SessionResources{r}
	if err = c.DeleteSession(ctx, saved.ID); !errors.Is(err, errResourceBusy) {
		t.Fatal(err)
	}
	if _, err = c.RebindSession(ctx, saved.ID); !errors.Is(err, errResourceBusy) {
		t.Fatal(err)
	}
	if _, err = c.GetSession(ctx, saved.ID); err != nil || r.stopped != 0 {
		t.Fatal("modified protected session", err)
	}
	r.busy = false
	if err = c.DeleteSession(ctx, saved.ID); err != nil {
		t.Fatal(err)
	}
}

type receiptResource struct {
	testResources
	c     *Core
	calls atomic.Int32
}

func (r *receiptResource) FinishExecution(ctx context.Context, s, e string) error {
	receipt, found, err := r.c.TurnResult(ctx, s, e)
	if err != nil || !found || receipt.Status != string(TaskDiscarded) {
		return errors.New("cleanup without a discard receipt")
	}
	if r.calls.Add(1) == 1 {
		return errResourceBusy
	}
	return nil
}

func TestExecutionResourceCleanupAfterDiscard(t *testing.T) {
	ctx := t.Context()
	c := newProgrammaticCore(t, &scriptedHostProvider{responses: []*model.ModelResponse{askUserToolCallResponse("choose", []string{"a", "b"})}}, pauseToolRegistration())
	resource := &receiptResource{c: c}
	c.resources = []SessionResources{resource}
	s, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := c.OpenSessionRuntime(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "start")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := rt.WaitTurn(ctx, sub.ExecutionID); err != nil || res.Status != TaskPaused {
		t.Fatal(res.Status, err)
	}
	if err = c.RestoreSessionResources(ctx, s.ID); err != nil || resource.calls.Load() != 0 {
		t.Fatal("premature cleanup", err)
	}
	// Emulate a recovery drain that has already read the child links.
	// A cancelled discard must not publish a receipt behind its back.
	c.mu.RLock()
	entry := c.tasks.lease(s.ID)
	c.mu.RUnlock()
	entry.transition.Lock()
	bounded, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	discarded, discardErr := c.discardPaused(bounded, s.ID)
	cancel()
	entry.transition.Unlock()
	if discarded || !errors.Is(discardErr, context.DeadlineExceeded) || resource.calls.Load() != 0 {
		t.Fatal("discard raced recovery", discarded, discardErr)
	}
	if ok, err := c.discardPaused(ctx, s.ID); !errors.Is(err, errResourceBusy) || !ok {
		t.Fatal(ok, err)
	}
	if err = c.RestoreSessionResources(ctx, s.ID); err != nil || resource.calls.Load() != 2 {
		t.Fatal("did not retry cleanup on takeover", err, resource.calls.Load())
	}
	if err = c.cleanupTerminalRun(ctx, s.ID, sub.ExecutionID); err != nil {
		t.Fatal(err)
	}
}

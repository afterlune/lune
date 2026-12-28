package core

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

// Run a concurrent transition after the wait has been read but before its reply is admitted.
type afterWaitRead struct {
	storage.TurnResultReader
	after func()
}

func (s *afterWaitRead) TurnResult(ctx context.Context, sessionID, executionID string) (storage.TurnResult, bool, error) {
	result, ok, err := s.TurnResultReader.TurnResult(ctx, sessionID, executionID)
	if after := s.after; after != nil {
		s.after = nil
		after()
	}
	return result, ok, err
}

type affinityProvider struct{ *scriptedHostProvider }

func (affinityProvider) PromptCacheCapabilities(publicmodel.ModelProfile) publicmodel.PromptCacheCapabilities {
	return publicmodel.PromptCacheCapabilities{Key: true, SessionAffinity: true}
}

func TestForkPausedTaskClonesCheckpointAndDurableReceipts(t *testing.T) {
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		askUserToolCallResponse("Continue?", []string{"yes", "no"}),
		hostTextResponse("fork completed"),
		hostTextResponse("source completed"),
	}}
	provider.responses[0].PromptCacheTurnState = "source-route"
	client := newProgrammaticCore(t, affinityProvider{provider}, pauseToolRegistration())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	source, err := client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	input, err := NewTaskInput("ask me before continuing")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.RunTask(ctx, TaskRequest{SessionID: source.ID, Input: input}); !errors.Is(err, ErrTaskPaused) {
		t.Fatalf("RunTask error = %v, want a user-question pause", err)
	}
	sourceRuntime, err := client.OpenSessionRuntime(ctx, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		client.mu.RLock()
		draining := client.tasks.isDraining(source.ID)
		client.mu.RUnlock()
		if !draining {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for source queue drain after pause")
		}
		time.Sleep(time.Millisecond)
	}
	var sourceQuestion ExternalWaitInfo
	for _, request := range mustPendingRequests(t, sourceRuntime, ctx) {
		if request.ExternalWait != nil {
			sourceQuestion = *request.ExternalWait
		}
	}
	if sourceQuestion.InvocationID == "" || sourceQuestion.CallID == "" {
		t.Fatalf("source question = %#v", sourceQuestion)
	}
	t.Run("discard between wait read and reply", func(t *testing.T) {
		fork, err := client.ForkPausedTask(ctx, source.ID)
		if err != nil {
			t.Fatal(err)
		}
		waits, err := client.PendingExternalWaits(ctx, fork.ID)
		if err != nil || len(waits) != 1 || waits[0].ID == sourceQuestion.ID {
			t.Fatal("fork wait identity", err)
		}
		reader := client.checkpoints.results
		defer func() { client.checkpoints.results = reader }()
		client.checkpoints.results = &afterWaitRead{TurnResultReader: reader, after: func() {
			if ok, err := client.discardPaused(ctx, fork.ID); err != nil || !ok {
				t.Fatalf("discard fork: %v", err)
			}
		}}
		err = client.CompleteExternalWait(ctx, fork.ID, waits[0].ID, ExternalWaitResult{Output: "late"})
		if !errors.Is(err, storage.ErrCheckpointConflict) {
			t.Fatalf("late reply: %v", err)
		}
		if inputs, err := client.replies.ResumeInputs(ctx, fork.ID, client.checkpoints.CheckpointID(fork.ID)); err != nil || len(inputs) != 0 {
			t.Fatalf("remaining replies: %d, %v", len(inputs), err)
		}
	})
	answer, _ := json.Marshal(map[string]any{"wait_id": sourceQuestion.WaitID, "output": "yes"})
	cp, err := client.checkpoints.Load(ctx, sourceQuestion.RunID)
	if err != nil {
		t.Fatal(err)
	}
	inserted, err := client.replies.PutResumeInput(ctx, storage.CheckpointRef{SessionID: source.ID, RunID: sourceQuestion.RunID, ExecutionID: sourceQuestion.ExecutionID, Revision: cp.Revision}, storage.ResumeInput{
		RunID: sourceQuestion.RunID, InvocationID: sourceQuestion.InvocationID, CallID: sourceQuestion.CallID, Payload: answer,
	})
	if err != nil || !inserted {
		t.Fatalf("save source answer receipt: inserted=%t error=%v", inserted, err)
	}
	invocation := storage.ToolInvocation{
		RunID: sourceQuestion.RunID, InvocationID: "fork-copy-receipt", SessionID: source.ID,
		ExecutionID: sourceQuestion.ExecutionID, AgentID: "lead", CallID: "completed-call", Name: "host_echo",
		Arguments: json.RawMessage(`{}`),
	}
	if _, _, err := client.invocations.StartToolInvocation(ctx, invocation); err != nil {
		t.Fatal(err)
	}
	if err := client.invocations.SaveToolInvocationOutput(ctx, invocation.RunID, invocation.InvocationID, storage.ToolInvocationCompleted, json.RawMessage(`{"output":"saved"}`), nil, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}

	t.Run("discard inherited reply", func(t *testing.T) {
		fork, err := client.ForkPausedTask(ctx, source.ID)
		if err != nil {
			t.Fatal(err)
		}
		// An answered fork is already queued. Discard must never race an
		// accepted continuation, so explicitly stop it before discarding.
		if ok, err := client.discardPaused(ctx, fork.ID); ok || !errors.Is(err, ErrSessionBusy) {
			t.Fatalf("discarded queued fork: %t %v", ok, err)
		}
		rt, err := client.openSessionRuntime(ctx, fork.ID, openForResume)
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close(context.Background())
		state, err := rt.State(ctx)
		if err != nil || state.Task.Status != TaskQueued {
			t.Fatal(state.Task.Status, err)
		}
		if ok, err := rt.Interrupt(ctx, state.Task.ExecutionID); err != nil || !ok {
			t.Fatal("stop answered fork", err)
		}
		if ok, err := client.discardPaused(ctx, fork.ID); err != nil || !ok {
			t.Fatalf("discard fork: %v", err)
		}
		if inputs, err := client.replies.ResumeInputs(ctx, fork.ID, client.checkpoints.CheckpointID(fork.ID)); err != nil || len(inputs) != 0 {
			t.Fatalf("remaining fork replies: %d, %v", len(inputs), err)
		}
	})
	fork, err := client.ForkPausedTask(ctx, source.ID)
	if err != nil {
		t.Fatalf("ForkPausedTask: %v", err)
	}
	forkRunID := client.checkpoints.CheckpointID(fork.ID)
	forkCheckpoint, err := client.checkpoints.Load(ctx, forkRunID)
	if err != nil {
		t.Fatal(err)
	}
	if forkCheckpoint.State.RunID != forkRunID || forkCheckpoint.Revision != 1 {
		t.Fatalf("fork checkpoint identity = run %q revision %d", forkCheckpoint.State.RunID, forkCheckpoint.Revision)
	}
	if cp.State.PromptCacheTurnState != "source-route" || forkCheckpoint.State.PromptCacheTurnState != "" {
		t.Fatal("paused routing state must remain exclusive to the source task")
	}
	forkExecutionID := forkCheckpoint.State.ExecutionID
	if forkExecutionID == "" || forkExecutionID == sourceQuestion.ExecutionID {
		t.Fatalf("fork execution id = %q, source = %q", forkExecutionID, sourceQuestion.ExecutionID)
	}
	clonedTool, err := client.invocations.GetToolInvocationForSession(ctx, fork.ID, invocation.InvocationID)
	if err != nil || clonedTool.SessionID != fork.ID || clonedTool.ExecutionID != forkExecutionID || clonedTool.Status != storage.ToolInvocationCompleted {
		t.Fatalf("forked tool receipt = %#v, error=%v", clonedTool, err)
	}
	forkInputs, err := client.replies.ResumeInputs(ctx, fork.ID, forkRunID)
	if err != nil || len(forkInputs) != 1 || string(forkInputs[0].Payload) != string(answer) {
		t.Fatalf("forked continuation receipts = %#v, error=%v", forkInputs, err)
	}
	// Inspect the pending work through a read-only handle so asserting on it
	// cannot race the queue drain that a normal open schedules.
	forkInspector, err := client.OpenSessionRuntimeReadOnly(ctx, fork.ID)
	if err != nil {
		t.Fatal(err)
	}
	var forkQuestion ExternalWaitInfo
	for _, request := range mustPendingRequests(t, forkInspector, ctx) {
		if request.ExternalWait != nil {
			forkQuestion = *request.ExternalWait
		}
	}
	if err := forkInspector.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if forkQuestion.RunID != forkRunID || forkQuestion.ExecutionID != forkExecutionID || forkQuestion.InvocationID != sourceQuestion.InvocationID || forkQuestion.CallID != sourceQuestion.CallID {
		t.Fatalf("fork question identity = %#v, source = %#v", forkQuestion, sourceQuestion)
	}

	// The fork carries the durable answer, so opening its runtime schedules a
	// drain that resumes the turn without an explicit Recover. Wait for the
	// auto-resumed turn instead of racing it.
	forkRuntime, err := client.OpenSessionRuntime(ctx, fork.ID)
	if err != nil {
		t.Fatal(err)
	}
	forkResult, err := forkRuntime.WaitTurn(ctx, forkExecutionID)
	if err != nil || forkResult.Status != TaskCompleted {
		t.Fatalf("fork result = %s, error=%v", forkResult.Status, err)
	}
	if _, err := sourceRuntime.Recover(ctx); err != nil {
		t.Fatalf("recover source: %v", err)
	}
	sourceResult, err := sourceRuntime.WaitTurn(ctx, sourceQuestion.ExecutionID)
	if err != nil || sourceResult.Status != TaskCompleted {
		t.Fatalf("source result = %#v, error=%v", sourceResult, err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.seenRequests) != 3 {
		t.Fatalf("requests = %d", len(provider.seenRequests))
	}
	first, branch, resumed := provider.seenRequests[0].PromptCache, provider.seenRequests[1].PromptCache, provider.seenRequests[2].PromptCache
	if first == nil || branch == nil || resumed == nil {
		t.Fatal("missing affinity hint")
	}
	if branch.Key == first.Key || branch.ThreadID == first.ThreadID || branch.TurnState != "" {
		t.Fatal("fork replayed the original route")
	}
	if resumed.Key != first.Key || resumed.ThreadID != first.ThreadID || resumed.TurnState != "source-route" {
		t.Fatal("recovery lost the original route")
	}
}

func mustPendingRequests(t *testing.T, runtime *SessionRuntime, ctx context.Context) []PendingRequest {
	t.Helper()
	requests, err := runtime.PendingRequests(ctx)
	if err != nil {
		t.Fatalf("PendingRequests: %v", err)
	}
	return requests
}

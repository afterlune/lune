package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	storageMemory "github.com/afterlune/lune/app/internal/host/storage/memory"
)

type failingHostProvider struct {
	err error
}

func (failingHostProvider) Name() string { return "host" }
func (p failingHostProvider) CreateResponse(context.Context, publicmodel.ModelRequest, publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	return nil, p.err
}
func (p failingHostProvider) StreamResponse(context.Context, publicmodel.ModelRequest, publicmodel.ModelProfile, func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	return nil, p.err
}

func TestSessionRuntimeWaitTurnResultSurvivesReopen(t *testing.T) {
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{hostTextResponse("durable response"), hostTextResponse("durable response")}}
	workspace, stateDir := t.TempDir(), t.TempDir()
	baseStore := storageMemory.NewSessionStore()
	config := runtimeTestConfig(workspace, stateDir, provider)
	config.SessionStore = baseStore
	client, err := newTestCore(config)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	runResponse, err := client.RunTask(context.Background(), TaskRequest{SessionID: saved.ID, Input: mustSettingsTaskInput(t, "blocking response format")})
	if err != nil {
		t.Fatal(err)
	}
	submission, err := runtime.SubmitTurn(context.Background(), TurnRequest{Input: mustSettingsTaskInput(t, "durable result")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	result, err := runtime.WaitTurn(context.Background(), submission.ExecutionID)
	if err != nil || result.Status != TaskCompleted || len(result.Response) == 0 || !json.Valid(result.Response) {
		t.Fatalf("WaitTurn result = %#v, error=%v", result, err)
	}
	if string(result.Response) != string(runResponse.Response) {
		t.Fatalf("WaitTurn response differs from RunTask: got %s, want %s", result.Response, runResponse.Response)
	}
	firstResponse := append(json.RawMessage(nil), result.Response...)
	result, err = runtime.WaitTurn(context.Background(), submission.ExecutionID)
	if err != nil || result.Status != TaskCompleted || string(result.Response) != string(firstResponse) {
		t.Fatalf("repeated WaitTurn result = %#v, error=%v", result, err)
	}
	readResult, found, err := runtime.GetTurnResult(context.Background(), submission.ExecutionID)
	if err != nil || !found || readResult.Status != TaskCompleted || string(readResult.Response) != string(firstResponse) {
		t.Fatalf("GetTurnResult = %#v, found=%t, error=%v", readResult, found, err)
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	reopened, err := newTestCore(config)
	if err != nil {
		t.Fatalf("reopen Core: %v", err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(context.Background()); err != nil {
			t.Errorf("close reopened Core: %v", err)
		}
	})
	runtime, err = reopened.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	result, err = runtime.WaitTurn(context.Background(), submission.ExecutionID)
	if err != nil || result.Status != TaskCompleted || string(result.Response) != string(firstResponse) {
		t.Fatalf("reopened WaitTurn result = %#v, error=%v", result, err)
	}
	readResult, found, err = runtime.GetTurnResult(context.Background(), submission.ExecutionID)
	if err != nil || !found || readResult.Status != TaskCompleted || string(readResult.Response) != string(firstResponse) {
		t.Fatalf("reopened GetTurnResult = %#v, found=%t, error=%v", readResult, found, err)
	}
	fork, err := reopened.ForkSession(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := reopened.queue.store.TurnResult(context.Background(), fork.ID, submission.ExecutionID); err != nil || found {
		t.Fatalf("fork copied turn result found=%t, error=%v", found, err)
	}
	provider.mu.Lock()
	requests := provider.requests
	provider.mu.Unlock()
	if requests != 2 {
		t.Fatalf("provider requests = %d, want 2", requests)
	}
}

func TestSessionRuntimeWaitTurnCancellationDoesNotInterruptExecution(t *testing.T) {
	provider := &barrierHostProvider{entered: make(chan string, 1), release: make(chan struct{}, 1)}
	client := newProgrammaticCore(t, provider)
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	submission, err := runtime.SubmitTurn(context.Background(), TurnRequest{Input: mustSettingsTaskInput(t, "wait cancellation")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithCancel(context.Background())
	waitDone := make(chan error, 1)
	go func() {
		_, err := runtime.WaitTurn(waitCtx, submission.ExecutionID)
		waitDone <- err
	}()
	_ = receiveProviderInput(t, provider.entered)
	cancel()
	select {
	case err := <-waitDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("WaitTurn error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitTurn did not stop after its context was canceled")
	}
	if state, err := runtime.State(context.Background()); err != nil || state.Task.Status != TaskRunning {
		t.Fatalf("task after canceling waiter = %#v, error=%v", state, err)
	}
	provider.release <- struct{}{}
	result, err := runtime.WaitTurn(context.Background(), submission.ExecutionID)
	if err != nil || result.Status != TaskCompleted {
		t.Fatalf("WaitTurn after canceled wait = %#v, error=%v", result, err)
	}
}

func TestSessionRuntimeWaitTurnReturnsPausedThenResumedResult(t *testing.T) {
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		askUserToolCallResponse("Choose a deployment target", []string{"staging"}),
		hostTextResponse("Deployment ready."),
	}}
	client := newProgrammaticCore(t, provider, pauseToolRegistration())
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	submission, err := runtime.SubmitTurn(context.Background(), TurnRequest{Input: mustSettingsTaskInput(t, "pause and resume")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	pausedWait := waitTurnAsync(runtime, submission.ExecutionID)
	question := waitPendingPause(t, runtime, submission.ExecutionID)
	paused := waitTurnResult(t, pausedWait)
	if paused.err != nil || paused.result.Status != TaskPaused || paused.result.ExecutionID != submission.ExecutionID {
		t.Fatalf("paused WaitTurn result = %#v, error=%v", paused.result, paused.err)
	}
	// A competing drain owns the inbox. A cancelled submission must not
	// expose a reply to that drain before its permission limit is applied.
	leave, err := client.queue.inboxes.enter(t.Context(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	blocked, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	err = runtime.CompleteExternalWaitWithPermissionLimit(blocked, question.ID, ExternalWaitResult{Output: "premature"}, "")
	cancel()
	leave()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked answer: %v", err)
	}
	if answers, err := client.replies.ResumeInputs(t.Context(), saved.ID, question.RunID); err != nil || len(answers) != 0 {
		t.Fatalf("unadmitted replies=%d err=%v", len(answers), err)
	}
	if err := runtime.CompleteExternalWaitWithPermissionLimit(context.Background(), question.ID, ExternalWaitResult{Output: "staging"}, ""); err != nil {
		t.Fatal(err)
	}
	resumed := waitTurnResult(t, waitTurnAsync(runtime, submission.ExecutionID))
	if resumed.err != nil || resumed.result.Status != TaskCompleted || resumed.result.ExecutionID != submission.ExecutionID || len(resumed.result.Response) == 0 {
		t.Fatalf("resumed WaitTurn result = %#v, error=%v", resumed.result, resumed.err)
	}
}

func TestSessionRuntimeWaitTurnReportsCancelledAndDiscardedStatuses(t *testing.T) {
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		askUserToolCallResponse("Choose before discarding", []string{"continue"}),
	}}
	client := newProgrammaticCore(t, provider, pauseToolRegistration())
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	first, err := runtime.SubmitTurn(context.Background(), TurnRequest{Input: mustSettingsTaskInput(t, "pause before discarding")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	firstWait := waitTurnAsync(runtime, first.ExecutionID)
	question := waitPendingPause(t, runtime, first.ExecutionID)
	paused := waitTurnResult(t, firstWait)
	if paused.err != nil || paused.result.Status != TaskPaused {
		t.Fatalf("paused WaitTurn result = %#v, error=%v", paused.result, paused.err)
	}
	second, err := runtime.SubmitTurn(context.Background(), TurnRequest{Input: mustSettingsTaskInput(t, "cancel before start")}, QueueInput)
	if err != nil {
		t.Fatal(err)
	}
	if accepted, err := runtime.Interrupt(context.Background(), second.ExecutionID); !accepted || err != nil {
		t.Fatal("Interrupt returned false for queued turn")
	}
	cancelled, err := runtime.WaitTurn(context.Background(), second.ExecutionID)
	if err != nil || cancelled.Status != TaskCancelled || cancelled.Response != nil {
		t.Fatalf("cancelled WaitTurn result = %#v, error=%v", cancelled, err)
	}
	if discarded, err := runtime.DiscardPaused(context.Background()); err != nil || !discarded {
		t.Fatalf("DiscardPaused = %t, error=%v", discarded, err)
	}
	discarded, err := runtime.WaitTurn(context.Background(), first.ExecutionID)
	if err != nil || discarded.Status != TaskDiscarded || discarded.Response != nil {
		t.Fatalf("discarded WaitTurn result = %#v, error=%v", discarded, err)
	}
	if question.ExecutionID != first.ExecutionID {
		t.Fatalf("pending question execution = %q, want %q", question.ExecutionID, first.ExecutionID)
	}
}

func TestSessionRuntimeWaitTurnPersistsFailureStatusWithoutErrorDetails(t *testing.T) {
	client := newProgrammaticCore(t, &scriptedHostProvider{})
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	submission, err := runtime.SubmitTurn(context.Background(), TurnRequest{Input: mustSettingsTaskInput(t, "fail once")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	result, err := runtime.WaitTurn(context.Background(), submission.ExecutionID)
	if err != nil || result.Status != TaskFailed || result.Response != nil {
		t.Fatalf("failed WaitTurn result = %#v, error=%v", result, err)
	}
	stored, found, err := client.queue.store.TurnResult(context.Background(), saved.ID, submission.ExecutionID)
	if err != nil || !found || stored.Status != string(TaskFailed) || stored.Response != nil {
		t.Fatalf("stored failed result = %#v found=%t error=%v", stored, found, err)
	}
	events, err := client.events.RuntimeEventsAfter(context.Background(), saved.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if strings.Contains(string(event.Payload), "scripted provider ran out of responses") {
			t.Fatalf("free-form failure detail was persisted: %s", event.Payload)
		}
	}
}

func TestSessionRuntimeWaitTurnPersistsSafeResponsesFailure(t *testing.T) {
	const parameter = "input[0].content[0].annotations"
	const code = "missing_required_parameter"
	const private = "response body must stay private"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"` + code + `","param":"` + parameter + `","message":"` + private + `"}}`))
	}))
	defer server.Close()
	client := newProgrammaticCore(t, failingHostProvider{err: &publicmodel.RequestError{
		StatusCode: http.StatusBadRequest,
		Code:       code,
		Parameter:  parameter,
		Category:   publicmodel.ErrorInvalidRequest,
	}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	saved, err := client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := client.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	submission, err := runtime.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "inspect the directory")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	result, err := runtime.WaitTurn(ctx, submission.ExecutionID)
	if err != nil || result.Status != TaskFailed || result.ModelFailure == nil {
		t.Fatalf("WaitTurn = %+v, %v", result, err)
	}
	stored, found, err := client.queue.store.TurnResult(ctx, saved.ID, submission.ExecutionID)
	if err != nil || !found || strings.Contains(string(stored.ModelFailure), private) {
		t.Fatal("missing or unsafe failure receipt", err)
	}
	lookup, found, err := runtime.GetTurnResult(ctx, submission.ExecutionID)
	if err != nil || !found || lookup.Status != result.Status || lookup.ModelFailure == nil || lookup.ModelFailure.Code != code {
		t.Fatal("failed receipt lookup disagrees with WaitTurn", err)
	}
	failure := result.ModelFailure
	if failure.StatusCode != http.StatusBadRequest || failure.Code != code || failure.Parameter != parameter {
		t.Fatalf("durable model failure = %+v", failure)
	}
	events, err := client.events.RuntimeEventsAfter(ctx, saved.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if strings.Contains(string(event.Payload), private) {
			t.Fatal("provider message was persisted")
		}
	}
}

func TestSessionRuntimeFinalizesCompletedCheckpointAfterRestartWithoutRerunning(t *testing.T) {
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{{
		Status: "completed",
		Output: []publicmodel.ResponseOutputItem{
			publicmodel.OutputCompaction{ID: "cmp-checkpoint", EncryptedContent: "checkpoint-compaction-state"},
			publicmodel.OutputReasoning{EncryptedContent: "checkpoint-reasoning-state", Signature: "checkpoint-signature"},
			publicmodel.OutputMessage{Role: publicmodel.RoleAssistant, Content: []publicmodel.OutputContentPart{publicmodel.OutputText{Text: "finish before commit"}}},
		},
	}}}
	workspace, stateDir := t.TempDir(), t.TempDir()
	baseStore := storageMemory.NewSessionStore()
	faultStore := &failingCommitStore{SessionStore: baseStore, failErr: errors.New("reject turn result")}
	faultStore.failComplete.Store(true)
	config := runtimeTestConfig(workspace, stateDir, provider)
	config.SessionStore = faultStore
	client, err := newTestCore(config)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	submission, err := runtime.SubmitTurn(context.Background(), TurnRequest{Input: mustSettingsTaskInput(t, "complete checkpoint")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 100*time.Millisecond)
	_, waitErr := runtime.WaitTurn(waitCtx, submission.ExecutionID)
	cancelWait()
	if waitErr == nil || !strings.Contains(waitErr.Error(), "reject turn result") {
		t.Fatalf("WaitTurn before checkpoint recovery error = %v, want persistence error", waitErr)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		client.mu.RLock()
		running := client.tasks.anyRunning()
		client.mu.RUnlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("checkpoint execution did not leave its running state")
		}
		time.Sleep(5 * time.Millisecond)
	}
	faultStore.failComplete.Store(false)
	if err := client.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	reopened, err := newTestCore(config)
	if err != nil {
		t.Fatalf("reopen Core: %v", err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(context.Background()); err != nil {
			t.Errorf("close reopened Core: %v", err)
		}
	})
	runtime, err = reopened.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	result, err := runtime.WaitTurn(context.Background(), submission.ExecutionID)
	if err != nil || result.Status != TaskCompleted || len(result.Response) == 0 {
		t.Fatalf("recovered WaitTurn result = %#v, error=%v", result, err)
	}
	recoveredSession, err := reopened.GetSession(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(recoveredSession.ModelContext), "checkpoint-reasoning-state") ||
		!strings.Contains(string(recoveredSession.ModelContext), "checkpoint-compaction-state") ||
		strings.Contains(string(recoveredSession.History), "checkpoint-reasoning-state") {
		t.Fatalf("recovered provider context or transcript is incomplete: context=%s history=%s", recoveredSession.ModelContext, recoveredSession.History)
	}
	provider.mu.Lock()
	requests := provider.requests
	provider.mu.Unlock()
	if requests != 1 {
		t.Fatalf("provider requests after checkpoint recovery = %d, want 1", requests)
	}
}

type rejectPauseStore struct{ storage.SessionStore }

func (rejectPauseStore) PauseQueuedTurn(context.Context, storage.TurnPause) error {
	return errors.New("injected pause receipt failure")
}

func TestReconcileModelFailureAfterPauseWriteFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	provider := &faultHostProvider{failAt: 1, streamPartial: true, retryAfter: time.Minute}
	config := runtimeTestConfig(t.TempDir(), t.TempDir(), provider)
	config.Execution.ModelMaxAttempts = 1
	store := storageMemory.NewSessionStore()
	config.SessionStore = rejectPauseStore{store}
	c, err := newTestCore(config)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := c.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	sub, err := c.SubmitTurn(ctx, saved.ID, TurnRequest{Input: mustSettingsTaskInput(t, "check recovery")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.queue.wait(ctx); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.TurnResult(ctx, saved.ID, sub.ExecutionID); err != nil || found {
		t.Fatal("unexpected receipt before restart", err)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
	config.SessionStore = store
	reopened, err := newTestCore(config)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(context.Background())
	rt, err := reopened.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	pending, ok, err := rt.PendingModelRecovery(ctx)
	if err != nil || !ok || pending.Failure.RetryNotBefore.IsZero() {
		t.Fatal("missing checkpoint failure", err)
	}
	got, err := rt.WaitTurn(ctx, sub.ExecutionID)
	if err != nil || got.Status != TaskPaused || got.ModelFailure == nil || got.ModelFailure.Code != pending.Failure.Code || !got.ModelFailure.RetryNotBefore.Equal(pending.Failure.RetryNotBefore) {
		t.Fatal("recovered failure differs from checkpoint", err)
	}
	raw, ok, err := store.TurnResult(ctx, saved.ID, sub.ExecutionID)
	if err != nil || !ok || strings.Contains(string(raw.ModelFailure), "secret request body") {
		t.Fatal("missing or unsafe recovered receipt", err)
	}
}

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/internal/model"
	"github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
)

type dummyRequester struct{}

func (dummyRequester) CreateResponse(context.Context, model.ModelRequest) (*model.ModelResponse, error) {
	return &model.ModelResponse{Status: "completed"}, nil
}

func TestTurnContextLifecycleAndCheckpoints(t *testing.T) {
	store := agentloop.Checkpoints{Store: memory.NewSessionStore()}
	limiter := lune.NewLimiter(2, 0)
	r := &turnContext{checkpointReader: checkpointReader{store}, limiter: limiter}
	r.taskOptions = agentloop.TaskOptions{ExecutionID: "exec-1"}
	r.deferCompletedCleanup = true

	reg, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	agent, err := agentloop.New(dummyRequester{}, reg)
	if err != nil {
		t.Fatal(err)
	}
	r.agent = agent
	r.requester = NewUsageTrackingRequester(dummyRequester{}, "lead", "p", "deepseek", "m")
	r.modelName = "m"
	r.reasoningEffort = "low"

	var savedID string
	r.SetHistorySaver(func(id string, _, _ *model.ResponseInput, key string, _ json.RawMessage) error {
		savedID = id + ":" + key
		return nil
	})
	hist := model.NewResponseInputItems(model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("hi")})

	r.SetSessionState("s1", hist, hist, "ctx-k1")
	if r.ContextKey() != "ctx-k1" {
		t.Fatalf("ContextKey = %q", r.ContextKey())
	}
	if err := r.persistSessionHistory(); err != nil || savedID != "s1:ctx-k1" {
		t.Fatalf("persistSessionHistory = %v, savedID=%q", err, savedID)
	}
	if r.RunID() != r.CheckpointID("s1") {
		t.Fatalf("RunID mismatch: %q vs %q", r.RunID(), r.CheckpointID("s1"))
	}
	if _, ok := r.LastState(); ok {
		t.Fatal("expected no LastState initially")
	}
	if len(r.ConversationState()) == 0 {
		t.Fatal("expected non-empty ConversationState JSON")
	}

	// Seed a waiting checkpoint for PendingHistoryFor / PendingStateFor / waitingForTokenBudget.
	ctx := context.Background()
	runID := r.CheckpointID("s1")
	cp := agentloop.Checkpoint{StepResult: agentloop.StepResult{Wait: agentloop.ExternalWaitContinuation,
		State: agentloop.State{
			RunID:       runID,
			ExecutionID: "exec-1",
			AgentID:     "lead",
			History:     *hist,
			Transcript:  *hist,
			PendingExternalWait: &agentloop.PendingExternalWait{
				WaitID: "c1", CallID: "c1", AgentID: "lead", Tool: "wait_tool", Kind: "custom",
			},
		},
	}}
	if err := store.Create(ctx, cp); err != nil {
		t.Fatal(err)
	}
	if pending, err := r.HasPendingFor("s1", ctx); err != nil || !pending {
		t.Fatalf("HasPendingFor = %v, %v", pending, err)
	}
	if ph, err := r.PendingHistoryFor(ctx, "s1"); err != nil || ph == nil || len(ph.Items) != 1 {
		t.Fatalf("PendingHistoryFor = %#v, %v", ph, err)
	}
	if pw, err := r.PendingExternalWaits(ctx, "s1"); err != nil || len(pw) != 1 || pw[0].ID != "c1" {
		t.Fatalf("PendingExternalWaits = %#v, %v", pw, err)
	}
	if loaded, err := r.CheckpointForSession(ctx, "s1"); err != nil || loaded.State.RunID != runID {
		t.Fatalf("CheckpointForSession = %#v, %v", loaded, err)
	}
	if waiting, err := r.waitingForTokenBudget(ctx); err != nil || waiting {
		t.Fatalf("waitingForTokenBudget = %v, %v", waiting, err)
	}
	if err := r.DeleteCompletedRunForSession(context.Background(), "s1"); err != nil {
		t.Fatalf("DeleteCompletedRunForSession: %v", err)
	}
	if err := r.DeleteCompletedRunForSession(context.Background(), "s1"); err != nil {
		t.Fatalf("DeleteCompletedRunForSession idempotent: %v", err)
	}
}

func TestErrorsAndServerCompactionHelpers(t *testing.T) {
	paused := &TaskPausedError{BudgetReason: BudgetMaxSteps}
	if paused.Error() == "" || !errors.Is(paused, ErrTaskPaused) {
		t.Fatalf("unexpected TaskPausedError: %v", paused)
	}
	rec := &ToolRecoveryRequiredError{InvocationID: "inv-9"}
	if rec.Error() == "" {
		t.Fatal("expected non-empty ToolRecoveryRequiredError")
	}

	req := model.ModelRequest{
		Input: model.NewResponseInputItems(
			model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("turn 1")},
			model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("turn 2")},
		),
	}
	if _, _, err := serverCompactionResult(req, nil); err == nil {
		t.Fatal("expected error for nil response")
	}
	if _, _, err := serverCompactionResult(req, &model.ModelResponse{Status: "failed"}); err == nil {
		t.Fatal("expected error for failed status")
	}
	if _, _, err := serverCompactionResult(req, &model.ModelResponse{Status: "completed"}); err == nil {
		t.Fatal("expected error when no compaction state item")
	}
	compResp := &model.ModelResponse{
		Status: "completed",
		Output: []model.ResponseOutputItem{
			model.OutputCompaction{ID: "cmp-1", EncryptedContent: "enc"},
		},
	}
	res, items, err := serverCompactionResult(req, compResp)
	if err != nil || !res.Compacted || len(items) != 1 || res.Turns != 2 {
		t.Fatalf("unexpected serverCompactionResult: %#v, items=%d, err=%v", res, len(items), err)
	}
	if userTurnCount(nil) != 0 {
		t.Fatal("expected 0 turns for nil input")
	}
}

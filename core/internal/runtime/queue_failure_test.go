package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	publicmodel "github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/storage"
	storageMemory "github.com/afterlune/lune/core/storage/memory"
)

type failingCommitStore struct {
	storage.SessionStore
	failComplete atomic.Bool
	failErr      error
}

func (f *failingCommitStore) CompleteQueuedTurn(ctx context.Context, sessionID, queueID, executionID, status string, response, history, modelContext json.RawMessage, contextKey string, event, agentContext json.RawMessage) (int64, error) {
	if f.failComplete.Load() {
		return 0, f.failErr
	}
	return f.SessionStore.CompleteQueuedTurn(ctx, sessionID, queueID, executionID, status, response, history, modelContext, contextKey, event, agentContext)
}

func TestFailedOutcomeCommitStopsDrainUntilSessionReopens(t *testing.T) {
	base := storageMemory.NewSessionStore()
	fs := &failingCommitStore{SessionStore: base, failErr: errors.New("storage failure")}
	fs.failComplete.Store(true)

	p := &goalProvider{respond: func(context.Context, int, publicmodel.ModelRequest) (*publicmodel.ModelResponse, error) {
		return hostTextResponse("committed after storage recovers"), nil
	}}
	workspace, stateDir := t.TempDir(), t.TempDir()
	cfg := runtimeTestConfig(workspace, stateDir, p)
	cfg.SessionStore = fs
	cfg.GraphStore = storageMemory.NewGraphStore()
	client, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())

	saved, err := client.CreateSession(t.Context(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := client.OpenSessionRuntime(t.Context(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())

	input, _ := NewTaskInput("execute only once")
	sub, err := rt.SubmitTurn(t.Context(), TurnRequest{Input: input}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, waitErr := rt.WaitTurn(ctx, sub.ExecutionID)
	if waitErr == nil || !strings.Contains(waitErr.Error(), "storage failure") {
		t.Fatalf("expected storage failure, got %v", waitErr)
	}

	fs.failComplete.Store(false)
	reopened, err := client.OpenSessionRuntime(t.Context(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(context.Background())
	client.scheduleQueueDrain(saved.ID)
	res, err := reopened.WaitTurn(t.Context(), sub.ExecutionID)
	if err != nil || res.Status != TaskCompleted {
		t.Fatalf("WaitTurn after recovery = %+v, %v", res, err)
	}
}

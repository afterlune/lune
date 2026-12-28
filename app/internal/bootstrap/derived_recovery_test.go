package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/extensions/workflow/plan"
	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
)

type exitAfterDerivedTurn struct {
	storage.SessionStore
	loseReply bool
}

func (s exitAfterDerivedTurn) EnqueueDerivedTurn(ctx context.Context, q storage.QueuedTurn, event json.RawMessage, id string, digest []byte, encode func(storage.QueuedTurn) ([]byte, error), source storage.TurnSource) (storage.QueuedTurn, int64, []byte, bool, error) {
	queued, cursor, result, duplicate, err := s.SessionStore.EnqueueDerivedTurn(ctx, q, event, id, digest, encode, source)
	if err == nil && !duplicate {
		if s.loseReply {
			return storage.QueuedTurn{}, 0, nil, false, errors.New("lost acknowledgement")
		}
		os.Exit(committedExitCode)
	}
	return queued, cursor, result, duplicate, err
}

func TestDerivedTurnCrashBeforeDispatch(t *testing.T) {
	const key = "LUNE_TEST_DERIVED_CRASH_DIR"
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir := os.Getenv(key)
	child := dir != ""
	if !child {
		dir = t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "workspace"), 0700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDerivedTurnCrashBeforeDispatch$")
		cmd.Env = append(os.Environ(), key+"="+dir)
		output, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != committedExitCode {
			t.Fatalf("unexpected exit: %v %s", err, output)
		}
	}
	db, err := sqlite.Open(ctx, filepath.Join(dir, "state"), sqlite.Options{Exclusive: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var store storage.SessionStore = db.Session()
	p := &planRuntimeProvider{responses: []*model.ModelResponse{completedText("done")}}
	if child {
		store = exitAfterDerivedTurn{SessionStore: store}
		p.responses = []*model.ModelResponse{completedText("<proposed_plan>Inspect files.</proposed_plan>")}
	}
	rt := newPlanCodingRuntime(t, filepath.Join(dir, "workspace"), db.StateDir(), p, store)
	defer rt.Shutdown(context.Background())
	opts := plan.ImplementationOptions{SubmissionID: "action", Mode: plan.ImplementNewContext, PermissionLimit: core.PermissionReadOnly}
	idsFile := filepath.Join(dir, "source")
	if child {
		source := mustCreatePlanSession(t, rt)
		input, _ := core.NewTaskInput("plan")
		turn, err := rt.RunTask(ctx, core.TaskRequest{SessionID: source, Input: input, Extensions: plan.TurnExtensions(true)})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal([2]string{source, turn.ExecutionID})
		if err := os.WriteFile(idsFile, raw, 0600); err != nil {
			t.Fatal(err)
		}
		_, err = rt.ImplementPlan(ctx, source, turn.ExecutionID, opts)
		t.Fatal("expected exit after commit", err)
	}
	raw, err := os.ReadFile(idsFile)
	if err != nil {
		t.Fatal(err)
	}
	var ids [2]string
	if err := json.Unmarshal(raw, &ids); err != nil {
		t.Fatal(err)
	}
	rows, err := rt.ListSessionTaskSnapshots(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	var target, execID string
	for _, row := range rows {
		if row.Status == core.TaskQueued {
			target, execID = row.SessionID, row.ExecutionID
		}
	}
	if target == "" || target == ids[0] {
		t.Fatal("missing child queue")
	}
	// Recovery and retry may arrive in either order.
	sr, err := rt.OpenSessionRuntime(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer sr.Close(context.Background())
	if err := rt.SetSessionTitle(ctx, ids[0], "renamed after commit"); err != nil {
		t.Fatal(err)
	}
	opts.PermissionLimit = core.PermissionFullAccess
	got, err := rt.ImplementPlan(ctx, ids[0], ids[1], opts)
	if err != nil || got.SessionID != target || got.Submission.ExecutionID != execID || got.Submission.PermissionMode != core.PermissionReadOnly {
		t.Fatal(got, err)
	}
	res, err := sr.WaitTurn(ctx, execID)
	if err != nil || res.Status != core.TaskCompleted || len(p.snapshotRequests()) != 1 {
		t.Fatal(res.Status, err)
	}
	if sessions, err := rt.ListSessionTaskSnapshots(ctx); err != nil || len(sessions) != 2 {
		t.Fatal("retry created another session", err)
	}
}

func TestDerivedTurnLostAcknowledgement(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p := &planRuntimeProvider{responses: []*model.ModelResponse{completedText("<proposed_plan>Inspect files.</proposed_plan>"), completedText("done")}}
	rt := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), p, exitAfterDerivedTurn{SessionStore: memory.NewSessionStore(), loseReply: true})
	defer rt.Shutdown(context.Background())
	source := mustCreatePlanSession(t, rt)
	input, _ := core.NewTaskInput("plan")
	turn, err := rt.RunTask(ctx, core.TaskRequest{SessionID: source, Input: input, Extensions: plan.TurnExtensions(true)})
	if err != nil {
		t.Fatal(err)
	}
	opts := plan.ImplementationOptions{SubmissionID: "apply", Mode: plan.ImplementNewContext}
	first, err := rt.ImplementPlan(ctx, source, turn.ExecutionID, opts)
	if err != nil {
		t.Fatal(err)
	}
	// No client reopens the target to kick the worker after the lost ack.
	for len(p.snapshotRequests()) < 2 {
		select {
		case <-ctx.Done():
			t.Fatal("admitted task was stranded")
		case <-time.After(5 * time.Millisecond):
		}
	}
	second, err := rt.ImplementPlan(ctx, source, turn.ExecutionID, opts)
	if err != nil || first != second || first.SessionID == "" {
		t.Fatal(first, second, err)
	}
	if len(p.snapshotRequests()) != 2 {
		t.Fatal("request replayed")
	}
}

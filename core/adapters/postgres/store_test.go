package postgres

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/storage"
	publictool "github.com/afterlune/lune/core/tool"
	graph "github.com/afterlune/luneGraph"
	"github.com/afterlune/luneGraph/checkpoint"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSessionIDFromRunID(t *testing.T) {
	if got := sessionIDFromRunID("lune-session-abc123"); got != "abc123" {
		t.Fatalf("sessionIDFromRunID = %q, want abc123", got)
	}
	if got := sessionIDFromRunID("run-plain"); got != "run-plain" {
		t.Fatalf("sessionIDFromRunID plain = %q, want run-plain", got)
	}
}

func TestExtractSessionMeta(t *testing.T) {
	title, archived := extractSessionMeta(json.RawMessage(`{"title":"Sprint 1","archived":true}`))
	if title != "Sprint 1" || !archived {
		t.Fatalf("extractSessionMeta = (%q, %t), want (%q, true)", title, archived, "Sprint 1")
	}
	title, archived = extractSessionMeta(json.RawMessage(`not-json`))
	if title != "" || archived {
		t.Fatalf("invalid JSON extractSessionMeta = (%q, %t), want empty", title, archived)
	}
}

func TestSetJSONFields(t *testing.T) {
	next, err := setJSONFields([]byte(`{"title":"old","history":[1]}`), map[string]json.RawMessage{
		"title":         json.RawMessage(`"new"`),
		"model_context": nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(next, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["title"] != "new" {
		t.Fatalf("title = %v, want new", decoded["title"])
	}
	if _, exists := decoded["model_context"]; !exists || decoded["model_context"] != nil {
		t.Fatalf("expected explicit null model_context, got %#v", decoded["model_context"])
	}
}

func requireTestPostgresDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("LUNE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("LUNE_TEST_POSTGRES_DSN not set")
	}
	return dsn
}

func createIsolatedSchemaPool(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect admin postgres: %v", err)
	}
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		adminPool.Close()
		t.Fatal(err)
	}
	schema := "lune_test_" + hex.EncodeToString(buf[:])
	if _, err := adminPool.Exec(ctx, fmt.Sprintf(`CREATE SCHEMA %s`, schema)); err != nil {
		adminPool.Close()
		t.Fatalf("create isolated schema %s: %v", schema, err)
	}

	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		_, _ = adminPool.Exec(ctx, fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schema))
		adminPool.Close()
		t.Fatalf("parse postgres DSN: %v", err)
	}
	if poolCfg.ConnConfig.RuntimeParams == nil {
		poolCfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	poolCfg.ConnConfig.RuntimeParams["search_path"] = schema

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		_, _ = adminPool.Exec(ctx, fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schema))
		adminPool.Close()
		t.Fatalf("open schema pool: %v", err)
	}

	t.Cleanup(func() {
		pool.Close()
		dropCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = adminPool.Exec(dropCtx, fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schema))
		adminPool.Close()
	})
	return pool
}

func openTestStore(t *testing.T, pool *pgxpool.Pool, workerID string, ttl time.Duration) *Store {
	t.Helper()
	store, err := Open(context.Background(), Config{
		Pool:     pool,
		WorkerID: workerID,
		LeaseTTL: ttl,
	})
	if err != nil {
		t.Fatalf("Open postgres Store (%s): %v", workerID, err)
	}
	return store
}

func TestPostgresSessionStoreContract(t *testing.T) {
	dsn := requireTestPostgresDSN(t)
	pool := createIsolatedSchemaPool(t, dsn)
	s := openTestStore(t, pool, "worker-contract", 5*time.Second)
	ctx := context.Background()

	snap := storage.Snapshot{
		ID:        "sess-1",
		Workspace: "/ws/test",
		UpdatedAt: time.Now(),
		Data:      json.RawMessage(`{"title":"Initial","archived":false,"history":[]}`),
	}
	if err := s.Create(ctx, snap); err != nil {
		t.Fatalf("Create: %v", err)
	}
	lease, err := s.AcquireSession(ctx, "sess-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Release(context.Background()) })
	ctx = storage.WithLeaseEpoch(ctx, lease.Epoch())
	got, err := s.Get(ctx, "sess-1", "/ws/test")
	if err != nil || got.ID != "sess-1" {
		t.Fatalf("Get = (%#v, %v)", got, err)
	}
	ok, err := s.ReplaceDataIfUnchanged(ctx, "sess-1", "/ws/test", got.Data, json.RawMessage(`{"title":"Replaced","archived":false,"history":[{"id":"m1"}]}`))
	if err != nil || !ok {
		t.Fatalf("ReplaceDataIfUnchanged = (%t, %v)", ok, err)
	}
	if err := s.UpdateTitle(ctx, "sess-1", "/ws/test", "Renamed"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetArchived(ctx, "sess-1", "/ws/test", true); err != nil {
		t.Fatal(err)
	}
	idx, err := s.ListIndex(ctx, "/ws/test", false)
	if err != nil || len(idx) != 0 {
		t.Fatalf("ListIndex unarchived = (%#v, %v), want empty", idx, err)
	}
	idx, err = s.ListIndex(ctx, "/ws/test", true)
	if err != nil || len(idx) != 1 || idx[0].Title != "Renamed" || !idx[0].Archived {
		t.Fatalf("ListIndex archived = (%#v, %v)", idx, err)
	}

	// Field groups & goals.
	if err := s.UpdateSettings(ctx, "sess-1", "/ws/test", json.RawMessage(`{"model":"gpt"}`)); err != nil {
		t.Fatal(err)
	}
	goal, changed, err := s.ModifyGoal(ctx, "sess-1", "", func(*storage.Goal) (*storage.Goal, error) {
		return &storage.Goal{
			ID:        "g1",
			Revision:  1,
			Objective: "Ship phase 3",
			Status:    storage.GoalActive,
		}, nil
	}, func(g *storage.Goal) json.RawMessage {
		return json.RawMessage(`{"kind":"goal_updated"}`)
	})
	if err != nil || !changed || goal == nil || goal.ID != "g1" {
		t.Fatalf("ModifyGoal = (%#v, %t, %v)", goal, changed, err)
	}
	loadedGoal, err := s.Goal(ctx, "sess-1")
	if err != nil || loadedGoal == nil || loadedGoal.Objective != "Ship phase 3" {
		t.Fatalf("Goal = (%#v, %v)", loadedGoal, err)
	}

	// Resume inputs + drafts.
	ri := storage.GraphResumeInput{
		RunID:        "lune-session-sess-1",
		InvocationID: "inv-1",
		CallID:       "call-1",
		Payload:      []byte(`{"approved":true}`),
	}
	inserted, err := s.PutGraphResumeInput(ctx, "sess-1", ri)
	if err != nil || !inserted {
		t.Fatalf("PutGraphResumeInput = (%t, %v)", inserted, err)
	}
	if _, err := s.PutGraphResumeInput(ctx, "sess-1", storage.GraphResumeInput{
		RunID:        ri.RunID,
		InvocationID: ri.InvocationID,
		CallID:       ri.CallID,
		Payload:      []byte(`{"approved":false}`),
	}); err == nil {
		t.Fatal("expected conflicting resume payload error")
	}
	if err := s.SaveUserQuestionDraft(ctx, "sess-1", ri.RunID, ri.InvocationID, ri.CallID, []byte(`{"draft":1}`)); err != nil {
		t.Fatal(err)
	}
	if draft, err := s.UserQuestionDraft(ctx, "sess-1", ri.RunID, ri.InvocationID, ri.CallID); err != nil || string(draft) != `{"draft":1}` {
		t.Fatalf("UserQuestionDraft = (%q, %v)", draft, err)
	}
	if err := s.MarkGraphResumeInputConsumed(ctx, "sess-1", ri); err != nil {
		t.Fatal(err)
	}
	if has, err := s.HasGraphResumeInput(ctx, "sess-1", ri.RunID, ri.InvocationID, ri.CallID); err != nil || !has {
		t.Fatalf("HasGraphResumeInput after consume = (%t, %v)", has, err)
	}

	// Tool invocations + idempotency.
	inv := storage.ToolInvocation{
		RunID:        "run-1",
		InvocationID: "inv-t1",
		SessionID:    "sess-1",
		ExecutionID:  "exec-1",
		AgentID:      "lead",
		CallID:       "c1",
		Name:         "echo",
		Arguments:    json.RawMessage(`{"x":1}`),
	}
	storedInv, createdInv, err := s.StartToolInvocation(ctx, inv)
	if err != nil || !createdInv || storedInv.Status != storage.ToolInvocationRunning {
		t.Fatalf("StartToolInvocation = (%#v, %t, %v)", storedInv, createdInv, err)
	}
	if err := s.MarkToolInvocationUnknown(ctx, "run-1", "inv-t1"); err != nil {
		t.Fatal(err)
	}
	if err := s.ResolveToolInvocation(ctx, "sess-1", "run-1", "inv-t1", storage.ToolInvocationRetry, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimToolInvocationRetry(ctx, "run-1", "inv-t1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveToolInvocationOutput(ctx, "run-1", "inv-t1", storage.ToolInvocationCompleted, json.RawMessage(`{"out":"ok"}`)); err != nil {
		t.Fatal(err)
	}

	// Execution token budgets.
	if err := s.SetExecutionTokenBudget(ctx, "sess-1", "exec-1", 100); err != nil {
		t.Fatal(err)
	}
	res, fits, err := s.ReserveExecutionTokens(ctx, "exec-1", 30, 40)
	if err != nil || !fits || res.OutputLimit != 40 {
		t.Fatalf("ReserveExecutionTokens = (%#v, %t, %v)", res, fits, err)
	}
	if err := s.SettleExecutionTokens(ctx, "exec-1", res.ID, 55); err != nil {
		t.Fatal(err)
	}

	// Queue lifecycle + idempotent enqueue.
	digest := sha256.Sum256([]byte("req-1"))
	qt, _, rawSub, replayed, err := s.EnqueueTurnIdempotent(ctx, storage.QueuedTurn{
		SessionID:   "sess-1",
		QueueID:     "q1",
		ExecutionID: "exec-1",
		Request:     json.RawMessage(`{"prompt":"hi"}`),
	}, json.RawMessage(`{"kind":"task_queued"}`), "sub-1", digest[:], func(q storage.QueuedTurn) ([]byte, error) {
		return json.Marshal(q)
	})
	if err != nil || replayed || len(rawSub) == 0 || qt.Position != 1 {
		t.Fatalf("EnqueueTurnIdempotent = (%#v, %d, %t, %v)", qt, len(rawSub), replayed, err)
	}
	_, _, _, replayed2, err := s.EnqueueTurnIdempotent(ctx, storage.QueuedTurn{
		SessionID:   "sess-1",
		QueueID:     "q2",
		ExecutionID: "exec-2",
		Request:     json.RawMessage(`{"prompt":"hi"}`),
	}, json.RawMessage(`{"kind":"task_queued"}`), "sub-1", digest[:], func(q storage.QueuedTurn) ([]byte, error) {
		return json.Marshal(q)
	})
	if err != nil || !replayed2 {
		t.Fatalf("replay EnqueueTurnIdempotent = (%t, %v)", replayed2, err)
	}

	claimed, okClaim, err := s.ClaimNextQueuedTurn(ctx, "sess-1")
	if err != nil || !okClaim || claimed.QueueID != "q1" {
		t.Fatalf("ClaimNextQueuedTurn = (%#v, %t, %v)", claimed, okClaim, err)
	}
	if _, err := s.CompleteQueuedTurn(ctx, "sess-1", "q1", "exec-1", "completed", json.RawMessage(`{"ok":true}`), json.RawMessage(`[{"role":"user"}]`), nil, "", json.RawMessage(`{"kind":"task_finished"}`), nil); err != nil {
		t.Fatalf("CompleteQueuedTurn: %v", err)
	}
	turnRes, foundRes, err := s.TurnResult(ctx, "sess-1", "exec-1")
	if err != nil || !foundRes || turnRes.Status != "completed" {
		t.Fatalf("TurnResult = (%#v, %t, %v)", turnRes, foundRes, err)
	}

	latestCursor, err := s.LatestRuntimeEventCursor(ctx, "sess-1")
	if err != nil || latestCursor <= 0 {
		t.Fatalf("LatestRuntimeEventCursor = (%d, %v)", latestCursor, err)
	}

	deleted, err := s.Delete(ctx, "sess-1", "/ws/test")
	if err != nil || !deleted {
		t.Fatalf("Delete = (%t, %v)", deleted, err)
	}
	if _, err := s.Get(ctx, "sess-1", "/ws/test"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Get after delete = %v, want ErrNotFound", err)
	}
}

func TestPostgresGraphStoreContract(t *testing.T) {
	dsn := requireTestPostgresDSN(t)
	pool := createIsolatedSchemaPool(t, dsn)
	store := openTestStore(t, pool, "worker-graph", 5*time.Second)
	gs := store.GraphStore()
	ctx := context.Background()
	lease, err := store.AcquireSession(ctx, "run-graph-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Release(context.Background()) })
	ctx = storage.WithLeaseEpoch(ctx, lease.Epoch())
	wakeAt := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

	cp := graph.Checkpoint[json.RawMessage]{
		FormatVersion: graph.CheckpointFormatVersion,
		RunID:         "run-graph-1",
		DefinitionID:  "agent-def",
		Revision:      1,
		Invocations: []graph.Invocation[json.RawMessage]{
			{
				ID:      "inv-1",
				CallID:  "c1",
				Node:    "model",
				Status:  graph.InvocationReady,
				State:   json.RawMessage(`{"step":1}`),
				Attempt: 2,
				WakeAt:  wakeAt,
			},
		},
		Groups: []graph.ActivationGroup{
			{ID: "grp-1", CallID: "join-call", Attempt: 3, WakeAt: wakeAt},
		},
	}
	if err := gs.Create(ctx, cp); err != nil {
		t.Fatalf("Graph Create: %v", err)
	}
	if err := gs.Create(ctx, cp); !errors.Is(err, graph.ErrConflict) {
		t.Fatalf("duplicate Graph Create = %v, want ErrConflict", err)
	}

	loaded, err := gs.Load(ctx, "run-graph-1")
	if err != nil || loaded.Revision != 1 || len(loaded.Invocations) != 1 || len(loaded.Groups) != 1 || loaded.Invocations[0].Attempt != 2 || !loaded.Invocations[0].WakeAt.Equal(wakeAt) || loaded.Groups[0].CallID != "join-call" || loaded.Groups[0].Attempt != 3 || !loaded.Groups[0].WakeAt.Equal(wakeAt) {
		t.Fatalf("Graph Load = (%#v, %v)", loaded, err)
	}

	finalState := json.RawMessage(`{"done":true}`)
	err = gs.Commit(ctx, 1, graph.Change[json.RawMessage]{
		Header: graph.Header{
			FormatVersion: graph.CheckpointFormatVersion,
			RunID:         "run-graph-1",
			DefinitionID:  "agent-def",
			Revision:      2,
			Completed:     true,
		},
		Final: &finalState,
	})
	if err != nil {
		t.Fatalf("Graph Commit: %v", err)
	}
	if err := gs.Commit(ctx, 1, graph.Change[json.RawMessage]{
		Header: graph.Header{
			FormatVersion: graph.CheckpointFormatVersion,
			RunID:         "run-graph-1",
			DefinitionID:  "agent-def",
			Revision:      2,
		},
	}); !errors.Is(err, graph.ErrConflict) {
		t.Fatalf("stale Graph Commit = %v, want ErrConflict", err)
	}

	hdr, err := gs.LoadHeader(ctx, "run-graph-1")
	if err != nil || !hdr.Completed || hdr.Revision != 2 {
		t.Fatalf("LoadHeader = (%#v, %v)", hdr, err)
	}
	if err := gs.Delete(ctx, "run-graph-1"); err != nil {
		t.Fatalf("Graph Delete: %v", err)
	}
	if _, err := gs.Load(ctx, "run-graph-1"); !errors.Is(err, checkpoint.ErrNotFound) {
		t.Fatalf("Load after Delete = %v, want ErrNotFound", err)
	}
}

func TestPostgresLeaseGuardAndDBFencing(t *testing.T) {
	dsn := requireTestPostgresDSN(t)
	pool := createIsolatedSchemaPool(t, dsn)
	ctx := context.Background()

	storeA := openTestStore(t, pool, "worker-A", 200*time.Millisecond)
	storeB := openTestStore(t, pool, "worker-B", 2*time.Second)

	leaseA, err := storeA.AcquireSession(ctx, "sess-fence")
	if err != nil {
		t.Fatalf("AcquireSession workerA: %v", err)
	}
	if leaseA.Epoch() != 1 {
		t.Fatalf("leaseA epoch = %d, want 1", leaseA.Epoch())
	}

	// Alive lease blocks competing worker.
	if _, err := storeB.AcquireSession(ctx, "sess-fence"); !errors.Is(err, storage.ErrSessionInUse) {
		t.Fatalf("competing AcquireSession = %v, want ErrSessionInUse", err)
	}

	// Keep alive longer than 200ms TTL via background renewal.
	time.Sleep(320 * time.Millisecond)
	select {
	case <-leaseA.Lost():
		t.Fatal("leaseA should still be alive thanks to renewal loop")
	default:
	}

	// Prepare session + queued turn + tool invocation + graph checkpoint under epoch 1.
	epoch1Ctx := storage.WithLeaseEpoch(ctx, leaseA.Epoch())
	if err := storeA.Create(ctx, storage.Snapshot{
		ID:        "sess-fence",
		Workspace: "/ws/fence",
		Data:      json.RawMessage(`{"history":[]}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := storeA.EnqueueTurn(ctx, storage.QueuedTurn{
		SessionID:   "sess-fence",
		QueueID:     "q-fence",
		ExecutionID: "exec-fence",
		Request:     json.RawMessage(`{"prompt":"hi"}`),
	}, json.RawMessage(`{"kind":"task_queued"}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := storeA.StartToolInvocation(epoch1Ctx, storage.ToolInvocation{
		RunID:        "lune-session-sess-fence",
		InvocationID: "inv-fence",
		SessionID:    "sess-fence",
		ExecutionID:  "exec-fence",
		AgentID:      "lead",
		CallID:       "c1",
		Name:         "host_echo",
		Arguments:    json.RawMessage(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := storeA.GraphStore().Create(epoch1Ctx, graph.Checkpoint[json.RawMessage]{
		FormatVersion: graph.CheckpointFormatVersion,
		RunID:         "lune-session-sess-fence",
		DefinitionID:  "def-1",
		Revision:      1,
	}); err != nil {
		t.Fatal(err)
	}

	// Revoke Worker A lease -> Lost() fires, Worker B takes over with epoch 2.
	if err := storeA.RevokeLease(ctx, "sess-fence"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-leaseA.Lost():
	case <-time.After(3 * time.Second):
		t.Fatal("leaseA Lost() did not close after RevokeLease")
	}
	_ = leaseA.Release(ctx)

	leaseB, err := storeB.AcquireSession(ctx, "sess-fence")
	if err != nil {
		t.Fatalf("AcquireSession workerB after revoke: %v", err)
	}
	defer leaseB.Release(ctx)
	if leaseB.Epoch() != 2 {
		t.Fatalf("leaseB epoch = %d, want 2", leaseB.Epoch())
	}

	// Stale epoch 1 writes must ALL be rejected at DB level with storage.ErrLeaseLost.
	if _, err := storeA.AppendRuntimeEvent(epoch1Ctx, "sess-fence", json.RawMessage(`{"kind":"stale"}`)); !errors.Is(err, storage.ErrLeaseLost) {
		t.Fatalf("stale AppendRuntimeEvent = %v, want ErrLeaseLost", err)
	}
	if _, err := storeA.PauseQueuedTurnWithReason(epoch1Ctx, "sess-fence", "q-fence", "exec-fence", "paused", "", json.RawMessage(`{"kind":"paused"}`), nil); !errors.Is(err, storage.ErrLeaseLost) {
		t.Fatalf("stale PauseQueuedTurnWithReason = %v, want ErrLeaseLost", err)
	}
	if _, err := storeA.CompleteQueuedTurn(epoch1Ctx, "sess-fence", "q-fence", "exec-fence", "completed", json.RawMessage(`{}`), json.RawMessage(`[]`), nil, "", json.RawMessage(`{"kind":"done"}`), nil); !errors.Is(err, storage.ErrLeaseLost) {
		t.Fatalf("stale CompleteQueuedTurn = %v, want ErrLeaseLost", err)
	}
	if err := storeA.SaveToolInvocationOutput(epoch1Ctx, "lune-session-sess-fence", "inv-fence", storage.ToolInvocationCompleted, json.RawMessage(`{"ok":1}`)); !errors.Is(err, storage.ErrLeaseLost) {
		t.Fatalf("stale SaveToolInvocationOutput = %v, want ErrLeaseLost", err)
	}
	if err := storeA.GraphStore().Commit(epoch1Ctx, 1, graph.Change[json.RawMessage]{
		Header: graph.Header{
			FormatVersion: graph.CheckpointFormatVersion,
			RunID:         "lune-session-sess-fence",
			DefinitionID:  "def-1",
			Revision:      2,
		},
	}); !errors.Is(err, storage.ErrLeaseLost) {
		t.Fatalf("stale GraphStore.Commit = %v, want ErrLeaseLost", err)
	}

	// Epoch 2 writes succeed cleanly.
	epoch2Ctx := storage.WithLeaseEpoch(ctx, leaseB.Epoch())
	if _, err := storeB.AppendRuntimeEvent(epoch2Ctx, "sess-fence", json.RawMessage(`{"kind":"fresh"}`)); err != nil {
		t.Fatalf("epoch2 AppendRuntimeEvent = %v", err)
	}
	if err := storeB.GraphStore().Commit(epoch2Ctx, 1, graph.Change[json.RawMessage]{
		Header: graph.Header{
			FormatVersion: graph.CheckpointFormatVersion,
			RunID:         "lune-session-sess-fence",
			DefinitionID:  "def-1",
			Revision:      2,
		},
	}); err != nil {
		t.Fatalf("epoch2 GraphStore.Commit = %v", err)
	}
}

type pgHostEchoTool struct {
	calls atomic.Int32
}

func (*pgHostEchoTool) Definition() publictool.Definition {
	return publictool.Definition{
		Name:        "host_echo",
		Description: "Host echo tool for integration testing",
		Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
	}
}

func (t *pgHostEchoTool) Run(context.Context, json.RawMessage) publictool.Result {
	n := t.calls.Add(1)
	return publictool.Result{Output: fmt.Sprintf("pg-echo-%d", n)}
}

func (t *pgHostEchoTool) registration() publictool.Registration {
	return publictool.Registration{
		Tool: t,
		Metadata: publictool.Metadata{
			Category:        publictool.Category{Name: "host", Description: "Host test tools"},
			PermissionClass: publictool.PermissionNetwork,
		},
	}
}

type pgApprovalTakeoverProvider struct {
	mu    sync.Mutex
	calls int
}

func (*pgApprovalTakeoverProvider) Name() string { return "host" }

func (p *pgApprovalTakeoverProvider) CreateResponse(ctx context.Context, req model.ModelRequest, prof model.ModelProfile) (*model.ModelResponse, error) {
	return p.StreamResponse(ctx, req, prof, nil)
}

func (p *pgApprovalTakeoverProvider) StreamResponse(_ context.Context, _ model.ModelRequest, _ model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()

	if call == 1 {
		resp := &model.ModelResponse{
			ID:     "pg-call-1",
			Status: "completed",
			Output: []model.ResponseOutputItem{
				model.OutputFunctionCall{
					CallID:    "pg-fc-1",
					Name:      "host_echo",
					Arguments: `{}`,
				},
			},
		}
		if emit != nil {
			_ = emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: resp})
		}
		return resp, nil
	}
	resp := &model.ModelResponse{
		ID:     "pg-call-2",
		Status: "completed",
		Output: []model.ResponseOutputItem{
			model.OutputMessage{
				Role:    model.RoleAssistant,
				Content: []model.OutputContentPart{model.OutputText{Text: "done after postgres takeover"}},
			},
		},
	}
	if emit != nil {
		_ = emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: resp})
	}
	return resp, nil
}

type pgBlockingProvider struct {
	started  chan struct{}
	canceled chan struct{}
	once     sync.Once
}

func (*pgBlockingProvider) Name() string { return "host" }

func (p *pgBlockingProvider) CreateResponse(ctx context.Context, _ model.ModelRequest, _ model.ModelProfile) (*model.ModelResponse, error) {
	p.once.Do(func() { close(p.started) })
	<-ctx.Done()
	select {
	case <-p.canceled:
	default:
		close(p.canceled)
	}
	return nil, ctx.Err()
}

func (p *pgBlockingProvider) StreamResponse(ctx context.Context, req model.ModelRequest, prof model.ModelProfile, _ func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	return p.CreateResponse(ctx, req, prof)
}

func newPGCore(t *testing.T, workspace string, store *Store, provider model.Provider, tools ...publictool.Registration) *core.Core {
	t.Helper()
	c, err := core.New(core.Config{
		Workspace:    workspace,
		StateDir:     t.TempDir(),
		Memory:       core.MemoryConfig{Disabled: true},
		SessionStore: store,
		GraphStore:   store.GraphStore(),
		LeaseGuard:   store,
		ModelConfig: &model.Config{
			Providers:      map[string]model.ProviderConfig{"host": {Protocol: "responses"}},
			Profiles:       map[string]model.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
			DefaultProfile: "host",
		},
		ModelProviders: map[string]model.Provider{"host": provider},
		Tools:          tools,
	})
	if err != nil {
		t.Fatalf("core.New postgres: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func waitLeaseReleased(t *testing.T, pool *pgxpool.Pool, sessionID string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var owner string
		err := pool.QueryRow(context.Background(), `SELECT owner_id FROM session_leases WHERE session_id = $1`, sessionID).Scan(&owner)
		if err == nil && owner == "" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for postgres session lease release on %s", sessionID)
}

func waitApproval(t *testing.T, rt *core.SessionRuntime, events <-chan core.Event) core.ApprovalRequest {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		pending, err := rt.PendingRequests(context.Background())
		if err == nil {
			for _, req := range pending {
				if req.Kind == core.PendingApproval && req.Approval != nil {
					return *req.Approval
				}
			}
		}
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("event channel closed before approval request")
			}
			if ev.Kind == core.EventApprovalRequired && ev.Approval != nil {
				return *ev.Approval
			}
		case <-deadline:
			t.Fatal("timed out waiting for EventApprovalRequired")
		case <-time.After(15 * time.Millisecond):
		}
	}
}

func TestPostgresCrossInstanceCoreTakeover(t *testing.T) {
	dsn := requireTestPostgresDSN(t)

	t.Run("approval_pause_and_takeover", func(t *testing.T) {
		pool := createIsolatedSchemaPool(t, dsn)
		storeA := openTestStore(t, pool, "worker-A", 5*time.Second)
		storeB := openTestStore(t, pool, "worker-B", 5*time.Second)

		workspace := t.TempDir()
		echoTool := &pgHostEchoTool{}
		provider := &pgApprovalTakeoverProvider{}

		coreA := newPGCore(t, workspace, storeA, provider, echoTool.registration())
		coreB := newPGCore(t, workspace, storeB, provider, echoTool.registration())

		ctx := context.Background()
		saved, err := coreA.CreateSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		rtA, err := coreA.OpenSessionRuntime(ctx, saved.ID)
		if err != nil {
			t.Fatal(err)
		}
		eventsA, err := rtA.SubscribeEvents(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		input, err := core.NewTaskInput("run host tool after postgres approval takeover")
		if err != nil {
			t.Fatal(err)
		}
		sub, err := rtA.SubmitTurn(ctx, core.TurnRequest{
			Input:          input,
			PermissionMode: core.PermissionWorkspace,
		}, core.StartIfIdle)
		if err != nil {
			t.Fatal(err)
		}
		approval := waitApproval(t, rtA, eventsA)
		if err := rtA.Close(ctx); err != nil {
			t.Fatal(err)
		}
		waitLeaseReleased(t, pool, saved.ID, 3*time.Second)

		rtB, err := coreB.OpenSessionRuntime(ctx, saved.ID)
		if err != nil {
			t.Fatalf("coreB.OpenSessionRuntime: %v", err)
		}
		defer rtB.Close(context.Background())

		pendingB, err := rtB.PendingRequests(ctx)
		if err != nil || len(pendingB) != 1 || pendingB[0].Approval == nil || pendingB[0].Approval.ID != approval.ID {
			t.Fatalf("Core B pending = (%#v, %v), want approval %s", pendingB, err, approval.ID)
		}
		if err := rtB.ResolveApprovalDecision(ctx, approval.ID, publictool.ApprovalAllowOnce); err != nil {
			t.Fatal(err)
		}
		res, err := rtB.WaitTurn(ctx, sub.ExecutionID)
		if err != nil || res.Status != core.TaskCompleted || echoTool.calls.Load() != 1 {
			t.Fatalf("Core B WaitTurn = %#v, calls=%d, err=%v", res, echoTool.calls.Load(), err)
		}
	})

	t.Run("lease_revocation_cancels_worker_and_allows_takeover", func(t *testing.T) {
		pool := createIsolatedSchemaPool(t, dsn)
		storeA := openTestStore(t, pool, "worker-A", 250*time.Millisecond)
		storeB := openTestStore(t, pool, "worker-B", 5*time.Second)

		workspace := t.TempDir()
		provider := &pgBlockingProvider{
			started:  make(chan struct{}),
			canceled: make(chan struct{}),
		}
		coreA := newPGCore(t, workspace, storeA, provider)
		coreB := newPGCore(t, workspace, storeB, provider)

		ctx := context.Background()
		saved, err := coreA.CreateSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		rtA, err := coreA.OpenSessionRuntime(ctx, saved.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer rtA.Close(context.Background())

		input, err := core.NewTaskInput("block until postgres lease revoked")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rtA.SubmitTurn(ctx, core.TurnRequest{Input: input}, core.StartIfIdle); err != nil {
			t.Fatal(err)
		}
		select {
		case <-provider.started:
		case <-time.After(3 * time.Second):
			t.Fatal("provider on Core A did not start")
		}

		// Force lease expiry/revocation in PostgreSQL -> renewal loop detects and closes Lost().
		if err := storeA.RevokeLease(ctx, saved.ID); err != nil {
			t.Fatal(err)
		}
		select {
		case <-provider.canceled:
		case <-time.After(3 * time.Second):
			t.Fatal("Core A execution was not canceled after lease revocation")
		}

		rtB, err := coreB.OpenSessionRuntime(ctx, saved.ID)
		if err != nil {
			t.Fatalf("Core B failed to take over revoked session: %v", err)
		}
		_ = rtB.Close(ctx)
	})
}

func TestPostgresFenceSerializesWithLeaseTakeover(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool := createIsolatedSchemaPool(t, requireTestPostgresDSN(t))
	first := openTestStore(t, pool, "old-worker", 10*time.Second)
	next := openTestStore(t, pool, "new-worker", 10*time.Second)
	const sessionID = "takeover-order"
	lease, err := first.AcquireSession(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Release(context.Background()) })
	oldCtx := storage.WithLeaseEpoch(ctx, lease.Epoch())
	event := json.RawMessage(`{"kind":"fence-test"}`)
	if _, err := first.AppendRuntimeEvent(ctx, sessionID, event); !errors.Is(err, storage.ErrLeaseLost) {
		t.Fatalf("missing epoch write: %v", err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err := checkLeaseFenceTx(oldCtx, tx, sessionID); err != nil {
		t.Fatal(err)
	}

	other, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The lock used by a takeover's non-key UPDATE must conflict with the fence.
	_, lockErr := other.Exec(ctx, `SELECT session_id FROM session_leases WHERE session_id = $1 FOR NO KEY UPDATE NOWAIT`, sessionID)
	_ = other.Rollback(ctx)
	var pgErr *pgconn.PgError
	if !errors.As(lockErr, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("takeover lock should conflict: %v", lockErr)
	}

	takeover := make(chan error, 1)
	go func() {
		if err := first.RevokeLease(ctx, sessionID); err != nil {
			takeover <- err
			return
		}
		newLease, err := next.AcquireSession(ctx, sessionID)
		if err == nil {
			defer newLease.Release(context.Background())
			if newLease.Epoch() != lease.Epoch()+1 {
				err = fmt.Errorf("takeover epoch = %d", newLease.Epoch())
			} else if _, oldErr := first.AppendRuntimeEvent(oldCtx, sessionID, event); !errors.Is(oldErr, storage.ErrLeaseLost) {
				err = fmt.Errorf("old epoch write: %v", oldErr)
			}
		}
		takeover <- err
	}()
	if _, err := appendRuntimeEventTx(ctx, tx, sessionID, event, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-takeover; err != nil {
		t.Fatal(err)
	}
	events, err := first.RuntimeEventsAfter(ctx, sessionID, 0, 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("committed writes = %d, %v", len(events), err)
	}
}

func TestPostgresApprovalAdmissionRollsBackGrants(t *testing.T) {
	ctx := t.Context()
	pool := createIsolatedSchemaPool(t, requireTestPostgresDSN(t))
	store := openTestStore(t, pool, "approval", 10*time.Second)
	const id, workspace, execution = "approval", "/work", "approval-run"
	if err := store.Create(ctx, storage.Snapshot{ID: id, Workspace: workspace, Data: json.RawMessage(`{"approvals":[],"path_grants":[]}`)}); err != nil {
		t.Fatal(err)
	}
	lease, err := store.AcquireSession(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release(context.Background())
	ctx = storage.WithLeaseEpoch(ctx, lease.Epoch())
	_, _, err = store.EnqueueTurn(ctx, storage.QueuedTurn{SessionID: id, QueueID: "q", ExecutionID: execution, Request: json.RawMessage(`{}`)}, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := store.ClaimNextQueuedTurn(ctx, id); err != nil || !claimed {
		t.Fatalf("claim = %t, %v", claimed, err)
	}
	input := storage.GraphResumeInput{RunID: "lune-session-approval", InvocationID: "inv", CallID: "call", Payload: []byte(`{"decision":"deny"}`)}
	if inserted, err := store.AdmitToolApproval(ctx, id, workspace, execution, input, nil); err != nil || !inserted {
		t.Fatalf("deny = %t, %v", inserted, err)
	}
	input.Payload = []byte(`{"decision":"allow_session"}`)
	grant := func(json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"approvals":[{"tool":"fixture"}],"path_grants":[{"path":"/x","access":"read"}]}`), nil
	}
	if inserted, err := store.AdmitToolApproval(ctx, id, workspace, execution, input, grant); inserted || err == nil {
		t.Fatalf("conflicting allow = %t, %v", inserted, err)
	}

	// This constraint fails the receipt write after the transaction has run
	// the session mutation. The associated grant must still roll back.
	if _, err := pool.Exec(ctx, `ALTER TABLE graph_resume_inputs ADD CHECK (call_id <> 'rollback')`); err != nil {
		t.Fatal(err)
	}
	input.CallID = "rollback"
	if inserted, err := store.AdmitToolApproval(ctx, id, workspace, execution, input, grant); inserted || err == nil {
		t.Fatalf("failed insert = %t, %v", inserted, err)
	}
	saved, err := store.Get(ctx, id, workspace)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string][]json.RawMessage
	if err := json.Unmarshal(saved.Data, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields["approvals"]) != 0 || len(fields["path_grants"]) != 0 {
		t.Fatalf("unexpected authorization: %s", saved.Data)
	}
	input.CallID = "approved"
	if inserted, err := store.AdmitToolApproval(ctx, id, workspace, execution, input, grant); !inserted || err != nil {
		t.Fatalf("valid allow = %t, %v", inserted, err)
	}
	saved, err = store.Get(ctx, id, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(saved.Data, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields["approvals"]) != 1 || len(fields["path_grants"]) != 1 {
		t.Fatalf("missing persisted authorization: %s", saved.Data)
	}
}

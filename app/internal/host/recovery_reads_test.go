package core

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

type countedReads struct {
	storage.SessionStore
	storage.ConversationStore
	session, checkpoint atomic.Int64
}

func (s *countedReads) Get(ctx context.Context, id, w string) (*storage.Snapshot, error) {
	s.session.Add(1)
	return s.SessionStore.Get(ctx, id, w)
}
func (s *countedReads) LoadCheckpoint(ctx context.Context, run string) (storage.Checkpoint, error) {
	cp, err := s.SessionStore.LoadCheckpoint(ctx, run)
	if err == nil {
		s.checkpoint.Add(1)
	}
	return cp, err
}

func compactedSession(t testing.TB, n int, provider *scriptedHostProvider) (*Core, *countedReads, Config, *sqlite.Store, string) {
	t.Helper()
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), provider)
	cfg.Tools = []tool.Registration{pauseToolRegistration()}
	db, err := sqlite.Open(ctx, cfg.StateDir, sqlite.Options{})
	must(err)
	store := db.Session()
	reads := &countedReads{SessionStore: store, ConversationStore: store.(storage.ConversationStore)}
	cfg.SessionStore, cfg.LeaseGuard = reads, db
	c, err := newTestCore(cfg)
	must(err)
	s, err := c.CreateSession(ctx, nil)
	must(err)
	items := make([]model.InputItem, n)
	for i := range items {
		items[i] = model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(fmt.Sprintf("message %d", i))}
	}
	pc, _ := c.currentConfig().models.ProviderConfig("host")
	key := modelruntime.ContextKey("host", "test-model", pc)
	must(c.setSessionConversation(ctx, s.ID, model.NewResponseInputItems(items...), model.NewResponseInputItems(items[n-1]), key, nil))
	reads.session.Store(0)
	return c, reads, cfg, db, s.ID
}

// Use a long transcript with an already compacted provider context. Reopen
// the Core so the measurement includes takeover, inspection and completion.
func pausedConversation(t testing.TB, n int) (*Core, *countedReads, string, func()) {
	t.Helper()
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	provider := &scriptedHostProvider{responses: []*model.ModelResponse{askUserToolCallResponse("Continue?", []string{"yes"}), hostTextResponse("done")}}
	c, reads, cfg, db, id := compactedSession(t, n, provider)
	input, err := NewTaskInput("pause")
	must(err)
	if _, err = c.RunTask(ctx, TaskRequest{SessionID: id, Input: input}); !errors.Is(err, ErrTaskPaused) {
		t.Fatalf("pause: %v", err)
	}
	must(c.Close(context.Background()))
	if reads.session.Load() != 0 || reads.checkpoint.Load() != 0 {
		t.Fatalf("new turn full reads: sessions=%d checkpoints=%d", reads.session.Load(), reads.checkpoint.Load())
	}
	reads.session.Store(0)
	reads.checkpoint.Store(0)
	c, err = newTestCore(cfg)
	must(err)
	return c, reads, id, func() { must(c.Close(context.Background())); must(db.Close()) }
}

func recoverConversation(t testing.TB, c *Core, s *countedReads, id string) {
	t.Helper()
	ctx := t.Context()
	rt, err := c.OpenSessionRuntime(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	state, err := rt.State(ctx)
	if err != nil || state.Task.Status != TaskPaused {
		t.Fatal(state.Task.Status, err)
	}
	pending, err := rt.PendingRequests(ctx)
	if err != nil || len(pending) != 1 || pending[0].ExternalWait == nil {
		t.Fatal("missing wait", err)
	}
	if s.session.Load() != 0 || s.checkpoint.Load() != 0 {
		t.Fatal("inspection loaded conversation bodies")
	}
	wait := pending[0].ExternalWait
	if err = rt.CompleteExternalWaitWithPermissionLimit(ctx, wait.ID, ExternalWaitResult{Output: "yes"}, PermissionReadOnly); err != nil {
		t.Fatal(err)
	}
	result, err := rt.WaitTurn(ctx, wait.ExecutionID)
	if err != nil || result.Status != TaskCompleted {
		t.Fatal(result.Status, err)
	}
}

func TestRecoveryReads(t *testing.T) {
	c, s, id, close := pausedConversation(t, 1000)
	defer close()
	recoverConversation(t, c, s, id)
	if s.session.Load() != 0 || s.checkpoint.Load() != 0 {
		t.Fatalf("resume full reads: sessions=%d checkpoints=%d", s.session.Load(), s.checkpoint.Load())
	}
	saved, err := c.getSession(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	history, err := modelruntime.NewResponseInput(saved.History)
	if err != nil || len(history.Items) < 1004 || len(saved.Origins) < 4 || saved.Origins[0].Start != 1000 || saved.Origins[len(saved.Origins)-1].Start != len(history.Items)-1 {
		t.Fatalf("lost transcript or origin offsets: %v %v", err, saved.Origins)
	}
	for i := range 1000 {
		if got := history.Items[i].(model.InputMessage); *got.Content.Text != fmt.Sprintf("message %d", i) {
			t.Fatal("changed transcript", i)
		}
	}
}

func BenchmarkTurnRecovery(b *testing.B) {
	for _, n := range []int{1000, 10000, 100000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			b.ReportAllocs()
			b.StopTimer()
			var sessions, checkpoints int64
			for range b.N {
				c, s, id, close := pausedConversation(b, n)
				b.StartTimer()
				recoverConversation(b, c, s, id)
				b.StopTimer()
				close()
				sessions += s.session.Load()
				checkpoints += s.checkpoint.Load()
			}
			b.ReportMetric(float64(sessions)/float64(b.N), "sessions/op")
			b.ReportMetric(float64(checkpoints)/float64(b.N), "checkpoints/op")
		})
	}
}

// Simulate losing the response to COMMIT before the owner schedules a drain.
type lostResumeAck struct {
	storage.ResumeStore
	err error
}

func (s lostResumeAck) AdmitResume(ctx context.Context, a storage.ResumeAdmission) (storage.QueuedTurn, error) {
	q, err := s.ResumeStore.AdmitResume(ctx, a)
	if err == nil {
		err = s.err
	}
	return q, err
}

func TestResumeLimitSurvivesLostAcknowledgement(t *testing.T) {
	for _, stage := range []string{"queued", "claimed", "stopped"} {
		t.Run(stage, func(t *testing.T) { checkLostResume(t, stage) })
	}
}

func checkLostResume(t *testing.T, stage string) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	provider := &scriptedHostProvider{responses: []*model.ModelResponse{
		askUserToolCallResponse("First?", []string{"yes"}),
		hostToolCallResponse("second", testPauseToolName, `{"prompt":"Second?"}`),
	}}
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), provider)
	cfg.Tools = []tool.Registration{pauseToolRegistration()}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	lost := errors.New("lost acknowledgement")
	open := func(lose bool) (*Core, func()) {
		db, err := sqlite.Open(ctx, cfg.StateDir, sqlite.Options{})
		must(err)
		cfg.SessionStore, cfg.LeaseGuard = db.Session(), db
		c, err := newTestCore(cfg)
		must(err)
		if lose {
			c.replies = lostResumeAck{c.replies, lost}
		}
		return c, func() { must(c.Close(context.Background())); must(db.Close()) }
	}
	c, closeCore := open(false)
	saved, err := c.CreateSession(ctx, nil)
	must(err)
	rt, err := c.OpenSessionRuntime(ctx, saved.ID)
	must(err)
	sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "start"), PermissionMode: PermissionFullAccess}, StartIfIdle)
	must(err)
	res, err := rt.WaitTurn(ctx, sub.ExecutionID)
	if err != nil || res.Status != TaskPaused {
		t.Fatal(res.Status, err)
	}
	first := waitPendingPause(t, rt, sub.ExecutionID)
	must(rt.Close(ctx))
	closeCore()

	c, closeCore = open(true)
	err = c.CompleteExternalWaitWithPermissionLimit(ctx, saved.ID, first.ID, ExternalWaitResult{Output: "yes"}, PermissionReadOnly)
	if !errors.Is(err, lost) {
		t.Fatal("missing simulated crash", err)
	}
	closeCore()

	c, closeCore = open(false)

	q, found, err := c.queue.store.QueuedTurnByExecutionID(ctx, saved.ID, sub.ExecutionID)
	if err != nil || !found || q.Status != storage.QueuedTurnQueued {
		t.Fatal(q.Status, err)
	}
	stored, err := decodeStoredTurnRequest(q.Request)
	if err != nil || !stored.Resume || stored.PermissionLimit != string(PermissionReadOnly) {
		t.Fatal("lost resume permission", err)
	}
	switch stage {
	case "claimed":
		_, ok, err := c.queue.store.ClaimNextQueuedTurn(ctx, saved.ID)
		if err != nil || !ok {
			t.Fatal("claim", err)
		}
	case "stopped":
		rt, err = c.openSessionRuntime(ctx, saved.ID, openForResume)
		must(err)
		ok, err := rt.Interrupt(ctx, sub.ExecutionID)
		if err != nil || !ok {
			t.Fatal("interrupt", err)
		}
		must(rt.Close(ctx))
	}
	closeCore()
	c, closeCore = open(false)
	defer closeCore()
	rt, err = c.OpenSessionRuntime(ctx, saved.ID)
	must(err)
	defer rt.Close(context.Background())
	if stage == "stopped" {
		must(c.queue.wait(ctx))
		current, ok, err := c.queue.store.QueuedTurnByExecutionID(ctx, saved.ID, sub.ExecutionID)
		if err != nil || !ok || current.Status != storage.QueuedTurnPaused || waitPendingPause(t, rt, sub.ExecutionID).ID != first.ID {
			t.Fatal("reopen ignored interrupt", err)
		}
		_, err = rt.RecoverWithPermissionLimit(ctx, PermissionFullAccess)
		must(err)
	}
	res, err = rt.WaitTurn(ctx, sub.ExecutionID)
	if err != nil || res.Status != TaskPaused {
		t.Fatal(res.Status, err)
	}
	second := waitPendingPause(t, rt, sub.ExecutionID)
	cp, err := c.checkpoints.CheckpointForSession(ctx, saved.ID)
	if err != nil || second.ID == first.ID || cp.State.PermissionOverride != string(PermissionReadOnly) {
		t.Fatal("takeover replayed wait or lost permission", err)
	}
}

func BenchmarkCompactedSession(b *testing.B) {
	for _, n := range []int{1000, 10000, 100000} {
		for _, op := range []string{"new-turn", "fork"} {
			b.Run(fmt.Sprintf("%s/%d", op, n), func(b *testing.B) {
				b.ReportAllocs()
				b.StopTimer()
				for range b.N {
					provider := &scriptedHostProvider{responses: []*model.ModelResponse{hostTextResponse("done")}}
					c, reads, _, db, id := compactedSession(b, n, provider)
					input, err := NewTaskInput("continue")
					if err != nil {
						b.Fatal(err)
					}
					b.StartTimer()
					if op == "fork" {
						_, err = c.ForkSession(b.Context(), id)
					} else {
						_, err = c.RunTask(b.Context(), TaskRequest{SessionID: id, Input: input})
					}
					b.StopTimer()
					if err != nil {
						b.Fatal(err)
					}
					if op == "new-turn" && reads.session.Load() != 0 {
						b.Fatal("full transcript read")
					}
					if err := c.Close(context.Background()); err != nil {
						b.Fatal(err)
					}
					if err := db.Close(); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

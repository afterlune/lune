package redis

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/storage"
	"github.com/alicebob/miniredis/v2"
)

func testRedisAddr(t *testing.T) (addr string, prefix string) {
	t.Helper()
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatal(err)
	}
	prefix = "lune-test-" + hex.EncodeToString(buf[:])
	if env := os.Getenv("LUNE_TEST_REDIS_ADDR"); env != "" {
		return env, prefix
	}
	mr := miniredis.RunT(t)
	return mr.Addr(), prefix
}

func TestBrokerLiveAndDurableFanout(t *testing.T) {
	addr, prefix := testRedisAddr(t)
	pub, err := New(Config{Addr: addr, Prefix: prefix})
	if err != nil {
		t.Fatalf("open publisher broker: %v", err)
	}
	defer pub.Close()

	subBroker1, err := New(Config{Addr: addr, Prefix: prefix})
	if err != nil {
		t.Fatalf("open subscriber 1 broker: %v", err)
	}
	defer subBroker1.Close()

	subBroker2, err := New(Config{Addr: addr, Prefix: prefix})
	if err != nil {
		t.Fatalf("open subscriber 2 broker: %v", err)
	}
	defer subBroker2.Close()

	ctx := context.Background()
	sub1, err := subBroker1.Subscribe(ctx, "s1")
	if err != nil {
		t.Fatalf("subscribe 1: %v", err)
	}
	defer sub1.Close()

	sub2, err := subBroker2.Subscribe(ctx, "s1")
	if err != nil {
		t.Fatalf("subscribe 2: %v", err)
	}
	defer sub2.Close()

	payload := json.RawMessage(`{"kind":"model_stream","stream":{"delta":"hello-redis"}}`)
	if err := pub.PublishLive(ctx, "s1", payload); err != nil {
		t.Fatalf("PublishLive: %v", err)
	}
	if err := pub.NotifyDurable(ctx, "s1"); err != nil {
		t.Fatalf("NotifyDurable: %v", err)
	}

	for i, sub := range []storage.EventSubscription{sub1, sub2} {
		select {
		case got := <-sub.Live():
			if string(got) != string(payload) {
				t.Fatalf("sub %d live = %s, want %s", i+1, got, payload)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("sub %d timed out awaiting live payload", i+1)
		}
		select {
		case <-sub.Changed():
		case <-time.After(3 * time.Second):
			t.Fatalf("sub %d timed out awaiting durable wakeup", i+1)
		}
	}

	if err := sub1.Close(); err != nil {
		t.Fatalf("sub1.Close: %v", err)
	}
	if err := sub1.Close(); err != nil {
		t.Fatalf("sub1.Close idempotent: %v", err)
	}
}

func TestControlChannelPubSub(t *testing.T) {
	addr, prefix := testRedisAddr(t)
	pub, err := New(Config{Addr: addr, Prefix: prefix})
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Close()

	subBroker, err := New(Config{Addr: addr, Prefix: prefix})
	if err != nil {
		t.Fatal(err)
	}
	defer subBroker.Close()

	ctx := context.Background()
	ch, cancel, err := subBroker.SubscribeControl(ctx)
	if err != nil {
		t.Fatalf("SubscribeControl: %v", err)
	}

	want1 := storage.ControlSignal{
		Kind:        storage.ControlInterrupt,
		SessionID:   "sess-1",
		ExecutionID: "exec-1",
	}
	want2 := storage.ControlSignal{
		Kind:      storage.ControlWakeQueue,
		SessionID: "sess-2",
	}
	if err := pub.PublishControl(ctx, want1); err != nil {
		t.Fatal(err)
	}
	if err := pub.PublishControl(ctx, want2); err != nil {
		t.Fatal(err)
	}

	for _, want := range []storage.ControlSignal{want1, want2} {
		select {
		case got := <-ch:
			if got != want {
				t.Fatalf("control signal = %#v, want %#v", got, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for control signal %#v", want)
		}
	}

	cancel()
	cancel()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("expected control channel to close after cancel")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for control channel close")
	}
}

func TestWorkerRegistryHeartbeatSelectionAndCASRouting(t *testing.T) {
	addr, prefix := testRedisAddr(t)
	reg, err := NewWorkerRegistry(Config{Addr: addr, Prefix: prefix})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()

	ctx := context.Background()
	if err := reg.RegisterWorker(ctx, WorkerStatus{
		WorkerID:          "w1",
		Address:           "10.0.0.1:8080",
		ActiveSessions:    5,
		MaxSessions:       10,
		WorkspaceAffinity: "/ws/a",
	}, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterWorker(ctx, WorkerStatus{
		WorkerID:          "w2",
		Address:           "10.0.0.2:8080",
		ActiveSessions:    1,
		MaxSessions:       10,
		Draining:          true,
		WorkspaceAffinity: "/ws/a",
	}, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterWorker(ctx, WorkerStatus{
		WorkerID:          "w3",
		Address:           "10.0.0.3:8080",
		ActiveSessions:    2,
		MaxSessions:       10,
		WorkspaceAffinity: "/ws/a",
	}, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterWorker(ctx, WorkerStatus{
		WorkerID:          "w4",
		Address:           "10.0.0.4:8080",
		ActiveSessions:    0,
		MaxSessions:       10,
		WorkspaceAffinity: "/ws/b",
	}, 10*time.Second); err != nil {
		t.Fatal(err)
	}

	// Draining w2 and mismatched affinity w4 must be excluded; w3 has lower load than w1.
	picked, err := reg.SelectWorker(ctx, SelectOptions{WorkspaceAffinity: "/ws/a"})
	if err != nil {
		t.Fatalf("SelectWorker: %v", err)
	}
	if picked.WorkerID != "w3" {
		t.Fatalf("SelectWorker picked %q, want w3", picked.WorkerID)
	}

	// Exclude w3 -> falls back to w1.
	picked, err = reg.SelectWorker(ctx, SelectOptions{WorkspaceAffinity: "/ws/a", ExcludeWorkerID: "w3"})
	if err != nil || picked.WorkerID != "w1" {
		t.Fatalf("SelectWorker exclude w3 = (%q, %v), want w1", picked.WorkerID, err)
	}

	if err := reg.DeregisterWorker(ctx, "w1"); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.SelectWorker(ctx, SelectOptions{WorkspaceAffinity: "/ws/a", ExcludeWorkerID: "w3"}); !errors.Is(err, ErrNoAvailableWorker) {
		t.Fatalf("SelectWorker with none available = %v, want ErrNoAvailableWorker", err)
	}

	// Epoch-fenced CAS routing.
	ok, err := reg.SetSessionRoute(ctx, SessionRoute{
		SessionID: "sess-1",
		WorkerID:  "w3",
		Address:   "10.0.0.3:8080",
		Epoch:     2,
	}, 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("SetSessionRoute epoch 2 = (%t, %v), want (true, nil)", ok, err)
	}
	// Stale epoch 1 must be rejected.
	ok, err = reg.SetSessionRoute(ctx, SessionRoute{
		SessionID: "sess-1",
		WorkerID:  "w1",
		Address:   "10.0.0.1:8080",
		Epoch:     1,
	}, 30*time.Second)
	if err != nil || ok {
		t.Fatalf("SetSessionRoute stale epoch 1 = (%t, %v), want (false, nil)", ok, err)
	}
	route, found, err := reg.GetSessionRoute(ctx, "sess-1")
	if err != nil || !found || route.WorkerID != "w3" || route.Epoch != 2 {
		t.Fatalf("GetSessionRoute = (%#v, %t, %v), want w3@2", route, found, err)
	}

	// DeleteSessionRoute rejects wrong worker or wrong epoch.
	deleted, err := reg.DeleteSessionRoute(ctx, "sess-1", "w1", 2)
	if err != nil || deleted {
		t.Fatalf("DeleteSessionRoute wrong worker = (%t, %v)", deleted, err)
	}
	deleted, err = reg.DeleteSessionRoute(ctx, "sess-1", "w3", 1)
	if err != nil || deleted {
		t.Fatalf("DeleteSessionRoute wrong epoch = (%t, %v)", deleted, err)
	}
	deleted, err = reg.DeleteSessionRoute(ctx, "sess-1", "w3", 2)
	if err != nil || !deleted {
		t.Fatalf("DeleteSessionRoute matching = (%t, %v), want (true, nil)", deleted, err)
	}
}

type redisStreamProvider struct {
	gate          chan struct{}
	streamStarted chan struct{}
	once          sync.Once
}

func (*redisStreamProvider) Name() string { return "host" }

func (p *redisStreamProvider) CreateResponse(ctx context.Context, req model.ModelRequest, prof model.ModelProfile) (*model.ModelResponse, error) {
	return p.StreamResponse(ctx, req, prof, nil)
}

func (p *redisStreamProvider) StreamResponse(ctx context.Context, _ model.ModelRequest, _ model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	if emit != nil {
		_ = emit(model.ModelStreamEvent{Type: model.ModelStreamTextDelta, Delta: "redis-delta-1"})
	}
	p.once.Do(func() {
		if p.streamStarted != nil {
			close(p.streamStarted)
		}
	})
	if p.gate != nil {
		select {
		case <-p.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	resp := &model.ModelResponse{
		ID:     "resp-1",
		Status: "completed",
		Output: []model.ResponseOutputItem{
			model.OutputMessage{
				Role: model.RoleAssistant,
				Content: []model.OutputContentPart{
					model.OutputText{Text: "final-after-disconnect"},
				},
			},
		},
	}
	if emit != nil {
		_ = emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: resp})
	}
	return resp, nil
}

type redisBlockingProvider struct {
	started  chan struct{}
	canceled chan struct{}
	once     sync.Once
}

func (*redisBlockingProvider) Name() string { return "host" }

func (p *redisBlockingProvider) CreateResponse(ctx context.Context, _ model.ModelRequest, _ model.ModelProfile) (*model.ModelResponse, error) {
	p.once.Do(func() { close(p.started) })
	<-ctx.Done()
	select {
	case <-p.canceled:
	default:
		close(p.canceled)
	}
	return nil, ctx.Err()
}

func (p *redisBlockingProvider) StreamResponse(ctx context.Context, req model.ModelRequest, prof model.ModelProfile, _ func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	return p.CreateResponse(ctx, req, prof)
}

func newRedisBackedCore(t *testing.T, workspace string, provider model.Provider, broker *Broker) *core.Core {
	t.Helper()
	c, err := core.New(core.Config{
		Workspace:      workspace,
		StateDir:       t.TempDir(),
		Memory:         core.MemoryConfig{Disabled: true},
		EventBroker:    broker,
		ControlChannel: broker,
		ModelConfig: &model.Config{
			Providers:      map[string]model.ProviderConfig{"host": {Protocol: "responses"}},
			Profiles:       map[string]model.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
			DefaultProfile: "host",
		},
		ModelProviders: map[string]model.Provider{"host": provider},
	})
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func TestCrossInstanceCoreRedisDeltaCatchupAndRemoteInterrupt(t *testing.T) {
	t.Run("live_delta_and_disconnect_cursor_catchup", func(t *testing.T) {
		addr, prefix := testRedisAddr(t)
		workerBroker, err := New(Config{Addr: addr, Prefix: prefix})
		if err != nil {
			t.Fatal(err)
		}
		defer workerBroker.Close()

		gatewayBroker, err := New(Config{Addr: addr, Prefix: prefix})
		if err != nil {
			t.Fatal(err)
		}
		defer gatewayBroker.Close()

		provider := &redisStreamProvider{
			gate:          make(chan struct{}),
			streamStarted: make(chan struct{}),
		}
		c := newRedisBackedCore(t, t.TempDir(), provider, workerBroker)

		ctx := context.Background()
		saved, err := c.CreateSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		rt, err := c.OpenSessionRuntime(ctx, saved.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close(context.Background())

		// Subscribe via gateway Redis EventBroker before starting turn.
		redisSub, err := gatewayBroker.Subscribe(ctx, saved.ID)
		if err != nil {
			t.Fatal(err)
		}

		input, err := core.NewTaskInput("stream via redis")
		if err != nil {
			t.Fatal(err)
		}
		sub, err := rt.SubmitTurn(ctx, core.TurnRequest{Input: input}, core.StartIfIdle)
		if err != nil {
			t.Fatal(err)
		}

		// Receive live delta over Redis Pub/Sub.
		gotDelta := false
		deadline := time.After(5 * time.Second)
		for !gotDelta {
			select {
			case raw := <-redisSub.Live():
				var ev core.Event
				if json.Unmarshal(raw, &ev) == nil && ev.Stream != nil && ev.Stream.Delta == "redis-delta-1" {
					gotDelta = true
				}
			case <-deadline:
				t.Fatal("timed out waiting for Redis live delta")
			}
		}

		// Record latest durable cursor seen so far, simulate client/gateway disconnect.
		eventsBefore, err := rt.RecentRuntimeEvents(ctx, 100)
		if err != nil {
			t.Fatal(err)
		}
		var disconnectCursor int64
		for _, ev := range eventsBefore {
			if ev.Cursor > disconnectCursor {
				disconnectCursor = ev.Cursor
			}
		}
		_ = redisSub.Close()

		// Release provider to finish turn while disconnected.
		close(provider.gate)
		res, err := rt.WaitTurn(ctx, sub.ExecutionID)
		if err != nil || res.Status != core.TaskCompleted {
			t.Fatalf("WaitTurn = (%#v, %v), want completed", res, err)
		}

		// Reconnect with SubscribeEvents(afterCursor) and verify durable catch-up.
		replayCh, err := rt.SubscribeEventsWithReplayComplete(ctx, disconnectCursor)
		if err != nil {
			t.Fatal(err)
		}
		gotCompleted := false
		for ev := range replayCh {
			if ev.Kind == core.EventRuntimeReplayComplete {
				break
			}
			if ev.Cursor <= disconnectCursor {
				t.Fatalf("replayed stale cursor %d <= %d", ev.Cursor, disconnectCursor)
			}
			if ev.Kind == core.EventTaskFinished && ev.ExecutionID == sub.ExecutionID && ev.Status == core.TaskCompleted {
				gotCompleted = true
			}
		}
		if !gotCompleted {
			t.Fatal("missed EventTaskFinished during durable cursor catch-up")
		}
	})

	t.Run("remote_control_interrupt", func(t *testing.T) {
		addr, prefix := testRedisAddr(t)
		workerBroker, err := New(Config{Addr: addr, Prefix: prefix})
		if err != nil {
			t.Fatal(err)
		}
		defer workerBroker.Close()

		remoteBroker, err := New(Config{Addr: addr, Prefix: prefix})
		if err != nil {
			t.Fatal(err)
		}
		defer remoteBroker.Close()

		provider := &redisBlockingProvider{
			started:  make(chan struct{}),
			canceled: make(chan struct{}),
		}
		c := newRedisBackedCore(t, t.TempDir(), provider, workerBroker)

		ctx := context.Background()
		saved, err := c.CreateSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		rt, err := c.OpenSessionRuntime(ctx, saved.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close(context.Background())

		input, err := core.NewTaskInput("block until redis interrupt")
		if err != nil {
			t.Fatal(err)
		}
		sub, err := rt.SubmitTurn(ctx, core.TurnRequest{Input: input}, core.StartIfIdle)
		if err != nil {
			t.Fatal(err)
		}

		select {
		case <-provider.started:
		case <-time.After(3 * time.Second):
			t.Fatal("provider did not start")
		}

		// Another process publishes ControlInterrupt via Redis ControlChannel.
		if err := remoteBroker.PublishControl(ctx, storage.ControlSignal{
			Kind:        storage.ControlInterrupt,
			SessionID:   saved.ID,
			ExecutionID: sub.ExecutionID,
		}); err != nil {
			t.Fatalf("PublishControl: %v", err)
		}

		select {
		case <-provider.canceled:
		case <-time.After(3 * time.Second):
			t.Fatal("Redis ControlInterrupt did not cancel active run")
		}

		res, err := rt.WaitTurn(ctx, sub.ExecutionID)
		if err != nil || res.Status != core.TaskCancelled {
			t.Fatalf("WaitTurn after remote interrupt = (%#v, %v), want cancelled", res, err)
		}
	})
}

package core

import (
	"context"

	"errors"

	"sync"

	"testing"
	"time"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	storageMemory "github.com/afterlune/lune/app/internal/host/storage/memory"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

type crossInstanceStreamingProvider struct {
	mu    sync.Mutex
	calls int
}

func (*crossInstanceStreamingProvider) Name() string { return "host" }

func (p *crossInstanceStreamingProvider) CreateResponse(ctx context.Context, req publicmodel.ModelRequest, profile publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	return p.StreamResponse(ctx, req, profile, nil)
}

func (p *crossInstanceStreamingProvider) StreamResponse(_ context.Context, _ publicmodel.ModelRequest, _ publicmodel.ModelProfile, emit func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()

	if call == 1 {
		resp := hostToolCallResponse("cross-call-1", "host_echo", `{}`)
		if emit != nil {
			_ = emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamCompleted, Response: resp})
		}
		return resp, nil
	}
	if emit != nil {
		_ = emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamTextDelta, Delta: "cross-instance-delta"})
	}
	resp := hostTextResponse("done after cross-instance takeover")
	if emit != nil {
		_ = emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamCompleted, Response: resp})
	}
	return resp, nil
}

func newPluggableCore(t *testing.T, sharedWorkspace string, provider publicmodel.Provider, ss storage.SessionStore, lg storage.LeaseGuard, tools ...publictool.Registration) *Core {
	t.Helper()

	cfg := testProtocolConfig(Config{
		Workspace:    sharedWorkspace,
		StateDir:     t.TempDir(),
		SessionStore: ss,
		LeaseGuard:   lg,
		ModelConfig: &publicmodel.Config{
			Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses"}},
			Profiles:       map[string]publicmodel.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
			DefaultProfile: "host",
		},
		ModelProviders: map[string]publicmodel.Provider{"host": provider},
		Tools:          tools,
	})
	core, err := newTestCore(cfg)
	if err != nil {
		t.Fatalf("New pluggable Core: %v", err)
	}
	t.Cleanup(func() {
		if err := core.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return core
}

func TestPluggableStorageCrossInstanceApprovalTakeover(t *testing.T) {
	workspace := t.TempDir()
	ss := storageMemory.NewSessionStore()
	leases := storageMemory.NewLeaseGuard()
	echoTool := &countedHostTool{name: "host_echo", permissionClass: publictool.PermissionNetwork}
	provider := &crossInstanceStreamingProvider{}

	coreA := newPluggableCore(t, workspace, provider, ss, leases, echoTool.registration())
	coreB := newPluggableCore(t, workspace, provider, ss, leases, echoTool.registration())

	saved, err := coreA.CreateSession(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}

	rtA, err := coreA.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	eventsA, err := rtA.SubscribeEvents(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := rtA.SubmitTurn(context.Background(), TurnRequest{
		Input:          mustSettingsTaskInput(t, "cross instance approval"),
		PermissionMode: PermissionWorkspace,
	}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	approval := waitForApprovalRequest(t, rtA, eventsA)
	// Core A releases its session handle/lease while paused awaiting approval.
	if err := rtA.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		lock, err := leases.AcquireSession(t.Context(), saved.ID)
		if err == nil {
			_ = lock.Release(t.Context())
			break
		}
		if !errors.Is(err, storage.ErrSessionInUse) || time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}

	// Core B takes over after the local lock is released and resolves the approval.
	rtB, err := coreB.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rtB.Close(context.Background())

	pendingB, err := rtB.PendingRequests(context.Background())
	if err != nil || len(pendingB) != 1 || pendingB[0].Approval == nil || pendingB[0].Approval.ID != approval.ID {
		t.Fatalf("Core B pending requests = %#v, err=%v", pendingB, err)
	}
	if err := rtB.ResolveApprovalDecision(context.Background(), approval.ID, publictool.ApprovalAllowOnce); err != nil {
		t.Fatal(err)
	}
	res, err := rtB.WaitTurn(context.Background(), sub.ExecutionID)
	if err != nil || res.Status != TaskCompleted || echoTool.calls.Load() != 1 {
		t.Fatalf("Core B WaitTurn = %#v calls=%d err=%v", res, echoTool.calls.Load(), err)
	}

}

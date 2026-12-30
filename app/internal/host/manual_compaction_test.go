package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

type settleFault struct {
	storage.SessionStore
	fault  string
	writes int
}

func (s *settleFault) CommitUsage(ctx context.Context, id, workspace string, w storage.UsageWrite) error {
	s.writes++
	if s.fault == "write" || (s.fault == "local" && s.writes > 1) {
		return errors.New("write failed")
	}
	if err := s.SessionStore.CommitUsage(ctx, id, workspace, w); err != nil {
		return err
	}
	if s.fault == "ack" {
		return errors.New("lost acknowledgement")
	}
	return nil
}

func (s *settleFault) UpdateConversation(ctx context.Context, id, workspace string, history, window json.RawMessage, key string, agent json.RawMessage) error {
	if s.fault == "install" {
		return errors.New("injected install failure")
	}
	if err := s.SessionStore.UpdateConversation(ctx, id, workspace, history, window, key, agent); err != nil {
		return err
	}
	if s.fault == "install-ack" {
		return errors.New("injected lost commit acknowledgement")
	}
	return nil
}

type budgetCheckpoint struct {
	checkpointProvider
	cap int64
}

func (p *budgetCheckpoint) CompactResponse(ctx context.Context, req model.ModelRequest, profile model.ModelProfile) (*model.ModelResponse, error) {
	if req.MaxOutputTokens != nil {
		p.cap = *req.MaxOutputTokens
	}
	return p.checkpointProvider.CompactResponse(ctx, req, profile)
}

func TestManualSettlement(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, fault := range []string{"budget", "write", "ack", "local", "install", "install-ack"} {
			t.Run(backend+"/"+fault, func(t *testing.T) {
				ctx := t.Context()
				workspace, state := t.TempDir(), t.TempDir()
				provider := &budgetCheckpoint{}
				if fault == "local" {
					provider.failure = model.ErrCompactionUnsupported
					provider.responses = []*model.ModelResponse{hostTextResponse("Keep the original contract.")}
				}
				limit := int64(50000)
				if fault == "budget" {
					limit = 50
				}
				mem := memory.NewSessionStore()
				var db *sqlite.Store
				var store *settleFault
				open := func() *Core {
					var inner storage.SessionStore = mem
					var leases storage.LeaseGuard = memory.NewLeaseGuard()
					if backend == "sqlite" {
						var err error
						db, err = sqlite.Open(ctx, state, sqlite.Options{Exclusive: true})
						if err != nil {
							t.Fatal(err)
						}
						inner = db.Session()
						leases = db
					}
					store = &settleFault{SessionStore: inner}
					c, err := newTestCore(Config{Workspace: workspace, StateDir: state, SessionStore: store, LeaseGuard: leases,
						Execution: ExecutionOptions{TokenBudget: limit}, ModelConfig: &model.Config{Providers: map[string]model.ProviderConfig{"host": {Protocol: "fixture"}}, Profiles: map[string]model.ModelProfile{"host": {Provider: "host", Model: "test-model", MaxOutputTokens: 4096}}, DefaultProfile: "host"}, ModelProviders: map[string]model.Provider{"host": provider}})
					if err != nil {
						t.Fatal(err)
					}
					return c
				}
				c := open()
				closeHost := func() {
					if err := c.Shutdown(ctx); err != nil {
						t.Fatal(err)
					}
					if db != nil {
						if err := db.Close(); err != nil {
							t.Fatal(err)
						}
					}
				}
				defer closeHost()
				history := model.NewResponseInputItems(model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(strings.Repeat("abc ", 1500))}, model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("answer")}, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("latest")})
				saved, err := c.CreateSessionWithSettings(ctx, mustJSON(t, history), SessionSettings{ModelProfile: "host", MaxOutputTokens: new(int64(64))})
				if err != nil {
					t.Fatal(err)
				}
				id := saved.ID
				store.fault = fault
				expectedWrites := 2
				if fault == "local" {
					expectedWrites = 3
				}
				if fault == "install" || fault == "install-ack" {
					expectedWrites = 1
				}
				result, err := c.Compact(ctx, id)
				if fault == "budget" {
					if !errors.Is(err, modelruntime.ErrTokenBudgetExceeded) || provider.attempts != 0 || result.Compacted {
						t.Fatalf("budget: %+v %v calls=%d", result, err, provider.attempts)
					}
				} else {
					if !errors.Is(err, errCompactionPending) || result.Compacted || provider.attempts != 1 || provider.cap != 64 || store.writes != expectedWrites {
						t.Fatalf("failure %v calls=%d cap=%d writes=%d", err, provider.attempts, provider.cap, store.writes)
					}
					if fault == "write" {
						if _, e := c.Compact(ctx, id); !errors.Is(e, errCompactionPending) || provider.attempts != 1 {
							t.Fatalf("retry while offline: %v", e)
						}
					}
					unsaved, err := c.GetSession(ctx, id)
					if err != nil || (fault != "install-ack" && (string(unsaved.ModelContext) != string(saved.ModelContext) || unsaved.ContextEstimate != 0)) {
						t.Fatal("installed unsettled result")
					}
					closeHost()
					c = open()
					_, err = c.RunTask(ctx, TaskRequest{SessionID: id, Input: mustSettingsTaskInput(t, "wait")})
					if !errors.Is(err, errCompactionPending) {
						t.Fatalf("admitted new turn: %v", err)
					}
					result, err = c.Compact(ctx, id)
					if err != nil || !result.Compacted || provider.attempts != 1 {
						t.Fatalf("recovery: %v calls=%d", err, provider.attempts)
					}
					closeHost()
					c = open()
					meta, err := c.SessionMetadata(ctx, id)
					if err != nil || meta.ContextEstimate != result.After || meta.ContextEstimate == 0 {
						t.Fatalf("projection: %d vs %d err=%v", meta.ContextEstimate, result.After, err)
					}
					runtime, err := c.OpenSessionRuntime(ctx, id)
					if err != nil {
						t.Fatal(err)
					}
					view, err := runtime.TimelineSince(ctx, "", 0)
					if err != nil || view.Session.ContextEstimate != result.After {
						t.Fatalf("delta missing estimate: %d err=%v", view.Session.ContextEstimate, err)
					}
					runtime.Close(ctx)
					if fault == "write" {
						main := hostTextResponse("new measurement")
						main.Usage = model.ResponseUsage{InputTokens: 321, OutputTokens: 1, TotalTokens: 322}
						provider.responses = []*model.ModelResponse{main}
						done, e := c.RunTask(ctx, TaskRequest{SessionID: id, Input: mustSettingsTaskInput(t, "continue")})
						if e != nil || done.Status != TaskCompleted {
							t.Fatal("next turn", done.Status, e)
						}
						next, e := c.GetSession(ctx, id)
						if e != nil || next.ContextEstimate != 0 || next.SessionUsage.Input != 1521 {
							t.Fatalf("stale estimate %d usage %d: %v", next.ContextEstimate, next.SessionUsage.Input, e)
						}
					}
					if fault != "local" && (meta.SessionUsage.Requests != 1 || meta.SessionUsage.Input != 1200) {
						t.Fatal("duplicate or missing usage", meta.SessionUsage)
					}
					if fault == "local" && (provider.requests != 1 || meta.SessionUsage.Requests != 2 || provider.seenRequests[0].MaxOutputTokens == nil || *provider.seenRequests[0].MaxOutputTokens != 64) {
						t.Fatal("incorrect local recovery")
					}
				}
				snap, err := store.RecoverySnapshot(ctx, id)
				if err != nil || len(snap.Reservations) > 0 {
					t.Fatalf("residual budget: %v %+v", err, snap.Reservations)
				}
				if err := CheckSession(snap); err != nil {
					t.Fatal(err)
				}
				if _, found, err := store.GetDocument(ctx, id, storage.CompactionNamespace, storage.PendingCompaction); err != nil || found {
					t.Fatal("residual journal")
				}
			})
		}
	}
}

package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

func TestPausedTaskBindsServiceAcrossReload(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, change := range []string{"endpoint", "model", "after admission"} {
			t.Run(backend+"/"+change, func(t *testing.T) {
				ctx := t.Context()
				setup := func(origin string) ProjectConfig {
					project := DefaultProjectConfig()
					project.Models = model.Config{
						Providers:      map[string]model.ProviderConfig{"host": {Protocol: "test-wire", BaseURL: origin}},
						Profiles:       map[string]model.ModelProfile{"main": {Provider: "host", Model: "same-model"}},
						DefaultProfile: "main",
					}
					return project
				}
				first := &scriptedHostProvider{responses: []*model.ModelResponse{hostToolCallResponse("call", "stub", "{}"), hostTextResponse("done")}}
				next := &scriptedHostProvider{responses: []*model.ModelResponse{hostTextResponse("second response")}}
				factory := model.ProtocolAdapter{Protocol: "test-wire", NewProvider: func(name string, c model.ProviderConfig) (model.Provider, error) {
					if c.BaseURL == "https://first.example.test" {
						return first, nil
					}
					return next, nil
				}}
				p := setup("https://first.example.test")
				cfg := Config{Workspace: t.TempDir(), StateDir: t.TempDir(), ProjectConfig: &p, ProtocolAdapters: []model.ProtocolAdapter{factory}}
				if backend == "sqlite" {
					db, err := sqlite.Open(ctx, cfg.StateDir, sqlite.Options{})
					if err != nil {
						t.Fatal(err)
					}
					defer db.Close()
					cfg.SessionStore = db.Session()
					cfg.LeaseGuard = db
				}
				c, err := newTestCore(cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close(context.Background())
				s, err := c.CreateSession(ctx, json.RawMessage("null"))
				if err != nil {
					t.Fatal(err)
				}
				input, _ := NewTaskInput("sample input")
				_, err = c.RunTask(ctx, TaskRequest{SessionID: s.ID, Input: input, Execution: ExecutionOptions{MaxSteps: 1}})
				if !errors.Is(err, ErrTaskPaused) {
					t.Fatal("failed to pause", err)
				}

				changed := setup("https://first.example.test")
				if change != "model" {
					changed = setup("https://second.example.test")
				} else {
					changed.Models.Profiles["main"] = model.ModelProfile{Provider: "host", Model: "changed-model"}
				}
				if _, err = c.ReloadProjectConfig(ctx, changed, ""); err != nil {
					t.Fatal(err)
				}
				if change == "after admission" {
					// Reproduce a recovery admitted before the catalog was reloaded.
					rows, err := c.QueuedTurns(ctx, s.ID)
					if err != nil || len(rows) != 1 {
						t.Fatal(len(rows), err)
					}
					q := rows[0]
					req, err := decodeStoredTurnRequest(q.Request)
					if err != nil {
						t.Fatal(err)
					}
					req.Resume = true
					q.Request, err = json.Marshal(req)
					if err != nil {
						t.Fatal(err)
					}
					outcome := c.runClaimedTurn(ctx, q)
					if outcome.Status != TaskPaused || outcome.Err == nil {
						t.Fatalf("rejected recovery: %s, %v", outcome.Status, outcome.Err)
					}
				} else if _, err := c.ResumeTask(ctx, s.ID, ExecutionOptions{MaxSteps: 5}); err == nil {
					t.Fatal("resumed after model configuration change")
				}
				if next.requests != 0 || first.requests != 1 {
					t.Fatal("rejected recovery contacted a provider")
				}
				if _, err = c.ReloadProjectConfig(ctx, p, ""); err != nil {
					t.Fatal(err)
				}
				more, er := c.ResumeTask(ctx, s.ID, ExecutionOptions{MaxSteps: 5})
				if er != nil || more.Status != TaskCompleted {
					t.Errorf("could not resume after restoring the original profile: status=%s error=%v", more.Status, er)
				}
			})
		}
	}

}

func TestQueuedRecoveryPreservesCheckpoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	p := &scriptedHostProvider{responses: []*model.ModelResponse{hostToolCallResponse("call", "stub", "{}"), hostTextResponse("done")}}
	c := newProgrammaticCore(t, p)
	s, err := c.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	input, _ := NewTaskInput("ORIGINAL_TEXT")
	_, err = c.RunTask(ctx, TaskRequest{SessionID: s.ID, Input: input, Execution: ExecutionOptions{MaxSteps: 1}})
	if !errors.Is(err, ErrTaskPaused) {
		t.Fatal("failed to pause", err)
	}
	sr, err := c.OpenSessionRuntimeReadOnly(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer sr.Close(context.Background())
	for {
		c.mu.Lock()
		busy := c.tasks.isDraining(s.ID)
		c.mu.Unlock()
		if !busy {
			break
		}
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		time.Sleep(time.Millisecond)
	}
	rows, err := c.QueuedTurns(ctx, s.ID)
	if err != nil || len(rows) != 1 {
		t.Fatal(err, len(rows))
	}
	q := rows[0]
	req, err := decodeStoredTurnRequest(q.Request)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate takeover after admitting recovery and before claiming it.
	req.Resume = true
	req.Execution.MaxSteps = 10
	encoded, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.queue.store.SetQueuedTurnWithEvent(ctx, s.ID, q.QueueID, storage.QueuedTurnQueued, encoded, json.RawMessage("{}"))
	if err != nil {
		t.Fatal(err)
	}
	changed, _ := NewTaskInput("REPLACEMENT_TEXT")
	if _, _, err := sr.ReplaceQueuedTurnInput(ctx, q.ExecutionID, QueuedEdit{Input: changed}); !errors.Is(err, ErrQueuedTurnStarted) {
		t.Fatalf("edit: %v", err)
	}
	if err := sr.CancelQueuedTurn(ctx, q.ExecutionID); !errors.Is(err, ErrQueuedTurnStarted) {
		t.Fatalf("cancel: %v", err)
	}
	if _, err := sr.CancelPendingTurns(ctx); !errors.Is(err, ErrTaskPaused) {
		t.Fatalf("cancel all: %v", err)
	}
	if accepted, err := sr.Interrupt(ctx, q.ExecutionID); err != nil || !accepted {
		t.Fatalf("interrupt: %t %v", accepted, err)
	}
	if state, err := sr.State(ctx); err != nil || state.Task.Status != TaskPaused {
		t.Fatalf("status: %s %v", state.Task.Status, err)
	}
	res, err := c.ResumeTask(ctx, s.ID, ExecutionOptions{MaxSteps: 10})
	if err != nil || res.Status != TaskCompleted {
		t.Fatalf("resume: %s %v", res.Status, err)
	}
	saved, err := c.GetSession(ctx, s.ID)
	if err != nil || !bytes.Contains(saved.History, []byte("ORIGINAL_TEXT")) || bytes.Contains(saved.History, []byte("REPLACEMENT_TEXT")) {
		t.Fatalf("original input not retained: %v", err)
	}
}

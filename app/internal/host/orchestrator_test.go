package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

type stubSettingsResolver struct {
	validateErr error
	resolveFn   func(SessionSettings, TurnSettingsIntent, ContextDefaults, map[string]ModelOption) (ResolvedTurnSettings, error)
}

func (s stubSettingsResolver) ValidateSessionSettings(settings SessionSettings, _ ContextDefaults, _ map[string]ModelOption) error {
	if len(settings.Extensions) == 0 {
		return nil
	}
	return s.validateErr
}

func (s stubSettingsResolver) ResolveTurnSettings(settings SessionSettings, intent TurnSettingsIntent, defaults ContextDefaults, profiles map[string]ModelOption) (ResolvedTurnSettings, error) {
	if s.resolveFn != nil {
		return s.resolveFn(settings, intent, defaults, profiles)
	}
	return ResolvedTurnSettings{SessionSettings: settings, Extensions: intent.Extensions}, nil
}

func TestSessionSettingsResolverValidatesAndPersistsExtensions(t *testing.T) {
	ctx := context.Background()
	open := func(resolver SessionSettingsResolver) (*Core, Session) {
		t.Helper()
		cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), &scriptedHostProvider{})
		cfg.SessionSettingsResolver = resolver
		c, err := newRuntimeTestCore(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close(context.Background()) })
		saved, err := c.CreateSession(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		return c, saved
	}
	c, saved := open(stubSettingsResolver{validateErr: errors.New("rejected extension settings")})
	saved.Settings.Extensions = map[string]json.RawMessage{"orchestrator": json.RawMessage(`{"enabled":true}`)}
	if _, err := c.CreateSessionWithSettings(ctx, nil, saved.Settings); err == nil || !strings.Contains(err.Error(), "rejected extension settings") {
		t.Fatalf("draft validation bypassed: %v", err)
	}
	if err := c.SetSessionSettings(ctx, saved.ID, saved.Settings); err == nil || !strings.Contains(err.Error(), "rejected extension settings") {
		t.Fatalf("expected resolver rejection, got %v", err)
	}

	// Without a resolver, non-null session extensions must fail closed.
	c, saved = open(nil)
	saved.Settings.Extensions = map[string]json.RawMessage{"orchestrator": json.RawMessage("{}")}
	if err := c.SetSessionSettings(ctx, saved.ID, saved.Settings); err == nil || !strings.Contains(err.Error(), "no session settings resolver is wired") {
		t.Fatalf("expected fail-closed error without resolver, got %v", err)
	}

	// With a permissive resolver, valid JSON extension settings round-trip and invalid JSON is rejected.
	c, saved = open(stubSettingsResolver{})
	saved.Settings.Extensions = make(map[string]json.RawMessage)
	saved.Settings.Extensions["orchestrator"] = json.RawMessage(`{invalid`)
	if err := c.SetSessionSettings(ctx, saved.ID, saved.Settings); err == nil {
		t.Fatal("accepted invalid JSON in SessionSettings.Extensions")
	}
	saved.Settings.Extensions["orchestrator"] = json.RawMessage(`{"enabled":true}`)
	if err := c.SetSessionSettings(ctx, saved.ID, saved.Settings); err != nil {
		t.Fatal(err)
	}
	reloaded, err := c.GetSession(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if string(reloaded.Settings.Extensions["orchestrator"]) != `{"enabled":true}` {
		t.Fatalf("persisted extensions = %#v", reloaded.Settings.Extensions)
	}
}

func TestSessionSettingsResolverOverridesTurnAndIgnoresOnResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		askUserToolCallResponse("Choose", []string{"yes"}),
	}}
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), provider)
	cfg.Tools = []publictool.Registration{pauseToolRegistration()}
	cfg.ModelConfig.Profiles["plan"] = publicmodel.ModelProfile{Provider: "host", Model: "planning-model"}
	cfg.SessionSettingsResolver = stubSettingsResolver{
		resolveFn: func(settings SessionSettings, intent TurnSettingsIntent, _ ContextDefaults, _ map[string]ModelOption) (ResolvedTurnSettings, error) {
			if len(intent.Extensions["custom"]) > 0 && len(settings.Extensions["custom"]) > 0 {
				settings.ModelProfile = "plan"
				settings.ReasoningEffort = "high"
				return ResolvedTurnSettings{SessionSettings: settings, EnforceContextBudget: true, Extensions: intent.Extensions}, nil
			}
			return ResolvedTurnSettings{SessionSettings: settings, Extensions: intent.Extensions}, nil
		},
	}
	c, err := newRuntimeTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())

	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	saved.Settings.Extensions = map[string]json.RawMessage{"custom": json.RawMessage(`{"active":true}`)}
	if err := c.SetSessionSettings(ctx, saved.ID, saved.Settings); err != nil {
		t.Fatal(err)
	}
	rt, err := c.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "plan"), Extensions: map[string]json.RawMessage{"custom": json.RawMessage(`{"active":true}`)}}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := rt.WaitTurn(ctx, sub.ExecutionID); err != nil || res.Status != TaskPaused {
		t.Fatalf("pause: %v %v", res.Status, err)
	}
	if err := rt.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}

	reopened, err := newRuntimeTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(context.Background())
	reloaded, err := reopened.GetSession(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	reloaded.Settings.Extensions = nil
	if err := reopened.SetSessionSettings(ctx, saved.ID, reloaded.Settings); err != nil {
		t.Fatal(err)
	}
	setup, err := reopened.prepareTaskRun(ctx, saved.ID, sub.ExecutionID, storedTurnRequest{Resume: true})
	if err != nil {
		t.Fatal(err)
	}
	if setup.effectiveModel != "planning-model" || setup.taskOptions.ReasoningEffort != "high" {
		t.Fatalf("recovery changed pinned model settings: %s %+v", setup.effectiveModel, setup.taskOptions)
	}
	if string(setup.taskOptions.Extensions["custom"]) != `{"active":true}` {
		t.Fatalf("recovery lost opaque turn state: %#v", setup.taskOptions.Extensions)
	}
}

func TestCheckContextBudgetRefusesOverLimitHistoryWithoutCompaction(t *testing.T) {
	transcript := publicmodel.NewResponseInputItems(publicmodel.InputMessage{
		Role: publicmodel.RoleUser, Content: publicmodel.NewMessageText(strings.Repeat("context ", 2000)),
	})
	over := agentloop.TaskOptions{ContextWindow: 500, ReserveOutputTokens: 100}
	if err := checkContextBudget(over, transcript); err == nil {
		t.Fatal("accepted an over-budget history without automatic compaction")
	}
	compacting := over
	compacting.AutoCompact = true
	if err := checkContextBudget(compacting, transcript); err != nil {
		t.Fatalf("automatic compaction should handle the handoff: %v", err)
	}
	if err := checkContextBudget(agentloop.TaskOptions{ContextWindow: 100_000, ReserveOutputTokens: 100}, transcript); err != nil {
		t.Fatalf("unexpected rejection inside budget: %v", err)
	}
}

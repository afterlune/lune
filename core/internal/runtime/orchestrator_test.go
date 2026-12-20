package runtime

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/core/internal/agentgraph"
	"github.com/afterlune/lune/core/internal/model"
	publicmodel "github.com/afterlune/lune/core/model"
	publictool "github.com/afterlune/lune/core/tool"
)

type plannerProvider struct{ *scriptedHostProvider }

func (*plannerProvider) Name() string { return "second" }

func TestOrchestratorRoutesPlanExecutionAndDelegation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		hostTextResponse("<proposed_plan>Check the changes.</proposed_plan>"),
		hostToolCallResponse("delegate", "delegate_team", `{"mode":"task","tasks":[{"id":"check","model":"worker","task":"verify"}],"minimum_successes":null}`),
		hostTextResponse("checked"), hostTextResponse("done"),
	}}
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), provider)
	cfg.ModelConfig.Profiles["worker"] = publicmodel.ModelProfile{Provider: "host", Model: "worker-model"}
	cfg.ModelConfig.Providers["second"] = publicmodel.ProviderConfig{Protocol: "anthropic-messages", BaseURL: "https://example.invalid", APIKey: "test"}
	cfg.ModelProviders["second"] = &plannerProvider{provider}
	cfg.ModelConfig.Profiles["planner"] = publicmodel.ModelProfile{Provider: "second", Model: "planning-model"}
	client, err := newRuntimeTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())
	client.setExecutionDefaultsForTest(ExecutionOptions{MaxTeamChildrenPerAgent: 1, MaxTeamDepth: 1})
	saved, err := client.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	o := OrchestratorSettings{Enabled: true, Planning: RoleModel{Profile: "planner", Effort: "high"}, Execution: RoleModel{Profile: "host", Effort: "low"}, Subagent: RoleModel{Profile: "worker"}}
	saved.Settings.Orchestrator = o
	saved.Settings.ReasoningEffort = "max"
	if err := client.SetSessionSettings(ctx, saved.ID, saved.Settings); err != nil {
		t.Fatal(err)
	}
	rt, err := client.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)
	turn, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "plan changes"), PlanMode: true}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	res, err := rt.WaitTurn(ctx, turn.ExecutionID)
	if err != nil || res.ProposedPlan == nil {
		t.Fatalf("plan: %#v %v", res, err)
	}
	impl, err := rt.ImplementPlan(ctx, turn.ExecutionID, PlanImplementationOptions{Mode: PlanImplementSameContext})
	if err != nil {
		t.Fatal(err)
	}
	result, err := rt.WaitTurn(ctx, impl.Submission.ExecutionID)
	if err != nil || result.Status != TaskCompleted {
		t.Fatalf("implementation: %v %v", result.Status, err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	requests := provider.seenRequests
	if len(requests) != 4 {
		t.Fatalf("got %d requests, want planner, executor, worker, executor", len(requests))
	}
	for i, want := range []struct{ model, effort string }{{"planning-model", "high"}, {"test-model", "low"}, {"worker-model", ""}, {"test-model", "low"}} {
		req := requests[i]
		effort := ""
		if req.Reasoning != nil {
			effort = req.Reasoning.Effort
		}
		if req.Model != want.model || effort != want.effort {
			t.Errorf("request %d: %s %s; want %v", i, req.Model, effort, want)
		}
	}
	history, err := json.Marshal(requests[1].Input)
	if err != nil || !strings.Contains(string(history), "Check the changes.") {
		t.Fatalf("cross-provider handoff lost plan: %s %v", history, err)
	}
	if _, err := rt.ImplementPlan(ctx, turn.ExecutionID, PlanImplementationOptions{Mode: PlanImplementSameContext}); err == nil {
		t.Fatal("replayed plan")
	}
}

func TestOrchestratorRejectsInvalidSettings(t *testing.T) {
	c := newProgrammaticCore(t, &scriptedHostProvider{})
	ctx := context.Background()
	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	role := RoleModel{Profile: "host"}
	for _, bad := range []RoleModel{{Profile: "missing"}, {Profile: "host", Effort: "auto"}} {
		saved.Settings.Orchestrator = OrchestratorSettings{Enabled: true, Planning: role, Execution: role, Subagent: bad}
		if err := c.SetSessionSettings(ctx, saved.ID, saved.Settings); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
}

func TestOrchestratorCheckpointSurvivesRestartAndSettingsChange(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		askUserToolCallResponse("Choose", []string{"yes"}),
	}}
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), provider)
	cfg.Tools = []publictool.Registration{pauseToolRegistration()}
	cfg.ModelConfig.Profiles["plan"] = publicmodel.ModelProfile{Provider: "host", Model: "planning-model"}
	c, err := newRuntimeTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	saved.Settings.Orchestrator = OrchestratorSettings{
		Enabled: true, AutoExecute: true,
		Planning:  RoleModel{Profile: "plan", Effort: "high"},
		Execution: RoleModel{Profile: "host", Effort: "medium"},
		Subagent:  RoleModel{Profile: "host", Effort: "minimal"},
	}
	if err := c.SetSessionSettings(ctx, saved.ID, saved.Settings); err != nil {
		t.Fatal(err)
	}
	rt, err := c.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "plan"), PlanMode: true}, StartIfIdle)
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
	rt, err = reopened.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)
	reloaded, err := reopened.GetSession(ctx, saved.ID)
	if err != nil || !reflect.DeepEqual(reloaded.Settings.Orchestrator, saved.Settings.Orchestrator) {
		t.Fatalf("reopen: %+v %v", reloaded.Settings, err)
	}
	reloaded.Settings.Orchestrator.Enabled = false
	if err := reopened.SetSessionSettings(ctx, saved.ID, reloaded.Settings); err != nil {
		t.Fatal(err)
	}
	setup, err := reopened.prepareTaskRun(ctx, taskRunConfig{sessionID: saved.ID, executionID: sub.ExecutionID, resume: true})
	if err != nil {
		t.Fatal(err)
	}
	if setup.effectiveModel != "planning-model" || setup.taskOptions.ReasoningEffort != "high" || setup.taskOptions.Subagent.Profile != "host" || setup.taskOptions.Subagent.Effort != "minimal" {
		t.Fatalf("recovery changed the pinned models: %s %+v", setup.effectiveModel, setup.taskOptions)
	}
}

func TestOrchestratorRoleBudgetsResolvePerRole(t *testing.T) {
	ctx := context.Background()
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), &scriptedHostProvider{})
	cfg.ModelConfig.Profiles["plan"] = publicmodel.ModelProfile{Provider: "host", Model: "planning-model", ContextWindow: 400_000}
	cfg.ModelConfig.Profiles["work"] = publicmodel.ModelProfile{Provider: "host", Model: "work-model", ContextWindow: 200_000}
	cfg.ModelConfig.Profiles["worker"] = publicmodel.ModelProfile{Provider: "host", Model: "worker-model", ContextWindow: 100_000}
	c, err := newRuntimeTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	autoCompact := true
	planThreshold := 0.85
	execThreshold := 0.6
	execWindow := int64(50_000)
	subWindow := int64(80_000)
	subOff := false
	saved.Settings.AutoCompact = &autoCompact
	saved.Settings.Orchestrator = OrchestratorSettings{
		Enabled:   true,
		Planning:  RoleModel{Profile: "plan", AutoCompactThreshold: &planThreshold},
		Execution: RoleModel{Profile: "work", ContextWindow: &execWindow, AutoCompactThreshold: &execThreshold},
		Subagent:  RoleModel{Profile: "worker", ContextWindow: &subWindow, AutoCompact: &subOff},
	}
	if err := c.SetSessionSettings(ctx, saved.ID, saved.Settings); err != nil {
		t.Fatal(err)
	}
	planned, err := c.prepareTaskRun(ctx, taskRunConfig{sessionID: saved.ID, planMode: true})
	if err != nil {
		t.Fatal(err)
	}
	if planned.effectiveModel != "planning-model" || planned.taskOptions.ContextWindow != 400_000 ||
		planned.taskOptions.AutoCompactThreshold != 0.85 || !planned.taskOptions.AutoCompact {
		t.Fatalf("planning budget: %s %+v", planned.effectiveModel, planned.taskOptions)
	}
	executed, err := c.prepareTaskRun(ctx, taskRunConfig{sessionID: saved.ID})
	if err != nil {
		t.Fatal(err)
	}
	if executed.effectiveModel != "work-model" || executed.taskOptions.ContextWindow != 50_000 ||
		executed.taskOptions.AutoCompactThreshold != 0.6 || !executed.taskOptions.AutoCompact {
		t.Fatalf("execution budget: %s %+v", executed.effectiveModel, executed.taskOptions)
	}
	sub := executed.taskOptions.Subagent
	if sub.Profile != "worker" || sub.ContextWindow != 80_000 || sub.AutoCompact {
		t.Fatalf("subagent budget: %+v", sub)
	}
}

func TestOrchestratorRejectsInvalidRoleBudgets(t *testing.T) {
	ctx := context.Background()
	c := newProgrammaticCore(t, &scriptedHostProvider{})
	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	role := RoleModel{Profile: "host"}
	zero := int64(0)
	negative := int64(-1)
	highRatio := 1.5
	zeroRatio := 0.0
	for _, bad := range []RoleModel{
		{Profile: "host", ContextWindow: &zero},
		{Profile: "host", ContextWindow: &negative},
		{Profile: "host", AutoCompactThreshold: &highRatio},
		{Profile: "host", AutoCompactThreshold: &zeroRatio},
	} {
		saved.Settings.Orchestrator = OrchestratorSettings{Enabled: true, Planning: role, Execution: role, Subagent: bad}
		if err := c.SetSessionSettings(ctx, saved.ID, saved.Settings); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
}

func TestOrchestratorCapsRoleWindowAtProfile(t *testing.T) {
	ctx := context.Background()
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), &scriptedHostProvider{})
	cfg.ModelConfig.Profiles["plan"] = publicmodel.ModelProfile{Provider: "host", Model: "planning-model", ContextWindow: 100_000}
	c, err := newRuntimeTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	over := int64(200_000)
	role := RoleModel{Profile: "plan"}
	saved.Settings.Orchestrator = OrchestratorSettings{
		Enabled: true, Execution: role, Subagent: role,
		Planning: RoleModel{Profile: "plan", ContextWindow: &over},
	}
	if err := c.SetSessionSettings(ctx, saved.ID, saved.Settings); err != nil {
		t.Fatal(err)
	}
	setup, err := c.prepareTaskRun(ctx, taskRunConfig{sessionID: saved.ID, planMode: true})
	if err != nil || setup.taskOptions.ContextWindow != 100000 {
		t.Fatalf("window %d err %v", setup.taskOptions.ContextWindow, err)
	}
}

func TestOrchestratorRoleBudgetRefusesOverLimitHistoryWithoutCompaction(t *testing.T) {
	transcript := model.NewResponseInputItems(model.InputMessage{
		Role: model.RoleUser, Content: model.NewMessageText(strings.Repeat("context ", 2000)),
	})
	over := agentgraph.TaskOptions{ContextWindow: 500, ReserveOutputTokens: 100}
	if err := checkRoleContextBudget(over, transcript); err == nil {
		t.Fatal("accepted an over-budget history without automatic compaction")
	}
	compacting := over
	compacting.AutoCompact = true
	if err := checkRoleContextBudget(compacting, transcript); err != nil {
		t.Fatalf("automatic compaction should handle the handoff: %v", err)
	}
	if err := checkRoleContextBudget(agentgraph.TaskOptions{ContextWindow: 100_000, ReserveOutputTokens: 100}, transcript); err != nil {
		t.Fatalf("unexpected rejection inside budget: %v", err)
	}
}

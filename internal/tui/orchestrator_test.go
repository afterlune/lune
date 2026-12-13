package tui

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/core"
	publicmodel "github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/internal/settings"
)

func TestOrchestratorWizard(t *testing.T) {
	c := newLazySessionTestCore(t)
	m := newTUIModel(c, nil, "")
	store, err := settings.Open(filepath.Join(t.TempDir(), "preferences.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	m.settingsStore = store
	key := func(keys ...string) {
		t.Helper()
		for _, k := range keys {
			if m.activeCardKind() != cardOrchestrator {
				t.Fatalf("no picker before %s", k)
			}
			if !strings.Contains(renderOrchestrator(m, 90), "Orchestrator") {
				t.Fatal("missing panel")
			}
			m.handleOrchestratorKey(k)
		}
	}
	m.handleSlashCommand("/Orchestrator")
	key("down", "enter", "left", "esc")
	if m.orchestrator.Enabled || sessionCount(t, c) != 0 {
		t.Fatal("cancel changed draft")
	}
	m.handleSlashCommand("/orchestrator")
	key("enter", "enter", "7", "enter", "up", "enter", "0", "enter", "up", "enter", "1", "down", "enter")
	if m.orchestrator.Enabled || m.orchestratorPicker.step != confirmOrchestrator {
		t.Fatal("applied before confirmation")
	}
	key("enter")
	want := core.OrchestratorSettings{Enabled: true, Planning: core.RoleModel{Profile: "primary", Effort: "max"}, Execution: core.RoleModel{Profile: "fast"}, Subagent: core.RoleModel{Profile: "fast", Effort: "none"}, AutoExecute: true}
	if m.orchestrator != want || sessionCount(t, c) != 0 {
		t.Fatalf("wizard: %+v", m.orchestrator)
	}
	fresh := newTUIModel(c, nil, "")
	fresh.settingsStore = store
	fresh.applyLastSessionDefaults()
	if fresh.orchestrator != want {
		t.Fatal("lost workspace default")
	}
	ctx := context.Background()
	if err := m.ensureSession(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.runtime.Close(ctx)
	if m.orchestrator != want {
		t.Fatalf("lost settings on bind: %+v", m.orchestrator)
	}
	m.handleSlashCommand("/orchestrator")
	key("down", "enter", "enter", "enter", "1", "enter")
	want.Execution.Effort = "none"
	saved, err := c.GetSession(ctx, m.sessionID)
	if err != nil || saved.Settings.Orchestrator != want {
		t.Fatalf("single edit: %+v %v", saved.Settings, err)
	}
	m.handleSlashCommand("/orchestrator")
	key("up", "enter")
	want.Enabled = false
	if m.orchestrator != want || m.currentModelProfile != "primary" {
		t.Fatalf("disable: %+v %s", m.orchestrator, m.currentModelProfile)
	}
}

type orchestratorPlanProvider struct{}

func (*orchestratorPlanProvider) Name() string { return "host" }
func (*orchestratorPlanProvider) CreateResponse(_ context.Context, req publicmodel.ModelRequest, _ publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	text := "done"
	if req.Model == "planner" {
		text = "<proposed_plan>Check the README.</proposed_plan>"
	}
	return &publicmodel.ModelResponse{Status: "completed", Output: []publicmodel.ResponseOutputItem{publicmodel.OutputMessage{Role: publicmodel.RoleAssistant, Content: []publicmodel.OutputContentPart{publicmodel.OutputText{Text: text}}}}}, nil
}
func (p *orchestratorPlanProvider) StreamResponse(ctx context.Context, req publicmodel.ModelRequest, profile publicmodel.ModelProfile, _ func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	return p.CreateResponse(ctx, req, profile)
}

func TestOrchestratorLivePlanOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c, err := core.New(core.Config{Workspace: t.TempDir(), Memory: core.MemoryConfig{Disabled: true}, ModelConfig: &publicmodel.Config{
		Providers: map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses", BaseURL: "https://example.invalid"}},
		Profiles:  map[string]publicmodel.ModelProfile{"p": {Provider: "host", Model: "planner"}, "e": {Provider: "host", Model: "executor"}}, DefaultProfile: "e"}, ModelProviders: map[string]publicmodel.Provider{"host": &orchestratorPlanProvider{}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	for _, automatic := range []bool{false, true} {
		m := newTUIModel(c, nil, "")
		m.planMode = true
		m.permissionMode = core.PermissionReadOnly
		m.orchestrator = core.OrchestratorSettings{Enabled: true, Planning: core.RoleModel{Profile: "p"}, Execution: core.RoleModel{Profile: "e"}, Subagent: core.RoleModel{Profile: "e"}, AutoExecute: automatic}
		_, cmd := m.submitTurn("plan a change")
		batch := cmd().(tea.BatchMsg)
		submitted := batch[len(batch)-1]().(turnSubmittedMsg)
		if submitted.err != nil {
			t.Fatal(submitted.err)
		}
		m.Update(submitted)
		id := submitted.submission.ExecutionID
		result, err := m.runtime.WaitTurn(ctx, id)
		if err != nil || result.ProposedPlan == nil {
			t.Fatalf("plan: %v %v", err, result)
		}
		finished := turnFinishedMsg{executionID: id, result: result}
		implCmd := m.finishTurn(finished)
		if !automatic {
			if m.activePlanReview == nil || implCmd != nil || !m.planMode {
				t.Fatal("manual review skipped")
			}
		} else {
			if implCmd == nil || m.activePlanReview != nil || m.planMode {
				t.Fatal("automatic handoff missing")
			}
			if m.finishTurn(finished) != nil {
				t.Fatal("replayed completion")
			}
			impl := implCmd().(planImplementedMsg)
			if impl.err != nil || impl.impl.SessionID != m.sessionID {
				t.Fatalf("handoff: %+v", impl)
			}
			done, err := m.runtime.WaitTurn(ctx, impl.impl.Submission.ExecutionID)
			if err != nil || done.Status != core.TaskCompleted || done.ProposedPlan != nil || m.permissionMode != core.PermissionReadOnly {
				t.Fatalf("implementation: %+v %v", done, err)
			}
		}
		if m.run.runtimeCancel != nil {
			m.run.runtimeCancel()
		}
		m.runtime.Close(ctx)
	}
}

func TestOrchestratorSkipsReplayedOrPendingPlans(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*tuiModel)
	}{
		{"restored", func(m *tuiModel) { m.run.resumedExecution = "plan" }},
		{"replaying", func(m *tuiModel) { m.run.restoringSession = true }},
		{"queued", func(m *tuiModel) { m.run.queuedTurns = []QueuedItem{{ExecutionID: "next"}} }},
		{"submitting", func(m *tuiModel) { m.run.submissionsInFlight = 1 }},
		{"normal", func(m *tuiModel) { m.planMode = false }},
		{"different submission", func(m *tuiModel) { m.run.autoPlanID = "older" }},
		{"no plan", func(m *tuiModel) { m.activePlanReview = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := newApprovalTestModel(t)
			m.planMode = true
			m.orchestrator = core.OrchestratorSettings{Enabled: true, AutoExecute: true}
			m.run.autoPlanID = "plan"
			m.activePlanReview = &ActivePlanReview{ExecutionID: "plan", Text: "Update README"}
			tc.change(m)
			if m.maybeAutoImplement("plan") != nil {
				t.Fatal("unexpected auto execution")
			}
		})
	}
}

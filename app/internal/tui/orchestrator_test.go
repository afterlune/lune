package tui

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	modeladapters "github.com/afterlune/lune/app/adapters/model"
	"github.com/afterlune/lune/app/extensions/subagent"
	"github.com/afterlune/lune/app/extensions/workflow/plan"
	core "github.com/afterlune/lune/app/internal/host"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/settings"
)

func TestOrchestratorPanel(t *testing.T) {
	c := newLazySessionTestCore(t)
	m := newTUIModel(c, nil, "")
	m.currentModelProfile = "primary"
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
	int64Value := func(v int64) *int64 { return &v }
	boolValue := func(v bool) *bool { return &v }
	floatValue := func(v float64) *float64 { return &v }
	m.handleSlashCommand("/Orchestrator")
	key("down", "right", "enter", "esc", "esc")
	if m.orchestrator.Enabled || sessionCount(t, c) != 0 {
		t.Fatal("cancel changed draft")
	}
	m.handleSlashCommand("/orchestrator")
	key("down", "right", "enter", "7")
	key("right", "enter", "2", "5", "6", "k", "enter")
	key("right", "enter", "7", "5", "enter")
	key("ctrl+s")
	want := subagent.OrchestratorSettings{
		Enabled:  true,
		Planning: subagent.RoleModel{Profile: "primary"},
		Execution: subagent.RoleModel{
			Profile: "primary", Effort: "max",
			ContextWindow: int64Value(256_000), AutoCompact: boolValue(true), AutoCompactThreshold: floatValue(0.75),
		},
		Subagent: subagent.RoleModel{Profile: "primary"},
	}
	if !reflect.DeepEqual(m.orchestrator, want) || sessionCount(t, c) != 0 {
		t.Fatalf("panel: %+v", m.orchestrator)
	}
	if m.orchestratorPicker != nil {
		t.Fatal("picker stayed open after saving")
	}
	fresh := newTUIModel(c, nil, "")
	fresh.settingsStore = store
	fresh.applyLastSessionDefaults()
	if !reflect.DeepEqual(fresh.orchestrator, want) {
		t.Fatal("lost workspace default")
	}
	ctx := context.Background()
	if err := m.ensureSession(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.runtime.Close(ctx)
	if !reflect.DeepEqual(m.orchestrator, want) {
		t.Fatalf("lost settings on bind: %+v", m.orchestrator)
	}
	m.handleSlashCommand("/orchestrator")
	key("down", "right", "right", "right", "enter", "backspace", "backspace", "backspace", "6", "0", "enter", "ctrl+s")
	want.Execution.AutoCompactThreshold = floatValue(0.6)
	saved, err := c.GetSession(ctx, m.sessionID)
	gotOrch, orchErr := subagent.OrchestratorFromSession(saved.Settings)
	if err != nil || orchErr != nil || !reflect.DeepEqual(gotOrch, want) {
		t.Fatalf("single edit: %+v %v %v", gotOrch, err, orchErr)
	}
	m.handleSlashCommand("/orchestrator")
	key("down", "down", "down", "down", "right", "enter")
	want.Enabled = false
	if !reflect.DeepEqual(m.orchestrator, want) || m.currentModelProfile != "primary" {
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
	c, err := core.New(core.Config{
		ProtocolAdapters: modeladapters.Adapters(), Workspace: t.TempDir(), ModelConfig: &publicmodel.Config{
			Providers: map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses", BaseURL: "https://example.invalid"}},
			Profiles:  map[string]publicmodel.ModelProfile{"p": {Provider: "host", Model: "planner"}, "e": {Provider: "host", Model: "executor"}}, DefaultProfile: "e"}, ModelProviders: map[string]publicmodel.Provider{"host": &orchestratorPlanProvider{}}, SessionSettingsResolver: testTurnResolver(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	for _, automatic := range []bool{false, true} {
		m := newTUIModel(c, nil, "")
		m.planMode = true
		m.permissionMode = core.PermissionReadOnly
		m.orchestrator = subagent.OrchestratorSettings{Enabled: true, Planning: subagent.RoleModel{Profile: "p"}, Execution: subagent.RoleModel{Profile: "e"}, Subagent: subagent.RoleModel{Profile: "e"}, AutoExecute: automatic}
		_, cmd := m.submitTurn("plan a change")
		saved, err := c.GetSession(ctx, m.sessionID)
		if err != nil || saved.Title != "plan a change" {
			t.Fatalf("title before submission = %q, err = %v", saved.Title, err)
		}
		batch := cmd().(tea.BatchMsg)
		submitted := batch[len(batch)-1]().(turnSubmittedMsg)
		if submitted.err != nil {
			t.Fatal(submitted.err)
		}
		m.Update(submitted)
		id := submitted.submission.ExecutionID
		result, err := m.runtime.WaitTurn(ctx, id)
		if err != nil || plan.Extract(result.Response) == nil {
			t.Fatalf("plan: %v %v", err, result)
		}
		finished := turnFinishedMsg{executionID: id, result: result}
		implCmd := m.finishTurn(finished)
		if !automatic {
			if m.activePlanReview == nil || implCmd != nil || !m.planMode {
				t.Fatal("manual review skipped")
			}
			testPendingPlanReconnection(t, ctx, m, id)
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
			if err != nil || done.Status != core.TaskCompleted || plan.Extract(done.Response) != nil || m.permissionMode != core.PermissionReadOnly {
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
			m.orchestrator = subagent.OrchestratorSettings{Enabled: true, AutoExecute: true}
			m.run.autoPlanID = "plan"
			m.activePlanReview = &ActivePlanReview{ExecutionID: "plan", Text: "Update README"}
			tc.change(m)
			if m.maybeAutoImplement("plan") != nil {
				t.Fatal("unexpected auto execution")
			}
		})
	}
}

// Exercise both sides of admission. Reopening the UI must not confirm a
// pending plan or repeat an implementation accepted before the disconnect.
func testPendingPlanReconnection(t *testing.T, ctx context.Context, m *tuiModel, id string) {
	t.Helper()
	m.pendingDir = t.TempDir()
	draft := &pendingSubmission{PlanExecution: id, Mode: plan.ImplementNewContext, Digest: plan.SubmissionDigest(m.sessionID, id, plan.ImplementNewContext)}
	if err := m.stageSubmission(draft); err != nil {
		t.Fatal(err)
	}
	draft.release()
	recovered, target, err := recoverSubmission(ctx, m.client, m.pendingDir, "")
	if err != nil || target != m.sessionID || recovered == nil {
		t.Fatal("plan draft lost", target, err)
	}
	defer recovered.release()
	reopened := newTUIModel(m.client, m.runtime, target)
	reopened.pendingDir = m.pendingDir
	if err := reopened.restoreSubmission(ctx, recovered); err != nil || reopened.activePlanReview == nil || reopened.activePlanReview.Selected != 1 || reopened.activePlanReview.ExecutionID != id || reopened.activePlanReview.Text != m.activePlanReview.Text {
		t.Fatal("plan confirmation was not restored", err)
	}
	if jobs, err := m.client.QueuedTurns(ctx, target); err != nil || len(jobs) != 0 {
		t.Fatal("plan auto-submitted", err)
	}
	_, cmd := reopened.resolveActivePlanReview()
	if cmd == nil {
		t.Fatal("missing confirmation command")
	}
	result := cmd().(planImplementedMsg)
	if result.err != nil {
		t.Fatal(result.err)
	}
	pending, target, err := recoverSubmission(ctx, m.client, m.pendingDir, "")
	if err != nil || pending == nil || pending.Text != "" || pending.PlanExecution != "" || target == m.sessionID || target != result.impl.SessionID {
		t.Fatal("accepted plan did not reconnect to target", target, err)
	}
	defer pending.release()
	rt, err := m.client.OpenSessionRuntime(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	if done, err := rt.WaitTurn(ctx, result.impl.Submission.ExecutionID); err != nil || done.Status != core.TaskCompleted {
		t.Fatal(done.Status, err)
	}
	attached := newTUIModel(m.client, rt, target)
	if err := attached.restoreSubmission(ctx, pending); err != nil || attached.activePlanReview != nil || attached.input.composer.Value() != "" {
		t.Fatal("replayed plan", err)
	}
}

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

func TestOrchestratorRemembersLastRolesAcrossSessionsAndOverridesContextWindow(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	c, err := core.New(core.Config{
		ProtocolAdapters: modeladapters.Adapters(),
		Workspace:        ws,
		ModelConfig: &publicmodel.Config{
			Providers: map[string]publicmodel.ProviderConfig{
				"host": {Protocol: "responses", BaseURL: "https://example.invalid"},
			},
			Profiles: map[string]publicmodel.ModelProfile{
				"plan": {Provider: "host", Model: "planner", ContextWindow: 1_000_000},
				"work": {Provider: "host", Model: "executor", ContextWindow: 1_000_000},
			},
			DefaultProfile: "work",
		},
		SessionSettingsResolver: testTurnResolver(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)

	store, err := settings.Open(filepath.Join(t.TempDir(), "preferences.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	planCtx, execCtx := int64(256_000), int64(2_000_000)
	savedRoles := subagent.OrchestratorSettings{
		Enabled:     true,
		Planning:    subagent.RoleModel{Profile: "plan", Effort: "high", ContextWindow: &planCtx},
		Execution:   subagent.RoleModel{Profile: "work", Effort: "medium", ContextWindow: &execCtx},
		Subagent:    subagent.RoleModel{Profile: "work", Effort: "low"},
		AutoExecute: true,
	}
	prefs, err := store.WorkspaceDefaults(ws, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := prefs.SetRoles(subagent.OrchestratorSettings{}, savedRoles); err != nil {
		t.Fatal(err)
	}

	// Create a single-model session whose explicit context window is 1M.
	oneM := int64(1_000_000)
	singleSession, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetSessionSettings(ctx, singleSession.ID, core.SessionSettings{ModelProfile: "work", ContextWindow: &oneM}); err != nil {
		t.Fatal(err)
	}

	m := newTUIModel(c, nil, "")
	m.workspace = ws
	m.settingsStore = store
	if err := m.bindSessionRuntime(ctx, singleSession.ID); err != nil {
		t.Fatal(err)
	}
	defer m.runtime.Close(ctx)

	// Opening /orchestrator in the single-model session must seed from the remembered workspace roles.
	m.handleSlashCommand("/orchestrator")
	if m.orchestratorPicker == nil {
		t.Fatal("expected orchestrator picker to open")
	}
	d := m.orchestratorPicker.draft
	if d.Enabled {
		t.Fatal("expected draft Enabled=false when session has orchestrator off")
	}
	if d.Planning.Profile != "plan" || d.Planning.ContextWindow == nil || *d.Planning.ContextWindow != planCtx ||
		d.Execution.Profile != "work" || d.Execution.ContextWindow == nil || *d.Execution.ContextWindow != execCtx ||
		!d.AutoExecute {
		t.Fatalf("picker did not restore remembered orchestrator roles: %+v", d)
	}

	// Toggle AutoExecute off and save (enabling Orchestrator on this session).
	m.handleOrchestratorKey("down")
	m.handleOrchestratorKey("down")
	m.handleOrchestratorKey("down")
	m.handleOrchestratorKey("enter")
	m.handleOrchestratorKey("ctrl+s")
	if m.orchestratorPicker != nil {
		t.Fatal("expected picker to close after save")
	}
	if !m.orchestrator.Enabled || m.orchestrator.AutoExecute {
		t.Fatalf("expected Enabled=true and AutoExecute=false after toggle, got %+v", m.orchestrator)
	}
	if m.usage.contextWindow != execCtx {
		t.Fatalf("execution context window = %d, want %d (upward override over 1M)", m.usage.contextWindow, execCtx)
	}

	// applyUsageSnapshot with a prior 1M usage record must not clobber the role's 2M window.
	sess, err := c.GetSession(ctx, singleSession.ID)
	if err != nil {
		t.Fatal(err)
	}
	sess.UsageRequests = []core.UsageRecord{{AgentID: "lead", Purpose: core.UsagePurposeMain, ContextWindow: 1_000_000}}
	m.applyUsageSnapshot(sess)
	if m.usage.contextWindow != execCtx {
		t.Fatalf("applyUsageSnapshot overwrote role context window: got %d, want %d", m.usage.contextWindow, execCtx)
	}

	// Switching to Plan mode displays Planning role's 256K window; switching back restores 2M.
	m.togglePlanMode()
	if m.usage.contextWindow != planCtx {
		t.Fatalf("plan-mode context window = %d, want %d", m.usage.contextWindow, planCtx)
	}
	m.togglePlanMode()
	if m.usage.contextWindow != execCtx {
		t.Fatalf("execution-mode context window = %d, want %d", m.usage.contextWindow, execCtx)
	}

	// Verify workspace preference retained the updated AutoExecute=false as well.
	last, err := store.LastSessionSettings(ws)
	if err != nil {
		t.Fatal(err)
	}
	if last.Orchestrator.AutoExecute {
		t.Fatalf("expected persisted workspace AutoExecute=false, got %+v", last.Orchestrator)
	}
}

func TestOrchestratorModelPickFillsAndAutoUsesBuiltInContextWindow(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	c, err := core.New(core.Config{
		ProtocolAdapters: modeladapters.Adapters(),
		Workspace:        ws,
		ModelConfig: &publicmodel.Config{
			Providers: map[string]publicmodel.ProviderConfig{
				"host": {Protocol: "responses", BaseURL: "https://example.invalid"},
			},
			Profiles: map[string]publicmodel.ModelProfile{
				"big":   {Provider: "host", Model: "big-model", ContextWindow: 1_000_000},
				"small": {Provider: "host", Model: "small-model", ContextWindow: 272_000},
			},
			DefaultProfile: "big",
		},
		SessionSettingsResolver: testTurnResolver(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)

	oneM := int64(1_000_000)
	sess, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetSessionSettings(ctx, sess.ID, core.SessionSettings{ModelProfile: "big", ContextWindow: &oneM}); err != nil {
		t.Fatal(err)
	}

	m := newTUIModel(c, nil, "")
	m.workspace = ws
	if err := m.bindSessionRuntime(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	defer m.runtime.Close(ctx)

	m.handleSlashCommand("/orchestrator")
	p := m.orchestratorPicker
	if p == nil {
		t.Fatal("expected orchestrator picker")
	}
	// Switch Execution role model from "big" (1M) to "small" (272K).
	p.row, p.field = orchestratorRowExecution, orchestratorFieldModel
	m.handleOrchestratorKey("enter") // open model sub-picker
	for i := 0; i < len(p.picker.rows()); i++ {
		if opt, ok := p.picker.highlightedOption(); ok && opt.Profile == "small" {
			break
		}
		m.handleOrchestratorKey("down")
	}
	m.handleOrchestratorKey("enter") // pick "small"
	if p.draft.Execution.ContextWindow != nil {
		t.Fatalf("picking small model should keep Auto, got %v", p.draft.Execution.ContextWindow)
	}
	// Reset Context to Auto (nil) -> table label, slider default, and saved usage window must still be 272K (not 1M).
	p.field = orchestratorFieldContext
	m.handleOrchestratorKey("r")
	if p.draft.Execution.ContextWindow != nil {
		t.Fatalf("expected r to reset role ContextWindow to nil, got %v", p.draft.Execution.ContextWindow)
	}
	if label, muted := p.contextLabel(p.draft.Execution); label != "272K" || !muted {
		t.Fatalf("Auto label for small model = (%q, muted=%v), want (\"272K\", true)", label, muted)
	}
	spec, ok := p.textSliderSpec()
	if !ok || spec.DefaultValue != 272_000 {
		t.Fatalf("slider Auto default for small model = %+v ok=%v, want DefaultValue=272000", spec, ok)
	}
	m.handleOrchestratorKey("ctrl+s")
	if m.usage.contextWindow != 272_000 {
		t.Fatalf("saved Auto execution context window = %d, want 272000 (not stale 1M)", m.usage.contextWindow)
	}
}

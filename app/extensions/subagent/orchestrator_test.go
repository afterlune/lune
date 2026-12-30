package subagent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
)

func TestOrchestratorRejectsInvalidSettingsAndBudgets(t *testing.T) {
	profiles := map[string]core.ModelOption{
		"host": {Profile: "host", Provider: "p", Model: "m", ContextWindow: 100_000},
	}
	defaults := core.ContextDefaults{AutoCompact: true, AutoCompactThreshold: 0.8}
	role := RoleModel{Profile: "host"}
	zero := int64(0)
	negative := int64(-1)
	highRatio := 1.5
	zeroRatio := 0.0

	resolver := testResolver(t)
	for _, bad := range []RoleModel{
		{Profile: "missing"},
		{Profile: "host", Effort: "auto"},
		{Profile: "host", ContextWindow: &zero},
		{Profile: "host", ContextWindow: &negative},
		{Profile: "host", AutoCompactThreshold: &highRatio},
		{Profile: "host", AutoCompactThreshold: &zeroRatio},
	} {
		var settings core.SessionSettings
		if err := SetOrchestratorOnSession(&settings, OrchestratorSettings{
			Enabled: true, Planning: role, Execution: role, Subagent: bad,
		}); err != nil {
			t.Fatal(err)
		}
		if err := resolver.ValidateSessionSettings(settings, defaults, profiles); err == nil {
			t.Fatalf("accepted invalid role %+v", bad)
		}
	}
}

func TestOrchestratorResolvesRoleBudgetsAndCapsWindow(t *testing.T) {
	profiles := map[string]core.ModelOption{
		"plan":   {Profile: "plan", Provider: "p", Model: "planning-model", ContextWindow: 100_000},
		"work":   {Profile: "work", Provider: "p", Model: "work-model", ContextWindow: 200_000},
		"worker": {Profile: "worker", Provider: "p", Model: "worker-model", ContextWindow: 100_000},
	}
	autoCompact := true
	planThreshold := 0.85
	execThreshold := 0.6
	overWindow := int64(200_000)
	execWindow := int64(50_000)
	subWindow := int64(80_000)
	subOff := false
	defaults := core.ContextDefaults{AutoCompact: true, AutoCompactThreshold: 0.8}

	settings := core.SessionSettings{ModelProfile: "work", AutoCompact: &autoCompact, FastMode: true}
	if err := SetOrchestratorOnSession(&settings, OrchestratorSettings{
		Enabled:   true,
		Planning:  RoleModel{Profile: "plan", Effort: "high", ContextWindow: &overWindow, AutoCompactThreshold: &planThreshold},
		Execution: RoleModel{Profile: "work", Effort: "medium", ContextWindow: &execWindow, AutoCompactThreshold: &execThreshold},
		Subagent:  RoleModel{Profile: "worker", Effort: "minimal", ContextWindow: &subWindow, AutoCompact: &subOff},
	}); err != nil {
		t.Fatal(err)
	}

	resolver := testResolver(t)
	planned, err := resolver.ResolveTurnSettings(settings, core.TurnSettingsIntent{ExecutionRole: "planning"}, defaults, profiles)
	if err != nil {
		t.Fatal(err)
	}
	if !planned.EnforceContextBudget || planned.SessionSettings.ModelProfile != "plan" || planned.SessionSettings.ReasoningEffort != "high" || planned.SessionSettings.FastMode {
		t.Fatalf("planned = %+v", planned)
	}
	if got := defaults.WindowFor(profiles["plan"].ContextWindow, planned.SessionSettings.ContextWindow); got != 200_000 {
		t.Fatalf("overridden planning window = %d, want 200000", got)
	}
	if planned.SessionSettings.AutoCompactThreshold == nil || *planned.SessionSettings.AutoCompactThreshold != 0.85 {
		t.Fatalf("planning threshold = %v", planned.SessionSettings.AutoCompactThreshold)
	}

	executed, err := resolver.ResolveTurnSettings(settings, core.TurnSettingsIntent{}, defaults, profiles)
	if err != nil {
		t.Fatal(err)
	}
	if !executed.EnforceContextBudget || executed.SessionSettings.ModelProfile != "work" || executed.SessionSettings.ReasoningEffort != "medium" ||
		executed.SessionSettings.ContextWindow == nil || *executed.SessionSettings.ContextWindow != 50_000 ||
		executed.SessionSettings.AutoCompactThreshold == nil || *executed.SessionSettings.AutoCompactThreshold != 0.6 {
		t.Fatalf("executed = %+v", executed)
	}

	if _, err := resolver.ResolveTurnSettings(settings, core.TurnSettingsIntent{ModelOverride: "other"}, defaults, profiles); err == nil {
		t.Fatal("expected model override conflict error")
	}

	sub, ok, err := ResolveSubagentRole(settings, defaults, profiles)
	if err != nil || !ok {
		t.Fatalf("ResolveSubagentRole = %+v ok=%v err=%v", sub, ok, err)
	}
	if sub.Profile != "worker" || sub.Effort != "minimal" || sub.ContextWindow != 80_000 || sub.AutoCompact {
		t.Fatalf("subagent role = %+v", sub)
	}
}

func TestRoleBudgetSettingsAllowsUpwardAndDownwardOverride(t *testing.T) {
	profiles := map[string]core.ModelOption{
		"plan": {Profile: "plan", Provider: "p", Model: "planning-model", ContextWindow: 1_000_000},
		"work": {Profile: "work", Provider: "p", Model: "work-model", ContextWindow: 1_000_000},
	}
	defaults := core.ContextDefaults{AutoCompact: true, AutoCompactThreshold: 0.8}
	sessionWindow := int64(1_000_000)
	downWindow := int64(256_000)
	upWindow := int64(2_000_000)

	settings := core.SessionSettings{ModelProfile: "work", ContextWindow: &sessionWindow}
	if err := SetOrchestratorOnSession(&settings, OrchestratorSettings{
		Enabled:   true,
		Planning:  RoleModel{Profile: "plan", ContextWindow: &downWindow},
		Execution: RoleModel{Profile: "work", ContextWindow: &upWindow},
		Subagent:  RoleModel{Profile: "work", ContextWindow: &upWindow},
	}); err != nil {
		t.Fatal(err)
	}
	resolver := testResolver(t)
	planned, err := resolver.ResolveTurnSettings(settings, core.TurnSettingsIntent{ExecutionRole: "planning"}, defaults, profiles)
	if err != nil {
		t.Fatal(err)
	}
	if planned.SessionSettings.ContextWindow == nil || *planned.SessionSettings.ContextWindow != downWindow {
		t.Fatalf("planning window = %v, want %d", planned.SessionSettings.ContextWindow, downWindow)
	}
	executed, err := resolver.ResolveTurnSettings(settings, core.TurnSettingsIntent{}, defaults, profiles)
	if err != nil {
		t.Fatal(err)
	}
	if executed.SessionSettings.ContextWindow == nil || *executed.SessionSettings.ContextWindow != upWindow {
		t.Fatalf("execution window = %v, want %d (upward override over 1M session window)", executed.SessionSettings.ContextWindow, upWindow)
	}
	sub, ok, err := ResolveSubagentRole(settings, defaults, profiles)
	if err != nil || !ok || sub.ContextWindow != upWindow {
		t.Fatalf("subagent role = %+v ok=%v err=%v, want ContextWindow=%d", sub, ok, err, upWindow)
	}
}

func TestAutoRoleUsesModelCapacityInsteadOfSessionOneM(t *testing.T) {
	profiles := map[string]core.ModelOption{
		"small": {Profile: "small", Provider: "p", Model: "small-model", ContextWindow: 272_000},
		"big":   {Profile: "big", Provider: "p", Model: "big-model", ContextWindow: 1_000_000},
	}
	defaults := core.ContextDefaults{AutoCompact: true, AutoCompactThreshold: 0.8}
	sessionWindow := int64(1_000_000)

	settings := core.SessionSettings{ModelProfile: "big", ContextWindow: &sessionWindow}
	if err := SetOrchestratorOnSession(&settings, OrchestratorSettings{
		Enabled:   true,
		Planning:  RoleModel{Profile: "small"},
		Execution: RoleModel{Profile: "small"},
		Subagent:  RoleModel{Profile: "small"},
	}); err != nil {
		t.Fatal(err)
	}
	resolver := testResolver(t)
	executed, err := resolver.ResolveTurnSettings(settings, core.TurnSettingsIntent{}, defaults, profiles)
	if err != nil {
		t.Fatal(err)
	}
	if executed.SessionSettings.ContextWindow != nil {
		t.Fatalf("expected nil session override so WindowFor picks 272K role capacity, got %v", executed.SessionSettings.ContextWindow)
	}
	if got := defaults.WindowFor(profiles["small"].ContextWindow, executed.SessionSettings.ContextWindow); got != 272_000 {
		t.Fatalf("resolved execution window = %d, want 272000", got)
	}
	sub, ok, err := ResolveSubagentRole(settings, defaults, profiles)
	if err != nil || !ok || sub.ContextWindow != 272_000 {
		t.Fatalf("subagent role = %+v ok=%v err=%v, want ContextWindow=272000", sub, ok, err)
	}
}

type noopProvider struct{}

func (noopProvider) Name() string { return "host" }
func (noopProvider) CreateResponse(context.Context, model.ModelRequest, model.ModelProfile) (*model.ModelResponse, error) {
	return &model.ModelResponse{Status: "completed"}, nil
}

func (noopProvider) StreamResponse(_ context.Context, _ model.ModelRequest, _ model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	resp := &model.ModelResponse{Status: "completed"}
	if emit != nil {
		if err := emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: resp}); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

func TestOrchestratorWithCoreSessionSettingsPersistence(t *testing.T) {
	ctx := context.Background()
	c, err := core.New(core.Config{
		Workspace: t.TempDir(), StateDir: t.TempDir(),
		ModelConfig: &model.Config{
			Providers:      map[string]model.ProviderConfig{"host": {Protocol: model.ProtocolResponses}},
			Profiles:       map[string]model.ModelProfile{"plan": {Provider: "host", Model: "planning"}, "work": {Provider: "host", Model: "working"}},
			DefaultProfile: "work",
		},
		ModelProviders:          map[string]model.Provider{"host": noopProvider{}},
		SessionSettingsResolver: testResolver(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)

	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := OrchestratorSettings{
		Enabled:   true,
		Planning:  RoleModel{Profile: "plan", Effort: "high"},
		Execution: RoleModel{Profile: "work", Effort: "medium"},
		Subagent:  RoleModel{Profile: "work", Effort: "minimal"},
	}
	if err := SetOrchestratorOnSession(&saved.Settings, want); err != nil {
		t.Fatal(err)
	}
	if err := c.SetSessionSettings(ctx, saved.ID, saved.Settings); err != nil {
		t.Fatal(err)
	}
	reloaded, err := c.GetSession(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := OrchestratorFromSession(reloaded.Settings)
	if err != nil || got != want {
		t.Fatalf("round-tripped orchestrator = %+v, want %+v, err=%v", got, want, err)
	}

	// Clearing removes the extension key cleanly.
	if err := SetOrchestratorOnSession(&reloaded.Settings, OrchestratorSettings{}); err != nil {
		t.Fatal(err)
	}
	if reloaded.Settings.Extensions != nil {
		t.Fatalf("expected nil Extensions after clearing, got %#v", reloaded.Settings.Extensions)
	}
}

func TestOrchestratorResolverRejectsUnknownSessionExtensionKeys(t *testing.T) {
	resolver := testResolver(t)
	settings := core.SessionSettings{
		Extensions: map[string]json.RawMessage{
			"orchestratorr": json.RawMessage(`{"enabled":true}`),
		},
	}
	if err := resolver.ValidateSessionSettings(settings, core.ContextDefaults{}, nil); err == nil || !strings.Contains(err.Error(), `unknown session extension "orchestratorr"`) {
		t.Fatalf("expected unknown session extension error, got %v", err)
	}
	// Null values are ignored.
	settings.Extensions = map[string]json.RawMessage{
		"orchestratorr": json.RawMessage(`null`),
	}
	if err := resolver.ValidateSessionSettings(settings, core.ContextDefaults{}, nil); err != nil {
		t.Fatalf("expected null unknown extension to be ignored, got %v", err)
	}
}

func testResolver(t *testing.T) core.SessionSettingsResolver {
	t.Helper()
	resolver, err := core.ComposeSettings(Settings())
	if err != nil {
		t.Fatal(err)
	}
	return resolver
}

func TestRoleModelLimitsDoNotInheritSingleModel(t *testing.T) {
	s := core.SessionSettings{ContextWindow: new(int64(1000000)), MaxOutputTokens: new(int64(32000)), ReserveOutputTokens: new(int64(1024))}
	defaults := core.ContextDefaults{ContextWindow: 128000}
	profiles := map[string]core.ModelOption{"small": {Profile: "small", ContextWindow: 272000, MaxOutputTokens: 16000}, "auto": {Profile: "auto"}}
	o := OrchestratorSettings{Enabled: true, Planning: RoleModel{Profile: "auto"}, Execution: RoleModel{Profile: "small", MaxOutputTokens: new(int64(8192))}, Subagent: RoleModel{Profile: "small"}}
	if err := SetOrchestratorOnSession(&s, o); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		role           string
		window, output int64
	}{{"planning", 128000, 0}, {"execution", 272000, 8192}} {
		r, err := testResolver(t).ResolveTurnSettings(s, core.TurnSettingsIntent{ExecutionRole: tc.role}, defaults, profiles)
		if err != nil {
			t.Fatal(err)
		}
		b, err := defaults.Resolve(r.SessionSettings, profiles[r.SessionSettings.ModelProfile])
		if err != nil || b.ContextWindow != tc.window || b.MaxOutputTokens != tc.output || b.ReserveOutputTokens != 1024 {
			t.Fatal(tc.role, b, err)
		}
	}
	child, ok, err := ResolveSubagentRole(s, defaults, profiles)
	if err != nil || !ok || child.ContextWindow != 272000 || child.MaxOutputTokens != 16000 {
		t.Fatal(child, err)
	}
}

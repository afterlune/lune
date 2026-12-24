package bootstrap

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/extensions/subagent"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	"github.com/afterlune/lune/app/extensions/workflow/plan"
	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/tools"
)

func TestWorkflowSettingsComposition(t *testing.T) {
	var called bool
	resolver, err := WorkflowSettings(core.SettingsExtension{
		Key:      "inspect",
		TurnRole: func(raw json.RawMessage) (string, error) { called = true; return "planning", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	profiles := map[string]core.ModelOption{"p": {Profile: "p", Provider: "stub", Model: "x", ContextWindow: 4096}, "w": {Profile: "w", Provider: "stub", Model: "y", ContextWindow: 4096}}
	settings := core.SessionSettings{ModelProfile: "w", Extensions: map[string]json.RawMessage{plan.ExtensionKey: json.RawMessage(`{"preferred_permission_mode":"workspace"}`)}}
	if err := subagent.SetOrchestratorOnSession(&settings, subagent.OrchestratorSettings{Enabled: true, Planning: subagent.RoleModel{Profile: "p"}, Execution: subagent.RoleModel{Profile: "w"}, Subagent: subagent.RoleModel{Profile: "w"}}); err != nil {
		t.Fatal(err)
	}
	if err := resolver.ValidateSessionSettings(settings, core.ContextDefaults{}, profiles); err != nil {
		t.Fatal(err)
	}
	in := core.TurnSettingsIntent{Extensions: plan.TurnExtensions(true)}
	in.Extensions["inspect"] = json.RawMessage("{}")
	out, err := resolver.ResolveTurnSettings(settings, in, core.ContextDefaults{}, profiles)
	if err != nil || !called || out.SessionSettings.ModelProfile != "p" || !out.EnforceContextBudget || len(out.Extensions) != 2 || len(settings.Extensions) != 2 {
		t.Fatal(out, err)
	}
	in.Extensions[goals.ExtensionName] = json.RawMessage(`{"session_id":"s","id":"g","revision":1,"owned":true}`)
	if _, err := resolver.ResolveTurnSettings(settings, in, core.ContextDefaults{}, profiles); err == nil || !strings.Contains(err.Error(), "conflicting execution roles") {
		t.Fatal(err)
	}
}

func TestWorkflowSettingsRejectsUnownedAndConflictingFields(t *testing.T) {
	for _, e := range []core.SettingsExtension{plan.Settings(), {}, {Key: "another", ResolveTurn: subagent.Settings().ResolveTurn}} {
		if _, err := WorkflowSettings(e); err == nil {
			t.Fatalf("accepted conflicting settings %q", e.Key)
		}
	}
	resolver, err := WorkflowSettings()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"unknown", subagent.OrchestratorSessionKey, plan.ExtensionKey, goals.ExtensionName} {
		raw := map[string]json.RawMessage{name: json.RawMessage(`{"unexpected":true}`)}
		if err := resolver.ValidateSessionSettings(core.SessionSettings{Extensions: raw}, core.ContextDefaults{}, nil); err == nil {
			t.Fatalf("accepted session state for %q", name)
		}
		if _, err := resolver.ResolveTurnSettings(core.SessionSettings{}, core.TurnSettingsIntent{Extensions: raw}, core.ContextDefaults{}, nil); err == nil {
			t.Fatalf("accepted turn state for %q", name)
		}
	}
}

func TestBootstrapSettingsSlotAndReloadValidation(t *testing.T) {
	project, providers := testProjectWithProvider()
	cfg := Config{Config: core.Config{Workspace: t.TempDir(), StateDir: t.TempDir(), ProjectConfig: &project, ModelProviders: providers,
		Require: map[string][]ext.Capability{"session.settings": {"namespaced-settings"}}}}
	cfg.ExtensionConfigValidators = map[string]func(json.RawMessage) error{tools.ConfigKey: func(json.RawMessage) error { return nil }}
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatal("replaced built-in validator", err)
	}
	cfg.ExtensionConfigValidators = nil
	project.Extensions = map[string]json.RawMessage{tools.ConfigKey: json.RawMessage(`{"commandOutputMaxLines":8}`)}
	rt, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	project.Extensions[tools.ConfigKey] = json.RawMessage(`{"commandOutputMaxLines":11}`)
	project.Extensions[subagent.ConfigKey] = json.RawMessage(`{"maxDepth":-3}`)
	if _, err := rt.ReloadProjectConfig(t.Context(), project, ""); err == nil || rt.CommandOutputMaxLines() != 8 {
		t.Fatal("partial reload", err)
	}
	if _, err := New(cfg); err == nil {
		t.Fatal("invalid configuration survived startup")
	}
	delete(project.Extensions, subagent.ConfigKey)
	if _, err := rt.ReloadProjectConfig(t.Context(), project, ""); err != nil || rt.CommandOutputMaxLines() != 11 {
		t.Fatal("valid reload", err)
	}
}

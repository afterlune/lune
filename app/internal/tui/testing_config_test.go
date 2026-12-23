package tui

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"testing"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/extensions/subagent"
	workflowplan "github.com/afterlune/lune/app/extensions/workflow/plan"
)

// loadTUITestProject passes a fixture config explicitly to Core. Core itself
// never discovers config.json from the workspace.
func loadTUITestProject(t *testing.T, workspace string) *core.ProjectConfig {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(workspace, "config.json"))
	if err != nil {
		t.Fatalf("read test project config: %v", err)
	}
	project := core.DefaultProjectConfig()
	if err := json.Unmarshal(data, &project); err != nil {
		t.Fatalf("decode test project config: %v", err)
	}
	return &project
}

type testTurnResolver struct {
	subagent.OrchestratorResolver
}

func (testTurnResolver) ValidateSessionSettings(settings core.SessionSettings, defaults core.ContextDefaults, profiles map[string]core.ModelOption) error {
	if err := workflowplan.ValidateSessionExtensions(settings.Extensions); err != nil {
		return err
	}
	subagentSettings := settings
	if len(settings.Extensions) > 0 {
		subagentSettings.Extensions = maps.Clone(settings.Extensions)
		delete(subagentSettings.Extensions, workflowplan.ExtensionKey)
	}
	return (subagent.OrchestratorResolver{}).ValidateSessionSettings(subagentSettings, defaults, profiles)
}

func (testTurnResolver) ResolveTurnSettings(settings core.SessionSettings, intent core.TurnSettingsIntent, defaults core.ContextDefaults, profiles map[string]core.ModelOption) (core.ResolvedTurnSettings, error) {
	if workflowplan.IsActive(intent.Extensions) && intent.ExecutionRole == "" {
		intent.ExecutionRole = "planning"
	}
	return (subagent.OrchestratorResolver{}).ResolveTurnSettings(settings, intent, defaults, profiles)
}

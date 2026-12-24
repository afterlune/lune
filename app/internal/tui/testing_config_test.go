package tui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/afterlune/lune/app/internal/bootstrap"
	core "github.com/afterlune/lune/app/internal/host"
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

func testTurnResolver(t *testing.T) core.SessionSettingsResolver {
	t.Helper()
	resolver, err := bootstrap.WorkflowSettings()
	if err != nil {
		t.Fatal(err)
	}
	return resolver
}

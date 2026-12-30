package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	modeladapters "github.com/afterlune/lune/app/adapters/model"
	sqlite "github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	workspacefs "github.com/afterlune/lune/app/extensions/workspace"
	core "github.com/afterlune/lune/app/internal/host"
)

func newTestCoreClient(t *testing.T) *core.Core {
	t.Helper()
	tmpDir := t.TempDir()
	projectConfig := `{"models":{"providers":{"host":{"protocol":"responses","baseURL":"https://example.invalid","apiKey":"test-key"}},"profiles":{"primary":{"provider":"host","model":"test-model"}},"defaultProfile":"primary"},"runtime":{}}`
	if err := os.WriteFile(filepath.Join(tmpDir, "config.json"), []byte(projectConfig), 0600); err != nil {
		t.Fatal(err)
	}
	stateDir, err := workspacefs.StateDir(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	sqlStore, err := sqlite.Open(context.Background(), stateDir, sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = sqlStore.Close()
	})
	client, err := core.New(core.Config{
		Workspace:        tmpDir,
		StateDir:         stateDir,
		ProjectConfig:    loadTUITestProject(t, tmpDir),
		SessionStore:     sqlStore.Session(),
		LeaseGuard:       sqlStore,
		ProtocolAdapters: modeladapters.Adapters(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = client.Close(context.Background())
	})
	return client
}

func TestTUIGoalPlanModeRestrictions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	client := newTestCoreClient(t)
	m := newTUIModel(client, nil, "test-sess")
	m.planMode = true

	// Creating a goal in plan mode should be blocked.
	m.handleSlashCommand("/goal Do something")
	lastSys := m.entries[len(m.entries)-1].Text
	if !strings.Contains(lastSys, "Exit Plan mode before starting or changing a goal.") {
		t.Fatalf("expected plan mode warning, got: %s", lastSys)
	}

	// But showing or pausing or clearing goal opens the interactive goal panel cleanly
	m.handleSlashCommand("/goal")
	if m.modals.goal == nil {
		t.Fatal("expected /goal to open interactive goal modal")
	}
	view := renderGoalModal(m, 80)
	if !strings.Contains(view, "Exit Plan mode before starting a goal.") {
		t.Fatalf("expected plan mode read-only note in goal modal, got: %s", view)
	}
	m.modals.close()
}

func TestTUIGoalEditPrefill(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	client := newTestCoreClient(t)
	m := newTUIModel(client, nil, "test-sess")
	m.run.goal = &goals.Goal{
		ID:        "goal-1",
		Status:    goals.StatusPaused,
		Objective: "Refactor database models",
	}

	m.handleSlashCommand("/goal edit")
	composerVal := m.input.composer.Value()
	expected := "/goal edit Refactor database models"
	if composerVal != expected {
		t.Fatalf("composer value = %q, want %q", composerVal, expected)
	}

	// Active goal should disallow editing
	m.run.goal.Status = goals.StatusActive
	m.handleSlashCommand("/goal edit")
	lastSys := m.entries[len(m.entries)-1].Text
	if !strings.Contains(lastSys, "Pause the goal before editing it.") {
		t.Fatalf("expected pause warning, got: %s", lastSys)
	}
}

func TestTUIGoalFooter(t *testing.T) {
	m := newTUIModel(nil, nil, "test-sess")
	if footer := m.goalFooter(); footer != "" {
		t.Fatalf("expected empty footer when no goal, got: %s", footer)
	}

	budget := int64(100000)
	m.run.goal = &goals.Goal{
		ID:          "goal-1",
		Status:      goals.StatusActive,
		TokensUsed:  15000,
		TokenBudget: &budget,
	}

	footer := m.goalFooter()
	if !strings.Contains(footer, "goal active") || !strings.Contains(footer, "15k/100k") || !strings.Contains(footer, "/goal") {
		t.Fatalf("unexpected footer: %s", footer)
	}

	// When running and task matches goal ID
	m.run.processing = true
	footer = m.goalFooter()
	if !strings.Contains(footer, "esc to pause") {
		t.Fatalf("expected 'esc to pause' in running footer, got: %s", footer)
	}
}

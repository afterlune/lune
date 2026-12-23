package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	workflowplan "github.com/afterlune/lune/app/extensions/workflow/plan"
	core "github.com/afterlune/lune/app/internal/host"
)

func TestPermissionPresetsReadsPlanExtensionAndSessionOverride(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	directory := filepath.Join(home, ".lune")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	config := `{"runtime":{"permissions":{"normal":"full-access"}},"extensions":{"lune.workflow.plan":{"preferredPermissionMode":"read-only"}}}`
	if err := os.WriteFile(filepath.Join(directory, "config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	normal, planMode := PermissionPresets(core.SessionSettings{})
	if normal != core.PermissionFullAccess || planMode != core.PermissionReadOnly {
		t.Fatalf("presets = %q/%q, want full-access/read-only", normal, planMode)
	}
	extensions, err := workflowplan.SetPreferredPermissionMode(nil, core.PermissionWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	_, planMode = PermissionPresets(core.SessionSettings{Extensions: extensions})
	if planMode != core.PermissionWorkspace {
		t.Fatalf("session Plan preference = %q, want workspace", planMode)
	}
}

func TestWebConfigMovesLegacyPlanPermissionIntoExtension(t *testing.T) {
	document := map[string]any{
		"runtime": map[string]any{"permissions": map[string]any{"normal": "workspace", "plan": "read-only"}},
	}
	project, _, err := validateMergedWebProject(document)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := workflowplan.DecodeConfig(project.Extensions[workflowplan.ConfigKey])
	if err != nil || cfg.PreferredPermissionMode != core.PermissionReadOnly {
		t.Fatalf("normalized Plan config = %#v, error=%v", cfg, err)
	}
	raw, _ := json.Marshal(project.Runtime.Permissions)
	if string(raw) != `{"normal":"workspace"}` {
		t.Fatalf("Core runtime permissions still expose Plan: %s", raw)
	}
}

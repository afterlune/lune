package app

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/modelauth"
	"github.com/afterlune/lune/app/internal/settings"
)

func TestTerminalModelSetupAndExistingConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "legacy"))
	t.Setenv("APPDATA", filepath.Join(home, "legacy"))
	configDirectory, err := settings.UserSettingsDirectory()
	if err != nil {
		t.Fatal(err)
	}
	store, err := settings.OpenUser()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var stdout, stderr bytes.Buffer
	service := webWorkspaces{store: store, accounts: modelauth.New(store), diagnostics: &stderr}
	if _, ready, err := service.projectFor(home); ready || err != nil {
		t.Fatalf("fresh install: ready=%v err=%v", ready, err)
	}
	stdin, err := os.CreateTemp(t.TempDir(), "empty")
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	err = RunWithStreams([]string{"first prompt"}, stdin, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "use /login") {
		t.Fatalf("expected noninteractive setup guidance, got %v", err)
	}
	if err := os.MkdirAll(configDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(configDirectory, "config.json")
	template := `{"models":{"providers":{"preset":{"protocol":"responses","baseURL":"https://api.openai.com/v1","apiKey":""}},"profiles":{"default":{"provider":"preset","model":"fixture"}},"defaultProfile":"default"},"runtime":{}}`
	if err := os.WriteFile(path, []byte(template), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ready, err := service.projectFor(home); ready || err != nil {
		t.Fatalf("empty template: ready=%v err=%v", ready, err)
	}

	t.Setenv("LUNE_TEST_TERMINAL_MODEL_KEY", "fixture-api-key")
	personal := strings.Replace(template, `"apiKey":""`, `"apiKeyEnv":"LUNE_TEST_TERMINAL_MODEL_KEY"`, 1)
	if err := os.WriteFile(path, []byte(personal), 0600); err != nil {
		t.Fatal(err)
	}
	project, ready, err := service.projectFor(home)
	if err != nil || !ready || project.Models.DefaultProfile != "default" ||
		project.Models.Providers["preset"].APIKey != "fixture-api-key" {
		t.Fatalf("existing configuration was not preserved: ready=%v err=%v", ready, err)
	}

	contents, err := os.ReadFile(path)
	if err != nil || bytes.Contains(contents, []byte("fixture-api-key")) {
		t.Fatal("environment key was persisted")
	}

	if err := os.WriteFile(path, []byte("{malformed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.projectFor(home); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("existing broken configuration should report a parse error: %v", err)
	}
}

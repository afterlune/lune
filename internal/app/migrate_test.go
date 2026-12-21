package app

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/preset/coding"
)

func TestMigrationCommandDoesNotRequireProviderOrStdin(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "execution-format"), []byte("4\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := RunWithStreams([]string{"migrate", "--state-dir", dir}, nil, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "already current") {
		t.Fatalf("output=%q", stdout.String())
	}
}

func TestMigrationCommandRequiresExplicitDirectory(t *testing.T) {
	for _, args := range [][]string{{"migrate"}, {"migrate", "--state-dir", t.TempDir(), "unexpected"}} {
		if err := RunWithStreams(args, nil, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestMigrateConfigFileMovesLegacyFieldsAndCreatesBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	legacy := `{
  "models": {
    "providers": {"p": {"protocol": "responses", "baseURL": "https://example.test", "apiKey": "k"}},
    "profiles": {"main": {"provider": "p", "model": "m"}},
    "defaultProfile": "main"
  },
  "runtime": {
    "autoCompact": true,
    "maxTeamChildrenPerAgent": 3,
    "maxTeamDepth": 2,
    "commandOutputMaxLines": 150
  },
  "mcpServers": {
    "docs": {"transport": "stdio", "command": "docs-mcp"}
  }
}
`
	if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := runMigration([]string{"--config", path}, &stdout, &stderr); err != nil {
		t.Fatalf("runMigration --config: %v", err)
	}
	if !strings.Contains(stdout.String(), "migrated to extensions format") {
		t.Fatalf("unexpected stdout: %s", stdout.String())
	}
	backupBytes, err := os.ReadFile(path + ".bak")
	if err != nil || string(backupBytes) != legacy {
		t.Fatalf("backup mismatch: err=%v data=%q", err, backupBytes)
	}
	migratedBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.CheckLegacyProjectConfig(migratedBytes, path); err != nil {
		t.Fatalf("migrated config still has legacy fields: %v", err)
	}
	var project core.ProjectConfig
	if err := json.Unmarshal(migratedBytes, &project); err != nil {
		t.Fatalf("unmarshal migrated config: %v", err)
	}
	if err := project.Validate(); err != nil {
		t.Fatalf("validate migrated project: %v", err)
	}
	if err := coding.ValidateProjectExtensions(project); err != nil {
		t.Fatalf("validate migrated extensions: %v", err)
	}
	teamCfg, err := coding.TeamConfigFromProject(project)
	if err != nil || teamCfg.MaxChildrenPerAgent != 3 || teamCfg.MaxDepth != 2 {
		t.Fatalf("teamCfg = %+v err=%v", teamCfg, err)
	}
	codingCfg, err := coding.CodingConfigFromProject(project)
	if err != nil || codingCfg.CommandOutputMaxLines != 150 {
		t.Fatalf("codingCfg = %+v err=%v", codingCfg, err)
	}
	servers, err := coding.MCPServersFromProject(project)
	if err != nil || len(servers) != 1 || servers["docs"].Command != "docs-mcp" {
		t.Fatalf("servers = %+v err=%v", servers, err)
	}

	// Running migration again is a no-op.
	if _, changed, err := migrateConfigFile(path); err != nil || changed {
		t.Fatalf("repeat migrate = changed=%v err=%v", changed, err)
	}
}

func TestMigrateConfigFileFailsOnConflict(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	data := `{
  "models": {"providers": {}, "profiles": {}, "defaultProfile": ""},
  "runtime": {},
  "mcpServers": {"a": {"transport": "stdio", "command": "x"}},
  "extensions": {"mcp": {"b": {"transport": "stdio", "command": "y"}}}
}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := migrateConfigFile(path); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("expected conflict error, got %v", err)
	}
}

package settings

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func migrationTestHome(t *testing.T) (home string, legacy string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", filepath.Join(home, "legacy"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "legacy"))
	configDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	legacy = filepath.Join(configDir, "lune")
	if err := os.MkdirAll(legacy, 0700); err != nil {
		t.Fatal(err)
	}
	return home, legacy
}

func TestMigrateUserDataPreservesOAuthAndSettings(t *testing.T) {
	home, legacy := migrationTestHome(t)
	ctx := context.Background()
	old, err := Open(filepath.Join(legacy, "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if err := old.SaveTUITheme("dark"); err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	if err := old.TouchWorkspace(project); err != nil {
		t.Fatal(err)
	}

	const fixture = `{"token":"test-access","refresh":"test-refresh"}`
	if runtime.GOOS == "windows" {
		if err := old.EditModelAccount(ctx, "chatgpt-test", func([]byte) ([]byte, error) { return []byte(fixture), nil }); err != nil {
			t.Fatal(err)
		}
	} else {
		const ref = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		if err := old.writeModelCredentialFile(ref, []byte(fixture)); err != nil {
			t.Fatal(err)
		}
		if _, err := old.db.ExecContext(ctx, modelAccountUpsert, "chatgpt-test", "file", []byte(ref)); err != nil {
			t.Fatal(err)
		}
	}
	web := filepath.Join(home, ".local", "share", "lune", "web-host")
	if err := os.MkdirAll(web, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(web, "access.token"), []byte("web-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := CheckUserDataMigration(); err == nil || !strings.Contains(err.Error(), "migrate --user-data") {
		t.Fatalf("migration reminder = %v", err)
	}
	// Keep the fixture connection open to exercise a snapshot with a WAL.
	target, err := MigrateUserData(ctx)
	if err != nil || target != filepath.Join(home, ".lune") {
		t.Fatalf("migration target = %q, %v", target, err)
	}
	if err := CheckUserDataMigration(); err != nil {
		t.Fatal(err)
	}
	exampleConfig, err := os.ReadFile(filepath.Join("..", "..", "config.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		filepath.Join(target, "config.json"):              string(exampleConfig),
		filepath.Join(target, "web-host", "access.token"): "web-fixture",
		filepath.Join(web, "access.token"):                "web-fixture",
	} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("unexpected file at %s: %v", path, err)
		}
	}
	migrated, err := OpenUser()
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	if got, ok, err := migrated.TUITheme(); err != nil || !ok || got != "dark" {
		t.Fatalf("theme = %q, %v, %v", got, ok, err)
	}
	if items, err := migrated.RecentWorkspaces(); err != nil || len(items) != 1 || items[0].Path != project {
		t.Fatalf("recent workspaces = %v, %v", items, err)
	}
	for _, store := range []*Store{old, migrated} {
		if err := store.EditModelAccount(ctx, "chatgpt-test", func(previous []byte) ([]byte, error) {
			if string(previous) != fixture {
				t.Fatal("OAuth credential could not be restored")
			}
			return previous, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMigrateUserDataRetriesAfterFailureAndPreservesConfig(t *testing.T) {
	home, legacy := migrationTestHome(t)
	const original = "{\n  \"runtime\": {}\n}\n"
	source := filepath.Join(legacy, "config.json")
	if err := os.WriteFile(source, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(home, ".lune")
	badDB := filepath.Join(legacy, "settings.db")
	if err := os.WriteFile(badDB, []byte("not a database"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateUserData(context.Background()); err == nil {
		t.Fatal("migration succeeded with a corrupt source database")
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an incomplete migration was published: %v", err)
	}
	if err := os.Remove(badDB); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(target, "config.json")
	if err := os.WriteFile(config, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateUserData(context.Background()); err == nil || !strings.Contains(err.Error(), config) {
		t.Fatalf("conflicting destination = %v", err)
	}
	if got, err := os.ReadFile(config); err != nil || string(got) != "existing" {
		t.Fatalf("existing config was overwritten: %v", err)
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateUserData(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{source, config} {
		if got, err := os.ReadFile(path); err != nil || string(got) != original {
			t.Fatalf("config at %s was changed: %v", path, err)
		}
	}
}

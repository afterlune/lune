package settings

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSchemaInitializationIsAtomic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// A late CREATE INDEX must fail without publishing earlier tables.
	if _, err = db.Exec("CREATE TABLE workspaces (id TEXT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	if store, err := Open(path); err == nil {
		store.Close()
		t.Fatal("accepted invalid workspace schema")
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='model_accounts'").Scan(&n); err != nil || n != 0 {
		t.Fatal("partially committed schema", n, err)
	}
}

func TestOpenConfiguresConcurrentAccessPragmas(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	var busyTimeout int
	if err := store.db.QueryRow(`PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil {
		t.Fatalf("read busy_timeout: %v", err)
	}
	if busyTimeout != 5000 {
		t.Fatalf("busy_timeout = %d, want 5000", busyTimeout)
	}

	var journalMode string
	if err := store.db.QueryRow(`PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		t.Fatalf("read journal_mode: %v", err)
	}
	if journalMode != "wal" && journalMode != "WAL" {
		t.Fatalf("journal_mode = %q, want wal", journalMode)
	}
}

// TestTwoStoresWriteTheSameDatabase keeps multiple TUI/CLI processes from
// failing when sharing settings.db concurrently.
func TestTwoStoresWriteTheSameDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.db")
	first, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	for index := 0; index < 20; index++ {
		if err := first.saveSetting("shared.key", "first"); err != nil {
			t.Fatalf("first writer: %v", err)
		}
		if err := second.saveSetting("shared.key", "second"); err != nil {
			t.Fatalf("second writer: %v", err)
		}
	}
	if value, ok, err := first.setting("shared.key"); err != nil || !ok || value != "second" {
		t.Fatalf("setting() = %q, %v, %v", value, ok, err)
	}
}

func TestStorePersistsRecentWorkspace(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	workspace := t.TempDir()
	if err := store.TouchWorkspace(workspace); err != nil {
		t.Fatal(err)
	}
	recent, err := store.RecentWorkspaces()
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 1 || recent[0].Path != workspace {
		t.Fatalf("RecentWorkspaces() = %#v", recent)
	}
}

func TestStoreTUIThemeIsPersistent(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if _, found, err := store.TUITheme(); err != nil || found {
		t.Fatalf("TUITheme() = found %v, err %v; want no saved value", found, err)
	}
	if err := store.SaveTUITheme("light"); err != nil {
		t.Fatal(err)
	}
	if mode, found, err := store.TUITheme(); err != nil || !found || mode != "light" {
		t.Fatalf("TUITheme() = %q, found %v, err %v; want light", mode, found, err)
	}
	if err := store.SaveTUITheme("sepia"); err == nil {
		t.Fatal("SaveTUITheme accepted an invalid mode")
	}
}

func TestStorePersistsCommandToolchains(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	workspace := t.TempDir()
	if _, found, err := store.LoadWorkspaceCommandToolchainPaths(workspace); err != nil || found {
		t.Fatalf("LoadWorkspaceCommandToolchainPaths() = found %v, err %v; want false", found, err)
	}
	want := []string{filepath.Join(workspace, "go"), filepath.Join(workspace, "git")}
	if err := store.SaveWorkspaceCommandToolchainPaths(workspace, want); err != nil {
		t.Fatal(err)
	}
	got, found, err := store.LoadWorkspaceCommandToolchainPaths(workspace)
	if err != nil || !found || !reflect.DeepEqual(got, want) {
		t.Fatalf("LoadWorkspaceCommandToolchainPaths() = (%#v, %v, %v); want (%#v, true, nil)", got, found, err, want)
	}
}

func TestToolchainInitializationPreservesExplicitGrants(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ws := t.TempDir()
	detected := []string{filepath.Join(ws, "go")}
	check := func(want []string) {
		t.Helper()
		got, err := store.InitializeWorkspaceCommandToolchainPaths(ws, detected)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatal("wrong effective grants", got, err)
		}
		saved, ok, err := store.LoadWorkspaceCommandToolchainPaths(ws)
		if err != nil || !ok || !reflect.DeepEqual(saved, want) {
			t.Fatal("wrong saved grants", saved, err)
		}
	}
	check(detected)
	for _, want := range [][]string{{}, {filepath.Join(ws, "manual")}} {
		if err := store.SaveWorkspaceCommandToolchainPaths(ws, want); err != nil {
			t.Fatal(err)
		}
		check(want)
	}
}

func TestToolchainInitializationRacesExplicitEmptyGrants(t *testing.T) {
	db := filepath.Join(t.TempDir(), "settings.db")
	first, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	ws := t.TempDir()
	done := make(chan error, 1)
	go func() {
		_, err := first.InitializeWorkspaceCommandToolchainPaths(ws, []string{filepath.Join(ws, "detected")})
		done <- err
	}()
	saveErr := second.SaveWorkspaceCommandToolchainPaths(ws, []string{})
	if err := errors.Join(saveErr, <-done); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := first.LoadWorkspaceCommandToolchainPaths(ws); err != nil || !ok || len(got) != 0 {
		t.Fatalf("explicit empty grant set lost: %v, %v, %v", got, ok, err)
	}
}

type rejectingToolchains struct {
	check func([]string)
}

func (rejectingToolchains) CommandToolchainPaths() []string { return nil }
func (c rejectingToolchains) SetCommandToolchainPaths(paths []string) error {
	c.check(paths)
	return errors.New("activation failed")
}

func TestToolchainRefreshCommitsBeforeActivation(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ws := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	if _, err := store.RefreshToolchains(ws, nil); err == nil {
		t.Fatal("accepted missing controller")
	}
	if _, found, err := store.LoadWorkspaceCommandToolchainPaths(ws); err != nil || found {
		t.Fatalf("saved grants without a controller: found=%t err=%v", found, err)
	}
	ctl := rejectingToolchains{check: func(paths []string) {
		got, found, err := store.LoadWorkspaceCommandToolchainPaths(ws)
		if err != nil || !found || !reflect.DeepEqual(paths, got) {
			t.Fatalf("saved grants at activation = %v, %t, %v, want %v", got, found, err, paths)
		}
	}}
	if _, err := store.RefreshToolchains(ws, ctl); err == nil || !strings.Contains(err.Error(), "Saved toolchains") || !strings.Contains(err.Error(), "activation failed") {
		t.Fatalf("refresh did not distinguish a failed activation: %v", err)
	}
}

func TestStorePersistsWorkspacePermissionMode(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	workspace := t.TempDir()
	if _, found, err := store.LoadWorkspacePermissionMode(workspace); err != nil || found {
		t.Fatalf("LoadWorkspacePermissionMode() = found %v, err %v; want false", found, err)
	}
	if err := store.SaveWorkspacePermissionMode(workspace, "workspace"); err != nil {
		t.Fatal(err)
	}
	if mode, found, err := store.LoadWorkspacePermissionMode(workspace); err != nil || !found || mode != "workspace" {
		t.Fatalf("LoadWorkspacePermissionMode() = %q, %v, %v; want workspace", mode, found, err)
	}
	if err := store.SaveWorkspacePermissionMode(workspace, "auto"); err == nil {
		t.Fatal("SaveWorkspacePermissionMode accepted retired auto mode")
	}
	if err := store.SaveWorkspacePermissionMode(workspace, "invalid-mode"); err == nil {
		t.Fatal("SaveWorkspacePermissionMode accepted an invalid mode")
	}
	// Persisted selections from removed modes are ignored.
	key, err := workspaceAuthorizationKey(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.saveSetting(workspacePermissionKeyPrefix+key, "auto"); err != nil {
		t.Fatal(err)
	}
	if mode, found, err := store.LoadWorkspacePermissionMode(workspace); err != nil || found || mode != "" {
		t.Fatalf("removed auto LoadWorkspacePermissionMode() = %q, %v, %v; want empty/not-found", mode, found, err)
	}
}

func TestRecreatedWorkspaceInvalidatesSavedPermissionsAndToolchains(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	workspace := filepath.Join(t.TempDir(), "project")
	if err := os.MkdirAll(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveWorkspacePermissionMode(workspace, "full-access"); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveWorkspaceCommandToolchainPaths(workspace, []string{"/opt/bin"}); err != nil {
		t.Fatal(err)
	}
	if mode, found, err := store.LoadWorkspacePermissionMode(workspace); err != nil || !found || mode != "full-access" {
		t.Fatalf("initial permission mode = %q, %v, %v", mode, found, err)
	}
	if err := os.RemoveAll(workspace); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	if mode, found, err := store.LoadWorkspacePermissionMode(workspace); err != nil || found || mode != "" {
		t.Fatalf("recreated workspace inherited permission mode = %q, %v, %v", mode, found, err)
	}
	if paths, found, err := store.LoadWorkspaceCommandToolchainPaths(workspace); err != nil || found || len(paths) != 0 {
		t.Fatalf("recreated workspace inherited toolchains = %v, %v, %v", paths, found, err)
	}
}

func TestWorkspaceAuthorizationFailsClosedWhenIdentityIsUnavailable(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	missing := filepath.Join(t.TempDir(), "missing")
	if _, found, err := store.LoadWorkspacePermissionMode(missing); err == nil || found {
		t.Fatalf("LoadWorkspacePermissionMode on missing workspace = found=%v err=%v, want identity error", found, err)
	}
	if err := store.SaveWorkspacePermissionMode(missing, "full-access"); err == nil {
		t.Fatal("SaveWorkspacePermissionMode persisted a path-only fallback")
	}
}

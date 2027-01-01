package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	"github.com/afterlune/lune/app/extensions/workspace"
	"github.com/afterlune/lune/app/internal/settings"
)

func TestTasksSurviveUnreadableWorkspace(t *testing.T) {
	writeUserProjectConfigForTest(t, "{}")
	store, err := settings.OpenUser()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	h := LocalHost{ctx: t.Context(), spaces: &workspaceHost{store: store}}
	healthy, err := store.EnsureWorkspace(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	state, err := workspace.StateDir(healthy.Path)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.Open(t.Context(), state, sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := db.Session()
	if err = s.Create(t.Context(), session.Snapshot{ID: "session", Workspace: healthy.Path, Data: []byte(`{"title":"healthy task"}`)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.EnqueueTurn(t.Context(), session.QueuedTurn{SessionID: "session", QueueID: "queued", ExecutionID: "execution", Request: []byte("{}")}, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	broken, err := store.EnsureWorkspace(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	bad, err := workspace.StateDir(broken.Path)
	if err != nil {
		t.Fatal(err)
	}
	// A directory where the unopened workspace expects a database file.
	if err := os.MkdirAll(filepath.Join(bad, sqlite.DatabaseFile), 0700); err != nil {
		t.Fatal(err)
	}
	rows, err := h.Tasks(t.Context())
	if err == nil || !strings.Contains(err.Error(), broken.Path) || len(rows) != 1 || rows[0].Title != "healthy task" || rows[0].Status != "queued" {
		t.Fatalf("expected one usable row and one workspace warning, got %d rows, %v", len(rows), err)
	}
	if err = store.CloseWorkspace(broken.ID); err != nil {
		t.Fatal(err)
	}
	rows, err = h.Tasks(t.Context())
	if err != nil || len(rows) != 1 {
		t.Fatal("warning survived removal", err)
	}
}

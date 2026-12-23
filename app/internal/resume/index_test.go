package resume

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/afterlune/lune/app/adapters/storage/sqlite/stateformat"
	"os"
	"path/filepath"
	"strings"
	"testing"

	workspacefs "github.com/afterlune/lune/app/extensions/workspace"
)

func TestIndexAcrossKnownWorkspaces(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	var first string
	for i := range 15 {
		path := filepath.Join(home, fmt.Sprintf("工作区%d", i))
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		canonical, err := workspacefs.CanonicalPath(path)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = canonical
		}
		stateDir, err := workspacefs.StateDir(canonical)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", filepath.Join(stateDir, stateformat.DatabaseFile))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(`CREATE TABLE sessions(id TEXT,workspace TEXT,updated_at INTEGER,data TEXT)`); err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(`INSERT INTO sessions VALUES ('same',?,?,'{"title":"共享"}'),('hidden',?,99,'{"archived":true}')`, canonical, i, canonical); err != nil {
			t.Fatal(err)
		}
		db.Close()
	}

	// Corrupt DB under ~/.lune/workspaces must be counted as skipped.
	bad := t.TempDir()
	badStateDir, err := workspacefs.StateDir(bad)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(badStateDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badStateDir, stateformat.DatabaseFile), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(first, ".lune")); !os.IsNotExist(err) {
		t.Fatalf("unexpected .lune directory in workspace: %v", err)
	}
	// No settings.db exists at all: discovery must come directly from ~/.lune/workspaces/.
	if _, err := os.Stat(filepath.Join(home, ".lune", "settings.db")); !os.IsNotExist(err) {
		t.Fatalf("expected no settings.db dependency, got err=%v", err)
	}

	items, n, err := List(context.Background(), first, true)
	if err != nil || len(items) != 15 || n != 1 {
		t.Fatalf("got %d items, skipped %d: %v", len(items), n, err)
	}
	if items[14].Workspace != first || items[0].UpdatedAt.UnixNano() != 14 || items[0].Title != "共享" {
		t.Fatalf("incorrect metadata or order: first=%+v last=%+v", items[0], items[14])
	}
	if _, err := Resolve(items, "same"); err == nil || !strings.Contains(err.Error(), "工作区14") {
		t.Fatal(err)
	}
	local, n, err := List(context.Background(), first, false)
	if err != nil || len(local) != 1 || n != 0 {
		t.Fatalf("local got %d items, skipped %d: %v", len(local), n, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := List(ctx, first, true); err != context.Canceled {
		t.Fatalf("canceled List err = %v, want context.Canceled", err)
	}
}

func TestResumeFindsSessionsAcrossSymlinkAndRealWorkspace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	realDir := filepath.Join(t.TempDir(), "project")
	if err := os.MkdirAll(realDir, 0700); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(t.TempDir(), "project-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	canonical, err := workspacefs.CanonicalPath(realDir)
	if err != nil {
		t.Fatal(err)
	}
	stateDir, err := workspacefs.StateDir(linkDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(stateDir, stateformat.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`CREATE TABLE sessions(id TEXT,workspace TEXT,updated_at INTEGER,data TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO sessions VALUES ('sym-1',?,42,'{"title":"Symlink session"}')`, canonical); err != nil {
		t.Fatal(err)
	}
	db.Close()

	for _, tc := range []struct {
		name string
		dir  string
		all  bool
	}{
		{"link local", linkDir, false},
		{"real local", realDir, false},
		{"all without settings", t.TempDir(), true},
	} {
		items, skipped, err := List(context.Background(), tc.dir, tc.all)
		if err != nil || skipped != 0 || len(items) != 1 || items[0].ID != "sym-1" || items[0].Workspace != canonical {
			t.Fatalf("%s: items=%+v skipped=%d err=%v", tc.name, items, skipped, err)
		}
	}
}

package resume

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afterlune/lune/internal/settings"
)

func TestIndexAcrossKnownWorkspaces(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	store, err := settings.OpenUser()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var first string
	for i := range 15 {
		path := filepath.Join(home, fmt.Sprintf("工作区 %d", i))
		if i == 0 {
			first = path
		}
		if err := os.MkdirAll(filepath.Join(path, ".lune"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := store.TouchWorkspace(path); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", filepath.Join(path, ".lune", "sessions.db"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(`CREATE TABLE sessions(id TEXT,workspace TEXT,updated_at INTEGER,data TEXT)`); err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(`INSERT INTO sessions VALUES ('same',?,?,'{"title":"共享"}'),('hidden',?,99,'{"archived":true}')`, path, i, path); err != nil {
			t.Fatal(err)
		}
		db.Close()
	}
	if recent, err := store.RecentWorkspaces(); err != nil || len(recent) != 12 {
		t.Fatal(recent, err)
	}
	lost := t.TempDir()
	if err := store.TouchWorkspace(lost); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(lost); err != nil {
		t.Fatal(err)
	}
	bad := t.TempDir()
	if err := store.TouchWorkspace(bad); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(bad, ".lune"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bad, ".lune", "sessions.db"), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	items, n, err := List(context.Background(), first, true)
	if err != nil || len(items) != 15 || n != 1 {
		t.Fatalf("got %d items, skipped %d: %v", len(items), n, err)
	}
	if items[14].Workspace != first || items[0].UpdatedAt.UnixNano() != 14 || items[0].Title != "共享" {
		t.Fatal("incorrect metadata or order")
	}
	if _, err := Resolve(items, "same"); err == nil || !strings.Contains(err.Error(), "工作区 14") {
		t.Fatal(err)
	}
	local, n, err := List(context.Background(), first, false)
	if err != nil || len(local) != 1 || n != 0 {
		t.Fatal(local, n, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := collect(ctx, []string{first}); err != context.Canceled {
		t.Fatal(err)
	}
}

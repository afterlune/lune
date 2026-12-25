package app

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	workspacefs "github.com/afterlune/lune/app/extensions/workspace"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/storage"
)

func TestOfflineSessionCheck(t *testing.T) {
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME"} {
		t.Setenv(key, home)
	}
	ctx := t.Context()
	w, err := workspacefs.CanonicalPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir, err := workspacefs.StateDir(w)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.Open(ctx, dir, sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := db.Session()
	data, _ := json.Marshal(core.Session{DataVersion: core.CurrentSessionDataVersion, SessionUsage: core.UsageTotals{Total: 99}})
	if err := s.Create(ctx, storage.Snapshot{ID: "s", Workspace: w, Data: data}); err != nil {
		t.Fatal(err)
	}
	check := func(repair bool) error {
		var out bytes.Buffer
		args := []string{"session", "check", "s", "-C", w}
		if repair {
			args = append(args, "--repair-usage")
		}
		return RunWithStreams(args, nil, &out, &out)
	}
	if check(false) == nil || check(false) == nil {
		t.Fatal("read-only check changed usage")
	}
	lease, err := db.AcquireSession(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	if check(true) == nil {
		t.Fatal("repair ignored live lease")
	}
	if err := lease.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := check(true); err != nil {
		t.Fatal(err)
	}
	if err := check(false); err != nil {
		t.Fatal(err)
	}
	if err := s.ResetTaskUsage(ctx, "s", w); err != nil {
		t.Fatal(err)
	}
	conn, err := sql.Open("sqlite", filepath.Join(dir, sqlite.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec("DELETE FROM usage_log WHERE session_id='s'"); err != nil {
		t.Fatal(err)
	}
	if check(true) == nil {
		t.Fatal("repaired missing last entry")
	}
}

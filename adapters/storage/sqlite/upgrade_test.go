package sqlite_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	core "github.com/afterlune/lune/core"

	"github.com/afterlune/lune/adapters/storage/sqlite/session"
	"github.com/afterlune/lune/adapters/storage/sqlite/stateformat"
)

func TestVersion3UpgradeRefusesActiveTasksAndPreservesSessions(t *testing.T) {
	dir := t.TempDir()
	sessions, err := session.Open(filepath.Join(dir, "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	data := json.RawMessage(`{"data_version":6,"history":[{"type":"message","role":"user","content":"keep me"}]}`)
	if err := sessions.Create(t.Context(), session.Snapshot{ID: "saved", Workspace: "workspace", Data: data}); err != nil {
		t.Fatal(err)
	}
	if err := sessions.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "execution-format"), []byte("2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	checkpointPath := filepath.Join(dir, "executions-v2.db")
	checkpoints, err := sql.Open("sqlite", checkpointPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := checkpoints.Exec(`CREATE TABLE checkpoints(run_id TEXT PRIMARY KEY, payload BLOB NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := checkpoints.Exec(`INSERT INTO checkpoints(run_id,payload) VALUES(?,?)`, "paused", []byte(`{"Completed":false}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := stateformat.Upgrade(t.Context(), dir, core.MigrateSessionPayload); err == nil || !strings.Contains(err.Error(), "1 active or paused task") {
		t.Fatalf("UpgradeState with active task = %v", err)
	}
	sessions, err = session.Open(filepath.Join(dir, "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	if saved, err := sessions.Get(t.Context(), "saved", "workspace"); err != nil || string(saved.Data) != string(data) {
		t.Fatalf("session after refused upgrade = %q, %v", saved.Data, err)
	}
	if err := sessions.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := checkpoints.Exec(`UPDATE checkpoints SET payload = ?`, []byte(`{"Completed":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := checkpoints.Close(); err != nil {
		t.Fatal(err)
	}
	report, err := stateformat.Upgrade(t.Context(), dir, core.MigrateSessionPayload)
	if err != nil || report.DiscardedTasks != 0 || report.BackupDirectory == "" {
		t.Fatalf("UpgradeState with completed task = %+v, %v", report, err)
	}
	sessions, err = session.Open(filepath.Join(dir, "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer sessions.Close()
	if saved, err := sessions.Get(t.Context(), "saved", "workspace"); err != nil || string(saved.Data) != string(data) {
		t.Fatalf("session after upgrade = %q, %v", saved.Data, err)
	}
	if _, err := os.Stat(checkpointPath); err != nil {
		t.Fatalf("upgrade changed legacy checkpoint file: %v", err)
	}
}

func TestOfflineUpgradeKeepsHistoryAndInvalidatesOldWork(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sessions.db")
	store, err := session.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	original := json.RawMessage(`{"data_version":5,"history":[{"type":"message","role":"user","content":"keep history"}],"settings":{"model_profile":"main","orchestrator":{"enabled":true,"auto_execute":true,"planning":{"profile":"p"},"execution":{"profile":"e"},"subagent":{"profile":"s"}}},"session_usage":{"requests":42,"input":1000},"title":"Keep title","model_context":["old opaque context"],"model_context_key":"old"}`)
	if err := store.Create(t.Context(), session.Snapshot{ID: "saved", Workspace: "workspace", Data: original}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.EnqueueTurn(t.Context(), session.QueuedTurn{SessionID: "saved", QueueID: "q", ExecutionID: "e", Request: json.RawMessage(`{"input":"do not replay"}`)}, json.RawMessage(`{"Kind":"task_queued"}`)); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	legacy := []byte("legacy checkpoint must remain untouched")
	if err := os.WriteFile(filepath.Join(dir, "checkpoints-v10.db"), legacy, 0600); err != nil {
		t.Fatal(err)
	}
	if lock, err := stateformat.Open(dir); !errors.Is(err, stateformat.ErrUpgradeRequired) {
		if lock != nil {
			_ = lock.Close()
		}
		t.Fatalf("old format opened: %v", err)
	}
	report, err := stateformat.Upgrade(t.Context(), dir, core.MigrateSessionPayload)
	if err != nil {
		t.Fatal(err)
	}
	if report.DiscardedTasks != 1 || report.BackupDirectory == "" {
		t.Fatalf("report=%+v", report)
	}
	backup, err := session.Open(filepath.Join(report.BackupDirectory, "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	before, err := backup.Get(t.Context(), "saved", "workspace")
	if err != nil {
		t.Fatal(err)
	}
	if string(before.Data) != string(original) {
		t.Fatalf("backup lost original: %s", before.Data)
	}
	_ = backup.Close()
	store, err = session.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	saved, err := store.Get(t.Context(), "saved", "workspace")
	if err != nil {
		t.Fatal(err)
	}
	var decoded core.Session
	if err := json.Unmarshal(saved.Data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.DataVersion != core.CurrentSessionDataVersion || decoded.SessionUsage.Requests != 42 || decoded.SessionUsage.Input != 1000 || decoded.Title != "Keep title" || decoded.Settings.ModelProfile != "main" || len(decoded.History) == 0 || len(decoded.ModelContext) > 0 || !strings.Contains(string(decoded.Settings.Extensions["orchestrator"]), `"auto_execute":true`) {
		t.Fatalf("upgraded data=%s", saved.Data)
	}
	result, found, err := store.TurnResult(t.Context(), "saved", "e")
	if err != nil || !found || result.Status != string(core.TaskDiscarded) {
		t.Fatalf("result=%+v found=%v err=%v", result, found, err)
	}
	if queue, err := store.QueuedTurns(t.Context(), "saved"); err != nil || len(queue) != 0 {
		t.Fatalf("queue=%+v err=%v", queue, err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "checkpoints-v10.db")); err != nil || string(data) != string(legacy) {
		t.Fatal("legacy file changed")
	}
	if again, err := stateformat.Upgrade(t.Context(), dir, core.MigrateSessionPayload); err != nil || !again.AlreadyCurrent {
		t.Fatalf("repeat upgrade=%+v,%v", again, err)
	}
	live, err := stateformat.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stateformat.Upgrade(t.Context(), dir, core.MigrateSessionPayload); !errors.Is(err, session.ErrFileLockInUse) {
		t.Fatalf("upgrade acquired live directory: %v", err)
	}
	_ = live.Close()
}

func TestOfflineUpgradeRollbackAndRetry(t *testing.T) {
	dir := t.TempDir()
	store, err := session.Open(filepath.Join(dir, "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	raw := json.RawMessage(`{"history":[],"data_version":0}`)
	if err := store.Create(t.Context(), session.Snapshot{ID: "one", Workspace: "workspace", Data: raw}); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
	failure := errors.New("injected transformation failure")
	report, err := stateformat.Upgrade(t.Context(), dir, func(json.RawMessage) (json.RawMessage, error) { return nil, failure })
	if !errors.Is(err, failure) || report.BackupDirectory == "" {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "execution-format")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed upgrade installed current marker")
	}
	store, err = session.Open(filepath.Join(dir, "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(t.Context(), "one", "workspace")
	if err != nil || string(got.Data) != string(raw) {
		t.Fatalf("failed upgrade changed data: %+v,%v", got, err)
	}
	_ = store.Close()
	if _, err := stateformat.Upgrade(context.Background(), dir, core.MigrateSessionPayload); err != nil {
		t.Fatal(err)
	}
}

func TestOfflineUpgradeFormat4MigratesV5SessionsInLuneDB(t *testing.T) {
	dir := t.TempDir()
	// Initialize a format-4 directory containing lune.db.
	lock, err := stateformat.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = lock.Close()
	path := filepath.Join(dir, stateformat.DatabaseFile)
	store, err := session.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	v5 := json.RawMessage(`{"data_version":5,"history":[{"type":"message","role":"user","content":"hi"}],"settings":{"model_profile":"main","orchestrator":{"enabled":true,"auto_execute":true,"planning":{"profile":"plan"}}}}`)
	v6 := json.RawMessage(`{"data_version":6,"history":[{"type":"message","role":"user","content":"current"}],"settings":{"model_profile":"main"},"model_context":["keep me"],"model_context_key":"k"}`)
	if err := store.Create(t.Context(), session.Snapshot{ID: "old-v5", Workspace: "ws", Data: v5}); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(t.Context(), session.Snapshot{ID: "cur-v6", Workspace: "ws", Data: v6}); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()

	report, err := stateformat.Upgrade(t.Context(), dir, core.MigrateSessionPayload)
	if err != nil || report.AlreadyCurrent || report.BackupDirectory == "" {
		t.Fatalf("format-4 upgrade = %+v, err=%v", report, err)
	}
	store, err = session.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	gotOld, err := store.Get(t.Context(), "old-v5", "ws")
	if err != nil {
		t.Fatal(err)
	}
	var decodedOld core.Session
	if err := json.Unmarshal(gotOld.Data, &decodedOld); err != nil {
		t.Fatal(err)
	}
	if decodedOld.DataVersion != core.CurrentSessionDataVersion || !strings.Contains(string(decodedOld.Settings.Extensions["orchestrator"]), `"profile":"plan"`) {
		t.Fatalf("migrated v5 = %s", gotOld.Data)
	}
	gotCur, err := store.Get(t.Context(), "cur-v6", "ws")
	if err != nil {
		t.Fatal(err)
	}
	if string(gotCur.Data) != string(v6) {
		t.Fatalf("already-current v6 session was rewritten: %s", gotCur.Data)
	}
	again, err := stateformat.Upgrade(t.Context(), dir, core.MigrateSessionPayload)
	if err != nil || !again.AlreadyCurrent {
		t.Fatalf("repeat format-4 upgrade = %+v, err=%v", again, err)
	}
}

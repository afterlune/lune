package session

import (
	"path/filepath"
	"testing"
)

func TestTaskCenterUsageProjection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasks.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.Create(t.Context(), Snapshot{ID: "s", Workspace: "w", Data: []byte(`{"title":"task"}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err = db.db.Exec(`INSERT INTO turn_results(session_id,execution_id,status,updated_at) VALUES ('s','a','completed',2),('s','b','failed',1);
 INSERT INTO usage_log(session_id,execution_id,payload) VALUES
 ('s','a','{"model":"first","available":false,"usage":{"total_tokens":90}}'),
 ('s','a','{"model":"last","available":true,"usage":{"total_tokens":5}}'),
 ('s','a','{"available":true,"usage":{"total_tokens":2}}'),
 ('s','a','invalid')`); err != nil {
		t.Fatal(err)
	}
	tasks, err := ReadTasks(t.Context(), path, "w")
	if err != nil || len(tasks) != 2 || tasks[0].Title != "task" || tasks[0].Tokens != 7 || tasks[0].Model != "last" || !tasks[0].Measured || tasks[1].Measured {
		t.Fatal(tasks, err)
	}
}
